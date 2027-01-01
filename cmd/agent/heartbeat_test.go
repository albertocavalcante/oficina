//go:build !windows

package main

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/albertocavalcante/oficina/internal/models"
)

// A request that is cancelled just as its response arrives can close the
// connection under the next request that reuses it. Heartbeats run with a
// deadline beside the uploads, so they must not share connections with them.
func TestHeartbeatsShareNoConnection(t *testing.T) {
	var mu sync.Mutex
	beats, others := map[string]int{}, map[string]bool{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Path == "/api/agent/heartbeat" {
			beats[r.RemoteAddr]++
		} else {
			others[r.RemoteAddr] = true
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	a := &agentRunner{
		serverURL: srv.URL,
		logger:    slog.New(slog.NewTextHandler(io.Discard, nil)),
		client:    srv.Client(),
		heartbeat: 50 * time.Millisecond,
	}
	a.executeJob(context.Background(), &models.Job{ID: "j1", Command: "for i in 1 2 3; do echo $i; sleep 0.6; done"})

	mu.Lock()
	defer mu.Unlock()
	if len(beats) == 0 || len(others) == 0 {
		t.Fatalf("heartbeats on %d connections, uploads on %d", len(beats), len(others))
	}
	for addr, n := range beats {
		if n > 1 || others[addr] {
			t.Errorf("connection %s was reused: %d heartbeats, uploads: %v", addr, n, others[addr])
		}
	}
}
