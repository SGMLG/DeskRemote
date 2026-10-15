package main

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFileListingsAndSafePathResolution(t *testing.T) {
	// 1. Safe path resolution
	emptyPath := resolveSafePath("")
	if emptyPath == "" {
		t.Fatal("Expected resolveSafePath(\"\") to return non-empty default path")
	}

	cleanedPath := resolveSafePath("C:\\Windows\\System32\\..")
	if strings.Contains(cleanedPath, "..") {
		t.Fatalf("Expected cleaned path without .., got: %s", cleanedPath)
	}

	// 2. Directory listing with subfolder and file
	tempDir := t.TempDir()
	subDir := filepath.Join(tempDir, "SubFolder")
	if err := os.Mkdir(subDir, 0755); err != nil {
		t.Fatalf("Failed to create subDir: %v", err)
	}

	testFile := filepath.Join(tempDir, "sample.txt")
	if err := os.WriteFile(testFile, []byte("DeskRemote Test Data"), 0644); err != nil {
		t.Fatalf("Failed to create testFile: %v", err)
	}

	listing, err := ListDirectoryContents(tempDir)
	if err != nil {
		t.Fatalf("ListDirectoryContents failed: %v", err)
	}
	if listing == nil {
		t.Fatal("Expected valid listing, got nil")
	}
	if len(listing.Items) != 2 {
		t.Fatalf("Expected 2 items in directory, got %d", len(listing.Items))
	}

	var foundDir, foundFile bool
	for _, item := range listing.Items {
		if item.IsDir && item.Name == "SubFolder" {
			foundDir = true
		}
		if !item.IsDir && item.Name == "sample.txt" && item.Extension == ".txt" && item.Size == 20 {
			foundFile = true
		}
	}
	if !foundDir || !foundFile {
		t.Fatalf("Expected both subfolder and sample file in listing: foundDir=%v, foundFile=%v", foundDir, foundFile)
	}
	if len(listing.Drives) == 0 {
		t.Fatal("Expected at least one drive listed")
	}
}

func TestFileUploadAndDownloadRoundtrip(t *testing.T) {
	tempDir := t.TempDir()
	cfg := Config{PIN: "987654", FileAccessRoots: []string{tempDir}}
	token, err := issueSessionToken()
	if err != nil {
		t.Fatalf("could not issue test session: %v", err)
	}
	defer revokeSessionToken(token)

	// 1. Test File Upload (multipart form)
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	_ = writer.WriteField("target_path", tempDir)
	part, err := writer.CreateFormFile("files", "test_upload.bin")
	if err != nil {
		t.Fatalf("Failed to create form file: %v", err)
	}
	expectedContent := []byte("STREAMING_AND_FILE_TRANSFER_DESKREMOTE")
	if _, err := part.Write(expectedContent); err != nil {
		t.Fatalf("Failed to write to part: %v", err)
	}
	writer.Close()

	uploadReq := httptest.NewRequest("POST", "/api/upload", &body)
	uploadReq.Header.Set("X-PIN", token)
	uploadReq.Header.Set("Content-Type", writer.FormDataContentType())
	uploadRec := httptest.NewRecorder()

	handleFileUploadAPI(uploadRec, uploadReq, cfg)
	if uploadRec.Code != http.StatusOK {
		t.Fatalf("Upload failed with status %d: %s", uploadRec.Code, uploadRec.Body.String())
	}

	destFile := filepath.Join(tempDir, "test_upload.bin")
	savedBytes, err := os.ReadFile(destFile)
	if err != nil {
		t.Fatalf("Failed to read uploaded file from disk: %v", err)
	}
	if !bytes.Equal(savedBytes, expectedContent) {
		t.Fatalf("Uploaded file content mismatch. Expected %q, got %q", expectedContent, savedBytes)
	}

	// 2. Test File Download
	downloadReq := httptest.NewRequest("GET", fmt.Sprintf("/api/download?path=%s", destFile), nil)
	downloadReq.Header.Set("X-PIN", token)
	downloadRec := httptest.NewRecorder()

	handleFileDownloadAPI(downloadRec, downloadReq, cfg)
	if downloadRec.Code != http.StatusOK {
		t.Fatalf("Download failed with status %d: %s", downloadRec.Code, downloadRec.Body.String())
	}
	if !bytes.Equal(downloadRec.Body.Bytes(), expectedContent) {
		t.Fatalf("Downloaded content mismatch. Expected %q, got %q", expectedContent, downloadRec.Body.Bytes())
	}
	if !strings.Contains(downloadRec.Header().Get("Content-Disposition"), "test_upload.bin") {
		t.Fatalf("Missing or invalid Content-Disposition header: %s", downloadRec.Header().Get("Content-Disposition"))
	}
}

func TestFileDeleteAPI(t *testing.T) {
	tempDir := t.TempDir()
	cfg := Config{PIN: "987654", FileAccessRoots: []string{tempDir}}
	token, err := issueSessionToken()
	if err != nil {
		t.Fatalf("could not issue test session: %v", err)
	}
	defer revokeSessionToken(token)
	targetFile := filepath.Join(tempDir, "to_delete.txt")
	if err := os.WriteFile(targetFile, []byte("delete me"), 0644); err != nil {
		t.Fatalf("Failed to write file: %v", err)
	}

	req := httptest.NewRequest("DELETE", fmt.Sprintf("/api/delete?path=%s", targetFile), nil)
	req.Header.Set("X-PIN", token)
	rec := httptest.NewRecorder()

	handleFileDeleteAPI(rec, req, cfg)
	if rec.Code != http.StatusOK {
		t.Fatalf("Delete API failed with status %d: %s", rec.Code, rec.Body.String())
	}

	if _, err := os.Stat(targetFile); !os.IsNotExist(err) {
		t.Fatalf("Expected file to be deleted, but os.Stat err was %v", err)
	}
}

func TestClipboardDIBConversion(t *testing.T) {
	// Create synthetic 8x8 RGBA test image with recognizable colors
	img := image.NewRGBA(image.Rect(0, 0, 8, 8))
	testColor := color.RGBA{R: 200, G: 100, B: 50, A: 255}
	img.SetRGBA(2, 3, testColor)

	// Test ImageToDIB
	dib, err := ImageToDIB(img)
	if err != nil {
		t.Fatalf("ImageToDIB failed: %v", err)
	}
	if len(dib) < 40+8*8*4 {
		t.Fatalf("DIB data length too small: %d", len(dib))
	}

	// Verify BITMAPINFOHEADER values
	biSize := binary.LittleEndian.Uint32(dib[0:4])
	biWidth := int32(binary.LittleEndian.Uint32(dib[4:8]))
	biHeight := int32(binary.LittleEndian.Uint32(dib[8:12]))
	biBitCount := binary.LittleEndian.Uint16(dib[14:16])

	if biSize != 40 || biWidth != 8 || biHeight != 8 || biBitCount != 32 {
		t.Fatalf("Unexpected DIB header values: size=%d, w=%d, h=%d, bpp=%d", biSize, biWidth, biHeight, biBitCount)
	}

	// Test DIBToImage roundtrip
	decodedImg, err := DIBToImage(dib)
	if err != nil {
		t.Fatalf("DIBToImage failed: %v", err)
	}
	if decodedImg.Bounds().Dx() != 8 || decodedImg.Bounds().Dy() != 8 {
		t.Fatalf("Decoded image dimensions mismatch: %dx%d", decodedImg.Bounds().Dx(), decodedImg.Bounds().Dy())
	}

	r, g, b, _ := decodedImg.At(2, 3).RGBA()
	r8 := byte(r >> 8)
	g8 := byte(g >> 8)
	b8 := byte(b >> 8)

	if r8 != testColor.R || g8 != testColor.G || b8 != testColor.B {
		t.Fatalf("Pixel color mismatch at (2,3). Expected (%d,%d,%d), got (%d,%d,%d)",
			testColor.R, testColor.G, testColor.B, r8, g8, b8)
	}
}

func TestFileAndClipboardAuth(t *testing.T) {
	cfg := Config{PIN: "auth_pin_secure"}
	token, err := issueSessionToken()
	if err != nil {
		t.Fatalf("could not issue test session: %v", err)
	}
	defer revokeSessionToken(token)

	endpoints := []struct {
		method  string
		path    string
		handler func(w http.ResponseWriter, r *http.Request, cfg Config)
	}{
		{"GET", "/api/files", handleFilesAPI},
		{"POST", "/api/upload", handleFileUploadAPI},
		{"GET", "/api/download", handleFileDownloadAPI},
		{"DELETE", "/api/delete", handleFileDeleteAPI},
		{"GET", "/api/clipboard/image", handleClipboardImageAPI},
		{"GET", "/api/clipboard/status", handleClipboardStatusAPI},
	}

	for _, ep := range endpoints {
		// 1. Without PIN -> Must return 401 Unauthorized
		reqNoAuth := httptest.NewRequest(ep.method, ep.path, nil)
		recNoAuth := httptest.NewRecorder()
		ep.handler(recNoAuth, reqNoAuth, cfg)
		if recNoAuth.Code != http.StatusUnauthorized {
			t.Fatalf("Endpoint %s %s: expected 401 Unauthorized without PIN, got %d", ep.method, ep.path, recNoAuth.Code)
		}

		// 2. With invalid PIN -> Must return 401 Unauthorized
		reqBadAuth := httptest.NewRequest(ep.method, ep.path+"?pin=wrong_pin", nil)
		recBadAuth := httptest.NewRecorder()
		ep.handler(recBadAuth, reqBadAuth, cfg)
		if recBadAuth.Code != http.StatusUnauthorized {
			t.Fatalf("Endpoint %s %s: expected 401 with wrong PIN, got %d", ep.method, ep.path, recBadAuth.Code)
		}

		// 3. With valid session token in X-PIN header -> Must pass auth (not 401)
		reqGoodAuth := httptest.NewRequest(ep.method, ep.path, nil)
		reqGoodAuth.Header.Set("X-PIN", token)
		recGoodAuth := httptest.NewRecorder()
		ep.handler(recGoodAuth, reqGoodAuth, cfg)
		if recGoodAuth.Code == http.StatusUnauthorized {
			t.Fatalf("Endpoint %s %s: rejected valid X-PIN header with 401", ep.method, ep.path)
		}
	}
}

func TestClipboardImageBoundsValidation(t *testing.T) {
	// Test LOW-01: max dimensions check in ImageToDIB
	hugeImg := image.NewRGBA(image.Rect(0, 0, 9000, 100))
	_, err := ImageToDIB(hugeImg)
	if err == nil {
		t.Fatal("Expected ImageToDIB to reject image with width > 8192")
	}
	if !strings.Contains(err.Error(), "max 8192x8192") {
		t.Fatalf("Unexpected error message: %v", err)
	}

	// Valid image should succeed
	validImg := image.NewRGBA(image.Rect(0, 0, 64, 64))
	dib, err := ImageToDIB(validImg)
	if err != nil {
		t.Fatalf("Failed to convert valid image to DIB: %v", err)
	}
	if len(dib) != 40+64*64*4 {
		t.Fatalf("Unexpected DIB size: %d, want %d", len(dib), 40+64*64*4)
	}
	t.Log("Clipboard bounds validation verified successfully")
}
