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

func TestInstallAbbExecFailureReturnsDeviceOutput(t *testing.T) {
	const serial = "08a3d291"
	const failure = "Failure [INSTALL_FAILED_DEPRECATED_SDK_VERSION: App package must target at least SDK version 23, but found 19]\n"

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
		scriptResponse([]byte(StatusOkay+failure)),
	))
	device := client.Device(DeviceWithSerial(serial))

	installed, err := device.Install(apkPath)
	if installed {
		t.Fatal("Install() = true, want false")
	}
	if err == nil {
		t.Fatal("Install() error = nil, want the device failure output")
	}
	if !strings.Contains(err.Error(), "INSTALL_FAILED_DEPRECATED_SDK_VERSION") {
		t.Fatalf("Install() error = %q, want it to include the device failure", err)
	}
	if err := client.Conn.CheckRequest(); err != nil {
		t.Fatalf("CheckRequest error = %v", err)
	}
}

func TestPmResult(t *testing.T) {
	tests := []struct {
		name    string
		output  string
		wantOK  bool
		wantErr string
	}{
		{name: "success", output: "Success\n", wantOK: true},
		{name: "success after streamed install", output: "Performing Streamed Install\nSuccess\n", wantOK: true},
		{name: "failure", output: "Failure [INSTALL_FAILED_INVALID_APK]\n", wantErr: "INSTALL_FAILED_INVALID_APK"},
		{name: "empty", output: "  \n", wantErr: "no output from device"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ok, err := pmResult("adb install", tt.output)
			if ok != tt.wantOK {
				t.Fatalf("pmResult() ok = %v, want %v", ok, tt.wantOK)
			}
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("pmResult() error = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("pmResult() error = %v, want it to include %q", err, tt.wantErr)
			}
		})
	}
}
