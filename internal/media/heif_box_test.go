package media

import (
	"bytes"
	"encoding/binary"
	"testing"
)

func buildBox(typ string, body []byte) []byte {
	out := make([]byte, 8+len(body))
	binary.BigEndian.PutUint32(out[0:4], uint32(len(out)))
	copy(out[4:8], typ)
	copy(out[8:], body)
	return out
}

func buildFullBox(typ string, ver byte, flags uint32, body []byte) []byte {
	fb := make([]byte, 4+len(body))
	fb[0] = ver
	fb[1] = byte(flags >> 16)
	fb[2] = byte(flags >> 8)
	fb[3] = byte(flags)
	copy(fb[4:], body)
	return buildBox(typ, fb)
}

func buildSyntheticHEIF(w, h uint32, irot *byte, imir *byte, compat ...string) []byte {
	var ftypBody bytes.Buffer
	ftypBody.WriteString("heic")
	ftypBody.Write([]byte{0, 0, 0, 0})
	for _, b := range compat {
		ftypBody.WriteString(b)
	}
	ftyp := buildBox("ftyp", ftypBody.Bytes())

	pitmBody := make([]byte, 2)
	binary.BigEndian.PutUint16(pitmBody, 1)
	pitm := buildFullBox("pitm", 0, 0, pitmBody)

	var ipcoBody bytes.Buffer
	ispeBody := make([]byte, 8)
	binary.BigEndian.PutUint32(ispeBody[0:4], w)
	binary.BigEndian.PutUint32(ispeBody[4:8], h)
	ipcoBody.Write(buildFullBox("ispe", 0, 0, ispeBody))
	assoc := []byte{1}
	idx := byte(2)
	if irot != nil {
		ipcoBody.Write(buildBox("irot", []byte{*irot}))
		assoc = append(assoc, idx)
		idx++
	}
	if imir != nil {
		ipcoBody.Write(buildBox("imir", []byte{*imir}))
		assoc = append(assoc, idx)
	}
	ipco := buildBox("ipco", ipcoBody.Bytes())

	var ipmaBody bytes.Buffer
	var count [4]byte
	binary.BigEndian.PutUint32(count[:], 1)
	ipmaBody.Write(count[:])
	ipmaBody.Write([]byte{0, 1}) // item_id = 1
	ipmaBody.WriteByte(byte(len(assoc)))
	ipmaBody.Write(assoc)
	ipma := buildFullBox("ipma", 0, 0, ipmaBody.Bytes())

	var iprpBody bytes.Buffer
	iprpBody.Write(ipco)
	iprpBody.Write(ipma)
	iprp := buildBox("iprp", iprpBody.Bytes())

	var metaBody bytes.Buffer
	metaBody.Write(pitm)
	metaBody.Write(iprp)
	meta := buildFullBox("meta", 0, 0, metaBody.Bytes())

	var file bytes.Buffer
	file.Write(ftyp)
	file.Write(meta)
	return file.Bytes()
}

func TestParseHEIFMetaOrientations(t *testing.T) {
	b := func(v byte) *byte { return &v }
	cases := []struct {
		name       string
		irot       *byte
		imir       *byte
		wantOrient int
	}{
		{"identity", nil, nil, 1},
		{"irot_1_ccw90", b(1), nil, 8},
		{"irot_2_180", b(2), nil, 3},
		{"irot_3_cw90", b(3), nil, 6},
		{"imir_0_tb_flip", nil, b(0), 4},
		{"imir_1_lr_flip", nil, b(1), 2},
		{"irot_1_then_imir_1", b(1), b(1), 7},
		{"irot_3_then_imir_1", b(3), b(1), 5},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			data := buildSyntheticHEIF(4032, 3024, tc.irot, tc.imir)
			w, h, orient, ok := parseHEIFMeta(bytes.NewReader(data))
			if !ok {
				t.Fatal("parseHEIFMeta returned ok=false")
			}
			if w != 4032 || h != 3024 {
				t.Fatalf("got %dx%d, want 4032x3024", w, h)
			}
			if orient != tc.wantOrient {
				t.Fatalf("got orientation %d, want %d", orient, tc.wantOrient)
			}
		})
	}
}

func TestLooksLikeHEIFExcludesAVIFCompat(t *testing.T) {
	// major=mif1 with compat=avif must NOT be treated as HEIC.
	var buf bytes.Buffer
	buf.Write([]byte{0, 0, 0, 24})
	buf.WriteString("ftyp")
	buf.WriteString("mif1")
	buf.Write([]byte{0, 0, 0, 0})
	buf.WriteString("mif1")
	buf.WriteString("avif")
	if looksLikeHEIF(buf.Bytes()) {
		t.Fatal("mif1+avif must not be classified as HEIF/HEIC")
	}

	// Short ftyp box (16 bytes) followed by unrelated bytes containing "heic"
	// must NOT read past boxSize.
	var short bytes.Buffer
	short.Write([]byte{0, 0, 0, 16})
	short.WriteString("ftyp")
	short.WriteString("isom")
	short.Write([]byte{0, 0, 0, 0})
	short.WriteString("heic")
	if looksLikeHEIF(short.Bytes()) {
		t.Fatal("looksLikeHEIF read past ftyp box boundary")
	}
}
