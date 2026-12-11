package adb

import (
	"fmt"
	"net"
	"strings"
	"testing"
)

func TestDeviceForwardAndRemove(t *testing.T) {
	srv := newFakeADBServer(t)
	srv.setHost(func(conn net.Conn, cmd string) error {
		switch {
		case strings.HasPrefix(cmd, "host-serial:serial:forward:"),
			strings.HasPrefix(cmd, "host-serial:serial:killforward:"):
			// Forwarding replies with two consecutive statuses.
			_, err := conn.Write([]byte(StatusOkay + StatusOkay))
			return err
		default:
			return fakeWriteFail(conn, "unexpected host command: "+cmd)
		}
	})

	device := srv.client().Device(DeviceWithSerial("serial"))

	ok, err := device.Forward("tcp:8080", "tcp:9090")
	if err != nil || !ok {
		t.Fatalf("Forward() = %v, %v; want true, nil", ok, err)
	}
	ok, err = device.ForwardRemove("tcp:8080")
	if err != nil || !ok {
		t.Fatalf("ForwardRemove() = %v, %v; want true, nil", ok, err)
	}
}

func TestDeviceForwardFailures(t *testing.T) {
	srv := newFakeADBServer(t)
	srv.setHost(func(conn net.Conn, cmd string) error {
		return fakeWriteFail(conn, "forward denied")
	})
	device := srv.client().Device(DeviceWithSerial("serial"))
	if ok, err := device.Forward("tcp:1", "tcp:2"); err == nil || ok {
		t.Fatalf("Forward() = %v, %v; want false, error", ok, err)
	}

	secondFails := newFakeADBServer(t)
	secondFails.setHost(func(conn net.Conn, cmd string) error {
		if _, err := conn.Write([]byte(StatusOkay)); err != nil {
			return err
		}
		return fakeWriteFail(conn, "forward denied")
	})
	device = secondFails.client().Device(DeviceWithSerial("serial"))
	if ok, err := device.Forward("tcp:1", "tcp:2"); err == nil || ok {
		t.Fatalf("Forward() = %v, %v; want false, error", ok, err)
	}
	if ok, err := device.ForwardRemove("tcp:1"); err == nil || ok {
		t.Fatalf("ForwardRemove() = %v, %v; want false, error", ok, err)
	}
}

func TestDeviceReverseAndList(t *testing.T) {
	srv := newFakeADBServer(t)
	srv.setTransport(func(conn net.Conn, cmd string) error {
		switch {
		case cmd == "reverse:forward:localabstract:x;tcp:1234",
			cmd == "reverse:killforward:localabstract:x":
			_, err := conn.Write([]byte(StatusOkay + StatusOkay))
			return err
		case cmd == "reverse:list-forward":
			if err := fakeWriteStatus(conn, StatusOkay); err != nil {
				return err
			}
			return fakeWriteLengthPrefixed(conn, "localabstract:x tcp:1234\nlocalabstract:y tcp:5678\n")
		default:
			return fmt.Errorf("unexpected service command %q", cmd)
		}
	})

	device := srv.client().Device(DeviceWithSerial("serial"))

	ok, err := device.Reverse("localabstract:x", "tcp:1234")
	if err != nil || !ok {
		t.Fatalf("Reverse() = %v, %v; want true, nil", ok, err)
	}
	ok, err = device.ReverseRemove("localabstract:x")
	if err != nil || !ok {
		t.Fatalf("ReverseRemove() = %v, %v; want true, nil", ok, err)
	}

	entries, err := device.ListReverses()
	if err != nil {
		t.Fatalf("ListReverses() error = %v", err)
	}
	if len(entries) != 2 || entries[0].Remote != "localabstract:x" || entries[0].Local != "tcp:1234" {
		t.Fatalf("ListReverses() = %+v", entries)
	}

	empty := newFakeADBServer(t)
	empty.setTransport(func(conn net.Conn, cmd string) error {
		if err := fakeWriteStatus(conn, StatusOkay); err != nil {
			return err
		}
		return fakeWriteLengthPrefixed(conn, "")
	})
	entries, err = empty.client().Device(DeviceWithSerial("serial")).ListReverses()
	if err != nil || len(entries) != 0 {
		t.Fatalf("ListReverses(empty) = %+v, %v", entries, err)
	}
}

func TestDeviceReverseFailures(t *testing.T) {
	srv := newFakeADBServer(t)
	srv.setTransport(func(conn net.Conn, cmd string) error {
		return fakeWriteFail(conn, "reverse denied")
	})
	device := srv.client().Device(DeviceWithSerial("serial"))

	if ok, err := device.Reverse("r", "l"); err == nil || ok {
		t.Fatalf("Reverse() = %v, %v; want false, error", ok, err)
	}
	if ok, err := device.ReverseRemove("r"); err == nil || ok {
		t.Fatalf("ReverseRemove() = %v, %v; want false, error", ok, err)
	}
	if _, err := device.ListReverses(); err == nil {
		t.Fatal("ListReverses() should fail on FAIL status")
	}
}
