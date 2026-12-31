package handler

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"testing"
)

// The decoded-size cap is only as good as the estimate behind it. These tests feed the
// shared decode headers whose estimate was once wrong and hold it to one invariant: an
// upload refused as too large allocates next to nothing, and an upload that is NOT
// refused as too large never makes the decoder allocate more than maxDecodeBytes.
//
// A refusal is measured through the whole shared path. An accepted upload's decode is
// measured on its own, with image.Decode, because that is what the estimate models: the
// resize afterwards allocates short-lived garbage (imaging converts some colour models
// pixel by pixel), not memory it holds.

// minAllocated runs fn three times with the collector off and returns the fewest heap
// bytes any run allocated. Background goroutines can only add to a run's count, so the
// minimum is the run least disturbed by them.
func minAllocated(fn func()) uint64 {
	defer debug.SetGCPercent(debug.SetGCPercent(-1))
	best := ^uint64(0)
	for range 3 {
		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		fn()
		runtime.ReadMemStats(&after)
		best = min(best, after.TotalAlloc-before.TotalAlloc)
	}
	return best
}

// refusedAllocBudget is what refusing an upload as too large may allocate: the copy of
// the body and the header decode, for files of at most a few hundred KB.
const refusedAllocBudget = 4 << 20

// checkDecodeCost decodes data through the shared path and enforces the invariant. It
// returns the refusal message, if any.
func checkDecodeCost(t *testing.T, name string, data []byte, wantRefused bool) string {
	t.Helper()
	var msg string
	var err error
	alloc := minAllocated(func() {
		_, msg, err = decodeUploadedImage(context.Background(), bytes.NewReader(data), "banner", 1, 1)
	})
	if err != nil {
		t.Fatalf("%s: internal error %v", name, err)
	}
	refused := strings.Contains(msg, "too large to process")
	if !refused {
		alloc = minAllocated(func() { _, _, _ = image.Decode(bytes.NewReader(data)) })
	}
	t.Logf("%s (%d bytes): refused=%v, %.1f MB allocated, msg=%q", name, len(data), refused, float64(alloc)/(1<<20), msg)
	switch {
	case refused && alloc > refusedAllocBudget:
		t.Errorf("%s: refused, but allocated %.1f MB first", name, float64(alloc)/(1<<20))
	case !refused && alloc > maxDecodeBytes:
		t.Errorf("%s: accepted, and the decode allocated %.1f MB, over the %d MB cap", name, float64(alloc)/(1<<20), maxDecodeBytes>>20)
	}
	if refused != wantRefused {
		t.Errorf("%s: refused as too large = %v; want %v (%q)", name, refused, wantRefused, msg)
	}
	return msg
}

type jpegComp struct{ h, v byte }

var (
	jpeg444 = []jpegComp{{1, 1}, {1, 1}, {1, 1}}
	jpeg420 = []jpegComp{{2, 2}, {1, 1}, {1, 1}}
)

// headerOnlyJPEG builds a JPEG with the given frame marker (0xc0 baseline, 0xc2
// progressive), size and sampling factors that stops at the start of its first scan: by
// then the decoder has allocated everything the header asks for.
//
// With fillByte, an 0xFF fill byte precedes the frame marker, which the format allows
// and the standard decoder skips. A comment segment after the frame then carries a fake
// baseline frame marker exactly where a walker that took the fill byte for a marker,
// and its next two bytes for a length, would land.
func headerOnlyJPEG(sof byte, w, h uint16, comps []jpegComp, fillByte bool) []byte {
	var b bytes.Buffer
	seg := func(marker byte, data []byte) {
		b.Write([]byte{0xff, marker})
		_ = binary.Write(&b, binary.BigEndian, uint16(len(data)+2))
		b.Write(data)
	}
	b.Write([]byte{0xff, 0xd8})
	seg(0xdb, append([]byte{0x00}, bytes.Repeat([]byte{1}, 64)...))
	frame := []byte{8, byte(h >> 8), byte(h), byte(w >> 8), byte(w), byte(len(comps))}
	for i, c := range comps {
		frame = append(frame, byte(i+1), c.h<<4|c.v, 0)
	}
	fillAt := b.Len()
	if fillByte {
		b.WriteByte(0xff)
	}
	seg(sof, frame)
	if fillByte {
		// The misreading walker sees FF FF at fillAt, takes the next two bytes (the
		// frame marker and the high byte of its length) as a length, and skips that.
		landing := fillAt + 2 + int(binary.BigEndian.Uint16([]byte{sof, byte((len(frame) + 2) >> 8)}))
		pad := landing - (b.Len() + 4)
		payload := make([]byte, pad+16)
		payload[pad], payload[pad+1] = 0xff, 0xc0
		seg(0xfe, payload)
	}
	seg(0xc4, append([]byte{0x00, 1}, append(make([]byte, 15), 0)...)) // one DC code
	scan := []byte{byte(len(comps))}
	for i := range comps {
		scan = append(scan, byte(i+1), 0x00)
	}
	seg(0xda, append(scan, 0, 0, 0)) // DC first pass
	return b.Bytes()
}

// HIGH: a fill byte before the frame marker must not let a progressive JPEG pass as
// baseline. 4000x4000 progressive 4:4:4 is 16 MP, inside the pixel cap, and allocates
// about 240 MB.
func TestDecodeCost_jpegFillByteBeforeProgressiveFrame(t *testing.T) {
	checkDecodeCost(t, "progressive 4:4:4 4000x4000, fill byte, fake SOF0 in a comment",
		headerOnlyJPEG(0xc2, 4000, 4000, jpeg444, true), true)
	checkDecodeCost(t, "progressive 4:4:4 4000x4000, no fill byte",
		headerOnlyJPEG(0xc2, 4000, 4000, jpeg444, false), true)
	// A fill byte before a baseline frame is legal and costs nothing extra: within the
	// cap it is still accepted.
	checkDecodeCost(t, "baseline 4:2:0 4000x3000, fill byte",
		headerOnlyJPEG(0xc0, 4000, 3000, jpeg420, true), false)
}

// LOW: the frame header carries the sampling factors, so a progressive 4:2:0 JPEG is
// charged for what it costs (about 7.5 bytes a pixel) rather than for 4:4:4 (15).
func TestDecodeCost_progressiveJPEGUsesSamplingFactors(t *testing.T) {
	checkDecodeCost(t, "progressive 4:2:0 3000x2000", headerOnlyJPEG(0xc2, 3000, 2000, jpeg420, false), false)
	checkDecodeCost(t, "progressive 4:4:4 3000x2000", headerOnlyJPEG(0xc2, 3000, 2000, jpeg444, false), true)
}

// A progressive photo of ordinary size can still be over the cap. The refusal says so
// plainly and names the way out, since resizing is not the only one.
func TestDecodeCost_progressiveRefusalNamesBaseline(t *testing.T) {
	msg := checkDecodeCost(t, "progressive 4:2:0 4000x3000 (12 MP)", headerOnlyJPEG(0xc2, 4000, 3000, jpeg420, false), true)
	if !strings.Contains(msg, "progressive") || !strings.Contains(msg, "baseline") {
		t.Errorf("msg = %q; want it to say that a progressive JPEG costs more and a baseline one is accepted", msg)
	}
}

// headerOnlyPNG builds a PNG header for a w×h image of the given bit depth and colour
// type, optionally with a tRNS chunk, followed by the start of its pixel data and nothing
// more. The decoder allocates the whole image before reading the first row.
func headerOnlyPNG(w, h uint32, depth, colorType byte, trns []byte) []byte {
	var b bytes.Buffer
	chunk := func(typ string, data []byte) {
		_ = binary.Write(&b, binary.BigEndian, uint32(len(data)))
		b.WriteString(typ)
		b.Write(data)
		_ = binary.Write(&b, binary.BigEndian, crc32.ChecksumIEEE(append([]byte(typ), data...)))
	}
	b.WriteString("\x89PNG\r\n\x1a\n")
	ihdr := make([]byte, 13)
	binary.BigEndian.PutUint32(ihdr[0:], w)
	binary.BigEndian.PutUint32(ihdr[4:], h)
	ihdr[8], ihdr[9] = depth, colorType
	chunk("IHDR", ihdr)
	if trns != nil {
		chunk("tRNS", trns)
	}
	chunk("IDAT", []byte{0x78, 0x9c, 0x63})
	return b.Bytes()
}

// MEDIUM: DecodeConfig stops at the IHDR, so it reports Gray or Gray16 for a gray image
// with a tRNS chunk, which the decoder turns into NRGBA or NRGBA64: four times the bytes.
func TestDecodeCost_pngTransparencyChunk(t *testing.T) {
	checkDecodeCost(t, "gray16 + tRNS 5000x5000", headerOnlyPNG(5000, 5000, 16, 0, []byte{0, 7}), true)
	checkDecodeCost(t, "gray8 + tRNS 6000x4000", headerOnlyPNG(6000, 4000, 8, 0, []byte{0, 7}), true)
	checkDecodeCost(t, "gray8 + tRNS 3000x3000", headerOnlyPNG(3000, 3000, 8, 0, []byte{0, 7}), false)
	checkDecodeCost(t, "gray16 5000x5000, no tRNS", headerOnlyPNG(5000, 5000, 16, 0, nil), false)
}

// MEDIUM: a WebP's cost depends on its payload, not on the VP8X flags DecodeConfig reads.
// A lossless (VP8L) image can need a second full buffer for its colour-indexing transform,
// and a lossy image with an ALPH chunk decodes its alpha through a full NRGBA buffer.
// The fixtures are small real files: a solid image compresses to almost nothing.
func TestDecodeCost_webpPayload(t *testing.T) {
	for _, tc := range []struct {
		file        string
		wantRefused bool
	}{
		{"vp8l_4096.webp", true},            // plain VP8L, 4096x4096
		{"vp8x_vp8l_4700.webp", true},       // VP8L behind a VP8X with no alpha flag, 4700x4700
		{"lossy_alpha_4000.webp", true},     // VP8X + ALPH + VP8, 4000x4000
		{"lossless_alpha_2000.webp", false}, // VP8L, 2000x2000
		{"lossy_alpha_2000.webp", false},    // VP8X + ALPH + VP8, 2000x2000
		{"lossy_2000.webp", false},          // plain VP8, 2000x2000
	} {
		data, err := os.ReadFile(filepath.Join("testdata", "upload", tc.file))
		if err != nil {
			t.Fatal(err)
		}
		checkDecodeCost(t, tc.file, data, tc.wantRefused)
	}
}

// The estimates count the image and the decoder's large buffers exactly, but a decoder
// also allocates a little of its own (tables, row buffers, a zlib window), about 0.1 MB
// for a JPEG and up to a tenth of the image for an 8-bit RGBA PNG. An image estimated
// right at the cap must still not allocate over it.
func TestDecodeCost_atTheCapIncludesDecoderOverhead(t *testing.T) {
	img := image.NewNRGBA(image.Rect(0, 0, 4096, 4096)) // 4 bytes a pixel: exactly 64 MB
	img.Pix[3] = 0x80                                   // not opaque, so it stays NRGBA
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	checkDecodeCost(t, "8-bit RGBA PNG 4096x4096", buf.Bytes(), true)
}

// Before the overhead margin, the estimate must already cover the buffers the decoder
// allocates; the margin is for the decoders' own small allocations, not for a payload
// the estimate gets wrong. A lossy WebP whose alpha has few levels stores it palettised,
// so the lossless alpha decode builds a packed buffer beside its NRGBA one: this
// 2797x2797 file with 16 alpha levels allocates about 8.5 bytes a pixel.
func TestDecodeCost_webpPalettedAlphaCoveredBeforeMargin(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("testdata", "upload", "lossy_alpha16_2797.webp"))
	if err != nil {
		t.Fatal(err)
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := decodeCost(format, cfg, data)
	alloc := minAllocated(func() { _, _, _ = image.Decode(bytes.NewReader(data)) })
	t.Logf("%dx%d: estimated %.1f MB before the margin, decode allocated %.1f MB", cfg.Width, cfg.Height, raw/(1<<20), float64(alloc)/(1<<20))
	if float64(alloc) > raw {
		t.Errorf("the decode allocated %.1f MB, more than the %.1f MB estimate before the margin", float64(alloc)/(1<<20), raw/(1<<20))
	}
}

// When the header cannot be walked, the fallback must cost at least as much as any frame
// the standard decoder could find in it. A frame's planes are padded to whole MCUs, and an
// MCU can be up to 32 pixels on a side, so on a very thin image a layout like 4:1:1 or
// 4:4:0 costs several times its pixel count.
func TestDecodeCost_unreadableJPEGCoversEveryLayout(t *testing.T) {
	junk := []byte{0xff, 0xd8, 0x00}
	for _, layout := range []struct {
		name  string
		comps []jpegComp
		model color.Model
	}{
		{"4:4:4", jpeg444, color.YCbCrModel},
		{"4:2:0", jpeg420, color.YCbCrModel},
		{"4:1:1", []jpegComp{{4, 1}, {1, 1}, {1, 1}}, color.YCbCrModel},
		{"4:4:0", []jpegComp{{1, 2}, {1, 1}, {1, 1}}, color.YCbCrModel},
		{"Y at 4x4", []jpegComp{{4, 4}, {1, 1}, {1, 1}}, color.YCbCrModel},
		{"cmyk, K at 4x4", []jpegComp{{1, 1}, {1, 1}, {1, 1}, {4, 4}}, color.CMYKModel},
	} {
		for _, dims := range [][2]uint16{{1, 4096}, {4096, 1}, {33, 9}, {17, 4097}, {4000, 3000}} {
			cfg := image.Config{ColorModel: layout.model, Width: int(dims[0]), Height: int(dims[1])}
			for _, sof := range []byte{0xc0, 0xc2} {
				frame, _ := decodeCost("jpeg", cfg, headerOnlyJPEG(sof, dims[0], dims[1], layout.comps, false))
				fallback, _ := decodeCost("jpeg", cfg, junk)
				if fallback < frame {
					t.Errorf("%s %dx%d (SOF %#x): fallback %.0f bytes < the frame's %.0f", layout.name, dims[0], dims[1], sof, fallback, frame)
				}
			}
		}
	}
}

// The size a refusal suggests must be accepted. uploadPixelLimit scales the file's cost
// down to the cap; the overhead margin's fixed megabyte does not scale with the pixel
// count, so it has to come off both sides first.
func TestUploadPixelLimit_suggestedSizeFits(t *testing.T) {
	for _, perPixel := range []float64{1.5, 2, 3, 4, 5, 7.5, 8, 9.5, 15, 16, 24} {
		for _, pixels := range []float64{2e6, 7.3e6, 9e6, 16e6, 25e6, 40e6} {
			cost := perPixel*pixels*decodeOverheadFactor + decodeOverheadBytes
			limit := uploadPixelLimit(pixels, cost)
			if limit > maxUploadPixels {
				t.Errorf("%.1f B/px, %.0f px: limit %.0f is over the pixel cap", perPixel, pixels, limit)
			}
			if at := perPixel*limit*decodeOverheadFactor + decodeOverheadBytes; at > maxDecodeBytes+1 {
				t.Errorf("%.1f B/px: an image of the suggested %.0f px would cost %.0f bytes, over the cap", perPixel, limit, at)
			}
		}
	}
}

// And through the message: the whole number of megapixels a refusal names, in the same
// kind of image, is not refused.
func TestDecodeUploadedImage_suggestedMegapixelsAreAccepted(t *testing.T) {
	for _, tc := range []struct {
		name  string
		build func(w, h uint32) []byte
	}{
		{"gray16 PNG", func(w, h uint32) []byte { return headerOnlyPNG(w, h, 16, 0, nil) }},
		{"gray16+tRNS PNG", func(w, h uint32) []byte { return headerOnlyPNG(w, h, 16, 0, []byte{0, 7}) }},
		{"RGBA PNG", func(w, h uint32) []byte { return headerOnlyPNG(w, h, 8, 6, nil) }},
		{"progressive 4:2:0 JPEG", func(w, h uint32) []byte { return headerOnlyJPEG(0xc2, uint16(w), uint16(h), jpeg420, false) }},
	} {
		_, msg, _ := decodeForTest(bytes.NewReader(tc.build(8000, 4000)), "banner")
		var mp int
		if _, err := fmt.Sscanf(msg[strings.Index(msg, "below ")+len("below "):], "%d", &mp); err != nil || mp < 1 {
			t.Fatalf("%s: no limit in %q", tc.name, msg)
		}
		_, msg, _ = decodeForTest(bytes.NewReader(tc.build(1000, uint32(mp)*1000)), "banner")
		if strings.Contains(msg, "too large") {
			t.Errorf("%s: the suggested %d MP is refused too: %q", tc.name, mp, msg)
		}
	}
}
