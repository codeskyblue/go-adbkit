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
	UINT16_MAX = 0xFFFF

	AUTH_TOKEN        = 1
	AUTH_SIGNATURE    = 2
	AUTH_RSAPUBLICKEY = 3

	TOKEN_LENGTH = 20
)

var errSocketEnded = errors.New("socket ended")

// AuthHandler is called when a device attempts to authenticate.
type AuthHandler func(publicKey []byte) error

// socket represents a connection from an ADB client.
type socket struct {
	device           *adb.Device
	conn             net.Conn
	authHandler      AuthHandler
	reader           *packetReader
	version          uint32
	maxPayload       uint32
	authorized       bool
	handshakeDone    bool
	requireKeyAuth   bool
	deviceID         []byte
	handshakeTimeout time.Duration
	writeTimeout     time.Duration
	syncToken        *rollingCounter
	remoteID         *rollingCounter
	services         *serviceMap
	token            []byte
	ended            bool
	mu               sync.Mutex
	writeMu          sync.Mutex
}

// newSocket creates a socket from a client connection. A nil handler means
// "trust every host key": accepting the first signature lets `adb connect`
// complete without the unauthorized detour, just like a device whose key is
// already in adb_keys.
func newSocket(device *adb.Device, conn net.Conn, authHandler AuthHandler, opts ServerOptions, deviceID []byte) *socket {
	requireKeyAuth := authHandler != nil
	if authHandler == nil {
		authHandler = func([]byte) error { return nil }
	}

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

	s := &socket{
		device:           device,
		conn:             conn,
		authHandler:      authHandler,
		requireKeyAuth:   requireKeyAuth,
		reader:           newPacketReader(conn),
		version:          1,
		maxPayload:       4096,
		deviceID:         deviceID,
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
	s.mu.Lock()
	s.maxPayload = min(packet.Arg1, UINT16_MAX)
	s.mu.Unlock()

	token := make([]byte, TOKEN_LENGTH)
	if _, err := rand.Read(token); err != nil {
		return err
	}

	s.mu.Lock()
	s.token = token
	s.mu.Unlock()

	slog.Debug("Created challenge", "token", base64.StdEncoding.EncodeToString(token))
	slog.Debug("O:A_AUTH")

	return s.Write(Assemble(A_AUTH, AUTH_TOKEN, 0, token))
}

func (s *socket) handleAuthPacket(packet *Packet) error {
	slog.Debug("I:A_AUTH", "packet", packet.String())

	switch packet.Arg0 {
	case AUTH_SIGNATURE:
		slog.Debug("Received signature", "signature", base64.StdEncoding.EncodeToString(packet.Data))

		s.mu.Lock()
		requireKeyAuth := s.requireKeyAuth
		token := append([]byte(nil), s.token...)
		s.mu.Unlock()

		if !requireKeyAuth {
			// No key handler configured: trust the signature and connect
			// immediately. This mirrors a device that already knows the host
			// key, and avoids the client's "failed to authenticate" message.
			return s.authorize()
		}

		// A key handler needs the public key, which the host only sends after
		// its signature is rejected. Challenge again; the host will fall back
		// to sending its public key.
		slog.Debug("O:A_AUTH")
		return s.Write(Assemble(A_AUTH, AUTH_TOKEN, 0, token))

	case AUTH_RSAPUBLICKEY:
		if len(packet.Data) < 2 {
			return ErrAuthFailed
		}

		slog.Debug("Received RSA public key")

		// Some hosts send the public key without a preceding signature (for
		// example when they have no usable private key). Accept that order.
		if err := s.authHandler(packet.Data); err != nil {
			return ErrAuthFailed
		}

		return s.authorize()

	default:
		return fmt.Errorf("unknown authentication method: %d", packet.Arg0)
	}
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
	maxPayload := s.maxPayload
	deviceID := s.deviceID
	s.mu.Unlock()

	// The handshake is over: an idle transport may legitimately stay open for
	// hours, so stop enforcing the handshake deadline.
	_ = s.conn.SetReadDeadline(time.Time{})

	slog.Debug("O:A_CNXN")
	return s.Write(Assemble(A_CNXN, Swap32(version), maxPayload, deviceID))
}

// authorize marks the connection as authorized and sends the CNXN packet.
func (s *socket) authorize() error {
	s.mu.Lock()
	s.authorized = true
	s.mu.Unlock()
	return s.sendCNXN()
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

	svc := newService(s.device, localID, remoteID, s)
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
