package adb

import (
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
)

// fakeSequenceShell replies with consecutive outputs, one per connection.
func fakeSequenceShell(outputs ...string) fakeTransportHandler {
	var mu sync.Mutex
	next := 0
	return func(conn net.Conn, cmd string) error {
		if !strings.HasPrefix(cmd, "shell:") {
			return fmt.Errorf("unexpected service command %q", cmd)
		}
		mu.Lock()
		output := outputs[len(outputs)-1]
		if next < len(outputs) {
			output = outputs[next]
		}
		next++
		mu.Unlock()

		if err := fakeWriteStatus(conn, StatusOkay); err != nil {
			return err
		}
		if _, err := conn.Write([]byte(output)); err != nil {
			return err
		}
		return errFakeConnDone
	}
}

func TestBuildActivityAndServiceArgs(t *testing.T) {
	activity := buildActivityCommandArgs(StartActivityOptions{
		Action:       "android.intent.action.VIEW",
		Data:         "https://example.com",
		Type:         "text/plain",
		Category:     []string{"android.intent.category.DEFAULT", "android.intent.category.BROWSABLE"},
		Component:    "com.example/.Main",
		Flags:        []string{"0x10000000"},
		User:         10,
		Extras:       map[string]string{"key": "value"},
		Wait:         true,
		WaitForDebug: true,
	}, "am start")

	joined := strings.Join(activity, " ")
	for _, want := range []string{
		"am start",
		"-a android.intent.action.VIEW",
		"-d https://example.com",
		"-t text/plain",
		"-c android.intent.category.DEFAULT",
		"-n com.example/.Main",
		"-f 0x10000000",
		"--es key value",
		"-W",
		"-D",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("buildActivityCommandArgs() = %q, missing %q", joined, want)
		}
	}

	service := buildServiceCommandArgs(StartServiceOptions{
		Action:    "android.intent.action.START",
		Data:      "content://x",
		Type:      "text/plain",
		Component: "com.example/.Service",
		User:      10,
		Extras:    map[string]string{"key": "value"},
	}, "am startservice")
	joined = strings.Join(service, " ")
	for _, want := range []string{
		"am startservice",
		"-a android.intent.action.START",
		"-d content://x",
		"-t text/plain",
		"-n com.example/.Service",
		"--es key value",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("buildServiceCommandArgs() = %q, missing %q", joined, want)
		}
	}

	if got := buildActivityCommandArgs(StartActivityOptions{}, "am start"); len(got) != 1 {
		t.Errorf("empty activity args = %v, want just the base command", got)
	}
	if got := buildServiceCommandArgs(StartServiceOptions{}, "am startservice"); len(got) != 1 {
		t.Errorf("empty service args = %v, want just the base command", got)
	}
}

func TestDeviceStartActivity(t *testing.T) {
	srv := newFakeADBServer(t)
	srv.setTransport(fakeSequenceShell(
		"Starting: Intent { act=android.intent.action.VIEW }\n",
		"Error: Activity not started\n",
		"Error: No user with id 10\n",
		"Starting: Intent { }\n",
	))
	device := srv.client().Device(DeviceWithSerial("serial"))

	ok, err := device.StartActivity(StartActivityOptions{
		Action: "android.intent.action.VIEW",
		User:   10,
	})
	if err != nil || !ok {
		t.Fatalf("StartActivity() = %v, %v; want true, nil", ok, err)
	}

	ok, err = device.StartActivity(StartActivityOptions{Action: "android.intent.action.VIEW"})
	if err != nil || ok {
		t.Fatalf("StartActivity(error output) = %v, %v; want false, nil", ok, err)
	}

	// "No user" triggers a retry with user 0 and the second attempt succeeds.
	ok, err = device.StartActivity(StartActivityOptions{
		Action: "android.intent.action.VIEW",
		User:   10,
	})
	if err != nil || !ok {
		t.Fatalf("StartActivity(retry) = %v, %v; want true, nil", ok, err)
	}
}

func TestDeviceStartActivityRunError(t *testing.T) {
	srv := newFakeADBServer(t)
	srv.setTransport(func(conn net.Conn, cmd string) error {
		return fakeWriteFail(conn, "command failed")
	})
	device := srv.client().Device(DeviceWithSerial("serial"))
	if ok, err := device.StartActivity(StartActivityOptions{}); err == nil || ok {
		t.Fatalf("StartActivity() = %v, %v; want false, error", ok, err)
	}
}

func TestDeviceStartService(t *testing.T) {
	srv := newFakeADBServer(t)
	srv.setTransport(fakeSequenceShell(
		"Starting service: Intent { }\n",
		"Error: not found\n",
		"Error: --user 10 not allowed\n",
		"Starting service: Intent { }\n",
	))
	device := srv.client().Device(DeviceWithSerial("serial"))

	ok, err := device.StartService(StartServiceOptions{
		Action: "android.intent.action.START",
		User:   10,
	})
	if err != nil || !ok {
		t.Fatalf("StartService() = %v, %v; want true, nil", ok, err)
	}

	ok, err = device.StartService(StartServiceOptions{Action: "android.intent.action.START"})
	if err != nil || ok {
		t.Fatalf("StartService(error output) = %v, %v; want false, nil", ok, err)
	}

	ok, err = device.StartService(StartServiceOptions{
		Action: "android.intent.action.START",
		User:   10,
	})
	if err != nil || !ok {
		t.Fatalf("StartService(retry) = %v, %v; want true, nil", ok, err)
	}
}

func TestDeviceStartServiceRunError(t *testing.T) {
	srv := newFakeADBServer(t)
	srv.setTransport(func(conn net.Conn, cmd string) error {
		return fakeWriteFail(conn, "command failed")
	})
	device := srv.client().Device(DeviceWithSerial("serial"))
	if ok, err := device.StartService(StartServiceOptions{}); err == nil || ok {
		t.Fatalf("StartService() = %v, %v; want false, error", ok, err)
	}
}
