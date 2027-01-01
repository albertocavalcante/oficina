package api

import (
	"net/http"
	"strings"
	"testing"
	"testing/fstest"
)

func TestDashboard(t *testing.T) {
	handler, _ := newTestServer(t)
	files := fstest.MapFS{
		"index.html":          {Data: []byte("<html>app</html>")},
		"_app/immutable/a.js": {Data: []byte("script")},
	}
	mux := dashboard(files)

	tests := []struct {
		path, want string
		code       int
	}{
		{"/", "<html>app</html>", http.StatusOK},
		{"/agents", "<html>app</html>", http.StatusOK},
		{"/jobs/abc123", "<html>app</html>", http.StatusOK},
		{"/jobs/", "<html>app</html>", http.StatusOK},
		{"/_app/immutable/a.js", "script", http.StatusOK},
		{"/_app/immutable/gone.js", "not found", http.StatusNotFound},
		{"/api/nope", "not found", http.StatusNotFound},
	}
	for _, tt := range tests {
		rec := doRequest(t, mux, http.MethodGet, tt.path, nil)
		if rec.Code != tt.code || !strings.Contains(rec.Body.String(), tt.want) {
			t.Errorf("GET %s = %d %q, want %d %q", tt.path, rec.Code, rec.Body, tt.code, tt.want)
		}
	}

	// The real server routes pages there, built or not, and API routes elsewhere.
	if rec := doRequest(t, handler, http.MethodGet, "/agents", nil); rec.Code != http.StatusOK && !strings.Contains(rec.Body.String(), "not built") {
		t.Errorf("GET /agents = %d %q", rec.Code, rec.Body)
	}
	if rec := doRequest(t, handler, http.MethodGet, "/api/jobs", nil); rec.Header().Get("Content-Type") != "application/json" {
		t.Errorf("GET /api/jobs is no longer the API: %d %q", rec.Code, rec.Body)
	}
}

func TestDashboardNotBuilt(t *testing.T) {
	rec := doRequest(t, dashboard(fstest.MapFS{".gitkeep": {}}), http.MethodGet, "/agents", nil)
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "not built") {
		t.Errorf("got %d %q", rec.Code, rec.Body)
	}
}
