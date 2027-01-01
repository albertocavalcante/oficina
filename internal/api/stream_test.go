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
	if err := s.AppendLogs(jobID, agentID, []models.LogLine{line(0)}); err != nil {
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
		if err := s.AppendLogs(jobID, agentID, batch); err != nil {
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
