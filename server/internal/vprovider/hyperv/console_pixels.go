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
