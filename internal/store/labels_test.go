package store

import (
	"testing"
	"time"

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

func TestLabelMatchDirection(t *testing.T) {
	s := New()
	plain := s.RegisterAgent(&models.AgentRegisterRequest{Name: "plain"})
	s.CreateJob(&models.SubmitJobRequest{Command: "true", Labels: []string{"linux"}})
	if got := s.ClaimJob(plain.ID); got != nil {
		t.Fatalf("an agent without labels claimed a job needing %v", got.Labels)
	}

	// An agent may have more labels than a job asks for, also none at all.
	s = New()
	rich := s.RegisterAgent(&models.AgentRegisterRequest{Name: "rich", Labels: []string{"linux", "x64"}})
	for _, labels := range [][]string{{"linux"}, nil} {
		job := s.CreateJob(&models.SubmitJobRequest{Command: "true", Labels: labels})
		got := s.ClaimJob(rich.ID)
		if got == nil || got.ID != job.ID {
			t.Fatalf("job needing %v was not claimed", labels)
		}
		if err := s.CompleteJob(got.ID, rich.ID, &models.AgentJobResult{}); err != nil {
			t.Fatal(err)
		}
	}
}

// `--labels "linux, x64"` must not register " x64".
func TestLabelsAreTrimmed(t *testing.T) {
	s := New()
	agent := s.RegisterAgent(&models.AgentRegisterRequest{Name: "a", Labels: []string{"linux", " x64", ""}})
	job := s.CreateJob(&models.SubmitJobRequest{Command: "true", Labels: []string{"x64 ", " "}})
	if got := s.ClaimJob(agent.ID); got == nil || got.ID != job.ID {
		t.Fatal("padded labels did not match")
	}
}

func TestWaitingJobDoesNotBlockTheQueue(t *testing.T) {
	s, advance := newClockStore()
	agent := s.RegisterAgent(&models.AgentRegisterRequest{Name: "a", Labels: []string{"linux"}})
	s.CreateJob(&models.SubmitJobRequest{Command: "true", Labels: []string{"windows"}})
	advance(time.Second)
	later := s.CreateJob(&models.SubmitJobRequest{Command: "true"})

	if got := s.ClaimJob(agent.ID); got == nil || got.ID != later.ID {
		t.Fatalf("claimed %+v, want the later job", got)
	}
}
