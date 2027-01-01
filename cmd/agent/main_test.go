//go:build !windows

package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/albertocavalcante/oficina/internal/models"
)

// fakeServer records what the agent reports.
type fakeServer struct {
	mu       sync.Mutex
	lines    []models.LogLine
	results  []models.AgentJobResult
	statuses []int // statuses to answer result uploads with, in order
	attempts int
}

func (f *fakeServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()

	switch r.URL.Path {
	case "/api/agent/jobs/j1/log":
		var batch models.AgentLogBatch
		_ = json.NewDecoder(r.Body).Decode(&batch)
		f.lines = append(f.lines, batch.Lines...)
	case "/api/agent/jobs/j1/result":
		f.attempts++
		if len(f.statuses) > 0 {
			status := f.statuses[0]
			f.statuses = f.statuses[1:]
			if status != http.StatusNoContent {
				w.WriteHeader(status)
				return
			}
		}
		var result models.AgentJobResult
		_ = json.NewDecoder(r.Body).Decode(&result)
		f.results = append(f.results, result)
	}
	w.WriteHeader(http.StatusNoContent)
}

func newTestRunner(t *testing.T, f *fakeServer) *agentRunner {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return &agentRunner{
		serverURL:  srv.URL,
		agentID:    "a1",
		logger:     slog.New(slog.NewTextHandler(io.Discard, nil)),
		client:     srv.Client(),
		retryDelay: time.Millisecond,
	}
}

func TestStoppedAgentReportsTheJob(t *testing.T) {
	f := &fakeServer{}
	a := newTestRunner(t, f)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()

	a.executeJob(ctx, &models.Job{ID: "j1", Command: "echo started; sleep 30"})

	if len(f.results) != 1 {
		t.Fatalf("results = %v, want one", f.results)
	}
	if r := f.results[0]; r.ExitCode == 0 || r.Error != errAgentStopped {
		t.Errorf("result = %+v, want a failure saying the agent stopped", r)
	}
	if len(f.lines) != 1 || f.lines[0].Text != "started" {
		t.Errorf("lines = %v", f.lines)
	}
}

func TestResultUploadRetries(t *testing.T) {
	tests := []struct {
		name         string
		statuses     []int
		wantAttempts int
		wantResults  int
	}{
		{"server error then success", []int{502, 503}, 3, 1},
		{"refused is not retried", []int{409}, 1, 0},
		{"gives up", []int{500, 500, 500, 500, 500, 500}, resultAttempts, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeServer{statuses: tt.statuses}
			a := newTestRunner(t, f)
			a.executeJob(context.Background(), &models.Job{ID: "j1", Command: "true"})
			if f.attempts != tt.wantAttempts || len(f.results) != tt.wantResults {
				t.Errorf("attempts = %d, results = %d", f.attempts, len(f.results))
			}
		})
	}
}

func TestSIGTERMStopsTheAgent(t *testing.T) {
	ctx, stop := notifyShutdown(context.Background())
	defer stop()

	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ctx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("SIGTERM did not cancel the context")
	}
}
