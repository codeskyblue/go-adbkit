package tcpusb

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	defaultEmuConsoleHost    = "127.0.0.1"
	defaultEmuConsoleTimeout = 10 * time.Second
	emuConsoleAuthTokenFile  = ".emulator_console_auth_token"
)

// EmuConsoleOptions configures the handler for intercepted `emu` commands.
type EmuConsoleOptions struct {
	// Host is the emulator console host. Empty means 127.0.0.1.
	Host string
	// Port is the emulator console TCP port, for example 5554 for
	// emulator-5554.
	Port int
	// TokenPath is the path to the emulator console auth token. Empty uses
	// ~/.emulator_console_auth_token. A missing token file means no auth
	// command is sent.
	TokenPath string
	// Timeout bounds one console command. Zero means 10 seconds.
	Timeout time.Duration
}

// NewEmuConsoleHandler returns a ShellHandler that sends intercepted `emu`
// commands to an emulator console port (the telnet console).
func NewEmuConsoleHandler(opts EmuConsoleOptions) ShellHandler {
	if opts.Host == "" {
		opts.Host = defaultEmuConsoleHost
	}
	if opts.Timeout <= 0 {
		opts.Timeout = defaultEmuConsoleTimeout
	}

	return func(ctx context.Context, args string, out *ShellOutput) error {
		args = strings.TrimSpace(args)
		if args == "" {
			return errors.New("emu: missing console command")
		}

		addr := net.JoinHostPort(opts.Host, strconv.Itoa(opts.Port))
		dialer := net.Dialer{Timeout: opts.Timeout}
		conn, err := dialer.DialContext(ctx, "tcp", addr)
		if err != nil {
			return fmt.Errorf("emu: connect console %s: %w", addr, err)
		}
		defer conn.Close()

		stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
		defer stop()

		if err := conn.SetDeadline(time.Now().Add(opts.Timeout)); err != nil {
			return fmt.Errorf("emu: set deadline: %w", err)
		}
		reader := bufio.NewReader(conn)

		// The console greets with a banner terminated by "OK".
		if _, _, err := readConsoleReply(reader); err != nil {
			return fmt.Errorf("emu: read greeting: %w", err)
		}

		token, err := readEmuAuthToken(opts.TokenPath)
		if err != nil {
			return fmt.Errorf("emu: read auth token: %w", err)
		}
		if token != "" {
			if _, err := io.WriteString(conn, "auth "+token+"\n"); err != nil {
				return fmt.Errorf("emu: write auth: %w", err)
			}
			reply, ok, err := readConsoleReply(reader)
			if err != nil {
				return fmt.Errorf("emu: read auth reply: %w", err)
			}
			if !ok {
				return fmt.Errorf("emu: authentication failed: %s", strings.TrimSpace(reply))
			}
		}

		if _, err := io.WriteString(conn, args+"\n"); err != nil {
			return fmt.Errorf("emu: write command: %w", err)
		}
		reply, ok, err := readConsoleReply(reader)
		if err != nil {
			return fmt.Errorf("emu: read reply: %w", err)
		}

		text := strings.ReplaceAll(reply, "\r\n", "\n")
		if ok {
			_, _ = io.WriteString(out, text)
		} else {
			_, _ = out.WriteStderr([]byte(text))
			out.SetExitCode(1)
		}
		return nil
	}
}

func readEmuAuthToken(path string) (string, error) {
	if path == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", nil
		}
		path = filepath.Join(home, emuConsoleAuthTokenFile)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", err
	}
	return strings.TrimSpace(string(data)), nil
}

// readConsoleReply reads lines until the console terminator ("OK" or a "KO"
// error). ok reports whether the reply ended with OK. An EOF without a
// terminator (for example after `kill`) is treated as the end of the reply.
func readConsoleReply(reader *bufio.Reader) (reply string, ok bool, err error) {
	var b strings.Builder
	for {
		line, readErr := reader.ReadString('\n')
		if len(line) > 0 {
			b.WriteString(line)
			trimmed := strings.TrimSpace(line)
			if trimmed == "OK" {
				return b.String(), true, nil
			}
			if trimmed == "KO" || strings.HasPrefix(trimmed, "KO:") {
				return b.String(), false, nil
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				return b.String(), true, nil
			}
			return b.String(), false, readErr
		}
	}
}
