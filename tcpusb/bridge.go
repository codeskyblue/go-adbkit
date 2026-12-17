// Package tcpusb provides a USB-over-TCP bridge that exposes an ADB device
// from a local adb server to remote clients using `adb connect`.
package tcpusb

import (
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/codeskyblue/go-adbkit/adb"
)

// Config holds the configuration for a USB-to-TCP bridge
type Config struct {
	Port        int
	ADBHost     string
	ADBPort     int
	AuthHandler AuthHandler

	// KnownPublicKeys lists ADB public keys (in ~/.android/adbkey.pub format)
	// that are accepted without invoking AuthHandler. Signatures made with
	// these keys are accepted immediately, so adb does not fall back to
	// sending its public key and report "failed to authenticate" on connect.
	//
	// When nil, the local adb client key (~/.android/adbkey.pub) is loaded if
	// present. Set it to an empty, non-nil slice to disable that behaviour.
	KnownPublicKeys []string

	// ConsolePort overrides the emulator console port used to serve
	// intercepted `adb shell emu ...` commands. Zero derives the port from
	// Serial when Serial is "emulator-<port>"; a negative value disables emu
	// interception.
	//
	// Automatic interception and an explicit ConsolePort are ignored when
	// ADBHost points at a non-loopback ADB server unless ConsoleHost is set:
	// the emulator console lives on the ADB server host, and a local auth
	// token must not be sent to a remote host implicitly.
	ConsolePort int

	// ConsoleHost is the emulator console host for intercepted emu commands.
	// Empty uses 127.0.0.1. Set it when ADBHost is not loopback.
	ConsoleHost string

	// EmulatorAuthTokenPath is the path to the emulator console auth token.
	// Empty uses ~/.emulator_console_auth_token.
	EmulatorAuthTokenPath string
}

// Bridge represents a USB-to-TCP bridge
type Bridge struct {
	Serial string
	Config Config
	Logger *slog.Logger
}

// DefaultConfig returns a Config with sensible defaults
func DefaultConfig() Config {
	return Config{
		Port:    6174,
		ADBHost: "127.0.0.1",
		ADBPort: 5037,
		// AuthHandler is nil, which accepts every key. Set it to authorize
		// clients: unknown keys then go through the public-key exchange and
		// are verified before the handler is called.
		KnownPublicKeys: defaultKnownPublicKeys(),
	}
}

// defaultKnownPublicKeys loads the public key used by the local adb client so
// its signature is accepted right away.
func defaultKnownPublicKeys() []string {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	data, err := os.ReadFile(filepath.Join(home, ".android", "adbkey.pub"))
	if err != nil {
		return nil
	}
	key := strings.TrimSpace(string(data))
	if key == "" {
		return nil
	}
	return []string{key}
}

// knownPublicKeys resolves the configured keys, falling back to the local adb
// client key when the slice was left nil.
func (b *Bridge) knownPublicKeys() []string {
	if b.Config.KnownPublicKeys != nil {
		return b.Config.KnownPublicKeys
	}
	return defaultKnownPublicKeys()
}

// NewBridge creates a new USB-to-TCP bridge with default configuration
func NewBridge(serial string) *Bridge {
	return &Bridge{
		Serial: serial,
		Config: DefaultConfig(),
		Logger: slog.Default(),
	}
}

// Start starts the USB-to-TCP bridge server
func (b *Bridge) Start() error {
	server, err := b.newServer()
	if err != nil {
		return err
	}

	address := fmt.Sprintf(":%d", b.Config.Port)
	b.Logger.Info("Starting USB-to-TCP bridge", "device", b.Serial, "port", b.Config.Port)

	return server.Listen(address)
}

// StartWithServer starts the bridge and returns the server instance for manual control
func (b *Bridge) StartWithServer() (*Server, error) {
	server, err := b.newServer()
	if err != nil {
		return nil, err
	}

	address := fmt.Sprintf(":%d", b.Config.Port)
	b.Logger.Info("Starting USB-to-TCP bridge", "device", b.Serial, "port", b.Config.Port)

	go func() {
		if err := server.Listen(address); err != nil {
			b.Logger.Error("Server error", "error", err)
		}
	}()

	return server, nil
}

func (b *Bridge) newServer() (*Server, error) {
	client := adb.NewClientWithOptions(adb.ClientOptions{
		Host: b.Config.ADBHost,
		Port: b.Config.ADBPort,
	})
	device := client.Device(adb.DeviceWithSerial(b.Serial))

	opts := ServerOptions{Serial: b.Serial}
	if port := b.emuConsolePort(); port > 0 {
		interceptor := NewShellInterceptor()
		interceptor.Register("emu", NewEmuConsoleHandler(EmuConsoleOptions{
			Host:      b.Config.ConsoleHost,
			Port:      port,
			TokenPath: b.Config.EmulatorAuthTokenPath,
		}))
		opts.ShellInterceptor = interceptor
	}

	server := NewServerWithOptions(device, b.Config.AuthHandler, opts)

	if err := server.SetKnownPublicKeys(b.knownPublicKeys()); err != nil {
		return nil, fmt.Errorf("configure known public keys: %w", err)
	}

	return server, nil
}

// emuConsolePort returns the console port for the built-in emu handler, or 0
// when emu interception is disabled or cannot be derived.
func (b *Bridge) emuConsolePort() int {
	if b.Config.ConsolePort < 0 {
		return b.Config.ConsolePort
	}
	// The emulator console runs on the ADB server host. Without an explicit
	// ConsoleHost, only infer it for a loopback ADB server; otherwise the
	// bridge could connect to an unrelated local emulator and send it the
	// local auth token.
	if b.Config.ConsoleHost == "" && !isLoopbackHost(effectiveADBHost(b.Config.ADBHost)) {
		return 0
	}
	if b.Config.ConsolePort > 0 {
		return b.Config.ConsolePort
	}
	portStr, ok := strings.CutPrefix(b.Serial, "emulator-")
	if !ok {
		return 0
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port <= 0 {
		return 0
	}
	return port
}

func effectiveADBHost(host string) string {
	host = strings.TrimSpace(host)
	if host != "" {
		return host
	}
	if env := strings.TrimSpace(os.Getenv("ANDROID_ADB_SERVER_HOST")); env != "" {
		return env
	}
	return "127.0.0.1"
}

func isLoopbackHost(host string) bool {
	host = strings.TrimSpace(host)
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip != nil && ip.IsLoopback()
}
