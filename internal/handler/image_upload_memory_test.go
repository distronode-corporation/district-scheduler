package handler_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"hash/crc32"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/calnode/calnode/internal/handler"
)

// The image uploads cap what an upload may cost to DECODE, not just its pixel count. A
// file's header names its dimensions and colour model, and the decoder allocates from
// those alone, before it has read a single pixel. So a file of a few dozen bytes can
// declare an image whose decode allocates hundreds of megabytes, and the cap has to be
// checked against the header before the decoder runs.

// uploadKind is one of the three endpoints that share the decode path.
type uploadKind struct {
	field  string
	path   string
	upload func(*handler.Handler) http.HandlerFunc
}

var uploadKinds = []uploadKind{
	{"avatar", "/v1/users/me/avatar", func(h *handler.Handler) http.HandlerFunc { return h.RequireAuth(h.UploadAvatar) }},
	{"logo", "/v1/settings/branding/logo", func(h *handler.Handler) http.HandlerFunc { return h.RequireAuth(h.UploadBrandingLogo) }},
	{"banner", "/v1/settings/branding/banner", func(h *handler.Handler) http.HandlerFunc { return h.RequireAuth(h.UploadBrandingBanner) }},
}

// pngChunk appends one PNG chunk (length, type, data, CRC) to b.
func pngChunk(b *bytes.Buffer, typ string, data []byte) {
	var n [4]byte
	binary.BigEndian.PutUint32(n[:], uint32(len(data)))
	b.Write(n[:])
	b.WriteString(typ)
	b.Write(data)
	binary.BigEndian.PutUint32(n[:], crc32.ChecksumIEEE(append([]byte(typ), data...)))
	b.Write(n[:])
}

// headerOnlyPNG16 is a PNG that declares a w×h 16-bit RGBA image and stops just after the
// start of its pixel data: a valid header and nothing to decode. 16-bit RGBA decodes to
// image.NRGBA64 at 8 bytes a pixel, so 5000x5000 is 25 megapixels, exactly at the pixel
// cap, and 200 MB of buffer.
func headerOnlyPNG16(w, h uint32) []byte {
	var b bytes.Buffer
	b.WriteString("\x89PNG\r\n\x1a\n")
	ihdr := make([]byte, 13)
	binary.BigEndian.PutUint32(ihdr[0:], w)
	binary.BigEndian.PutUint32(ihdr[4:], h)
	ihdr[8], ihdr[9] = 16, 6 // bit depth 16, colour type RGBA
	pngChunk(&b, "IHDR", ihdr)
	pngChunk(&b, "IDAT", []byte{0x78, 0x9c, 0x63}) // a zlib header and one byte of deflate
	return b.Bytes()
}

// headerOnlyProgressiveJPEG is a progressive JPEG that declares a w×h three-component image
// and stops at the start of its first scan. A progressive decode keeps every DCT
// coefficient of the image until the last scan, as int32s, so its working memory is far
// larger than the image it produces.
func headerOnlyProgressiveJPEG(w, h uint16) []byte {
	var b bytes.Buffer
	seg := func(marker byte, data []byte) {
		b.Write([]byte{0xff, marker, byte((len(data) + 2) >> 8), byte(len(data) + 2)})
		b.Write(data)
	}
	b.Write([]byte{0xff, 0xd8}) // SOI
	seg(0xdb, append([]byte{0x00}, bytes.Repeat([]byte{1}, 64)...))
	seg(0xc2, []byte{8, byte(h >> 8), byte(h), byte(w >> 8), byte(w), 3, // SOF2
		1, 0x11, 0, 2, 0x11, 0, 3, 0x11, 0})
	seg(0xc4, append([]byte{0x00, 1}, append(make([]byte, 15), 0)...)) // one DC code
	seg(0xda, []byte{3, 1, 0x00, 2, 0x00, 3, 0x00, 0, 0, 0})           // SOS, DC first pass
	return b.Bytes()
}

// opaquePNG encodes a w×h 8-bit RGBA PNG with a little detail, so it decodes as
// image.NRGBA at 4 bytes a pixel.
func opaquePNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y += 97 {
		for x := 0; x < w; x += 89 {
			img.Set(x, y, color.NRGBA{R: uint8(x), G: uint8(y), B: 90, A: 200})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

// refusalAllocBudget is what refusing a file with only a header may allocate: the multipart
// parse, the body read and the header decode. It is a tiny fraction of the 200 MB the
// fixtures below would cost to decode, so passing it means the decoder never ran.
const refusalAllocBudget = 8 << 20

// TestImageUploads_decodedSizeIsCappedBeforeDecoding pins the byte cap: a
// header that passes the pixel cap but declares a decode far larger than the byte cap is
// refused with the existing 400, on every endpoint, before the decoder allocates.
func TestImageUploads_decodedSizeIsCappedBeforeDecoding(t *testing.T) {
	for _, img := range []struct {
		name string
		data []byte
	}{
		{"16-bit RGBA PNG, 5000x5000", headerOnlyPNG16(5000, 5000)},
		{"progressive JPEG, 4000x4000", headerOnlyProgressiveJPEG(4000, 4000)},
	} {
		cfg, _, err := image.DecodeConfig(bytes.NewReader(img.data))
		if err != nil {
			t.Fatalf("%s: fixture header does not parse: %v", img.name, err)
		}
		// The premise: these sail under the 25 MP pixel cap, so only a byte cap stops them.
		if px := cfg.Width * cfg.Height; px > 25_000_000 {
			t.Fatalf("%s: %d pixels, over the pixel cap; it would not exercise the byte cap", img.name, px)
		}
		for _, k := range uploadKinds {
			t.Run(img.name+"/"+k.field, func(t *testing.T) {
				h, _, key, _ := setupWorkspaceWithDB(t)
				var rec *httptest.ResponseRecorder
				alloc := handler.BytesAllocatedBy(func() {
					rec = httptest.NewRecorder()
					k.upload(h)(rec, uploadForm(t, k.path, k.field, img.data, key))
				})
				t.Logf("%d-byte file: status %d, %d bytes (%.1f MB) allocated", len(img.data), rec.Code, alloc, float64(alloc)/(1<<20))
				if rec.Code != http.StatusBadRequest {
					t.Fatalf("upload: %d; want 400 — %s", rec.Code, rec.Body.String())
				}
				if !strings.Contains(rec.Body.String(), "too large to process") {
					t.Errorf("body = %s; want the too-large refusal", rec.Body.String())
				}
				if alloc > refusalAllocBudget {
					t.Errorf("refusing a %d-byte upload allocated %.1f MB; want under %d MB (the decoder ran)",
						len(img.data), float64(alloc)/(1<<20), refusalAllocBudget>>20)
				}
			})
		}
	}
}

// A guard that refuses ordinary photos is not a fix: a 12 MP 8-bit image, the size of a
// phone photo, decodes to 48 MB and must still be accepted on every endpoint.
func TestImageUploads_ordinaryImageUnderTheCapIsAccepted(t *testing.T) {
	photo := opaquePNG(t, 4000, 3000)
	for _, k := range uploadKinds {
		t.Run(k.field, func(t *testing.T) {
			h, _, key, _ := setupWorkspaceWithDB(t)
			rec := httptest.NewRecorder()
			k.upload(h)(rec, uploadForm(t, k.path, k.field, photo, key))
			if rec.Code != http.StatusOK {
				t.Fatalf("upload of a 12 MP 8-bit PNG: %d; want 200 — %s", rec.Code, rec.Body.String())
			}
		})
	}
}

// While every decode slot is held, an upload waits until its request's deadline and is
// then refused with 503 and a Retry-After, on every endpoint, and the slot path leaks
// nothing: the same upload succeeds once the slots are free.
func TestImageUploads_busyDecoderAnswers503(t *testing.T) {
	small := solidPNG(t, 40, 20, color.NRGBA{G: 200, A: 255})
	for _, k := range uploadKinds {
		t.Run(k.field, func(t *testing.T) {
			h, _, key, _ := setupWorkspaceWithDB(t)
			release := handler.HoldDecodeSlotsForTest()
			ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
			rec := httptest.NewRecorder()
			k.upload(h)(rec, uploadForm(t, k.path, k.field, small, key).WithContext(ctx))
			cancel()
			release()
			if rec.Code != http.StatusServiceUnavailable {
				t.Fatalf("upload while saturated: %d; want 503 — %s", rec.Code, rec.Body.String())
			}
			var body map[string]string
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || len(body) != 1 || !strings.Contains(body["error"], "busy") {
				t.Errorf("body = %s; want the usual {\"error\": ...} shape saying busy", rec.Body.String())
			}
			if ra := rec.Header().Get("Retry-After"); ra == "" {
				t.Error("no Retry-After on the busy refusal")
			}

			rec = httptest.NewRecorder()
			k.upload(h)(rec, uploadForm(t, k.path, k.field, small, key))
			if rec.Code != http.StatusOK {
				t.Fatalf("upload after the slots were freed: %d; want 200 — %s", rec.Code, rec.Body.String())
			}
		})
	}
}
