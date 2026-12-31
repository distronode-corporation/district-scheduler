package handler

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/color"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"net/http"
	"time"

	"github.com/disintegration/imaging"
	_ "golang.org/x/image/webp"
)

// Shared by all three image uploaders: the user avatar, the branding logo, and the
// branding banner. They previously each carried their own copy of this preamble, which is
// how the avatar endpoint ended up without the dimension guard the other two got.

// maxUploadPixels bounds the pixel count of any uploaded image, whatever its colour depth.
//
// The 5 MB body limit bounds bytes on the wire, not pixels, and those are very different
// numbers: a highly compressed PNG of 30000x30000 is a few hundred KB on disk and roughly
// 3.6 GB once decoded. Checking dimensions before decoding is the only thing that stops
// that, and it matters more here than the admin-only gate suggests - the process holds the
// single SQLite connection, so an OOM takes the instance down rather than just failing the
// upload. It does not even need an attacker: a genuine 12000x8000 camera PNG is well under
// 5 MB compressed.
//
// 25 megapixels covers any camera or phone photo someone might reasonably use as a banner
// (25 MP is about 6000x4167). It is not a memory bound on its own: what a decode costs
// depends on the colour model too (16-bit RGBA is 8 bytes a pixel, so 25 MP of it is
// 200 MB), and maxDecodeBytes below is the cap on that.
const maxUploadPixels = 25_000_000

// maxDecodeBytes caps what one upload may cost the decoder, estimated from the header by
// decodeCost (plus the overhead below) before any pixel is read. The result is fitted to
// at most 1600x800 (1.28 MP, the banner; the logo and avatar are smaller), so the source
// never needs to be large. At 64 MB the cap admits a baseline 4:2:0 JPEG (the usual camera
// and phone output) and an opaque lossy WebP up to the 25 MP pixel cap, a baseline 4:4:4
// JPEG up to about 19 MP, 8-bit RGBA up to about 14 MP, 16-bit RGBA or a lossless WebP up
// to about 7 MP and a transparent lossy WebP up to about 6 MP: every one at least four
// times the largest output. A progressive JPEG keeps all its
// coefficients while it decodes, so a progressive 4:2:0 photo is admitted only up to about
// 7.8 MP (a 12 MP progressive phone photo is refused), and the refusal says that saving it
// as a baseline JPEG raises the limit. With maxConcurrentDecodes slots, the decoder holds at
// most about twice this at once, plus the resize's working copy, which is smaller.
const maxDecodeBytes = 64 << 20

// decodeOverheadFactor and decodeOverheadBytes cover what a decoder allocates beyond the
// buffers decodeCost counts: tables, row buffers, a zlib window. Measured against the
// standard decoders, that was about 0.1 MB for a JPEG and at most a tenth of the image (an
// 8-bit RGBA PNG), so the estimate is charged an eighth more, plus 1 MB.
const (
	decodeOverheadFactor = 1.125
	decodeOverheadBytes  = 1 << 20
)

// maxConcurrentDecodes is how many uploads may decode and resize at once, process-wide.
// The per-user and per-workspace rate limits cap requests a minute, not memory in flight,
// and separate users and workspaces add up; this caps the sum. Image uploads are rare
// settings changes, so two is plenty.
const maxConcurrentDecodes = 2

// decodeSlotWait is the longest an upload waits for a free slot before it is refused as
// busy. A decode and resize at the byte cap takes well under a second.
const decodeSlotWait = 5 * time.Second

// decodeSlots is the process-wide semaphore: a decode holds one element while it runs.
var decodeSlots = make(chan struct{}, maxConcurrentDecodes)

// errDecodeBusy is returned when no decode slot came free in time. The handlers answer it
// with 503 rather than the 500 any other error gets (writeUploadDecodeError).
var errDecodeBusy = errors.New("image decoder busy")

// withDecodeSlot runs fn holding a decode slot, waiting for one until decodeSlotWait or
// ctx's deadline, whichever comes first, and returns errDecodeBusy without running fn if
// none came free. A ctx already cancelled or past its deadline gets errDecodeBusy too,
// even with a slot free: nobody is waiting for the result. The slot is released however
// fn returns, a panic included.
func withDecodeSlot(ctx context.Context, fn func()) error {
	if ctx.Err() != nil {
		return errDecodeBusy
	}
	select {
	case decodeSlots <- struct{}{}:
	default:
		wait, cancel := context.WithTimeout(ctx, decodeSlotWait)
		defer cancel()
		select {
		case decodeSlots <- struct{}{}:
		case <-wait.Done():
			return errDecodeBusy
		}
	}
	defer func() { <-decodeSlots }()
	fn()
	return nil
}

// decodeCost estimates, from the header alone, the peak bytes the decoder will allocate
// for an image: the finished image plus whatever working buffers the format's decoder
// holds alongside it, measured against the standard decoders. progressiveJPEG reports a
// JPEG charged as progressive, so a refusal can say why it costs more.
func decodeCost(format string, cfg image.Config, data []byte) (cost float64, progressiveJPEG bool) {
	pixels := float64(cfg.Width) * float64(cfg.Height)
	bpp := float64(pixelBytes(cfg.ColorModel))
	switch format {
	case "jpeg":
		f, ok := readJPEGFrame(data)
		if !ok {
			f = worstJPEGFrame(cfg.ColorModel)
		}
		return jpegDecodeBytes(cfg, f), f.progressive
	case "png":
		bpp = pngBytesPerPixel(bpp, data)
	case "gif":
		bpp *= 2 // the frame plus the decoder's own buffer of the same size
	case "webp":
		bpp = webpBytesPerPixel(data)
	}
	return pixels * bpp, false
}

// webpBytesPerPixel charges a WebP by the payload its decoder will run, found by walking
// the RIFF chunks to the first image chunk, rather than by the colour model DecodeConfig
// derives from the VP8X flags, which need not match it. Measured against the standard
// decoder:
//   - lossy (VP8) decodes to 4:2:0 YCbCr: 1.5 to 2 bytes a pixel, charged 2;
//   - lossless (VP8L) decodes to NRGBA, and its colour-indexing transform builds a second
//     buffer beside the first: 4.3 to 6 measured, charged 8;
//   - lossy with an ALPH chunk also decodes the alpha losslessly, through an NRGBA
//     buffer, before keeping one byte of it. Alpha with few levels is stored palettised,
//     which adds the packed half-width buffer: 7 to 8.5 measured, charged the lossless 8
//     plus 1.5, so 9.5.
//
// A chunk list it cannot walk to an image chunk is charged 9.5, the costliest.
func webpBytesPerPixel(data []byte) float64 {
	alpha := false
	for i := 12; i+8 <= len(data); {
		switch string(data[i : i+4]) {
		case "VP8 ":
			if alpha {
				return 9.5
			}
			return 2
		case "VP8L":
			return 8
		case "ALPH":
			alpha = true
		}
		n := int64(binary.LittleEndian.Uint32(data[i+4:]))
		n += n & 1 // chunks are padded to an even length
		if n > int64(len(data)-i-8) {
			break
		}
		i += 8 + int(n)
	}
	return 9.5
}

// pixelBytes is the bytes a pixel takes in the image a colour model decodes to.
func pixelBytes(model color.Model) int64 {
	// color.Palette is a slice, so it must be matched by type before the comparisons
	// below, which would panic comparing it.
	if _, ok := model.(color.Palette); ok {
		return 1
	}
	switch model {
	case color.GrayModel, color.AlphaModel:
		return 1
	case color.Gray16Model, color.Alpha16Model:
		return 2
	case color.YCbCrModel:
		return 3 // 4:4:4, the largest subsampling the header cannot tell apart
	case color.RGBAModel, color.NRGBAModel, color.CMYKModel, color.NYCbCrAModel:
		return 4
	}
	return 8 // RGBA64, NRGBA64, and anything not listed
}

// pngBytesPerPixel corrects the colour model's bytes a pixel (bpp) for what the PNG
// decoder actually builds. It reads the IHDR, which DecodeConfig has already checked is
// the first chunk; a header too short to hold it is charged the most a PNG can cost.
func pngBytesPerPixel(bpp float64, data []byte) float64 {
	if len(data) < 33 {
		return 16
	}
	// DecodeConfig stops at the IHDR, so its colour model misses a tRNS chunk, which
	// turns a gray or truecolour image into NRGBA, or NRGBA64 at 16 bits.
	if pngHasTransparency(data) {
		bpp = 4
		if data[24] == 16 { // bit depth
			bpp = 8
		}
	}
	// An interlaced PNG is decoded pass by pass into images of its own and then copied
	// into the final one, which together come to twice the image.
	if data[28] != 0 {
		bpp *= 2
	}
	return bpp
}

// pngHasTransparency reports whether a gray or truecolour PNG (colour type 0 or 2) has a
// tRNS chunk before its pixel data, which is where the decoder honours one. A chunk list
// it cannot walk to the first IDAT counts as having one.
func pngHasTransparency(data []byte) bool {
	if ct := data[25]; ct != 0 && ct != 2 {
		return false
	}
	for i := 33; i+12 <= len(data); {
		n := int64(binary.BigEndian.Uint32(data[i:]))
		switch string(data[i+4 : i+8]) {
		case "tRNS":
			return true
		case "IDAT":
			return false
		}
		if n > int64(len(data)-i-12) {
			break
		}
		i += 12 + int(n)
	}
	return true
}

// jpegFrame is what a JPEG's frame header says about its cost: whether it is
// progressive, and each component's horizontal and vertical sampling factors.
type jpegFrame struct {
	progressive bool
	sampling    [][2]int
}

// readJPEGFrame walks the marker segments that may precede the first frame header
// (APPn, DQT, DHT, DRI, COM), skipping any run of 0xFF fill bytes before each marker as
// the standard decoder does, and parses that frame. ok is false for anything else: a
// marker it does not expect, a length below 2 or past the end, or a frame header it
// cannot read. The caller then charges the worst case, so an unusual file can only cost
// its uploader a stricter limit, never the server an under-estimate.
func readJPEGFrame(data []byte) (f jpegFrame, ok bool) {
	i := 2 // after SOI
	for {
		if i >= len(data) || data[i] != 0xff {
			return f, false
		}
		for i < len(data) && data[i] == 0xff {
			i++
		}
		if i+3 > len(data) {
			return f, false
		}
		marker := data[i]
		n := int(binary.BigEndian.Uint16(data[i+1:]))
		if n < 2 || i+1+n > len(data) {
			return f, false
		}
		seg := data[i+3 : i+1+n]
		switch {
		case marker == 0xc0, marker == 0xc1, marker == 0xc2:
			return parseJPEGFrame(marker == 0xc2, seg)
		case marker >= 0xe0 && marker <= 0xef, marker == 0xdb, marker == 0xc4, marker == 0xdd, marker == 0xfe:
			i += 1 + n
		default:
			return f, false
		}
	}
}

// parseJPEGFrame reads a frame header's component sampling factors. The standard decoder
// takes 1, 3 or 4 components with factors from 1 to 4.
func parseJPEGFrame(progressive bool, seg []byte) (jpegFrame, bool) {
	if len(seg) < 6 {
		return jpegFrame{}, false
	}
	nc := int(seg[5])
	if (nc != 1 && nc != 3 && nc != 4) || len(seg) < 6+3*nc {
		return jpegFrame{}, false
	}
	f := jpegFrame{progressive: progressive}
	for c := range nc {
		hv := seg[6+3*c+1]
		h, v := int(hv>>4), int(hv&0x0f)
		if h < 1 || h > 4 || v < 1 || v > 4 {
			return jpegFrame{}, false
		}
		f.sampling = append(f.sampling, [2]int{h, v})
	}
	return f, true
}

// worstJPEGFrame is the frame charged when the header could not be walked: progressive,
// for the component count the colour model implies, with every component sampled 4x4.
// That puts every plane at full resolution padded to the largest MCU the decoder takes
// (32x32), so no frame it could find in the file costs more, however thin the image.
func worstJPEGFrame(model color.Model) jpegFrame {
	n := 4
	switch model {
	case color.GrayModel:
		n = 1
	case color.YCbCrModel, color.RGBAModel:
		n = 3
	}
	f := jpegFrame{progressive: true}
	for range n {
		f.sampling = append(f.sampling, [2]int{4, 4})
	}
	return f
}

// jpegDecodeBytes is what the standard decoder allocates for a frame, counted in 8x8
// blocks per component over whole MCUs: 64 bytes a block for the component's plane, and
// for a progressive frame 256 more for its coefficients (64 int32s), which it keeps until
// the last scan. Four components are then converted into a CMYK image, and three marked
// as RGB into an RGBA one, each another 4 bytes a pixel.
func jpegDecodeBytes(cfg image.Config, f jpegFrame) float64 {
	if len(f.sampling) == 1 {
		f.sampling = [][2]int{{1, 1}} // a single component is decoded unsampled
	}
	maxH, maxV := 1, 1
	for _, s := range f.sampling {
		maxH, maxV = max(maxH, s[0]), max(maxV, s[1])
	}
	mcus := float64((cfg.Width+8*maxH-1)/(8*maxH)) * float64((cfg.Height+8*maxV-1)/(8*maxV))
	// The decoder lays out the planes from the first component's factors. When the
	// first component is not the largest (a layout only unusual encoders write), charge
	// every plane at full resolution rather than predict how it is upsampled.
	standard := f.sampling[0] == [2]int{maxH, maxV}
	var cost float64
	for _, s := range f.sampling {
		blocks := mcus * float64(s[0]*s[1])
		plane := blocks
		if !standard {
			plane = mcus * float64(maxH*maxV)
		}
		cost += 64 * plane
		if f.progressive {
			cost += 256 * blocks
		}
	}
	if len(f.sampling) == 4 || cfg.ColorModel == color.RGBAModel {
		cost += 4 * float64(cfg.Width) * float64(cfg.Height)
	}
	return cost
}

// decodeUploadedImage validates, decodes and fits an uploaded image within fitW x fitH,
// preserving its aspect ratio and never upscaling.
//
// Returns (img, "", nil) on success; (nil, msg, nil) when the upload should be rejected
// with 400 and msg shown to the admin; (nil, "", errDecodeBusy) when no decode slot came
// free in time; (nil, "", err) for an internal failure.
func decodeUploadedImage(ctx context.Context, file io.Reader, label string, fitW, fitH int) (image.Image, string, error) {
	sniff := make([]byte, 512)
	// io.ReadFull rather than a bare Read: Read is permitted to return fewer bytes than
	// requested with no error, which would hand DetectContentType a short prefix and
	// misclassify a perfectly valid image. A file shorter than 512 bytes yields
	// ErrUnexpectedEOF, which is fine - n is still correct.
	n, err := io.ReadFull(file, sniff)
	if err != nil && err != io.ErrUnexpectedEOF && err != io.EOF {
		return nil, "", fmt.Errorf("read %s: %w", label, err)
	}
	switch http.DetectContentType(sniff[:n]) {
	case "image/jpeg", "image/png", "image/gif", "image/webp":
	default:
		return nil, label + " must be JPEG, PNG, GIF, or WebP", nil
	}

	var buf bytes.Buffer
	buf.Write(sniff[:n])
	if _, err := buf.ReadFrom(file); err != nil {
		return nil, "", fmt.Errorf("read %s: %w", label, err)
	}
	data := buf.Bytes()

	// Header only - DecodeConfig reads the dimensions and colour model without allocating
	// the pixel buffer, which is the whole point: we learn what the image will cost before
	// committing the memory to find out.
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, "could not decode image", nil
	}
	pixels := float64(cfg.Width) * float64(cfg.Height)
	cost, progressive := decodeCost(format, cfg, data)
	cost = cost*decodeOverheadFactor + decodeOverheadBytes
	if pixels > maxUploadPixels || cost > maxDecodeBytes {
		limit := uploadPixelLimit(pixels, cost)
		msg := fmt.Sprintf("image is too large to process (%dx%d); please resize it below %d megapixels",
			cfg.Width, cfg.Height, int64(limit)/1_000_000)
		if progressive {
			msg += ". A progressive JPEG takes several times the memory of a baseline JPEG to " +
				"decode, so saving it as a baseline JPEG raises the limit"
		}
		return nil, msg, nil
	}

	// The decode and the resize both run inside the slot, so the full-size image is
	// garbage before the slot is given back and the slots bound what is held, not just
	// what is being decoded.
	var img image.Image
	if err := withDecodeSlot(ctx, func() {
		decoded, _, err := image.Decode(bytes.NewReader(data))
		if err != nil {
			return
		}
		img = imaging.Fit(decoded, fitW, fitH, imaging.Lanczos)
	}); err != nil {
		return nil, "", err
	}
	if img == nil {
		return nil, "could not decode image", nil
	}
	return img, "", nil
}

// uploadPixelLimit is the largest pixel count accepted for an image like this one, which
// has pixels pixels and costs cost bytes, overhead included: the pixel cap, or the count
// at which the part of the cost that scales with pixels reaches the byte cap, whichever is
// lower. The overhead's fixed bytes come off both sides first, so an image of the size
// suggested is accepted.
func uploadPixelLimit(pixels, cost float64) float64 {
	return min(maxUploadPixels, (maxDecodeBytes-decodeOverheadBytes)*pixels/(cost-decodeOverheadBytes))
}

// writeUploadDecodeError answers an error from decodeUploadedImage: 503 with a Retry-After
// when the decoder was busy, otherwise a logged 500.
func (h *Handler) writeUploadDecodeError(w http.ResponseWriter, r *http.Request, label string, err error) {
	if errors.Is(err, errDecodeBusy) {
		w.Header().Set("Retry-After", "5")
		h.writeError(w, http.StatusServiceUnavailable, "the server is busy processing other images; try again in a few seconds")
		return
	}
	h.logger.ErrorContext(r.Context(), label+": read body", "error", err)
	h.writeError(w, http.StatusInternalServerError, "internal error")
}
