package main

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// readUIBundle concatenates embedded UI sources (including optional render-worker.js and web/*.js modules).
func readUIBundle(t *testing.T) ([]byte, error) {
	t.Helper()
	html, err := os.ReadFile("index.html")
	if err != nil {
		return nil, err
	}
	parts := [][]byte{html}
	for _, name := range []string{"webapp.css", "webapp.js", "render-worker.js"} {
		if data, err := webAssets.ReadFile(name); err == nil {
			parts = append(parts, data)
		}
	}
	if entries, err := webAssets.ReadDir("web"); err == nil {
		for _, entry := range entries {
			if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".js") {
				if data, err := webAssets.ReadFile("web/" + entry.Name()); err == nil {
					parts = append(parts, data)
				}
			}
		}
	}
	return bytes.Join(parts, []byte("\n")), nil
}

func TestUICriticalDOMAndVersionSync(t *testing.T) {
	htmlBytes, err := os.ReadFile("index.html")
	if err != nil {
		t.Fatalf("Failed to read index.html: %v", err)
	}
	html := string(htmlBytes)

	criticalIDs := []string{
		`id="authModal"`,
		`id="authForm"`,
		`id="pinInput"`,
		`id="remoteVideo"`,
		`id="remoteCanvas"`,
		`id="resBadge"`,
		`id="statsCard"`,
		`id="statsDiagCard"`,
		`id="nodeWS"`,
		`id="nodeICE"`,
		`id="nodeStream"`,
		`id="nodeDecoder"`,
		`id="nodeInput"`,
		`id="statNetworkType"`,
		`id="statNatType"`,
		`id="statEncoderQueue"`,
		`id="statQoS"`,
		`id="settingsQualityView"`,
		`id="settingsTunnelView"`,
		`id="turnServerInput"`,
		`id="turnTLSServerInput"`,
		`id="enableIPv6Checkbox"`,
		`id="btnTestTurn"`,
		`id="turnTestStatus"`,
		`id="staticVfrCheckbox"`,
	}
	for _, marker := range criticalIDs {
		if !strings.Contains(html, marker) {
			t.Errorf("index.html missing critical DOM element %s", marker)
		}
	}

	versionRaw, err := os.ReadFile(filepath.Join(".", "VERSION"))
	if err != nil {
		t.Fatalf("Failed to read VERSION: %v", err)
	}
	fileVer := strings.TrimSpace(string(versionRaw))
	if fileVer != AppVersion {
		t.Errorf("VERSION file (%q) does not match AppVersion (%q)", fileVer, AppVersion)
	}
	for _, needle := range []string{
		fmt.Sprintf("v%s", AppVersion),
		fmt.Sprintf("webapp.css?v=%s", AppVersion),
		fmt.Sprintf("webapp.js?v=%s", AppVersion),
	} {
		if !strings.Contains(html, needle) {
			t.Errorf("index.html missing synced release marker %q", needle)
		}
	}
}

func TestUIAssetRoutesCachingAndGzip(t *testing.T) {
	handler := setupHTTPRoutes(Config{PIN: "123456"})

	routes := []struct {
		path        string
		contentType string
	}{
		{"/", "text/html"},
		{"/webapp.css", "text/css"},
		{"/webapp.js", "application/javascript"},
		{"/manifest.json", "application/manifest+json"},
		{"/icon.svg", "image/svg+xml"},
	}
	for _, tc := range routes {
		req := httptest.NewRequest(http.MethodGet, tc.path, nil)
		req.Header.Set("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Errorf("[%s] expected HTTP 200, got %d", tc.path, rec.Code)
			continue
		}
		if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, tc.contentType) {
			t.Errorf("[%s] expected Content-Type containing %q, got %q", tc.path, tc.contentType, ct)
		}
		if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("[%s] missing X-Content-Type-Options: nosniff", tc.path)
		}
		if rec.Header().Get("X-Frame-Options") != "DENY" {
			t.Errorf("[%s] missing X-Frame-Options: DENY", tc.path)
		}
		if rec.Header().Get("Content-Security-Policy") == "" {
			t.Errorf("[%s] missing Content-Security-Policy header", tc.path)
		}

		if tc.path == "/" {
			if rec.Header().Get("Content-Encoding") != "gzip" {
				t.Errorf("[/] expected gzip Content-Encoding")
				continue
			}
			gz, err := gzip.NewReader(rec.Body)
			if err != nil {
				t.Fatalf("[/] invalid gzip payload: %v", err)
			}
			body, err := io.ReadAll(gz)
			_ = gz.Close()
			if err != nil || !bytes.Contains(body, []byte("DeskRemote")) {
				t.Fatalf("[/] decompressed index.html invalid: err=%v len=%d", err, len(body))
			}
		}

		if etag := rec.Header().Get("ETag"); etag != "" {
			req304 := httptest.NewRequest(http.MethodGet, tc.path+"?v="+AppVersion, nil)
			req304.Header.Set("If-None-Match", etag)
			rec304 := httptest.NewRecorder()
			handler.ServeHTTP(rec304, req304)
			if rec304.Code != http.StatusNotModified {
				t.Errorf("[%s] expected HTTP 304 for matching ETag, got %d", tc.path, rec304.Code)
			}
			if !strings.Contains(rec304.Header().Get("Cache-Control"), "immutable") {
				t.Errorf("[%s] expected immutable Cache-Control for versioned query string, got %q", tc.path, rec304.Header().Get("Cache-Control"))
			}
		}
	}

	// Decommissioned comparison route remains 404
	for _, gone := range []string{"/liquid-glass", "/compare-themes"} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, gone, nil))
		if rec.Code != http.StatusNotFound {
			t.Errorf("[%s] expected HTTP 404, got %d", gone, rec.Code)
		}
	}
}
