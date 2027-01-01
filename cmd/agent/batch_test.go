//go:build !windows

package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/albertocavalcante/oficina/internal/models"
)

func TestLogUploadsAreBoundedInBytes(t *testing.T) {
	var mu sync.Mutex
	var largest, total int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var batch models.AgentLogBatch
		_ = json.NewDecoder(r.Body).Decode(&batch)
		size := 0
		for _, line := range batch.Lines {
			size += len(line.Text)
		}
		mu.Lock()
		largest, total = max(largest, size), total+size
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	a := &agentRunner{serverURL: srv.URL, logger: slog.New(slog.NewTextHandler(io.Discard, nil)), client: srv.Client()}
	// 20 lines of 300,000 bytes: fewer lines than a batch holds, but far more bytes.
	a.executeJob(context.Background(), &models.Job{
		ID:      "j1",
		Command: `i=0; while [ $i -lt 20 ]; do head -c 300000 /dev/zero | tr '\0' x; echo; i=$((i+1)); done`,
	})

	if total != 20*300000 {
		t.Errorf("uploaded %d bytes", total)
	}
	if largest > 2*logBatchBytes {
		t.Errorf("largest upload had %d bytes of text", largest)
	}
}
