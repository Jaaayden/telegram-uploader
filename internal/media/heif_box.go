package media

import (
	"encoding/binary"
	"io"
)

const (
	maxHEIFMetaBytes = 2 << 20
	maxHEIFBoxes     = 512
)

// parseHEIFMeta reads the primary image's raw pixel dimensions (ispe) and
// EXIF-equivalent orientation (1..8, derived from irot/imir transforms in ipma)
// directly from an ISOBMFF HEIF/HEIC container without spawning any external
// process or COM decoder. It always rewinds r to offset 0 before returning.
func parseHEIFMeta(r io.ReadSeeker) (width, height, orientation int, ok bool) {
	orientation = 1
	if r == nil {
		return 0, 0, 1, false
	}
	defer func() { _, _ = r.Seek(0, io.SeekStart) }()
	end, err := r.Seek(0, io.SeekEnd)
	if err != nil || end < 12 {
		return 0, 0, 1, false
	}
	if _, err := r.Seek(0, io.SeekStart); err != nil {
		return 0, 0, 1, false
	}

	var offset int64
	var hdr [16]byte
	for i := 0; i < maxHEIFBoxes && offset+8 <= end; i++ {
		if _, err := r.Seek(offset, io.SeekStart); err != nil {
			return 0, 0, 1, false
		}
		if _, err := io.ReadFull(r, hdr[:8]); err != nil {
			return 0, 0, 1, false
		}
		size32 := binary.BigEndian.Uint32(hdr[0:4])
		boxType := string(hdr[4:8])
		hdrLen := int64(8)
		var boxSize int64
		switch size32 {
		case 0:
			boxSize = end - offset
		case 1:
			if offset+16 > end {
				return 0, 0, 1, false
			}
			if _, err := io.ReadFull(r, hdr[8:16]); err != nil {
				return 0, 0, 1, false
			}
			u := binary.BigEndian.Uint64(hdr[8:16])
			if u < 16 || u > uint64(end-offset) {
				return 0, 0, 1, false
			}
			boxSize = int64(u)
			hdrLen = 16
		default:
			boxSize = int64(size32)
		}
		if boxSize < hdrLen || offset+boxSize > end {
			return 0, 0, 1, false
		}
		if boxType == "meta" {
			payloadLen := boxSize - hdrLen
			// meta is a FullBox (4 bytes version + flags) followed by child boxes.
			if payloadLen < 4 || payloadLen > maxHEIFMetaBytes {
				return 0, 0, 1, false
			}
			buf := make([]byte, payloadLen)
			if _, err := io.ReadFull(r, buf); err != nil {
				return 0, 0, 1, false
			}
			return parseHEIFMetaPayload(buf[4:])
		}
		offset += boxSize
	}
	return 0, 0, 1, false
}

type heifPropKind uint8

const (
	heifPropNone heifPropKind = iota
	heifPropISPE
	heifPropIROT
	heifPropIMIR
)

type heifProp struct {
	kind  heifPropKind
	w, h  int
	angle int // irot CCW quarter-turns (0..3)
	axis  int // imir axis (0 = top-bottom flip, 1 = left-right flip)
}

func parseHEIFMetaPayload(meta []byte) (width, height, orientation int, ok bool) {
	var (
		primaryID uint32 = 1
		props     []heifProp
		ipmaData  []byte
	)
	for pos := 0; pos+8 <= len(meta); {
		boxSize, hdrLen, boxType, valid := readISOBMFFBoxHeader(meta[pos:])
		if !valid || pos+boxSize > len(meta) {
			break
		}
		body := meta[pos+hdrLen : pos+boxSize]
		switch boxType {
		case "pitm":
			if len(body) >= 6 {
				ver := body[0]
				if ver == 0 && len(body) >= 6 {
					primaryID = uint32(binary.BigEndian.Uint16(body[4:6]))
				} else if ver >= 1 && len(body) >= 8 {
					primaryID = binary.BigEndian.Uint32(body[4:8])
				}
			}
		case "iprp":
			for sub := 0; sub+8 <= len(body); {
				sSize, sHdr, sType, sOK := readISOBMFFBoxHeader(body[sub:])
				if !sOK || sub+sSize > len(body) {
					break
				}
				sBody := body[sub+sHdr : sub+sSize]
				switch sType {
				case "ipco":
					props = parseHEIFIPCO(sBody)
				case "ipma":
					ipmaData = sBody
				}
				sub += sSize
			}
		}
		pos += boxSize
	}

	if len(props) == 0 || len(ipmaData) == 0 {
		return 0, 0, 1, false
	}
	indices := parseHEIFIPMAForItem(ipmaData, primaryID)
	if len(indices) == 0 {
		return 0, 0, 1, false
	}

	// Track image basis transformation matrix (mapping raw pixel coords -> displayed coords).
	// Initial matrix is identity: (x', y') = (x, y).
	mat := mat2D{1, 0, 0, 1}
	for _, idx := range indices {
		if idx <= 0 || idx > len(props) {
			continue
		}
		p := props[idx-1]
		switch p.kind {
		case heifPropISPE:
			if p.w > 0 && p.h > 0 {
				width, height = p.w, p.h
			}
		case heifPropIROT:
			// ISO/IEC 23008-12: irot rotates the image counter-clockwise by angle*90°.
			// In screen coordinates (x right, y down):
			//   angle=1 (90° CCW):  (x, y) -> (y, -x)   => mat = [0 1; -1 0]
			//   angle=2 (180°):     (x, y) -> (-x, -y)  => mat = [-1 0; 0 -1]
			//   angle=3 (270° CCW): (x, y) -> (-y, x)   => mat = [0 -1; 1 0]
			switch p.angle & 3 {
			case 1:
				mat = mulMat2D(mat2D{0, 1, -1, 0}, mat)
			case 2:
				mat = mulMat2D(mat2D{-1, 0, 0, -1}, mat)
			case 3:
				mat = mulMat2D(mat2D{0, -1, 1, 0}, mat)
			}
		case heifPropIMIR:
			// ISO/IEC 23008-12: axis=0 flips across horizontal axis (top-bottom: y -> -y);
			// axis=1 flips across vertical axis (left-right: x -> -x).
			if p.axis&1 == 0 {
				mat = mulMat2D(mat2D{1, 0, 0, -1}, mat)
			} else {
				mat = mulMat2D(mat2D{-1, 0, 0, 1}, mat)
			}
		}
	}
	if width <= 0 || height <= 0 {
		return 0, 0, 1, false
	}
	return width, height, matToEXIFOrientation(mat), true
}

func readISOBMFFBoxHeader(data []byte) (boxSize, hdrLen int, boxType string, ok bool) {
	if len(data) < 8 {
		return 0, 0, "", false
	}
	s := binary.BigEndian.Uint32(data[0:4])
	boxType = string(data[4:8])
	switch s {
	case 0:
		return len(data), 8, boxType, true
	case 1:
		if len(data) < 16 {
			return 0, 0, "", false
		}
		u := binary.BigEndian.Uint64(data[8:16])
		if u < 16 || u > uint64(len(data)) {
			return 0, 0, "", false
		}
		return int(u), 16, boxType, true
	default:
		if s < 8 || int(s) > len(data) {
			return 0, 0, "", false
		}
		return int(s), 8, boxType, true
	}
}

func parseHEIFIPCO(data []byte) []heifProp {
	var props []heifProp
	for pos := 0; pos+8 <= len(data); {
		boxSize, hdrLen, boxType, ok := readISOBMFFBoxHeader(data[pos:])
		if !ok || pos+boxSize > len(data) {
			break
		}
		body := data[pos+hdrLen : pos+boxSize]
		p := heifProp{}
		switch boxType {
		case "ispe":
			// FullBox: 4B version/flags + 4B width + 4B height.
			if len(body) >= 12 {
				p.kind = heifPropISPE
				p.w = int(binary.BigEndian.Uint32(body[4:8]))
				p.h = int(binary.BigEndian.Uint32(body[8:12]))
			}
		case "irot":
			if len(body) >= 1 {
				p.kind = heifPropIROT
				p.angle = int(body[0] & 0x03)
			}
		case "imir":
			if len(body) >= 1 {
				p.kind = heifPropIMIR
				p.axis = int(body[0] & 0x01)
			}
		}
		props = append(props, p)
		pos += boxSize
	}
	return props
}

func parseHEIFIPMAForItem(data []byte, targetID uint32) []int {
	if len(data) < 8 {
		return nil
	}
	ver := data[0]
	flags := uint32(data[1])<<16 | uint32(data[2])<<8 | uint32(data[3])
	entryCount := int(binary.BigEndian.Uint32(data[4:8]))
	pos := 8
	for i := 0; i < entryCount && pos < len(data); i++ {
		var itemID uint32
		if ver < 1 {
			if pos+2 > len(data) {
				return nil
			}
			itemID = uint32(binary.BigEndian.Uint16(data[pos : pos+2]))
			pos += 2
		} else {
			if pos+4 > len(data) {
				return nil
			}
			itemID = binary.BigEndian.Uint32(data[pos : pos+4])
			pos += 4
		}
		if pos >= len(data) {
			return nil
		}
		assocCount := int(data[pos])
		pos++
		var indices []int
		for j := 0; j < assocCount; j++ {
			if flags&1 != 0 {
				if pos+2 > len(data) {
					return nil
				}
				v := binary.BigEndian.Uint16(data[pos : pos+2])
				pos += 2
				if itemID == targetID {
					indices = append(indices, int(v&0x7FFF))
				}
			} else {
				if pos+1 > len(data) {
					return nil
				}
				v := data[pos]
				pos++
				if itemID == targetID {
					indices = append(indices, int(v&0x7F))
				}
			}
		}
		if itemID == targetID {
			return indices
		}
	}
	return nil
}

// mat2D represents [a b; c d] mapping (x, y) -> (a*x + b*y, c*x + d*y).
type mat2D struct{ a, b, c, d int }

func mulMat2D(m1, m2 mat2D) mat2D {
	return mat2D{
		a: m1.a*m2.a + m1.b*m2.c,
		b: m1.a*m2.b + m1.b*m2.d,
		c: m1.c*m2.a + m1.d*m2.c,
		d: m1.c*m2.b + m1.d*m2.d,
	}
}

// matToEXIFOrientation maps a 2D right-angle/mirror matrix (in screen coords,
// x right, y down) to the matching EXIF Orientation tag (1..8) as applied by
// ApplyOrientation.
func matToEXIFOrientation(m mat2D) int {
	switch m {
	case mat2D{1, 0, 0, 1}:
		return 1 // identity
	case mat2D{-1, 0, 0, 1}:
		return 2 // flip horizontal
	case mat2D{-1, 0, 0, -1}:
		return 3 // rotate 180
	case mat2D{1, 0, 0, -1}:
		return 4 // flip vertical
	case mat2D{0, 1, 1, 0}:
		return 5 // transpose (x,y) -> (y,x)
	case mat2D{0, -1, 1, 0}:
		return 6 // rotate 90 CW (x,y) -> (-y,x)
	case mat2D{0, -1, -1, 0}:
		return 7 // transverse (x,y) -> (-y,-x)
	case mat2D{0, 1, -1, 0}:
		return 8 // rotate 270 CW / 90 CCW (x,y) -> (y,-x)
	default:
		return 1
	}
}
