package api

import (
	"bytes"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"strings"
)

var spaAssetExtensions = map[string]bool{
	".js":    true,
	".mjs":   true,
	".css":   true,
	".map":   true,
	".png":   true,
	".jpg":   true,
	".jpeg":  true,
	".gif":   true,
	".webp":  true,
	".svg":   true,
	".ico":   true,
	".woff":  true,
	".woff2": true,
	".ttf":   true,
	".json":  true,
	".txt":   true,
	".wasm":  true,
}

// NewConsoleSPAHandler serves built Console static assets from fsys and falls back
// to index.html for client-side SPA routes while returning 404 for missing assets.
func NewConsoleSPAHandler(fsys fs.FS) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		cleaned := path.Clean("/" + r.URL.Path)
		rel := strings.TrimPrefix(cleaned, "/")

		if rel != "" && rel != "index.html" && fs.ValidPath(rel) {
			if info, err := fs.Stat(fsys, rel); err == nil && !info.IsDir() {
				if strings.HasPrefix(rel, "assets/") {
					w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
				} else {
					w.Header().Set("Cache-Control", "no-cache")
				}
				if ct := mime.TypeByExtension(path.Ext(rel)); ct != "" {
					w.Header().Set("Content-Type", ct)
				}
				serveFSFile(w, r, fsys, rel, info)
				return
			}
		}

		ext := strings.ToLower(path.Ext(rel))
		if spaAssetExtensions[ext] || strings.HasPrefix(rel, "assets/") {
			http.NotFound(w, r)
			return
		}

		info, err := fs.Stat(fsys, "index.html")
		if err != nil || info.IsDir() {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		serveFSFile(w, r, fsys, "index.html", info)
	})
}

func serveFSFile(w http.ResponseWriter, r *http.Request, fsys fs.FS, name string, info fs.FileInfo) {
	f, err := fsys.Open(name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()

	if rs, ok := f.(io.ReadSeeker); ok {
		http.ServeContent(w, r, info.Name(), info.ModTime(), rs)
		return
	}
	data, err := io.ReadAll(f)
	if err != nil {
		http.Error(w, "failed to read asset", http.StatusInternalServerError)
		return
	}
	http.ServeContent(w, r, info.Name(), info.ModTime(), bytes.NewReader(data))
}
