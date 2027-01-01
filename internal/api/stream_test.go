package api

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/albertocavalcante/oficina/internal/models"
	"github.com/albertocavalcante/oficina/internal/store"
)

// hookedWriter runs onFlush after the first flush, while the handler is still
// between two reads of the log.
type hookedWriter struct {
	*httptest.ResponseRecorder
	onFlush func()
}

func (w *hookedWriter) Flush() {
	if hook := w.onFlush; hook != nil {
		w.onFlush = nil
		hook()
	}
}

func runningJob(s *store.Store) (jobID, agentID string) {
	agentID = s.RegisterAgent(&models.AgentRegisterRequest{Name: "stream"}).ID
	jobID = s.CreateJob(&models.SubmitJobRequest{Command: testCommand}).ID
	s.ClaimJob(agentID)
	return jobID, agentID
}

func TestStreamDeliversEveryLine(t *testing.T) {
	handler, s := newTestServer(t)
	jobID, agentID := runningJob(s)
	line := func(i int) models.LogLine {
		return models.LogLine{Stream: testStream, Text: fmt.Sprintf("line-%d.", i)}
	}
	if err := s.AppendLogs(jobID, agentID, 0, []models.LogLine{line(0)}); err != nil {
		t.Fatal(err)
	}

	const total = 1000
	w := &hookedWriter{ResponseRecorder: httptest.NewRecorder()}
	w.onFlush = func() {
		// A large batch lands right after the history was sent, and the job ends.
		batch := make([]models.LogLine, 0, total-1)
		for i := 1; i < total; i++ {
			batch = append(batch, line(i))
		}
		if err := s.AppendLogs(jobID, agentID, 0, batch); err != nil {
			t.Error(err)
		}
		if err := s.CompleteJob(jobID, agentID, &models.AgentJobResult{}); err != nil {
			t.Error(err)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/jobs/"+jobID+"/stream", http.NoBody)
	handler.ServeHTTP(w, req)

	body := w.Body.String()
	for i := range total {
		if n := strings.Count(body, fmt.Sprintf("line-%d.", i)); n != 1 {
			t.Fatalf("line %d was sent %d times", i, n)
		}
	}
}

func TestStreamEndsWhenTheJobDoes(t *testing.T) {
	tests := []struct {
		name string
		end  func(s *store.Store, t *testing.T) string // returns the job ID
		want string
	}{
		{"completed", func(s *store.Store, t *testing.T) string {
			jobID, agentID := runningJob(s)
			time.AfterFunc(50*time.Millisecond, func() {
				if err := s.CompleteJob(jobID, agentID, &models.AgentJobResult{}); err != nil {
					t.Error(err)
				}
			})
			return jobID
		}, "succeeded"},
		{"cancelled", func(s *store.Store, t *testing.T) string {
			jobID := s.CreateJob(&models.SubmitJobRequest{Command: testCommand}).ID
			time.AfterFunc(50*time.Millisecond, func() {
				if err := s.CancelJob(jobID); err != nil {
					t.Error(err)
				}
			})
			return jobID
		}, "cancelled"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handler, s := newTestServer(t) // keepalive is 30s, far past the deadline
			jobID := tt.end(s, t)

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/jobs/"+jobID+"/stream", http.NoBody))

			if want := "event: done\ndata: \"" + tt.want + "\""; !strings.Contains(rec.Body.String(), want) {
				t.Errorf("body = %q, want %q", rec.Body.String(), want)
			}
		})
	}
}

func TestLogsOfUnknownJob(t *testing.T) {
	handler, _ := newTestServer(t)
	for _, path := range []string{"/api/jobs/nope/logs", "/api/jobs/nope/stream"} {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequestWithContext(ctx, http.MethodGet, path, http.NoBody))
		cancel()
		if rec.Code != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404", path, rec.Code)
		}
	}
}
