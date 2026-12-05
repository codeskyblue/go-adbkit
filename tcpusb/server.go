package tcpusb

import (
	"fmt"
	"log/slog"
	"net"
	"strings"
	"sync"

	"github.com/codeskyblue/go-adbkit/adb"
)

// Server provides USB devices over TCP using a translating proxy
type Server struct {
	device      *adb.Device
	authHandler AuthHandler
	knownKeys   *keyStore
	listener    net.Listener
	connections []*Socket
	mu          sync.Mutex
	closed      bool
}

// NewServer creates a new TCP-USB bridge server
func NewServer(device *adb.Device, authHandler AuthHandler) *Server {
	return &Server{
		device:      device,
		authHandler: authHandler,
		knownKeys:   newKeyStore(),
		connections: make([]*Socket, 0),
		closed:      false,
	}
}

// SetKnownPublicKeys replaces the set of pre-authorized public keys.
//
// Keys are in the same format as ~/.android/adbkey.pub. A signature made with
// one of these keys is accepted without asking the client for its public key,
// so adb does not report "failed to authenticate" on connect. Keys accepted
// later through the auth handler are remembered for subsequent connections.
func (srv *Server) SetKnownPublicKeys(keys []string) error {
	store := newKeyStore()
	index := 0
	for _, raw := range keys {
		// Accept whole files as well as individual keys; a file may contain
		// one key per line.
		for _, line := range strings.Split(raw, "\n") {
			if strings.TrimSpace(line) == "" {
				continue
			}
			key, err := ParsePublicKey(line)
			if err != nil {
				return fmt.Errorf("known public key %d: %w", index, err)
			}
			store.add(key)
			index++
		}
	}

	srv.mu.Lock()
	srv.knownKeys = store
	srv.mu.Unlock()
	return nil
}

// Listen starts listening on the specified address
func (srv *Server) Listen(address string) error {
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return err
	}

	srv.mu.Lock()
	srv.listener = listener
	srv.mu.Unlock()

	slog.Info("TCP-USB bridge listening", "address", address)
	slog.Info("Connect with", "command", fmt.Sprintf("adb connect %s", address))

	for {
		conn, err := listener.Accept()
		if err != nil {
			srv.mu.Lock()
			closed := srv.closed
			srv.mu.Unlock()

			if closed {
				return nil
			}
			slog.Error("Accept error", "error", err)
			continue
		}

		srv.mu.Lock()
		socket := newSocket(srv.device, conn, srv.authHandler, srv.knownKeys)
		srv.connections = append(srv.connections, socket)
		srv.mu.Unlock()

		go func() {
			defer func() {
				srv.mu.Lock()
				defer srv.mu.Unlock()

				// Skip cleanup if server is already closed
				if srv.closed {
					return
				}

				// Remove from connections
				for i, s := range srv.connections {
					if s == socket {
						srv.connections = append(srv.connections[:i], srv.connections[i+1:]...)
						break
					}
				}
			}()

			if err := socket.Start(); err != nil {
				slog.Debug("Socket closed", "error", err)
			}
		}()
	}
}

// Close closes the server
func (srv *Server) Close() error {
	srv.mu.Lock()

	if srv.closed {
		srv.mu.Unlock()
		return nil
	}

	srv.closed = true

	// Copy connections to avoid holding lock while closing
	connections := make([]*Socket, len(srv.connections))
	copy(connections, srv.connections)
	srv.connections = nil

	listener := srv.listener
	srv.mu.Unlock()

	// Close all connections without holding the lock
	for _, conn := range connections {
		conn.End()
	}

	// Close listener
	if listener != nil {
		return listener.Close()
	}

	return nil
}

// Addr returns the listener address
func (srv *Server) Addr() net.Addr {
	srv.mu.Lock()
	defer srv.mu.Unlock()

	if srv.listener != nil {
		return srv.listener.Addr()
	}
	return nil
}
