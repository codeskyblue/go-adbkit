package tcpusb

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"sync"

	"github.com/codeskyblue/go-adbkit/adb"
)

// service handles a single ADB service connection.
type service struct {
	device    *adb.Device
	localID   uint32
	remoteID  uint32
	socket    *socket
	transport net.Conn
	opened    bool
	ended     bool
	needAck   bool
	mu        sync.Mutex
	ackCond   *sync.Cond
}

// newService creates a new service instance.
func newService(device *adb.Device, localID, remoteID uint32, sock *socket) *service {
	s := &service{
		device:   device,
		localID:  localID,
		remoteID: remoteID,
		socket:   sock,
	}
	s.ackCond = sync.NewCond(&s.mu)
	return s
}

// End closes the service.
func (s *service) End() {
	s.mu.Lock()
	if s.ended {
		s.mu.Unlock()
		return
	}

	s.ended = true
	transport := s.transport
	s.transport = nil

	localID := s.localID
	if !s.opened {
		localID = 0 // Zero can only mean a failed open
	}

	// Unblock forwardFromDevice waiting for an ACK.
	s.ackCond.Broadcast()
	s.mu.Unlock()

	if transport != nil {
		_ = transport.Close()
	}

	// Send close packet outside the lock: a stalled peer must not keep the
	// service mutex (and the shutdown path) blocked forever.
	_ = s.socket.Write(Assemble(A_CLSE, localID, s.remoteID, nil))
}

// Handle processes a packet for this service.
func (s *service) Handle(packet *Packet) error {
	switch packet.Command {
	case A_OPEN:
		return s.handleOpenPacket(packet)
	case A_OKAY:
		return s.handleOkayPacket(packet)
	case A_WRTE:
		return s.handleWritePacket(packet)
	case A_CLSE:
		return s.handleClosePacket(packet)
	default:
		return fmt.Errorf("unexpected packet: %s", packet.String())
	}
}

func (s *service) handleOpenPacket(packet *Packet) error {
	slog.Debug("I:A_OPEN", "packet", packet.String())

	transport, err := s.device.Transport()
	if err != nil {
		// The local adb server could not select the source transport. The
		// device is gone (or the server is down); this is not a per-service
		// failure, the whole bridge connection is unusable.
		return fmt.Errorf("%w: %w", ErrDeviceUnavailable, err)
	}

	s.mu.Lock()
	if s.ended {
		s.mu.Unlock()
		_ = transport.Close()
		return ErrLateTransport
	}
	s.transport = transport
	s.mu.Unlock()

	// Send service name to device (discard null byte at end).
	serviceName := packet.Data[:len(packet.Data)-1]
	if _, err := transport.Write(encodeData(serviceName)); err != nil {
		return err
	}

	// Read OKAY or FAIL response.
	reply := make([]byte, 4)
	if _, err := io.ReadFull(transport, reply); err != nil {
		return err
	}

	switch string(reply) {
	case "OKAY":
		slog.Debug("O:A_OKAY")

		// Mark the service as opened before the OKAY reaches the client: a
		// client may close the service as soon as it receives OKAY, and a
		// close racing with this write must not be treated as a failed open
		// (which would report local id 0).
		s.mu.Lock()
		s.opened = true
		s.mu.Unlock()

		if err := s.socket.Write(Assemble(A_OKAY, s.localID, s.remoteID, nil)); err != nil {
			return err
		}

		// Forward device output until the service ends.
		s.forwardFromDevice()
		return nil
	case "FAIL":
		// Read the (unused) error message, then report the failure.
		_, _ = io.ReadFull(transport, make([]byte, 4))
		return errors.New("device returned FAIL")
	default:
		return nil
	}
}

func (s *service) handleOkayPacket(packet *Packet) error {
	slog.Debug("I:A_OKAY", "packet", packet.String())

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.ended || s.transport == nil {
		return nil
	}

	if s.needAck {
		s.needAck = false
		s.ackCond.Signal()
	}

	return nil
}

func (s *service) handleWritePacket(packet *Packet) error {
	slog.Debug("I:A_WRTE", "packet", packet.String())

	s.mu.Lock()
	if s.ended {
		s.mu.Unlock()
		return nil
	}
	transport := s.transport
	s.mu.Unlock()

	if transport == nil {
		// The service is still opening or already gone; a stray WRTE must not
		// tear down the whole device connection.
		return nil
	}

	if len(packet.Data) > 0 {
		if _, err := transport.Write(packet.Data); err != nil {
			// A service-level write failure only closes this service; the
			// device connection may still be usable for other services.
			slog.Debug("Device write failed", "error", err)
			s.End()
			return nil
		}
	}

	slog.Debug("O:A_OKAY")
	return s.socket.Write(Assemble(A_OKAY, s.localID, s.remoteID, nil))
}

func (s *service) handleClosePacket(packet *Packet) error {
	slog.Debug("I:A_CLSE", "packet", packet.String())

	s.mu.Lock()
	ended := s.ended
	s.mu.Unlock()

	if ended {
		return nil
	}

	// End is safe even while the open is still in flight: handleOpenPacket
	// notices s.ended after Transport() returns and closes the transport.
	s.End()
	return nil
}

func (s *service) forwardFromDevice() {
	defer s.End()

	buffer := make([]byte, 65536)
	for {
		s.mu.Lock()
		// Flow control: wait for the client to acknowledge the previous WRTE
		// instead of polling.
		for s.needAck && !s.ended {
			s.ackCond.Wait()
		}
		if s.ended || s.transport == nil {
			s.mu.Unlock()
			return
		}

		maxPayload := s.socket.MaxPayload()
		if maxPayload > uint32(len(buffer)) {
			maxPayload = uint32(len(buffer))
		}
		if maxPayload == 0 {
			s.mu.Unlock()
			return
		}

		transport := s.transport
		s.mu.Unlock()

		n, err := transport.Read(buffer[:maxPayload])
		if err != nil {
			if !errors.Is(err, io.EOF) {
				slog.Debug("Transport read error", "error", err)
			}
			return
		}

		if n == 0 {
			continue
		}

		s.mu.Lock()
		if s.ended || s.transport == nil {
			s.mu.Unlock()
			return
		}

		slog.Debug("O:A_WRTE")
		chunk := make([]byte, n)
		copy(chunk, buffer[:n])
		writePacket := Assemble(A_WRTE, s.localID, s.remoteID, chunk)
		if err := s.socket.Write(writePacket); err != nil {
			s.mu.Unlock()
			return
		}
		s.needAck = true
		s.mu.Unlock()
	}
}

// encodeData encodes data with a length prefix for the ADB protocol.
func encodeData(data []byte) []byte {
	return fmt.Appendf(nil, "%04x%s", len(data), data)
}
