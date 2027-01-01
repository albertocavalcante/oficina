package api

import (
	"net/http"
	"testing"

	"github.com/albertocavalcante/oficina/internal/models"
)

// A killed agent that starts again registers and asks for work.
func TestRestartedAgentEndsItsOldJob(t *testing.T) {
	srv, s := newTestServerFast(t)
	handler := srv.Handler()
	register := func() string {
		rec := doRequest(t, handler, "POST", "/api/agents/register", models.AgentRegisterRequest{Name: "a1"})
		return decodeJSON[models.Agent](t, rec).ID
	}

	id := register()
	old := s.CreateJob(&models.SubmitJobRequest{Command: testCommand})
	s.ClaimJob(id)
	next := s.CreateJob(&models.SubmitJobRequest{Command: testCommand})

	rec := doRequest(t, handler, "GET", "/api/agent/next", nil, "X-Agent-ID", register())
	if rec.Code != http.StatusOK {
		t.Fatalf("poll = %d", rec.Code)
	}
	if got := decodeJSON[models.Job](t, rec); got.ID != next.ID {
		t.Errorf("served %s, want %s", got.ID, next.ID)
	}
	if got, _ := s.GetJob(old.ID); got.Status != models.JobStatusFailed {
		t.Errorf("old job is %q, want failed", got.Status)
	}
}
