package media

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/draw"
	"io"
)

const (
	exifTagOrientation  = 0x0112
	maxEXIFPayloadBytes = 128 << 10
	maxEXIFChunks       = 4096
)

// ReadOrientation inspects JPEG, PNG, WebP, or TIFF headers/chunks for an EXIF
// Orientation tag (1..8). It streams with Seek so large VP8X WebP, PNG eXIf
// after IDAT, TIFF with IFD0 after pixel strips, or JPEGs with big APP2/ICC
// segments still find the orientation tag without loading the whole file into
// memory. It always rewinds r to offset 0 before returning and defaults to 1
// when no orientation metadata is found.
func ReadOrientation(r io.ReadSeeker) int {
	if r == nil {
		return 1
	}
	defer func() { _, _ = r.Seek(0, io.SeekStart) }()
	if _, err := r.Seek(0, io.SeekStart); err != nil {
		return 1
	}
	var head [12]byte
	n, _ := io.ReadFull(r, head[:])
	if n < 8 {
		return 1
	}
	switch {
	case head[0] == 0xFF && head[1] == 0xD8:
		return readJPEGOrientationSeek(r)
	case bytes.HasPrefix(head[:], []byte("\x89PNG\r\n\x1a\n")):
		return readPNGOrientationSeek(r)
	case n >= 12 && bytes.HasPrefix(head[:], []byte("RIFF")) && string(head[8:12]) == "WEBP":
		return readWebPOrientationSeek(r)
	case isTIFFHeader(head[:8]):
		return readTIFFOrientationSeek(r, head[:8])
	default:
		return 1
	}
}

func isTIFFHeader(head []byte) bool {
	if len(head) < 8 {
		return false
	}
	if head[0] == 'I' && head[1] == 'I' && head[2] == 0x2A && head[3] == 0x00 {
		return true
	}
	if head[0] == 'M' && head[1] == 'M' && head[2] == 0x00 && head[3] == 0x2A {
		return true
	}
	return false
}

func readTIFFOrientationSeek(r io.ReadSeeker, head []byte) int {
	var order binary.ByteOrder
	if head[0] == 'I' {
		order = binary.LittleEndian
	} else {
		order = binary.BigEndian
	}
	ifdOffset := int64(order.Uint32(head[4:8]))
	if ifdOffset < 8 {
		return 1
	}
	if _, err := r.Seek(ifdOffset, io.SeekStart); err != nil {
		return 1
	}
	var countBuf [2]byte
	if _, err := io.ReadFull(r, countBuf[:]); err != nil {
		return 1
	}
	count := int(order.Uint16(countBuf[:]))
	if count <= 0 || count > maxEXIFChunks {
		return 1
	}
	var entry [12]byte
	for i := 0; i < count; i++ {
		if _, err := io.ReadFull(r, entry[:]); err != nil {
			return 1
		}
		tag := order.Uint16(entry[0:2])
		if tag == exifTagOrientation {
			fieldType := order.Uint16(entry[2:4])
			valCount := order.Uint32(entry[4:8])
			if fieldType == 3 && valCount == 1 {
				orient := int(order.Uint16(entry[8:10]))
				if orient >= 1 && orient <= 8 {
					return orient
				}
			}
			return 1
		}
	}
	return 1
}

func readJPEGOrientationSeek(r io.ReadSeeker) int {
	if _, err := r.Seek(2, io.SeekStart); err != nil {
		return 1
	}
	var b [2]byte
	for i := 0; i < maxEXIFChunks; i++ {
		if _, err := io.ReadFull(r, b[:1]); err != nil || b[0] != 0xFF {
			return 1
		}
		marker := byte(0xFF)
		for fills := 0; marker == 0xFF; fills++ {
			if fills >= 256 {
				return 1
			}
			if _, err := io.ReadFull(r, b[:1]); err != nil {
				return 1
			}
			marker = b[0]
		}
		if marker == 0xD8 || marker == 0xD9 || marker == 0xDA {
			return 1
		}
		if marker == 0x01 || (marker >= 0xD0 && marker <= 0xD7) {
			continue
		}
		if _, err := io.ReadFull(r, b[:2]); err != nil {
			return 1
		}
		segLen := int(binary.BigEndian.Uint16(b[:2]))
		if segLen < 2 {
			return 1
		}
		payloadLen := segLen - 2
		if marker == 0xE1 && payloadLen >= 6 && payloadLen <= maxEXIFPayloadBytes {
			payload := make([]byte, payloadLen)
			if _, err := io.ReadFull(r, payload); err != nil {
				return 1
			}
			if bytes.HasPrefix(payload, []byte("Exif\x00\x00")) {
				return parseTIFFOrientation(payload[6:])
			}
			continue
		}
		if _, err := r.Seek(int64(payloadLen), io.SeekCurrent); err != nil {
			return 1
		}
	}
	return 1
}

func readPNGOrientationSeek(r io.ReadSeeker) int {
	if _, err := r.Seek(8, io.SeekStart); err != nil {
		return 1
	}
	var hdr [8]byte
	for i := 0; i < maxEXIFChunks; i++ {
		if _, err := io.ReadFull(r, hdr[:]); err != nil {
			return 1
		}
		chunkLen := int64(binary.BigEndian.Uint32(hdr[0:4]))
		chunkType := string(hdr[4:8])
		if chunkType == "IEND" {
			return 1
		}
		if chunkType == "eXIf" {
			if chunkLen <= 0 || chunkLen > maxEXIFPayloadBytes {
				return 1
			}
			payload := make([]byte, chunkLen)
			if _, err := io.ReadFull(r, payload); err != nil {
				return 1
			}
			return parseTIFFOrientation(payload)
		}
		if _, err := r.Seek(chunkLen+4, io.SeekCurrent); err != nil {
			return 1
		}
	}
	return 1
}

func readWebPOrientationSeek(r io.ReadSeeker) int {
	if _, err := r.Seek(12, io.SeekStart); err != nil {
		return 1
	}
	var hdr [8]byte
	for i := 0; i < maxEXIFChunks; i++ {
		if _, err := io.ReadFull(r, hdr[:]); err != nil {
			return 1
		}
		fourCC := string(hdr[0:4])
		chunkSize := int64(binary.LittleEndian.Uint32(hdr[4:8]))
		padded := chunkSize
		if padded%2 == 1 {
			padded++
		}
		if fourCC == "EXIF" {
			if chunkSize <= 0 || chunkSize > maxEXIFPayloadBytes {
				return 1
			}
			payload := make([]byte, chunkSize)
			if _, err := io.ReadFull(r, payload); err != nil {
				return 1
			}
			if bytes.HasPrefix(payload, []byte("Exif\x00\x00")) {
				payload = payload[6:]
			}
			return parseTIFFOrientation(payload)
		}
		if _, err := r.Seek(padded, io.SeekCurrent); err != nil {
			return 1
		}
	}
	return 1
}

// ReadOrientationBytes extracts an EXIF Orientation tag (1..8) from the start
// of a JPEG, PNG, WebP, or TIFF byte slice.
func ReadOrientationBytes(data []byte) int {
	if len(data) < 8 {
		return 1
	}
	switch {
	case data[0] == 0xFF && data[1] == 0xD8:
		return readJPEGOrientation(data)
	case bytes.HasPrefix(data, []byte("\x89PNG\r\n\x1a\n")):
		return readPNGOrientation(data)
	case len(data) >= 12 && bytes.HasPrefix(data, []byte("RIFF")) && string(data[8:12]) == "WEBP":
		return readWebPOrientation(data)
	case isTIFFHeader(data[:8]):
		return parseTIFFOrientation(data)
	default:
		return 1
	}
}

func readJPEGOrientation(data []byte) int {
	i := 2
	for i+4 <= len(data) {
		if data[i] != 0xFF {
			return 1
		}
		for i < len(data) && data[i] == 0xFF {
			i++
		}
		if i >= len(data) {
			return 1
		}
		marker := data[i]
		i++
		if marker == 0xD8 || marker == 0xD9 || marker == 0xDA {
			return 1
		}
		if marker == 0x01 || (marker >= 0xD0 && marker <= 0xD7) {
			continue
		}
		if i+2 > len(data) {
			return 1
		}
		segLen := int(binary.BigEndian.Uint16(data[i : i+2]))
		if segLen < 2 || i+segLen > len(data) {
			return 1
		}
		payload := data[i+2 : i+segLen]
		if marker == 0xE1 && bytes.HasPrefix(payload, []byte("Exif\x00\x00")) {
			return parseTIFFOrientation(payload[6:])
		}
		i += segLen
	}
	return 1
}

func readPNGOrientation(data []byte) int {
	i := int64(8)
	n := int64(len(data))
	for i+12 <= n {
		chunkLen := int64(binary.BigEndian.Uint32(data[i : i+4]))
		chunkType := string(data[i+4 : i+8])
		i += 8
		if chunkLen < 0 || i+chunkLen+4 > n {
			return 1
		}
		if chunkType == "eXIf" {
			return parseTIFFOrientation(data[i : i+chunkLen])
		}
		if chunkType == "IEND" {
			return 1
		}
		i += chunkLen + 4
	}
	return 1
}

func readWebPOrientation(data []byte) int {
	i := int64(12)
	n := int64(len(data))
	for i+8 <= n {
		fourCC := string(data[i : i+4])
		chunkSize := int64(binary.LittleEndian.Uint32(data[i+4 : i+8]))
		i += 8
		if chunkSize < 0 || i+chunkSize > n {
			return 1
		}
		if fourCC == "EXIF" {
			payload := data[i : i+chunkSize]
			if bytes.HasPrefix(payload, []byte("Exif\x00\x00")) {
				payload = payload[6:]
			}
			return parseTIFFOrientation(payload)
		}
		padded := chunkSize
		if padded%2 == 1 {
			padded++
		}
		i += padded
	}
	return 1
}

func parseTIFFOrientation(tiff []byte) int {
	if len(tiff) < 8 {
		return 1
	}
	var order binary.ByteOrder
	switch string(tiff[0:2]) {
	case "II":
		order = binary.LittleEndian
	case "MM":
		order = binary.BigEndian
	default:
		return 1
	}
	if order.Uint16(tiff[2:4]) != 0x002A {
		return 1
	}
	ifdOffset := int64(order.Uint32(tiff[4:8]))
	n := int64(len(tiff))
	if ifdOffset < 8 || ifdOffset+2 > n {
		return 1
	}
	count := int(order.Uint16(tiff[ifdOffset : ifdOffset+2]))
	pos := ifdOffset + 2
	for i := 0; i < count; i++ {
		if pos+12 > n {
			return 1
		}
		tag := order.Uint16(tiff[pos : pos+2])
		if tag == exifTagOrientation {
			fieldType := order.Uint16(tiff[pos+2 : pos+4])
			valCount := order.Uint32(tiff[pos+4 : pos+8])
			if fieldType == 3 && valCount == 1 {
				orient := int(order.Uint16(tiff[pos+8 : pos+10]))
				if orient >= 1 && orient <= 8 {
					return orient
				}
			}
			return 1
		}
		pos += 12
	}
	return 1
}

// OrientedDimensions returns the displayed pixel dimensions after applying an
// EXIF Orientation value (swapping width and height for orientations 5..8).
func OrientedDimensions(w, h, orient int) (int, int) {
	if orient >= 5 && orient <= 8 {
		return h, w
	}
	return w, h
}

// ApplyOrientation transforms img pixels according to EXIF orientation (1..8).
// Orientation 1 or unsupported values return img unchanged.
func ApplyOrientation(img image.Image, orient int) image.Image {
	if img == nil || orient <= 1 || orient > 8 {
		return img
	}
	bounds := img.Bounds()
	w, h := bounds.Dx(), bounds.Dy()
	if w <= 0 || h <= 0 {
		return img
	}
	var (
		srcPix    []byte
		srcStride int
		isRGBA    bool
	)
	switch s := img.(type) {
	case *image.RGBA:
		srcPix = s.Pix
		srcStride = s.Stride
		isRGBA = true
	case *image.NRGBA:
		srcPix = s.Pix
		srcStride = s.Stride
	default:
		// Draw into *image.RGBA so Go stdlib hits its fast paths (YCbCr, etc.).
		conv := image.NewRGBA(image.Rect(0, 0, w, h))
		draw.Draw(conv, conv.Bounds(), img, bounds.Min, draw.Src)
		srcPix = conv.Pix
		srcStride = conv.Stride
		isRGBA = true
	}

	dw, dh := OrientedDimensions(w, h, orient)
	var dstPix []byte
	var dstStride int
	var out image.Image
	if isRGBA {
		dst := image.NewRGBA(image.Rect(0, 0, dw, dh))
		dstPix, dstStride, out = dst.Pix, dst.Stride, dst
	} else {
		dst := image.NewNRGBA(image.Rect(0, 0, dw, dh))
		dstPix, dstStride, out = dst.Pix, dst.Stride, dst
	}

	for sy := 0; sy < h; sy++ {
		for sx := 0; sx < w; sx++ {
			var dx, dy int
			switch orient {
			case 2: // flip horizontal
				dx, dy = w-1-sx, sy
			case 3: // rotate 180
				dx, dy = w-1-sx, h-1-sy
			case 4: // flip vertical
				dx, dy = sx, h-1-sy
			case 5: // transpose
				dx, dy = sy, sx
			case 6: // rotate 90 CW
				dx, dy = h-1-sy, sx
			case 7: // transverse
				dx, dy = h-1-sy, w-1-sx
			case 8: // rotate 270 CW (90 CCW)
				dx, dy = sy, w-1-sx
			}
			si := sy*srcStride + sx*4
			di := dy*dstStride + dx*4
			copy(dstPix[di:di+4], srcPix[si:si+4])
		}
	}
	return out
}
