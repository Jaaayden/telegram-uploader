package media

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/color"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"

	_ "golang.org/x/image/bmp"
	"golang.org/x/image/draw"
	_ "golang.org/x/image/tiff"
	_ "golang.org/x/image/webp"

	"github.com/Jaaayden/telegram-uploader/internal/model"
)

// ErrInvalidImage is returned when an image cannot be decoded or is empty.
var ErrInvalidImage = errors.New("图片文件损坏或格式不受支持")

// ErrHEICUnsupported is returned on platforms or machines lacking a HEIF/HEVC
// decoder.
var ErrHEICUnsupported = errors.New("当前系统缺少 HEIF/HEVC 解码支持")

const maxDecodedPixels = 100_000_000 // ~400 MB RGBA guard against corrupt headers

// InspectImage opens path and returns its Telegram photo eligibility metadata.
func InspectImage(path string) (model.ImageMetadata, error) {
	file, err := os.Open(path)
	if err != nil {
		return model.ImageMetadata{}, fmt.Errorf("无法读取图片文件：%w", err)
	}
	defer file.Close()
	return InspectImageFile(file, path)
}

// InspectImageFile inspects an already-open regular image file and rewinds it
// to offset 0 before returning.
func InspectImageFile(file *os.File, path string) (meta model.ImageMetadata, retErr error) {
	if file == nil {
		return meta, errors.New("无法读取图片文件：文件句柄为空")
	}
	info, err := file.Stat()
	if err != nil {
		return meta, fmt.Errorf("无法读取图片文件：%w", err)
	}
	if !info.Mode().IsRegular() {
		return meta, errors.New("无法读取图片文件：路径不是普通文件")
	}
	if info.Size() <= 0 {
		return meta, fmt.Errorf("%w：文件为空", ErrInvalidImage)
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return meta, fmt.Errorf("无法读取图片文件：定位文件开头失败：%w", err)
	}
	defer func() {
		if _, err := file.Seek(0, io.SeekStart); retErr == nil && err != nil {
			retErr = fmt.Errorf("无法读取图片文件：重置文件位置失败：%w", err)
		}
	}()

	header := make([]byte, 32)
	n, _ := io.ReadFull(file, header)
	header = header[:n]
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return meta, fmt.Errorf("无法读取图片文件：重置文件位置失败：%w", err)
	}

	if looksLikeHEIF(header) {
		return inspectHEIC(path)
	}

	cfg, format, err := image.DecodeConfig(file)
	if err != nil {
		if IsHEICExtension(filepath.Ext(path)) {
			return inspectHEIC(path)
		}
		return meta, fmt.Errorf("%w：%v", ErrInvalidImage, err)
	}
	if cfg.Width <= 0 || cfg.Height <= 0 {
		return meta, fmt.Errorf("%w：图片尺寸无效", ErrInvalidImage)
	}
	if int64(cfg.Width)*int64(cfg.Height) > maxDecodedPixels {
		return meta, fmt.Errorf("%w：图片分辨率过高（%dx%d）", ErrInvalidImage, cfg.Width, cfg.Height)
	}

	formatLower := strings.ToLower(format)
	if formatLower == "webp" && isAnimatedWebP(header) {
		meta = model.ImageMetadata{
			Width:              cfg.Width,
			Height:             cfg.Height,
			Format:             "webp",
			MIME:               "image/webp",
			Orientation:        1,
			NeedsConvert:       true,
			ConvertUnsupported: true,
			PhotoIssue:         "动图 WebP 无法转为静态相册图（可改以原图文件发送）",
		}
		return meta, nil
	}

	orient := ReadOrientation(file)
	w, h := OrientedDimensions(cfg.Width, cfg.Height, orient)

	meta = model.ImageMetadata{
		Width:       w,
		Height:      h,
		Format:      formatLower,
		MIME:        ImageMIME(format),
		Orientation: orient,
	}
	animatedGIF := formatLower == "gif" && isAnimatedGIF(file)
	evaluateTelegramPhotoEligibility(&meta, info.Size(), filepath.Ext(path), animatedGIF)
	return meta, nil
}

func inspectHEIC(path string) (model.ImageMetadata, error) {
	meta := model.ImageMetadata{
		Format:       "heic",
		MIME:         "image/heic",
		Orientation:  1,
		NeedsConvert: true,
	}
	w, h, orient, err := probeHEIC(path)
	if err != nil {
		if errors.Is(err, ErrHEICUnsupported) {
			meta.ConvertUnsupported = true
			meta.PhotoIssue = "当前系统缺少 HEIF/HEVC 解码扩展，无法转成相册图（可改以原图文件发送）"
			return meta, nil
		}
		return model.ImageMetadata{}, fmt.Errorf("%w：%v", ErrInvalidImage, err)
	}
	if w <= 0 || h <= 0 {
		meta.ConvertUnsupported = true
		meta.PhotoIssue = "无法读取 HEIC 图片尺寸（可改以原图文件发送）"
		return meta, nil
	}
	ow, oh := OrientedDimensions(w, h, orient)
	meta.Width = ow
	meta.Height = oh
	meta.Orientation = orient
	if int64(ow)*int64(oh) > maxDecodedPixels {
		meta.ConvertUnsupported = true
		meta.PhotoIssue = "图片分辨率过高，无法转为相册图（可改以原图文件发送）"
		return meta, nil
	}
	minDim := min(ow, oh)
	maxDim := max(ow, oh)
	if minDim > 0 && float64(maxDim)/float64(minDim) > TelegramPhotoMaxAspectRatio {
		meta.ConvertUnsupported = true
		meta.PhotoIssue = "长宽比超过 20:1（超长图），无法作为相册图发送"
		return meta, nil
	}
	meta.PhotoIssue = "HEIC 格式需转为 JPG 才能作为相册图发送"
	return meta, nil
}

func looksLikeHEIF(header []byte) bool {
	if len(header) < 12 || string(header[4:8]) != "ftyp" {
		return false
	}
	boxSize := int(binary.BigEndian.Uint32(header[0:4]))
	limit := len(header)
	if boxSize >= 12 && boxSize < limit {
		limit = boxSize
	}
	isHEIFBrand := func(b string) bool {
		switch b {
		case "heic", "heix", "hevc", "hevx", "heim", "heis", "hevm", "hevs", "mif1", "msf1":
			return true
		default:
			return false
		}
	}
	major := strings.ToLower(string(header[8:12]))
	if major == "avif" || major == "avis" {
		return false
	}
	matched := isHEIFBrand(major)
	for i := 16; i+4 <= limit; i += 4 {
		cb := strings.ToLower(string(header[i : i+4]))
		if cb == "avif" || cb == "avis" {
			return false
		}
		if isHEIFBrand(cb) {
			matched = true
		}
	}
	return matched
}

// isAnimatedWebP reports whether header belongs to a VP8X WebP with the
// animation bit (bit 1 of the flags byte at offset 20) set.
func isAnimatedWebP(header []byte) bool {
	if len(header) < 21 {
		return false
	}
	return string(header[0:4]) == "RIFF" &&
		string(header[8:12]) == "WEBP" &&
		string(header[12:16]) == "VP8X" &&
		header[20]&0x02 != 0
}

// isAnimatedGIF streams a GIF container's block headers and reports true as
// soon as a second image descriptor (0x2C) is encountered. It always rewinds r
// to offset 0 before returning.
func isAnimatedGIF(r io.ReadSeeker) bool {
	if r == nil {
		return false
	}
	defer func() { _, _ = r.Seek(0, io.SeekStart) }()
	if _, err := r.Seek(0, io.SeekStart); err != nil {
		return false
	}
	var hdr [13]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return false
	}
	if !bytes.HasPrefix(hdr[:6], []byte("GIF87a")) && !bytes.HasPrefix(hdr[:6], []byte("GIF89a")) {
		return false
	}
	packed := hdr[10]
	if packed&0x80 != 0 {
		gctSize := int64(3) << (int(packed&0x07) + 1)
		if _, err := r.Seek(gctSize, io.SeekCurrent); err != nil {
			return false
		}
	}
	skipSubBlocks := func() bool {
		var sz [1]byte
		for i := 0; i < 65536; i++ {
			if _, err := io.ReadFull(r, sz[:]); err != nil {
				return false
			}
			if sz[0] == 0 {
				return true
			}
			if _, err := r.Seek(int64(sz[0]), io.SeekCurrent); err != nil {
				return false
			}
		}
		return false
	}
	frames := 0
	var b [10]byte
	for i := 0; i < 65536; i++ {
		if _, err := io.ReadFull(r, b[:1]); err != nil {
			return false
		}
		switch b[0] {
		case 0x3B: // trailer
			return false
		case 0x21: // extension
			if _, err := io.ReadFull(r, b[:1]); err != nil {
				return false
			}
			if !skipSubBlocks() {
				return false
			}
		case 0x2C: // image descriptor
			frames++
			if frames >= 2 {
				return true
			}
			if _, err := io.ReadFull(r, b[:9]); err != nil {
				return false
			}
			lctPacked := b[8]
			if lctPacked&0x80 != 0 {
				lctSize := int64(3) << (int(lctPacked&0x07) + 1)
				if _, err := r.Seek(lctSize, io.SeekCurrent); err != nil {
					return false
				}
			}
			// LZW minimum code size byte + image data sub-blocks.
			if _, err := io.ReadFull(r, b[:1]); err != nil {
				return false
			}
			if !skipSubBlocks() {
				return false
			}
		default:
			return false
		}
	}
	return false
}

func decodeImageWithCanvas(file *os.File, format string, cfg image.Config) (image.Image, error) {
	decoded, _, err := image.Decode(file)
	if err != nil {
		return nil, err
	}
	if strings.ToLower(format) == "gif" && cfg.Width > 0 && cfg.Height > 0 {
		canvasRect := image.Rect(0, 0, cfg.Width, cfg.Height)
		if decoded.Bounds() != canvasRect {
			canvas := image.NewRGBA(canvasRect)
			draw.Draw(canvas, canvasRect, &image.Uniform{C: color.White}, image.Point{}, draw.Src)
			draw.Draw(canvas, decoded.Bounds(), decoded, decoded.Bounds().Min, draw.Over)
			return canvas, nil
		}
	}
	return decoded, nil
}

func evaluateTelegramPhotoEligibility(meta *model.ImageMetadata, fileSize int64, ext string, animatedGIF bool) {
	w, h := meta.Width, meta.Height
	if w <= 0 || h <= 0 {
		meta.NeedsConvert = true
		meta.ConvertUnsupported = true
		meta.PhotoIssue = "图片尺寸无效，无法作为相册图发送"
		return
	}
	minDim := min(w, h)
	maxDim := max(w, h)
	if float64(maxDim)/float64(minDim) > TelegramPhotoMaxAspectRatio {
		meta.NeedsConvert = true
		meta.ConvertUnsupported = true
		meta.PhotoIssue = "长宽比超过 20:1（超长图），无法作为相册图发送"
		return
	}

	var issues []string
	switch meta.Format {
	case "jpeg", "png":
	case "gif":
		if animatedGIF {
			issues = append(issues, "动图 GIF 转为相册图仅保留首帧（可改以原图文件发送保留动画）")
		} else {
			issues = append(issues, "GIF 格式需转为 JPG 才能作为相册图发送")
		}
	default:
		issues = append(issues, fmt.Sprintf("%s 格式需转为 JPG 才能作为相册图发送", formatDisplayName(meta.Format)))
	}
	if meta.Format == "png" && meta.Orientation > 1 {
		issues = append(issues, "包含旋转方向信息，将自动旋正")
	}
	extLower := strings.ToLower(strings.TrimPrefix(ext, "."))
	// A valid JPEG with a mismatched extension (e.g. .png) can be uploaded
	// losslessly simply by normalizing the upload filename to .jpg in runner.go.
	if meta.Format == "png" && extLower != "png" {
		issues = append(issues, "扩展名与实际 PNG 格式不一致，将转为 JPG")
	}
	if fileSize > TelegramPhotoMaxBytes {
		issues = append(issues, "超过 10 MB 相册图上限")
	}
	if w+h > TelegramPhotoMaxDimSum {
		issues = append(issues, fmt.Sprintf("宽高之和超过 %d px", TelegramPhotoMaxDimSum))
	}
	if len(issues) > 0 {
		meta.NeedsConvert = true
		meta.PhotoIssue = strings.Join(issues, "，")
	}
}

// ConvertForTelegramPhoto decodes path, applies EXIF orientation, scales down
// within Telegram's photo constraints, encodes as JPEG <= 9.5 MB, and writes to
// a temporary file owned by the caller (caller must os.Remove tmpPath).
func ConvertForTelegramPhoto(ctx context.Context, path string, meta model.ImageMetadata) (tmpPath string, outSize int64, outW, outH int, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", 0, 0, 0, err
	}
	if meta.ConvertUnsupported {
		if meta.PhotoIssue != "" {
			return "", 0, 0, 0, errors.New(meta.PhotoIssue)
		}
		return "", 0, 0, 0, errors.New("该图片无法转换为 Telegram 相册图")
	}

	var img image.Image
	orient := 1
	if meta.Format == "heic" {
		img, orient, err = decodeHEIC(ctx, path)
		if err != nil {
			return "", 0, 0, 0, err
		}
	} else {
		file, openErr := os.Open(path)
		if openErr != nil {
			return "", 0, 0, 0, fmt.Errorf("打开图片失败：%w", openErr)
		}
		header := make([]byte, 32)
		n, _ := io.ReadFull(file, header)
		if isAnimatedWebP(header[:n]) {
			_ = file.Close()
			return "", 0, 0, 0, errors.New("动图 WebP 无法转为静态相册图（可改以原图文件发送）")
		}
		if _, seekErr := file.Seek(0, io.SeekStart); seekErr != nil {
			_ = file.Close()
			return "", 0, 0, 0, fmt.Errorf("读取图片失败：%w", seekErr)
		}
		cfg, format, cfgErr := image.DecodeConfig(file)
		if cfgErr != nil {
			_ = file.Close()
			return "", 0, 0, 0, fmt.Errorf("%w：%v", ErrInvalidImage, cfgErr)
		}
		if cfg.Width <= 0 || cfg.Height <= 0 || int64(cfg.Width)*int64(cfg.Height) > maxDecodedPixels {
			_ = file.Close()
			return "", 0, 0, 0, fmt.Errorf("%w：图片分辨率过高或尺寸无效（%dx%d）", ErrInvalidImage, cfg.Width, cfg.Height)
		}
		orient = ReadOrientation(file)
		decoded, decErr := decodeImageWithCanvas(file, format, cfg)
		_ = file.Close()
		if decErr != nil {
			return "", 0, 0, 0, fmt.Errorf("%w：%v", ErrInvalidImage, decErr)
		}
		img = decoded
	}

	if err := ctx.Err(); err != nil {
		return "", 0, 0, 0, err
	}

	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return "", 0, 0, 0, fmt.Errorf("%w：解码后尺寸无效", ErrInvalidImage)
	}
	ow, oh := OrientedDimensions(w, h, orient)
	if float64(max(ow, oh))/float64(min(ow, oh)) > TelegramPhotoMaxAspectRatio {
		return "", 0, 0, 0, errors.New("长宽比超过 20:1（超长图），无法作为相册图发送")
	}

	type attempt struct {
		maxEdge   int
		qualities []int
	}
	attempts := []attempt{
		{maxEdge: TelegramPhotoTargetMaxEdge, qualities: []int{92, 85, 78, 70, 60}},
		{maxEdge: 2048, qualities: []int{82, 72}},
		{maxEdge: 1600, qualities: []int{80, 68}},
	}

	// Scale before rotating: Telegram photo constraints are symmetric in (w, h),
	// and scaling down first avoids allocating a full-resolution rotation copy.
	var encoded []byte
	var finalW, finalH int
	for _, a := range attempts {
		tw, th := fitDimensions(w, h, a.maxEdge, TelegramPhotoMaxDimSum)
		scaled := scaleToOpaqueRGBA(img, tw, th, true)
		oriented := ApplyOrientation(scaled, orient)
		ob := oriented.Bounds()
		finalW, finalH = ob.Dx(), ob.Dy()
		for _, q := range a.qualities {
			if err := ctx.Err(); err != nil {
				return "", 0, 0, 0, err
			}
			var buf bytes.Buffer
			if encErr := jpeg.Encode(&buf, oriented, &jpeg.Options{Quality: q}); encErr != nil {
				return "", 0, 0, 0, fmt.Errorf("编码 JPG 失败：%w", encErr)
			}
			encoded = buf.Bytes()
			if len(encoded) <= telegramPhotoTargetBytes {
				break
			}
		}
		if len(encoded) <= telegramPhotoTargetBytes {
			break
		}
	}
	if len(encoded) == 0 || len(encoded) > TelegramPhotoMaxBytes {
		return "", 0, 0, 0, fmt.Errorf("压缩后仍超过 10 MB 相册图上限（%d 字节）", len(encoded))
	}

	tmp, err := os.CreateTemp("", "tu-photo-*.jpg")
	if err != nil {
		return "", 0, 0, 0, fmt.Errorf("创建临时图片失败：%w", err)
	}
	tmpPath = tmp.Name()
	cleanupTmp := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}
	if err := tmp.Chmod(0o600); err != nil {
		cleanupTmp()
		return "", 0, 0, 0, fmt.Errorf("设置临时图片权限失败：%w", err)
	}
	if _, err := tmp.Write(encoded); err != nil {
		cleanupTmp()
		return "", 0, 0, 0, fmt.Errorf("写入临时图片失败：%w", err)
	}
	if err := tmp.Sync(); err != nil {
		cleanupTmp()
		return "", 0, 0, 0, fmt.Errorf("同步临时图片失败：%w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return "", 0, 0, 0, fmt.Errorf("关闭临时图片失败：%w", err)
	}
	return tmpPath, int64(len(encoded)), finalW, finalH, nil
}

// GenerateThumbnailDataURL produces a tiny JPEG data URL for UI previews.
func GenerateThumbnailDataURL(ctx context.Context, path string, maxDim int) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if maxDim < 24 || maxDim > 256 {
		maxDim = DefaultThumbnailMaxDim
	}

	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	header := make([]byte, 32)
	n, _ := io.ReadFull(file, header)
	header = header[:n]
	_, _ = file.Seek(0, io.SeekStart)

	var thumbBytes []byte
	if looksLikeHEIF(header) {
		_ = file.Close()
		thumbBytes, err = thumbnailHEIC(ctx, path, maxDim)
		if err != nil {
			return "", err
		}
	} else if isAnimatedWebP(header) {
		_ = file.Close()
		return "", ErrInvalidImage
	} else {
		cfg, format, cfgErr := image.DecodeConfig(file)
		if cfgErr != nil {
			_ = file.Close()
			if IsHEICExtension(filepath.Ext(path)) {
				thumbBytes, err = thumbnailHEIC(ctx, path, maxDim)
				if err != nil {
					return "", err
				}
				return "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(thumbBytes), nil
			}
			return "", cfgErr
		}
		if cfg.Width <= 0 || cfg.Height <= 0 || int64(cfg.Width)*int64(cfg.Height) > maxDecodedPixels {
			_ = file.Close()
			return "", fmt.Errorf("%w：图片分辨率过高或尺寸无效（%dx%d）", ErrInvalidImage, cfg.Width, cfg.Height)
		}
		orient := ReadOrientation(file)
		img, decErr := decodeImageWithCanvas(file, format, cfg)
		_ = file.Close()
		if decErr != nil {
			return "", decErr
		}
		b := img.Bounds()
		tw, th := fitDimensions(b.Dx(), b.Dy(), maxDim, maxDim*2)
		scaled := scaleToOpaqueRGBA(img, tw, th, false)
		oriented := ApplyOrientation(scaled, orient)
		var buf bytes.Buffer
		if err := jpeg.Encode(&buf, oriented, &jpeg.Options{Quality: 72}); err != nil {
			return "", err
		}
		thumbBytes = buf.Bytes()
	}
	return "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(thumbBytes), nil
}

func fitDimensions(w, h, maxEdge, maxSum int) (int, int) {
	if w <= 0 || h <= 0 {
		return 1, 1
	}
	scale := 1.0
	if maxEdge > 0 && max(w, h) > maxEdge {
		scale = min(scale, float64(maxEdge)/float64(max(w, h)))
	}
	if maxSum > 0 && w+h > maxSum {
		scale = min(scale, float64(maxSum)/float64(w+h))
	}
	if scale >= 1.0 {
		return w, h
	}
	nw := max(1, int(math.Floor(float64(w)*scale+0.5)))
	nh := max(1, int(math.Floor(float64(h)*scale+0.5)))
	for maxSum > 0 && nw+nh > maxSum && (nw > 1 || nh > 1) {
		if nw >= nh && nw > 1 {
			nw--
		} else if nh > 1 {
			nh--
		}
	}
	if float64(max(w, h))/float64(min(w, h)) <= TelegramPhotoMaxAspectRatio {
		if nw >= nh && float64(nw)/float64(nh) > TelegramPhotoMaxAspectRatio {
			nw = max(1, int(math.Floor(float64(nh)*TelegramPhotoMaxAspectRatio)))
		} else if nh > nw && float64(nh)/float64(nw) > TelegramPhotoMaxAspectRatio {
			nh = max(1, int(math.Floor(float64(nw)*TelegramPhotoMaxAspectRatio)))
		}
	}
	return nw, nh
}

func scaleToOpaqueRGBA(src image.Image, dstW, dstH int, highQuality bool) *image.RGBA {
	dst := image.NewRGBA(image.Rect(0, 0, dstW, dstH))
	draw.Draw(dst, dst.Bounds(), &image.Uniform{C: color.White}, image.Point{}, draw.Src)
	sb := src.Bounds()
	if sb.Dx() == dstW && sb.Dy() == dstH {
		draw.Draw(dst, dst.Bounds(), src, sb.Min, draw.Over)
		return dst
	}
	scaler := draw.BiLinear
	if highQuality {
		scaler = draw.CatmullRom
	}
	scaler.Scale(dst, dst.Bounds(), src, sb, draw.Over, nil)
	return dst
}
