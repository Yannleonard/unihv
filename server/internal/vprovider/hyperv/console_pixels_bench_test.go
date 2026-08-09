package hyperv

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"math/rand"
	"testing"
)

// syntheticFrame builds a 1024x768 RGB565 buffer that compresses like a real desktop
// rather than like a blank screen: large flat areas (window chrome, background) with
// noisy regions (text, icons). A benchmark over an all-black buffer would flatter every
// encoder equally and tell us nothing about the host's real cost.
func syntheticFrame(width, height int) []byte {
	raw := make([]byte, width*height*2)
	rnd := rand.New(rand.NewSource(1))
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			var px uint16
			switch {
			case y < height/6: // title bar: flat
				px = 0x4A69
			case x%137 < 60 && y%53 < 14: // text-like noise
				px = uint16(rnd.Intn(0xFFFF))
			default: // desktop background: flat
				px = 0x2124
			}
			i := (y*width + x) * 2
			raw[i] = byte(px)
			raw[i+1] = byte(px >> 8)
		}
	}
	return raw
}

// BenchmarkRGB565ToPNG measures the whole per-frame conversion the agent performs on the
// customer's 2-vCPU Hyper-V host, where it was measured burning 73% of a core.
func BenchmarkRGB565ToPNG(b *testing.B) {
	const w, h = 1024, 768
	raw := syntheticFrame(w, h)
	b.SetBytes(int64(len(raw)))
	b.ReportAllocs()
	var size int
	for b.Loop() {
		out, err := rgb565ToPNG(raw, w, h)
		if err != nil {
			b.Fatal(err)
		}
		size = len(out)
	}
	b.ReportMetric(float64(size), "png_bytes")
}

// BenchmarkRGB565Convert isolates the RGB565 -> RGBA pixel loop from the deflate, so a
// regression in either half is attributable.
func BenchmarkRGB565Convert(b *testing.B) {
	const w, h = 1024, 768
	raw := syntheticFrame(w, h)
	b.ReportAllocs()
	for b.Loop() {
		img := image.NewRGBA(image.Rect(0, 0, w, h))
		pix := img.Pix
		for i, n := 0, w*h; i < n; i++ {
			px := uint16(raw[2*i]) | uint16(raw[2*i+1])<<8
			r := uint8((px>>11)&0x1F) << 3
			g := uint8((px>>5)&0x3F) << 2
			bb := uint8(px&0x1F) << 3
			o := i * 4
			pix[o] = r | r>>5
			pix[o+1] = g | g>>6
			pix[o+2] = bb | bb>>5
			pix[o+3] = 0xFF
		}
	}
}

// BenchmarkRGB565ConvertViaSet is the previous implementation, kept ONLY as the baseline
// this optimisation is measured against. It is not used in production.
func BenchmarkRGB565ConvertViaSet(b *testing.B) {
	const w, h = 1024, 768
	raw := syntheticFrame(w, h)
	b.ReportAllocs()
	for b.Loop() {
		img := image.NewRGBA(image.Rect(0, 0, w, h))
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				i := (y*w + x) * 2
				px := uint16(raw[i]) | uint16(raw[i+1])<<8
				r := uint8((px>>11)&0x1F) << 3
				g := uint8((px>>5)&0x3F) << 2
				bb := uint8(px&0x1F) << 3
				img.Set(x, y, color.RGBA{R: r | r>>5, G: g | g>>6, B: bb | bb>>5, A: 0xFF})
			}
		}
	}
}

// BenchmarkPNGCompressionLevels quantifies the CPU/size trade the console encoder makes,
// so the choice of BestSpeed is a measured decision rather than a preference.
func BenchmarkPNGCompressionLevels(b *testing.B) {
	const w, h = 1024, 768
	raw := syntheticFrame(w, h)
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	pix := img.Pix
	for i, n := 0, w*h; i < n; i++ {
		px := uint16(raw[2*i]) | uint16(raw[2*i+1])<<8
		r := uint8((px>>11)&0x1F) << 3
		g := uint8((px>>5)&0x3F) << 2
		bb := uint8(px&0x1F) << 3
		o := i * 4
		pix[o] = r | r>>5
		pix[o+1] = g | g>>6
		pix[o+2] = bb | bb>>5
		pix[o+3] = 0xFF
	}
	for _, lvl := range []struct {
		name  string
		level png.CompressionLevel
	}{
		{"Default", png.DefaultCompression},
		{"BestSpeed", png.BestSpeed},
	} {
		b.Run(lvl.name, func(b *testing.B) {
			enc := png.Encoder{CompressionLevel: lvl.level}
			var size int
			b.ReportAllocs()
			for b.Loop() {
				var buf bytes.Buffer
				if err := enc.Encode(&buf, img); err != nil {
					b.Fatal(err)
				}
				size = buf.Len()
			}
			b.ReportMetric(float64(size), "png_bytes")
		})
	}
}
