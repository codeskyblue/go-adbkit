package adb

import (
	"bytes"
	"crypto/md5"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestE2E_PushChunkingThroughput checks that the streaming Push implementation
// (64 KiB chunks read straight from the reader) is not slower than buffering
// the whole payload and using SyncService.PushContent.
func TestE2E_PushChunkingThroughput(t *testing.T) {
	skipIfNoDevice(t)
	device := getFirstDevice(t)

	const size = 16 << 20 // 16 MiB is big enough to exercise many chunks
	payload := make([]byte, size)
	for i := range payload {
		payload[i] = byte(i % 251)
	}

	localPath := filepath.Join(t.TempDir(), "throughput.bin")
	if err := os.WriteFile(localPath, payload, 0o644); err != nil {
		t.Fatalf("write local file: %v", err)
	}

	const (
		remoteStreaming = "/data/local/tmp/adb_e2e_throughput_stream.bin"
		remoteBuffered  = "/data/local/tmp/adb_e2e_throughput_buffered.bin"
		iterations      = 3
	)
	t.Cleanup(func() {
		_, _ = device.RunCommand("rm -f " + remoteStreaming + " " + remoteBuffered)
	})

	// Streaming pushes: the reader is consumed chunk by chunk.
	var bestStreaming time.Duration
	for i := 0; i < iterations; i++ {
		file, err := os.Open(localPath)
		if err != nil {
			t.Fatalf("open local file: %v", err)
		}
		start := time.Now()
		err = device.Push(file, remoteStreaming, 0o644)
		elapsed := time.Since(start)
		file.Close()
		if err != nil {
			t.Fatalf("streaming Push() error = %v", err)
		}
		if i == 0 || elapsed < bestStreaming {
			bestStreaming = elapsed
		}
	}

	// Buffered pushes: buffer the payload first, then hand it to PushContent
	// (equivalent to the old Push implementation).
	bufferedData, err := os.ReadFile(localPath)
	if err != nil {
		t.Fatalf("read local file: %v", err)
	}
	var bestBuffered time.Duration
	for i := 0; i < iterations; i++ {
		syncService, err := device.NewSyncService()
		if err != nil {
			t.Fatalf("NewSyncService() error = %v", err)
		}
		start := time.Now()
		err = syncService.PushContent(bufferedData, remoteBuffered, SyncPushOptions{})
		elapsed := time.Since(start)
		syncService.Close()
		if err != nil {
			t.Fatalf("PushContent() error = %v", err)
		}
		if i == 0 || elapsed < bestBuffered {
			bestBuffered = elapsed
		}
	}

	streamingRate := float64(size) / bestStreaming.Seconds() / (1 << 20)
	bufferedRate := float64(size) / bestBuffered.Seconds() / (1 << 20)
	t.Logf("push %d MiB (best of %d): streaming=%v (%.1f MiB/s), buffered=%v (%.1f MiB/s)",
		size>>20, iterations, bestStreaming, streamingRate, bestBuffered, bufferedRate)

	// Integrity: both remote files must match the local checksum.
	wantSum := md5.Sum(payload)
	want := hex.EncodeToString(wantSum[:])
	for _, remote := range []string{remoteStreaming, remoteBuffered} {
		out, err := device.RunCommand("md5sum " + remote)
		if err != nil {
			t.Fatalf("md5sum %s: %v", remote, err)
		}
		fields := strings.Fields(out)
		if len(fields) == 0 || fields[0] != want {
			t.Fatalf("md5sum %s = %q, want %s", remote, out, want)
		}
	}

	// Streaming should be comparable to buffering. Allow a generous 2x margin
	// plus a second of fixed overhead to keep this stable on CI emulators.
	if bestStreaming > 2*bestBuffered+time.Second {
		t.Errorf("streaming push is much slower than buffered push: %v vs %v", bestStreaming, bestBuffered)
	}
}

// TestE2E_SyncServiceDirect exercises the SyncService API directly, including
// push, stat, readdir, read and an aborted pull.
func TestE2E_SyncServiceDirect(t *testing.T) {
	skipIfNoDevice(t)
	device := getFirstDevice(t)

	const remoteDir = "/data/local/tmp"
	remotePath := remoteDir + "/adb_e2e_sync_direct.txt"
	content := []byte("sync service direct e2e\n")

	syncService, err := device.NewSyncService()
	if err != nil {
		t.Fatalf("NewSyncService() error = %v", err)
	}
	defer syncService.Close()

	t.Cleanup(func() {
		_, _ = device.RunCommand("rm -f " + remotePath)
	})

	if err := syncService.PushContent(content, remotePath, SyncPushOptions{Mode: 0o644}); err != nil {
		t.Fatalf("PushContent() error = %v", err)
	}

	stat, err := syncService.Stat(remotePath)
	if err != nil {
		t.Fatalf("Stat() error = %v", err)
	}
	if stat.Size != uint32(len(content)) {
		t.Fatalf("Stat().Size = %d, want %d", stat.Size, len(content))
	}

	entries, err := syncService.Readdir(remoteDir)
	if err != nil {
		t.Fatalf("Readdir() error = %v", err)
	}
	found := false
	for _, entry := range entries {
		if entry.Name == filepath.Base(remotePath) {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("Readdir(%s) did not list %s", remoteDir, remotePath)
	}

	data, err := syncService.ReadFile(remotePath)
	if err != nil {
		t.Fatalf("ReadFile() error = %v", err)
	}
	if !bytes.Equal(data, content) {
		t.Fatalf("ReadFile() = %q, want %q", data, content)
	}

	// Pull a few bytes and close early: this must not hang or leak.
	reader, err := syncService.Pull(remotePath)
	if err != nil {
		t.Fatalf("Pull() error = %v", err)
	}
	buf := make([]byte, 4)
	if _, err := io.ReadFull(reader, buf); err != nil {
		t.Fatalf("reading pull stream: %v", err)
	}
	if err := reader.Close(); err != nil {
		t.Fatalf("closing pull stream: %v", err)
	}
}

// TestE2E_ShellV2 checks the shell protocol v2 round trip: separate stdout and
// stderr, exit codes, and closing stdin.
func TestE2E_ShellV2(t *testing.T) {
	skipIfNoDevice(t)
	device := getFirstDevice(t)

	t.Run("stdout stderr exit code", func(t *testing.T) {
		result, err := device.RunCommandV2("echo out; echo err >&2; exit 3")
		if err != nil {
			t.Fatalf("RunCommandV2() error = %v", err)
		}
		if got := strings.TrimSpace(string(result.Stdout)); got != "out" {
			t.Errorf("stdout = %q, want out", got)
		}
		if got := strings.TrimSpace(string(result.Stderr)); got != "err" {
			t.Errorf("stderr = %q, want err", got)
		}
		if result.ExitCode != 3 {
			t.Errorf("exit code = %d, want 3", result.ExitCode)
		}
	})

	t.Run("stdin", func(t *testing.T) {
		session, err := device.ShellV2("cat")
		if err != nil {
			t.Fatalf("ShellV2() error = %v", err)
		}
		defer session.Close()

		if _, err := session.Write([]byte("hello\n")); err != nil {
			t.Fatalf("Write() error = %v", err)
		}
		if err := session.CloseStdin(); err != nil {
			t.Fatalf("CloseStdin() error = %v", err)
		}

		out, err := io.ReadAll(session.Stdout())
		if err != nil {
			t.Fatalf("reading stdout: %v", err)
		}
		if got := strings.TrimSpace(string(out)); got != "hello" {
			t.Errorf("stdout = %q, want hello", got)
		}
		if code, err := session.Wait(); err != nil || code != 0 {
			t.Errorf("Wait() = %d, %v; want 0, nil", code, err)
		}
	})
}

func TestE2E_Features(t *testing.T) {
	skipIfNoDevice(t)
	device := getFirstDevice(t)

	features, err := device.Features()
	if err != nil {
		t.Fatalf("Features() error = %v", err)
	}
	if len(features) == 0 {
		t.Fatal("Features() returned no features")
	}
	t.Logf("device features: %s", strings.Join(features, ","))

	ok, err := device.HasFeature(features[0])
	if err != nil || !ok {
		t.Fatalf("HasFeature(%q) = %v, %v; want true, nil", features[0], ok, err)
	}
}

func TestE2E_Logcat(t *testing.T) {
	skipIfNoDevice(t)
	device := getFirstDevice(t)

	conn, err := device.OpenLogcat("-d -t 5")
	if err != nil {
		t.Fatalf("OpenLogcat() error = %v", err)
	}
	defer conn.Close()

	data, err := io.ReadAll(conn)
	if err != nil {
		t.Fatalf("reading logcat: %v", err)
	}
	t.Logf("logcat dumped %d bytes", len(data))
}

func TestE2E_WaitForDevice(t *testing.T) {
	skipIfNoDevice(t)
	device := getFirstDevice(t)

	if ok, err := device.WaitForDevice(); err != nil || !ok {
		t.Fatalf("WaitForDevice() = %v, %v; want true, nil", ok, err)
	}
	if err := device.WaitForDeviceWithTimeout(5 * time.Second); err != nil {
		t.Fatalf("WaitForDeviceWithTimeout() error = %v", err)
	}
}
