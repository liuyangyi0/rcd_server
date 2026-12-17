// Package webassets exposes the production web console for embedding in the
// single RCD Manager executable.
package webassets

import (
	"embed"
	"io/fs"
	"net/http"
	"path"
	"strings"
)

// content is populated by `npm run build`. The checked-in placeholder keeps a
// clean checkout compilable, but a production build must contain index.html.
//
//go:embed dist/*
var content embed.FS

// FS returns the Vite production output with the dist prefix removed.
func FS() fs.FS {
	assets, err := fs.Sub(content, "dist")
	if err != nil {
		panic("webassets: cannot open embedded dist directory: " + err.Error())
	}
	return assets
}

// Handler serves the embedded console. Directory listings are blocked, root
// serves index.html with no-cache, and fingerprinted /assets/ files are cached
// as immutable.
func Handler() http.Handler {
	assets := FS()
	fileServer := http.FileServer(http.FS(assets))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
			return
		}
		if r.URL.Path != "/" && strings.HasSuffix(r.URL.Path, "/") {
			http.NotFound(w, r)
			return
		}
		cleaned := path.Clean("/" + r.URL.Path)
		trimmed := strings.TrimPrefix(cleaned, "/")
		if trimmed == "" {
			if _, err := fs.Stat(assets, "index.html"); err != nil {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Cache-Control", "no-cache")
			fileServer.ServeHTTP(w, r)
			return
		}
		info, err := fs.Stat(assets, trimmed)
		if err != nil || info.IsDir() {
			http.NotFound(w, r)
			return
		}
		if trimmed == "index.html" {
			w.Header().Set("Cache-Control", "no-cache")
		} else if strings.HasPrefix(trimmed, "assets/") {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		}
		fileServer.ServeHTTP(w, r)
	})
}
