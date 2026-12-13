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
	"regexp"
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

	versionRaw, err := os.ReadFile(filepath.Join("..", "..", "VERSION"))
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
		{"/render-worker.js", "application/javascript"},
		{"/web/storage.js", "application/javascript"},
		{"/web/net-utils.js", "application/javascript"},
		{"/web/input-protocol.js", "application/javascript"},
		{"/web/telemetry.js", "application/javascript"},
		{"/web/dom-actions.js", "application/javascript"},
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

	// Decommissioned comparison routes and unknown /web/ paths remain 404
	for _, gone := range []string{"/liquid-glass", "/compare-themes", "/web/nonexistent.js", "/web/config.go"} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, gone, nil))
		if rec.Code != http.StatusNotFound {
			t.Errorf("[%s] expected HTTP 404, got %d", gone, rec.Code)
		}
	}
}

func TestStrictCSPAndNoInlineHandlers(t *testing.T) {
	handler := setupHTTPRoutes(Config{PIN: "123456"})
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))

	csp := rec.Header().Get("Content-Security-Policy")
	for _, required := range []string{
		"default-src 'self'",
		"script-src 'self' 'sha256-",
		"worker-src 'self'",
		"object-src 'none'",
		"base-uri 'none'",
		"form-action 'self'",
		"frame-ancestors 'none'",
	} {
		if !strings.Contains(csp, required) {
			t.Errorf("CSP missing required directive %q; got: %s", required, csp)
		}
	}

	// Ensure script-src specifically forbids 'unsafe-inline' and 'unsafe-eval'
	for _, part := range strings.Split(csp, ";") {
		trimmed := strings.TrimSpace(part)
		if strings.HasPrefix(trimmed, "script-src ") {
			if strings.Contains(trimmed, "unsafe-inline") || strings.Contains(trimmed, "unsafe-eval") {
				t.Errorf("script-src must not allow unsafe-inline or unsafe-eval: %s", trimmed)
			}
		}
	}

	if got := rec.Header().Get("Cross-Origin-Opener-Policy"); got != "same-origin-allow-popups" {
		t.Errorf("unexpected Cross-Origin-Opener-Policy: %q", got)
	}
	if got := rec.Header().Get("Cross-Origin-Resource-Policy"); got != "same-origin" {
		t.Errorf("unexpected Cross-Origin-Resource-Policy: %q", got)
	}
	if got := rec.Header().Get("Permissions-Policy"); got == "" {
		t.Error("expected non-empty Permissions-Policy header")
	}

	// Verify CRLF vs LF normalization invariance for CSP3 script hashes
	hLF := computeInlineHeadScriptHash([]byte("<head><script>\nvar x = 1;\n</script></head>"))
	hCRLF := computeInlineHeadScriptHash([]byte("<head><script>\r\nvar x = 1;\r\n</script></head>"))
	if hLF == "" || hLF != hCRLF {
		t.Fatalf("computeInlineHeadScriptHash mismatch across line endings: LF=%q CRLF=%q", hLF, hCRLF)
	}

	// Verify index.html has zero inline event handlers and exactly one inline <script>
	htmlBytes, err := os.ReadFile("index.html")
	if err != nil {
		t.Fatalf("read index.html failed: %v", err)
	}
	html := string(htmlBytes)
	inlineAttrHTML := regexp.MustCompile(`(?i)\bon[a-z]+\s*=`)
	if matches := inlineAttrHTML.FindAllString(html, 5); len(matches) > 0 {
		t.Errorf("index.html still contains inline event handler(s): %v", matches)
	}
	scriptTagRe := regexp.MustCompile(`(?i)<script\b[^>]*>`)
	inlineScriptCount := 0
	for _, tag := range scriptTagRe.FindAllString(html, -1) {
		if !strings.Contains(strings.ToLower(tag), "src=") {
			inlineScriptCount++
		}
	}
	if inlineScriptCount != 1 {
		t.Errorf("expected exactly 1 inline <script> (anti-FOUC theme bootstrap) in index.html, found %d", inlineScriptCount)
	}
	if strings.Contains(html, "</script></script>") {
		t.Error("index.html contains duplicated closing </script> tags")
	}

	// Verify embedded JS files have zero inline HTML on*="..." templates and no Blob render worker
	inlineAttrJS := regexp.MustCompile(`(?i)\bon(?:click|change|input|submit|focus|blur|keydown|keyup|mousedown|mouseup|touchstart|touchend|error|load)\s*=\s*["']`)
	jsFiles := []string{"webapp.js", "render-worker.js"}
	if entries, err := webAssets.ReadDir("web"); err == nil {
		for _, e := range entries {
			if !e.IsDir() && strings.HasSuffix(e.Name(), ".js") {
				jsFiles = append(jsFiles, "web/"+e.Name())
			}
		}
	}
	for _, name := range jsFiles {
		raw, err := webAssets.ReadFile(name)
		if err != nil {
			t.Errorf("failed to read embedded %s: %v", name, err)
			continue
		}
		text := string(raw)
		if m := inlineAttrJS.FindAllString(text, 5); len(m) > 0 {
			t.Errorf("%s contains inline HTML event handler template(s): %v", name, m)
		}
		if strings.Contains(text, "new Worker(URL.createObjectURL(") {
			t.Errorf("%s must not construct a Worker from a Blob URL (violates worker-src 'self')", name)
		}
	}
}

func TestWebGPUWebGL2PipelineGuards(t *testing.T) {
	workerBytes, err := webAssets.ReadFile("render-worker.js")
	if err != nil {
		t.Fatalf("failed to read embedded render-worker.js: %v", err)
	}
	workerSrc := string(workerBytes)
	for _, needle := range []string{
		"uncapturederror",
		"pushErrorScope",
		"gl.getError()",
		"gl.texImage2D(gl.TEXTURE_2D, 0, gl.RGBA, gl.RGBA, gl.UNSIGNED_BYTE, frame)",
		"webglcontextrestored",
	} {
		if !strings.Contains(workerSrc, needle) {
			t.Errorf("render-worker.js missing WebGPU/WebGL2 reliability guard %q", needle)
		}
	}
	if strings.Contains(workerSrc, "texSubImage2D") {
		t.Errorf("render-worker.js must not use texSubImage2D on VideoFrame (causes GL_INVALID_VALUE on 1920x1088 HW frames)")
	}

	appBytes, err := webAssets.ReadFile("webapp.js")
	if err != nil {
		t.Fatalf("failed to read embedded webapp.js: %v", err)
	}
	appSrc := string(appBytes)
	for _, needle := range []string{
		"encodedStreamMode",
		"controller.enqueue(encodedFrame)",
		"'avc1.4d002a'",
		"syncDecoderModeToServer",
		"decoder_mode",
		"meta.dependencies",
	} {
		if !strings.Contains(appSrc, needle) {
			t.Errorf("webapp.js missing WebCodecs stream router / H264 level guard %q", needle)
		}
	}
}
