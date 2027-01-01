package api

import (
	"io/fs"
	"net/http"
	"path"
	"strings"
)

// dashboard serves the single-page app in files. Any path that is not a file
// gets index.html, so that the app's own routes load directly and on reload.
func dashboard(files fs.FS) http.Handler {
	static := http.FileServerFS(files)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(path.Clean(r.URL.Path), "/")
		if info, err := fs.Stat(files, name); err == nil && !info.IsDir() && name != "index.html" {
			static.ServeHTTP(w, r)
			return
		}
		// An unknown API path or build asset is not a page.
		if name == "api" || strings.HasPrefix(name, "api/") || strings.HasPrefix(name, "_app/") {
			http.NotFound(w, r)
			return
		}
		if _, err := fs.Stat(files, "index.html"); err != nil {
			http.Error(w, "the dashboard was not built into this server: run `just build-all`", http.StatusNotFound)
			return
		}
		root := r.Clone(r.Context())
		root.URL.Path = "/"
		static.ServeHTTP(w, root)
	})
}
