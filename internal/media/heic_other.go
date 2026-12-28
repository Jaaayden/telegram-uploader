//go:build !darwin && !(windows && amd64)

package media

import (
	"context"
	"image"
)

func probeHEIC(string) (width, height, orientation int, err error) {
	return 0, 0, 1, ErrHEICUnsupported
}

func decodeHEIC(context.Context, string) (image.Image, int, error) {
	return nil, 1, ErrHEICUnsupported
}

func thumbnailHEIC(context.Context, string, int) ([]byte, error) {
	return nil, ErrHEICUnsupported
}
