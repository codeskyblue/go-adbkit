package adb

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	"image/png"
	"io"
	"net"
	"testing"
)

func fakeFramebufferHandler(width, height, bpp int, pixels []byte) fakeTransportHandler {
	return func(conn net.Conn, cmd string) error {
		if cmd != "framebuffer:" {
			return errFakeConnDone
		}
		values := []uint32{
			1,                   // version
			uint32(bpp),         // bpp
			0,                   // reserved
			uint32(len(pixels)), // size
			uint32(height),      // height
			uint32(width),       // width
			11,                  // red_offset
			5,                   // red_length
			0,                   // blue_offset
			5,                   // blue_length
			5,                   // green_offset
			6,                   // green_length
			0,                   // alpha_offset
		}
		header := make([]byte, 52)
		for i, v := range values {
			binary.LittleEndian.PutUint32(header[i*4:], v)
		}
		if err := fakeWriteStatus(conn, StatusOkay); err != nil {
			return err
		}
		if _, err := conn.Write(header); err != nil {
			return err
		}
		if _, err := conn.Write(pixels); err != nil {
			return err
		}
		return errFakeConnDone
	}
}

func TestDeviceFramebuffer(t *testing.T) {
	pixels := []byte{0x00, 0xF8, 0xE0, 0x07} // red, green (RGB565 LE)
	srv := newFakeADBServer(t)
	srv.setTransport(fakeFramebufferHandler(2, 1, 16, pixels))

	img, err := srv.client().Device(DeviceWithSerial("serial")).Framebuffer()
	if err != nil {
		t.Fatalf("Framebuffer() error = %v", err)
	}
	rgba := img.(*image.RGBA)
	if got := rgba.RGBAAt(0, 0); got.R != 0xF8 || got.G != 0 || got.B != 0 || got.A != 0xFF {
		t.Fatalf("pixel 0 = %+v, want red", got)
	}
	if got := rgba.RGBAAt(1, 0); got.R != 0 || got.G != 0xFC || got.B != 0 {
		t.Fatalf("pixel 1 = %+v, want green", got)
	}

	t.Run("status fail", func(t *testing.T) {
		failing := newFakeADBServer(t)
		failing.setTransport(func(conn net.Conn, cmd string) error {
			return fakeWriteFail(conn, "not supported")
		})
		if _, err := failing.client().Device(DeviceWithSerial("serial")).Framebuffer(); err == nil {
			t.Fatal("Framebuffer() should fail on FAIL status")
		}
	})

	t.Run("short payload", func(t *testing.T) {
		short := newFakeADBServer(t)
		short.setTransport(fakeFramebufferHandler(2, 1, 16, []byte{0x00}))
		if _, err := short.client().Device(DeviceWithSerial("serial")).Framebuffer(); err == nil {
			t.Fatal("Framebuffer() should fail on a short pixel buffer")
		}
	})
}

func TestDeviceScreencap(t *testing.T) {
	var pngBuf bytes.Buffer
	src := image.NewRGBA(image.Rect(0, 0, 1, 1))
	src.SetRGBA(0, 0, color.RGBA{R: 1, G: 2, B: 3, A: 255})
	if err := png.Encode(&pngBuf, src); err != nil {
		t.Fatalf("encode PNG: %v", err)
	}

	srv := newFakeADBServer(t)
	srv.setTransport(func(conn net.Conn, cmd string) error {
		if cmd != "shell:screencap -p" {
			return errFakeConnDone
		}
		if err := fakeWriteStatus(conn, StatusOkay); err != nil {
			return err
		}
		if _, err := conn.Write(pngBuf.Bytes()); err != nil {
			return err
		}
		return errFakeConnDone
	})

	img, err := srv.client().Device(DeviceWithSerial("serial")).Screencap()
	if err != nil {
		t.Fatalf("Screencap() error = %v", err)
	}
	if img.Bounds().Dx() != 1 || img.Bounds().Dy() != 1 {
		t.Fatalf("Screencap() bounds = %v", img.Bounds())
	}

	t.Run("invalid image", func(t *testing.T) {
		invalid := newFakeADBServer(t)
		invalid.setTransport(fakeShellHandler("not a png"))
		if _, err := invalid.client().Device(DeviceWithSerial("serial")).Screencap(); err == nil {
			t.Fatal("Screencap() should fail to decode a non-image payload")
		}
	})

	t.Run("shell failure", func(t *testing.T) {
		failing := newFakeADBServer(t)
		failing.setTransport(func(conn net.Conn, cmd string) error {
			return fakeWriteFail(conn, "screencap unavailable")
		})
		if _, err := failing.client().Device(DeviceWithSerial("serial")).Screencap(); err == nil {
			t.Fatal("Screencap() should fail when the shell fails")
		}
	})
}

func TestDeviceOpenLogcat(t *testing.T) {
	srv := newFakeADBServer(t)
	srv.setTransport(func(conn net.Conn, cmd string) error {
		if cmd != "shell:logcat main" {
			return errFakeConnDone
		}
		if err := fakeWriteStatus(conn, StatusOkay); err != nil {
			return err
		}
		if _, err := io.WriteString(conn, "log line\n"); err != nil {
			return err
		}
		return errFakeConnDone
	})

	conn, err := srv.client().Device(DeviceWithSerial("serial")).OpenLogcat("main")
	if err != nil {
		t.Fatalf("OpenLogcat() error = %v", err)
	}
	defer conn.Close()
	data, err := io.ReadAll(conn)
	if err != nil {
		t.Fatalf("reading logcat: %v", err)
	}
	if string(data) != "log line\n" {
		t.Fatalf("logcat data = %q", data)
	}
}
