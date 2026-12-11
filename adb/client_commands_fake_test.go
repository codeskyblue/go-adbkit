package adb

import (
	"bytes"
	"net"
	"strings"
	"testing"
)

func TestClientConnectAndDisconnect(t *testing.T) {
	srv := newFakeADBServer(t)
	srv.setHost(func(conn net.Conn, cmd string) error {
		switch {
		case cmd == "host:connect:192.168.1.10:5555":
			return fakeWritePayload(conn, "connected to 192.168.1.10:5555\n")
		case cmd == "host:disconnect:192.168.1.10:5555":
			return fakeWritePayload(conn, "disconnected 192.168.1.10:5555\n")
		default:
			return fakeWriteFail(conn, "unexpected host command: "+cmd)
		}
	})

	client := srv.client()

	msg, err := client.Connect("192.168.1.10:5555")
	if err != nil {
		t.Fatalf("Connect() error = %v", err)
	}
	if !strings.Contains(msg, "connected to") {
		t.Fatalf("Connect() = %q", msg)
	}

	msg, err = client.Disconnect("192.168.1.10:5555")
	if err != nil {
		t.Fatalf("Disconnect() error = %v", err)
	}
	if !strings.Contains(msg, "disconnected") {
		t.Fatalf("Disconnect() = %q", msg)
	}

	// Connect with host:port parsing error.
	if _, err := client.Connect("host:notaport"); err == nil {
		t.Fatal("Connect() with an invalid port should fail")
	}
}

func TestClientListDevicesWithPaths(t *testing.T) {
	srv := newFakeADBServer(t)
	srv.setHost(func(conn net.Conn, cmd string) error {
		if cmd != "host:devices-l" {
			return fakeWriteFail(conn, "unexpected host command: "+cmd)
		}
		return fakeWritePayload(conn, "aaa\tdevice\tPixel\tusb:1\nbbb\toffline\t\n")
	})

	devices, err := srv.client().ListDevicesWithPaths()
	if err != nil {
		t.Fatalf("ListDevicesWithPaths() error = %v", err)
	}
	if len(devices) != 2 {
		t.Fatalf("ListDevicesWithPaths() = %+v", devices)
	}
	if devices[0].Serial != "aaa" || devices[0].Model != "Pixel" || devices[0].Device != "usb:1" {
		t.Fatalf("first device = %+v", devices[0])
	}
	if devices[1].Serial != "bbb" || devices[1].State != "offline" {
		t.Fatalf("second device = %+v", devices[1])
	}
}

func TestClientTrackDevices(t *testing.T) {
	srv := newFakeADBServer(t)
	srv.setHost(func(conn net.Conn, cmd string) error {
		if cmd != "host:track-devices" {
			return fakeWriteFail(conn, "unexpected host command: "+cmd)
		}
		return fakeWriteStatus(conn, StatusOkay)
	})

	conn, err := srv.client().TrackDevices()
	if err != nil {
		t.Fatalf("TrackDevices() error = %v", err)
	}
	conn.Close()
}

func TestClientTrackDevicesWithCallback(t *testing.T) {
	srv := newFakeADBServer(t)
	srv.setHost(func(conn net.Conn, cmd string) error {
		if cmd != "host:track-devices" {
			return fakeWriteFail(conn, "unexpected host command: "+cmd)
		}
		if err := fakeWriteStatus(conn, StatusOkay); err != nil {
			return err
		}
		if err := fakeWriteLengthPrefixed(conn, "aaa\tdevice\nbbb\toffline\n"); err != nil {
			return err
		}
		return errFakeConnDone
	})

	var updates [][]DeviceInfo
	err := srv.client().TrackDevicesWithCallback(func(devices []DeviceInfo) {
		updates = append(updates, devices)
	})
	if err != nil {
		t.Fatalf("TrackDevicesWithCallback() error = %v", err)
	}
	if len(updates) != 1 || len(updates[0]) != 2 {
		t.Fatalf("updates = %+v", updates)
	}
	if updates[0][0].Serial != "aaa" || updates[0][1].State != "offline" {
		t.Fatalf("updates = %+v", updates)
	}
}

func TestClientTrackDevicesFailure(t *testing.T) {
	srv := newFakeADBServer(t)
	srv.setHost(func(conn net.Conn, cmd string) error {
		return fakeWriteFail(conn, "tracking refused")
	})
	if _, err := srv.client().TrackDevices(); err == nil {
		t.Fatal("TrackDevices() should fail on a FAIL reply")
	}
}

func TestParseDevicesList(t *testing.T) {
	devices := parseDevicesList("aaa device bbb offline ccc")
	if len(devices) != 2 {
		t.Fatalf("parseDevicesList() = %+v", devices)
	}
	if devices[0].Serial != "aaa" || devices[0].State != "device" {
		t.Fatalf("parseDevicesList()[0] = %+v", devices[0])
	}
	if devices[1].Serial != "bbb" || devices[1].State != "offline" {
		t.Fatalf("parseDevicesList()[1] = %+v", devices[1])
	}
	if got := parseDevicesList("odd"); len(got) != 0 {
		t.Fatalf("parseDevicesList(odd) = %+v", got)
	}
}

func TestParseHostPort(t *testing.T) {
	host, port, err := ParseHostPort("192.168.1.10", 5555)
	if err != nil || host != "192.168.1.10" || port != 5555 {
		t.Fatalf("ParseHostPort(default) = %q, %d, %v", host, port, err)
	}
	host, port, err = ParseHostPort("192.168.1.10:6666", 5555)
	if err != nil || host != "192.168.1.10" || port != 6666 {
		t.Fatalf("ParseHostPort(port) = %q, %d, %v", host, port, err)
	}
	if _, _, err := ParseHostPort("192.168.1.10:abc", 5555); err == nil {
		t.Fatal("ParseHostPort() with an invalid port should fail")
	}
}

func TestClientVersionInvalidPayload(t *testing.T) {
	srv := newFakeADBServer(t)
	srv.setHost(func(conn net.Conn, cmd string) error {
		return fakeWritePayload(conn, "zzzz")
	})
	if _, err := srv.client().Version(); err == nil {
		t.Fatal("Version() should fail on a non-hex payload")
	}
}

func TestClientConnection(t *testing.T) {
	srv := newFakeADBServer(t)
	conn, err := srv.client().Connection()
	if err != nil {
		t.Fatalf("Connection() error = %v", err)
	}
	if conn == nil {
		t.Fatal("Connection() = nil")
	}
	conn.Close()
}

func TestSendHostCommandParseErrorFallsBackToRawRead(t *testing.T) {
	srv := newFakeADBServer(t)
	srv.setHost(func(conn net.Conn, cmd string) error {
		// A valid status followed by an invalid length prefix: the client
		// should return the remaining bytes as a raw payload.
		if _, err := conn.Write([]byte(StatusOkay + "zzzzraw")); err != nil {
			return err
		}
		return errFakeConnDone
	})

	payload, err := srv.client().SendHostCommand("host:raw")
	if err != nil {
		t.Fatalf("SendHostCommand() error = %v", err)
	}
	if !bytes.Equal(payload, []byte("raw")) {
		t.Fatalf("SendHostCommand() = %q, want %q", payload, "raw")
	}
}

func TestSendHostCommandContextFailStatus(t *testing.T) {
	srv := newFakeADBServer(t)
	srv.setHost(func(conn net.Conn, cmd string) error {
		return fakeWriteFail(conn, "server refused")
	})
	if _, err := srv.client().SendHostCommand("host:fail"); err == nil || !strings.Contains(err.Error(), "server refused") {
		t.Fatalf("SendHostCommand() error = %v, want server refused", err)
	}
}
