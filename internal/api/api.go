// Package api implements the HTTP handlers for the oficina server.
package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/albertocavalcante/oficina/internal/models"
	"github.com/albertocavalcante/oficina/internal/store"
	"github.com/albertocavalcante/oficina/ui"
)

const (
	defaultLongPollTimeout   = 30 * time.Second
	defaultClaimPollInterval = 2 * time.Second
)

// Server is the oficina HTTP server.
type Server struct {
	store             *store.Store
	logger            *slog.Logger
	longPollTimeout   time.Duration
	claimPollInterval time.Duration
}

// New creates a new API server.
func New(s *store.Store, logger *slog.Logger) *Server {
	return &Server{
		store:             s,
		logger:            logger,
		longPollTimeout:   defaultLongPollTimeout,
		claimPollInterval: defaultClaimPollInterval,
	}
}

// Handler returns the HTTP handler with all routes.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	// --- Dashboard UI (embedded static files) ---
	mux.Handle("GET /", dashboard(ui.Files()))

	// --- Job management API ---
	mux.HandleFunc("POST /api/jobs", s.handleCreateJob)
	mux.HandleFunc("GET /api/jobs", s.handleListJobs)
	mux.HandleFunc("GET /api/jobs/{id}", s.handleGetJob)
	mux.HandleFunc("POST /api/jobs/{id}/cancel", s.handleCancelJob)
	mux.HandleFunc("GET /api/jobs/{id}/logs", s.handleGetLogs)
	mux.HandleFunc("GET /api/jobs/{id}/stream", s.handleStreamLogs)

	// --- Agent API ---
	mux.HandleFunc("POST /api/agents/register", s.handleRegisterAgent)
	mux.HandleFunc("GET /api/agents", s.handleListAgents)
	mux.HandleFunc("POST /api/agent/heartbeat", s.handleHeartbeat)
	mux.HandleFunc("GET /api/agent/next", s.handleClaimJob)
	mux.HandleFunc("POST /api/agent/jobs/{id}/log", s.handleAgentLog)
	mux.HandleFunc("POST /api/agent/jobs/{id}/result", s.handleAgentResult)

	// --- Health ---
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, "ok")
	})

	return withCORS(mux)
}

// --- Job Handlers ---

func (s *Server) handleCreateJob(w http.ResponseWriter, r *http.Request) {
	var req models.SubmitJobRequest
	if err := readJSON(r.Body, &req); err != nil {
		httpError(w, err.Error(), http.StatusBadRequest)
		return
	}
	if req.Command == "" {
		httpError(w, "command is required", http.StatusBadRequest)
		return
	}
	// A blank label is most likely an unset variable. Dropping it would let the
	// job run on a machine it was not meant for.
	if slices.ContainsFunc(req.Labels, isBlank) {
		httpError(w, "labels must not be blank", http.StatusBadRequest)
		return
	}
	if req.Name == "" {
		req.Name = "job"
	}

	job := s.store.CreateJob(&req)
	s.logger.Info("job created", "id", job.ID, "name", job.Name)
	writeJSON(w, job)
}

func (s *Server) handleListJobs(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, s.store.ListJobs())
}

func (s *Server) handleGetJob(w http.ResponseWriter, r *http.Request) {
	job, ok := s.store.GetJob(r.PathValue("id"))
	if !ok {
		httpError(w, "job not found", http.StatusNotFound)
		return
	}
	writeJSON(w, job)
}

func (s *Server) handleCancelJob(w http.ResponseWriter, r *http.Request) {
	if err := s.store.CancelJob(r.PathValue("id")); err != nil {
		httpError(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleGetLogs(w http.ResponseWriter, r *http.Request) {
	logs, _, ok := s.store.LogsSince(r.PathValue("id"), 0)
	if !ok {
		httpError(w, "job not found", http.StatusNotFound)
		return
	}
	if logs == nil {
		logs = []models.LogLine{}
	}
	writeJSON(w, logs)
}

// handleStreamLogs serves an SSE stream of log lines for a job.
func (s *Server) handleStreamLogs(w http.ResponseWriter, r *http.Request) {
	jobID := r.PathValue("id")

	if _, ok := s.store.GetJob(jobID); !ok {
		httpError(w, "job not found", http.StatusNotFound)
		return
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		httpError(w, "streaming not supported", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	// Subscribe before reading, so that nothing appended in between is missed.
	news := s.store.SubscribeLogs(jobID)
	defer s.store.UnsubscribeLogs(jobID, news)

	keepalive := time.NewTicker(s.longPollTimeout)
	defer keepalive.Stop()

	// The store holds every line, so a slow reader falls behind but loses none.
	sent := 0
	for {
		lines, status, _ := s.store.LogsSince(jobID, sent)
		for _, line := range lines {
			data, _ := json.Marshal(line)
			_, _ = fmt.Fprintf(w, "data: %s\n\n", data)
		}
		sent += len(lines)

		finished := isFinished(status)
		if finished {
			_, _ = fmt.Fprintf(w, "event: done\ndata: %q\n\n", status) //nolint:gosec // SSE stream, not HTML
		}
		flusher.Flush()
		if finished {
			return
		}

		select {
		case <-news:
		case <-r.Context().Done():
			return
		case <-keepalive.C:
			_, _ = fmt.Fprint(w, ": keepalive\n\n")
		}
	}
}

func isFinished(status models.JobStatus) bool {
	return status == models.JobStatusSucceeded || status == models.JobStatusFailed || status == models.JobStatusCancelled
}

// --- Agent Handlers ---

func (s *Server) handleRegisterAgent(w http.ResponseWriter, r *http.Request) {
	var req models.AgentRegisterRequest
	if err := readJSON(r.Body, &req); err != nil {
		httpError(w, err.Error(), http.StatusBadRequest)
		return
	}
	if req.Name == "" {
		httpError(w, "name is required", http.StatusBadRequest)
		return
	}

	agent := s.store.RegisterAgent(&req)
	s.logger.Info("agent registered", "id", agent.ID, "name", agent.Name, "os", agent.OS)
	writeJSON(w, agent)
}

func (s *Server) handleListAgents(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, s.store.ListAgents())
}

func (s *Server) handleHeartbeat(w http.ResponseWriter, r *http.Request) {
	agentID := r.Header.Get("X-Agent-ID")
	if agentID == "" {
		httpError(w, "X-Agent-ID header required", http.StatusBadRequest)
		return
	}
	if err := s.store.Heartbeat(agentID); err != nil {
		httpError(w, err.Error(), http.StatusNotFound)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleClaimJob long-polls for the next available job.
func (s *Server) handleClaimJob(w http.ResponseWriter, r *http.Request) {
	agentID := r.Header.Get("X-Agent-ID")
	if agentID == "" {
		httpError(w, "X-Agent-ID header required", http.StatusBadRequest)
		return
	}

	// An agent that asks for work is alive and idle. An unknown one, as after
	// a server restart, is told to register again.
	if err := s.store.AbandonJob(agentID); err != nil {
		storeError(w, err)
		return
	}

	// Try immediately.
	if job := s.store.ClaimJob(agentID); job != nil {
		s.logger.Info("job claimed", "job_id", job.ID, "agent_id", agentID)
		writeJSON(w, job)
		return
	}

	// Long-poll: check every 2 seconds up to the timeout.
	ticker := time.NewTicker(s.claimPollInterval)
	defer ticker.Stop()
	deadline := time.NewTimer(s.longPollTimeout)
	defer deadline.Stop()

	for {
		select {
		case <-ticker.C:
			if job := s.store.ClaimJob(agentID); job != nil {
				s.logger.Info("job claimed", "job_id", job.ID, "agent_id", agentID)
				writeJSON(w, job)
				return
			}
		case <-deadline.C:
			w.WriteHeader(http.StatusNoContent)
			return
		case <-r.Context().Done():
			// The client left or the server is stopping: either way, no job.
			w.WriteHeader(http.StatusNoContent)
			return
		}
	}
}

func (s *Server) handleAgentLog(w http.ResponseWriter, r *http.Request) {
	jobID := r.PathValue("id")

	var batch models.AgentLogBatch
	if err := readJSON(r.Body, &batch); err != nil {
		httpError(w, err.Error(), http.StatusBadRequest)
		return
	}

	if err := s.store.AppendLogs(jobID, r.Header.Get("X-Agent-ID"), batch.Seq, batch.Lines); err != nil {
		storeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleAgentResult(w http.ResponseWriter, r *http.Request) {
	jobID := r.PathValue("id")

	var result models.AgentJobResult
	if err := readJSON(r.Body, &result); err != nil {
		httpError(w, err.Error(), http.StatusBadRequest)
		return
	}

	if err := s.store.CompleteJob(jobID, r.Header.Get("X-Agent-ID"), &result); err != nil {
		storeError(w, err)
		return
	}

	s.logger.Info("job completed", "job_id", jobID, "exit_code", result.ExitCode)
	w.WriteHeader(http.StatusNoContent)
}

// --- Helpers ---

func isBlank(s string) bool {
	return strings.TrimSpace(s) == ""
}

func readJSON(body io.Reader, v any) error {
	return json.NewDecoder(body).Decode(v)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func httpError(w http.ResponseWriter, msg string, code int) {
	http.Error(w, msg, code)
}

// storeError answers 404 for something unknown and 409 for a report that does
// not match the job's state.
func storeError(w http.ResponseWriter, err error) {
	code := http.StatusConflict
	if errors.Is(err, store.ErrNotFound) {
		code = http.StatusNotFound
	}
	httpError(w, err.Error(), code)
}

func withCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, DELETE, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, X-Agent-ID")
		if r.Method == "OPTIONS" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}
