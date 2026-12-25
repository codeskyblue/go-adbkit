package tcpusb

import (
	"context"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/codeskyblue/go-adbkit/adb"
)

// ---------------------------------------------------------------------------
// fake adb server
//
// It speaks just enough of the adb host protocol for the bridge's adb.Client:
//
//	<4 hex len><command>  ->  OKAY | FAIL
//
// For host:transport:<serial> it replies OKAY and then expects the service
// name that the bridge wants to open on the device.
// ---------------------------------------------------------------------------

type connectorFunc func(context.Context) (net.Conn, error)

func (f connectorFunc) ConnectionContext(ctx context.Context) (net.Conn, error) {
	return f(ctx)
}

type fakeADBOptions struct {
	serial         string
	transportFail  bool
	transportDelay time.Duration
	failService    string
	// onService is called once the fake device accepted a service. The
	// callback owns conn and must return once it is done.
	onService func(serviceName string, conn net.Conn)
}

type fakeADB struct {
	ln   net.Listener
	opts fakeADBOptions

	mu       sync.Mutex
	conns    []net.Conn
	requests []string
}

func startFakeADB(t *testing.T, opts fakeADBOptions) *fakeADB {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen fake adb: %v", err)
	}

	f := &fakeADB{ln: ln, opts: opts}
	go f.serve()
	t.Cleanup(f.close)
	return f
}

func (f *fakeADB) addr() string { return f.ln.Addr().String() }

func (f *fakeADB) close() {
	_ = f.ln.Close()

	f.mu.Lock()
	conns := append([]net.Conn(nil), f.conns...)
	f.mu.Unlock()

	for _, c := range conns {
		_ = c.Close()
	}
}

func (f *fakeADB) serve() {
	for {
		conn, err := f.ln.Accept()
		if err != nil {
			return
		}
		_ = conn.SetDeadline(time.Now().Add(10 * time.Second))

		f.mu.Lock()
		f.conns = append(f.conns, conn)
		f.mu.Unlock()

		go f.handle(conn)
	}
}

func (f *fakeADB) record(name string) {
	f.mu.Lock()
	f.requests = append(f.requests, name)
	f.mu.Unlock()
}

func (f *fakeADB) requestCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.requests)
}

func (f *fakeADB) requestsSnapshot() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.requests...)
}

func (f *fakeADB) handle(conn net.Conn) {
	defer conn.Close()

	name, err := readHexString(conn)
	if err != nil {
		return
	}
	f.record(name)

	switch {
	case strings.HasPrefix(name, "host:transport:"):
		if f.opts.transportFail {
			_, _ = io.WriteString(conn, "FAIL")
			_ = writeHexString(conn, "device not found")
			return
		}

		if f.opts.transportDelay > 0 {
			time.Sleep(f.opts.transportDelay)
		}
		_, _ = io.WriteString(conn, "OKAY")

		service, err := readHexString(conn)
		if err != nil {
			return
		}
		f.record(service)

		if f.opts.failService != "" && service == f.opts.failService {
			_, _ = io.WriteString(conn, "FAIL")
			_ = writeHexString(conn, "service not found")
			return
		}

		_, _ = io.WriteString(conn, "OKAY")

		// Service connections are long lived, drop the setup deadline.
		_ = conn.SetDeadline(time.Time{})
		if f.opts.onService != nil {
			f.opts.onService(service, conn)
		}

	case strings.Contains(name, ":get-serialno"):
		_, _ = io.WriteString(conn, "OKAY")
		_ = writeHexString(conn, f.opts.serial)

	default:
		_, _ = io.WriteString(conn, "OKAY")
	}
}

func readHexString(r io.Reader) (string, error) {
	var lenBuf [4]byte
	if _, err := io.ReadFull(r, lenBuf[:]); err != nil {
		return "", err
	}

	n, err := strconv.ParseInt(string(lenBuf[:]), 16, 32)
	if err != nil {
		return "", fmt.Errorf("invalid length %q: %w", string(lenBuf[:]), err)
	}
	if n < 0 || n > 1<<20 {
		return "", fmt.Errorf("invalid length %d", n)
	}

	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return "", err
	}
	return string(buf), nil
}

func writeHexString(w io.Writer, s string) error {
	if len(s) > 0xffff {
		return fmt.Errorf("payload too long: %d", len(s))
	}
	_, err := io.WriteString(w, fmt.Sprintf("%04x%s", len(s), s))
	return err
}

// ---------------------------------------------------------------------------
// bridge helpers
// ---------------------------------------------------------------------------

func newTestDevice(fake *fakeADB) *adb.Device {
	client := adb.NewClientWithConnector(connectorFunc(func(ctx context.Context) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", fake.addr())
	}))
	return client.Device(adb.DeviceWithSerial("test-serial"))
}

func startServer(t *testing.T, fake *fakeADB, opts *ServerOptions) (*Server, string) {
	t.Helper()

	device := newTestDevice(fake)

	var srv *Server
	if opts == nil {
		srv = NewServer(device, nil)
	} else {
		srv = NewServerWithOptions(device, nil, *opts)
	}

	go func() {
		if err := srv.Listen("127.0.0.1:0"); err != nil {
			t.Logf("server stopped: %v", err)
		}
	}()
	t.Cleanup(func() { _ = srv.Close() })

	return srv, waitAddr(t, srv)
}

func waitAddr(t *testing.T, srv *Server) string {
	t.Helper()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if addr := srv.Addr(); addr != nil {
			return addr.String()
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("server did not start listening")
	return ""
}

// ---------------------------------------------------------------------------
// raw ADB client (the remote adb server side of the bridge)
// ---------------------------------------------------------------------------

type rawClient struct {
	t      *testing.T
	conn   net.Conn
	reader *PacketReader
	nextID uint32
}

func dialBridge(t *testing.T, addr string) *rawClient {
	t.Helper()

	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("dial bridge: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	return &rawClient{
		t:      t,
		conn:   conn,
		reader: NewPacketReader(conn),
	}
}

func (c *rawClient) send(cmd, arg0, arg1 uint32, data []byte) {
	c.t.Helper()
	if _, err := c.conn.Write(Assemble(cmd, arg0, arg1, data)); err != nil {
		c.t.Fatalf("write packet %s: %v", (&Packet{Command: cmd}).String(), err)
	}
}

func (c *rawClient) read(timeout time.Duration) (*Packet, error) {
	_ = c.conn.SetReadDeadline(time.Now().Add(timeout))
	return c.reader.ReadPacket()
}

func (c *rawClient) mustRead() *Packet {
	c.t.Helper()
	p, err := c.read(3 * time.Second)
	if err != nil {
		c.t.Fatalf("read packet: %v", err)
	}
	return p
}

// handshake performs the ADB auth flow. With the default (nil) auth handler
// the bridge trusts the signature and answers with CNXN. With a custom handler
// it challenges again and expects the public key.
func (c *rawClient) handshake() {
	c.t.Helper()
	c.handshakeWithMax(65536)
}

// handshakeWithMax is handshake with a specific client-advertised max payload,
// returning the CNXN packet the bridge answered with.
func (c *rawClient) handshakeWithMax(maxPayload uint32) *Packet {
	c.t.Helper()

	c.send(A_CNXN, 0x01000001, maxPayload, []byte("host::features=shell_v2\x00"))

	p := c.mustRead()
	if p.Command != A_AUTH || p.Arg0 != AUTH_TOKEN {
		c.t.Fatalf("expected AUTH token, got %s arg0=%d", p.String(), p.Arg0)
	}

	c.send(A_AUTH, AUTH_SIGNATURE, 0, make([]byte, 20))

	p = c.mustRead()
	if p.Command == A_CNXN {
		return p
	}
	if p.Command != A_AUTH || p.Arg0 != AUTH_TOKEN {
		c.t.Fatalf("expected AUTH token after signature, got %s arg0=%d", p.String(), p.Arg0)
	}

	c.send(A_AUTH, AUTH_RSAPUBLICKEY, 0, []byte("fake-public-key\x00"))

	p = c.mustRead()
	if p.Command != A_CNXN {
		c.t.Fatalf("expected CNXN, got %s", p.String())
	}
	return p
}

func (c *rawClient) open(service string) uint32 {
	c.t.Helper()

	c.nextID++
	hostID := c.nextID
	c.send(A_OPEN, hostID, 0, append([]byte(service), 0))

	p := c.mustRead()
	if p.Command != A_OKAY {
		c.t.Fatalf("open %q: expected OKAY, got %s", service, p.String())
	}
	return p.Arg0
}

func (c *rawClient) ack(hostID, deviceID uint32) {
	c.send(A_OKAY, hostID, deviceID, nil)
}
