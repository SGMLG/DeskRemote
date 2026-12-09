package main

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
)

//go:embed webapp.css webapp.js
var webAssets embed.FS

func securityHeadersMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/") && r.URL.Path != "/api/auth/pin" {
			globalCfgMu.RLock()
			needsPINChange := globalCfg.PINChangeRequired
			globalCfgMu.RUnlock()
			if needsPINChange && !isLocalSetupRequest(r) {
				http.Error(w, "Local PIN setup required. Restart with -pin <new-pin>.", http.StatusServiceUnavailable)
				return
			}
		}
		if strings.HasPrefix(r.URL.Path, "/api/") && (r.Method == http.MethodPost || r.Method == http.MethodPut || r.Method == http.MethodPatch || r.Method == http.MethodDelete) {
			if origin := r.Header.Get("Origin"); origin != "" && !sameRequestOrigin(origin, r.Host) {
				http.Error(w, "Cross-origin request rejected", http.StatusForbidden)
				return
			}
		}
		if r.Body != nil {
			r.Body = http.MaxBytesReader(w, r.Body, 128<<20)
		}
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy", "default-src 'self' 'unsafe-inline' ws: wss: blob: data: https://*.trycloudflare.com")
		next.ServeHTTP(w, r)
	})
}

func sameRequestOrigin(origin, host string) bool {
	u, err := url.Parse(origin)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	originHost := u.Hostname()
	reqHost, reqPort, err := net.SplitHostPort(host)
	if err != nil {
		reqHost, reqPort = host, ""
	}
	if !strings.EqualFold(originHost, reqHost) {
		return false
	}
	originPort := u.Port()
	if originPort == "" {
		if u.Scheme == "https" {
			originPort = "443"
		} else {
			originPort = "80"
		}
	}
	if reqPort == "" {
		return true
	}
	return reqPort == originPort
}

func isLocalSetupRequest(r *http.Request) bool {
	if strings.TrimSpace(r.Header.Get("CF-Ray")) != "" {
		return false
	}
	remoteIP, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		remoteIP = r.RemoteAddr
	}
	if ip := net.ParseIP(remoteIP); ip == nil || !ip.IsLoopback() {
		return false
	}
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return strings.EqualFold(host, "localhost") || strings.EqualFold(host, "127.0.0.1") || strings.EqualFold(host, "[::1]") || strings.EqualFold(host, "::1")
}

var (
	indexHTMLGzip     []byte
	indexHTMLGzipOnce sync.Once
)

func getIndexHTMLGzip() []byte {
	indexHTMLGzipOnce.Do(func() {
		var buf bytes.Buffer
		gz, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
		if err == nil {
			_, _ = gz.Write(indexHTML)
			_ = gz.Close()
			indexHTMLGzip = buf.Bytes()
		}
	})
	return indexHTMLGzip
}

func handleIndexHTML(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")

	if strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
		if gzData := getIndexHTMLGzip(); len(gzData) > 0 {
			w.Header().Set("Content-Encoding", "gzip")
			w.Header().Set("Vary", "Accept-Encoding")
			w.Write(gzData)
			return
		}
	}
	w.Write(indexHTML)
}

type cachedStaticAsset struct {
	once        sync.Once
	name        string
	contentType string
	raw         []byte
	gz          []byte
	etag        string
}

func (a *cachedStaticAsset) init() {
	a.once.Do(func() {
		raw, err := webAssets.ReadFile(a.name)
		if err != nil {
			return
		}
		a.raw = raw
		sum := sha256.Sum256(raw)
		a.etag = fmt.Sprintf(`"%s"`, hex.EncodeToString(sum[:8]))

		var buf bytes.Buffer
		gz, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
		if err == nil {
			_, _ = gz.Write(raw)
			_ = gz.Close()
			if buf.Len() > 0 && buf.Len() < len(raw) {
				a.gz = buf.Bytes()
			}
		}
	})
}

func (a *cachedStaticAsset) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.init()
	if len(a.raw) == 0 {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", a.contentType)
	w.Header().Set("ETag", a.etag)
	w.Header().Set("Vary", "Accept-Encoding")
	if r.URL.Query().Get("v") != "" {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	} else {
		w.Header().Set("Cache-Control", "no-cache")
	}
	if match := r.Header.Get("If-None-Match"); match != "" && strings.Contains(match, a.etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	if len(a.gz) > 0 && strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
		w.Header().Set("Content-Encoding", "gzip")
		_, _ = w.Write(a.gz)
		return
	}
	_, _ = w.Write(a.raw)
}

func handleManifestJSON(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/manifest+json; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	w.Write([]byte(`{
  "name": "DeskRemote - Удаленное управление",
  "short_name": "DeskRemote",
  "description": "Быстрый пульт дистанционного управления ПК через WebRTC",
  "start_url": "/",
  "display": "standalone",
  "background_color": "#070b14",
  "theme_color": "#070b14",
  "orientation": "any",
  "icons": [
    {
      "src": "/icon.svg",
      "sizes": "any",
      "type": "image/svg+xml",
      "purpose": "any maskable"
    }
  ]
}`))
}

func handleIconSVG(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "image/svg+xml; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	w.Write([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 512 512">
  <defs>
    <linearGradient id="bg" x1="0%" y1="0%" x2="100%" y2="100%">
      <stop offset="0%" stop-color="#0b1329"/>
      <stop offset="100%" stop-color="#141e33"/>
    </linearGradient>
    <linearGradient id="screenGrad" x1="0%" y1="0%" x2="0%" y2="100%">
      <stop offset="0%" stop-color="#0e1726"/>
      <stop offset="100%" stop-color="#050a12"/>
    </linearGradient>
  </defs>
  <rect width="512" height="512" rx="112" fill="url(#bg)"/>
  <rect x="72" y="96" width="368" height="236" rx="20" fill="url(#screenGrad)" stroke="#38bdf8" stroke-width="8"/>
  <path d="M190 214 L256 160 L322 214" fill="none" stroke="#38bdf8" stroke-width="12" stroke-linecap="round" stroke-linejoin="round" opacity="0.4"/>
  <path d="M210 236 L256 198 L302 236" fill="none" stroke="#38bdf8" stroke-width="10" stroke-linecap="round" stroke-linejoin="round" opacity="0.7"/>
  <polygon points="256,230 256,280 270,266 286,276 292,266 276,256 290,256" fill="#38bdf8"/>
  <path d="M232 332 L224 396 L288 396 L280 332 Z" fill="#1e293b"/>
  <rect x="180" y="396" width="152" height="18" rx="9" fill="#334155"/>
  <circle cx="256" cy="122" r="6" fill="#22c55e"/>
</svg>`))
}

func setupHTTPRoutes(cfg Config) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", handleIndexHTML)
	mux.HandleFunc("/manifest.json", handleManifestJSON)
	mux.HandleFunc("/icon.svg", handleIconSVG)
	cssAsset := &cachedStaticAsset{name: "webapp.css", contentType: "text/css; charset=utf-8"}
	jsAsset := &cachedStaticAsset{name: "webapp.js", contentType: "application/javascript; charset=utf-8"}
	mux.Handle("/webapp.css", cssAsset)
	mux.Handle("/webapp.js", jsAsset)
	mux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		handleSignaling(w, r, routeConfig(cfg))
	})
	mux.HandleFunc("/api/files", func(w http.ResponseWriter, r *http.Request) {
		handleFilesAPI(w, r, routeConfig(cfg))
	})
	mux.HandleFunc("/api/upload", func(w http.ResponseWriter, r *http.Request) {
		handleFileUploadAPI(w, r, routeConfig(cfg))
	})
	mux.HandleFunc("/api/download", func(w http.ResponseWriter, r *http.Request) {
		handleFileDownloadAPI(w, r, routeConfig(cfg))
	})
	mux.HandleFunc("/api/delete", func(w http.ResponseWriter, r *http.Request) {
		handleFileDeleteAPI(w, r, routeConfig(cfg))
	})
	mux.HandleFunc("/api/clipboard/image", func(w http.ResponseWriter, r *http.Request) {
		handleClipboardImageAPI(w, r, routeConfig(cfg))
	})
	mux.HandleFunc("/api/clipboard/status", func(w http.ResponseWriter, r *http.Request) {
		handleClipboardStatusAPI(w, r, routeConfig(cfg))
	})
	mux.HandleFunc("/api/config", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			handleConfigGetAPI(w, r)
		case http.MethodPost:
			handleConfigSetAPI(w, r)
		default:
			http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		}
	})
	mux.HandleFunc("/api/auth/pin", handlePINChangeAPI)
	mux.HandleFunc("/api/windows", func(w http.ResponseWriter, r *http.Request) {
		handleWindowsListAPI(w, r, routeConfig(cfg))
	})
	mux.HandleFunc("/api/windows/thumbnail", func(w http.ResponseWriter, r *http.Request) {
		handleWindowThumbnailAPI(w, r, routeConfig(cfg))
	})
	mux.HandleFunc("/api/windows/action", func(w http.ResponseWriter, r *http.Request) {
		handleWindowActionAPI(w, r, routeConfig(cfg))
	})
	mux.HandleFunc("/cert.crt", handleTLSCertificateDownload)
	mux.HandleFunc("/api/tls/cert", handleTLSCertificateDownload)
	return securityHeadersMiddleware(mux)
}

func handleTLSCertificateDownload(w http.ResponseWriter, r *http.Request) {
	certPEM, err := GetTLSCertificatePEM()
	if err != nil {
		http.Error(w, "TLS certificate not available", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/x-x509-ca-cert")
	w.Header().Set("Content-Disposition", "attachment; filename=\"deskremote-ca.crt\"")
	w.Header().Set("X-DeskRemote-TLS-Model", "ca-v2")
	w.Header().Set("Cache-Control", "no-cache")
	w.Write(certPEM)
}
