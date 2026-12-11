package adb

import (
	"context"
	"io"
	"net"
	"testing"
)

func TestDeviceNetworkCommands(t *testing.T) {
	srv := newFakeADBServer(t)
	srv.setTransport(func(conn net.Conn, cmd string) error {
		switch cmd {
		case "tcpip:5555":
			if err := fakeWriteStatus(conn, StatusOkay); err != nil {
				return err
			}
			if _, err := io.WriteString(conn, "restarting in TCP mode port: 5555\n"); err != nil {
				return err
			}
			return errFakeConnDone
		default:
			return fakeWriteStatus(conn, StatusOkay)
		}
	})

	device := srv.client().Device(DeviceWithSerial("serial"))

	ok, err := device.TcpIp(0)
	if err != nil || !ok {
		t.Fatalf("TcpIp(0) = %v, %v; want true, nil", ok, err)
	}
	ok, err = device.Usb()
	if err != nil || !ok {
		t.Fatalf("Usb() = %v, %v; want true, nil", ok, err)
	}

	for name, open := range map[string]func() (net.Conn, error){
		"OpenLocal": func() (net.Conn, error) { return device.OpenLocal("/dev/socket/adb") },
		"OpenLog":   func() (net.Conn, error) { return device.OpenLog("main") },
		"OpenSocket": func() (net.Conn, error) {
			return device.OpenSocket("tcp:8080")
		},
		"OpenSocketContext": func() (net.Conn, error) {
			return device.OpenSocketContext(context.Background(), "localabstract:scrcpy")
		},
	} {
		conn, err := open()
		if err != nil {
			t.Fatalf("%s() error = %v", name, err)
		}
		conn.Close()
	}
}

func TestDeviceNetworkErrors(t *testing.T) {
	srv := newFakeADBServer(t)
	srv.setTransport(func(conn net.Conn, cmd string) error {
		return fakeWriteFail(conn, "command failed")
	})
	device := srv.client().Device(DeviceWithSerial("serial"))

	if ok, err := device.TcpIp(5555); err == nil || ok {
		t.Fatalf("TcpIp() = %v, %v; want false, error", ok, err)
	}
	if ok, err := device.Usb(); err == nil || ok {
		t.Fatalf("Usb() = %v, %v; want false, error", ok, err)
	}
	if _, err := device.OpenLocal("/dev/socket/adb"); err == nil {
		t.Fatal("OpenLocal() should fail on FAIL status")
	}
	if _, err := device.OpenSocket("tcp:8080"); err == nil {
		t.Fatal("OpenSocket() should fail on FAIL status")
	}
}
