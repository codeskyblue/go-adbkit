package tcpusb

import (
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"log/slog"
	"net"
	"sync"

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

// AuthHandler is called when a client presents a public key that is not
// already known. Returning nil accepts the key; the key is then remembered so
// later connections can authenticate by signature without calling the handler.
//
// A nil AuthHandler means the bridge accepts every key: unknown signatures are
// accepted directly and the public-key exchange is skipped. Set a handler to
// actually authorize clients.
type AuthHandler func(publicKey []byte) error

// Socket represents a connection from an ADB client
type Socket struct {
	device        *adb.Device
	conn          net.Conn
	authHandler   AuthHandler
	knownKeys     *keyStore
	reader        *PacketReader
	version       uint32
	maxPayload    uint32
	authorized    bool
	syncToken     *RollingCounter
	remoteID      *RollingCounter
	services      *ServiceMap
	remoteAddress string
	token         []byte
	signature     []byte
	ended         bool
	mu            sync.Mutex
	writeMu       sync.Mutex
}

// NewSocket creates a new socket instance.
//
// Signatures are not checked against known keys here; use newSocket with a
// keyStore to let a Server accept known keys without the public-key exchange.
func NewSocket(device *adb.Device, conn net.Conn, authHandler AuthHandler) *Socket {
	return newSocket(device, conn, authHandler, nil)
}

func newSocket(device *adb.Device, conn net.Conn, authHandler AuthHandler, knownKeys *keyStore) *Socket {
	socket := &Socket{
		device:        device,
		conn:          conn,
		authHandler:   authHandler,
		knownKeys:     knownKeys,
		reader:        NewPacketReader(conn),
		version:       1,
		maxPayload:    4096,
		authorized:    false,
		syncToken:     NewRollingCounter(UINT32_MAX),
		remoteID:      NewRollingCounter(UINT32_MAX),
		services:      NewServiceMap(),
		remoteAddress: conn.RemoteAddr().String(),
		ended:         false,
	}

	// Set TCP_NODELAY
	if tcpConn, ok := conn.(*net.TCPConn); ok {
		tcpConn.SetNoDelay(true)
	}

	return socket
}

// Start begins processing packets
func (s *Socket) Start() error {
	defer s.End()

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

// End closes the socket and all services
func (s *Socket) End() {
	s.mu.Lock()
	if s.ended {
		s.mu.Unlock()
		return
	}

	s.ended = true
	services := s.services
	conn := s.conn
	s.mu.Unlock()

	// End services without holding the lock to avoid deadlock
	// Service.End() calls socket.Write() which needs to check s.ended
	services.End()
	conn.Close()
}

// Write writes data to the socket
func (s *Socket) Write(data []byte) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	s.mu.Lock()
	if s.ended {
		s.mu.Unlock()
		return fmt.Errorf("socket ended")
	}
	s.mu.Unlock()

	_, err := s.conn.Write(data)
	return err
}

// MaxPayload returns the maximum payload size
func (s *Socket) MaxPayload() uint32 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.maxPayload
}

func (s *Socket) handle(packet *Packet) error {
	s.mu.Lock()
	if s.ended {
		s.mu.Unlock()
		return nil
	}
	s.mu.Unlock()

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

func (s *Socket) handleSyncPacket(packet *Packet) error {
	slog.Debug("I:A_SYNC")
	slog.Debug("O:A_SYNC")

	s.mu.Lock()
	syncPacket := Assemble(A_SYNC, 1, s.syncToken.Next(), nil)
	s.mu.Unlock()

	return s.Write(syncPacket)
}

func (s *Socket) handleConnectionPacket(packet *Packet) error {
	slog.Debug("I:A_CNXN", "packet", packet.String())

	_ = Swap32(packet.Arg0) // version

	s.mu.Lock()
	if packet.Arg1 < UINT16_MAX {
		s.maxPayload = packet.Arg1
	} else {
		s.maxPayload = UINT16_MAX
	}
	s.mu.Unlock()

	// Create challenge token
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

func (s *Socket) handleAuthPacket(packet *Packet) error {
	slog.Debug("I:A_AUTH", "packet", packet.String())

	switch packet.Arg0 {
	case AUTH_SIGNATURE:
		// Store first signature, ignore the rest
		s.mu.Lock()
		if s.signature == nil {
			s.signature = packet.Data
			slog.Debug("Received signature", "signature", base64.StdEncoding.EncodeToString(packet.Data))
		}
		signature := s.signature
		token := s.token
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
		token := s.token
		s.mu.Unlock()

		if len(signature) == 0 {
			return ErrAuthFailed
		}

		if len(packet.Data) < 2 {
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

		// Call auth handler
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

func (s *Socket) writeAuthToken(token []byte) error {
	return s.Write(Assemble(A_AUTH, AUTH_TOKEN, 0, token))
}

// acceptConnection marks the socket as authorized and sends CNXN.
func (s *Socket) acceptConnection() error {
	s.mu.Lock()
	s.authorized = true
	s.mu.Unlock()

	return s.sendCNXN()
}

// CNXN means "connection"
// When the client is authorized, send a CNXN packet
func (s *Socket) sendCNXN() error {
	s.mu.Lock()
	version := s.version
	maxPayload := s.maxPayload
	s.mu.Unlock()

	deviceID := s.getDeviceID()

	slog.Debug("O:A_CNXN")
	cnxnPacket := Assemble(A_CNXN, Swap32(version), maxPayload, deviceID)
	return s.Write(cnxnPacket)
}

func (s *Socket) handleOpenPacket(packet *Packet) error {
	s.mu.Lock()
	authorized := s.authorized
	s.mu.Unlock()

	if !authorized {
		return ErrUnauthorized
	}

	remoteID := packet.Arg0

	s.mu.Lock()
	localID := s.remoteID.Next()
	s.mu.Unlock()

	if len(packet.Data) < 2 {
		return fmt.Errorf("empty service name")
	}

	serviceName := packet.Data[:len(packet.Data)-1] // Remove null terminator
	slog.Info("Calling service", "name", string(serviceName))

	service := NewService(s.device, localID, remoteID, s)

	if err := s.services.Insert(localID, service); err != nil {
		return err
	}

	slog.Debug("Services active", "count", s.services.Count())

	// Handle in goroutine
	go func() {
		defer func() {
			s.services.Remove(localID)
			slog.Debug("Services active", "count", s.services.Count())
			service.End()
		}()

		if err := service.Handle(packet); err != nil {
			slog.Error("Service error", "error", err)
		}
	}()

	return nil
}

func (s *Socket) forwardServicePacket(packet *Packet) error {
	s.mu.Lock()
	authorized := s.authorized
	s.mu.Unlock()

	if !authorized {
		return ErrUnauthorized
	}

	localID := packet.Arg1

	service := s.services.Get(localID)
	if service != nil {
		return service.Handle(packet)
	}

	slog.Debug("Received packet for closed service")
	return nil
}

func (s *Socket) getDeviceID() []byte {
	// Create a simple device ID
	// In production, you should get actual device properties
	serial := "unknown"
	if s.device != nil {
		if got, err := s.device.Serial(); err == nil {
			serial = got
		}
	}
	deviceID := fmt.Sprintf("device::ro.product.name=adb-bridge;ro.product.model=%s;ro.product.device=%s;\x00",
		serial, serial)
	return []byte(deviceID)
}
