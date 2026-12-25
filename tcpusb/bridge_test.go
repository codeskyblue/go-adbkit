package tcpusb

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestHandshakeDoesNotQueryADBServer(t *testing.T) {
	fake := startFakeADB(t, fakeADBOptions{serial: "test-serial"})
	_, addr := startServer(t, fake, &ServerOptions{Serial: "test-serial"})

	c := dialBridge(t, addr)
	c.handshake()

	if got := fake.requestCount(); got != 0 {
		t.Fatalf("CNXN handshake queried the adb server %d times: %v", got, fake.requestsSnapshot())
	}
}

func TestAuthTrustsSignatureByDefault(t *testing.T) {
	fake := startFakeADB(t, fakeADBOptions{serial: "test-serial"})
	_, addr := startServer(t, fake, &ServerOptions{Serial: "test-serial"})

	c := dialBridge(t, addr)
	c.send(A_CNXN, 0x01000001, 65536, []byte("host::\x00"))

	if p := c.mustRead(); p.Command != A_AUTH || p.Arg0 != AUTH_TOKEN {
		t.Fatalf("expected AUTH token, got %s", p.String())
	}

	c.send(A_AUTH, AUTH_SIGNATURE, 0, make([]byte, 20))

	// Without an AuthHandler the signature is trusted: CNXN comes back
	// immediately, exactly like a device that already knows the host key. This
	// is what keeps `adb connect` from reporting "failed to authenticate".
	if p := c.mustRead(); p.Command != A_CNXN {
		t.Fatalf("expected CNXN right after signature, got %s", p.String())
	}
}

func TestHandshakeAdvertisesMaxPayload(t *testing.T) {
	fake := startFakeADB(t, fakeADBOptions{serial: "test-serial"})

	tests := []struct {
		name   string
		option uint32
		want   uint32
	}{
		// Modern adb advertises 1 MiB. Accepting it keeps the number of
		// WRTE/OKAY round trips low on links with latency.
		{"default", 0, maxPacketDataSize},
		{"configured", 150000, 150000},
		{"below-floor", 100, defaultMaxPayload},
		// Never negotiate above what PacketReader will accept.
		{"above-max", 8 << 20, maxPacketDataSize},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, addr := startServer(t, fake, &ServerOptions{
				Serial:     "test-serial",
				MaxPayload: tc.option,
			})

			c := dialBridge(t, addr)
			p := c.handshakeWithMax(1 << 20)
			if p.Arg1 != tc.want {
				t.Fatalf("advertised max payload = %d, want %d", p.Arg1, tc.want)
			}
		})
	}
}

func TestForwardFromDeviceHonoursMaxPayload(t *testing.T) {
	const total = 3 << 20

	payload := make([]byte, total)
	for i := range payload {
		payload[i] = byte(i % 251)
	}

	tests := []struct {
		name        string
		option      uint32
		clientMax   uint32
		wantCeiling uint32
		wantGrowth  bool
	}{
		// The bridge grows its read buffer up to the client's advertised max.
		{"client-cap", 0, 200000, 200000, true},
		// The configured cap binds even when the client allows more.
		{"server-cap", 65535, 1 << 20, 65535, false},
		// Never send more than a small client accepts.
		{"client-below-default", 0, 4096, 4096, false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fake := startFakeADB(t, fakeADBOptions{
				serial: "test-serial",
				onService: func(_ string, conn net.Conn) {
					_, _ = conn.Write(payload)
				},
			})
			_, addr := startServer(t, fake, &ServerOptions{
				Serial:     "test-serial",
				MaxPayload: tc.option,
			})

			c := dialBridge(t, addr)
			c.handshakeWithMax(tc.clientMax)

			deviceID := c.open("shell:cat")
			received := make([]byte, 0, total)
			var largest int
			for len(received) < total {
				p := c.mustRead()
				if p.Command != A_WRTE {
					t.Fatalf("expected WRTE, got %s", p.String())
				}
				if len(p.Data) > int(tc.wantCeiling) {
					t.Fatalf("WRTE payload %d exceeds the negotiated ceiling %d", len(p.Data), tc.wantCeiling)
				}
				if len(p.Data) > largest {
					largest = len(p.Data)
				}
				received = append(received, p.Data...)
				c.ack(c.nextID, deviceID)
			}

			if !bytes.Equal(received, payload) {
				t.Fatal("forwarded payload differs from device output")
			}
			// A full read past the initial 64 KiB buffer proves the growth
			// path runs. Requiring the exact ceiling would depend on TCP read
			// sizes rather than on bridge behaviour.
			if tc.wantGrowth && largest <= 64*1024 {
				t.Fatalf("read buffer never grew past the initial 64 KiB (largest WRTE = %d)", largest)
			}
		})
	}
}

func TestServiceOpenFailureClosesConnection(t *testing.T) {
	fake := startFakeADB(t, fakeADBOptions{
		serial:        "test-serial",
		transportFail: true,
	})
	_, addr := startServer(t, fake, &ServerOptions{Serial: "test-serial"})

	c := dialBridge(t, addr)
	c.handshake()

	c.send(A_OPEN, 1, 0, []byte("shell:id\x00"))

	p := c.mustRead()
	if p.Command != A_CLSE {
		t.Fatalf("expected CLSE for failed open, got %s", p.String())
	}
	if p.Arg0 != 0 {
		t.Fatalf("failed open must use local id 0, got %d", p.Arg0)
	}

	// The whole bridge connection must go away so the remote adb server
	// removes the transport and a later `adb connect` can start over.
	_, err := c.read(2 * time.Second)
	if err == nil {
		t.Fatal("expected connection to be closed after device loss")
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		t.Fatal("connection stayed open after device loss (read timed out)")
	}
}

func TestIdleConnectionStaysOpen(t *testing.T) {
	fake := startFakeADB(t, fakeADBOptions{
		serial: "test-serial",
		onService: func(name string, conn net.Conn) {
			_, _ = io.WriteString(conn, "idle-ok")
			_, _ = io.Copy(io.Discard, conn)
		},
	})
	_, addr := startServer(t, fake, &ServerOptions{Serial: "test-serial"})

	c := dialBridge(t, addr)
	c.handshake()

	// An idle adb transport is normal; the bridge must not reap it.
	time.Sleep(300 * time.Millisecond)

	deviceID := c.open("shell:idle")
	p := c.mustRead()
	if p.Command != A_WRTE || string(p.Data) != "idle-ok" {
		t.Fatalf("expected data after idle period, got %s %q", p.String(), p.Data)
	}
	c.ack(c.nextID, deviceID)
}

func TestHandshakeTimeoutClosesSilentClient(t *testing.T) {
	fake := startFakeADB(t, fakeADBOptions{serial: "test-serial"})
	_, addr := startServer(t, fake, &ServerOptions{
		Serial:           "test-serial",
		HandshakeTimeout: 100 * time.Millisecond,
	})

	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()

	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))

	start := time.Now()
	if _, err := conn.Read(make([]byte, 1)); err == nil {
		t.Fatal("expected bridge to close the silent connection")
	} else {
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			t.Fatal("bridge did not close the silent connection in time")
		}
	}

	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("handshake timeout took %v", elapsed)
	}
}

func TestServerResolvesSerialOnceWithoutOptions(t *testing.T) {
	fake := startFakeADB(t, fakeADBOptions{serial: "test-serial"})
	_, addr := startServer(t, fake, nil)

	c := dialBridge(t, addr)
	c.handshake()

	deadline := time.Now().Add(2 * time.Second)
	for fake.requestCount() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}

	if got := fake.requestCount(); got != 1 {
		t.Fatalf("expected one serial lookup, got %d: %v", got, fake.requestsSnapshot())
	}

	// The resolved banner is cached: later connections must not query again.
	second := dialBridge(t, addr)
	second.handshake()
	time.Sleep(100 * time.Millisecond)

	if got := fake.requestCount(); got != 1 {
		t.Fatalf("serial was queried per connection: %d: %v", got, fake.requestsSnapshot())
	}
}

func TestConcurrentServices(t *testing.T) {
	const n = 64

	fake := startFakeADB(t, fakeADBOptions{
		serial: "test-serial",
		onService: func(name string, conn net.Conn) {
			_, _ = io.WriteString(conn, "data:"+name)
			_, _ = io.Copy(io.Discard, conn)
		},
	})
	_, addr := startServer(t, fake, &ServerOptions{Serial: "test-serial"})

	c := dialBridge(t, addr)
	c.handshake()

	for i := 0; i < n; i++ {
		c.nextID++
		service := fmt.Sprintf("shell:svc-%d", i)
		c.send(A_OPEN, c.nextID, 0, append([]byte(service), 0))
	}

	hostByDevice := make(map[uint32]uint32, n)
	seen := make(map[uint32]struct{}, n)

	deadline := time.Now().Add(10 * time.Second)
	for len(seen) < n {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for services: got %d/%d", len(seen), n)
		}

		p, err := c.read(3 * time.Second)
		if err != nil {
			t.Fatalf("read: %v (got %d/%d)", err, len(seen), n)
		}

		switch p.Command {
		case A_OKAY:
			hostByDevice[p.Arg0] = p.Arg1
		case A_WRTE:
			hostID, ok := hostByDevice[p.Arg0]
			if !ok {
				t.Fatalf("WRTE for device %d before OKAY", p.Arg0)
			}
			if !strings.HasPrefix(string(p.Data), "data:shell:svc-") {
				t.Fatalf("unexpected payload %q", p.Data)
			}
			seen[p.Arg0] = struct{}{}
			c.ack(hostID, p.Arg0)
		default:
			t.Fatalf("unexpected packet %s", p.String())
		}
	}
}

func TestServiceFailureDoesNotCloseConnection(t *testing.T) {
	fake := startFakeADB(t, fakeADBOptions{
		serial:      "test-serial",
		failService: "shell:broken",
		onService: func(name string, conn net.Conn) {
			_, _ = io.WriteString(conn, "ok:"+name)
			_, _ = io.Copy(io.Discard, conn)
		},
	})
	_, addr := startServer(t, fake, &ServerOptions{Serial: "test-serial"})

	c := dialBridge(t, addr)
	c.handshake()

	// A device-side FAIL only closes the service, not the device connection.
	c.nextID++
	hostID := c.nextID
	c.send(A_OPEN, hostID, 0, []byte("shell:broken\x00"))
	p := c.mustRead()
	if p.Command != A_CLSE || p.Arg0 != 0 || p.Arg1 != hostID {
		t.Fatalf("expected CLSE(0, %d), got %s arg0=%d arg1=%d", hostID, p.String(), p.Arg0, p.Arg1)
	}

	deviceID := c.open("shell:fine")
	p = c.mustRead()
	if p.Command != A_WRTE || string(p.Data) != "ok:shell:fine" {
		t.Fatalf("expected second service to work, got %s %q", p.String(), p.Data)
	}
	c.ack(c.nextID, deviceID)
}

func TestClientDisconnectDuringSlowOpen(t *testing.T) {
	fake := startFakeADB(t, fakeADBOptions{
		serial:         "test-serial",
		transportDelay: 200 * time.Millisecond,
		onService: func(name string, conn net.Conn) {
			_, _ = io.WriteString(conn, "ok:"+name)
			_, _ = io.Copy(io.Discard, conn)
		},
	})
	_, addr := startServer(t, fake, &ServerOptions{Serial: "test-serial"})

	first := dialBridge(t, addr)
	first.handshake()

	// Open a service, then vanish while the source transport is still being
	// selected. The late transport must be discarded, not leak or wedge the
	// server for other clients.
	first.nextID++
	first.send(A_OPEN, first.nextID, 0, []byte("shell:slow\x00"))
	_ = first.conn.Close()

	time.Sleep(400 * time.Millisecond)

	second := dialBridge(t, addr)
	second.handshake()

	deviceID := second.open("shell:after")
	p := second.mustRead()
	if p.Command != A_WRTE || string(p.Data) != "ok:shell:after" {
		t.Fatalf("expected server to keep working, got %s %q", p.String(), p.Data)
	}
	second.ack(second.nextID, deviceID)
}

func TestStrayServicePacketsDoNotCloseConnection(t *testing.T) {
	fake := startFakeADB(t, fakeADBOptions{
		serial: "test-serial",
		onService: func(name string, conn net.Conn) {
			_, _ = io.WriteString(conn, "ok:"+name)
			_, _ = io.Copy(io.Discard, conn)
		},
	})
	_, addr := startServer(t, fake, &ServerOptions{Serial: "test-serial"})

	c := dialBridge(t, addr)
	c.handshake()

	// Packets for a service that never existed must be ignored.
	c.send(A_OKAY, 1, 1, nil)
	c.send(A_WRTE, 1, 1, []byte("stray"))
	c.send(A_CLSE, 1, 1, nil)

	deviceID := c.open("shell:stray")
	p := c.mustRead()
	if p.Command != A_WRTE || string(p.Data) != "ok:shell:stray" {
		t.Fatalf("expected connection to survive stray packets, got %s %q", p.String(), p.Data)
	}
	c.ack(c.nextID, deviceID)
}

func TestConcurrentClients(t *testing.T) {
	fake := startFakeADB(t, fakeADBOptions{
		serial: "test-serial",
		onService: func(name string, conn net.Conn) {
			_, _ = io.WriteString(conn, "ok:"+name)
			_, _ = io.Copy(io.Discard, conn)
		},
	})
	_, addr := startServer(t, fake, &ServerOptions{Serial: "test-serial"})

	const clients = 32
	for i := 0; i < clients; i++ {
		i := i
		t.Run(fmt.Sprintf("client-%d", i), func(t *testing.T) {
			t.Parallel()

			c := dialBridge(t, addr)
			c.handshake()

			service := fmt.Sprintf("shell:client-%d", i)
			deviceID := c.open(service)

			p := c.mustRead()
			if p.Command != A_WRTE || string(p.Data) != "ok:"+service {
				t.Fatalf("expected %q, got %s %q", "ok:"+service, p.String(), p.Data)
			}
			c.ack(c.nextID, deviceID)
		})
	}
}

func TestServerCloseWithActiveServices(t *testing.T) {
	fake := startFakeADB(t, fakeADBOptions{
		serial: "test-serial",
		onService: func(name string, conn net.Conn) {
			_, _ = io.WriteString(conn, "blocked")
			_, _ = io.Copy(io.Discard, conn)
		},
	})
	srv, addr := startServer(t, fake, &ServerOptions{Serial: "test-serial"})

	const clients = 16
	for i := 0; i < clients; i++ {
		c := dialBridge(t, addr)
		c.handshake()
		// Do not ACK the WRTE: services stay in flight while Close runs.
		c.open("shell:block")
	}

	done := make(chan struct{})
	go func() {
		_ = srv.Close()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Server.Close blocked with active connections")
	}
}

func TestServiceWriteAndClose(t *testing.T) {
	fake := startFakeADB(t, fakeADBOptions{
		serial: "test-serial",
		onService: func(name string, conn net.Conn) {
			// Echo whatever the bridge writes back with an "echo:" prefix.
			buf := make([]byte, 1024)
			for {
				n, err := conn.Read(buf)
				if err != nil {
					return
				}
				_, _ = io.WriteString(conn, "echo:"+string(buf[:n]))
			}
		},
	})
	_, addr := startServer(t, fake, &ServerOptions{Serial: "test-serial"})

	c := dialBridge(t, addr)
	c.handshake()

	// Open a service manually so we keep the host id for the WRTE.
	c.nextID++
	hostID := c.nextID
	c.send(A_OPEN, hostID, 0, []byte("shell:echo\x00"))
	p := c.mustRead()
	if p.Command != A_OKAY {
		t.Fatalf("open: expected OKAY, got %s", p.String())
	}
	deviceID := p.Arg0

	// Client -> device data must reach the device and be acknowledged.
	c.send(A_WRTE, hostID, deviceID, []byte("ping"))

	var gotAck, gotEcho bool
	deadline := time.Now().Add(3 * time.Second)
	for !gotAck || !gotEcho {
		if time.Now().After(deadline) {
			t.Fatalf("timed out: ack=%v echo=%v", gotAck, gotEcho)
		}
		p, err := c.read(time.Second)
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		switch p.Command {
		case A_OKAY:
			gotAck = true
		case A_WRTE:
			if string(p.Data) == "echo:ping" {
				gotEcho = true
				c.ack(hostID, deviceID)
			}
		default:
			t.Fatalf("unexpected packet: %s", p.String())
		}
	}

	// Client-initiated close must end the service and be echoed back.
	c.send(A_CLSE, hostID, deviceID, nil)
	if p := c.mustRead(); p.Command != A_CLSE || p.Arg0 != deviceID || p.Arg1 != hostID {
		t.Fatalf("expected CLSE(%d, %d), got %s", deviceID, hostID, p.String())
	}

	// Closing one service must not tear down the whole connection.
	secondDeviceID := c.open("shell:second")
	c.send(A_WRTE, c.nextID, secondDeviceID, []byte("again"))
	for {
		p, err := c.read(2 * time.Second)
		if err != nil {
			t.Fatalf("second service read: %v", err)
		}
		if p.Command == A_WRTE && string(p.Data) == "echo:again" {
			c.ack(c.nextID, secondDeviceID)
			break
		}
	}
}

func TestSyncPacket(t *testing.T) {
	fake := startFakeADB(t, fakeADBOptions{serial: "test-serial"})
	_, addr := startServer(t, fake, &ServerOptions{Serial: "test-serial"})

	c := dialBridge(t, addr)
	c.handshake()

	c.send(A_SYNC, 1, 1, nil)
	if p := c.mustRead(); p.Command != A_SYNC {
		t.Fatalf("expected SYNC, got %s", p.String())
	}
}

func TestDefaultConfig(t *testing.T) {
	cfg := DefaultConfig()
	if cfg.Port != 6174 || cfg.ADBHost != "127.0.0.1" || cfg.ADBPort != 5037 {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}
	if cfg.AuthHandler != nil {
		t.Fatal("default AuthHandler must be nil (trust any host key)")
	}

	bridge := NewBridge("test-serial")
	if bridge.Serial != "test-serial" || bridge.Logger == nil {
		t.Fatalf("unexpected bridge: %+v", bridge)
	}
	if bridge.Config.Port != 6174 {
		t.Fatalf("NewBridge did not apply defaults: %+v", bridge.Config)
	}
}

func TestDefaultKnownPublicKeys(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("os.UserHomeDir does not use HOME on Windows")
	}

	home := t.TempDir()
	t.Setenv("HOME", home)

	if got := defaultKnownPublicKeys(); got != nil {
		t.Fatalf("defaultKnownPublicKeys() = %v, want nil without adbkey.pub", got)
	}

	key := encodeTestPublicKey(t, &newTestKey(t).PublicKey, "test", 65537)
	dir := filepath.Join(home, ".android")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "adbkey.pub"), []byte(key+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	got := defaultKnownPublicKeys()
	if !slices.Equal(got, []string{key}) {
		t.Fatalf("defaultKnownPublicKeys() = %q, want [%q]", got, key)
	}
}

func TestBridgeKnownPublicKeys(t *testing.T) {
	bridge := NewBridge("serial")

	explicit := []string{"key-a", "key-b"}
	bridge.Config.KnownPublicKeys = explicit
	if got := bridge.knownPublicKeys(); !slices.Equal(got, explicit) {
		t.Errorf("knownPublicKeys() = %v, want %v", got, explicit)
	}

	// An empty, non-nil slice disables the default key lookup.
	bridge.Config.KnownPublicKeys = []string{}
	if got := bridge.knownPublicKeys(); len(got) != 0 {
		t.Errorf("knownPublicKeys() = %v, want empty", got)
	}
}

func TestBridgeStartWithServer(t *testing.T) {
	bridge := NewBridge("serial")
	bridge.Config.Port = 0
	bridge.Config.KnownPublicKeys = []string{}

	server, err := bridge.StartWithServer()
	if err != nil {
		t.Fatalf("StartWithServer() error = %v", err)
	}
	if server == nil {
		t.Fatal("StartWithServer() returned a nil server")
	}

	t.Cleanup(func() { server.Close() })

	deadline := time.Now().Add(2 * time.Second)
	for server.Addr() == nil && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if server.Addr() == nil {
		t.Fatal("server never started listening")
	}
}

func TestBridgeEmuConsolePort(t *testing.T) {
	tests := []struct {
		name        string
		serial      string
		adbHost     string
		consoleHost string
		consolePort int
		want        int
	}{
		{name: "derive from emulator serial", serial: "emulator-5554", want: 5554},
		{name: "non emulator serial", serial: "physical-serial", want: 0},
		{name: "invalid emulator serial", serial: "emulator-abc", want: 0},
		{name: "explicit override", serial: "physical-serial", consolePort: 5580, want: 5580},
		{name: "explicit disable", serial: "emulator-5554", consolePort: -1, want: -1},
		{name: "remote adb host disables auto interception", serial: "emulator-5554", adbHost: "10.0.0.5", want: 0},
		{name: "remote adb host ignores port without console host", serial: "emulator-5554", adbHost: "10.0.0.5", consolePort: 5580, want: 0},
		{name: "remote adb host with console host", serial: "emulator-5554", adbHost: "10.0.0.5", consoleHost: "10.0.0.5", want: 5554},
		{name: "remote adb host with console host and port", serial: "physical-serial", adbHost: "10.0.0.5", consoleHost: "10.0.0.5", consolePort: 5580, want: 5580},
		{name: "localhost adb host", serial: "emulator-5554", adbHost: "localhost", want: 5554},
		{name: "ipv6 loopback adb host", serial: "emulator-5554", adbHost: "::1", want: 5554},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			bridge := NewBridge(tc.serial)
			bridge.Config.ConsolePort = tc.consolePort
			bridge.Config.ConsoleHost = tc.consoleHost
			if tc.adbHost != "" {
				bridge.Config.ADBHost = tc.adbHost
			}
			if got := bridge.emuConsolePort(); got != tc.want {
				t.Fatalf("emuConsolePort() = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestBridgeNewServerConfiguresEmuInterceptor(t *testing.T) {
	bridge := NewBridge("emulator-5554")
	bridge.Config.KnownPublicKeys = []string{}

	srv, err := bridge.newServer()
	if err != nil {
		t.Fatalf("newServer() error = %v", err)
	}
	if srv.opts.ShellInterceptor == nil {
		t.Fatal("emulator serial should configure a shell interceptor")
	}
	if _, ok := srv.opts.ShellInterceptor.lookup("emu"); !ok {
		t.Fatal("emu handler was not registered")
	}

	bridge = NewBridge("physical-serial")
	bridge.Config.KnownPublicKeys = []string{}
	srv, err = bridge.newServer()
	if err != nil {
		t.Fatalf("newServer() error = %v", err)
	}
	if srv.opts.ShellInterceptor != nil {
		t.Fatal("non-emulator serial should not configure a shell interceptor")
	}

	bridge = NewBridge("physical-serial")
	bridge.Config.KnownPublicKeys = []string{}
	bridge.Config.ConsolePort = 5580
	srv, err = bridge.newServer()
	if err != nil {
		t.Fatalf("newServer() error = %v", err)
	}
	if srv.opts.ShellInterceptor == nil {
		t.Fatal("explicit console port should configure a shell interceptor")
	}

	bridge = NewBridge("emulator-5554")
	bridge.Config.KnownPublicKeys = []string{}
	bridge.Config.ADBHost = "192.168.1.100"
	srv, err = bridge.newServer()
	if err != nil {
		t.Fatalf("newServer() error = %v", err)
	}
	if srv.opts.ShellInterceptor != nil {
		t.Fatal("remote ADB host must not auto-enable emu interception")
	}
}

func TestBridgeNewServerInvalidKey(t *testing.T) {
	bridge := NewBridge("serial")
	bridge.Config.KnownPublicKeys = []string{"not-a-valid-public-key"}

	if _, err := bridge.newServer(); err == nil {
		t.Fatal("newServer() should reject an invalid known public key")
	}
}
