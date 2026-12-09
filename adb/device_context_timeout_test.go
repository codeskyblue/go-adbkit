package adb

import (
	"context"
	"errors"
	"io"
	"net"
	"strconv"
	"testing"
	"time"
)

// dialConnector dials a fixed address, implementing Connector for tests that
// need a real (non-mock) connection.
type dialConnector struct {
	addr string
}

func (c dialConnector) ConnectionContext(ctx context.Context) (net.Conn, error) {
	var d net.Dialer
	return d.DialContext(ctx, "tcp", c.addr)
}

// startFakeADBServer starts a TCP server that runs handler for every accepted
// connection. The listener is closed when the test finishes.
func startFakeADBServer(t *testing.T, handler func(net.Conn)) string {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { ln.Close() })

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				handler(conn)
			}()
		}
	}()

	return ln.Addr().String()
}

// readADBMessage reads one length-prefixed adb protocol message.
func readADBMessage(r io.Reader) (string, error) {
	lenBuf := make([]byte, 4)
	if _, err := io.ReadFull(r, lenBuf); err != nil {
		return "", err
	}
	n, err := strconv.ParseInt(string(lenBuf), 16, 32)
	if err != nil {
		return "", err
	}
	payload := make([]byte, n)
	if _, err := io.ReadFull(r, payload); err != nil {
		return "", err
	}
	return string(payload), nil
}

// newStuckStatusServer answers device selection with OKAY, accepts the shell
// command, and then never sends the status reply, mimicking a wedged adbd.
func newStuckStatusServer(t *testing.T) *Client {
	t.Helper()

	addr := startFakeADBServer(t, func(conn net.Conn) {
		if _, err := readADBMessage(conn); err != nil {
			return
		}
		if _, err := conn.Write([]byte(StatusOkay)); err != nil {
			return
		}
		if _, err := readADBMessage(conn); err != nil {
			return
		}
		// Keep the connection open without replying.
		io.Copy(io.Discard, conn)
	})

	return NewClientWithConnector(dialConnector{addr: addr})
}

// callWithGuard runs fn in the background and fails the test if it does not
// return within timeout, so a regression fails instead of hanging the suite.
func callWithGuard[T any](t *testing.T, timeout time.Duration, fn func() (T, error)) (T, error) {
	t.Helper()

	type result struct {
		value T
		err   error
	}
	ch := make(chan result, 1)
	go func() {
		value, err := fn()
		ch <- result{value: value, err: err}
	}()

	select {
	case r := <-ch:
		return r.value, r.err
	case <-time.After(timeout):
		t.Fatal("call did not return: the status read ignored the context")
		var zero T
		return zero, nil
	}
}

func TestRunCommandContextDeadlineCoversStatusRead(t *testing.T) {
	client := newStuckStatusServer(t)
	device := client.Device(DeviceWithSerial("fake"))

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err := callWithGuard(t, 3*time.Second, func() (string, error) {
		return device.RunCommandContext(ctx, "echo 1")
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("RunCommandContext() error = %v, want %v", err, context.DeadlineExceeded)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("RunCommandContext() took %v, deadline was 100ms", elapsed)
	}
}

func TestRunCommandContextCancelCoversStatusRead(t *testing.T) {
	client := newStuckStatusServer(t)
	device := client.Device(DeviceWithSerial("fake"))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		_, err := device.RunCommandContext(ctx, "echo 1")
		done <- err
	}()

	time.Sleep(50 * time.Millisecond)
	cancel()

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("RunCommandContext() error = %v, want %v", err, context.Canceled)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("RunCommandContext did not return after cancellation")
	}
}

func TestTransportContextDeadlineCoversHandshake(t *testing.T) {
	// The server reads the device-selection command but never replies.
	addr := startFakeADBServer(t, func(conn net.Conn) {
		if _, err := readADBMessage(conn); err != nil {
			return
		}
		io.Copy(io.Discard, conn)
	})

	client := NewClientWithConnector(dialConnector{addr: addr})
	device := client.Device(DeviceWithSerial("fake"))

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	_, err := callWithGuard(t, 3*time.Second, func() (*Transport, error) {
		return device.TransportContext(ctx)
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("TransportContext() error = %v, want %v", err, context.DeadlineExceeded)
	}
}

func TestShellContextDeadlineCoversStatusRead(t *testing.T) {
	client := newStuckStatusServer(t)
	device := client.Device(DeviceWithSerial("fake"))

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	_, err := callWithGuard(t, 3*time.Second, func() (net.Conn, error) {
		return device.ShellContext(ctx, "echo 1")
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("ShellContext() error = %v, want %v", err, context.DeadlineExceeded)
	}
}
