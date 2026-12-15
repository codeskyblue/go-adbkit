package tcpusb

import (
	"bytes"
	"context"
	"encoding/binary"
	"log/slog"
	"strings"
	"sync"
)

// Shell protocol v2 packet IDs, from adb's shell_protocol.h.
const (
	shellV2Stdout = 1
	shellV2Stderr = 2
	shellV2Exit   = 3
)

// ShellHandler runs a shell command intercepted by the bridge instead of
// forwarding it to the device. args is the command line after the command
// name (for example "geo fix 1 2" for "emu geo fix 1 2").
//
// Handlers write standard output with Write and standard error with
// WriteStderr, and may set an exit code with SetExitCode. For legacy shell
// and exec services the output streams are merged into one raw stream and the
// exit code is not transmitted. Shell v2 PTY sessions merge stderr into stdout
// but still transmit the exit code.
//
// If the handler returns a non-nil error, the bridge reports it on stderr
// (merged into the raw stream for legacy/exec services) with exit code 1.
type ShellHandler func(ctx context.Context, args string, out *ShellOutput) error

// ShellInterceptor dispatches shell-like commands to bridge-local handlers.
// It handles the legacy shell service (shell:), shell protocol v2
// (shell,v2,...:) and exec services (exec:) uniformly.
//
// Handlers are matched by the first word of the command. Unmatched commands
// are forwarded to the device as usual.
type ShellInterceptor struct {
	mu       sync.RWMutex
	handlers map[string]ShellHandler
}

// NewShellInterceptor creates an empty shell interceptor.
func NewShellInterceptor() *ShellInterceptor {
	return &ShellInterceptor{handlers: make(map[string]ShellHandler)}
}

// Register registers handler for the command name (for example "emu"). It
// panics if name is empty, handler is nil, or the name was already registered.
func (i *ShellInterceptor) Register(name string, handler ShellHandler) {
	if name == "" {
		panic("tcpusb: shell interceptor: empty command name")
	}
	if handler == nil {
		panic("tcpusb: shell interceptor: nil handler for " + name)
	}

	i.mu.Lock()
	defer i.mu.Unlock()
	if _, exists := i.handlers[name]; exists {
		panic("tcpusb: shell interceptor: duplicate handler for " + name)
	}
	i.handlers[name] = handler
}

func (i *ShellInterceptor) lookup(name string) (ShellHandler, bool) {
	i.mu.RLock()
	defer i.mu.RUnlock()
	handler, ok := i.handlers[name]
	return handler, ok
}

// matchShell splits a command line into its first word and arguments, and
// returns the registered handler for that word, if any.
func (i *ShellInterceptor) matchShell(command string) (ShellHandler, string, bool) {
	command = strings.TrimLeft(command, " \t\r\n")
	name := command
	rest := ""
	if idx := strings.IndexAny(command, " \t\r\n"); idx >= 0 {
		name = command[:idx]
		rest = command[idx:]
	}

	handler, ok := i.lookup(name)
	if !ok {
		return nil, "", false
	}
	return handler, unquoteShellArgs(strings.TrimSpace(rest)), true
}

// shellTarget is a parsed shell-like ADB service request.
type shellTarget struct {
	command string
	v2      bool
	pty     bool
}

// parseShellService recognizes ADB services that run a command: shell:<cmd>,
// shell,v2,<opts>:<cmd> and exec:<cmd>.
func parseShellService(serviceName string) (shellTarget, bool) {
	dest, command, found := strings.Cut(serviceName, ":")
	if !found {
		return shellTarget{}, false
	}

	switch {
	case dest == "shell" || dest == "exec":
		return shellTarget{command: command}, true
	case strings.HasPrefix(dest, "shell,"):
		target := shellTarget{command: command}
		for _, opt := range strings.Split(dest, ",")[1:] {
			switch opt {
			case "v2":
				target.v2 = true
			case "pty":
				target.pty = true
			}
		}
		return target, true
	default:
		return shellTarget{}, false
	}
}

// unquoteShellArgs reverses the quoting/escaping an adb client applies to
// arguments before sending them to the device shell. For an unquoted command
// string it returns the input unchanged.
func unquoteShellArgs(s string) string {
	if !strings.ContainsAny(s, `\'"`) {
		return s
	}

	var b strings.Builder
	b.Grow(len(s))
	var quote rune
	escaped := false
	for _, r := range s {
		if escaped {
			b.WriteRune(r)
			escaped = false
			continue
		}
		if quote != 0 {
			if r == quote {
				quote = 0
				continue
			}
			if quote == '"' && r == '\\' {
				escaped = true
				continue
			}
			b.WriteRune(r)
			continue
		}
		switch r {
		case '\\':
			escaped = true
		case '\'', '"':
			quote = r
		default:
			b.WriteRune(r)
		}
	}
	if escaped {
		b.WriteByte('\\')
	}
	return b.String()
}

// ShellOutput collects the output of an intercepted shell command and encodes
// it for the service protocol in use.
type ShellOutput struct {
	v2       bool
	pty      bool
	raw      bytes.Buffer
	framed   bytes.Buffer
	exitCode int
	exitSet  bool
}

// Write writes to standard output.
func (o *ShellOutput) Write(p []byte) (int, error) {
	if o.v2 {
		o.writeFrame(shellV2Stdout, p)
	} else {
		o.raw.Write(p)
	}
	return len(p), nil
}

// WriteStderr writes to standard error. For legacy shell, exec, and shell v2
// PTY services standard error is merged into the output stream.
func (o *ShellOutput) WriteStderr(p []byte) (int, error) {
	if o.v2 && !o.pty {
		o.writeFrame(shellV2Stderr, p)
	} else if o.v2 {
		o.writeFrame(shellV2Stdout, p)
	} else {
		o.raw.Write(p)
	}
	return len(p), nil
}

// SetExitCode sets the exit code reported to shell protocol v2 clients.
func (o *ShellOutput) SetExitCode(code int) {
	o.exitCode = code
	o.exitSet = true
}

func (o *ShellOutput) writeFrame(id byte, p []byte) {
	if len(p) == 0 {
		return
	}
	var header [5]byte
	header[0] = id
	binary.LittleEndian.PutUint32(header[1:], uint32(len(p)))
	o.framed.Write(header[:])
	o.framed.Write(p)
}

// finish appends a handler error and the exit packet, returning the bytes to
// send to the client.
func (o *ShellOutput) finish(err error) []byte {
	if err != nil {
		msg := err.Error()
		if !strings.HasSuffix(msg, "\n") {
			msg += "\n"
		}
		_, _ = o.WriteStderr([]byte(msg))
		o.exitCode = 1
		o.exitSet = true
	}

	if !o.v2 {
		return o.raw.Bytes()
	}

	code := 0
	if o.exitSet {
		code = o.exitCode
	}
	switch {
	case code < 0:
		code = 1
	case code > 255:
		code = 255
	}
	o.writeFrame(shellV2Exit, []byte{byte(code)})
	return o.framed.Bytes()
}

// interceptedService handles a shell command served by a local ShellHandler.
// It implements the same ADB service lifecycle as service without touching
// the device transport.
type interceptedService struct {
	socket   *socket
	localID  uint32
	remoteID uint32
	args     string
	v2       bool
	pty      bool
	handler  ShellHandler

	mu      sync.Mutex
	cond    *sync.Cond
	opened  bool
	ended   bool
	needAck bool
	cancel  context.CancelFunc
}

func newInterceptedService(sock *socket, localID, remoteID uint32, target shellTarget, args string, handler ShellHandler) *interceptedService {
	s := &interceptedService{
		socket:   sock,
		localID:  localID,
		remoteID: remoteID,
		args:     args,
		v2:       target.v2,
		pty:      target.pty,
		handler:  handler,
	}
	s.cond = sync.NewCond(&s.mu)
	return s
}

// Handle processes a packet for this service.
func (s *interceptedService) Handle(packet *Packet) error {
	switch packet.Command {
	case A_OPEN:
		return s.handleOpenPacket()
	case A_OKAY:
		return s.handleOkayPacket()
	case A_WRTE:
		return s.handleWritePacket()
	case A_CLSE:
		s.End()
		return nil
	default:
		return nil
	}
}

func (s *interceptedService) handleOpenPacket() error {
	ctx, cancel := context.WithCancel(context.Background())

	s.mu.Lock()
	if s.ended {
		s.mu.Unlock()
		cancel()
		return nil
	}
	s.cancel = cancel
	s.opened = true
	s.mu.Unlock()
	defer cancel()

	if err := s.socket.Write(Assemble(A_OKAY, s.localID, s.remoteID, nil)); err != nil {
		return err
	}

	out := &ShellOutput{v2: s.v2, pty: s.pty}
	err := s.handler(ctx, s.args, out)
	if err != nil {
		slog.Debug("Intercepted shell handler failed", "error", err)
	}
	return s.writeOutput(out.finish(err))
}

func (s *interceptedService) handleOkayPacket() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.needAck {
		s.needAck = false
		s.cond.Signal()
	}
	return nil
}

// handleWritePacket acknowledges and discards client input: intercepted
// commands do not read stdin and must never forward raw bytes to the console.
func (s *interceptedService) handleWritePacket() error {
	s.mu.Lock()
	ended := s.ended
	s.mu.Unlock()
	if ended {
		return nil
	}
	return s.socket.Write(Assemble(A_OKAY, s.localID, s.remoteID, nil))
}

func (s *interceptedService) writeOutput(data []byte) error {
	for len(data) > 0 {
		s.mu.Lock()
		for s.needAck && !s.ended {
			s.cond.Wait()
		}
		if s.ended {
			s.mu.Unlock()
			return nil
		}

		maxPayload := s.socket.MaxPayload()
		if maxPayload == 0 {
			s.mu.Unlock()
			return nil
		}
		n := len(data)
		if uint32(n) > maxPayload {
			n = int(maxPayload)
		}
		chunk := data[:n]
		data = data[n:]

		if err := s.socket.Write(Assemble(A_WRTE, s.localID, s.remoteID, chunk)); err != nil {
			s.mu.Unlock()
			return err
		}
		s.needAck = true
		s.mu.Unlock()
	}

	// Wait for the final acknowledgment so CLSE is not sent ahead of the
	// client consuming the last WRTE.
	s.mu.Lock()
	for s.needAck && !s.ended {
		s.cond.Wait()
	}
	s.mu.Unlock()
	return nil
}

// End closes the service.
func (s *interceptedService) End() {
	s.mu.Lock()
	if s.ended {
		s.mu.Unlock()
		return
	}
	s.ended = true
	cancel := s.cancel
	localID := s.localID
	if !s.opened {
		localID = 0
	}
	s.cond.Broadcast()
	s.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	_ = s.socket.Write(Assemble(A_CLSE, localID, s.remoteID, nil))
}
