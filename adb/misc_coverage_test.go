package adb

import (
	"context"
	"errors"
	"io"
	"net"
	"testing"
)

func TestDeviceDescriptors(t *testing.T) {
	if got := AnyUsbDevice().String(); got != "DeviceUsb" {
		t.Fatalf("AnyUsbDevice().String() = %q", got)
	}
	if got := AnyLocalDevice().String(); got != "DeviceLocal" {
		t.Fatalf("AnyLocalDevice().String() = %q", got)
	}
	if got := DeviceWithSerial("abc").String(); got != "DeviceSerial[abc]" {
		t.Fatalf("DeviceWithSerial().String() = %q", got)
	}
	if got := DeviceDescriptorType(99).String(); got != "Unknown" {
		t.Fatalf("unknown descriptor String() = %q", got)
	}

	cases := []struct {
		descriptor DeviceDescriptor
		hostPrefix string
		transport  string
	}{
		{AnyDevice(), "host", "transport-any"},
		{AnyUsbDevice(), "host-usb", "transport-usb"},
		{AnyLocalDevice(), "host-local", "transport-local"},
		{DeviceWithSerial("abc"), "host-serial:abc", "transport:abc"},
	}
	for _, c := range cases {
		if got := c.descriptor.getHostPrefix(); got != c.hostPrefix {
			t.Errorf("getHostPrefix() = %q, want %q", got, c.hostPrefix)
		}
		if got := c.descriptor.getTransportDescriptor(); got != c.transport {
			t.Errorf("getTransportDescriptor() = %q, want %q", got, c.transport)
		}
	}
}

func TestConnectionErrors(t *testing.T) {
	client := NewClientWithConnector(errorConnector{errors.New("dial failed")})
	if _, err := client.Connection(); err == nil {
		t.Fatal("Connection() should propagate connector errors")
	}
	if _, err := client.ConnectionContext(context.Background()); err == nil {
		t.Fatal("ConnectionContext() should propagate connector errors")
	}
}

type errorConnector struct{ err error }

func (c errorConnector) ConnectionContext(context.Context) (net.Conn, error) {
	return nil, c.err
}

func TestReadLengthPrefixed(t *testing.T) {
	t.Run("invalid prefix", func(t *testing.T) {
		client, server := net.Pipe()
		defer client.Close()
		defer server.Close()
		go server.Write([]byte("zzzz"))
		if _, err := readLengthPrefixed(client); err == nil {
			t.Fatal("readLengthPrefixed() should reject a non-hex length")
		}
	})

	t.Run("empty payload", func(t *testing.T) {
		client, server := net.Pipe()
		defer client.Close()
		defer server.Close()
		go server.Write([]byte("0000"))
		data, err := readLengthPrefixed(client)
		if err != nil || len(data) != 0 {
			t.Fatalf("readLengthPrefixed() = %q, %v", data, err)
		}
	})
}

// newPipeTransport returns a Transport backed by an in-memory pipe whose peer
// is driven by handler.
func newPipeTransport(t *testing.T, handler func(server net.Conn)) *Transport {
	t.Helper()
	client, server := net.Pipe()
	t.Cleanup(func() {
		client.Close()
		server.Close()
	})
	go func() {
		defer server.Close()
		handler(server)
	}()
	return NewTransport(client)
}

func TestTransportMethods(t *testing.T) {
	t.Run("send command", func(t *testing.T) {
		transport := newPipeTransport(t, func(server net.Conn) {
			if _, err := readADBMessage(server); err != nil {
				return
			}
			server.Write([]byte(StatusOkay))
		})
		status, err := transport.SendCommand("x")
		if err != nil || status != StatusOkay {
			t.Fatalf("SendCommand() = %q, %v", status, err)
		}
	})

	t.Run("read status failure", func(t *testing.T) {
		transport := newPipeTransport(t, func(server net.Conn) {
			server.Write([]byte(StatusFail + "0004oops"))
		})
		if _, err := transport.ReadStatus(); err == nil {
			t.Fatal("ReadStatus() should return the FAIL message as an error")
		}
	})

	t.Run("validate okay", func(t *testing.T) {
		transport := newPipeTransport(t, func(server net.Conn) {
			server.Write([]byte(StatusOkay))
		})
		if err := transport.ValidateOkayStatus(); err != nil {
			t.Fatalf("ValidateOkayStatus() error = %v", err)
		}
	})

	t.Run("validate unexpected", func(t *testing.T) {
		transport := newPipeTransport(t, func(server net.Conn) {
			server.Write([]byte("DONE"))
		})
		if err := transport.ValidateOkayStatus(); err == nil {
			t.Fatal("ValidateOkayStatus() should reject an unexpected status")
		}
	})

	t.Run("execute simple command", func(t *testing.T) {
		transport := newPipeTransport(t, func(server net.Conn) {
			readADBMessage(server)
			server.Write([]byte(StatusOkay))
		})
		if err := transport.ExecuteSimpleCommand("usb:"); err != nil {
			t.Fatalf("ExecuteSimpleCommand() error = %v", err)
		}
	})

	t.Run("execute simple command failure", func(t *testing.T) {
		transport := newPipeTransport(t, func(server net.Conn) {
			readADBMessage(server)
			server.Write([]byte(StatusFail + "0004oops"))
		})
		if err := transport.ExecuteSimpleCommand("usb:"); err == nil {
			t.Fatal("ExecuteSimpleCommand() should fail on a FAIL status")
		}
	})

	t.Run("execute with response", func(t *testing.T) {
		transport := newPipeTransport(t, func(server net.Conn) {
			readADBMessage(server)
			server.Write([]byte(StatusOkay + "payload"))
		})
		data, err := transport.ExecuteCommandWithResponse("tcpip:5555")
		if err != nil || string(data) != "payload" {
			t.Fatalf("ExecuteCommandWithResponse() = %q, %v", data, err)
		}
	})

	t.Run("raw read", func(t *testing.T) {
		client, server := net.Pipe()
		defer client.Close()
		transport := NewTransport(client)
		go func() {
			server.Write([]byte("raw"))
			server.Close()
		}()
		data, err := io.ReadAll(transport)
		if err != nil || string(data) != "raw" {
			t.Fatalf("Transport.Read() = %q, %v", data, err)
		}
	})
}

func TestTransportContextHandshakeFailure(t *testing.T) {
	srv := newFakeADBServer(t)
	srv.setHandshake(func(conn net.Conn) error {
		return fakeWriteFail(conn, "device not found")
	})
	if _, err := srv.client().Device(DeviceWithSerial("serial")).TransportContext(context.Background()); err == nil {
		t.Fatal("TransportContext() should fail when device selection fails")
	}
}

func TestDeviceShellFailures(t *testing.T) {
	t.Run("fail status", func(t *testing.T) {
		srv := newFakeADBServer(t)
		srv.setTransport(func(conn net.Conn, cmd string) error {
			return fakeWriteFail(conn, "shell denied")
		})
		device := srv.client().Device(DeviceWithSerial("serial"))
		if _, err := device.Shell("id"); err == nil {
			t.Fatal("Shell() should fail on a FAIL status")
		}
		if _, err := device.RunCommand("id"); err == nil {
			t.Fatal("RunCommand() should fail on a FAIL status")
		}
	})

	t.Run("unexpected status", func(t *testing.T) {
		srv := newFakeADBServer(t)
		srv.setTransport(func(conn net.Conn, cmd string) error {
			return fakeWriteStatus(conn, "DONE")
		})
		device := srv.client().Device(DeviceWithSerial("serial"))
		if _, err := device.Shell("id"); err == nil {
			t.Fatal("Shell() should fail on an unexpected status")
		}
	})
}
