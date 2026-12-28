package media

import (
	"path/filepath"
	"strings"

	"github.com/Jaaayden/telegram-uploader/internal/model"
)

const (
	// TelegramPhotoMaxBytes is Telegram's 10 MB limit for photos sent as
	// InputMediaUploadedPhoto.
	TelegramPhotoMaxBytes = 10_000_000
	// telegramPhotoTargetBytes leaves headroom under 10 MB when re-encoding.
	telegramPhotoTargetBytes = 9_500_000
	// TelegramPhotoMaxDimSum is Telegram's width + height limit for photos.
	TelegramPhotoMaxDimSum = 10000
	// TelegramPhotoMaxAspectRatio is Telegram's max(w,h)/min(w,h) limit.
	TelegramPhotoMaxAspectRatio = 20.0
	// TelegramPhotoTargetMaxEdge is the HD long-edge cap when resizing.
	TelegramPhotoTargetMaxEdge = 2560
	// DefaultThumbnailMaxDim is the square bounding box for UI thumbnails.
	DefaultThumbnailMaxDim = 72
)

// SupportedMediaExtensions lists every extension accepted by the scanner and
// native file pickers.
var SupportedMediaExtensions = []string{
	".mp4",
	".jpg",
	".jpeg",
	".png",
	".webp",
	".gif",
	".bmp",
	".tif",
	".tiff",
	".heic",
	".heif",
}

// SupportedImageExtensions lists accepted image extensions (without videos).
var SupportedImageExtensions = []string{
	".jpg",
	".jpeg",
	".png",
	".webp",
	".gif",
	".bmp",
	".tif",
	".tiff",
	".heic",
	".heif",
}

// DetectMediaKind classifies a filename by extension.
func DetectMediaKind(name string) (model.MediaKind, bool) {
	ext := strings.ToLower(filepath.Ext(name))
	if ext == ".mp4" {
		return model.MediaVideo, true
	}
	if IsImageExtension(ext) {
		return model.MediaImage, true
	}
	return "", false
}

// IsSupportedMedia reports whether name has a supported video or image
// extension.
func IsSupportedMedia(name string) bool {
	_, ok := DetectMediaKind(name)
	return ok
}

// IsImageExtension reports whether ext (with or without a leading dot) is a
// supported image extension.
func IsImageExtension(ext string) bool {
	e := strings.ToLower(strings.TrimPrefix(ext, "."))
	switch e {
	case "jpg", "jpeg", "png", "webp", "gif", "bmp", "tif", "tiff", "heic", "heif":
		return true
	default:
		return false
	}
}

// IsHEICExtension reports whether ext is HEIC/HEIF.
func IsHEICExtension(ext string) bool {
	e := strings.ToLower(strings.TrimPrefix(ext, "."))
	return e == "heic" || e == "heif"
}

// StripMediaExtension removes one trailing supported video or image extension
// from name, preserving everything else.
func StripMediaExtension(name string) string {
	ext := filepath.Ext(name)
	if ext != "" && IsSupportedMedia(name) {
		return strings.TrimSuffix(name, ext)
	}
	return name
}

// ConvertedPhotoName returns the filename to send when normalizing or
// converting an image to JPEG for Telegram photo upload. Dotfile stems such as
// ".heic" fall back to "photo.jpg".
func ConvertedPhotoName(name string) string {
	stem := StripMediaExtension(name)
	if stem == "" {
		return "photo.jpg"
	}
	return stem + ".jpg"
}

// ImageMIME maps an image format or extension to its MIME type.
func ImageMIME(formatOrExt string) string {
	switch strings.ToLower(strings.TrimPrefix(strings.TrimSpace(formatOrExt), ".")) {
	case "jpg", "jpeg":
		return "image/jpeg"
	case "png":
		return "image/png"
	case "webp":
		return "image/webp"
	case "gif":
		return "image/gif"
	case "bmp":
		return "image/bmp"
	case "tif", "tiff":
		return "image/tiff"
	case "heic":
		return "image/heic"
	case "heif":
		return "image/heif"
	default:
		return "application/octet-stream"
	}
}

func formatDisplayName(format string) string {
	switch strings.ToLower(format) {
	case "jpeg", "jpg":
		return "JPEG"
	case "png":
		return "PNG"
	case "webp":
		return "WebP"
	case "gif":
		return "GIF"
	case "bmp":
		return "BMP"
	case "tiff", "tif":
		return "TIFF"
	case "heic", "heif":
		return "HEIC"
	default:
		return strings.ToUpper(format)
	}
}
