package main

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/albertocavalcante/oficina/internal/api"
	"github.com/albertocavalcante/oficina/internal/models"
	"github.com/albertocavalcante/oficina/internal/store"
)

func TestAgentRegistersAgainAfterServerRestart(t *testing.T) {
	discard := slog.New(slog.NewTextHandler(io.Discard, nil))

	type server struct {
		store   *store.Store
		handler http.Handler
	}
	start := func() *server {
		s := store.New()
		return &server{s, api.New(s, discard).Handler()}
	}
	var current atomic.Pointer[server]
	current.Store(start())

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		current.Load().handler.ServeHTTP(w, r)
	}))
	defer srv.Close()

	a := &agentRunner{
		serverURL: srv.URL, name: "a1",
		logger: discard, client: srv.Client(), pollClient: srv.Client(),
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.run(ctx) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()

	listed := func() {
		t.Helper()
		for deadline := time.Now().Add(2 * pollRetryDelay); len(current.Load().store.ListAgents()) != 1; {
			if time.Now().After(deadline) {
				t.Fatal("agent is not listed")
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	listed()

	// A restart loses the store and drops the open poll.
	current.Store(start())
	srv.CloseClientConnections()
	listed()
}

// A busy agent does not poll, so its heartbeat has to notice the restart.
func TestAgentRegistersAgainWhileRunningAJob(t *testing.T) {
	discard := slog.New(slog.NewTextHandler(io.Discard, nil))
	var current atomic.Pointer[store.Store]
	var handler atomic.Value
	start := func() {
		s := store.New()
		current.Store(s)
		handler.Store(api.New(s, discard).Handler())
	}
	start()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler.Load().(http.Handler).ServeHTTP(w, r)
	}))
	defer srv.Close()

	a := &agentRunner{
		serverURL: srv.URL, name: "a1", instanceID: newInstanceID(),
		logger: discard, client: srv.Client(), pollClient: srv.Client(),
		heartbeat: 10 * time.Millisecond,
	}
	current.Load().CreateJob(&models.SubmitJobRequest{Command: "sleep 30"})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.run(ctx) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()

	await := func(what string, ok func() bool) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); !ok(); {
			if time.Now().After(deadline) {
				t.Fatal(what)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	await("the job was not claimed", func() bool {
		agents := current.Load().ListAgents()
		return len(agents) == 1 && agents[0].CurrentJob != ""
	})

	start()
	await("the busy agent is not listed", func() bool { return len(current.Load().ListAgents()) == 1 })
}

// A server that forgets the agent at once must not be flooded with it.
func TestRepeatedUnknownAgentIsPaced(t *testing.T) {
	var registrations atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/agents/register" {
			registrations.Add(1)
			_, _ = io.WriteString(w, `{"id":"a1"}`)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	a := &agentRunner{
		serverURL: srv.URL, logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		client: srv.Client(), pollClient: srv.Client(),
	}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if err := a.run(ctx); err != nil {
		t.Fatal(err)
	}
	// The first registration, and one more before the pause.
	if n := registrations.Load(); n > 2 {
		t.Errorf("registered %d times", n)
	}
}
