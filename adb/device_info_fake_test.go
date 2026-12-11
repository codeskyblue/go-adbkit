package adb

import (
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

func TestDeviceInfoAttributesAndFeatures(t *testing.T) {
	srv := newFakeADBServer(t)
	srv.setHost(func(conn net.Conn, cmd string) error {
		switch cmd {
		case "host-serial:serial:get-serialno":
			return fakeWritePayload(conn, "serial\n")
		case "host-serial:serial:get-devpath":
			return fakeWritePayload(conn, "usb:2.1\n")
		case "host-serial:serial:get-state":
			return fakeWritePayload(conn, "device\n")
		case "host-serial:serial:features":
			return fakeWritePayload(conn, "abb_exec,shell_v2")
		default:
			return fakeWriteFail(conn, "unexpected host command: "+cmd)
		}
	})

	device := srv.client().Device(DeviceWithSerial("serial"))

	serial, err := device.Serial()
	if err != nil || serial != "serial" {
		t.Fatalf("Serial() = %q, %v; want serial, nil", serial, err)
	}
	path, err := device.DevicePath()
	if err != nil || path != "usb:2.1" {
		t.Fatalf("DevicePath() = %q, %v; want usb:2.1, nil", path, err)
	}
	state, err := device.State()
	if err != nil || state != "device" {
		t.Fatalf("State() = %q, %v; want device, nil", state, err)
	}
	if device.String() == "" {
		t.Fatal("Device.String() should not be empty")
	}

	features, err := device.Features()
	if err != nil {
		t.Fatalf("Features() error = %v", err)
	}
	if strings.Join(features, ",") != "abb_exec,shell_v2" {
		t.Fatalf("Features() = %v", features)
	}
	ok, err := device.HasFeature("abb_exec")
	if err != nil || !ok {
		t.Fatalf("HasFeature(abb_exec) = %v, %v; want true, nil", ok, err)
	}
	ok, err = device.HasFeature("no_such_feature")
	if err != nil || ok {
		t.Fatalf("HasFeature(no_such_feature) = %v, %v; want false, nil", ok, err)
	}
}

func TestDeviceFeaturesAnyDeviceAndErrors(t *testing.T) {
	srv := newFakeADBServer(t)
	srv.setHost(func(conn net.Conn, cmd string) error {
		switch cmd {
		case "host:devices":
			return fakeWritePayload(conn, "aaa\tdevice\nbbb\toffline\n")
		case "host-serial:aaa:features":
			return fakeWritePayload(conn, "shell_v2")
		case "host:features":
			return fakeWritePayload(conn, "server-feature")
		default:
			return fakeWriteFail(conn, "unexpected host command: "+cmd)
		}
	})

	device := srv.client().Device(AnyDevice())
	features, err := device.Features()
	if err != nil {
		t.Fatalf("Features() error = %v", err)
	}
	if len(features) != 1 || features[0] != "shell_v2" {
		t.Fatalf("Features() = %v, want [shell_v2]", features)
	}

	// No devices: firstDeviceSerial reports an error.
	empty := newFakeADBServer(t)
	empty.setHost(func(conn net.Conn, cmd string) error {
		return fakeWritePayload(conn, "")
	})
	if _, err := empty.client().Device(AnyDevice()).Features(); err == nil {
		t.Fatal("Features() with no devices should fail")
	}

	// Payload error from the server.
	failing := newFakeADBServer(t)
	failing.setHost(func(conn net.Conn, cmd string) error {
		return fakeWriteFail(conn, "server said no")
	})
	if _, err := failing.client().Device(DeviceWithSerial("x")).Features(); err == nil {
		t.Fatal("Features() with FAIL reply should fail")
	}

	// Empty feature list.
	noFeatures := newFakeADBServer(t)
	noFeatures.setHost(func(conn net.Conn, cmd string) error {
		return fakeWritePayload(conn, "  ")
	})
	got, err := noFeatures.client().Device(DeviceWithSerial("x")).Features()
	if err != nil || len(got) != 0 {
		t.Fatalf("Features() = %v, %v; want empty, nil", got, err)
	}
}

func TestDevicePropertiesAndDHCPIP(t *testing.T) {
	srv := newFakeADBServer(t)
	srv.setTransport(fakeShellHandler(`[ro.product.model]: [Pixel]
[persist.sys.locale]: [en-US]
[dhcp.wlan0.ipaddress]: [192.168.1.7]
`))

	device := srv.client().Device(DeviceWithSerial("serial"))

	props, err := device.Properties()
	if err != nil {
		t.Fatalf("Properties() error = %v", err)
	}
	if props["ro.product.model"] != "Pixel" || props["persist.sys.locale"] != "en-US" {
		t.Fatalf("Properties() = %v", props)
	}

	ip, err := device.DHCPIpAddress("")
	if err != nil || ip != "192.168.1.7" {
		t.Fatalf("DHCPIpAddress(wlan0) = %q, %v", ip, err)
	}
	if _, err := device.DHCPIpAddress("eth0"); err == nil {
		t.Fatal("DHCPIpAddress(eth0) should fail when the property is missing")
	}
}

func TestDeviceRebootRemountTrackJdwp(t *testing.T) {
	srv := newFakeADBServer(t)
	device := srv.client().Device(DeviceWithSerial("serial"))

	if ok, err := device.Reboot(); err != nil || !ok {
		t.Fatalf("Reboot() = %v, %v", ok, err)
	}
	if ok, err := device.Remount(); err != nil || !ok {
		t.Fatalf("Remount() = %v, %v", ok, err)
	}

	conn, err := device.TrackJdwp()
	if err != nil {
		t.Fatalf("TrackJdwp() error = %v", err)
	}
	conn.Close()
}

func TestDeviceRootAndWaitBootComplete(t *testing.T) {
	srv := newFakeADBServer(t)
	srv.setTransport(func(conn net.Conn, cmd string) error {
		switch cmd {
		case "root:":
			if err := fakeWriteStatus(conn, StatusOkay); err != nil {
				return err
			}
			if _, err := io.WriteString(conn, "restarting adbd as root\n"); err != nil {
				return err
			}
			return errFakeConnDone
		case "shell:getprop sys.boot_completed":
			if err := fakeWriteStatus(conn, StatusOkay); err != nil {
				return err
			}
			if _, err := io.WriteString(conn, "1\n"); err != nil {
				return err
			}
			return errFakeConnDone
		default:
			return fmt.Errorf("unexpected service command %q", cmd)
		}
	})

	device := srv.client().Device(DeviceWithSerial("serial"))

	ok, err := device.Root()
	if err != nil || !ok {
		t.Fatalf("Root() = %v, %v; want true, nil", ok, err)
	}

	booted, err := device.WaitBootComplete()
	if err != nil || !booted {
		t.Fatalf("WaitBootComplete() = %v, %v; want true, nil", booted, err)
	}

	// Root refused by the device.
	refused := newFakeADBServer(t)
	refused.setTransport(func(conn net.Conn, cmd string) error {
		if err := fakeWriteStatus(conn, StatusOkay); err != nil {
			return err
		}
		if _, err := io.WriteString(conn, "adbd cannot run as root in production builds\n"); err != nil {
			return err
		}
		return errFakeConnDone
	})
	if ok, err := refused.client().Device(DeviceWithSerial("serial")).Root(); err == nil || ok {
		t.Fatalf("Root() refusal = %v, %v; want false, error", ok, err)
	}

	// Invalid getprop payload should not report boot complete.
	notBooted := newFakeADBServer(t)
	notBooted.setTransport(fakeShellHandler("0\n"))
	if booted, err := notBooted.client().Device(DeviceWithSerial("serial")).WaitBootComplete(); err != nil || booted {
		t.Fatalf("WaitBootComplete() = %v, %v; want false, nil", booted, err)
	}
}

func TestDeviceWaitForDevice(t *testing.T) {
	srv := newFakeADBServer(t)
	device := srv.client().Device(DeviceWithSerial("serial"))

	if ok, err := device.WaitForDevice(); err != nil || !ok {
		t.Fatalf("WaitForDevice() = %v, %v; want true, nil", ok, err)
	}
	if err := device.WaitForDeviceWithTimeout(time.Second); err != nil {
		t.Fatalf("WaitForDeviceWithTimeout() error = %v", err)
	}

	// Timeout: the host handler stalls longer than the timeout.
	slow := newFakeADBServer(t)
	slow.setHost(func(conn net.Conn, cmd string) error {
		time.Sleep(300 * time.Millisecond)
		return fakeWritePayload(conn, "")
	})
	start := time.Now()
	if err := slow.client().Device(DeviceWithSerial("serial")).WaitForDeviceWithTimeout(50 * time.Millisecond); err == nil {
		t.Fatal("WaitForDeviceWithTimeout() should time out")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("WaitForDeviceWithTimeout() took %v", elapsed)
	}
}

func TestDeviceGetAttributeError(t *testing.T) {
	srv := newFakeADBServer(t)
	srv.setHost(func(conn net.Conn, cmd string) error {
		return fakeWriteFail(conn, "no such attribute")
	})
	device := srv.client().Device(DeviceWithSerial("serial"))
	if _, err := device.Serial(); err == nil {
		t.Fatal("Serial() should fail when the server returns FAIL")
	}
}
