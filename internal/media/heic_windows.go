//go:build windows && amd64

package media

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"os"
	"runtime"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	ole32                       = windows.NewLazySystemDLL("ole32.dll")
	procCoInitializeEx          = ole32.NewProc("CoInitializeEx")
	procCoUninitialize          = ole32.NewProc("CoUninitialize")
	procCoCreateInstance        = ole32.NewProc("CoCreateInstance")
	clsidWICImagingFactory      = windows.GUID{Data1: 0xcacaf262, Data2: 0x9370, Data3: 0x4615, Data4: [8]byte{0xa1, 0x3b, 0x9f, 0x55, 0x39, 0xda, 0x4c, 0x0a}}
	iidIWICImagingFactory       = windows.GUID{Data1: 0xec5ec8a9, Data2: 0xc395, Data3: 0x4314, Data4: [8]byte{0x9c, 0x77, 0x54, 0xd7, 0xa9, 0x35, 0xff, 0x70}}
	guidWICPixelFormat32bppRGBA = windows.GUID{Data1: 0xf5c7ad2d, Data2: 0x6a8d, Data3: 0x43dd, Data4: [8]byte{0xa7, 0xa8, 0xa2, 0x99, 0x35, 0x26, 0x1a, 0xe9}}
)

const (
	wicCoinitMultithreaded        = 0x0
	wicClsctxInprocServer         = 0x1
	wicGenericRead                = 0x80000000
	wicDecodeMetadataCacheDemand  = 0x0
	hresultRPCChangedMode         = 0x80010106
	hresultClassNotAvailable      = 0x80040111
	hresultWICComponentNotFound   = 0x88982F50
	hresultWICUnsupportedOp       = 0x88982F81
	hresultWICUnknownImageFormat  = 0x88982F07
	hresultWICUnsupportedPixelFmt = 0x88982F80

	// COM vtable slots verified against Wine wincodec.idl.
	vtblWICRelease                   = 2
	vtblWICCreateDecoderFromFilename = 3
	vtblWICCreateFormatConverter     = 10
	vtblWICDecoderGetFrame           = 13
	vtblWICBitmapSourceGetSize       = 3
	vtblWICBitmapSourceCopyPixels    = 7
	vtblWICFormatConverterInitialize = 8
)

type wicCOMObject struct{ vtbl *[32]uintptr }

func wicRelease(o *wicCOMObject) {
	if o == nil {
		return
	}
	_, _, _ = syscall.SyscallN(o.vtbl[vtblWICRelease], uintptr(unsafe.Pointer(o)))
}

func wicFailed(hr uint32) bool { return hr&0x80000000 != 0 }

func mapWICError(op string, hr uint32) error {
	switch hr {
	case hresultWICComponentNotFound,
		hresultWICUnsupportedOp,
		hresultWICUnknownImageFormat,
		hresultWICUnsupportedPixelFmt,
		hresultClassNotAvailable:
		return ErrHEICUnsupported
	default:
		return fmt.Errorf("WIC %s failed (HRESULT 0x%08x)", op, hr)
	}
}

func runOnWICThread(ctx context.Context, fn func() error) error {
	errCh := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		hr, _, _ := procCoInitializeEx.Call(0, wicCoinitMultithreaded)
		needUninit := false
		if !wicFailed(uint32(hr)) {
			needUninit = true
		} else if uint32(hr) != hresultRPCChangedMode {
			errCh <- fmt.Errorf("%w: CoInitializeEx failed (0x%08x)", ErrHEICUnsupported, uint32(hr))
			return
		}
		if needUninit {
			defer procCoUninitialize.Call()
		}
		errCh <- fn()
	}()
	if ctx == nil {
		return <-errCh
	}
	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func openWICFrame(path string) (factory, decoder, frame *wicCOMObject, err error) {
	hr, _, _ := procCoCreateInstance.Call(
		uintptr(unsafe.Pointer(&clsidWICImagingFactory)),
		0,
		wicClsctxInprocServer,
		uintptr(unsafe.Pointer(&iidIWICImagingFactory)),
		uintptr(unsafe.Pointer(&factory)),
	)
	if wicFailed(uint32(hr)) || factory == nil {
		return nil, nil, nil, mapWICError("CoCreateInstance(WICImagingFactory)", uint32(hr))
	}
	pathPtr, ptrErr := windows.UTF16PtrFromString(path)
	if ptrErr != nil {
		wicRelease(factory)
		return nil, nil, nil, ptrErr
	}
	hrRaw, _, _ := syscall.SyscallN(
		factory.vtbl[vtblWICCreateDecoderFromFilename],
		uintptr(unsafe.Pointer(factory)),
		uintptr(unsafe.Pointer(pathPtr)),
		0,
		wicGenericRead,
		wicDecodeMetadataCacheDemand,
		uintptr(unsafe.Pointer(&decoder)),
	)
	runtime.KeepAlive(pathPtr)
	if wicFailed(uint32(hrRaw)) || decoder == nil {
		wicRelease(factory)
		return nil, nil, nil, mapWICError("CreateDecoderFromFilename", uint32(hrRaw))
	}
	hrRaw, _, _ = syscall.SyscallN(
		decoder.vtbl[vtblWICDecoderGetFrame],
		uintptr(unsafe.Pointer(decoder)),
		0,
		uintptr(unsafe.Pointer(&frame)),
	)
	if wicFailed(uint32(hrRaw)) || frame == nil {
		wicRelease(decoder)
		wicRelease(factory)
		return nil, nil, nil, mapWICError("GetFrame", uint32(hrRaw))
	}
	return factory, decoder, frame, nil
}

func readHEIFOrientation(path string) (rawW, rawH, orient int, hasMeta bool) {
	orient = 1
	f, err := os.Open(path)
	if err != nil {
		return 0, 0, 1, false
	}
	defer f.Close()
	return parseHEIFMeta(f)
}

func probeHEIC(path string) (width, height, orientation int, err error) {
	rawW, rawH, metaOrient, hasMeta := readHEIFOrientation(path)
	orientation = 1
	err = runOnWICThread(context.Background(), func() error {
		factory, decoder, frame, openErr := openWICFrame(path)
		if openErr != nil {
			return openErr
		}
		defer wicRelease(frame)
		defer wicRelease(decoder)
		defer wicRelease(factory)

		var w, h uint32
		hrRaw, _, _ := syscall.SyscallN(
			frame.vtbl[vtblWICBitmapSourceGetSize],
			uintptr(unsafe.Pointer(frame)),
			uintptr(unsafe.Pointer(&w)),
			uintptr(unsafe.Pointer(&h)),
		)
		if wicFailed(uint32(hrRaw)) {
			return mapWICError("GetSize", uint32(hrRaw))
		}
		width, height = int(w), int(h)
		return nil
	})
	if err == nil && hasMeta {
		if metaOrient >= 5 && width == rawH && height == rawW && rawW != rawH {
			// WIC already applied rotation.
			orientation = 1
		} else {
			orientation = metaOrient
		}
	}
	return width, height, orientation, err
}

func decodeHEIC(ctx context.Context, path string) (image.Image, int, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, 1, ctx.Err()
	}
	rawW, rawH, metaOrient, hasMeta := readHEIFOrientation(path)
	var out image.Image
	var orient int = 1
	err := runOnWICThread(ctx, func() error {
		factory, decoder, frame, openErr := openWICFrame(path)
		if openErr != nil {
			return openErr
		}
		defer wicRelease(frame)
		defer wicRelease(decoder)
		defer wicRelease(factory)

		var w, h uint32
		hrRaw, _, _ := syscall.SyscallN(
			frame.vtbl[vtblWICBitmapSourceGetSize],
			uintptr(unsafe.Pointer(frame)),
			uintptr(unsafe.Pointer(&w)),
			uintptr(unsafe.Pointer(&h)),
		)
		if wicFailed(uint32(hrRaw)) {
			return mapWICError("GetSize", uint32(hrRaw))
		}
		if w == 0 || h == 0 {
			return errors.New("HEIC 图片尺寸无效")
		}
		if int64(w)*int64(h) > maxDecodedPixels {
			return fmt.Errorf("%w：图片分辨率过高（%dx%d）", ErrInvalidImage, w, h)
		}

		var converter *wicCOMObject
		hrRaw, _, _ = syscall.SyscallN(
			factory.vtbl[vtblWICCreateFormatConverter],
			uintptr(unsafe.Pointer(factory)),
			uintptr(unsafe.Pointer(&converter)),
		)
		if wicFailed(uint32(hrRaw)) || converter == nil {
			return mapWICError("CreateFormatConverter", uint32(hrRaw))
		}
		defer wicRelease(converter)

		// IWICFormatConverter::Initialize(pISource, dstFormat, dither, pIPalette, alphaThresholdPercent, paletteTranslate)
		hrRaw, _, _ = syscall.SyscallN(
			converter.vtbl[vtblWICFormatConverterInitialize],
			uintptr(unsafe.Pointer(converter)),
			uintptr(unsafe.Pointer(frame)),
			uintptr(unsafe.Pointer(&guidWICPixelFormat32bppRGBA)),
			0, // WICBitmapDitherTypeNone
			0, // nil palette
			0, // 0.0 float64 alphaThresholdPercent (all-zero bits, amd64 ABI)
			0, // WICBitmapPaletteTypeCustom
		)
		if wicFailed(uint32(hrRaw)) {
			return mapWICError("FormatConverter.Initialize", uint32(hrRaw))
		}

		stride := int(w) * 4
		buf := make([]byte, stride*int(h))
		hrRaw, _, _ = syscall.SyscallN(
			converter.vtbl[vtblWICBitmapSourceCopyPixels],
			uintptr(unsafe.Pointer(converter)),
			0,
			uintptr(stride),
			uintptr(len(buf)),
			uintptr(unsafe.Pointer(&buf[0])),
		)
		runtime.KeepAlive(buf)
		if wicFailed(uint32(hrRaw)) {
			return mapWICError("CopyPixels", uint32(hrRaw))
		}

		if hasMeta {
			if metaOrient >= 5 && int(w) == rawH && int(h) == rawW && rawW != rawH {
				orient = 1
			} else {
				orient = metaOrient
			}
		}
		out = &image.NRGBA{
			Pix:    buf,
			Stride: stride,
			Rect:   image.Rect(0, 0, int(w), int(h)),
		}
		return nil
	})
	if err != nil {
		return nil, 1, err
	}
	return out, orient, nil
}

func thumbnailHEIC(ctx context.Context, path string, maxDim int) ([]byte, error) {
	img, orient, err := decodeHEIC(ctx, path)
	if err != nil {
		return nil, err
	}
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
