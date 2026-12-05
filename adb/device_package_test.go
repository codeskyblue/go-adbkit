package adb

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAbbExecInstallCommand(t *testing.T) {
	got := abbExecInstallCommand(1234)
	want := "abb_exec:package\x00install\x00-r\x00-S\x001234"
	if got != want {
		t.Fatalf("abbExecInstallCommand() = %q, want %q", got, want)
	}
	if strings.Contains(got, " ") {
		t.Error("abb_exec arguments must be NUL separated, not space separated")
	}
}

func TestInstallUsesAbbExec(t *testing.T) {
	const serial = "08a3d291"

	apk := []byte("APKDATA")
	apkPath := filepath.Join(t.TempDir(), "app.apk")
	if err := os.WriteFile(apkPath, apk, 0o644); err != nil {
		t.Fatalf("write APK: %v", err)
	}

	client := NewTestClient(buildScript(
		scriptRequest("host-serial:"+serial+":features"),
		scriptResponse([]byte(StatusOkay+"0008abb_exec")),
		scriptRequest("host:transport:"+serial),
		scriptResponse([]byte(StatusOkay)),
		scriptRequest(abbExecInstallCommand(int64(len(apk)))),
		scriptPacket{request: true, data: apk},
		scriptResponse([]byte(StatusOkay+"Success\n")),
	))
	device := client.Device(DeviceWithSerial(serial))

	installed, err := device.Install(apkPath)
	if err != nil {
		t.Fatalf("Install() error = %v", err)
	}
	if !installed {
		t.Fatal("Install() = false, want true")
	}
	if err := client.Conn.CheckRequest(); err != nil {
		t.Fatalf("CheckRequest error = %v", err)
	}
}
