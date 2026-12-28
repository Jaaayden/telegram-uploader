//go:build darwin

package media

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/jpeg"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	sipsBinary     = "/usr/bin/sips"
	srgbICCProfile = "/System/Library/ColorSync/Profiles/sRGB Profile.icc"
)

func safeSipsPath(path string) string {
	if strings.HasPrefix(path, "-") {
		if abs, err := filepath.Abs(path); err == nil {
			return abs
		}
		return "./" + path
	}
	return path
}

func probeHEIC(path string) (width, height, orientation int, err error) {
	if _, statErr := os.Stat(sipsBinary); statErr != nil {
		return 0, 0, 1, ErrHEICUnsupported
	}
	if f, openErr := os.Open(path); openErr == nil {
		w, h, orient, ok := parseHEIFMeta(f)
		_ = f.Close()
		if ok && w > 0 && h > 0 {
			return w, h, orient, nil
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, sipsBinary, "-g", "pixelWidth", "-g", "pixelHeight", safeSipsPath(path))
	out, runErr := cmd.Output()
	if runErr != nil {
		return 0, 0, 1, fmt.Errorf("sips 读取 HEIC 属性失败：%w", runErr)
	}
	orientation = 1
	for _, line := range strings.Split(string(out), "\n") {
		key, val, ok := strings.Cut(strings.TrimSpace(line), ":")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		val = strings.TrimSpace(val)
		switch key {
		case "pixelWidth":
			if n, convErr := strconv.Atoi(val); convErr == nil {
				width = n
			}
		case "pixelHeight":
			if n, convErr := strconv.Atoi(val); convErr == nil {
				height = n
			}
		}
	}
	if width <= 0 || height <= 0 {
		return 0, 0, orientation, fmt.Errorf("sips 未返回有效的 HEIC 尺寸")
	}
	return width, height, orientation, nil
}

func sipsConvertArgs(inPath, outPath, quality string, maxDim int) []string {
	args := []string{"-s", "format", "jpeg", "-s", "formatOptions", quality}
	if maxDim > 0 {
		args = append(args, "-Z", strconv.Itoa(maxDim))
	}
	if _, err := os.Stat(srgbICCProfile); err == nil {
		args = append(args, "--matchTo", srgbICCProfile)
	}
	args = append(args, safeSipsPath(inPath), "--out", outPath)
	return args
}

func decodeHEIC(ctx context.Context, path string) (image.Image, int, error) {
	if _, statErr := os.Stat(sipsBinary); statErr != nil {
		return nil, 1, ErrHEICUnsupported
	}
	tmp, err := os.CreateTemp("", "tu-heic-*.jpg")
	if err != nil {
		return nil, 1, err
	}
	tmpPath := tmp.Name()
	_ = tmp.Close()
	defer os.Remove(tmpPath)

	args := sipsConvertArgs(path, tmpPath, "94", 0)
	cmd := exec.CommandContext(ctx, sipsBinary, args...)
	if out, runErr := cmd.CombinedOutput(); runErr != nil {
		// Retry without --matchTo in case a specific image lacks a convertible profile.
		fallback := []string{"-s", "format", "jpeg", "-s", "formatOptions", "94", safeSipsPath(path), "--out", tmpPath}
		if ctx.Err() != nil {
			return nil, 1, ctx.Err()
		}
		if out2, runErr2 := exec.CommandContext(ctx, sipsBinary, fallback...).CombinedOutput(); runErr2 != nil {
			return nil, 1, fmt.Errorf("sips 转换 HEIC 失败：%w (%s)", runErr, strings.TrimSpace(string(out)+" "+string(out2)))
		}
	}
	f, err := os.Open(tmpPath)
	if err != nil {
		return nil, 1, err
	}
	defer f.Close()
	cfg, _, cfgErr := image.DecodeConfig(f)
	if cfgErr != nil {
		return nil, 1, fmt.Errorf("%w：%v", ErrInvalidImage, cfgErr)
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || int64(cfg.Width)*int64(cfg.Height) > maxDecodedPixels {
		return nil, 1, fmt.Errorf("%w：图片分辨率过高或尺寸无效（%dx%d）", ErrInvalidImage, cfg.Width, cfg.Height)
	}
	if _, seekErr := f.Seek(0, io.SeekStart); seekErr != nil {
		return nil, 1, seekErr
	}
	orient := ReadOrientation(f)
	img, _, err := image.Decode(f)
	if err != nil {
		return nil, 1, err
	}
	return img, orient, nil
}

func thumbnailHEIC(ctx context.Context, path string, maxDim int) ([]byte, error) {
	if _, statErr := os.Stat(sipsBinary); statErr != nil {
		return nil, ErrHEICUnsupported
	}
	if f, openErr := os.Open(path); openErr == nil {
		w, h, _, ok := parseHEIFMeta(f)
		_ = f.Close()
		if ok && int64(w)*int64(h) > maxDecodedPixels {
			return nil, fmt.Errorf("%w：图片分辨率过高（%dx%d）", ErrInvalidImage, w, h)
		}
	}
	tmp, err := os.CreateTemp("", "tu-heic-thumb-*.jpg")
	if err != nil {
		return nil, err
	}
	tmpPath := tmp.Name()
	_ = tmp.Close()
	defer os.Remove(tmpPath)

	args := sipsConvertArgs(path, tmpPath, "75", maxDim)
	cmd := exec.CommandContext(ctx, sipsBinary, args...)
	if out, runErr := cmd.CombinedOutput(); runErr != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		fallback := []string{"-s", "format", "jpeg", "-s", "formatOptions", "75", "-Z", strconv.Itoa(maxDim), safeSipsPath(path), "--out", tmpPath}
		if out2, runErr2 := exec.CommandContext(ctx, sipsBinary, fallback...).CombinedOutput(); runErr2 != nil {
			return nil, fmt.Errorf("sips 生成 HEIC 缩略图失败：%w (%s)", runErr, strings.TrimSpace(string(out)+" "+string(out2)))
		}
	}
	f, err := os.Open(tmpPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	orient := ReadOrientation(f)
	img, _, err := image.Decode(f)
	if err != nil {
		return nil, err
	}
	// Re-encode through Go to strip heavy EXIF/MakerNote/ICC metadata from
	// sips output while keeping the thumbnail upright.
	b := img.Bounds()
	tw, th := fitDimensions(b.Dx(), b.Dy(), maxDim, maxDim*2)
	scaled := scaleToOpaqueRGBA(img, tw, th, false)
	oriented := ApplyOrientation(scaled, orient)
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, oriented, &jpeg.Options{Quality: 72}); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
