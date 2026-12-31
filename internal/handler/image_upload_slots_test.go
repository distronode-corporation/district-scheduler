package handler

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// The decode slots bound how many uploads decode at once across the whole process, so
// the memory the decoder can hold is maxConcurrentDecodes times the byte cap, whoever
// sends the uploads. These tests drive the package-level semaphore directly; nothing in
// this package runs tests in parallel, so no other test competes for it.

// TestWithDecodeSlot_boundsConcurrency starts many decodes at once and records the most
// that were ever inside the slot together.
func TestWithDecodeSlot_boundsConcurrency(t *testing.T) {
	const n = 12
	var active, peak atomic.Int32
	entered := make(chan struct{}, n)
	release := make(chan struct{})
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for range n {
		wg.Go(func() {
			errs <- withDecodeSlot(context.Background(), func() {
				cur := active.Add(1)
				for {
					p := peak.Load()
					if cur <= p || peak.CompareAndSwap(p, cur) {
						break
					}
				}
				entered <- struct{}{}
				<-release
				active.Add(-1)
			})
		})
	}
	for range maxConcurrentDecodes {
		<-entered
	}
	// The slots are full: no further decode may start while they are held.
	select {
	case <-entered:
		t.Fatalf("decode %d started while %d slots were held", maxConcurrentDecodes+1, maxConcurrentDecodes)
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Errorf("a decode waiting for a slot failed: %v", err)
		}
	}
	if got := len(entered) + maxConcurrentDecodes; got != n {
		t.Errorf("%d of %d decodes ran", got, n)
	}
	if p := peak.Load(); p != maxConcurrentDecodes {
		t.Errorf("peak concurrent decodes = %d; want %d", p, maxConcurrentDecodes)
	}
	if len(decodeSlots) != 0 {
		t.Errorf("%d slots still held after every decode returned", len(decodeSlots))
	}
}

// When every slot stays held past the caller's deadline, the decode is refused as busy
// and never runs.
func TestWithDecodeSlot_busyWhenFull(t *testing.T) {
	for range maxConcurrentDecodes {
		decodeSlots <- struct{}{}
	}
	defer func() {
		for range maxConcurrentDecodes {
			<-decodeSlots
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	ran := false
	start := time.Now()
	err := withDecodeSlot(ctx, func() { ran = true })
	if !errors.Is(err, errDecodeBusy) {
		t.Fatalf("err = %v; want errDecodeBusy", err)
	}
	if ran {
		t.Error("the decode ran without a slot")
	}
	if waited := time.Since(start); waited < 25*time.Millisecond || waited > decodeSlotWait {
		t.Errorf("waited %v; want about the caller's 30ms deadline", waited)
	}
}

// A request already cancelled (its client gone) or past its deadline never decodes, even
// when a slot is free: the work would be thrown away, and it would hold a slot others
// are waiting for.
func TestWithDecodeSlot_cancelledRequestNeverDecodes(t *testing.T) {
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	expired, cancel2 := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel2()
	for name, ctx := range map[string]context.Context{"cancelled": cancelled, "past its deadline": expired} {
		ran := false
		if err := withDecodeSlot(ctx, func() { ran = true }); !errors.Is(err, errDecodeBusy) {
			t.Errorf("%s: err = %v; want errDecodeBusy", name, err)
		}
		if ran {
			t.Errorf("%s: the decode ran", name)
		}
		if len(decodeSlots) != 0 {
			t.Errorf("%s: %d slots held afterwards", name, len(decodeSlots))
		}
	}
}

// A slot is given back when the decode panics, so a decoder bug cannot leak the slots
// one request at a time until every upload is refused.
func TestWithDecodeSlot_releasedOnPanic(t *testing.T) {
	for i := range maxConcurrentDecodes + 1 {
		func() {
			defer func() {
				if r := recover(); r != "decoder bug" {
					t.Fatalf("panic %d: recovered %v; want the decoder's panic", i, r)
				}
			}()
			_ = withDecodeSlot(context.Background(), func() { panic("decoder bug") })
		}()
		if len(decodeSlots) != 0 {
			t.Fatalf("after panic %d, %d slots are still held", i, len(decodeSlots))
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := withDecodeSlot(ctx, func() {}); err != nil {
		t.Errorf("a decode after the panics: %v; want a free slot", err)
	}
}

// A slot is given back when the decode fails: a PNG whose header is valid and under every
// cap but whose pixel data is cut short.
func TestDecodeUploadedImage_releasesSlotOnDecodeError(t *testing.T) {
	good := pngOfSize(t, 100, 100)
	truncated := good[:len(good)-20]
	for i := range maxConcurrentDecodes + 1 {
		img, msg, err := decodeForTest(bytes.NewReader(truncated), "logo")
		if err != nil || img != nil || msg != "could not decode image" {
			t.Fatalf("attempt %d: (%v, %q, %v); want the could-not-decode refusal", i, img, msg, err)
		}
		if len(decodeSlots) != 0 {
			t.Fatalf("after failed decode %d, %d slots are still held", i, len(decodeSlots))
		}
	}
	if img, msg, err := decodeForTest(bytes.NewReader(good), "logo"); err != nil || msg != "" || img == nil {
		t.Errorf("a good image after the failures: (%v, %q, %v); want it decoded", img, msg, err)
	}
}

// The decode returns the image already fitted, so the full-size buffer is released inside
// the slot rather than held by the handler while it resizes.
func TestDecodeUploadedImage_fitsInsideTheSlot(t *testing.T) {
	img, msg, err := decodeUploadedImage(context.Background(), bytes.NewReader(pngOfSize(t, 2000, 1000)), "avatar", 400, 400)
	if err != nil || msg != "" {
		t.Fatalf("(%q, %v); want success", msg, err)
	}
	if b := img.Bounds(); b.Dx() != 400 || b.Dy() != 200 {
		t.Errorf("bounds = %v; want 400x200, fitted", b)
	}
}

// The byte cap names the megapixel limit for the file it refused: for 16-bit colour, 64 MB
// over 8 bytes a pixel and the overhead margin, about 7.4 MP.
func TestDecodeUploadedImage_byteCapMessage(t *testing.T) {
	var buf bytes.Buffer
	img := image.NewNRGBA64(image.Rect(0, 0, 3000, 3000)) // 9 MP at 8 bytes a pixel: 72 MB
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	_, msg, err := decodeForTest(&buf, "banner")
	if err != nil {
		t.Fatal(err)
	}
	if want := "image is too large to process (3000x3000); please resize it below 7 megapixels"; msg != want {
		t.Errorf("msg = %q; want %q", msg, want)
	}
}

// webpChunks builds a RIFF WebP container holding the named chunks, each with a 3-byte
// payload, so the walker has to step over the padding byte too.
func webpChunks(fourccs ...string) []byte {
	b := []byte("RIFF\x00\x00\x00\x00WEBP")
	for _, cc := range fourccs {
		b = append(b, cc...)
		b = append(b, 3, 0, 0, 0, 1, 2, 3, 0)
	}
	return b
}

// decodeCost per pixel, for each format and colour model, on 64x64 images (whole MCUs at
// every sampling, so no padding enters the figures).
func TestDecodeCost(t *testing.T) {
	pngHeader := func(interlace byte) []byte {
		b := make([]byte, 33)
		b[25], b[28] = 6, interlace // colour type RGBA: no tRNS to look for
		return b
	}
	jpegOf := func(sof byte, comps []jpegComp) []byte { return headerOnlyJPEG(sof, 64, 64, comps, false) }
	cmyk := []jpegComp{{1, 1}, {1, 1}, {1, 1}, {1, 1}}
	gray := []jpegComp{{2, 2}} // a single component is decoded unsampled whatever it says
	oddFirst := []jpegComp{{1, 1}, {2, 2}, {1, 1}}
	junk := []byte{0xff, 0xd8, 0x00}
	custom := color.ModelFunc(func(c color.Color) color.Color { return c })
	for _, tc := range []struct {
		name   string
		format string
		model  color.Model
		data   []byte
		want   float64
	}{
		{"png gray", "png", color.GrayModel, pngHeader(0), 1},
		{"png gray16", "png", color.Gray16Model, pngHeader(0), 2},
		{"png paletted", "png", color.Palette{color.Black, color.White}, pngHeader(0), 1},
		{"png rgba", "png", color.RGBAModel, pngHeader(0), 4},
		{"png nrgba", "png", color.NRGBAModel, pngHeader(0), 4},
		{"png rgba64", "png", color.RGBA64Model, pngHeader(0), 8},
		{"png nrgba64", "png", color.NRGBA64Model, pngHeader(0), 8},
		{"png nrgba64 interlaced", "png", color.NRGBA64Model, pngHeader(1), 16},
		{"png short header", "png", color.GrayModel, []byte{1, 2, 3}, 16},
		{"png gray + tRNS", "png", color.GrayModel, headerOnlyPNG(64, 64, 8, 0, []byte{0, 1}), 4},
		{"png gray16 + tRNS", "png", color.Gray16Model, headerOnlyPNG(64, 64, 16, 0, []byte{0, 1}), 8},
		{"png rgb + tRNS", "png", color.RGBAModel, headerOnlyPNG(64, 64, 8, 2, []byte{0, 1, 0, 1, 0, 1}), 4},
		{"png gray, no tRNS", "png", color.GrayModel, headerOnlyPNG(64, 64, 8, 0, nil), 1},
		{"png paletted + tRNS stays paletted", "png", color.Palette{color.Black}, headerOnlyPNG(64, 64, 8, 3, []byte{0}), 1},
		{"png gray, chunks cut short before IDAT", "png", color.GrayModel, headerOnlyPNG(64, 64, 8, 0, nil)[:40], 4},
		{"png gray, chunk length past the end", "png", color.GrayModel, append(headerOnlyPNG(64, 64, 8, 0, nil)[:33], 0xff, 0xff, 0xff, 0xff, 't', 'E', 'X', 't', 0, 0, 0, 0), 4},
		{"png alpha", "png", color.AlphaModel, pngHeader(0), 1},
		{"png alpha16", "png", color.Alpha16Model, pngHeader(0), 2},
		{"png unknown model", "png", custom, pngHeader(0), 8},
		{"gif", "gif", color.Palette{color.Black}, nil, 2},
		{"webp lossy", "webp", color.YCbCrModel, webpChunks("VP8 "), 2},
		{"webp lossy + alpha", "webp", color.NYCbCrAModel, webpChunks("VP8X", "ALPH", "VP8 "), 9.5},
		{"webp lossy behind VP8X, no alpha", "webp", color.YCbCrModel, webpChunks("VP8X", "ICCP", "VP8 "), 2},
		{"webp lossless", "webp", color.NRGBAModel, webpChunks("VP8L"), 8},
		{"webp lossless behind VP8X, model says YCbCr", "webp", color.YCbCrModel, webpChunks("VP8X", "VP8L"), 8},
		{"webp, no image chunk", "webp", color.YCbCrModel, webpChunks("VP8X", "EXIF"), 9.5},
		{"webp, chunk length past the end", "webp", color.YCbCrModel, append(webpChunks("VP8X"), 'I', 'C', 'C', 'P', 0xff, 0xff, 0xff, 0x7f), 9.5},
		{"jpeg gray", "jpeg", color.GrayModel, jpegOf(0xc0, gray), 1},
		{"jpeg 4:4:4", "jpeg", color.YCbCrModel, jpegOf(0xc0, jpeg444), 3},
		{"jpeg 4:2:0", "jpeg", color.YCbCrModel, jpegOf(0xc0, jpeg420), 1.5},
		{"jpeg rgb", "jpeg", color.RGBAModel, jpegOf(0xc0, jpeg444), 7},
		{"jpeg cmyk", "jpeg", color.CMYKModel, jpegOf(0xc0, cmyk), 8},
		{"jpeg first component not the largest", "jpeg", color.YCbCrModel, jpegOf(0xc0, oddFirst), 3},
		{"progressive gray", "jpeg", color.GrayModel, jpegOf(0xc2, gray), 5},
		{"progressive 4:4:4", "jpeg", color.YCbCrModel, jpegOf(0xc2, jpeg444), 15},
		{"progressive 4:2:0", "jpeg", color.YCbCrModel, jpegOf(0xc2, jpeg420), 7.5},
		{"progressive cmyk", "jpeg", color.CMYKModel, jpegOf(0xc2, cmyk), 24},
		{"progressive, first component not the largest", "jpeg", color.YCbCrModel, jpegOf(0xc2, oddFirst), 9},
		{"unreadable jpeg, gray", "jpeg", color.GrayModel, junk, 5},
		{"unreadable jpeg, ycbcr", "jpeg", color.YCbCrModel, junk, 15},
		{"unreadable jpeg, rgb", "jpeg", color.RGBAModel, junk, 19},
		{"unreadable jpeg, cmyk", "jpeg", color.CMYKModel, junk, 24},
	} {
		cfg := image.Config{ColorModel: tc.model, Width: 64, Height: 64}
		cost, _ := decodeCost(tc.format, cfg, tc.data)
		if got := cost / (64 * 64); got != tc.want {
			t.Errorf("%s: %v bytes a pixel; want %v", tc.name, got, tc.want)
		}
	}
}

// readJPEGFrame walks to the first frame header the way the standard decoder does, and
// gives up, so that the worst case is charged, on anything it does not expect.
func TestReadJPEGFrame(t *testing.T) {
	var encoded bytes.Buffer
	if err := jpeg.Encode(&encoded, image.NewRGBA(image.Rect(0, 0, 16, 16)), nil); err != nil {
		t.Fatal(err)
	}
	frame := []byte{0xff, 0xc2, 0x00, 0x0b, 8, 0, 16, 0, 16, 1, 1, 0x11, 0}
	withFill := append([]byte{0xff, 0xd8, 0xff, 0xff, 0xff}, frame[1:]...)
	for _, tc := range []struct {
		name        string
		data        []byte
		ok          bool
		progressive bool
		comps       int
	}{
		{"baseline from image/jpeg", encoded.Bytes(), true, false, 3},
		{"progressive behind a fill byte", headerOnlyJPEG(0xc2, 16, 16, jpeg444, true), true, true, 3},
		{"progressive behind three fill bytes", withFill, true, true, 1},
		{"baseline behind a fill byte", headerOnlyJPEG(0xc0, 16, 16, jpeg420, true), true, false, 3},
		{"extended sequential (SOF1)", []byte{0xff, 0xd8, 0xff, 0xc1, 0x00, 0x0b, 8, 0, 16, 0, 16, 1, 1, 0x11, 0}, true, false, 1},
		{"junk where a marker belongs", []byte{0xff, 0xd8, 0x00, 0xc0}, false, false, 0},
		{"a scan before any frame", []byte{0xff, 0xd8, 0xff, 0xda, 0x00, 0x02}, false, false, 0},
		{"a length below 2", []byte{0xff, 0xd8, 0xff, 0xe0, 0x00, 0x01, 0xff, 0xc2}, false, false, 0},
		{"a length past the end", []byte{0xff, 0xd8, 0xff, 0xe0, 0x01, 0x00, 0, 0}, false, false, 0},
		{"fill bytes to the end", []byte{0xff, 0xd8, 0xff, 0xff}, false, false, 0},
		{"a frame too short to read", []byte{0xff, 0xd8, 0xff, 0xc0, 0x00, 0x05, 8, 0, 16}, false, false, 0},
		{"two components", []byte{0xff, 0xd8, 0xff, 0xc0, 0x00, 0x0e, 8, 0, 16, 0, 16, 2, 1, 0x11, 0, 2, 0x11, 0}, false, false, 0},
		{"a component list cut short", []byte{0xff, 0xd8, 0xff, 0xc0, 0x00, 0x0b, 8, 0, 16, 0, 16, 3, 1, 0x11, 0}, false, false, 0},
		{"a sampling factor of 0", []byte{0xff, 0xd8, 0xff, 0xc0, 0x00, 0x0b, 8, 0, 16, 0, 16, 1, 1, 0x01, 0}, false, false, 0},
		{"a sampling factor of 5", []byte{0xff, 0xd8, 0xff, 0xc0, 0x00, 0x0b, 8, 0, 16, 0, 16, 1, 1, 0x15, 0}, false, false, 0},
		{"empty", nil, false, false, 0},
	} {
		f, ok := readJPEGFrame(tc.data)
		if ok != tc.ok || f.progressive != tc.progressive || len(f.sampling) != tc.comps {
			t.Errorf("%s: (progressive %v, %d components, ok %v); want (%v, %d, %v)",
				tc.name, f.progressive, len(f.sampling), ok, tc.progressive, tc.comps, tc.ok)
		}
	}
}
