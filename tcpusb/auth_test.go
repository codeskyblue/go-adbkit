package tcpusb

import (
	"bytes"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"
)

// bufferConn is a net.Conn that only records writes, so auth handling can be
// tested without a real socket.
type bufferConn struct {
	bytes.Buffer
}

func (c *bufferConn) Read([]byte) (int, error)         { return 0, io.EOF }
func (c *bufferConn) Close() error                     { return nil }
func (c *bufferConn) LocalAddr() net.Addr              { return &net.TCPAddr{} }
func (c *bufferConn) RemoteAddr() net.Addr             { return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1} }
func (c *bufferConn) SetDeadline(time.Time) error      { return nil }
func (c *bufferConn) SetReadDeadline(time.Time) error  { return nil }
func (c *bufferConn) SetWriteDeadline(time.Time) error { return nil }

func newTestKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	return key
}

// encodeTestPublicKey encodes key in the Android RSAPublicKey format used by
// adbkey.pub.
func encodeTestPublicKey(t *testing.T, key *rsa.PublicKey, comment string, exponent uint32) string {
	t.Helper()

	words := uint32((key.N.BitLen() + 31) / 32)
	modLen := int(words) * 4

	raw := make([]byte, 4+4+modLen+modLen+4)
	binary.LittleEndian.PutUint32(raw[0:4], words)
	binary.LittleEndian.PutUint32(raw[4:8], 0) // n0inv is not used when parsing

	modulus := key.N.Bytes()
	for i := 0; i < len(modulus); i++ {
		raw[8+i] = modulus[len(modulus)-1-i]
	}
	binary.LittleEndian.PutUint32(raw[8+modLen+modLen:], exponent)

	encoded := base64.StdEncoding.EncodeToString(raw)
	if comment == "" {
		return encoded
	}
	return encoded + " " + comment
}

func parseTestKey(t *testing.T, key *rsa.PublicKey) *PublicKey {
	t.Helper()

	parsed, err := ParsePublicKey(encodeTestPublicKey(t, key, "", uint32(key.E)))
	if err != nil {
		t.Fatalf("ParsePublicKey() error = %v", err)
	}
	return parsed
}

func newToken(t *testing.T) []byte {
	t.Helper()

	token := make([]byte, TOKEN_LENGTH)
	if _, err := rand.Read(token); err != nil {
		t.Fatalf("generate token: %v", err)
	}
	return token
}

// signToken signs token the way adb does: the 20-byte token is treated as the
// SHA-1 digest.
func signToken(key *rsa.PrivateKey, token []byte) ([]byte, error) {
	return rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA1, token)
}

func signTestToken(t *testing.T, key *rsa.PrivateKey, token []byte) []byte {
	t.Helper()

	signature, err := signToken(key, token)
	if err != nil {
		t.Fatalf("sign token: %v", err)
	}
	return signature
}

// authSignatureResponse feeds an AUTH_SIGNATURE packet to a new socket and
// returns the first packet the socket wrote.
func authSignatureResponse(handler AuthHandler, store *keyStore, token, signature []byte) (*Packet, bool, error) {
	conn := &bufferConn{}
	socket := newSocket(nil, conn, handler, ServerOptions{}, nil, store)
	socket.token = token

	if err := socket.handleAuthPacket(&Packet{Command: A_AUTH, Arg0: AUTH_SIGNATURE, Data: signature}); err != nil {
		return nil, socket.authorized, err
	}

	response, err := NewPacketReader(bytes.NewReader(conn.Bytes())).ReadPacket()
	return response, socket.authorized, err
}

// authPublicKeyResponse feeds an AUTH_RSAPUBLICKEY packet to a new socket.
func authPublicKeyResponse(handler AuthHandler, store *keyStore, token, signature []byte, encoded string) (bool, error) {
	conn := &bufferConn{}
	socket := newSocket(nil, conn, handler, ServerOptions{}, nil, store)
	socket.token = token
	socket.signature = signature

	data := append([]byte(encoded), 0)
	err := socket.handleAuthPacket(&Packet{Command: A_AUTH, Arg0: AUTH_RSAPUBLICKEY, Data: data})
	return socket.authorized, err
}

func TestParsePublicKey(t *testing.T) {
	privateKey := newTestKey(t)
	encoded := encodeTestPublicKey(t, &privateKey.PublicKey, "user@example", uint32(privateKey.PublicKey.E))

	key, err := ParsePublicKey(encoded)
	if err != nil {
		t.Fatalf("ParsePublicKey() error = %v", err)
	}

	if key.Key.N.Cmp(privateKey.PublicKey.N) != 0 {
		t.Error("parsed modulus differs from the original")
	}
	if key.Key.E != privateKey.PublicKey.E {
		t.Errorf("parsed exponent = %d, want %d", key.Key.E, privateKey.PublicKey.E)
	}
	if key.Comment != "user@example" {
		t.Errorf("parsed comment = %q, want %q", key.Comment, "user@example")
	}
	if len(strings.Split(key.Fingerprint, ":")) != 16 {
		t.Errorf("fingerprint %q does not look like an MD5 fingerprint", key.Fingerprint)
	}
}

func TestParsePublicKeyTrimsNUL(t *testing.T) {
	privateKey := newTestKey(t)
	encoded := encodeTestPublicKey(t, &privateKey.PublicKey, "", uint32(privateKey.PublicKey.E))

	if _, err := ParsePublicKey(encoded + "\x00"); err != nil {
		t.Fatalf("ParsePublicKey() with trailing NUL error = %v", err)
	}
}

func TestParsePublicKeyInvalid(t *testing.T) {
	privateKey := newTestKey(t)
	raw, err := base64.StdEncoding.DecodeString(encodeTestPublicKey(t, &privateKey.PublicKey, "", uint32(privateKey.PublicKey.E)))
	if err != nil {
		t.Fatalf("decode valid key: %v", err)
	}

	badExponent := bytes.Clone(raw)
	binary.LittleEndian.PutUint32(badExponent[len(badExponent)-4:], 17)

	tests := []struct {
		name string
		key  string
	}{
		{name: "empty", key: ""},
		{name: "garbage", key: "not a key"},
		{name: "truncated", key: base64.StdEncoding.EncodeToString(raw[:len(raw)-1])},
		{name: "unsupported exponent", key: base64.StdEncoding.EncodeToString(badExponent)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := ParsePublicKey(tt.key); err == nil {
				t.Fatal("ParsePublicKey() error = nil, want an error")
			}
		})
	}
}

func TestPublicKeyVerify(t *testing.T) {
	privateKey := newTestKey(t)
	key := parseTestKey(t, &privateKey.PublicKey)
	token := newToken(t)
	signature := signTestToken(t, privateKey, token)

	if !key.Verify(token, signature) {
		t.Fatal("Verify() = false, want true")
	}
	if key.Verify(newToken(t), signature) {
		t.Error("Verify() accepted a signature for another token")
	}

	tampered := bytes.Clone(signature)
	tampered[0] ^= 0xff
	if key.Verify(token, tampered) {
		t.Error("Verify() accepted a tampered signature")
	}
}

func TestKeyStore(t *testing.T) {
	privateKey := newTestKey(t)
	key := parseTestKey(t, &privateKey.PublicKey)
	token := newToken(t)
	signature := signTestToken(t, privateKey, token)

	var nilStore *keyStore
	nilStore.add(key) // must not panic
	if nilStore.verify(token, signature) {
		t.Error("nil keyStore accepted a signature")
	}

	store := newKeyStore()
	if store.verify(token, signature) {
		t.Error("empty keyStore accepted a signature")
	}

	store.add(key)
	store.add(key) // duplicate fingerprints are ignored
	if !store.verify(token, signature) {
		t.Error("keyStore did not accept a known key's signature")
	}
	if got := len(store.keys); got != 1 {
		t.Errorf("keyStore holds %d keys, want 1", got)
	}

	otherKey := newTestKey(t)
	otherToken := newToken(t)
	if store.verify(otherToken, signTestToken(t, otherKey, otherToken)) {
		t.Error("keyStore accepted a signature from an unknown key")
	}
}

func TestKeyStoreConcurrentAccess(t *testing.T) {
	const count = 6

	type entry struct {
		key       *PublicKey
		token     []byte
		signature []byte
	}
	entries := make([]entry, count)
	for i := range entries {
		privateKey := newTestKey(t)
		token := newToken(t)
		entries[i] = entry{
			key:       parseTestKey(t, &privateKey.PublicKey),
			token:     token,
			signature: signTestToken(t, privateKey, token),
		}
	}

	store := newKeyStore()
	var wg sync.WaitGroup
	for _, e := range entries {
		wg.Add(1)
		go func(e entry) {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				store.add(e.key)
				if !store.verify(e.token, e.signature) {
					t.Errorf("keyStore lost key %s during concurrent access", e.key.Fingerprint)
					return
				}
			}
		}(e)
	}
	wg.Wait()

	if got := len(store.keys); got != count {
		t.Errorf("keyStore holds %d keys, want %d", got, count)
	}
	for _, e := range entries {
		if !store.verify(e.token, e.signature) {
			t.Errorf("keyStore does not accept key %s", e.key.Fingerprint)
		}
	}
}

func TestAuthSignature(t *testing.T) {
	privateKey := newTestKey(t)
	token := newToken(t)
	signature := signTestToken(t, privateKey, token)

	knownKeys := newKeyStore()
	knownKeys.add(parseTestKey(t, &privateKey.PublicKey))

	tests := []struct {
		name           string
		handler        AuthHandler
		store          *keyStore
		wantCommand    uint32
		wantAuthorized bool
	}{
		{
			name:           "known key is accepted",
			store:          knownKeys,
			wantCommand:    A_CNXN,
			wantAuthorized: true,
		},
		{
			name:           "permissive mode accepts unknown key",
			store:          newKeyStore(),
			wantCommand:    A_CNXN,
			wantAuthorized: true,
		},
		{
			name:           "strict mode asks for the public key",
			handler:        func([]byte) error { return nil },
			store:          newKeyStore(),
			wantCommand:    A_AUTH,
			wantAuthorized: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			response, authorized, err := authSignatureResponse(tt.handler, tt.store, token, signature)
			if err != nil {
				t.Fatalf("auth signature: %v", err)
			}
			if authorized != tt.wantAuthorized {
				t.Errorf("authorized = %v, want %v", authorized, tt.wantAuthorized)
			}
			if response.Command != tt.wantCommand {
				t.Errorf("response command = 0x%08x, want 0x%08x", response.Command, tt.wantCommand)
			}
			if tt.wantCommand == A_AUTH {
				if response.Arg0 != AUTH_TOKEN {
					t.Errorf("response arg0 = %d, want AUTH_TOKEN", response.Arg0)
				}
				if !bytes.Equal(response.Data, token) {
					t.Error("response did not repeat the challenge token")
				}
			}
		})
	}
}

func TestAuthPublicKey(t *testing.T) {
	privateKey := newTestKey(t)
	encoded := encodeTestPublicKey(t, &privateKey.PublicKey, "", uint32(privateKey.PublicKey.E))
	token := newToken(t)
	signature := signTestToken(t, privateKey, token)

	accept := func([]byte) error { return nil }
	reject := func([]byte) error { return errors.New("rejected") }

	tampered := bytes.Clone(signature)
	tampered[0] ^= 0xff

	tests := []struct {
		name           string
		handler        AuthHandler
		signature      []byte
		wantAuthorized bool
		wantStored     int
		wantErr        bool
	}{
		{
			name:           "accepts and remembers the key",
			handler:        accept,
			signature:      signature,
			wantAuthorized: true,
			wantStored:     1,
		},
		{
			name:           "accepts without an auth handler",
			signature:      signature,
			wantAuthorized: true,
			wantStored:     1,
		},
		{
			name:      "rejects a bad signature",
			handler:   accept,
			signature: tampered,
			wantErr:   true,
		},
		{
			name:      "rejects by auth handler",
			handler:   reject,
			signature: signature,
			wantErr:   true,
		},
		{
			name:      "rejects a public key sent before a signature",
			handler:   accept,
			signature: nil,
			wantErr:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := newKeyStore()
			authorized, err := authPublicKeyResponse(tt.handler, store, token, tt.signature, encoded)
			if (err != nil) != tt.wantErr {
				t.Fatalf("auth public key error = %v, wantErr %v", err, tt.wantErr)
			}
			if authorized != tt.wantAuthorized {
				t.Errorf("authorized = %v, want %v", authorized, tt.wantAuthorized)
			}
			if got := len(store.keys); got != tt.wantStored {
				t.Errorf("stored %d keys, want %d", got, tt.wantStored)
			}
		})
	}
}

func TestConcurrentSocketsLearnAndVerify(t *testing.T) {
	const count = 6

	type client struct {
		encoded   string
		token     []byte
		signature []byte
	}
	clients := make([]client, count)
	for i := range clients {
		privateKey := newTestKey(t)
		token := newToken(t)
		clients[i] = client{
			encoded:   encodeTestPublicKey(t, &privateKey.PublicKey, "", uint32(privateKey.PublicKey.E)),
			token:     token,
			signature: signTestToken(t, privateKey, token),
		}
	}

	store := newKeyStore()
	accept := func([]byte) error { return nil }

	// Every socket learns its key through the public-key exchange.
	var wg sync.WaitGroup
	for _, c := range clients {
		wg.Add(1)
		go func(c client) {
			defer wg.Done()
			authorized, err := authPublicKeyResponse(accept, store, c.token, c.signature, c.encoded)
			if err != nil || !authorized {
				t.Errorf("public key handshake: authorized=%v err=%v", authorized, err)
			}
		}(c)
	}
	wg.Wait()

	if got := len(store.keys); got != count {
		t.Fatalf("stored %d keys, want %d", got, count)
	}

	// Every socket now authenticates by signature against the shared store.
	for _, c := range clients {
		wg.Add(1)
		go func(c client) {
			defer wg.Done()
			response, authorized, err := authSignatureResponse(accept, store, c.token, c.signature)
			if err != nil {
				t.Errorf("signature handshake: %v", err)
				return
			}
			if !authorized || response.Command != A_CNXN {
				t.Errorf("signature handshake: authorized=%v command=0x%x", authorized, response.Command)
			}
		}(c)
	}
	wg.Wait()
}
