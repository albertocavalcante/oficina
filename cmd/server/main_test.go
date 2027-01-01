package main

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/albertocavalcante/oficina/internal/api"
	"github.com/albertocavalcante/oficina/internal/models"
	"github.com/albertocavalcante/oficina/internal/store"
)

func TestShutdownEndsOpenRequests(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	s := store.New()
	agent := s.RegisterAgent(&models.AgentRegisterRequest{Name: "idle"})
	handler := api.New(s, logger).Handler()

	arrived := make(chan struct{})
	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	served := make(chan error, 1)
	go func() {
		served <- serve(ctx, listener, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(arrived)
			handler.ServeHTTP(w, r)
		}), logger)
	}()

	polled := make(chan int, 1)
	go func() {
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://"+listener.Addr().String()+"/api/agent/next", http.NoBody)
		req.Header.Set("X-Agent-ID", agent.ID)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			polled <- 0
			return
		}
		_ = resp.Body.Close()
		polled <- resp.StatusCode
	}()
	<-arrived
	cancel()

	select {
	case err := <-served:
		if err != nil {
			t.Errorf("serve: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown waited for the open poll")
	}
	if status := <-polled; status != http.StatusNoContent {
		t.Errorf("poll ended with status %d, want 204", status)
	}
}
