package http

import (
	"io/fs"
	"mime"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"

	"hydrastream/web"
)

// HandleRedirectUI redirects /ui to /ui/ so relative module imports resolve deterministically.
func HandleRedirectUI(w http.ResponseWriter, r *http.Request) {
	http.Redirect(w, r, "/ui/", http.StatusMovedPermanently)
}

// HandleServeFavicon serves the embedded SVG icon on /favicon.ico and /favicon.svg to eliminate browser 404 noise.
func HandleServeFavicon(w http.ResponseWriter, r *http.Request) {
	localCandidate := filepath.Join("web", "hydra.svg")
	if raw, err := os.ReadFile(localCandidate); err == nil {
		w.Header().Set("Content-Type", "image/svg+xml")
		w.Header().Set("Cache-Control", "public, max-age=86400")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(raw)
		return
	}
	if raw, err := fs.ReadFile(web.Assets, "hydra.svg"); err == nil {
		w.Header().Set("Content-Type", "image/svg+xml")
		w.Header().Set("Cache-Control", "public, max-age=86400")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(raw)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// HandleServeUI serves the minimalist WebCodecs mosaic bench from local ./web (dev) or embedded web.Assets (.deb).
func HandleServeUI(w http.ResponseWriter, r *http.Request) {
	rel := strings.TrimPrefix(r.URL.Path, "/ui/")
	rel = strings.TrimPrefix(path.Clean("/"+rel), "/")
	if rel == "" || rel == "." {
		rel = "index.html"
	}
	if strings.Contains(rel, "..") {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}

	contentType := detectWebMIME(rel)
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "no-cache")

	// Prefer live filesystem in dev workspace if present; fall back to go:embed binary assets in production/.deb.
	localCandidate := filepath.Join("web", filepath.FromSlash(rel))
	if fi, err := os.Stat(localCandidate); err == nil && !fi.IsDir() {
		if raw, readErr := os.ReadFile(localCandidate); readErr == nil {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(raw)
			return
		}
	}

	raw, err := fs.ReadFile(web.Assets, rel)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(raw)
}

func detectWebMIME(rel string) string {
	ext := strings.ToLower(path.Ext(rel))
	switch ext {
	case ".html":
		return "text/html; charset=utf-8"
	case ".css":
		return "text/css; charset=utf-8"
	case ".js", ".mjs":
		return "application/javascript; charset=utf-8"
	case ".svg":
		return "image/svg+xml"
	case ".json":
		return "application/json; charset=utf-8"
	default:
		if m := mime.TypeByExtension(ext); m != "" {
			return m
		}
		return "application/octet-stream"
	}
}
