package store

import (
	"encoding/json"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/albertocavalcante/oficina/internal/models"
)

// Run with -race: callers encode what they get while the store changes it.
func TestReturnedValuesDoNotRace(t *testing.T) {
	s := New()
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 50 {
				agent := s.RegisterAgent(&models.AgentRegisterRequest{Name: "racer"})
				created := s.CreateJob(&models.SubmitJobRequest{Command: "true"})
				claimed := s.ClaimJob(agent.ID)
				for _, v := range []any{agent, created, claimed, s.ListJobs(), s.ListAgents()} {
					if _, err := json.Marshal(v); err != nil {
						t.Error(err)
					}
				}
				if claimed != nil {
					_ = s.CompleteJob(claimed.ID, agent.ID, &models.AgentJobResult{})
				}
			}
		}()
	}
	wg.Wait()
}

func TestListJobsNewestFirst(t *testing.T) {
	s, advance := newClockStore()
	want := make([]string, 0, 10)
	for range 10 {
		want = append(want, mustCreateJob(t, s, "true").ID)
		advance(time.Second)
	}
	slices.Reverse(want)

	for range 5 {
		got := make([]string, 0, len(want))
		for _, j := range s.ListJobs() {
			got = append(got, j.ID)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("order = %v, want %v", got, want)
		}
	}
}
