package adb

import (
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
)

// errFakeConnDone tells the fake server to close the connection after the
// current service command has been handled.
var errFakeConnDone = errors.New("fake adb connection done")

// fakeHostHandler fully handles one host:* command, including writing the
// OKAY/FAIL status and any length-prefixed payload.
type fakeHostHandler func(conn net.Conn, cmd string) error

// fakeTransportHandler handles one service command sent after the
// host:transport handshake.
type fakeTransportHandler func(conn net.Conn, cmd string) error

// fakeADBServer is a minimal adb server for integration-style unit tests. It
// speaks just enough of the protocol to exercise the client and device paths.
type fakeADBServer struct {
	ln net.Listener

	mu        sync.RWMutex
	host      fakeHostHandler
	transport fakeTransportHandler
	handshake func(conn net.Conn) error
}

// newFakeADBServer starts a server that answers every host command with
// OKAY and an empty payload, and every service command with OKAY.
func newFakeADBServer(t *testing.T) *fakeADBServer {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("fake adb server listen: %v", err)
	}

	s := &fakeADBServer{
		ln: ln,
		host: func(conn net.Conn, cmd string) error {
			return fakeWritePayload(conn, "")
		},
		transport: func(conn net.Conn, cmd string) error {
			return fakeWriteStatus(conn, StatusOkay)
		},
		handshake: func(conn net.Conn) error {
			return fakeWriteStatus(conn, StatusOkay)
		},
	}
	t.Cleanup(func() { ln.Close() })

	go s.acceptLoop()
	return s
}

func (s *fakeADBServer) acceptLoop() {
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		go s.serveConn(conn)
	}
}

func (s *fakeADBServer) setHost(handler fakeHostHandler) {
	s.mu.Lock()
	s.host = handler
	s.mu.Unlock()
}

func (s *fakeADBServer) setTransport(handler fakeTransportHandler) {
	s.mu.Lock()
	s.transport = handler
	s.mu.Unlock()
}

// setHandshake overrides the device-selection (host:transport:*) reply.
func (s *fakeADBServer) setHandshake(handler func(conn net.Conn) error) {
	s.mu.Lock()
	s.handshake = handler
	s.mu.Unlock()
}

func (s *fakeADBServer) handshakeHandler() func(conn net.Conn) error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.handshake
}

func (s *fakeADBServer) hostHandler() fakeHostHandler {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.host
}

func (s *fakeADBServer) transportHandler() fakeTransportHandler {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.transport
}

// client returns a Client connected to this fake server.
func (s *fakeADBServer) client() *Client {
	return NewClientWithConnector(dialConnector{addr: s.ln.Addr().String()})
}

func (s *fakeADBServer) serveConn(conn net.Conn) {
	defer conn.Close()

	for {
		cmd, err := readADBMessage(conn)
		if err != nil {
			return
		}

		if strings.HasPrefix(cmd, "host:transport") {
			// Device selection: OKAY, then switch to service mode.
			if err := s.handshakeHandler()(conn); err != nil {
				return
			}
			s.serveTransport(conn)
			return
		}

		if err := s.hostHandler()(conn, cmd); err != nil {
			return
		}
	}
}

func (s *fakeADBServer) serveTransport(conn net.Conn) {
	for {
		cmd, err := readADBMessage(conn)
		if err != nil {
			return
		}
		if err := s.transportHandler()(conn, cmd); err != nil {
			return
		}
	}
}

func fakeWriteStatus(conn net.Conn, status string) error {
	_, err := conn.Write([]byte(status))
	return err
}

// fakeWritePayload writes OKAY followed by a length-prefixed payload.
func fakeWritePayload(conn net.Conn, payload string) error {
	if err := fakeWriteStatus(conn, StatusOkay); err != nil {
		return err
	}
	_, err := fmt.Fprintf(conn, "%04x%s", len(payload), payload)
	return err
}

// fakeWriteFail writes FAIL followed by a length-prefixed error message.
func fakeWriteFail(conn net.Conn, message string) error {
	if err := fakeWriteStatus(conn, StatusFail); err != nil {
		return err
	}
	_, err := fmt.Fprintf(conn, "%04x%s", len(message), message)
	return err
}

// fakeWriteLengthPrefixed writes only the length-prefixed payload, used by
// service commands whose status was written separately.
func fakeWriteLengthPrefixed(conn net.Conn, payload string) error {
	_, err := fmt.Fprintf(conn, "%04x%s", len(payload), payload)
	return err
}

// fakeShellHandler answers every shell:* command with the given output and
// then closes the connection.
func fakeShellHandler(output string) fakeTransportHandler {
	return func(conn net.Conn, cmd string) error {
		if !strings.HasPrefix(cmd, "shell:") {
			return fmt.Errorf("unexpected service command %q", cmd)
		}
		if err := fakeWriteStatus(conn, StatusOkay); err != nil {
			return err
		}
		if _, err := io.WriteString(conn, output); err != nil {
			return err
		}
		return errFakeConnDone
	}
}

// fakeShellMapHandler answers shell:* commands by looking up the command in a
// map, closing the connection after each response.
func fakeShellMapHandler(responses map[string]string) fakeTransportHandler {
	return func(conn net.Conn, cmd string) error {
		output, ok := responses[cmd]
		if !ok {
			return fmt.Errorf("unexpected shell command %q", cmd)
		}
		if err := fakeWriteStatus(conn, StatusOkay); err != nil {
			return err
		}
		if _, err := io.WriteString(conn, output); err != nil {
			return err
		}
		return errFakeConnDone
	}
}
