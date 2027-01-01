package store

import (
	"strings"
	"testing"

	"github.com/albertocavalcante/oficina/internal/models"
)

func TestRepeatedLogBatchIsStoredOnce(t *testing.T) {
	s := New()
	agentID, jobID := runningJob(t, s)
	for _, seq := range []int{1, 1, 2, 1, 0, 0} {
		if err := s.AppendLogs(jobID, agentID, seq, []models.LogLine{{Text: "x"}}); err != nil {
			t.Fatal(err)
		}
	}
	// Batches 1 and 2, and both unnumbered ones.
	if lines, _, _ := s.LogsSince(jobID, 0); len(lines) != 4 {
		t.Errorf("stored %d lines, want 4", len(lines))
	}
}

func TestLostLogLinesAreReported(t *testing.T) {
	s := New()
	agentID, jobID := runningJob(t, s)
	if err := s.CompleteJob(jobID, agentID, &models.AgentJobResult{LostLogLines: 3}); err != nil {
		t.Fatal(err)
	}
	lines, status, _ := s.LogsSince(jobID, 0)
	if status != models.JobStatusSucceeded {
		t.Errorf("status = %s, want the command's own outcome", status)
	}
	if len(lines) != 1 || !strings.Contains(lines[0].Text, "3 log lines") {
		t.Errorf("lines = %+v, want a note about the lost ones", lines)
	}
}
