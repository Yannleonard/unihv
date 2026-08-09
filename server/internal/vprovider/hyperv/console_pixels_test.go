package hyperv

import (
	"bytes"
	"image/png"
	"testing"
)

// TestRGB565ToPNG verifies the RGB565 -> PNG decoder produces a PNG of the requested
// size and expands the packed 16-bpp channels back to the expected 8-bpp colors.
func TestRGB565ToPNG(t *testing.T) {
	// 2x1 image: pixel 0 = pure red (RGB565 0xF800), pixel 1 = pure blue (0x001F).
	// RGB565 is little-endian in the buffer, so 0xF800 -> {0x00, 0xF8}, 0x001F -> {0x1F, 0x00}.
	raw := []byte{0x00, 0xF8, 0x1F, 0x00}
	out, err := rgb565ToPNG(raw, 2, 1)
	if err != nil {
		t.Fatalf("rgb565ToPNG: %v", err)
	}
	img, err := png.Decode(bytes.NewReader(out))
	if err != nil {
		t.Fatalf("decode PNG: %v", err)
	}
	if b := img.Bounds(); b.Dx() != 2 || b.Dy() != 1 {
		t.Fatalf("unexpected bounds %v, want 2x1", b)
	}
	r0, g0, b0, _ := img.At(0, 0).RGBA()
	if r0>>8 != 0xFF || g0 != 0 || b0 != 0 {
		t.Errorf("pixel0 = (%d,%d,%d), want pure red", r0>>8, g0>>8, b0>>8)
	}
	r1, g1, b1, _ := img.At(1, 0).RGBA()
	if r1 != 0 || g1 != 0 || b1>>8 != 0xFF {
		t.Errorf("pixel1 = (%d,%d,%d), want pure blue", r1>>8, g1>>8, b1>>8)
	}
}

// TestRGB565PayloadStripsTheLengthPrefix pins the ACTUAL wire format of
// GetVirtualSystemThumbnailImage, measured against a Hyper-V host (Windows Server 2022):
// ImageData is a 4-byte big-endian total-length prefix followed by width*height*2 RGB565
// bytes. Comparing the length for strict equality with width*height*2 — which both
// PowerShell console paths did — rejected every single frame ("invalid RGB565 framebuffer
// length"), and decoding from offset 0 shifts the picture by two pixels.
func TestRGB565PayloadStripsTheLengthPrefix(t *testing.T) {
	const w, h = 80, 60
	pixels := make([]byte, w*h*2)
	for i := range pixels {
		pixels[i] = byte(i)
	}
	// 9604 = w*h*2 + 4, big-endian, exactly as the host emits it.
	prefixed := append([]byte{0x00, 0x00, 0x25, 0x84}, pixels...)

	got, err := rgb565Payload(prefixed, w, h)
	if err != nil {
		t.Fatalf("prefixed buffer rejected: %v", err)
	}
	if !bytes.Equal(got, pixels) {
		t.Fatalf("prefixed buffer: payload does not start at the first pixel (got[0:4]=%v)", got[:4])
	}

	// A bare buffer must still be accepted unchanged.
	if got, err = rgb565Payload(pixels, w, h); err != nil || !bytes.Equal(got, pixels) {
		t.Fatalf("bare buffer = (%d bytes, %v), want the buffer itself", len(got), err)
	}

	// Anything else is an error: silently cropping an unexpected layout would render
	// garbage that looks like a working console.
	if _, err := rgb565Payload(make([]byte, w*h*2+8), w, h); err == nil {
		t.Fatal("a buffer of an unexpected length must be refused, not cropped")
	}
	if _, err := rgb565Payload(make([]byte, w*h*2-1), w, h); err == nil {
		t.Fatal("a short buffer must be refused")
	}
}

func TestRGB565ToPNGShortBuffer(t *testing.T) {
	if _, err := rgb565ToPNG([]byte{0x00}, 2, 1); err == nil {
		t.Fatal("expected error on short buffer, got nil")
	}
}

func TestRGB565ToPNGBadDims(t *testing.T) {
	if _, err := rgb565ToPNG(nil, 0, 0); err == nil {
		t.Fatal("expected error on zero dimensions, got nil")
	}
}
