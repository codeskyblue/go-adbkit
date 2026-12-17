package tcpusb

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// ---------------------------------------------------------------------------
// fake emulator console
// ---------------------------------------------------------------------------

type fakeConsole struct {
	ln      net.Listener
	token   string
	respond func(command string) string
	delay   time.Duration

	mu         sync.Mutex
	authTokens []string
	commands   []string
}

func startFakeConsole(t *testing.T, token string, respond func(command string) string) *fakeConsole {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen fake console: %v", err)
	}

	f := &fakeConsole{ln: ln, token: token, respond: respond}
	go f.serve()
	t.Cleanup(func() { _ = ln.Close() })
	return f
}

func (f *fakeConsole) port() int {
	return f.ln.Addr().(*net.TCPAddr).Port
}

func (f *fakeConsole) serve() {
	for {
		conn, err := f.ln.Accept()
		if err != nil {
			return
		}
		go f.handle(conn)
	}
}

func (f *fakeConsole) handle(conn net.Conn) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))

	if f.token != "" {
		_, _ = io.WriteString(conn, "Android Console: Authentication required\r\n"+
			"Android Console: type 'auth <auth_token>' to authenticate\r\n"+
			"OK\r\n")
	} else {
		_, _ = io.WriteString(conn, "Android console: type 'help' for a list of commands\r\nOK\r\n")
	}

	reader := bufio.NewReader(conn)
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")

		switch {
		case strings.HasPrefix(line, "auth "):
			token := strings.TrimPrefix(line, "auth ")
			f.mu.Lock()
			f.authTokens = append(f.authTokens, token)
			f.mu.Unlock()

			if f.token != "" && token != f.token {
				_, _ = io.WriteString(conn, "KO: authentication failed\r\n")
				return
			}
			_, _ = io.WriteString(conn, "Android Console: type 'help' for a list of commands\r\nOK\r\n")
		case line == "quit":
			return
		default:
			f.mu.Lock()
			f.commands = append(f.commands, line)
			f.mu.Unlock()

			if f.delay > 0 {
				time.Sleep(f.delay)
			}
			reply := "OK\r\n"
			if f.respond != nil {
				reply = f.respond(line)
			}
			if _, err := io.WriteString(conn, reply); err != nil {
				return
			}
		}
	}
}

func (f *fakeConsole) snapshot() (authTokens, commands []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.authTokens...), append([]string(nil), f.commands...)
}

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

func writeTokenFile(t *testing.T, token string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(path, []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func startInterceptServer(t *testing.T, fake *fakeADB, interceptor *ShellInterceptor) string {
	t.Helper()
	_, addr := startServer(t, fake, &ServerOptions{
		Serial:           "emulator-5554",
		ShellInterceptor: interceptor,
	})
	return addr
}

// readServiceOutput collects WRTE payloads until CLSE, acknowledging each one.
func readServiceOutput(t *testing.T, c *rawClient, deviceID uint32) []byte {
	t.Helper()

	var out bytes.Buffer
	deadline := time.Now().Add(3 * time.Second)
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			t.Fatal("timed out waiting for service output")
		}
		p, err := c.read(remaining)
		if err != nil {
			t.Fatalf("read service packet: %v", err)
		}
		switch p.Command {
		case A_WRTE:
			out.Write(p.Data)
			c.ack(p.Arg1, p.Arg0)
		case A_CLSE:
			return out.Bytes()
		default:
			t.Fatalf("unexpected packet: %s", p.String())
		}
	}
}

type shellV2Frame struct {
	id      byte
	payload []byte
}

func parseShellV2Frames(t *testing.T, data []byte) []shellV2Frame {
	t.Helper()

	var frames []shellV2Frame
	for len(data) > 0 {
		if len(data) < 5 {
			t.Fatalf("truncated shell v2 frame header: %x", data)
		}
		id := data[0]
		n := int(binary.LittleEndian.Uint32(data[1:5]))
		if n < 0 || len(data) < 5+n {
			t.Fatalf("truncated shell v2 frame payload: id=%d len=%d have=%d", id, n, len(data)-5)
		}
		frames = append(frames, shellV2Frame{id: id, payload: append([]byte(nil), data[5:5+n]...)})
		data = data[5+n:]
	}
	return frames
}

// ---------------------------------------------------------------------------
// parsing and dispatch tests
// ---------------------------------------------------------------------------

func TestParseShellService(t *testing.T) {
	tests := []struct {
		service string
		ok      bool
		command string
		v2      bool
		pty     bool
	}{
		{service: "shell:emu geo fix 1 2", ok: true, command: "emu geo fix 1 2"},
		{service: "shell,v2,TERM=xterm-256color,raw:emu avd name", ok: true, command: "emu avd name", v2: true},
		{service: "shell,v2:emu avd name", ok: true, command: "emu avd name", v2: true},
		{service: "shell,v2,pty:emu avd name", ok: true, command: "emu avd name", v2: true, pty: true},
		{service: "shell,pty,v2:emu avd name", ok: true, command: "emu avd name", v2: true, pty: true},
		{service: "shell,raw:emu avd name", ok: true, command: "emu avd name"},
		{service: "exec:emu avd name", ok: true, command: "emu avd name"},
		{service: "sync:", ok: false},
		{service: "reverse:forward:tcp:1;tcp:2", ok: false},
		{service: "shell", ok: false},
	}

	for _, tc := range tests {
		target, ok := parseShellService(tc.service)
		if ok != tc.ok {
			t.Errorf("parseShellService(%q) ok = %v, want %v", tc.service, ok, tc.ok)
			continue
		}
		if !ok {
			continue
		}
		if target.command != tc.command || target.v2 != tc.v2 || target.pty != tc.pty {
			t.Errorf("parseShellService(%q) = {%q v2=%v pty=%v}, want {%q v2=%v pty=%v}",
				tc.service, target.command, target.v2, target.pty, tc.command, tc.v2, tc.pty)
		}
	}
}

func TestShellInterceptorCommandMatching(t *testing.T) {
	i := NewShellInterceptor()
	called := 0
	i.Register("emu", func(ctx context.Context, args string, out *ShellOutput) error {
		called++
		return nil
	})

	if _, _, ok := i.matchShell("emu geo fix 1 2"); !ok {
		t.Fatal("emu geo fix did not match")
	}
	if _, _, ok := i.matchShell("  emu"); !ok {
		t.Fatal("leading whitespace prevented match")
	}
	if _, _, ok := i.matchShell("emulator-5554"); ok {
		t.Fatal("emulator-5554 must not match emu")
	}
	if _, _, ok := i.matchShell("echo emu"); ok {
		t.Fatal("echo emu must not match emu")
	}

	_, args, _ := i.matchShell(`emu sms send 123 'hello world'`)
	if args != `sms send 123 'hello world'` {
		t.Fatalf("quoted args = %q", args)
	}
	_, args, _ = i.matchShell(`emu sms send 123 hello\ world`)
	if args != `sms send 123 hello\ world` {
		t.Fatalf("backslash-escaped args = %q", args)
	}
	if called != 0 {
		t.Fatalf("matchShell ran handler %d times", called)
	}
}

// ---------------------------------------------------------------------------
// intercepted emu command tests
// ---------------------------------------------------------------------------

func TestReadConsoleReply(t *testing.T) {
	tests := []struct {
		reply string
		ok    bool
		err   error
	}{
		{reply: "output\r\nOK\r\n", ok: true},
		{reply: "KO: failed\r\n"},
		{reply: "", err: io.EOF},
		{reply: "partial output\n", err: io.EOF},
		{reply: "OK", err: io.EOF},
	}
	for _, tc := range tests {
		reply, ok, err := readConsoleReply(bufio.NewReader(strings.NewReader(tc.reply)))
		if reply != tc.reply || ok != tc.ok || !errors.Is(err, tc.err) {
			t.Errorf("readConsoleReply(%q) = %q, %v, %v; want %q, %v, %v",
				tc.reply, reply, ok, err, tc.reply, tc.ok, tc.err)
		}
	}
}

func TestShellInterceptConsoleDisconnect(t *testing.T) {
	fc := startFakeConsole(t, "", nil)
	interceptor := NewShellInterceptor()
	interceptor.Register("emu", NewEmuConsoleHandler(EmuConsoleOptions{
		Port: fc.port(), TokenPath: filepath.Join(t.TempDir(), "missing"),
	}))
	fake := startFakeADB(t, fakeADBOptions{serial: "emulator-5554"})
	c := dialBridge(t, startInterceptServer(t, fake, interceptor))
	c.handshake()

	deviceID := c.open("shell,v2,raw:emu quit")
	frames := parseShellV2Frames(t, readServiceOutput(t, c, deviceID))
	if len(frames) != 2 || frames[0].id != shellV2Stderr ||
		!strings.Contains(string(frames[0].payload), "emu: read reply: EOF") ||
		frames[1].id != shellV2Exit || !bytes.Equal(frames[1].payload, []byte{1}) {
		t.Fatalf("disconnect frames = %+v", frames)
	}
}

func TestShellInterceptLegacyEmu(t *testing.T) {
	fc := startFakeConsole(t, "secret-token", func(command string) string {
		if command == "geo fix 116.4 39.9" {
			return "OK\r\n"
		}
		return "KO: unknown command\r\n"
	})
	tokenPath := writeTokenFile(t, "secret-token")

	interceptor := NewShellInterceptor()
	interceptor.Register("emu", NewEmuConsoleHandler(EmuConsoleOptions{
		Host:      "127.0.0.1",
		Port:      fc.port(),
		TokenPath: tokenPath,
	}))

	fake := startFakeADB(t, fakeADBOptions{serial: "emulator-5554"})
	addr := startInterceptServer(t, fake, interceptor)

	c := dialBridge(t, addr)
	c.handshake()

	deviceID := c.open("shell:emu geo fix 116.4 39.9")
	got := string(readServiceOutput(t, c, deviceID))
	if got != "OK\n" {
		t.Fatalf("output = %q, want %q", got, "OK\n")
	}

	if fake.requestCount() != 0 {
		t.Fatalf("intercepted command contacted adb server: %v", fake.requestsSnapshot())
	}

	auths, commands := fc.snapshot()
	if len(auths) != 1 || auths[0] != "secret-token" {
		t.Fatalf("auth tokens = %v, want [secret-token]", auths)
	}
	if len(commands) != 1 || commands[0] != "geo fix 116.4 39.9" {
		t.Fatalf("console commands = %v", commands)
	}
}

func TestShellInterceptPreservesQuotedArgs(t *testing.T) {
	fc := startFakeConsole(t, "", func(command string) string {
		return "OK\r\n"
	})
	interceptor := NewShellInterceptor()
	interceptor.Register("emu", NewEmuConsoleHandler(EmuConsoleOptions{Port: fc.port()}))

	fake := startFakeADB(t, fakeADBOptions{serial: "emulator-5554"})
	c := dialBridge(t, startInterceptServer(t, fake, interceptor))
	c.handshake()

	deviceID := c.open(`shell:emu sms send 123 'hello world'`)
	if got := string(readServiceOutput(t, c, deviceID)); got != "OK\n" {
		t.Fatalf("output = %q", got)
	}
	_, commands := fc.snapshot()
	if len(commands) != 1 || commands[0] != `sms send 123 'hello world'` {
		t.Fatalf("console commands = %v", commands)
	}
}

func TestShellInterceptV2Framing(t *testing.T) {
	fc := startFakeConsole(t, "", func(command string) string {
		if command == "avd name" {
			return "Pixel_5_API_34_LARGE\r\nOK\r\n"
		}
		return "KO: unknown command\r\n"
	})

	interceptor := NewShellInterceptor()
	interceptor.Register("emu", NewEmuConsoleHandler(EmuConsoleOptions{
		Port: fc.port(),
	}))

	fake := startFakeADB(t, fakeADBOptions{serial: "emulator-5554"})
	addr := startInterceptServer(t, fake, interceptor)

	c := dialBridge(t, addr)
	c.handshake()

	deviceID := c.open("shell,v2,TERM=xterm-256color,raw:emu avd name")
	raw := readServiceOutput(t, c, deviceID)
	frames := parseShellV2Frames(t, raw)

	if len(frames) != 2 {
		t.Fatalf("got %d frames, want 2: %+v", len(frames), frames)
	}
	if frames[0].id != shellV2Stdout || string(frames[0].payload) != "Pixel_5_API_34_LARGE\nOK\n" {
		t.Fatalf("stdout frame = id %d %q", frames[0].id, frames[0].payload)
	}
	if frames[1].id != shellV2Exit || !bytes.Equal(frames[1].payload, []byte{0}) {
		t.Fatalf("exit frame = id %d %v", frames[1].id, frames[1].payload)
	}
}

func TestShellInterceptV2ErrorExitCode(t *testing.T) {
	fc := startFakeConsole(t, "", func(command string) string {
		return "KO: unknown command\r\n"
	})

	interceptor := NewShellInterceptor()
	interceptor.Register("emu", NewEmuConsoleHandler(EmuConsoleOptions{Port: fc.port()}))

	fake := startFakeADB(t, fakeADBOptions{serial: "emulator-5554"})
	addr := startInterceptServer(t, fake, interceptor)

	c := dialBridge(t, addr)
	c.handshake()

	deviceID := c.open("shell,v2,raw:emu bogus")
	frames := parseShellV2Frames(t, readServiceOutput(t, c, deviceID))

	if len(frames) != 2 {
		t.Fatalf("got %d frames, want 2: %+v", len(frames), frames)
	}
	if frames[0].id != shellV2Stderr || string(frames[0].payload) != "KO: unknown command\n" {
		t.Fatalf("stderr frame = id %d %q", frames[0].id, frames[0].payload)
	}
	if frames[1].id != shellV2Exit || !bytes.Equal(frames[1].payload, []byte{1}) {
		t.Fatalf("exit frame = id %d %v", frames[1].id, frames[1].payload)
	}
}

func TestShellInterceptV2PTY(t *testing.T) {
	interceptor := NewShellInterceptor()
	interceptor.Register("test", func(ctx context.Context, args string, out *ShellOutput) error {
		_, _ = out.Write([]byte("stdout"))
		_, _ = out.WriteStderr([]byte("stderr"))
		if args == "error" {
			return errors.New("handler error")
		}
		out.SetExitCode(7)
		return nil
	})
	fake := startFakeADB(t, fakeADBOptions{serial: "emulator-5554"})
	c := dialBridge(t, startInterceptServer(t, fake, interceptor))
	c.handshake()

	for _, tc := range []struct {
		command string
		exit    byte
		message string
	}{
		{command: "shell,v2,pty:test", exit: 7},
		{command: "shell,pty,v2:test error", exit: 1, message: "handler error\n"},
	} {
		deviceID := c.open(tc.command)
		frames := parseShellV2Frames(t, readServiceOutput(t, c, deviceID))
		wantFrames := 3
		if tc.message != "" {
			wantFrames++
		}
		if len(frames) != wantFrames || frames[0].id != shellV2Stdout ||
			string(frames[0].payload) != "stdout" || frames[1].id != shellV2Stdout ||
			string(frames[1].payload) != "stderr" {
			t.Fatalf("%s: frames = %+v", tc.command, frames)
		}
		if tc.message != "" && (frames[2].id != shellV2Stdout || string(frames[2].payload) != tc.message) {
			t.Fatalf("%s: error frame = %+v", tc.command, frames[2])
		}
		exit := frames[len(frames)-1]
		if exit.id != shellV2Exit || !bytes.Equal(exit.payload, []byte{tc.exit}) {
			t.Fatalf("%s: exit frame = %+v", tc.command, exit)
		}
	}
}

func TestShellInterceptExec(t *testing.T) {
	fc := startFakeConsole(t, "", func(command string) string {
		return "Pixel_5_API_34_LARGE\r\nOK\r\n"
	})

	interceptor := NewShellInterceptor()
	interceptor.Register("emu", NewEmuConsoleHandler(EmuConsoleOptions{Port: fc.port()}))

	fake := startFakeADB(t, fakeADBOptions{serial: "emulator-5554"})
	addr := startInterceptServer(t, fake, interceptor)

	c := dialBridge(t, addr)
	c.handshake()

	deviceID := c.open("exec:emu avd name")
	got := string(readServiceOutput(t, c, deviceID))
	if got != "Pixel_5_API_34_LARGE\nOK\n" {
		t.Fatalf("exec output = %q", got)
	}
}

func TestShellInterceptUnreachableConsole(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()

	interceptor := NewShellInterceptor()
	interceptor.Register("emu", NewEmuConsoleHandler(EmuConsoleOptions{Port: port}))

	fake := startFakeADB(t, fakeADBOptions{serial: "emulator-5554"})
	addr := startInterceptServer(t, fake, interceptor)

	c := dialBridge(t, addr)
	c.handshake()

	deviceID := c.open("shell,v2,raw:emu avd name")
	frames := parseShellV2Frames(t, readServiceOutput(t, c, deviceID))
	if len(frames) != 2 {
		t.Fatalf("got %d frames, want 2: %+v", len(frames), frames)
	}
	if frames[0].id != shellV2Stderr || !strings.Contains(string(frames[0].payload), "emu: connect console") {
		t.Fatalf("stderr frame = id %d %q", frames[0].id, frames[0].payload)
	}
	if frames[1].id != shellV2Exit || !bytes.Equal(frames[1].payload, []byte{1}) {
		t.Fatalf("exit frame = id %d %v", frames[1].id, frames[1].payload)
	}
}

func TestShellInterceptDiscardsClientInput(t *testing.T) {
	fc := startFakeConsole(t, "", func(command string) string {
		return "OK\r\n"
	})
	fc.delay = 100 * time.Millisecond

	interceptor := NewShellInterceptor()
	interceptor.Register("emu", NewEmuConsoleHandler(EmuConsoleOptions{Port: fc.port()}))

	fake := startFakeADB(t, fakeADBOptions{serial: "emulator-5554"})
	addr := startInterceptServer(t, fake, interceptor)

	c := dialBridge(t, addr)
	c.handshake()

	deviceID := c.open("shell:emu avd name")
	// A malicious or accidental stdin write must be acknowledged and dropped,
	// never forwarded to the console as another command.
	c.send(A_WRTE, c.nextID, deviceID, []byte("kill\n"))

	var gotData bytes.Buffer
	gotInputAck := false
	deadline := time.Now().Add(3 * time.Second)
	for {
		p, err := c.read(time.Until(deadline))
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		switch p.Command {
		case A_OKAY:
			gotInputAck = true
		case A_WRTE:
			gotData.Write(p.Data)
			c.ack(p.Arg1, p.Arg0)
		case A_CLSE:
			goto done
		default:
			t.Fatalf("unexpected packet: %s", p.String())
		}
	}

done:
	if !gotInputAck {
		t.Fatal("stdin WRTE was not acknowledged")
	}
	if gotData.String() != "OK\n" {
		t.Fatalf("output = %q", gotData.String())
	}
	_, commands := fc.snapshot()
	if len(commands) != 1 || commands[0] != "avd name" {
		t.Fatalf("console commands = %v, want only [avd name]", commands)
	}
}

func TestShellInterceptPassthroughAndCustomHandler(t *testing.T) {
	fake := startFakeADB(t, fakeADBOptions{
		serial: "emulator-5554",
		onService: func(name string, conn net.Conn) {
			_, _ = io.WriteString(conn, "device:"+name)
		},
	})

	fc := startFakeConsole(t, "", func(command string) string { return "OK\r\n" })
	interceptor := NewShellInterceptor()
	interceptor.Register("emu", NewEmuConsoleHandler(EmuConsoleOptions{Port: fc.port()}))
	interceptor.Register("greet", func(ctx context.Context, args string, out *ShellOutput) error {
		_, _ = io.WriteString(out, "hello "+args+"\n")
		out.SetExitCode(7)
		return nil
	})
	addr := startInterceptServer(t, fake, interceptor)

	c := dialBridge(t, addr)
	c.handshake()

	// Commands that only look like emu must still go to the device.
	for _, service := range []string{"shell:emulator-5554", "shell:echo emu"} {
		deviceID := c.open(service)
		got := string(readServiceOutput(t, c, deviceID))
		if got != "device:"+service {
			t.Fatalf("passthrough %q output = %q", service, got)
		}
	}
	if _, commands := fc.snapshot(); len(commands) != 0 {
		t.Fatalf("console was called for passthrough commands: %v", commands)
	}

	// A custom handler registered on the same interceptor works through
	// shell_v2 with its own exit code.
	deviceID := c.open("shell,v2,raw:greet world")
	frames := parseShellV2Frames(t, readServiceOutput(t, c, deviceID))
	if len(frames) != 2 || frames[0].id != shellV2Stdout || string(frames[0].payload) != "hello world\n" {
		t.Fatalf("custom handler frames = %+v", frames)
	}
	if frames[1].id != shellV2Exit || !bytes.Equal(frames[1].payload, []byte{7}) {
		t.Fatalf("custom handler exit frame = %+v", frames[1])
	}
}
