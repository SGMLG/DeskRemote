//go:build windows

package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	_ "image/jpeg"
	"image/png"
	"io"
	"net/http"
	"strings"
	"time"
	"unsafe"
)

const (
	CF_BITMAP_FMT = 2
	CF_DIB_FMT    = 8
	CF_DIBV5_FMT  = 17
)

var (
	procGetClipboardData           = user32.NewProc("GetClipboardData")
	procIsClipboardFormatAvailable = user32.NewProc("IsClipboardFormatAvailable")
	procGlobalSize                 = kernel32.NewProc("GlobalSize")
)

// HasClipboardImage checks if an image (CF_DIB) is currently present in Windows clipboard.
func HasClipboardImage() bool {
	r, _, _ := procIsClipboardFormatAvailable.Call(CF_DIB_FMT)
	return r != 0
}

// HasClipboardText checks if text (CF_UNICODETEXT) is currently present in Windows clipboard.
func HasClipboardText() bool {
	r, _, _ := procIsClipboardFormatAvailable.Call(CF_UNICODETEXT)
	return r != 0
}

// ImageToDIB converts a Go image.Image into a Windows Device-Independent Bitmap (DIB, CF_DIB format)
// with a standard 40-byte BITMAPINFOHEADER followed by 32-bit BGRA bottom-up pixel data.
func ImageToDIB(img image.Image) ([]byte, error) {
	if img == nil {
		return nil, fmt.Errorf("nil image provided")
	}
	bounds := img.Bounds()
	w := bounds.Dx()
	h := bounds.Dy()
	if w <= 0 || h <= 0 || w > 8192 || h > 8192 {
		return nil, fmt.Errorf("invalid image dimensions: %dx%d (max 8192x8192)", w, h)
	}

	rowStride := w * 4
	imageSize := rowStride * h
	totalSize := 40 + imageSize
	buf := make([]byte, totalSize)

	// BITMAPINFOHEADER (40 bytes)
	binary.LittleEndian.PutUint32(buf[0:4], 40)                   // biSize
	binary.LittleEndian.PutUint32(buf[4:8], uint32(w))             // biWidth
	binary.LittleEndian.PutUint32(buf[8:12], uint32(h))            // biHeight (positive = bottom-up)
	binary.LittleEndian.PutUint16(buf[12:14], 1)                   // biPlanes
	binary.LittleEndian.PutUint16(buf[14:16], 32)                  // biBitCount (32-bit BGRA)
	binary.LittleEndian.PutUint32(buf[16:20], 0)                   // biCompression (BI_RGB)
	binary.LittleEndian.PutUint32(buf[20:24], uint32(imageSize))  // biSizeImage
	binary.LittleEndian.PutUint32(buf[24:28], 0)                   // biXPelsPerMeter
	binary.LittleEndian.PutUint32(buf[28:32], 0)                   // biYPelsPerMeter
	binary.LittleEndian.PutUint32(buf[32:36], 0)                   // biClrUsed
	binary.LittleEndian.PutUint32(buf[36:40], 0)                   // biClrImportant

	offset := 40
	for y := h - 1; y >= 0; y-- {
		for x := 0; x < w; x++ {
			c := img.At(bounds.Min.X+x, bounds.Min.Y+y)
			r, g, b, a := c.RGBA()
			var r8, g8, b8, a8 byte
			if a > 0 {
				r8 = byte((r * 255) / a)
				g8 = byte((g * 255) / a)
				b8 = byte((b * 255) / a)
				a8 = byte(a >> 8)
			}
			buf[offset+0] = b8
			buf[offset+1] = g8
			buf[offset+2] = r8
			buf[offset+3] = a8
			offset += 4
		}
	}

	return buf, nil
}

// DIBToImage converts raw Windows CF_DIB data into an image.Image.
func DIBToImage(dibData []byte) (image.Image, error) {
	if len(dibData) < 40 {
		return nil, fmt.Errorf("DIB data too short (%d bytes)", len(dibData))
	}
	headerSize := binary.LittleEndian.Uint32(dibData[0:4])
	w := int(int32(binary.LittleEndian.Uint32(dibData[4:8])))
	hRaw := int(int32(binary.LittleEndian.Uint32(dibData[8:12])))
	bitCount := binary.LittleEndian.Uint16(dibData[14:16])

	isTopDown := false
	h := hRaw
	if h < 0 {
		isTopDown = true
		h = -h
	}
	if w <= 0 || h <= 0 || w > 8192 || h > 8192 {
		return nil, fmt.Errorf("invalid DIB dimensions: %dx%d (max 8192x8192)", w, h)
	}

	img := image.NewRGBA(image.Rect(0, 0, w, h))
	pixelOffset := int(headerSize)

	if bitCount == 32 {
		rowSize := w * 4
		for y := 0; y < h; y++ {
			srcY := y
			if !isTopDown {
				srcY = h - 1 - y
			}
			rowStart := pixelOffset + srcY*rowSize
			if rowStart+rowSize > len(dibData) {
				break
			}
			for x := 0; x < w; x++ {
				b := dibData[rowStart+x*4+0]
				g := dibData[rowStart+x*4+1]
				r := dibData[rowStart+x*4+2]
				a := dibData[rowStart+x*4+3]
				if a == 0 {
					a = 255 // Common in 32-bit Windows DIB RGBX
				}
				img.SetRGBA(x, y, color.RGBA{R: r, G: g, B: b, A: a})
			}
		}
	} else if bitCount == 24 {
		rowStride := ((w*3 + 3) / 4) * 4
		for y := 0; y < h; y++ {
			srcY := y
			if !isTopDown {
				srcY = h - 1 - y
			}
			rowStart := pixelOffset + srcY*rowStride
			if rowStart+w*3 > len(dibData) {
				break
			}
			for x := 0; x < w; x++ {
				b := dibData[rowStart+x*3+0]
				g := dibData[rowStart+x*3+1]
				r := dibData[rowStart+x*3+2]
				img.SetRGBA(x, y, color.RGBA{R: r, G: g, B: b, A: 255})
			}
		}
	} else {
		return nil, fmt.Errorf("unsupported DIB bit count: %d", bitCount)
	}

	return img, nil
}

// SetClipboardImage sets the Windows clipboard contents to the provided image bytes (PNG, JPEG, etc.).
func SetClipboardImage(imgData []byte) error {
	img, _, err := image.Decode(bytes.NewReader(imgData))
	if err != nil {
		return fmt.Errorf("failed to decode image: %w", err)
	}

	dib, err := ImageToDIB(img)
	if err != nil {
		return fmt.Errorf("failed to convert image to DIB: %w", err)
	}

	size := len(dib)
	hMem, _, _ := procGlobalAlloc.Call(GMEM_MOVEABLE, uintptr(size))
	if hMem == 0 {
		return fmt.Errorf("GlobalAlloc failed for %d bytes", size)
	}

	ptr, _, _ := procGlobalLock.Call(hMem)
	if ptr == 0 {
		procGlobalFree.Call(hMem)
		return fmt.Errorf("GlobalLock failed")
	}
	procRtlMoveMemory.Call(ptr, uintptr(unsafe.Pointer(&dib[0])), uintptr(size))
	procGlobalUnlock.Call(hMem)

	copied := false
	for attempts := 0; attempts < 10; attempts++ {
		r, _, _ := procOpenClipboard.Call(0)
		if r != 0 {
			procEmptyClipboard.Call()
			ret, _, _ := procSetClipboardData.Call(CF_DIB_FMT, hMem)
			procCloseClipboard.Call()
			if ret != 0 {
				copied = true
			}
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	if !copied {
		procGlobalFree.Call(hMem)
		return fmt.Errorf("failed to write DIB to Windows clipboard")
	}

	logToFile(fmt.Sprintf("[Clipboard] Изображение (%dx%d, %d байт DIB) успешно помещено в буфер обмена Windows", img.Bounds().Dx(), img.Bounds().Dy(), size))
	return nil
}

// GetClipboardImagePNG retrieves the current image from the Windows clipboard (CF_DIB)
// and returns it encoded as a PNG byte slice.
func GetClipboardImagePNG() ([]byte, error) {
	for attempts := 0; attempts < 10; attempts++ {
		r, _, _ := procOpenClipboard.Call(0)
		if r != 0 {
			defer procCloseClipboard.Call()

			hMem, _, _ := procGetClipboardData.Call(CF_DIB_FMT)
			if hMem == 0 {
				return nil, fmt.Errorf("no image in clipboard")
			}

			ptr, _, _ := procGlobalLock.Call(hMem)
			if ptr == 0 {
				return nil, fmt.Errorf("GlobalLock failed")
			}
			defer procGlobalUnlock.Call(hMem)

			size, _, _ := procGlobalSize.Call(hMem)
			if size == 0 {
				return nil, fmt.Errorf("GlobalSize returned 0")
			}

			data := make([]byte, size)
			procRtlMoveMemory.Call(uintptr(unsafe.Pointer(&data[0])), ptr, size)

			img, err := DIBToImage(data)
			if err != nil {
				return nil, fmt.Errorf("failed to parse DIB: %w", err)
			}

			var out bytes.Buffer
			if err := png.Encode(&out, img); err != nil {
				return nil, fmt.Errorf("failed to encode PNG: %w", err)
			}

			return out.Bytes(), nil
		}
		time.Sleep(10 * time.Millisecond)
	}
	return nil, fmt.Errorf("OpenClipboard failed")
}

// handleClipboardImageAPI allows getting (as PNG) or setting (from image payload) the Windows clipboard image.
func handleClipboardImageAPI(w http.ResponseWriter, r *http.Request, cfg Config) {
	if !checkPINAuth(r, cfg.PIN) {
		http.Error(w, `{"error":"Unauthorized"}`, http.StatusUnauthorized)
		return
	}

	if r.Method == http.MethodGet {
		data, err := GetClipboardImagePNG()
		if err != nil {
			http.Error(w, fmt.Sprintf(`{"error":%q}`, err.Error()), http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "image/png")
		w.Header().Set("Content-Disposition", "inline; filename=\"clipboard.png\"")
		w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
		return
	}

	if r.Method == http.MethodPost {
		contentType := r.Header.Get("Content-Type")
		var imgBytes []byte
		var err error

		if strings.HasPrefix(contentType, "multipart/form-data") {
			if err := r.ParseMultipartForm(32 << 20); err != nil { // 32MB max
				http.Error(w, fmt.Sprintf(`{"error":"Form parse error: %v"}`, err), http.StatusBadRequest)
				return
			}
			files := r.MultipartForm.File["image"]
			if len(files) == 0 {
				files = r.MultipartForm.File["file"]
			}
			if len(files) == 0 {
				http.Error(w, `{"error":"No image file provided in form"}`, http.StatusBadRequest)
				return
			}
			f, err := files[0].Open()
			if err != nil {
				http.Error(w, fmt.Sprintf(`{"error":"Failed to open image file: %v"}`, err), http.StatusBadRequest)
				return
			}
			defer f.Close()
			imgBytes, err = io.ReadAll(f)
			if err != nil {
				http.Error(w, fmt.Sprintf(`{"error":"Failed to read image file: %v"}`, err), http.StatusBadRequest)
				return
			}
		} else {
			// Read raw image bytes from body
			r.Body = http.MaxBytesReader(w, r.Body, 32<<20)
			imgBytes, err = io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, fmt.Sprintf(`{"error":"Failed to read body: %v"}`, err), http.StatusBadRequest)
				return
			}
		}

		if len(imgBytes) == 0 {
			http.Error(w, `{"error":"Empty image payload"}`, http.StatusBadRequest)
			return
		}

		if err := SetClipboardImage(imgBytes); err != nil {
			http.Error(w, fmt.Sprintf(`{"error":"Failed to set clipboard image: %v"}`, err), http.StatusInternalServerError)
			return
		}

		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"success": true})
		return
	}

	http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
}

// handleClipboardStatusAPI returns information about current clipboard content.
func handleClipboardStatusAPI(w http.ResponseWriter, r *http.Request, cfg Config) {
	if !checkPINAuth(r, cfg.PIN) {
		http.Error(w, `{"error":"Unauthorized"}`, http.StatusUnauthorized)
		return
	}

	hasImage := HasClipboardImage()
	hasText := HasClipboardText()

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"has_image": hasImage,
		"has_text":  hasText,
	})
}

