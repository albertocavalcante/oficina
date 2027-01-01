package store

import (
	"testing"

	"github.com/albertocavalcante/oficina/internal/models"
)

func TestClaimJobByLabels(t *testing.T) {
	s := New()
	linux := s.RegisterAgent(&models.AgentRegisterRequest{Name: "linux", Labels: []string{"linux", "x64"}})
	windows := s.RegisterAgent(&models.AgentRegisterRequest{Name: "windows", Labels: []string{"windows"}})

	job := s.CreateJob(&models.SubmitJobRequest{Command: "true", Labels: []string{"windows"}})
	both := s.CreateJob(&models.SubmitJobRequest{Command: "true", Labels: []string{"linux", "gpu"}})

	if got := s.ClaimJob(linux.ID); got != nil {
		t.Fatalf("linux agent claimed a job with labels %v", got.Labels)
	}
	got := s.ClaimJob(windows.ID)
	if got == nil || got.ID != job.ID {
		t.Fatalf("windows agent claimed %+v, want %s", got, job.ID)
	}
	if left, _ := s.GetJob(both.ID); left.Status != models.JobStatusPending {
		t.Errorf("job needing a missing label is %q", left.Status)
	}
}
