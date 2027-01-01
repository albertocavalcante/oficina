package store

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/albertocavalcante/oficina/internal/models"
)

// newClockStore returns a store whose time only moves when advance is called.
func newClockStore() (s *Store, advance func(time.Duration)) {
	var mu sync.Mutex
	now := time.Unix(1_700_000_000, 0)
	s = New()
	s.now = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	return s, func(d time.Duration) {
		mu.Lock()
		defer mu.Unlock()
		now = now.Add(d)
	}
}

func runningJob(t *testing.T, s *Store) (agentID, jobID string) {
	t.Helper()
	agent := mustRegisterAgent(t, s, "worker")
	mustCreateJob(t, s, "sleep 99")
	job := s.ClaimJob(agent.ID)
	if job == nil {
		t.Fatal("no job claimed")
	}
	return agent.ID, job.ID
}

func logCount(s *Store, jobID string) int {
	lines, _, _ := s.LogsSince(jobID, 0)
	return len(lines)
}

func TestSilentAgentLosesItsJob(t *testing.T) {
	s, advance := newClockStore()
	agentID, jobID := runningJob(t, s)

	// Heartbeats keep a long job running.
	for range 5 {
		advance(agentOfflineThreshold / 2)
		if err := s.Heartbeat(agentID); err != nil {
			t.Fatal(err)
		}
	}
	if job, _ := s.GetJob(jobID); job.Status != models.JobStatusRunning {
		t.Fatalf("status = %q, want running", job.Status)
	}

	advance(agentOfflineThreshold + time.Second)
	job, _ := s.GetJob(jobID)
	if job.Status != models.JobStatusFailed || job.Error != errAgentSilent || job.EndedAt == nil {
		t.Fatalf("job = %+v, want failed as lost", job)
	}

	// The late report changes nothing.
	err := s.CompleteJob(jobID, agentID, &models.AgentJobResult{})
	if !errors.Is(err, ErrConflict) {
		t.Errorf("late result: err = %v, want conflict", err)
	}
	if err := s.AppendLogs(jobID, agentID, 0, []models.LogLine{{Text: "late"}}); !errors.Is(err, ErrConflict) {
		t.Errorf("late logs: err = %v, want conflict", err)
	}
	if got, _ := s.GetJob(jobID); got.Status != models.JobStatusFailed || logCount(s, jobID) != 0 {
		t.Errorf("finished job changed: %+v", got)
	}
}

// The claim can come at the end of a long poll.
func TestSilenceCountsFromTheClaim(t *testing.T) {
	s, advance := newClockStore()
	agent := mustRegisterAgent(t, s, "worker")
	advance(agentOfflineThreshold / 2)
	mustCreateJob(t, s, "sleep 99")
	job := s.ClaimJob(agent.ID)

	advance(agentOfflineThreshold/2 + time.Second)

	if got, _ := s.GetJob(job.ID); got.Status != models.JobStatusRunning {
		t.Errorf("status = %q, want running", got.Status)
	}
}

func TestAgentAskingForWorkAbandonsItsJob(t *testing.T) {
	s, _ := newClockStore()
	agentID, jobID := runningJob(t, s)

	if err := s.AbandonJob(agentID); err != nil {
		t.Fatal(err)
	}

	job, _ := s.GetJob(jobID)
	if job.Status != models.JobStatusFailed || job.Error != errAgentMovedOn {
		t.Fatalf("job = %+v", job)
	}
	mustCreateJob(t, s, "next")
	if s.ClaimJob(agentID) == nil {
		t.Error("agent cannot claim the next job")
	}
}

func TestOnlyTheOwnerReports(t *testing.T) {
	s, _ := newClockStore()
	_, jobID := runningJob(t, s)
	other := mustRegisterAgent(t, s, "other")

	for _, id := range []string{other.ID, ""} {
		if err := s.CompleteJob(jobID, id, &models.AgentJobResult{}); !errors.Is(err, ErrConflict) {
			t.Errorf("agent %q: err = %v, want conflict", id, err)
		}
	}
}

// A result that races with expiry either wins or is refused, never both.
func TestResultRacesExpiry(t *testing.T) {
	for range 50 {
		s, advance := newClockStore()
		agentID, jobID := runningJob(t, s)
		advance(agentOfflineThreshold + time.Second)

		var err error
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			err = s.CompleteJob(jobID, agentID, &models.AgentJobResult{})
		}()
		go func() {
			defer wg.Done()
			s.ListAgents()
		}()
		wg.Wait()

		job, _ := s.GetJob(jobID)
		accepted := job.Status == models.JobStatusSucceeded && err == nil
		refused := job.Status == models.JobStatusFailed && errors.Is(err, ErrConflict)
		if !accepted && !refused {
			t.Fatalf("status = %q, err = %v", job.Status, err)
		}
	}
}
