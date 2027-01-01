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
