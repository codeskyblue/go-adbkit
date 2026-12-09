package adb

import (
	"context"
	"fmt"
	"io"
	"net"
	"strconv"
	"sync"
	"time"
)

// Connection creates a new connection to the adb server
func (c *Client) Connection() (net.Conn, error) {
	return c.ConnectionContext(context.Background())
}

// ConnectionContext creates a new connection to the adb server with context support
func (c *Client) ConnectionContext(ctx context.Context) (net.Conn, error) {
	return c.connector.ConnectionContext(ctx)
}

// bindContext makes ctx bound every read and write on conn: the context
// deadline becomes the connection deadline, and cancelling the context closes
// the connection. This is what makes a blocking status read (the 4-byte
// OKAY/FAIL reply) respect the caller's timeout.
//
// The returned stop function stops watching the context. Callers should keep
// it until conn is closed when the connection is handed back to the caller
// (so cancellation still applies to later reads), or call it before closing
// when the connection is used for a single operation.
func bindContext(ctx context.Context, conn net.Conn) (stop func(), err error) {
	if deadline, ok := ctx.Deadline(); ok {
		if err := conn.SetDeadline(deadline); err != nil {
			return nil, err
		}
	}

	done := ctx.Done()
	if done == nil {
		return func() {}, nil
	}

	var once sync.Once
	stopped := make(chan struct{})
	stop = func() { once.Do(func() { close(stopped) }) }

	go func() {
		select {
		case <-done:
			_ = conn.Close()
		case <-stopped:
		}
	}()

	return stop, nil
}

// contextError maps a network error caused by ctx to the context's own error
// so callers see context.DeadlineExceeded / context.Canceled instead of an
// opaque "i/o timeout" or "use of closed network connection".
func contextError(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	// A connection deadline set from ctx may fire before the context's own
	// timer goroutine records the expiry.
	if deadline, ok := ctx.Deadline(); ok && !time.Now().Before(deadline) {
		return context.DeadlineExceeded
	}
	return err
}

// sendADBCommand writes a length-prefixed command and reads the 4-byte status (OKAY/FAIL)
func sendADBCommand(conn net.Conn, command string) (string, error) {
	length := fmt.Sprintf("%04x", len(command))
	if _, err := conn.Write([]byte(length + command)); err != nil {
		return "", err
	}

	status := make([]byte, 4)
	if _, err := io.ReadFull(conn, status); err != nil {
		return "", err
	}
	return string(status), nil
}

// readLengthPrefixed reads an adb length-prefixed payload (4 hex bytes + data)
func readLengthPrefixed(r io.Reader) ([]byte, error) {
	lenBuf := make([]byte, 4)
	if _, err := io.ReadFull(r, lenBuf); err != nil {
		return nil, err
	}
	// lenBuf are 4 ASCII hex digits
	l, err := parseHexInt(string(lenBuf))
	if err != nil {
		return nil, err
	}
	if l == 0 {
		return []byte{}, nil
	}
	data := make([]byte, l)
	if _, err := io.ReadFull(r, data); err != nil {
		return nil, err
	}
	return data, nil
}

// parseHexInt parses a 4-digit hex string to integer
func parseHexInt(s string) (int64, error) {
	result, err := strconv.ParseInt(s, 16, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid hex string %q: %w", s, err)
	}
	return result, nil
}
