//go:build darwin

package media

import (
	"context"
	"image/color"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestDarwinHEICWithSips(t *testing.T) {
	if _, err := os.Stat(sipsBinary); err != nil {
		t.Skip("sips unavailable")
	}
	dir := t.TempDir()
	pngPath := filepath.Join(dir, "src.png")
	heicPath := filepath.Join(dir, "sample.heic")
	f, err := os.Create(pngPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := png.Encode(f, makeTestImage(240, 160, color.NRGBA{R: 40, G: 180, B: 90, A: 255})); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()

	if out, err := exec.Command(sipsBinary, "-s", "format", "heic", pngPath, "--out", heicPath).CombinedOutput(); err != nil {
		t.Skipf("sips cannot encode heic in this environment: %v (%s)", err, string(out))
	}

	meta, err := InspectImage(heicPath)
	if err != nil {
		t.Fatalf("InspectImage(heic): %v", err)
	}
	if meta.Format != "heic" || meta.Width != 240 || meta.Height != 160 || !meta.NeedsConvert || meta.ConvertUnsupported {
		t.Fatalf("unexpected HEIC metadata: %+v", meta)
	}

	tmpPath, size, outW, outH, err := ConvertForTelegramPhoto(context.Background(), heicPath, meta)
	if err != nil {
		t.Fatalf("ConvertForTelegramPhoto(heic): %v", err)
	}
	defer os.Remove(tmpPath)
	if size <= 0 || outW != 240 || outH != 160 {
		t.Fatalf("unexpected converted HEIC: size=%d %dx%d", size, outW, outH)
	}

	thumb, err := GenerateThumbnailDataURL(context.Background(), heicPath, 64)
	if err != nil {
		t.Fatalf("GenerateThumbnailDataURL(heic): %v", err)
	}
	if !strings.HasPrefix(thumb, "data:image/jpeg;base64,") {
		t.Fatalf("unexpected HEIC thumbnail: %.40s", thumb)
	}
}
