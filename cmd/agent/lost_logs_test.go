//go:build !windows

package main

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/albertocavalcante/oficina/internal/api"
	"github.com/albertocavalcante/oficina/internal/models"
	"github.com/albertocavalcante/oficina/internal/store"
)

func TestFailedLogUploads(t *testing.T) {
	tests := []struct {
		name      string
		fails     []int
		delivered int
		lost      int
	}{
		{"a server error is retried", []int{500, 500}, 1, 0},
		{"lines given up on are counted", []int{500, 500, 500, 500}, 0, 1},
		{"a refusal is not retried", []int{http.StatusConflict}, 0, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeServer{logFails: tt.fails}
			a := newTestRunner(t, f)

			a.executeJob(context.Background(), &models.Job{ID: "j1", Command: "echo hi"})

			if len(f.lines) != tt.delivered {
				t.Errorf("delivered %d lines, want %d", len(f.lines), tt.delivered)
			}
			if len(f.results) != 1 || f.results[0].LostLogLines != tt.lost {
				t.Errorf("results = %+v, want one with %d lost lines", f.results, tt.lost)
			}
		})
	}
}

// A command must not be held back by a full round of retries for every batch
// while the server refuses them all.
func TestFailingLogUploadsAreNotAllRetried(t *testing.T) {
	var mu sync.Mutex
	attempts := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if strings.HasSuffix(r.URL.Path, "/log") {
			mu.Lock()
			attempts++
			mu.Unlock()
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	a := &agentRunner{serverURL: srv.URL, logger: slog.New(slog.NewTextHandler(io.Discard, nil)), client: srv.Client()}
	const lines = 10 * logBatchSize
	a.executeJob(context.Background(), &models.Job{ID: "j1", Command: "seq 1 " + strconv.Itoa(lines)})

	// Without a bound every one of the 10 or more batches is tried four times.
	// Timed flushes can add batches, each tried once.
	if attempts >= 10*uploadAttempts {
		t.Errorf("%d upload attempts", attempts)
	}
}

// With the real server: batches stored but never acknowledged are retried and
// still end up in the log once, in order.
func TestRetriedBatchesAreStoredOnce(t *testing.T) {
	discard := slog.New(slog.NewTextHandler(io.Discard, nil))
	s := store.New()
	handler := api.New(s, discard).Handler()
	var mu sync.Mutex
	logs := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/log") {
			mu.Lock()
			logs++
			lose := logs%2 == 1
			mu.Unlock()
			if lose {
				handler.ServeHTTP(httptest.NewRecorder(), r)
				w.WriteHeader(http.StatusBadGateway)
				return
			}
		}
		handler.ServeHTTP(w, r)
	}))
	defer srv.Close()

	a := &agentRunner{serverURL: srv.URL, name: "a1", logger: discard, client: srv.Client()}
	if err := a.join(context.Background()); err != nil {
		t.Fatal(err)
	}
	const lines = 3 * logBatchSize
	job := s.CreateJob(&models.SubmitJobRequest{Command: "seq 1 " + strconv.Itoa(lines)})
	a.executeJob(context.Background(), s.ClaimJob(a.agentID))

	stored, status, _ := s.LogsSince(job.ID, 0)
	if status != models.JobStatusSucceeded || len(stored) != lines {
		t.Fatalf("status %s with %d lines, want succeeded with %d", status, len(stored), lines)
	}
	for i, line := range stored {
		if line.Text != strconv.Itoa(i+1) {
			t.Fatalf("line %d is %q", i, line.Text)
		}
	}
}
