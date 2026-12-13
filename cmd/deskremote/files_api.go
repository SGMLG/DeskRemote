package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// FileItem represents a single file or directory item for the client explorer.
type FileItem struct {
	Name      string `json:"name"`
	Path      string `json:"path"`
	Size      int64  `json:"size"`
	ModTime   int64  `json:"mod_time"`
	IsDir     bool   `json:"is_dir"`
	Extension string `json:"extension"`
}

// DirectoryListing contains the contents of a directory and quick navigation bookmarks.
type DirectoryListing struct {
	CurrentPath string            `json:"current_path"`
	ParentPath  string            `json:"parent_path"`
	QuickAccess map[string]string `json:"quick_access"`
	Drives      []string          `json:"drives"`
	Items       []FileItem        `json:"items"`
}

// checkPINAuth requires a server-issued, expiring session token. PINs are accepted only by WebSocket sign-in.
func checkPINAuth(r *http.Request, _ string) bool {
	return validSessionToken(r.Header.Get("X-PIN"))
}

// getQuickAccessPaths returns standard Windows user directories.
func getQuickAccessPaths() map[string]string {
	userProfile := os.Getenv("USERPROFILE")
	if userProfile == "" {
		userProfile = os.Getenv("HOME")
	}
	if userProfile == "" {
		userProfile = "."
	}

	downloads := filepath.Join(userProfile, "Downloads")
	desktop := filepath.Join(userProfile, "Desktop")
	documents := filepath.Join(userProfile, "Documents")

	res := make(map[string]string)
	if fi, err := os.Stat(downloads); err == nil && fi.IsDir() {
		res["Загрузки"] = downloads
	}
	if fi, err := os.Stat(desktop); err == nil && fi.IsDir() {
		res["Рабочий стол"] = desktop
	}
	if fi, err := os.Stat(documents); err == nil && fi.IsDir() {
		res["Документы"] = documents
	}
	return res
}

// getAvailableDrives returns available drive root paths on Windows (C:\, D:\, etc.).
func getAvailableDrives() []string {
	var drives []string
	for l := 'A'; l <= 'Z'; l++ {
		root := string(l) + `:\`
		if _, err := os.Stat(root); err == nil {
			drives = append(drives, root)
		}
	}
	if len(drives) == 0 {
		drives = append(drives, `C:\`)
	}
	return drives
}

// resolveSafePath validates and normalizes an input directory path.
func resolveSafePath(inputPath string) string {
	if inputPath == "" {
		userProfile := os.Getenv("USERPROFILE")
		downloads := filepath.Join(userProfile, "Downloads")
		if fi, err := os.Stat(downloads); err == nil && fi.IsDir() {
			return downloads
		}
		return `C:\`
	}
	cleaned := filepath.Clean(inputPath)
	return cleaned
}

func configuredFileRoots(configured []string) []string {
	roots := append([]string(nil), configured...)
	if len(roots) == 0 {
		roots = make([]string, 0, 3)
		profile := os.Getenv("USERPROFILE")
		if profile == "" {
			profile = os.Getenv("HOME")
		}
		for _, name := range []string{"Downloads", "Desktop", "Documents"} {
			roots = append(roots, filepath.Join(profile, name))
		}
	}
	valid := roots[:0]
	for _, root := range roots {
		abs, err := filepath.Abs(filepath.Clean(os.ExpandEnv(strings.TrimSpace(root))))
		if err != nil {
			continue
		}
		if resolved, err := filepath.EvalSymlinks(abs); err == nil {
			abs = resolved
		}
		if fi, err := os.Stat(abs); err == nil && fi.IsDir() {
			valid = append(valid, abs)
		}
	}
	return valid
}

func resolveFileAccessPath(input string, roots []string) (string, error) {
	roots = configuredFileRoots(roots)
	if len(roots) == 0 {
		return "", fmt.Errorf("нет доступных папок; задайте file_access_roots в config.json")
	}
	if strings.TrimSpace(input) == "" {
		return roots[0], nil
	}
	target, err := filepath.Abs(filepath.Clean(input))
	if err != nil {
		return "", err
	}
	resolved := target
	if real, err := filepath.EvalSymlinks(target); err == nil {
		resolved = real
	}
	for _, root := range roots {
		rootReal := root
		if real, err := filepath.EvalSymlinks(root); err == nil {
			rootReal = real
		}
		rel, err := filepath.Rel(rootReal, resolved)
		if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel) {
			return target, nil
		}
	}
	return "", fmt.Errorf("путь находится вне разрешённых папок")
}

// ListDirectoryContents returns a directory listing with metadata for all files and folders.
func ListDirectoryContents(reqPath string) (*DirectoryListing, error) {
	target := resolveSafePath(reqPath)
	fi, err := os.Stat(target)
	if err != nil {
		return nil, fmt.Errorf("path not accessible: %w", err)
	}
	if !fi.IsDir() {
		target = filepath.Dir(target)
	}

	entries, err := os.ReadDir(target)
	if err != nil {
		return nil, fmt.Errorf("failed to read directory: %w", err)
	}

	var items []FileItem
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil {
			continue
		}
		name := entry.Name()
		// Hide Windows system / hidden files
		if strings.HasPrefix(name, "$") || strings.EqualFold(name, "desktop.ini") || strings.EqualFold(name, "thumbs.db") {
			continue
		}

		itemPath := filepath.Join(target, name)
		ext := strings.ToLower(filepath.Ext(name))
		items = append(items, FileItem{
			Name:      name,
			Path:      itemPath,
			Size:      info.Size(),
			ModTime:   info.ModTime().Unix(),
			IsDir:     entry.IsDir(),
			Extension: ext,
		})
	}

	parent := filepath.Dir(target)
	if parent == target {
		parent = ""
	}

	return &DirectoryListing{
		CurrentPath: target,
		ParentPath:  parent,
		QuickAccess: getQuickAccessPaths(),
		Drives:      getAvailableDrives(),
		Items:       items,
	}, nil
}

// handleFilesAPI lists directory contents or drive letters.
func handleFilesAPI(w http.ResponseWriter, r *http.Request, cfg Config) {
	if !checkPINAuth(r, cfg.PIN) {
		http.Error(w, `{"error":"Unauthorized"}`, http.StatusUnauthorized)
		return
	}

	path, err := resolveFileAccessPath(r.URL.Query().Get("path"), cfg.FileAccessRoots)
	if err != nil {
		http.Error(w, fmt.Sprintf(`{"error":%q}`, err.Error()), http.StatusForbidden)
		return
	}
	listing, err := ListDirectoryContents(path)
	if err != nil {
		http.Error(w, fmt.Sprintf(`{"error":%q}`, err.Error()), http.StatusBadRequest)
		return
	}
	allowedRoots := configuredFileRoots(cfg.FileAccessRoots)
	listing.Drives = allowedRoots
	listing.QuickAccess = make(map[string]string, len(allowedRoots))
	for _, root := range allowedRoots {
		listing.QuickAccess[filepath.Base(root)] = root
	}
	for _, root := range allowedRoots {
		if strings.EqualFold(filepath.Clean(path), filepath.Clean(root)) {
			listing.ParentPath = ""
			break
		}
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(listing)
}

// handleFileUploadAPI handles multipart file uploads directly to target directory.
func handleFileUploadAPI(w http.ResponseWriter, r *http.Request, cfg Config) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	if !checkPINAuth(r, cfg.PIN) {
		http.Error(w, `{"error":"Unauthorized"}`, http.StatusUnauthorized)
		return
	}

	const maxUploadBytes = 64 << 20
	r.Body = http.MaxBytesReader(w, r.Body, maxUploadBytes+(1<<20))
	if err := r.ParseMultipartForm(maxUploadBytes); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			http.Error(w, `{"error":"Upload exceeds the 64 MiB request limit"}`, http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, fmt.Sprintf(`{"error":"Form parse error: %v"}`, err), http.StatusBadRequest)
		return
	}
	if r.MultipartForm != nil {
		defer r.MultipartForm.RemoveAll()
	}

	targetDir, pathErr := resolveFileAccessPath(r.FormValue("target_path"), cfg.FileAccessRoots)
	if pathErr != nil {
		http.Error(w, `{"error":"Target folder is outside allowed roots"}`, http.StatusForbidden)
		return
	}
	if fi, err := os.Stat(targetDir); err != nil || !fi.IsDir() {
		http.Error(w, `{"error":"Target folder is unavailable"}`, http.StatusBadRequest)
		return
	}

	form := r.MultipartForm
	files := form.File["files"]
	if len(files) == 0 {
		files = form.File["file"]
	}
	if len(files) == 0 {
		http.Error(w, `{"error":"No files uploaded"}`, http.StatusBadRequest)
		return
	}

	type UploadResult struct {
		Name string `json:"name"`
		Path string `json:"path"`
		Size int64  `json:"size"`
	}
	var results []UploadResult

	for _, fileHeader := range files {
		func() {
			src, err := fileHeader.Open()
			if err != nil {
				logToFile(fmt.Sprintf("[FileTransfer] Ошибка открытия загруженного файла %s: %v", fileHeader.Filename, err))
				return
			}
			defer src.Close()

			baseName := filepath.Base(fileHeader.Filename)
			ext := filepath.Ext(baseName)
			nameOnly := strings.TrimSuffix(baseName, ext)
			destPath := filepath.Join(targetDir, baseName)
			dst, err := os.OpenFile(destPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
			for attempt := 1; errors.Is(err, os.ErrExist) && attempt <= 8; attempt++ {
				destPath = filepath.Join(targetDir, fmt.Sprintf("%s_%d_%d%s", nameOnly, time.Now().UnixNano(), attempt, ext))
				dst, err = os.OpenFile(destPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
			}
			if err != nil {
				logToFile(fmt.Sprintf("[FileTransfer] Ошибка создания файла назначения %s: %v", destPath, err))
				return
			}
			defer dst.Close()

			copied, err := io.Copy(dst, io.LimitReader(src, maxUploadBytes+1))
			if err != nil {
				_ = os.Remove(destPath)
				logToFile(fmt.Sprintf("[FileTransfer] Ошибка копирования содержимого в %s: %v", destPath, err))
				return
			}
			if copied > maxUploadBytes {
				_ = os.Remove(destPath)
				logToFile("[FileTransfer] Отклонён файл больше 64 MiB")
				return
			}

			results = append(results, UploadResult{
				Name: filepath.Base(destPath),
				Path: destPath,
				Size: copied,
			})
			logToFile(fmt.Sprintf("[FileTransfer] Файл %s (%d байт) успешно загружен в %s", baseName, copied, destPath))
		}()
	}

	if len(results) == 0 && len(files) > 0 {
		http.Error(w, `{"error":"Failed to save uploaded files"}`, http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"success": true,
		"target":  targetDir,
		"files":   results,
	})
}

// handleFileDownloadAPI streams a requested file with attachment headers.
func handleFileDownloadAPI(w http.ResponseWriter, r *http.Request, cfg Config) {
	if !checkPINAuth(r, cfg.PIN) {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	filePath, err := resolveFileAccessPath(r.URL.Query().Get("path"), cfg.FileAccessRoots)
	if err != nil {
		http.Error(w, "Path outside allowed roots", http.StatusForbidden)
		return
	}
	fi, err := os.Stat(filePath)
	if err != nil || fi.IsDir() {
		http.Error(w, "File not found", http.StatusNotFound)
		return
	}

	fileName := filepath.Base(filePath)
	contentDisposition := mime.FormatMediaType("attachment", map[string]string{"filename": fileName})
	w.Header().Set("Content-Disposition", contentDisposition)
	w.Header().Set("Content-Type", "application/octet-stream")
	http.ServeFile(w, r, filePath)
}

// handleFileDeleteAPI removes a file from the server.
func handleFileDeleteAPI(w http.ResponseWriter, r *http.Request, cfg Config) {
	if r.Method != http.MethodDelete && r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	if !checkPINAuth(r, cfg.PIN) {
		http.Error(w, `{"error":"Unauthorized"}`, http.StatusUnauthorized)
		return
	}

	filePath, err := resolveFileAccessPath(r.URL.Query().Get("path"), cfg.FileAccessRoots)
	if err != nil {
		http.Error(w, `{"error":"Path outside allowed roots"}`, http.StatusForbidden)
		return
	}
	if filepath.Clean(filePath) == filepath.Clean(filepath.Dir(filePath)) {
		http.Error(w, `{"error":"Cannot delete root folder"}`, http.StatusBadRequest)
		return
	}
	for _, root := range configuredFileRoots(cfg.FileAccessRoots) {
		if strings.EqualFold(filepath.Clean(root), filepath.Clean(filePath)) {
			http.Error(w, `{"error":"Cannot delete an allowed root folder"}`, http.StatusBadRequest)
			return
		}
	}

	if err := os.Remove(filePath); err != nil {
		http.Error(w, fmt.Sprintf(`{"error":"Delete failed: %v"}`, err), http.StatusInternalServerError)
		return
	}

	logToFile(fmt.Sprintf("[FileTransfer] Удален файл: %s", filePath))
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{"success": true})
}
