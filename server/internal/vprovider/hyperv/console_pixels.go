// Shared (build-tag-free) console pixel helpers for the Hyper-V provider.
//
// Both live backends can obtain a VM framebuffer as a raw RGB565 (16-bpp) buffer
// from Msvm_VirtualSystemManagementService.GetVirtualSystemThumbnailImage. This file
// holds the RGB565 -> PNG conversion so the windows (COM/WMI) and non-windows (WinRM)
// console implementations share one decoder instead of duplicating it under mutually
// exclusive build tags.
package hyperv

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/png"
)

// thumbnailLengthPrefix is the size of the header GetVirtualSystemThumbnailImage puts in
// front of the pixels: a 4-byte BIG-ENDIAN uint32 carrying the TOTAL length of ImageData,
// prefix included. Measured on a real Hyper-V host (Windows Server 2022) at every size:
//
//	1024x768 -> 1572868 bytes, header 00 18 00 04 = 1572868
//	 640x480 ->  614404 bytes, header 00 09 60 04 =  614404
//	 160x120 ->   38404 bytes, header 00 00 96 04 =   38404
//
// i.e. exactly width*height*2 + 4 every time. Nothing in the WMI documentation mentions
// it, and every consumer here got it wrong in a different way: the PowerShell paths
// compared the length for strict equality with width*height*2 and threw "invalid RGB565
// framebuffer length" on EVERY frame, so the console never produced a single image; the
// COM path used a >= check, passed, and then decoded from offset 0 — shifting the whole
// image by two pixels and mixing the header into the first pixel.
const thumbnailLengthPrefix = 4

// rgb565Payload validates a GetVirtualSystemThumbnailImage buffer and returns just its
// pixel bytes, tolerating both the prefixed form (what real hosts return) and a bare
// width*height*2 buffer. Any other length is an error: a short buffer would render
// garbage, and an unexpected long one means the layout changed and must be looked at
// rather than silently cropped.
func rgb565Payload(raw []byte, width, height int) ([]byte, error) {
	if width <= 0 || height <= 0 {
		return nil, fmt.Errorf("hyperv console: invalid dimensions %dx%d", width, height)
	}
	want := width * height * 2
	switch len(raw) {
	case want:
		return raw, nil
	case want + thumbnailLengthPrefix:
		return raw[thumbnailLengthPrefix:], nil
	default:
		return nil, fmt.Errorf("hyperv console: unexpected thumbnail length %d for %dx%d (want %d, or %d with the 4-byte length prefix)",
			len(raw), width, height, want, want+thumbnailLengthPrefix)
	}
}

// rgb565ToPNG decodes a raw little-endian RGB565 framebuffer (2 bytes/pixel, row-major)
// of width*height pixels into a PNG. RGB565 packs R in bits 15..11, G in 10..5, B in
// 4..0; each channel is expanded back to 8 bits, replicating the high bits into the low
// bits for a smoother expansion. Returns an error if the buffer is too short.
func rgb565ToPNG(raw []byte, width, height int) ([]byte, error) {
	if width <= 0 || height <= 0 {
		return nil, fmt.Errorf("rgb565ToPNG: invalid dimensions %dx%d", width, height)
	}
	if len(raw) < width*height*2 {
		return nil, fmt.Errorf("rgb565ToPNG: short buffer (%d bytes for %dx%d)", len(raw), width, height)
	}
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			i := (y*width + x) * 2
			px := uint16(raw[i]) | uint16(raw[i+1])<<8
			r := uint8((px>>11)&0x1F) << 3
			g := uint8((px>>5)&0x3F) << 2
			b := uint8(px&0x1F) << 3
			r |= r >> 5
			g |= g >> 6
			b |= b >> 5
			img.Set(x, y, color.RGBA{R: r, G: g, B: b, A: 0xFF})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
