package media

import (
	"bytes"
	"context"
	"encoding/binary"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/image/bmp"

	"github.com/Jaaayden/telegram-uploader/internal/model"
)

func makeTestImage(w, h int, c color.Color) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, c)
		}
	}
	return img
}

func writeJPEGWithOrientation(t *testing.T, path string, w, h, orient int) {
	t.Helper()
	var raw bytes.Buffer
	if err := jpeg.Encode(&raw, makeTestImage(w, h, color.NRGBA{R: 20, G: 120, B: 220, A: 255}), &jpeg.Options{Quality: 90}); err != nil {
		t.Fatal(err)
	}
	data := raw.Bytes()
	// Build minimal APP1 Exif segment with little-endian TIFF Orientation tag.
	tiff := make([]byte, 8+2+12+4)
	copy(tiff[0:2], "II")
	binary.LittleEndian.PutUint16(tiff[2:4], 0x002A)
	binary.LittleEndian.PutUint32(tiff[4:8], 8)
	binary.LittleEndian.PutUint16(tiff[8:10], 1)
	binary.LittleEndian.PutUint16(tiff[10:12], exifTagOrientation)
	binary.LittleEndian.PutUint16(tiff[12:14], 3) // SHORT
	binary.LittleEndian.PutUint32(tiff[14:18], 1)
	binary.LittleEndian.PutUint16(tiff[18:20], uint16(orient))

	payload := append([]byte("Exif\x00\x00"), tiff...)
	seg := make([]byte, 4+len(payload))
	seg[0], seg[1] = 0xFF, 0xE1
	binary.BigEndian.PutUint16(seg[2:4], uint16(len(payload)+2))
	copy(seg[4:], payload)

	var out bytes.Buffer
	out.Write(data[:2]) // SOI
	out.Write(seg)
	out.Write(data[2:])
	if err := os.WriteFile(path, out.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestDetectMediaKindAndStripExtension(t *testing.T) {
	cases := []struct {
		name  string
		kind  model.MediaKind
		ok    bool
		strip string
	}{
		{"clip.MP4", model.MediaVideo, true, "clip"},
		{"photo.jpg", model.MediaImage, true, "photo"},
		{"photo.JPEG", model.MediaImage, true, "photo"},
		{"shot.png", model.MediaImage, true, "shot"},
		{"pic.webp", model.MediaImage, true, "pic"},
		{"anim.gif", model.MediaImage, true, "anim"},
		{"raw.bmp", model.MediaImage, true, "raw"},
		{"scan.tiff", model.MediaImage, true, "scan"},
		{"iphone.HEIC", model.MediaImage, true, "iphone"},
		{"notes.txt", "", false, "notes.txt"},
		{"archive.tar.gz", "", false, "archive.tar.gz"},
	}
	for _, tc := range cases {
		kind, ok := DetectMediaKind(tc.name)
		if kind != tc.kind || ok != tc.ok {
			t.Errorf("DetectMediaKind(%q) = (%q, %t), want (%q, %t)", tc.name, kind, ok, tc.kind, tc.ok)
		}
		if got := StripMediaExtension(tc.name); got != tc.strip {
			t.Errorf("StripMediaExtension(%q) = %q, want %q", tc.name, got, tc.strip)
		}
	}
}

func TestInspectImageEligibility(t *testing.T) {
	dir := t.TempDir()

	// Normal JPEG
	normalJPG := filepath.Join(dir, "normal.jpg")
	f, err := os.Create(normalJPG)
	if err != nil {
		t.Fatal(err)
	}
	if err := jpeg.Encode(f, makeTestImage(800, 600, color.RGBA{R: 255, G: 0, B: 0, A: 255}), &jpeg.Options{Quality: 85}); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	meta, err := InspectImage(normalJPG)
	if err != nil {
		t.Fatal(err)
	}
	if meta.Format != "jpeg" || meta.Width != 800 || meta.Height != 600 || meta.NeedsConvert || meta.ConvertUnsupported {
		t.Fatalf("unexpected normal jpg meta: %+v", meta)
	}

	// EXIF Orientation 6 swaps width/height.
	rotJPG := filepath.Join(dir, "rot.jpg")
	writeJPEGWithOrientation(t, rotJPG, 400, 200, 6)
	meta, err = InspectImage(rotJPG)
	if err != nil {
		t.Fatal(err)
	}
	if meta.Orientation != 6 || meta.Width != 200 || meta.Height != 400 {
		t.Fatalf("expected orientation 6 -> 200x400, got %+v", meta)
	}

	// Non-JPEG/PNG format (GIF, BMP) needs convert.
	gifPath := filepath.Join(dir, "sample.gif")
	gf, err := os.Create(gifPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := gif.Encode(gf, makeTestImage(64, 64, color.RGBA{G: 255, A: 255}), nil); err != nil {
		t.Fatal(err)
	}
	_ = gf.Close()
	meta, err = InspectImage(gifPath)
	if err != nil {
		t.Fatal(err)
	}
	if !meta.NeedsConvert || meta.ConvertUnsupported {
		t.Fatalf("expected gif NeedsConvert=true, ConvertUnsupported=false, got %+v", meta)
	}

	bmpPath := filepath.Join(dir, "sample.bmp")
	bf, err := os.Create(bmpPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := bmp.Encode(bf, makeTestImage(100, 80, color.RGBA{B: 255, A: 255})); err != nil {
		t.Fatal(err)
	}
	_ = bf.Close()
	meta, err = InspectImage(bmpPath)
	if err != nil {
		t.Fatal(err)
	}
	if !meta.NeedsConvert || meta.ConvertUnsupported || meta.Format != "bmp" {
		t.Fatalf("unexpected bmp meta: %+v", meta)
	}

	// Extreme aspect ratio (>20:1) is unsupported for photo conversion.
	longPNG := filepath.Join(dir, "long.png")
	lf, err := os.Create(longPNG)
	if err != nil {
		t.Fatal(err)
	}
	if err := png.Encode(lf, makeTestImage(100, 2500, color.NRGBA{R: 50, G: 50, B: 50, A: 255})); err != nil {
		t.Fatal(err)
	}
	_ = lf.Close()
	meta, err = InspectImage(longPNG)
	if err != nil {
		t.Fatal(err)
	}
	if !meta.NeedsConvert || !meta.ConvertUnsupported {
		t.Fatalf("expected extreme ratio ConvertUnsupported=true, got %+v", meta)
	}

	// Width + height > 10000 needs convert (proportional resize).
	widePNG := filepath.Join(dir, "wide.png")
	wf, err := os.Create(widePNG)
	if err != nil {
		t.Fatal(err)
	}
	if err := png.Encode(wf, makeTestImage(6000, 4500, color.NRGBA{R: 100, G: 150, B: 200, A: 255})); err != nil {
		t.Fatal(err)
	}
	_ = wf.Close()
	meta, err = InspectImage(widePNG)
	if err != nil {
		t.Fatal(err)
	}
	if !meta.NeedsConvert || meta.ConvertUnsupported {
		t.Fatalf("expected wide PNG NeedsConvert=true, ConvertUnsupported=false, got %+v", meta)
	}
}

func TestConvertForTelegramPhotoAndThumbnail(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "big.png")
	// Use semi-transparent pixels to confirm white-background flattening works.
	img := makeTestImage(3200, 2400, color.NRGBA{R: 100, G: 160, B: 220, A: 180})
	f, err := os.Create(src)
	if err != nil {
		t.Fatal(err)
	}
	if err := png.Encode(f, img); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()

	meta, err := InspectImage(src)
	if err != nil {
		t.Fatal(err)
	}
	tmpPath, outSize, outW, outH, err := ConvertForTelegramPhoto(context.Background(), src, meta)
	if err != nil {
		t.Fatalf("ConvertForTelegramPhoto: %v", err)
	}
	defer os.Remove(tmpPath)

	if outSize <= 0 || outSize > TelegramPhotoMaxBytes {
		t.Fatalf("converted size = %d out of bounds", outSize)
	}
	if max(outW, outH) > TelegramPhotoTargetMaxEdge || outW+outH > TelegramPhotoMaxDimSum {
		t.Fatalf("converted dims = %dx%d exceed target", outW, outH)
	}
	cf, err := os.Open(tmpPath)
	if err != nil {
		t.Fatal(err)
	}
	defer cf.Close()
	cfg, fmtName, err := image.DecodeConfig(cf)
	if err != nil || fmtName != "jpeg" || cfg.Width != outW || cfg.Height != outH {
		t.Fatalf("unexpected converted file: fmt=%q %dx%d err=%v", fmtName, cfg.Width, cfg.Height, err)
	}

	thumb, err := GenerateThumbnailDataURL(context.Background(), src, 72)
	if err != nil {
		t.Fatalf("GenerateThumbnailDataURL: %v", err)
	}
	if !strings.HasPrefix(thumb, "data:image/jpeg;base64,") {
		t.Fatalf("unexpected thumbnail prefix: %.40s", thumb)
	}
}

func TestApplyOrientation(t *testing.T) {
	// 2x1 image: left red, right blue.
	src := image.NewNRGBA(image.Rect(0, 0, 2, 1))
	red := color.NRGBA{R: 255, A: 255}
	blue := color.NRGBA{B: 255, A: 255}
	src.SetNRGBA(0, 0, red)
	src.SetNRGBA(1, 0, blue)

	// Rotate 90 CW (orientation 6) -> 1x2, top red, bottom blue.
	rot := ApplyOrientation(src, 6)
	if rot.Bounds().Dx() != 1 || rot.Bounds().Dy() != 2 {
		t.Fatalf("orient 6 bounds = %v, want 1x2", rot.Bounds())
	}
	r0, _, b0, _ := rot.At(0, 0).RGBA()
	r1, _, b1, _ := rot.At(0, 1).RGBA()
	if r0 == 0 || b0 != 0 || r1 != 0 || b1 == 0 {
		t.Fatalf("orient 6 colors wrong: top=(%d,%d) bottom=(%d,%d)", r0, b0, r1, b1)
	}
}

func TestInspectImageOver10MB(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "huge.jpg")
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, makeTestImage(100, 100, color.RGBA{R: 10, G: 20, B: 30, A: 255}), &jpeg.Options{Quality: 90}); err != nil {
		t.Fatal(err)
	}
	// Pad trailing bytes past 10 MB to test size check quickly without encoding noise.
	padded := append(buf.Bytes(), make([]byte, TelegramPhotoMaxBytes+1024)...)
	if err := os.WriteFile(path, padded, 0o600); err != nil {
		t.Fatal(err)
	}
	meta, err := InspectImage(path)
	if err != nil {
		t.Fatal(err)
	}
	if !meta.NeedsConvert || meta.ConvertUnsupported || !strings.Contains(meta.PhotoIssue, "10 MB") {
		t.Fatalf("unexpected >10MB meta: %+v", meta)
	}
}

func makeMinimalTIFFOrientation(orient uint16) []byte {
	tiff := make([]byte, 8+2+12+4)
	copy(tiff[0:2], "II")
	binary.LittleEndian.PutUint16(tiff[2:4], 0x002A)
	binary.LittleEndian.PutUint32(tiff[4:8], 8)
	binary.LittleEndian.PutUint16(tiff[8:10], 1)
	binary.LittleEndian.PutUint16(tiff[10:12], exifTagOrientation)
	binary.LittleEndian.PutUint16(tiff[12:14], 3) // SHORT
	binary.LittleEndian.PutUint32(tiff[14:18], 1)
	binary.LittleEndian.PutUint16(tiff[18:20], orient)
	return tiff
}

func TestReadOrientationSeekLargeContainers(t *testing.T) {
	const padSize = 320 << 10 // > old 256 KiB read cap

	// 1. WebP with >300 KiB VP8 chunk before EXIF (orientation 6).
	var webpBuf bytes.Buffer
	webpBuf.WriteString("RIFF")
	webpBuf.Write([]byte{0, 0, 0, 0}) // placeholder size
	webpBuf.WriteString("WEBP")
	webpBuf.WriteString("VP8 ")
	var sz [4]byte
	binary.LittleEndian.PutUint32(sz[:], padSize)
	webpBuf.Write(sz[:])
	webpBuf.Write(make([]byte, padSize))
	exifPayload := append([]byte("Exif\x00\x00"), makeMinimalTIFFOrientation(6)...)
	webpBuf.WriteString("EXIF")
	binary.LittleEndian.PutUint32(sz[:], uint32(len(exifPayload)))
	webpBuf.Write(sz[:])
	webpBuf.Write(exifPayload)
	if len(exifPayload)%2 == 1 {
		webpBuf.WriteByte(0)
	}
	wb := webpBuf.Bytes()
	binary.LittleEndian.PutUint32(wb[4:8], uint32(len(wb)-8))
	if got := ReadOrientation(bytes.NewReader(wb)); got != 6 {
		t.Errorf("WebP seek orientation = %d, want 6", got)
	}

	// 2. PNG with >300 KiB IDAT before eXIf (orientation 8).
	var pngBuf bytes.Buffer
	pngBuf.WriteString("\x89PNG\r\n\x1a\n")
	writePNGChunk := func(typ string, payload []byte) {
		var l [4]byte
		binary.BigEndian.PutUint32(l[:], uint32(len(payload)))
		pngBuf.Write(l[:])
		pngBuf.WriteString(typ)
		pngBuf.Write(payload)
		pngBuf.Write([]byte{0, 0, 0, 0}) // dummy CRC
	}
	writePNGChunk("IDAT", make([]byte, padSize))
	writePNGChunk("eXIf", makeMinimalTIFFOrientation(8))
	writePNGChunk("IEND", nil)
	if got := ReadOrientation(bytes.NewReader(pngBuf.Bytes())); got != 8 {
		t.Errorf("PNG seek orientation = %d, want 8", got)
	}

	// 3. JPEG with big APP2 chunks + standalone RST0/TEM markers before APP1 (orientation 3).
	var jpgBuf bytes.Buffer
	jpgBuf.Write([]byte{0xFF, 0xD8})
	for i := 0; i < 6; i++ {
		jpgBuf.Write([]byte{0xFF, 0xE2})
		var sl [2]byte
		binary.BigEndian.PutUint16(sl[:], 60002)
		jpgBuf.Write(sl[:])
		jpgBuf.Write(make([]byte, 60000))
	}
	jpgBuf.Write([]byte{0xFF, 0x01, 0xFF, 0xD0})
	app1Payload := append([]byte("Exif\x00\x00"), makeMinimalTIFFOrientation(3)...)
	jpgBuf.Write([]byte{0xFF, 0xE1})
	var sl [2]byte
	binary.BigEndian.PutUint16(sl[:], uint16(len(app1Payload)+2))
	jpgBuf.Write(sl[:])
	jpgBuf.Write(app1Payload)
	jpgBuf.Write([]byte{0xFF, 0xDA, 0x00, 0x02})
	if got := ReadOrientation(bytes.NewReader(jpgBuf.Bytes())); got != 3 {
		t.Errorf("JPEG seek orientation = %d, want 3", got)
	}
	if got := ReadOrientationBytes([]byte{0xFF, 0xD8, 0xFF, 0x01, 0xFF, 0xD0, 0xFF, 0xE1, sl[0], sl[1]}); got != 1 {
		t.Errorf("truncated ReadOrientationBytes = %d, want 1", got)
	}
}

func TestFitDimensionsRespectsAspectRatioCap(t *testing.T) {
	nw, nh := fitDimensions(4099, 205, 2048, TelegramPhotoMaxDimSum)
	ratio := float64(max(nw, nh)) / float64(min(nw, nh))
	if ratio > TelegramPhotoMaxAspectRatio {
		t.Fatalf("fitDimensions(4099, 205, 2048, 10000) = %dx%d (ratio %.4f > %.1f)", nw, nh, ratio, TelegramPhotoMaxAspectRatio)
	}
}

func TestLooksLikeHEIFExcludesAVIF(t *testing.T) {
	avif := make([]byte, 24)
	copy(avif[4:8], "ftyp")
	copy(avif[8:12], "avif")
	copy(avif[16:20], "mif1")
	if looksLikeHEIF(avif) {
		t.Fatal("AVIF with compatible brand mif1 must not be detected as HEIC")
	}
	avis := append([]byte(nil), avif...)
	copy(avis[8:12], "avis")
	if looksLikeHEIF(avis) {
		t.Fatal("AVIS must not be detected as HEIC")
	}
	heic := make([]byte, 20)
	copy(heic[4:8], "ftyp")
	copy(heic[8:12], "heic")
	if !looksLikeHEIF(heic) {
		t.Fatal("valid HEIC ftyp should be detected as HEIC")
	}
}

func TestGenerateThumbnailRejectsHugeDimensions(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "bomb.png")
	var buf bytes.Buffer
	buf.WriteString("\x89PNG\r\n\x1a\n")
	var ihdr [13]byte
	binary.BigEndian.PutUint32(ihdr[0:4], 20000)
	binary.BigEndian.PutUint32(ihdr[4:8], 20000) // 400M pixels > 100M guard
	ihdr[8] = 8
	ihdr[9] = 6
	var l [4]byte
	binary.BigEndian.PutUint32(l[:], 13)
	buf.Write(l[:])
	buf.WriteString("IHDR")
	buf.Write(ihdr[:])
	buf.Write([]byte{0, 0, 0, 0})
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := GenerateThumbnailDataURL(context.Background(), path, 72); err == nil {
		t.Fatal("expected huge-dimension PNG thumbnail to be rejected")
	}
}

func TestAuditMediaRegressions(t *testing.T) {
	t.Run("animated webp rejected from photo conversion", func(t *testing.T) {
		webp := filepath.Join(t.TempDir(), "anim.webp")
		var hdr bytes.Buffer
		hdr.WriteString("RIFF")
		hdr.Write([]byte{26, 0, 0, 0})
		hdr.WriteString("WEBP")
		hdr.WriteString("VP8X")
		hdr.Write([]byte{10, 0, 0, 0})
		hdr.WriteByte(0x02) // animation bit
		hdr.Write([]byte{0, 0, 0})
		hdr.Write([]byte{99, 0, 0}) // width - 1 = 99 -> 100
		hdr.Write([]byte{99, 0, 0}) // height - 1 = 99 -> 100
		if err := os.WriteFile(webp, hdr.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
		meta, err := InspectImage(webp)
		if err != nil {
			t.Fatalf("InspectImage(anim.webp) error = %v", err)
		}
		if !meta.NeedsConvert || !meta.ConvertUnsupported {
			t.Fatalf("expected animated webp unsupported, got %+v", meta)
		}
		if _, err := GenerateThumbnailDataURL(context.Background(), webp, 72); err == nil {
			t.Fatal("expected thumbnail error for animated webp")
		}
	})

	t.Run("tiff exif orientation read from end IFD", func(t *testing.T) {
		tiff := filepath.Join(t.TempDir(), "rot.tiff")
		var buf bytes.Buffer
		buf.WriteString("II")
		var u16 [2]byte
		var u32 [4]byte
		binary.LittleEndian.PutUint16(u16[:], 0x002A)
		buf.Write(u16[:])
		ifdOffset := uint32(1024)
		binary.LittleEndian.PutUint32(u32[:], ifdOffset)
		buf.Write(u32[:])
		buf.Write(make([]byte, int(ifdOffset)-8))
		binary.LittleEndian.PutUint16(u16[:], 1)
		buf.Write(u16[:])
		entry := make([]byte, 12)
		binary.LittleEndian.PutUint16(entry[0:2], exifTagOrientation)
		binary.LittleEndian.PutUint16(entry[2:4], 3) // SHORT
		binary.LittleEndian.PutUint32(entry[4:8], 1)
		binary.LittleEndian.PutUint16(entry[8:10], 6)
		buf.Write(entry)
		buf.Write([]byte{0, 0, 0, 0})
		if err := os.WriteFile(tiff, buf.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
		f, err := os.Open(tiff)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if got := ReadOrientation(f); got != 6 {
			t.Fatalf("ReadOrientation(tiff) = %d, want 6", got)
		}
	})

	t.Run("mismatched valid jpeg does not require reencode", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "real_jpg.png")
		f, err := os.Create(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := jpeg.Encode(f, makeTestImage(100, 80, color.RGBA{R: 10, G: 20, B: 30, A: 255}), &jpeg.Options{Quality: 90}); err != nil {
			t.Fatal(err)
		}
		_ = f.Close()
		meta, err := InspectImage(path)
		if err != nil {
			t.Fatal(err)
		}
		if meta.NeedsConvert {
			t.Fatalf("valid JPEG with .png extension should not need re-encoding: %+v", meta)
		}
		if got := ConvertedPhotoName(".heic"); got != "photo.jpg" {
			t.Fatalf("ConvertedPhotoName(.heic) = %q, want photo.jpg", got)
		}
	})

	t.Run("animated gif detected and subrect canvas preserved", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "anim.gif")
		pal := color.Palette{color.White, color.Black}
		f1 := image.NewPaletted(image.Rect(10, 10, 50, 50), pal)
		f2 := image.NewPaletted(image.Rect(10, 10, 50, 50), pal)
		g := &gif.GIF{
			Image:     []*image.Paletted{f1, f2},
			Delay:     []int{10, 10},
			Config:    image.Config{ColorModel: pal, Width: 100, Height: 80},
			LoopCount: 0,
		}
		var buf bytes.Buffer
		if err := gif.EncodeAll(&buf, g); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
		meta, err := InspectImage(path)
		if err != nil {
			t.Fatal(err)
		}
		if !meta.NeedsConvert || !strings.Contains(meta.PhotoIssue, "首帧") {
			t.Fatalf("expected animated gif warning, got %+v", meta)
		}
		tmpPath, _, outW, outH, err := ConvertForTelegramPhoto(context.Background(), path, meta)
		if err != nil {
			t.Fatal(err)
		}
		defer os.Remove(tmpPath)
		if outW != 100 || outH != 80 {
			t.Fatalf("got %dx%d, want full logical canvas 100x80", outW, outH)
		}
	})
}
