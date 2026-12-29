//go:build ignore

// gen packages a 1024x1024 master PNG rendered by packaging/icon/AppIcon.swift
// into the PNG/ICO assets used by the application. Run from the repository root:
//
//	ICONSET_DIR=/tmp/AppIcon.iconset go run packaging/icon/gen.go -src /tmp/icon-1024.png
//
// It writes packaging/icon/icon-256.png, packaging/windows/icon.ico and, when
// ICONSET_DIR is set, the macOS iconset directory (convert it with
// `iconutil -c icns`, see packaging/icon/README.md).
package main

import (
	"bytes"
	"encoding/binary"
	"flag"
	"fmt"
	"image"
	"image/png"
	"os"
	"path/filepath"

	"golang.org/x/image/draw"
)

const (
	masterSize = 1024
	// Tight crop around the 824 pt squircle + outer drop shadow for Windows .ico
	// so small taskbar/explorer sizes keep maximum visual presence without
	// clipping the bottom shadow (100 - 12 - 24 = 64).
	icoCropOrigin = 62
	icoCropSize   = 900
)

func loadMaster(path string) (image.Image, []byte) {
	raw, err := os.ReadFile(path)
	if err != nil {
		panic(fmt.Errorf("read master icon %s: %w", path, err))
	}
	img, err := png.Decode(bytes.NewReader(raw))
	if err != nil {
		panic(fmt.Errorf("decode master PNG %s: %w", path, err))
	}
	b := img.Bounds()
	if b.Dx() != masterSize || b.Dy() != masterSize {
		panic(fmt.Errorf("master icon must be %dx%d, got %dx%d", masterSize, masterSize, b.Dx(), b.Dy()))
	}
	return img, raw
}

func resize(src image.Image, srcRect image.Rectangle, size int) *image.NRGBA {
	dst := image.NewNRGBA(image.Rect(0, 0, size, size))
	draw.CatmullRom.Scale(dst, dst.Bounds(), src, srcRect, draw.Over, nil)
	return dst
}

func encodePNG(img image.Image) []byte {
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		panic(err)
	}
	return buf.Bytes()
}

func write(path string, data []byte) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		panic(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		panic(err)
	}
	fmt.Println("wrote", path)
}

// ico builds a PNG-compressed .ico (supported since Windows Vista).
func ico(sizes []int, src image.Image, srcRect image.Rectangle) []byte {
	images := make([][]byte, len(sizes))
	for i, s := range sizes {
		images[i] = encodePNG(resize(src, srcRect, s))
	}
	var out bytes.Buffer
	binary.Write(&out, binary.LittleEndian, [3]uint16{0, 1, uint16(len(sizes))})
	offset := 6 + 16*len(sizes)
	for i, s := range sizes {
		dim := byte(s)
		if s >= 256 {
			dim = 0
		}
		out.Write([]byte{dim, dim, 0, 0})
		binary.Write(&out, binary.LittleEndian, [2]uint16{1, 32})
		binary.Write(&out, binary.LittleEndian, uint32(len(images[i])))
		binary.Write(&out, binary.LittleEndian, uint32(offset))
		offset += len(images[i])
	}
	for _, data := range images {
		out.Write(data)
	}
	return out.Bytes()
}

func main() {
	srcPath := flag.String("src", "/tmp/telegram-uploader-icon-1024.png", "path to the 1024x1024 master PNG rendered by AppIcon.swift")
	flag.Parse()

	master, masterRaw := loadMaster(*srcPath)
	fullRect := master.Bounds()
	icoRect := image.Rect(
		fullRect.Min.X+icoCropOrigin,
		fullRect.Min.Y+icoCropOrigin,
		fullRect.Min.X+icoCropOrigin+icoCropSize,
		fullRect.Min.Y+icoCropOrigin+icoCropSize,
	)

	write("packaging/icon/icon-256.png", encodePNG(resize(master, fullRect, 256)))
	write("packaging/windows/icon.ico", ico([]int{16, 24, 32, 48, 64, 128, 256}, master, icoRect))

	iconsetDir := os.Getenv("ICONSET_DIR")
	if iconsetDir == "" {
		return
	}

	// macOS iconset names; `iconutil -c icns` turns the directory into AppIcon.icns.
	for _, e := range []struct {
		name string
		size int
	}{
		{"icon_16x16.png", 16}, {"icon_16x16@2x.png", 32},
		{"icon_32x32.png", 32}, {"icon_32x32@2x.png", 64},
		{"icon_128x128.png", 128}, {"icon_128x128@2x.png", 256},
		{"icon_256x256.png", 256}, {"icon_256x256@2x.png", 512},
		{"icon_512x512.png", 512}, {"icon_512x512@2x.png", 1024},
	} {
		data := masterRaw
		if e.size != masterSize {
			data = encodePNG(resize(master, fullRect, e.size))
		}
		write(filepath.Join(iconsetDir, e.name), data)
	}
}
