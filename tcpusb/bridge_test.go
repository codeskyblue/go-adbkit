package tcpusb

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
)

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
