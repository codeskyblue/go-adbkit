package adb

import (
	"encoding/binary"
	"image"
	"testing"
)

// rgb565Meta describes a typical 16bpp RGB565 framebuffer layout.
func rgb565Meta() map[string]uint32 {
	return map[string]uint32{
		"red_offset":   11,
		"red_length":   5,
		"green_offset": 5,
		"green_length": 6,
		"blue_offset":  0,
		"blue_length":  5,
		"alpha_offset": 0,
		"alpha_length": 0,
	}
}

func TestDecodeFramebufferRGB565(t *testing.T) {
	pixels := []uint16{
		0xF800, // red
		0x07E0, // green
		0x001F, // blue
		0xFFFF, // white
	}

	data := make([]byte, len(pixels)*2)
	for i, p := range pixels {
		binary.LittleEndian.PutUint16(data[i*2:], p)
	}

	img, err := decodeFramebuffer(data, 2, 2, 16, rgb565Meta())
	if err != nil {
		t.Fatalf("decodeFramebuffer() error = %v", err)
	}

	want := []struct{ r, g, b, a uint8 }{
		{0xF8, 0x00, 0x00, 0xFF},
		{0x00, 0xFC, 0x00, 0xFF},
		{0x00, 0x00, 0xF8, 0xFF},
		{0xF8, 0xFC, 0xF8, 0xFF},
	}
	for i, w := range want {
		got := img.(*image.RGBA).RGBAAt(i%2, i/2)
		if got.R != w.r || got.G != w.g || got.B != w.b || got.A != w.a {
			t.Errorf("pixel %d = RGBA(%#x,%#x,%#x,%#x), want (%#x,%#x,%#x,%#x)",
				i, got.R, got.G, got.B, got.A, w.r, w.g, w.b, w.a)
		}
	}
}

func TestDecodeFramebufferRGBA8888(t *testing.T) {
	meta := map[string]uint32{
		"red_offset":   0,
		"red_length":   8,
		"green_offset": 8,
		"green_length": 8,
		"blue_offset":  16,
		"blue_length":  8,
		"alpha_offset": 24,
		"alpha_length": 8,
	}
	data := []byte{0x10, 0x20, 0x30, 0x40}

	img, err := decodeFramebuffer(data, 1, 1, 32, meta)
	if err != nil {
		t.Fatalf("decodeFramebuffer() error = %v", err)
	}
	got := img.(*image.RGBA).RGBAAt(0, 0)
	if got.R != 0x10 || got.G != 0x20 || got.B != 0x30 || got.A != 0x40 {
		t.Fatalf("pixel = RGBA(%#x,%#x,%#x,%#x), want (0x10,0x20,0x30,0x40)",
			got.R, got.G, got.B, got.A)
	}
}

func TestDecodeFramebufferRejectsShortData(t *testing.T) {
	if _, err := decodeFramebuffer(make([]byte, 3), 2, 2, 16, rgb565Meta()); err == nil {
		t.Fatal("decodeFramebuffer() with truncated data should fail")
	}
}

func TestDecodeFramebufferRejectsInvalidSize(t *testing.T) {
	if _, err := decodeFramebuffer(nil, 0, 10, 16, rgb565Meta()); err == nil {
		t.Fatal("decodeFramebuffer() with zero width should fail")
	}
	if _, err := decodeFramebuffer(nil, 10, 10, 0, rgb565Meta()); err == nil {
		t.Fatal("decodeFramebuffer() with zero bpp should fail")
	}
}
