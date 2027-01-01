package store

import (
	"testing"
	"time"

	"github.com/albertocavalcante/oficina/internal/models"
)

func register(s *Store, instance string) *models.Agent {
	return s.RegisterAgent(&models.AgentRegisterRequest{Name: "same", InstanceID: instance})
}

func TestTwoProcessesWithOneName(t *testing.T) {
	s := New()
	first, second := register(s, "one"), register(s, "two")

	if first.ID == second.ID {
		t.Fatal("two running agents share an ID")
	}
	if again := register(s, "one"); again.ID != first.ID {
		t.Errorf("same process got a new ID: %s, want %s", again.ID, first.ID)
	}
	if n := len(s.ListAgents()); n != 2 {
		t.Errorf("agents = %d, want 2", n)
	}
}

func TestNewProcessReplacesOfflineAgent(t *testing.T) {
	s, advance := newClockStore()
	old := register(s, "one")
	advance(agentOfflineThreshold + time.Second)

	fresh := register(s, "two")

	if fresh.ID == old.ID {
		t.Error("the ID of an offline agent was handed to another process")
	}
	agents := s.ListAgents()
	if len(agents) != 1 || agents[0].ID != fresh.ID {
		t.Errorf("agents = %+v, want only the new one", agents)
	}
	// If the old process comes back, it is its own agent again.
	if back := register(s, "one"); back.ID == fresh.ID {
		t.Error("two processes share an ID")
	}
}

// A replaced agent can still have a poll open; a job given to it would never
// be reported, and no silence would ever fail it.
func TestForgottenAgentClaimsNothing(t *testing.T) {
	s, advance := newClockStore()
	old := register(s, "one")
	advance(agentOfflineThreshold + time.Second)
	register(s, "two")
	job := s.CreateJob(&models.SubmitJobRequest{Command: "true"})

	if claimed := s.ClaimJob(old.ID); claimed != nil {
		t.Fatalf("a forgotten agent claimed %s", claimed.ID)
	}
	if got, _ := s.GetJob(job.ID); got.Status != models.JobStatusPending {
		t.Errorf("status = %s, want pending", got.Status)
	}
}

// A restarted process is a new agent, so the job of the old one fails only
// once the old one has been silent for too long.
func TestJobOfARestartedAgentFailsAfterTheLimit(t *testing.T) {
	s, advance := newClockStore()
	old := register(s, "one")
	job := s.CreateJob(&models.SubmitJobRequest{Command: "true"})
	s.ClaimJob(old.ID)

	fresh := register(s, "two")
	if err := s.AbandonJob(fresh.ID); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.GetJob(job.ID); got.Status != models.JobStatusRunning {
		t.Fatalf("status = %s, want running until the silence limit", got.Status)
	}

	advance(agentOfflineThreshold + time.Second)
	if got, _ := s.GetJob(job.ID); got.Status != models.JobStatusFailed {
		t.Errorf("status = %s, want failed", got.Status)
	}
}

func TestPollingAgentIsOnlineAgain(t *testing.T) {
	s, advance := newClockStore()
	agent := register(s, "one")
	advance(agentOfflineThreshold + time.Second)
	if got := s.ListAgents()[0].Status; got != agentStatusOffline {
		t.Fatalf("status = %s, want offline", got)
	}

	if err := s.AbandonJob(agent.ID); err != nil {
		t.Fatal(err)
	}

	if got := s.ListAgents()[0].Status; got != agentStatusOnline {
		t.Errorf("status = %s, want online", got)
	}
	// So another process with its name does not drop its record.
	register(s, "two")
	if n := len(s.ListAgents()); n != 2 {
		t.Errorf("agents = %d, want 2", n)
	}
}
