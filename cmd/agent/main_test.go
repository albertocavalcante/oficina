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
	stalls   int    // result uploads that are never answered
	stallLog bool   // no log upload is ever answered
	onLines  func() // called when log lines arrive
	logFails []int  // statuses to answer log uploads with, in order
	beats    int
}

func (f *fakeServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if f.stall(r) {
		<-r.Context().Done()
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()

	switch r.URL.Path {
	case "/api/agent/heartbeat":
		f.beats++
	case "/api/agent/jobs/j1/log":
		if len(f.logFails) > 0 {
			status := f.logFails[0]
			f.logFails = f.logFails[1:]
			w.WriteHeader(status)
			return
		}
		var batch models.AgentLogBatch
		_ = json.NewDecoder(r.Body).Decode(&batch)
		f.lines = append(f.lines, batch.Lines...)
		if f.onLines != nil {
			f.onLines()
		}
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

func (f *fakeServer) stall(r *http.Request) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case r.URL.Path == "/api/agent/jobs/j1/log" && f.stallLog:
		if f.onLines != nil {
			f.onLines()
		}
	case r.URL.Path == "/api/agent/jobs/j1/result" && f.stalls > 0:
		f.stalls--
		f.attempts++
	default:
		return false
	}
	// The server notices a client that gave up only after reading the body.
	_, _ = io.Copy(io.Discard, r.Body)
	return true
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
		heartbeat:  10 * time.Millisecond,
	}
}

func TestStoppedAgentReportsTheJob(t *testing.T) {
	f := &fakeServer{}
	a := newTestRunner(t, f)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.onLines = cancel // stop once the command is known to run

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

func TestHeartbeatsDuringJob(t *testing.T) {
	f := &fakeServer{}
	a := newTestRunner(t, f)

	a.executeJob(context.Background(), &models.Job{ID: "j1", Command: "sleep 0.3"})

	f.mu.Lock()
	defer f.mu.Unlock()
	if f.beats == 0 {
		t.Error("no heartbeat while the job ran")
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
		{"gives up", []int{500, 500, 500, 500, 500, 500}, uploadAttempts, 0},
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

func TestStalledResultUploadIsRetried(t *testing.T) {
	tests := []struct {
		name     string
		stopping bool
	}{
		{"while working", false},
		{"while stopping", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeServer{stalls: 1}
			a := newTestRunner(t, f)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tt.stopping {
				cancel()
			} else {
				a.client.Timeout = 200 * time.Millisecond
			}

			a.sendResult(context.Background(), ctx, "j1", models.AgentJobResult{})

			if f.attempts != 2 || len(f.results) != 1 {
				t.Errorf("attempts = %d, results = %d", f.attempts, len(f.results))
			}
		})
	}
}

// Many batches wait behind a server that does not answer log uploads.
func TestStopWithStalledLogUploads(t *testing.T) {
	f := &fakeServer{stallLog: true}
	a := newTestRunner(t, f)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.onLines = cancel

	start := time.Now()
	a.executeJob(ctx, &models.Job{ID: "j1", Command: "seq 1 300; sleep 30"})

	// A container runtime kills the agent 10 seconds after it asks it to stop.
	if elapsed := time.Since(start); elapsed > resultStopGrace {
		t.Errorf("stopping took %v", elapsed)
	}
	if len(f.results) != 1 {
		t.Errorf("results = %v, want one", f.results)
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
