package tcpusb

import (
	"crypto"
	"crypto/md5"
	"crypto/rsa"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"sync"
)

// ErrInvalidPublicKey indicates that an ADB public key could not be parsed.
var ErrInvalidPublicKey = errors.New("invalid adb public key")

// PublicKey is an RSA public key in the format used by ADB (adbkey.pub),
// together with its fingerprint.
type PublicKey struct {
	Key         *rsa.PublicKey
	Fingerprint string
	Comment     string
}

// Verify reports whether signature is a valid ADB authentication signature
// over token.
//
// ADB signs the 20-byte token as if it were a SHA-1 digest (RSA_sign with
// NID_sha1), so the token is passed to VerifyPKCS1v15 directly instead of being
// hashed again.
func (k *PublicKey) Verify(token, signature []byte) bool {
	if k == nil || k.Key == nil || len(signature) == 0 {
		return false
	}
	return rsa.VerifyPKCS1v15(k.Key, crypto.SHA1, token, signature) == nil
}

// ParsePublicKey parses a public key in the format written to
// ~/.android/adbkey.pub: base64-encoded Android RSAPublicKey struct, optionally
// followed by a whitespace-separated comment.
func ParsePublicKey(s string) (*PublicKey, error) {
	s = strings.TrimSpace(strings.TrimRight(s, "\x00"))
	if s == "" {
		return nil, ErrInvalidPublicKey
	}

	encoded := s
	comment := ""
	if i := strings.IndexAny(s, " \t\r\n"); i >= 0 {
		encoded = s[:i]
		comment = strings.TrimSpace(s[i+1:])
	}

	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidPublicKey, err)
	}

	key, err := parsePublicKeyStruct(raw)
	if err != nil {
		return nil, err
	}
	key.Comment = comment
	return key, nil
}

// parsePublicKeyStruct decodes Android's RSAPublicKey struct:
//
//	int len;                  // Length of n[] in number of uint32_t
//	uint32_t n0inv;           // -1 / n[0] mod 2^32
//	uint32_t n[RSANUMWORDS];  // modulus as little endian array
//	uint32_t rr[RSANUMWORDS]; // R^2 as little endian array
//	int exponent;             // 3 or 65537
func parsePublicKeyStruct(raw []byte) (*PublicKey, error) {
	if len(raw) < 4+4+4+4 {
		return nil, ErrInvalidPublicKey
	}

	words := binary.LittleEndian.Uint32(raw[0:4])
	modLen := int(words) * 4
	if modLen <= 0 || len(raw) != 4+4+modLen+modLen+4 {
		return nil, ErrInvalidPublicKey
	}

	modulusLE := raw[8 : 8+modLen]
	modulusBE := make([]byte, modLen)
	for i, b := range modulusLE {
		modulusBE[modLen-1-i] = b
	}

	exponent := binary.LittleEndian.Uint32(raw[8+modLen+modLen:])
	if exponent != 3 && exponent != 65537 {
		return nil, fmt.Errorf("%w: unsupported exponent %d", ErrInvalidPublicKey, exponent)
	}

	// ADB fingerprints are MD5 hashes of the encoded key struct by protocol.
	sum := md5.Sum(raw)
	return &PublicKey{
		Key: &rsa.PublicKey{
			N: new(big.Int).SetBytes(modulusBE),
			E: int(exponent),
		},
		Fingerprint: formatFingerprint(sum[:]),
	}, nil
}

func formatFingerprint(sum []byte) string {
	const hexDigits = "0123456789abcdef"
	var b strings.Builder
	b.Grow(len(sum)*3 - 1)
	for i, v := range sum {
		if i > 0 {
			b.WriteByte(':')
		}
		b.WriteByte(hexDigits[v>>4])
		b.WriteByte(hexDigits[v&0x0f])
	}
	return b.String()
}

// keyStore holds public keys whose signatures are accepted without asking the
// client for its public key. It is shared by all sockets of a Server and is
// safe for concurrent use.
type keyStore struct {
	mu   sync.RWMutex
	keys map[string]*PublicKey
}

func newKeyStore() *keyStore {
	return &keyStore{keys: make(map[string]*PublicKey)}
}

func (s *keyStore) add(key *PublicKey) {
	if s == nil || key == nil || key.Key == nil {
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.keys == nil {
		s.keys = make(map[string]*PublicKey)
	}
	s.keys[key.Fingerprint] = key
}

func (s *keyStore) verify(token, signature []byte) bool {
	if s == nil {
		return false
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	for _, key := range s.keys {
		if key.Verify(token, signature) {
			return true
		}
	}
	return false
}
