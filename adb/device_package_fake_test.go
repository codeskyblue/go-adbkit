package adb

import (
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// fakeSyncSend consumes a SEND transfer and acknowledges it.
func fakeSyncSend(conn net.Conn) error {
	cmd, _, err := readSyncCommand(conn)
	if err != nil {
		return err
	}
	if cmd != SYNC_SEND {
		return fmt.Errorf("unexpected sync command %q", cmd)
	}

	header := make([]byte, 8)
	for {
		if _, err := io.ReadFull(conn, header); err != nil {
			return err
		}
		switch string(header[:4]) {
		case SYNC_DATA:
			if _, err := io.CopyN(io.Discard, conn, int64(binary.LittleEndian.Uint32(header[4:]))); err != nil {
				return err
			}
		case SYNC_DONE:
			_, err := conn.Write([]byte(StatusOkay + "0000"))
			return err
		default:
			return fmt.Errorf("unexpected sync command %q", header[:4])
		}
	}
}

func TestDevicePackages(t *testing.T) {
	srv := newFakeADBServer(t)
	srv.setTransport(fakeShellMapHandler(map[string]string{
		"shell:pm list packages":   "package:com.a\npackage:com.b\nnoise\n",
		"shell:pm clear com.a":     "Success\n",
		"shell:pm uninstall com.a": "Success\n",
		"shell:pm path com.a":      "package:/data/app/com.a/base.apk\n",
		"shell:pm path com.b":      "",
	}))
	device := srv.client().Device(DeviceWithSerial("serial"))

	packages, err := device.GetPackages()
	if err != nil {
		t.Fatalf("GetPackages() error = %v", err)
	}
	if strings.Join(packages, ",") != "com.a,com.b" {
		t.Fatalf("GetPackages() = %v", packages)
	}

	if ok, err := device.ClearPackageData("com.a"); err != nil || !ok {
		t.Fatalf("ClearPackageData() = %v, %v", ok, err)
	}
	if ok, err := device.Uninstall("com.a"); err != nil || !ok {
		t.Fatalf("Uninstall() = %v, %v", ok, err)
	}
	if ok, err := device.IsInstalled("com.a"); err != nil || !ok {
		t.Fatalf("IsInstalled(com.a) = %v, %v", ok, err)
	}
	if ok, err := device.IsInstalled("com.b"); err != nil || ok {
		t.Fatalf("IsInstalled(com.b) = %v, %v", ok, err)
	}
}

func TestDeviceInstallRemote(t *testing.T) {
	srv := newFakeADBServer(t)
	srv.setTransport(fakeShellMapHandler(map[string]string{
		"shell:pm install -r /sdcard/app.apk": "Success\n",
		"shell:rm -f /sdcard/app.apk":         "",
	}))
	device := srv.client().Device(DeviceWithSerial("serial"))

	ok, err := device.InstallRemote("/sdcard/app.apk")
	if err != nil || !ok {
		t.Fatalf("InstallRemote() = %v, %v; want true, nil", ok, err)
	}
}

func TestDeviceInstallAbbExec(t *testing.T) {
	apk := []byte("APK-CONTENT")
	apkPath := filepath.Join(t.TempDir(), "app.apk")
	if err := os.WriteFile(apkPath, apk, 0o644); err != nil {
		t.Fatalf("write APK: %v", err)
	}

	srv := newFakeADBServer(t)
	srv.setHost(func(conn net.Conn, cmd string) error {
		if cmd != "host-serial:serial:features" {
			return fakeWriteFail(conn, "unexpected host command: "+cmd)
		}
		return fakeWritePayload(conn, "abb_exec")
	})
	srv.setTransport(func(conn net.Conn, cmd string) error {
		if !strings.HasPrefix(cmd, "abb_exec:") {
			return fmt.Errorf("unexpected service command %q", cmd)
		}
		size, err := strconv.Atoi(cmd[strings.LastIndex(cmd, "\x00")+1:])
		if err != nil {
			return err
		}
		if err := fakeWriteStatus(conn, StatusOkay); err != nil {
			return err
		}
		if _, err := io.CopyN(io.Discard, conn, int64(size)); err != nil {
			return err
		}
		if _, err := io.WriteString(conn, "Success\n"); err != nil {
			return err
		}
		return errFakeConnDone
	})

	var last InstallProgress
	ok, err := srv.client().Device(DeviceWithSerial("serial")).InstallWithProgress(apkPath, func(p InstallProgress) {
		last = p
	})
	if err != nil || !ok {
		t.Fatalf("InstallWithProgress() = %v, %v; want true, nil", ok, err)
	}
	if last.Sent != int64(len(apk)) || last.Total != int64(len(apk)) {
		t.Fatalf("final progress = %+v, want Sent=Total=%d", last, len(apk))
	}
}

func TestDeviceInstallAbbExecFailure(t *testing.T) {
	apkPath := filepath.Join(t.TempDir(), "app.apk")
	if err := os.WriteFile(apkPath, []byte("APK"), 0o644); err != nil {
		t.Fatalf("write APK: %v", err)
	}

	t.Run("rejected command", func(t *testing.T) {
		srv := newFakeADBServer(t)
		srv.setHost(func(conn net.Conn, cmd string) error {
			return fakeWritePayload(conn, "abb_exec")
		})
		srv.setTransport(func(conn net.Conn, cmd string) error {
			if err := fakeWriteStatus(conn, StatusFail); err != nil {
				return err
			}
			return fakeWriteLengthPrefixed(conn, "service not found")
		})
		if ok, err := srv.client().Device(DeviceWithSerial("serial")).Install(apkPath); err == nil || ok {
			t.Fatalf("Install() = %v, %v; want false, error", ok, err)
		}
	})

	t.Run("package rejected", func(t *testing.T) {
		srv := newFakeADBServer(t)
		srv.setHost(func(conn net.Conn, cmd string) error {
			return fakeWritePayload(conn, "abb_exec")
		})
		srv.setTransport(func(conn net.Conn, cmd string) error {
			if err := fakeWriteStatus(conn, StatusOkay); err != nil {
				return err
			}
			if _, err := io.CopyN(io.Discard, conn, 3); err != nil {
				return err
			}
			if _, err := io.WriteString(conn, "Failure [INSTALL_FAILED_INVALID_APK]\n"); err != nil {
				return err
			}
			return errFakeConnDone
		})
		if ok, err := srv.client().Device(DeviceWithSerial("serial")).Install(apkPath); err == nil || ok {
			t.Fatalf("Install() = %v, %v; want false, error", ok, err)
		}
	})
}

func TestDeviceInstallPushFallback(t *testing.T) {
	apk := []byte("APK-DATA")
	apkPath := filepath.Join(t.TempDir(), "app.apk")
	if err := os.WriteFile(apkPath, apk, 0o644); err != nil {
		t.Fatalf("write APK: %v", err)
	}

	srv := newFakeADBServer(t)
	// Feature lookup fails, forcing the push + pm install fallback.
	srv.setHost(func(conn net.Conn, cmd string) error {
		return fakeWriteFail(conn, "unsupported")
	})
	srv.setTransport(func(conn net.Conn, cmd string) error {
		switch {
		case cmd == "sync:":
			return fakeSyncService(fakeSyncSend)(conn, cmd)
		case cmd == "shell:pm install -r /data/local/tmp/install.apk":
			return fakeShellHandler("Success\n")(conn, cmd)
		case strings.HasPrefix(cmd, "shell:rm -f "):
			return fakeShellHandler("")(conn, cmd)
		default:
			return fmt.Errorf("unexpected service command %q", cmd)
		}
	})

	ok, err := srv.client().Device(DeviceWithSerial("serial")).Install(apkPath)
	if err != nil || !ok {
		t.Fatalf("Install() = %v, %v; want true, nil", ok, err)
	}

	// Missing APK path with the fallback taken.
	if ok, err := srv.client().Device(DeviceWithSerial("serial")).Install(filepath.Join(t.TempDir(), "missing.apk")); err == nil || ok {
		t.Fatalf("Install(missing) = %v, %v; want false, error", ok, err)
	}
}

func TestPmResultBranches(t *testing.T) {
	if ok, err := pmResult("adb install", "Success\n"); err != nil || !ok {
		t.Fatalf("pmResult(Success) = %v, %v", ok, err)
	}
	if ok, err := pmResult("adb install", "   "); err == nil || ok {
		t.Fatalf("pmResult(empty) = %v, %v; want false, error", ok, err)
	}
	if ok, err := pmResult("adb install", "Failure [x]"); err == nil || ok {
		t.Fatalf("pmResult(Failure) = %v, %v; want false, error", ok, err)
	}
}
