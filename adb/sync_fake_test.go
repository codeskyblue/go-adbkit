package adb

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
)

func fakeSyncService(handle func(conn net.Conn) error) fakeTransportHandler {
	return func(conn net.Conn, cmd string) error {
		if cmd != "sync:" {
			return fmt.Errorf("unexpected service command %q", cmd)
		}
		if err := fakeWriteStatus(conn, StatusOkay); err != nil {
			return err
		}
		if err := handle(conn); err != nil {
			return err
		}
		return errFakeConnDone
	}
}

func fakeStatBytes(mode, size, mtime uint32) []byte {
	b := make([]byte, 12)
	binary.LittleEndian.PutUint32(b[0:4], mode)
	binary.LittleEndian.PutUint32(b[4:8], size)
	binary.LittleEndian.PutUint32(b[8:12], mtime)
	return b
}

func fakeDentBytes(mode, size, mtime uint32, name string) []byte {
	b := make([]byte, 16)
	binary.LittleEndian.PutUint32(b[0:4], mode)
	binary.LittleEndian.PutUint32(b[4:8], size)
	binary.LittleEndian.PutUint32(b[8:12], mtime)
	binary.LittleEndian.PutUint32(b[12:16], uint32(len(name)))
	return append(b, name...)
}

func TestDeviceStat(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		srv := newFakeADBServer(t)
		srv.setTransport(fakeSyncService(func(conn net.Conn) error {
			cmd, arg, err := readSyncCommand(conn)
			if err != nil {
				return err
			}
			if cmd != SYNC_STAT || string(arg) != "/sdcard/file.txt" {
				return fmt.Errorf("unexpected sync request %q %q", cmd, arg)
			}
			if _, err := conn.Write([]byte(SYNC_STAT)); err != nil {
				return err
			}
			_, err = conn.Write(fakeStatBytes(0o100644, 42, 1700000000))
			return err
		}))

		stat, err := srv.client().Device(DeviceWithSerial("serial")).Stat("/sdcard/file.txt")
		if err != nil {
			t.Fatalf("Stat() error = %v", err)
		}
		if stat.Mode != 0o100644 || stat.Size != 42 || stat.Time != 1700000000 {
			t.Fatalf("Stat() = %+v", stat)
		}
	})

	t.Run("enoent", func(t *testing.T) {
		srv := newFakeADBServer(t)
		srv.setTransport(fakeSyncService(func(conn net.Conn) error {
			if _, _, err := readSyncCommand(conn); err != nil {
				return err
			}
			if _, err := conn.Write([]byte(SYNC_STAT)); err != nil {
				return err
			}
			_, err := conn.Write(fakeStatBytes(0, 0, 0))
			return err
		}))
		if _, err := srv.client().Device(DeviceWithSerial("serial")).Stat("/missing"); err == nil {
			t.Fatal("Stat() of a missing file should fail")
		}
	})

	t.Run("fail", func(t *testing.T) {
		srv := newFakeADBServer(t)
		srv.setTransport(fakeSyncService(func(conn net.Conn) error {
			if _, _, err := readSyncCommand(conn); err != nil {
				return err
			}
			if err := fakeWriteStatus(conn, StatusFail); err != nil {
				return err
			}
			return fakeWriteLengthPrefixed(conn, "permission denied")
		}))
		if _, err := srv.client().Device(DeviceWithSerial("serial")).Stat("/root/file"); err == nil {
			t.Fatal("Stat() should fail on FAIL reply")
		}
	})

	t.Run("unexpected reply", func(t *testing.T) {
		srv := newFakeADBServer(t)
		srv.setTransport(fakeSyncService(func(conn net.Conn) error {
			if _, _, err := readSyncCommand(conn); err != nil {
				return err
			}
			_, err := conn.Write([]byte("WHAT"))
			return err
		}))
		if _, err := srv.client().Device(DeviceWithSerial("serial")).Stat("/x"); err == nil {
			t.Fatal("Stat() should fail on an unexpected reply")
		}
	})
}

func TestDeviceReaddir(t *testing.T) {
	srv := newFakeADBServer(t)
	srv.setTransport(fakeSyncService(func(conn net.Conn) error {
		cmd, arg, err := readSyncCommand(conn)
		if err != nil {
			return err
		}
		if cmd != SYNC_LIST || string(arg) != "/sdcard" {
			return fmt.Errorf("unexpected sync request %q %q", cmd, arg)
		}
		for _, name := range []string{".", "..", "a.txt", "b.txt"} {
			if _, err := conn.Write([]byte(SYNC_DENT)); err != nil {
				return err
			}
			if _, err := conn.Write(fakeDentBytes(0o100644, 1, 2, name)); err != nil {
				return err
			}
		}
		if _, err := conn.Write([]byte(SYNC_DONE)); err != nil {
			return err
		}
		_, err = conn.Write(make([]byte, 16))
		return err
	}))

	files, err := srv.client().Device(DeviceWithSerial("serial")).Readdir("/sdcard")
	if err != nil {
		t.Fatalf("Readdir() error = %v", err)
	}
	if strings.Join(files, ",") != "a.txt,b.txt" {
		t.Fatalf("Readdir() = %v, want [a.txt b.txt]", files)
	}

	t.Run("fail", func(t *testing.T) {
		failing := newFakeADBServer(t)
		failing.setTransport(fakeSyncService(func(conn net.Conn) error {
			if _, _, err := readSyncCommand(conn); err != nil {
				return err
			}
			if err := fakeWriteStatus(conn, StatusFail); err != nil {
				return err
			}
			return fakeWriteLengthPrefixed(conn, "not a directory")
		}))
		if _, err := failing.client().Device(DeviceWithSerial("serial")).Readdir("/x"); err == nil {
			t.Fatal("Readdir() should fail on FAIL reply")
		}
	})

	t.Run("unexpected reply", func(t *testing.T) {
		unexpected := newFakeADBServer(t)
		unexpected.setTransport(fakeSyncService(func(conn net.Conn) error {
			if _, _, err := readSyncCommand(conn); err != nil {
				return err
			}
			_, err := conn.Write([]byte("WHAT"))
			return err
		}))
		if _, err := unexpected.client().Device(DeviceWithSerial("serial")).Readdir("/x"); err == nil {
			t.Fatal("Readdir() should fail on an unexpected reply")
		}
	})
}

func TestDeviceReadFile(t *testing.T) {
	content := []byte("hello adb")
	srv := newFakeADBServer(t)
	srv.setTransport(fakeSyncService(func(conn net.Conn) error {
		cmd, arg, err := readSyncCommand(conn)
		if err != nil {
			return err
		}
		if cmd != SYNC_RECV || string(arg) != "/sdcard/file.txt" {
			return fmt.Errorf("unexpected sync request %q %q", cmd, arg)
		}
		if _, err := conn.Write([]byte(SYNC_DATA)); err != nil {
			return err
		}
		if err := binary.Write(conn, binary.LittleEndian, uint32(len(content))); err != nil {
			return err
		}
		if _, err := conn.Write(content); err != nil {
			return err
		}
		if _, err := conn.Write([]byte(SYNC_DONE)); err != nil {
			return err
		}
		_, err = conn.Write(make([]byte, 4))
		return err
	}))

	data, err := srv.client().Device(DeviceWithSerial("serial")).ReadFile("/sdcard/file.txt")
	if err != nil {
		t.Fatalf("ReadFile() error = %v", err)
	}
	if !bytes.Equal(data, content) {
		t.Fatalf("ReadFile() = %q, want %q", data, content)
	}

	t.Run("fail", func(t *testing.T) {
		failing := newFakeADBServer(t)
		failing.setTransport(fakeSyncService(func(conn net.Conn) error {
			if _, _, err := readSyncCommand(conn); err != nil {
				return err
			}
			if err := fakeWriteStatus(conn, StatusFail); err != nil {
				return err
			}
			return fakeWriteLengthPrefixed(conn, "no such file")
		}))
		if _, err := failing.client().Device(DeviceWithSerial("serial")).ReadFile("/x"); err == nil {
			t.Fatal("ReadFile() should fail on FAIL reply")
		}
	})
}

func TestDevicePushSyncErrors(t *testing.T) {
	t.Run("reader error", func(t *testing.T) {
		srv := newFakeADBServer(t)
		srv.setTransport(fakeSyncService(func(conn net.Conn) error {
			cmd, _, err := readSyncCommand(conn)
			if err != nil {
				return err
			}
			if cmd != SYNC_SEND {
				return fmt.Errorf("unexpected sync command %q", cmd)
			}
			// Wait for the client to abort and close.
			_, _ = io.Copy(io.Discard, conn)
			return nil
		}))

		err := srv.client().Device(DeviceWithSerial("serial")).Push(
			errorReader{errors.New("read failed")}, "/sdcard/x", 0644)
		if err == nil {
			t.Fatal("Push() should propagate reader errors")
		}
	})

	t.Run("final FAIL", func(t *testing.T) {
		srv := newFakeADBServer(t)
		srv.setTransport(fakeSyncService(func(conn net.Conn) error {
			cmd, _, err := readSyncCommand(conn)
			if err != nil {
				return err
			}
			if cmd != SYNC_SEND {
				return fmt.Errorf("unexpected sync command %q", cmd)
			}
			reply := make([]byte, 4)
			for {
				if _, err := io.ReadFull(conn, reply); err != nil {
					return err
				}
				switch string(reply) {
				case SYNC_DATA:
					lenBuf := make([]byte, 4)
					if _, err := io.ReadFull(conn, lenBuf); err != nil {
						return err
					}
					if _, err := io.CopyN(io.Discard, conn, int64(binary.LittleEndian.Uint32(lenBuf))); err != nil {
						return err
					}
				case SYNC_DONE:
					if err := fakeWriteStatus(conn, StatusFail); err != nil {
						return err
					}
					return fakeWriteLengthPrefixed(conn, "no space left")
				default:
					return fmt.Errorf("unexpected sync command %q", reply)
				}
			}
		}))

		err := srv.client().Device(DeviceWithSerial("serial")).Push(
			strings.NewReader("data"), "/sdcard/x", 0644)
		if err == nil {
			t.Fatal("Push() should fail when the device rejects the transfer")
		}
	})
}

type errorReader struct{ err error }

func (r errorReader) Read([]byte) (int, error) { return 0, r.err }

func TestSyncServiceCloseWithoutConn(t *testing.T) {
	s := &SyncService{}
	if err := s.Close(); err != nil {
		t.Fatalf("Close() = %v, want nil", err)
	}
}

func TestSyncServicePushContent(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()

	content := []byte("streamed")
	go func() {
		if _, _, err := readSyncCommand(server); err != nil {
			return
		}
		reply := make([]byte, 4)
		_, _ = io.ReadFull(server, reply) // DATA
		lenBuf := make([]byte, 4)
		_, _ = io.ReadFull(server, lenBuf)
		_, _ = io.CopyN(io.Discard, server, int64(binary.LittleEndian.Uint32(lenBuf)))
		_, _ = io.ReadFull(server, reply) // DONE
		_, _ = io.ReadFull(server, make([]byte, 4))
		_, _ = server.Write([]byte(StatusOkay + "0000"))
	}()

	service := &SyncService{conn: client}
	if err := service.PushContent(content, "/sdcard/x", SyncPushOptions{}); err != nil {
		t.Fatalf("PushContent() error = %v", err)
	}
}
