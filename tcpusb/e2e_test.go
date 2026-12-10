package tcpusb

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/codeskyblue/go-adbkit/adb"
)

// Real end-to-end tests.
//
// They need a running adb server and a real device/emulator:
//
//	ADBKIT_E2E_SERIAL=emulator-5554 go test ./tcpusb -run TestReal -v
//
// Without ADBKIT_E2E_SERIAL they are skipped.

func realADBEnv(t *testing.T) (serial, adbBin string) {
	t.Helper()

	serial = os.Getenv("ADBKIT_E2E_SERIAL")
	if serial == "" {
		t.Skip("set ADBKIT_E2E_SERIAL=<serial> to run real adb end-to-end tests")
	}

	adbBin, err := exec.LookPath("adb")
	if err != nil {
		t.Skip("adb binary not found in PATH")
	}

	return serial, adbBin
}

func startRealBridgeAt(t *testing.T, serial, address string) (*Server, string) {
	t.Helper()

	client := adb.NewClientWithOptions(adb.ClientOptions{Host: "127.0.0.1", Port: 5037})
	device := client.Device(adb.DeviceWithSerial(serial))

	var (
		listener net.Listener
		err      error
	)
	deadline := time.Now().Add(5 * time.Second)
	for {
		listener, err = net.Listen("tcp", address)
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("listen on %s: %v", address, err)
		}
		time.Sleep(100 * time.Millisecond)
	}

	srv := NewServerWithOptions(device, nil, ServerOptions{Serial: serial})
	go func() {
		if err := srv.Serve(listener); err != nil && err != net.ErrClosed {
			t.Logf("real bridge stopped: %v", err)
		}
	}()
	t.Cleanup(func() { _ = srv.Close() })

	return srv, listener.Addr().String()
}

func startRealBridge(t *testing.T, serial string) (*Server, string) {
	t.Helper()
	return startRealBridgeAt(t, serial, "127.0.0.1:0")
}

func runADBCommand(timeout time.Duration, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	out, err := exec.CommandContext(ctx, "adb", args...).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func waitDeviceState(t *testing.T, serial, want string, timeout time.Duration) {
	t.Helper()

	deadline := time.Now().Add(timeout)
	var last string
	for time.Now().Before(deadline) {
		out, err := runADBCommand(3*time.Second, "-s", serial, "get-state")
		if err == nil && out == want {
			return
		}
		last = out
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("device %s did not reach state %q, last output: %q", serial, want, last)
}

func freePort(t *testing.T) int {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("find free port: %v", err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

func TestRealBridgeEndToEnd(t *testing.T) {
	serial, _ := realADBEnv(t)

	_, addr := startRealBridge(t, serial)
	t.Cleanup(func() { _, _ = runADBCommand(5*time.Second, "disconnect", addr) })

	// A device that already knows the host key connects immediately; the
	// client must not report an authentication failure.
	out, _ := runADBCommand(10*time.Second, "connect", addr)
	if strings.Contains(out, "failed to authenticate") {
		t.Fatalf("adb connect reported an auth failure: %s", out)
	}
	waitDeviceState(t, addr, "device", 15*time.Second)

	out, err := runADBCommand(10*time.Second, "-s", addr, "shell", "echo bridge-e2e")
	if err != nil || out != "bridge-e2e" {
		t.Fatalf("shell echo through bridge: out=%q err=%v", out, err)
	}

	// Large output forces many WRTE/OKAY round trips through the flow-control
	// path.
	out, err = runADBCommand(30*time.Second, "-s", addr, "shell",
		"dd if=/dev/zero bs=65536 count=4 2>/dev/null | wc -c")
	if err != nil || strings.TrimSpace(out) != "262144" {
		t.Fatalf("large payload through bridge: out=%q err=%v", out, err)
	}

	// Concurrent services on the same device connection.
	const jobs = 10
	var wg sync.WaitGroup
	errs := make(chan error, jobs)

	for i := 0; i < jobs; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			want := fmt.Sprintf("job-%d", i)
			got, err := runADBCommand(15*time.Second, "-s", addr, "shell", "echo "+want)
			if err != nil || got != want {
				errs <- fmt.Errorf("job %d: out=%q err=%v", i, got, err)
			}
		}()
	}

	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

func TestRealBridgeRecoversAfterSourceLoss(t *testing.T) {
	serial, _ := realADBEnv(t)

	portA := freePort(t)
	addrA := fmt.Sprintf("127.0.0.1:%d", portA)

	// Bridge A exposes the real device to the local adb server.
	srvA, addrA := startRealBridgeAt(t, serial, addrA)
	t.Cleanup(func() { _, _ = runADBCommand(5*time.Second, "disconnect", addrA) })

	_, _ = runADBCommand(10*time.Second, "connect", addrA)
	waitDeviceState(t, addrA, "device", 15*time.Second)

	// Bridge B's source device is bridge A (a TCP-connected device).
	_, addrB := startRealBridge(t, addrA)
	t.Cleanup(func() { _, _ = runADBCommand(5*time.Second, "disconnect", addrB) })

	_, _ = runADBCommand(10*time.Second, "connect", addrB)
	waitDeviceState(t, addrB, "device", 15*time.Second)

	out, err := runADBCommand(10*time.Second, "-s", addrB, "shell", "echo before-loss")
	if err != nil || out != "before-loss" {
		t.Fatalf("bridge B shell before loss: out=%q err=%v", out, err)
	}

	// Kill the source of bridge B. B must fail the next command quickly
	// instead of leaving the client hanging forever.
	_ = srvA.Close()

	start := time.Now()
	if _, err := runADBCommand(10*time.Second, "-s", addrB, "shell", "echo after-loss"); err == nil {
		t.Fatal("expected command to fail after the source device disappeared")
	}
	if elapsed := time.Since(start); elapsed > 8*time.Second {
		t.Fatalf("failure took too long: %v", elapsed)
	}

	// adb keeps reconnecting `adb connect` addresses. Bring the source back on
	// the same port and verify the bridge recovers without an explicit
	// disconnect/connect cycle.
	_, addrA2 := startRealBridgeAt(t, serial, addrA)
	if addrA2 != addrA {
		t.Fatalf("rebound to %s, want %s", addrA2, addrA)
	}

	deadline := time.Now().Add(25 * time.Second)
	var lastErr error
	var lastOut string
	for time.Now().Before(deadline) {
		lastOut, lastErr = runADBCommand(5*time.Second, "-s", addrB, "shell", "echo recovered")
		if lastErr == nil && lastOut == "recovered" {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("bridge B did not recover: out=%q err=%v", lastOut, lastErr)
}
