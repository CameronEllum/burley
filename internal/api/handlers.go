// Package api implements Burley's HTTP interface: a small JSON REST API for the
// vault plus embedded serving of the compiled frontend.
package api

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/user"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"burley/internal/demo"
	"burley/internal/vault"
)

const maxRequestBody = 64 << 20 // 64 MiB (Markdown files are capped in the vault)

// Options configures the HTTP handler.
type Options struct {
	// RipgrepAvailable is only used by the health endpoint for diagnostics.
	RipgrepAvailable bool
	// Root is the vault root, surfaced by /api/health.
	Root string
	// Version is the running binary's version (defaults to 0.0.0-dev).
	Version string
	// RepoURL and ReleaseAPI can be overridden (tests, forks).
	RepoURL    string
	ReleaseAPI string
	// Logger defaults to the standard logger.
	Logger *log.Logger
	// DebugAgents logs CLI invocations, stderr, and exit codes.
	DebugAgents bool
	// DemoMode is true when started with --demo.
	DemoMode bool
	// OnQuit is invoked (after a short delay) when POST /api/quit is called.
	// It is wired to the same graceful-shutdown path as SIGINT.
	OnQuit func()
}

// New returns the root HTTP handler serving both the API and the embedded
// frontend. staticFS should contain index.html at its root.
func New(v vault.Vault, staticFS fs.FS, opts Options) http.Handler {
	s := &server{vault: v, static: staticFS, opts: opts}
	if s.opts.Logger == nil {
		s.opts.Logger = log.Default()
	}
	if initialSettings, _, err := v.ReadSettings(context.Background()); err == nil && initialSettings.BackgroundScan {
		s.configureBackgroundScan(true)
	}
	s.initTreeWatcher()

	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/health", s.handleHealth)
	mux.HandleFunc("GET /api/demo/tree", s.handleDemoTree)
	mux.HandleFunc("GET /api/release", s.handleRelease)
	mux.HandleFunc("GET /api/tree", s.handleTree)
	mux.HandleFunc("POST /api/tree/cancel", s.handleCancelTreeScan)
	mux.HandleFunc("POST /api/tree/rescan", s.handleRescanFolder)
	mux.HandleFunc("POST /api/tree/watch", s.handleWatchTree)
	mux.HandleFunc("GET /api/file", s.handleGetFile)
	mux.HandleFunc("GET /api/file/assets", s.handleFileAssets)
	mux.HandleFunc("GET /api/download", s.handleDownloadFile)
	mux.HandleFunc("PUT /api/file", s.handlePutFile)
	mux.HandleFunc("POST /api/rename", s.handleRename)
	mux.HandleFunc("DELETE /api/file", s.handleDeleteFile)
	mux.HandleFunc("GET /api/asset", s.handleAsset)
	mux.HandleFunc("POST /api/asset", s.handleUploadAsset)
	mux.HandleFunc("GET /raw/", s.handleRawFile)
	mux.HandleFunc("GET /api/search", s.handleSearch)
	mux.HandleFunc("GET /api/favorites", s.handleGetFavorites)
	mux.HandleFunc("PUT /api/favorites", s.handlePutFavorites)
	mux.HandleFunc("GET /api/settings", s.handleGetSettings)
	mux.HandleFunc("PUT /api/settings", s.handlePutSettings)
	mux.HandleFunc("GET /api/recent", s.handleGetRecent)
	mux.HandleFunc("PUT /api/recent", s.handlePutRecent)
	mux.HandleFunc("GET /api/agents", s.handleAgents)
	mux.HandleFunc("POST /api/agent/test", s.handleAgentTest)
	mux.HandleFunc("GET /api/agent/models", s.handleAgentModels)
	mux.HandleFunc("POST /api/agent/chat", s.handleAgentChat)
	mux.HandleFunc("/api/quit", s.handleQuit)
	mux.HandleFunc("/", s.handleStatic)

	return withCommonHeaders(s.logRequests(mux))
}

type server struct {
	vault  vault.Vault
	static fs.FS
	opts   Options

	releaseMu    sync.Mutex
	releaseCache ReleaseInfo
	releaseAt    time.Time

	tree    treeState
	watcher *treeWatcher
}

// ---------------------------------------------------------------- middleware

func withCommonHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Frame-Options", "SAMEORIGIN")
		if strings.HasPrefix(r.URL.Path, "/api/") {
			h.Set("Cache-Control", "no-store")
		} else if strings.HasPrefix(r.URL.Path, "/raw/") {
			h.Set("Cache-Control", "no-store")
			h.Set("Content-Security-Policy", "frame-ancestors 'self'")
		} else {
			h.Set("Content-Security-Policy",
				"default-src 'self'; "+
					"script-src 'self' 'unsafe-eval'; "+
					"style-src 'self' 'unsafe-inline'; "+
					"img-src 'self' data: blob: https:; "+
					"font-src 'self' data: https:; "+
					"connect-src 'self' https: blob:; "+
					"worker-src 'self' blob:; "+
					"child-src 'self' blob:; "+
					"object-src 'none'; base-uri 'self'; frame-ancestors 'self'")
		}
		next.ServeHTTP(w, r)
	})
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

func (s *server) logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: 200}
		next.ServeHTTP(rec, r)
		s.opts.Logger.Printf("%s %s -> %d (%s)", r.Method, r.URL.RequestURI(), rec.status, time.Since(start).Round(time.Millisecond))
	})
}

// --------------------------------------------------------------------- utils

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		log.Printf("write json: %v", err)
	}
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// vaultError maps vault errors to HTTP status codes.
func vaultError(w http.ResponseWriter, err error) {
	var conflict *vault.ConflictError
	switch {
	case errors.As(err, &conflict):
		writeJSON(w, http.StatusConflict, conflict.Current)
	case errors.Is(err, vault.ErrForbidden):
		writeError(w, http.StatusForbidden, "path is outside the vault root")
	case errors.Is(err, vault.ErrInvalidPath):
		writeError(w, http.StatusBadRequest, "invalid path")
	case errors.Is(err, vault.ErrNotFound):
		writeError(w, http.StatusNotFound, "not found")
	case errors.Is(err, vault.ErrExists):
		writeError(w, http.StatusConflict, "target already exists")
	case errors.Is(err, vault.ErrTooLarge):
		writeError(w, http.StatusRequestEntityTooLarge, "file is too large")
	case errors.Is(err, vault.ErrUnsupportedMedia):
		writeError(w, http.StatusUnsupportedMediaType, "unsupported media type")
	default:
		log.Printf("vault error: %v", err)
		writeError(w, http.StatusInternalServerError, "internal error")
	}
}

// ---------------------------------------------------------------- API routes

func currentUsername() string {
	u, err := user.Current()
	if err != nil || u == nil {
		return ""
	}
	name := strings.TrimSpace(u.Username)
	if idx := strings.LastIndex(name, "\\"); idx >= 0 {
		name = name[idx+1:]
	}
	return strings.TrimSpace(name)
}

func currentHomeDir() string {
	dir, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return dir
}

func (s *server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"status":   "ok",
		"root":     s.opts.Root,
		"home":     currentHomeDir(),
		"ripgrep":  s.opts.RipgrepAvailable,
		"version":  s.currentVersion(),
		"repo":     s.repoURL(),
		"user":     currentUsername(),
		"demoMode": s.opts.DemoMode,
	})
}

func (s *server) handleDemoTree(w http.ResponseWriter, r *http.Request) {
	tree, files := demo.Tree()
	writeJSON(w, http.StatusOK, map[string]any{
		"root":      "Built-in Demo",
		"tree":      tree,
		"files":     files,
		"done":      true,
		"favorites": []string{"_demo/welcome.md"},
		"groups": []vault.FavoriteGroup{
			{Name: "Visualizations", Items: []string{"_demo/notes/plotly-charts.md", "_demo/notes/mermaid.md", "_demo/notes/live-data-tables.md"}},
			{Name: "Writing & Math", Items: []string{"_demo/notes/feature-tour.md", "_demo/notes/equations.md"}},
		},
	})
}

func (s *server) handleGetFile(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Query().Get("path")
	if demo.IsVirtualPath(p) {
		data, err := demo.Read(p)
		if err != nil {
			vaultError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, data)
		return
	}
	data, err := s.vault.Read(r.Context(), p)
	if err != nil {
		if errors.Is(err, vault.ErrNotFound) {
			s.deleteTreeEntries(p)
		}
		vaultError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, data)
}

func (s *server) handleFileAssets(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Query().Get("path")
	if demo.IsVirtualPath(p) {
		writeJSON(w, http.StatusOK, map[string]any{
			"path":      p,
			"assets":    []string{},
			"hasAssets": false,
			"stamp":     "demo",
		})
		return
	}
	assets, err := s.vault.NoteAssets(r.Context(), p)
	if err != nil {
		vaultError(w, err)
		return
	}
	if assets == nil {
		assets = []string{}
	}
	stamp := ""
	if stamper, ok := s.vault.(interface {
		AssetsStamp(context.Context, []string) string
	}); ok {
		stamp = stamper.AssetsStamp(r.Context(), assets)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"path":      p,
		"assets":    assets,
		"hasAssets": len(assets) > 0,
		"stamp":     stamp,
	})
}

func sanitizeDownloadFilename(name string) string {
	name = strings.ReplaceAll(name, `"`, "_")
	name = strings.ReplaceAll(name, "\r", "")
	name = strings.ReplaceAll(name, "\n", "")
	if name == "" {
		return "note.md"
	}
	return name
}

func (s *server) handleDownloadFile(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Query().Get("path")
	withAssets := r.URL.Query().Get("assets")
	includeAssets := withAssets == "1" || strings.EqualFold(withAssets, "true")

	data, err := s.vault.Read(r.Context(), p)
	if err != nil {
		if errors.Is(err, vault.ErrInvalidPath) && !includeAssets {
			if rawVault, ok := s.vault.(interface {
				OpenRaw(context.Context, string) (*os.File, os.FileInfo, string, error)
			}); ok {
				f, info, clean, rawErr := rawVault.OpenRaw(r.Context(), p)
				if rawErr != nil {
					if errors.Is(rawErr, vault.ErrNotFound) {
						s.deleteTreeEntries(p)
					}
					vaultError(w, rawErr)
					return
				}
				defer f.Close()
				base := path.Base(clean)
				contentType := mime.TypeByExtension(path.Ext(clean))
				if contentType == "" {
					contentType = "application/octet-stream"
				}
				w.Header().Set("Content-Type", contentType)
				w.Header().Set("X-Content-Type-Options", "nosniff")
				w.Header().Set("Content-Disposition", `attachment; filename="`+sanitizeDownloadFilename(base)+`"`)
				http.ServeContent(w, r, base, info.ModTime(), f)
				return
			}
		}
		if errors.Is(err, vault.ErrNotFound) {
			s.deleteTreeEntries(p)
		}
		vaultError(w, err)
		return
	}

	base := path.Base(data.Path)
	if !includeAssets {
		w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
		w.Header().Set("Content-Disposition", `attachment; filename="`+sanitizeDownloadFilename(base)+`"`)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(data.Content))
		return
	}

	assetPaths, err := s.vault.NoteAssets(r.Context(), data.Path)
	if err != nil {
		vaultError(w, err)
		return
	}

	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)

	addZipFile := func(name string, content []byte) error {
		fw, err := zw.Create(name)
		if err != nil {
			return err
		}
		_, err = fw.Write(content)
		return err
	}

	if err := addZipFile(base, []byte(data.Content)); err != nil {
		writeError(w, http.StatusInternalServerError, "could not write archive")
		return
	}

	noteDir := path.Dir(data.Path)
	usedZipNames := map[string]struct{}{base: {}}
	for _, assetRel := range assetPaths {
		raw, _, readErr := s.vault.ReadAsset(r.Context(), assetRel)
		if readErr != nil {
			continue
		}
		zipRel := assetRel
		if noteDir != "." && noteDir != "" {
			if strings.HasPrefix(assetRel, noteDir+"/") {
				zipRel = strings.TrimPrefix(assetRel, noteDir+"/")
			} else {
				zipRel = path.Join("assets", path.Base(assetRel))
			}
		}
		if _, exists := usedZipNames[zipRel]; exists {
			zipRel = path.Join("assets", path.Base(assetRel))
		}
		usedZipNames[zipRel] = struct{}{}
		if err := addZipFile(zipRel, raw); err != nil {
			writeError(w, http.StatusInternalServerError, "could not write archive")
			return
		}
	}

	if err := zw.Close(); err != nil {
		writeError(w, http.StatusInternalServerError, "could not finalize archive")
		return
	}

	stem := strings.TrimSuffix(base, path.Ext(base))
	if stem == "" {
		stem = "note"
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", `attachment; filename="`+sanitizeDownloadFilename(stem+".zip")+`"`)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf.Bytes())
}

func (s *server) handlePutFile(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBody)
	var req struct {
		Path         string  `json:"path"`
		Content      string  `json:"content"`
		ExpectedHash *string `json:"expectedHash"`
	}
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return
	}
	if req.Path == "" {
		writeError(w, http.StatusBadRequest, "path is required")
		return
	}
	if demo.IsVirtualPath(req.Path) {
		writeError(w, http.StatusForbidden, "built-in demo is read-only")
		return
	}
	expected := ""
	if req.ExpectedHash != nil {
		expected = *req.ExpectedHash
	}
	data, err := s.vault.Write(r.Context(), req.Path, []byte(req.Content), expected)
	if err != nil {
		vaultError(w, err)
		return
	}
	s.invalidateTree()
	writeJSON(w, http.StatusOK, data)
}

func (s *server) handleRename(w http.ResponseWriter, r *http.Request) {
	var body struct {
		From string `json:"from"`
		To   string `json:"to"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64*1024))
	if err := dec.Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json body")
		return
	}
	if err := s.vault.Rename(r.Context(), body.From, body.To); err != nil {
		vaultError(w, err)
		return
	}
	s.renameTreeEntries(body.From, body.To)
	writeJSON(w, http.StatusOK, map[string]string{"from": body.From, "to": body.To})
}

func (s *server) handleDeleteFile(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Query().Get("path")
	if err := s.vault.Delete(r.Context(), p); err != nil {
		vaultError(w, err)
		return
	}
	s.deleteTreeEntries(p)
	writeJSON(w, http.StatusOK, map[string]string{"deleted": p})
}

func (s *server) handleUploadAsset(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 33<<20)
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		writeError(w, http.StatusBadRequest, "invalid upload: "+err.Error())
		return
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		writeError(w, http.StatusBadRequest, "missing file field")
		return
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, 33<<20))
	if err != nil {
		writeError(w, http.StatusBadRequest, "could not read upload")
		return
	}
	notePath := r.URL.Query().Get("path")
	relative, err := s.vault.SaveAsset(r.Context(), notePath, header.Filename, data, http.DetectContentType(data))
	if err != nil {
		vaultError(w, err)
		return
	}
	noteDir := path.Dir(notePath)
	ref := relative
	if noteDir != "." && noteDir != "/" {
		ref = strings.TrimPrefix(relative, path.Clean(noteDir)+"/")
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"path": relative,
		"ref":  ref,
		"url":  "/api/asset?path=" + url.QueryEscape(relative),
		"size": len(data),
	})
}

func (s *server) handleAsset(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Query().Get("path")
	var b []byte
	var mimeType string
	var err error
	if demo.IsVirtualPath(p) {
		b, err = demo.ReadAsset(p)
		if err == nil {
			mimeType = mime.TypeByExtension(path.Ext(p))
			if mimeType == "" {
				mimeType = http.DetectContentType(b)
			}
		}
	} else {
		b, mimeType, err = s.vault.ReadAsset(r.Context(), p)
	}
	if err != nil {
		vaultError(w, err)
		return
	}
	h := w.Header()
	h.Set("Content-Type", mimeType)
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; sandbox")
	h.Set("Cache-Control", "no-cache")
	h.Set("Content-Length", strconv.Itoa(len(b)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(b)
	}
}

func (s *server) handleRawFile(w http.ResponseWriter, r *http.Request) {
	relPath := strings.TrimPrefix(r.URL.Path, "/raw/")
	reader, ok := s.vault.(interface {
		ReadRaw(context.Context, string) ([]byte, string, error)
	})
	if !ok {
		writeError(w, http.StatusNotFound, "raw file serving not supported")
		return
	}
	b, mimeType, err := reader.ReadRaw(r.Context(), relPath)
	if err != nil {
		vaultError(w, err)
		return
	}
	h := w.Header()
	h.Set("Content-Type", mimeType)
	h.Set("Content-Length", strconv.Itoa(len(b)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(b)
	}
}

func (s *server) handleSearch(w http.ResponseWriter, r *http.Request) {	q := r.URL.Query().Get("q")
	if strings.TrimSpace(q) == "" {
		writeJSON(w, http.StatusOK, []vault.SearchMatch{})
		return
	}
	max := 100
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 500 {
			max = n
		}
	}
	matches, err := s.vault.SearchContent(r.Context(), q, max)
	if err != nil {
		vaultError(w, err)
		return
	}
	if matches == nil {
		matches = []vault.SearchMatch{}
	}
	writeJSON(w, http.StatusOK, matches)
}

// -------------------------------------------------------------- favorites

func (s *server) handleGetFavorites(w http.ResponseWriter, r *http.Request) {
	if dv, ok := s.vault.(interface {
		ReadFavoritesData(context.Context) (vault.FavoritesData, error)
	}); ok {
		data, err := dv.ReadFavoritesData(r.Context())
		if err != nil {
			vaultError(w, err)
			return
		}
		if data.Favorites == nil {
			data.Favorites = []string{}
		}
		if data.Groups == nil {
			data.Groups = []vault.FavoriteGroup{}
		}
		writeJSON(w, http.StatusOK, data)
		return
	}
	favorites, err := s.vault.ReadFavorites(r.Context())
	if err != nil {
		vaultError(w, err)
		return
	}
	if favorites == nil {
		favorites = []string{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"favorites": favorites, "groups": []vault.FavoriteGroup{}})
}

func (s *server) handlePutFavorites(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	var req struct {
		Favorites []string              `json:"favorites"`
		Groups    []vault.FavoriteGroup `json:"groups"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return
	}
	if req.Favorites == nil {
		req.Favorites = []string{}
	}
	if dv, ok := s.vault.(interface {
		ReadFavoritesData(context.Context) (vault.FavoritesData, error)
		WriteFavoritesData(context.Context, vault.FavoritesData) error
	}); ok {
		groups := req.Groups
		if groups == nil {
			if existing, err := dv.ReadFavoritesData(r.Context()); err == nil {
				groups = existing.Groups
			}
		}
		if groups == nil {
			groups = []vault.FavoriteGroup{}
		}
		if err := dv.WriteFavoritesData(r.Context(), vault.FavoritesData{
			Favorites: req.Favorites,
			Groups:    groups,
		}); err != nil {
			vaultError(w, err)
			return
		}
		data, err := dv.ReadFavoritesData(r.Context())
		if err != nil {
			vaultError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, data)
		return
	}
	if err := s.vault.WriteFavorites(r.Context(), req.Favorites); err != nil {
		vaultError(w, err)
		return
	}
	// Return the canonical, de-duplicated list.
	favorites, err := s.vault.ReadFavorites(r.Context())
	if err != nil {
		vaultError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"favorites": favorites, "groups": []vault.FavoriteGroup{}})
}

// ---------------------------------------------------------------- settings

func (s *server) handleGetSettings(w http.ResponseWriter, r *http.Request) {
	settings, exists, err := s.vault.ReadSettings(r.Context())
	if err != nil {
		vaultError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"settings": settings, "exists": exists})
}

// ------------------------------------------------------------------ recent

func (s *server) handleGetRecent(w http.ResponseWriter, r *http.Request) {
	recent, err := s.vault.ReadRecent(r.Context())
	if err != nil {
		vaultError(w, err)
		return
	}
	if recent == nil {
		recent = []string{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"recent": recent})
}

func (s *server) handlePutRecent(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	var req struct {
		Recent []string `json:"recent"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return
	}
	if req.Recent == nil {
		req.Recent = []string{}
	}
	if err := s.vault.WriteRecent(r.Context(), req.Recent); err != nil {
		vaultError(w, err)
		return
	}
	recent, err := s.vault.ReadRecent(r.Context())
	if err != nil {
		vaultError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"recent": recent})
}

func (s *server) handlePutSettings(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	var req vault.Settings
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return
	}
	prev, _, _ := s.vault.ReadSettings(r.Context())
	if err := s.vault.WriteSettings(r.Context(), req); err != nil {
		vaultError(w, err)
		return
	}
	settings, exists, err := s.vault.ReadSettings(r.Context())
	if err != nil {
		vaultError(w, err)
		return
	}
	if !sameStringSlice(prev.FileTypes, settings.FileTypes) {
		s.invalidateTree()
	}
	if prev.BackgroundScan != settings.BackgroundScan {
		s.configureBackgroundScan(settings.BackgroundScan)
	}
	writeJSON(w, http.StatusOK, map[string]any{"settings": settings, "exists": exists})
}

func sameStringSlice(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// ------------------------------------------------------------- file lifecycle
// remoteIP extracts the client IP from a request's RemoteAddr.
func remoteIP(r *http.Request) net.IP {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	return net.ParseIP(host)
}

// handleQuit stops the server. It is restricted to loopback clients so that a
// server deliberately bound to a LAN address cannot be killed remotely.
func (s *server) handleQuit(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if ip := remoteIP(r); ip == nil || !ip.IsLoopback() {
		writeError(w, http.StatusForbidden, "quit is only allowed from the local machine")
		return
	}
	if s.opts.OnQuit == nil {
		writeError(w, http.StatusNotImplemented, "quit is not enabled")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "shutting_down"})
	onQuit := s.opts.OnQuit
	go func() {
		// Give the response time to reach the browser before the listener closes.
		time.Sleep(250 * time.Millisecond)
		onQuit()
	}()
}

// ------------------------------------------------------------- static assets

func (s *server) handleStatic(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/api/") {
		writeError(w, http.StatusNotFound, "unknown API endpoint")
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	upath := strings.TrimPrefix(path.Clean("/"+r.URL.Path), "/")
	if upath == "" {
		upath = "index.html"
	}

	if data, ok := s.readStatic(upath); ok {
		s.serveStatic(w, r, upath, data)
		return
	}
	// SPA fallback: unknown paths render the app shell.
	if data, ok := s.readStatic("index.html"); ok {
		s.serveStatic(w, r, "index.html", data)
		return
	}
	http.NotFound(w, r)
}

func (s *server) readStatic(name string) ([]byte, bool) {
	if s.static == nil {
		return nil, false
	}
	f, err := s.static.Open(name)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || info.IsDir() {
		return nil, false
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, false
	}
	return data, true
}

func (s *server) serveStatic(w http.ResponseWriter, r *http.Request, name string, data []byte) {
	ext := strings.ToLower(path.Ext(name))
	ct := mime.TypeByExtension(ext)
	switch ext {
	case ".js", ".mjs":
		ct = "text/javascript; charset=utf-8"
	case ".css":
		ct = "text/css; charset=utf-8"
	case ".html":
		ct = "text/html; charset=utf-8"
	case ".svg":
		ct = "image/svg+xml"
	case ".woff2":
		ct = "font/woff2"
	case ".woff":
		ct = "font/woff"
	}
	if ct == "" {
		ct = "application/octet-stream"
	}
	w.Header().Set("Content-Type", ct)
	if name == "index.html" {
		w.Header().Set("Cache-Control", "no-cache")
	} else {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(data)
	}
}
