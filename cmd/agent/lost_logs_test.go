package main

import (
	"context"
	"net/http"
	"testing"

	"github.com/albertocavalcante/oficina/internal/models"
)

func TestFailedLogUploads(t *testing.T) {
	tests := []struct {
		name      string
		fails     []int
		delivered int
		lost      int
	}{
		{"a server error is retried", []int{500, 500}, 1, 0},
		{"lines given up on are counted", []int{500, 500, 500, 500}, 0, 1},
		{"a refusal is not retried", []int{http.StatusConflict}, 0, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeServer{logFails: tt.fails}
			a := newTestRunner(t, f)

			a.executeJob(context.Background(), &models.Job{ID: "j1", Command: "echo hi"})

			if len(f.lines) != tt.delivered {
				t.Errorf("delivered %d lines, want %d", len(f.lines), tt.delivered)
			}
			if len(f.results) != 1 || f.results[0].LostLogLines != tt.lost {
				t.Errorf("results = %+v, want one with %d lost lines", f.results, tt.lost)
			}
		})
	}
}
