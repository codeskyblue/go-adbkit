package tcpusb

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"sync"
	"time"

	"github.com/codeskyblue/go-adbkit/adb"
)

const (
	UINT32_MAX = 0xFFFFFFFF
	// Deprecated: payload negotiation is capped at maxPacketDataSize. Kept for
	// API compatibility.
	UINT16_MAX = 0xFFFF

	AUTH_TOKEN        = 1
	AUTH_SIGNATURE    = 2
	AUTH_RSAPUBLICKEY = 3

	TOKEN_LENGTH = 20
)

var errSocketEnded = errors.New("socket ended")

// AuthHandler is called when a client presents a public key that is not
// already known. Returning nil accepts the key; the key is then remembered so
// later connections can authenticate by signature without calling the handler.
//
// A nil AuthHandler means the bridge accepts every key: unknown signatures are
// accepted directly and the public-key exchange is skipped. Set a handler to
// actually authorize clients.
type AuthHandler func(publicKey []byte) error

// defaultMaxPayload is the payload size used before the first CNXN exchange. It
// is also the floor for the configured ServerOptions.MaxPayload limit.
const defaultMaxPayload = 4096

// socket represents a connection from an ADB client.
type socket struct {
	device           *adb.Device
	conn             net.Conn
	authHandler      AuthHandler
	knownKeys        *keyStore
	reader           *PacketReader
	version          uint32
	maxPayload       uint32 // largest payload the client can receive
	maxPayloadLimit  uint32 // configured cap, advertised to clients
	authorized       bool
	handshakeDone    bool
	deviceID         []byte
	shellInterceptor *ShellInterceptor
	handshakeTimeout time.Duration
	writeTimeout     time.Duration
	syncToken        *rollingCounter
	remoteID         *rollingCounter
	services         *serviceMap
	token            []byte
	signature        []byte
	ended            bool
	mu               sync.Mutex
	writeMu          sync.Mutex
}

// newSocket creates a socket from a client connection.
func newSocket(device *adb.Device, conn net.Conn, authHandler AuthHandler, opts ServerOptions, deviceID []byte, knownKeys *keyStore) *socket {
	if opts.HandshakeTimeout <= 0 {
		opts.HandshakeTimeout = DefaultHandshakeTimeout
	}
	if opts.WriteTimeout <= 0 {
		opts.WriteTimeout = DefaultWriteTimeout
	}
	if opts.KeepAlivePeriod <= 0 {
		opts.KeepAlivePeriod = DefaultKeepAlivePeriod
	}
	if deviceID == nil {
		deviceID = buildDeviceID("unknown")
	}

	// MaxPayload caps the payload advertised to the client and the largest
	// chunk the bridge forwards from the device to it; it is not an inbound
	// size limit. Zero means the ADB maximum, and the floor keeps broken
	// configurations from stalling every transfer at one-byte packets.
	payloadLimit := min(opts.MaxPayload, maxPacketDataSize)
	if payloadLimit == 0 {
		payloadLimit = maxPacketDataSize
	}
	payloadLimit = max(payloadLimit, defaultMaxPayload)

	s := &socket{
		device:           device,
		conn:             conn,
		authHandler:      authHandler,
		knownKeys:        knownKeys,
		reader:           NewPacketReader(conn),
		version:          1,
		maxPayload:       defaultMaxPayload,
		maxPayloadLimit:  payloadLimit,
		deviceID:         deviceID,
		shellInterceptor: opts.ShellInterceptor,
		handshakeTimeout: opts.HandshakeTimeout,
		writeTimeout:     opts.WriteTimeout,
		syncToken:        newRollingCounter(UINT32_MAX),
		remoteID:         newRollingCounter(UINT32_MAX),
		services:         newServiceMap(),
	}

	if tcpConn, ok := conn.(*net.TCPConn); ok {
		_ = tcpConn.SetNoDelay(true)
		_ = tcpConn.SetKeepAlive(true)
		_ = tcpConn.SetKeepAlivePeriod(opts.KeepAlivePeriod)
	}

	return s
}

// buildDeviceID builds the CNXN banner for the given serial.
func buildDeviceID(serial string) []byte {
	if serial == "" {
		serial = "unknown"
	}
	return []byte(fmt.Sprintf("device::ro.product.name=adb-bridge;ro.product.model=%s;ro.product.device=%s;\x00",
		serial, serial))
}

// Start begins processing packets.
func (s *socket) Start() error {
	defer s.End()

	if s.handshakeTimeout > 0 {
		_ = s.conn.SetReadDeadline(time.Now().Add(s.handshakeTimeout))
	}

	for {
		packet, err := s.reader.ReadPacket()
		if err != nil {
			slog.Debug("PacketReader error", "error", err)
			return err
		}

		if err := s.handle(packet); err != nil {
			slog.Error("Packet handling error", "error", err)
			return err
		}
	}
}

// End closes the socket and all services.
func (s *socket) End() {
	s.mu.Lock()
	if s.ended {
		s.mu.Unlock()
		return
	}

	s.ended = true
	services := s.services
	conn := s.conn
	s.mu.Unlock()

	// End services without holding the lock to avoid deadlock: service.End()
	// calls socket.Write() which needs to check s.ended.
	services.End()
	_ = conn.Close()
}

// Write writes data to the socket.
func (s *socket) Write(data []byte) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	s.mu.Lock()
	ended := s.ended
	writeTimeout := s.writeTimeout
	s.mu.Unlock()

	if ended {
		return errSocketEnded
	}

	if writeTimeout > 0 {
		_ = s.conn.SetWriteDeadline(time.Now().Add(writeTimeout))
	}

	if _, err := s.conn.Write(data); err != nil {
		// A failed or partial write corrupts the ADB stream; drop the
		// connection so the reader unblocks instead of continuing on a
		// half-written stream.
		_ = s.conn.Close()
		return err
	}
	return nil
}

// MaxPayload returns the maximum payload size.
func (s *socket) MaxPayload() uint32 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.maxPayload
}

func (s *socket) handle(packet *Packet) error {
	s.mu.Lock()
	ended := s.ended
	s.mu.Unlock()
	if ended {
		return nil
	}

	switch packet.Command {
	case A_SYNC:
		return s.handleSyncPacket(packet)
	case A_CNXN:
		return s.handleConnectionPacket(packet)
	case A_OPEN:
		return s.handleOpenPacket(packet)
	case A_OKAY, A_WRTE, A_CLSE:
		return s.forwardServicePacket(packet)
	case A_AUTH:
		return s.handleAuthPacket(packet)
	default:
		return fmt.Errorf("unknown command: 0x%08x", packet.Command)
	}
}

func (s *socket) handleSyncPacket(_ *Packet) error {
	slog.Debug("I:A_SYNC")
	slog.Debug("O:A_SYNC")

	s.mu.Lock()
	syncPacket := Assemble(A_SYNC, 1, s.syncToken.Next(), nil)
	s.mu.Unlock()

	return s.Write(syncPacket)
}

func (s *socket) handleConnectionPacket(packet *Packet) error {
	slog.Debug("I:A_CNXN", "packet", packet.String())

	// The bridge always answers with its own version (1). On the wire
	// Swap32(1) == 0x01000000 == A_VERSION_MIN, which every adb host accepts.
	//
	// ADB is stop-and-wait: the sender waits for an A_OKAY for every A_WRTE,
	// so bulk throughput over a link with RTT is limited to maxPayload/RTT.
	// The old UINT16_MAX cap made a 50 ms link transfer at ~0.5 MB/s. Large
	// payloads need correspondingly fewer round trips, so honour what the
	// client advertises (modern adb uses 1 MiB, the same cap PacketReader
	// enforces) without exceeding the configured limit.
	s.mu.Lock()
	s.maxPayload = min(packet.Arg1, s.maxPayloadLimit)
	limit := s.maxPayloadLimit
	outgoing := s.maxPayload
	s.mu.Unlock()

	if packet.Arg1 == 0 {
		slog.Debug("Client advertised zero max payload; device output cannot be forwarded")
	}
	slog.Debug("Negotiated max payload", "client", packet.Arg1, "bridge", limit, "outgoing", outgoing)

	token := make([]byte, TOKEN_LENGTH)
	if _, err := rand.Read(token); err != nil {
		return err
	}

	s.mu.Lock()
	s.token = token
	s.mu.Unlock()

	slog.Debug("Created challenge", "token", base64.StdEncoding.EncodeToString(token))
	slog.Debug("O:A_AUTH")

	return s.writeAuthToken(token)
}

func (s *socket) handleAuthPacket(packet *Packet) error {
	slog.Debug("I:A_AUTH", "packet", packet.String())

	switch packet.Arg0 {
	case AUTH_SIGNATURE:
		// Store the first signature, ignore the rest.
		s.mu.Lock()
		if s.signature == nil {
			s.signature = packet.Data
			slog.Debug("Received signature", "signature", base64.StdEncoding.EncodeToString(packet.Data))
		}
		signature := s.signature
		token := append([]byte(nil), s.token...)
		s.mu.Unlock()

		if len(signature) == 0 {
			return ErrAuthFailed
		}

		// Accept the signature immediately when it was made with a key we
		// already know. Otherwise adb treats this second AUTH_TOKEN as a failed
		// authentication and reports "failed to authenticate" even though it
		// connects after falling back to sending its public key.
		if s.knownKeys.verify(token, signature) {
			slog.Debug("Signature verified with a known public key")
			return s.acceptConnection()
		}

		// With no AuthHandler every key is accepted anyway. Accept the
		// unverified signature directly so even the first connection reports
		// success instead of going through the public-key fallback.
		if s.authHandler == nil {
			slog.Debug("No AuthHandler configured; accepting signature without verification")
			return s.acceptConnection()
		}

		slog.Debug("O:A_AUTH")
		return s.writeAuthToken(token)

	case AUTH_RSAPUBLICKEY:
		s.mu.Lock()
		signature := s.signature
		token := append([]byte(nil), s.token...)
		s.mu.Unlock()

		if len(signature) == 0 || len(packet.Data) < 2 {
			return ErrAuthFailed
		}

		slog.Debug("Received RSA public key")

		publicKey, err := ParsePublicKey(string(packet.Data))
		if err != nil {
			slog.Debug("Unable to parse RSA public key", "error", err)
			return ErrAuthFailed
		}
		if !publicKey.Verify(token, signature) {
			slog.Debug("Signature mismatch")
			return ErrAuthFailed
		}

		// Call the auth handler, if configured.
		if s.authHandler != nil {
			if err := s.authHandler(packet.Data); err != nil {
				slog.Debug("Connection rejected by auth handler", "error", err)
				return ErrAuthFailed
			}
		}

		// Remember the key so later connections from the same client are
		// authenticated by signature without the round trip.
		s.knownKeys.add(publicKey)

		return s.acceptConnection()

	default:
		return fmt.Errorf("unknown authentication method: %d", packet.Arg0)
	}
}

func (s *socket) writeAuthToken(token []byte) error {
	return s.Write(Assemble(A_AUTH, AUTH_TOKEN, 0, token))
}

// acceptConnection marks the socket as authorized and sends CNXN.
func (s *socket) acceptConnection() error {
	s.mu.Lock()
	s.authorized = true
	s.mu.Unlock()
	return s.sendCNXN()
}

// sendCNXN sends the connection packet and marks the handshake as complete.
func (s *socket) sendCNXN() error {
	s.mu.Lock()
	if s.handshakeDone {
		s.mu.Unlock()
		return nil
	}
	s.handshakeDone = true
	version := s.version
	maxPayload := s.maxPayloadLimit
	deviceID := s.deviceID
	s.mu.Unlock()

	// The handshake is over: an idle transport may legitimately stay open for
	// hours, so stop enforcing the handshake deadline.
	_ = s.conn.SetReadDeadline(time.Time{})

	slog.Debug("O:A_CNXN")
	return s.Write(Assemble(A_CNXN, Swap32(version), maxPayload, deviceID))
}

func (s *socket) handleOpenPacket(packet *Packet) error {
	s.mu.Lock()
	authorized := s.authorized
	s.mu.Unlock()
	if !authorized {
		return ErrUnauthorized
	}

	remoteID := packet.Arg0

	s.mu.Lock()
	if s.ended {
		s.mu.Unlock()
		return nil
	}
	localID := s.remoteID.Next()
	s.mu.Unlock()

	if len(packet.Data) < 2 {
		return errors.New("empty service name")
	}

	serviceName := packet.Data[:len(packet.Data)-1] // Remove null terminator
	slog.Info("Calling service", "name", string(serviceName))

	var svc serviceHandler
	if s.shellInterceptor != nil {
		if target, ok := parseShellService(string(serviceName)); ok {
			if handler, args, ok := s.shellInterceptor.matchShell(target.command); ok {
				slog.Debug("Intercepting shell command", "command", target.command, "v2", target.v2)
				svc = newInterceptedService(s, localID, remoteID, target, args, handler)
			}
		}
	}
	if svc == nil {
		svc = newService(s.device, localID, remoteID, s)
	}
	if err := s.services.Insert(localID, svc); err != nil {
		return err
	}

	slog.Debug("Services active", "count", s.services.Count())

	go func() {
		var handleErr error

		defer func() {
			s.services.Remove(localID)
			slog.Debug("Services active", "count", s.services.Count())
			svc.End()

			// The source device cannot be reached anymore. Keeping this
			// connection alive would leave the remote adb server stuck with a
			// transport that answers nothing (and `adb connect` refuses to
			// recreate it). Tear the connection down so it can reconnect.
			if errors.Is(handleErr, ErrDeviceUnavailable) {
				slog.Warn("Source device unavailable, closing connection", "error", handleErr)
				s.End()
			}
		}()

		handleErr = svc.Handle(packet)
		if handleErr != nil {
			slog.Error("Service error", "error", handleErr)
		}
	}()

	return nil
}

func (s *socket) forwardServicePacket(packet *Packet) error {
	s.mu.Lock()
	authorized := s.authorized
	s.mu.Unlock()
	if !authorized {
		return ErrUnauthorized
	}

	svc := s.services.Get(packet.Arg1)
	if svc != nil {
		return svc.Handle(packet)
	}

	slog.Debug("Received packet for closed service")
	return nil
}
