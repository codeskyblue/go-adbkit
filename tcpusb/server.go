package tcpusb

import (
	"fmt"
	"log/slog"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/codeskyblue/go-adbkit/adb"
)

const (
	// DefaultHandshakeTimeout bounds how long a freshly accepted connection
	// may take to complete the ADB handshake (CNXN/AUTH).
	DefaultHandshakeTimeout = 10 * time.Second
	// DefaultWriteTimeout bounds a single write to a client. Without it a
	// stalled peer can block service and shutdown paths forever.
	DefaultWriteTimeout = 30 * time.Second
	// DefaultKeepAlivePeriod is the TCP keepalive period for client
	// connections, used to detect half-open peers.
	DefaultKeepAlivePeriod = 30 * time.Second

	minAcceptBackoff = 5 * time.Millisecond
	maxAcceptBackoff = time.Second
)

// ServerOptions tunes the TCP-USB bridge server.
type ServerOptions struct {
	// Serial is the source device serial used in the CNXN banner. When empty
	// the serial is queried once when the server starts accepting.
	Serial string
	// HandshakeTimeout bounds how long a client may take to complete the ADB
	// handshake. Zero means DefaultHandshakeTimeout.
	HandshakeTimeout time.Duration
	// WriteTimeout bounds a single write to a client. Zero means
	// DefaultWriteTimeout.
	WriteTimeout time.Duration
	// KeepAlivePeriod is the TCP keepalive period for client connections.
	// Zero means DefaultKeepAlivePeriod.
	KeepAlivePeriod time.Duration
	// MaxPayload caps the payload the bridge advertises to clients and the
	// largest chunk it forwards from the device to them. Zero means 1 MiB (the
	// ADB maximum); values below 4096 are raised to 4096. A lower cap reduces
	// memory use per streaming service but adds WRTE/OKAY round trips, which
	// costs throughput on links with RTT. Oversized packets sent by a
	// misbehaving client are still accepted up to the ADB maximum; this is not
	// an inbound size limit.
	MaxPayload uint32
	// ShellInterceptor handles shell-like service requests (shell:, shell,v2...
	// and exec:) inside the bridge instead of forwarding them to the device.
	// Nil forwards every service to the device.
	ShellInterceptor *ShellInterceptor
}

// Server provides USB devices over TCP using a translating proxy.
type Server struct {
	device      *adb.Device
	authHandler AuthHandler
	knownKeys   *keyStore
	opts        ServerOptions
	listener    net.Listener
	connections map[*socket]struct{}
	mu          sync.Mutex
	closed      bool
	deviceID    []byte
}

// NewServer creates a new TCP-USB bridge server.
func NewServer(device *adb.Device, authHandler AuthHandler) *Server {
	return NewServerWithOptions(device, authHandler, ServerOptions{})
}

// NewServerWithOptions creates a new TCP-USB bridge server with options.
func NewServerWithOptions(device *adb.Device, authHandler AuthHandler, opts ServerOptions) *Server {
	srv := &Server{
		device:      device,
		authHandler: authHandler,
		knownKeys:   newKeyStore(),
		opts:        opts,
		connections: make(map[*socket]struct{}),
	}
	if opts.Serial != "" {
		srv.SetSerial(opts.Serial)
	}
	return srv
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

// SetSerial sets the source device serial used in the CNXN banner. Setting it
// avoids an adb server round trip when the server starts.
func (srv *Server) SetSerial(serial string) {
	srv.mu.Lock()
	defer srv.mu.Unlock()
	srv.deviceID = buildDeviceID(serial)
}

// Listen starts listening on the specified address.
func (srv *Server) Listen(address string) error {
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return err
	}

	slog.Info("TCP-USB bridge listening", "address", address)
	slog.Info("Connect with", "command", fmt.Sprintf("adb connect %s", listener.Addr().String()))

	return srv.Serve(listener)
}

// Serve accepts connections on listener until the server is closed.
func (srv *Server) Serve(listener net.Listener) error {
	srv.mu.Lock()
	if srv.closed {
		srv.mu.Unlock()
		_ = listener.Close()
		return net.ErrClosed
	}
	srv.listener = listener
	srv.mu.Unlock()

	// Resolve the banner once, before accepting. Real usage sets ServerOptions
	// or calls SetSerial, so this is only a fallback for direct NewServer use.
	srv.resolveSerial()

	backoff := minAcceptBackoff
	for {
		conn, err := listener.Accept()
		if err != nil {
			if srv.isClosed() {
				return nil
			}

			// Transient errors (eg. EMFILE) must not spin the accept loop.
			slog.Warn("Accept error", "error", err, "retry_in", backoff)
			time.Sleep(backoff)
			backoff = min(backoff*2, maxAcceptBackoff)
			continue
		}

		backoff = minAcceptBackoff
		srv.handleConn(conn)
	}
}

func (srv *Server) resolveSerial() {
	srv.mu.Lock()
	resolved := srv.deviceID != nil
	srv.mu.Unlock()
	if resolved || srv.device == nil {
		return
	}

	serial, err := srv.device.Serial()
	if err != nil {
		slog.Warn("Failed to resolve device serial", "error", err)
		serial = "unknown"
	}
	srv.SetSerial(serial)
}

func (srv *Server) handleConn(conn net.Conn) {
	srv.mu.Lock()
	if srv.closed {
		srv.mu.Unlock()
		_ = conn.Close()
		return
	}
	sock := newSocket(srv.device, conn, srv.authHandler, srv.opts, srv.deviceID, srv.knownKeys)
	srv.connections[sock] = struct{}{}
	srv.mu.Unlock()

	go func() {
		defer func() {
			srv.mu.Lock()
			delete(srv.connections, sock)
			srv.mu.Unlock()
		}()

		if err := sock.Start(); err != nil {
			slog.Debug("Socket closed", "error", err)
		}
	}()
}

func (srv *Server) isClosed() bool {
	srv.mu.Lock()
	defer srv.mu.Unlock()
	return srv.closed
}

// Close closes the server.
func (srv *Server) Close() error {
	srv.mu.Lock()

	if srv.closed {
		srv.mu.Unlock()
		return nil
	}
	srv.closed = true

	// Copy connections to avoid holding the lock while closing them.
	connections := make([]*socket, 0, len(srv.connections))
	for sock := range srv.connections {
		connections = append(connections, sock)
	}
	srv.connections = nil

	listener := srv.listener
	srv.mu.Unlock()

	for _, sock := range connections {
		sock.End()
	}

	if listener != nil {
		return listener.Close()
	}
	return nil
}

// Addr returns the listener address.
func (srv *Server) Addr() net.Addr {
	srv.mu.Lock()
	defer srv.mu.Unlock()

	if srv.listener != nil {
		return srv.listener.Addr()
	}
	return nil
}
