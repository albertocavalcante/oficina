// Package store provides in-memory storage for jobs, agents, and logs.
package store

import (
	"cmp"
	"crypto/rand"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/albertocavalcante/oficina/internal/models"
)

const (
	agentOfflineThreshold = 60 * time.Second
	agentStatusOnline     = "online"
)

var (
	// ErrNotFound reports an unknown job or agent.
	ErrNotFound = errors.New("not found")
	// ErrConflict reports a job that is not running on the reporting agent.
	ErrConflict = errors.New("not running on this agent")
)

// Why the server ended a job itself. The command's real outcome is unknown.
const (
	errAgentSilent     = "agent lost: no heartbeat"
	errAgentMovedOn    = "agent lost: it asked for new work without reporting this job"
	agentStatusBusy    = "busy"
	agentStatusOffline = "offline"
)

// Store holds all application state in memory. Jobs and agents leave the store
// only as copies, so callers can read them without its lock.
type Store struct {
	mu     sync.RWMutex
	jobs   map[string]*models.Job
	agents map[string]*models.Agent
	logs   map[string][]models.LogLine // job ID -> log lines
	logSeq map[string]int              // last numbered batch stored, by job

	// SSE subscribers for log streaming, keyed by job ID.
	logSubs   map[string][]chan struct{}
	logSubsMu sync.RWMutex

	now func() time.Time
}

// New creates an empty store.
func New() *Store {
	return &Store{
		jobs:    make(map[string]*models.Job),
		agents:  make(map[string]*models.Agent),
		logs:    make(map[string][]models.LogLine),
		logSeq:  make(map[string]int),
		logSubs: make(map[string][]chan struct{}),
		now:     time.Now,
	}
}

// --- Jobs ---

// CreateJob adds a new job to the queue.
func (s *Store) CreateJob(req *models.SubmitJobRequest) *models.Job {
	s.mu.Lock()
	defer s.mu.Unlock()

	job := &models.Job{
		ID:        newID(),
		Name:      req.Name,
		Command:   req.Command,
		Shell:     req.Shell,
		Env:       req.Env,
		Labels:    trimLabels(req.Labels),
		Status:    models.JobStatusPending,
		CreatedAt: s.now(),
	}
	s.jobs[job.ID] = job
	return snapshot(job)
}

// GetJob returns a snapshot of a job by ID.
func (s *Store) GetJob(id string) (*models.Job, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expireLocked()
	j, ok := s.jobs[id]
	if !ok {
		return nil, false
	}
	return snapshot(j), true
}

// ListJobs returns all jobs, newest first.
func (s *Store) ListJobs() []*models.Job {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expireLocked()
	result := make([]*models.Job, 0, len(s.jobs))
	for _, j := range s.jobs {
		result = append(result, snapshot(j))
	}
	slices.SortFunc(result, func(a, b *models.Job) int {
		return cmp.Or(b.CreatedAt.Compare(a.CreatedAt), cmp.Compare(a.ID, b.ID))
	})
	return result
}

// ClaimJob assigns to an agent the oldest pending job whose labels it all has.
// Returns nil if there is none or the agent already runs a job.
func (s *Store) ClaimJob(agentID string) *models.Job {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expireLocked()

	// An agent without a record gets nothing: no silence would ever fail its job.
	agent, ok := s.agents[agentID]
	if !ok || agent.CurrentJob != "" {
		return nil
	}

	var oldest *models.Job
	for _, j := range s.jobs {
		if j.Status != models.JobStatusPending || !hasAll(agent.Labels, j.Labels) {
			continue
		}
		if oldest == nil || j.CreatedAt.Before(oldest.CreatedAt) {
			oldest = j
		}
	}

	if oldest == nil {
		return nil
	}

	now := s.now()
	oldest.Status = models.JobStatusRunning
	oldest.AgentID = agentID
	oldest.StartedAt = &now

	// The silence allowed for the job counts from the claim, not from the poll
	// that may have started long before it.
	agent.LastSeen = now
	agent.Status = agentStatusBusy
	agent.CurrentJob = oldest.ID

	return snapshot(oldest)
}

// CompleteJob records the result an agent reports for a job it is running.
// A finished job never changes, so a late or repeated report is refused. It
// does not expire agents first: a report shows that its agent is alive, so it
// counts unless someone has already been told that the job was lost.
func (s *Store) CompleteJob(jobID, agentID string, result *models.AgentJobResult) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	job, err := s.runningJobLocked(jobID, agentID)
	if err != nil {
		return err
	}

	status := models.JobStatusFailed
	if result.ExitCode == 0 && result.Error == "" {
		status = models.JobStatusSucceeded
	}
	exitCode := result.ExitCode
	job.ExitCode = &exitCode
	// The job keeps the command's outcome; its log says that it has gaps.
	if result.LostLogLines > 0 {
		s.logs[jobID] = append(s.logs[jobID], models.LogLine{
			Timestamp: s.now(),
			Stream:    "stderr",
			Text:      fmt.Sprintf("oficina: %d log lines may be missing, their upload failed", result.LostLogLines),
		})
	}
	s.finishLocked(job, status, result.Error)
	return nil
}

// AbandonJob is called when an agent asks for work: it is idle, so a job still
// assigned to it will never be reported.
func (s *Store) AbandonJob(agentID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	agent, ok := s.agents[agentID]
	if !ok {
		return fmt.Errorf("agent %s: %w", agentID, ErrNotFound)
	}
	agent.LastSeen = s.now()
	if job, ok := s.jobs[agent.CurrentJob]; ok {
		s.finishLocked(job, models.JobStatusFailed, errAgentMovedOn)
	}
	// It may have been marked offline while it was silent.
	agent.Status = agentStatusOnline
	return nil
}

func (s *Store) runningJobLocked(jobID, agentID string) (*models.Job, error) {
	job, ok := s.jobs[jobID]
	if !ok {
		return nil, fmt.Errorf("job %s: %w", jobID, ErrNotFound)
	}
	if job.Status != models.JobStatusRunning || job.AgentID != agentID {
		return nil, fmt.Errorf("job %s is %s: %w", jobID, job.Status, ErrConflict)
	}
	if agent, ok := s.agents[agentID]; ok {
		agent.LastSeen = s.now()
	}
	return job, nil
}

// finishLocked ends a running job and frees its agent.
func (s *Store) finishLocked(job *models.Job, status models.JobStatus, reason string) {
	now := s.now()
	job.Status = status
	job.Error = reason
	job.EndedAt = &now

	if agent, ok := s.agents[job.AgentID]; ok && agent.CurrentJob == job.ID {
		agent.Status = agentStatusOnline
		agent.CurrentJob = ""
	}
	s.notify(job.ID)
}

// expireLocked marks silent agents offline and fails the jobs they were running.
func (s *Store) expireLocked() {
	now := s.now()
	for _, a := range s.agents {
		if now.Sub(a.LastSeen) <= agentOfflineThreshold {
			continue
		}
		if job, ok := s.jobs[a.CurrentJob]; ok {
			s.finishLocked(job, models.JobStatusFailed, errAgentSilent)
		}
		a.Status = agentStatusOffline
	}
}

// CancelJob marks a pending job as cancelled.
func (s *Store) CancelJob(jobID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expireLocked()

	job, ok := s.jobs[jobID]
	if !ok {
		return fmt.Errorf("job %s not found", jobID)
	}
	if job.Status != models.JobStatusPending {
		return fmt.Errorf("job %s is %s, not pending", jobID, job.Status)
	}

	job.Status = models.JobStatusCancelled
	now := s.now()
	job.EndedAt = &now
	s.notify(jobID)
	return nil
}

// --- Agents ---

// RegisterAgent adds an agent, or updates the record of the process that is
// registering again. An ID belongs to one process: a new one takes over the
// name of an offline agent, but not its ID.
func (s *Store) RegisterAgent(req *models.AgentRegisterRequest) *models.Agent {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expireLocked()

	var agent *models.Agent
	for id, a := range s.agents {
		if a.Name != req.Name {
			continue
		}
		// Agents that send no instance ID are told apart by name only.
		if a.InstanceID == req.InstanceID {
			agent = a
		} else if a.Status == agentStatusOffline {
			delete(s.agents, id)
		}
	}

	if agent == nil {
		agent = &models.Agent{ID: newID(), Name: req.Name, InstanceID: req.InstanceID}
		s.agents[agent.ID] = agent
	}
	agent.OS = req.OS
	agent.Arch = req.Arch
	agent.Labels = trimLabels(req.Labels)
	agent.LastSeen = s.now()
	agent.Status = agentStatusOnline
	if agent.CurrentJob != "" {
		agent.Status = agentStatusBusy
	}
	return snapshot(agent)
}

// Heartbeat updates an agent's last-seen time.
func (s *Store) Heartbeat(agentID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	agent, ok := s.agents[agentID]
	if !ok {
		return fmt.Errorf("agent %s not found", agentID)
	}
	agent.LastSeen = s.now()
	agent.Status = agentStatusOnline
	if agent.CurrentJob != "" {
		agent.Status = agentStatusBusy
	}
	return nil
}

// ListAgents returns all agents with updated status.
func (s *Store) ListAgents() []*models.Agent {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.expireLocked()
	result := make([]*models.Agent, 0, len(s.agents))
	for _, a := range s.agents {
		result = append(result, snapshot(a))
	}
	return result
}

// --- Logs ---

// AppendLogs adds log lines from the agent running a job and notifies SSE
// subscribers. A numbered batch that is already stored is accepted and ignored,
// so that the agent can retry an upload whose answer it never got.
func (s *Store) AppendLogs(jobID, agentID string, seq int, lines []models.LogLine) error {
	s.mu.Lock()
	if _, err := s.runningJobLocked(jobID, agentID); err != nil {
		s.mu.Unlock()
		return err
	}
	if seq > 0 {
		if seq <= s.logSeq[jobID] {
			s.mu.Unlock()
			return nil
		}
		s.logSeq[jobID] = seq
	}
	s.logs[jobID] = append(s.logs[jobID], lines...)
	s.mu.Unlock()

	s.notify(jobID)
	return nil
}

// notify wakes the job's subscribers. A subscriber that has not yet read its
// last wake-up needs no second one.
func (s *Store) notify(jobID string) {
	s.logSubsMu.RLock()
	defer s.logSubsMu.RUnlock()
	for _, ch := range s.logSubs[jobID] {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

// LogsSince returns the job's log lines from index n on, and its status at the
// same moment. ok is false for an unknown job.
func (s *Store) LogsSince(jobID string, n int) (lines []models.LogLine, status models.JobStatus, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expireLocked()

	job, ok := s.jobs[jobID]
	if !ok {
		return nil, "", false
	}
	all := s.logs[jobID]
	return all[min(n, len(all)):], job.Status, true
}

// SubscribeLogs returns a channel that signals that the job has news to read
// with LogsSince. Call UnsubscribeLogs when done.
func (s *Store) SubscribeLogs(jobID string) chan struct{} {
	ch := make(chan struct{}, 1)
	s.logSubsMu.Lock()
	s.logSubs[jobID] = append(s.logSubs[jobID], ch)
	s.logSubsMu.Unlock()
	return ch
}

// UnsubscribeLogs removes a log subscriber.
func (s *Store) UnsubscribeLogs(jobID string, ch chan struct{}) {
	s.logSubsMu.Lock()
	defer s.logSubsMu.Unlock()

	s.logSubs[jobID] = slices.DeleteFunc(s.logSubs[jobID], func(sub chan struct{}) bool {
		return sub == ch
	})
	if len(s.logSubs[jobID]) == 0 {
		delete(s.logSubs, jobID)
	}
}

// trimLabels drops surrounding spaces and empty labels. Case matters.
func trimLabels(labels []string) []string {
	var clean []string
	for _, label := range labels {
		if label = strings.TrimSpace(label); label != "" {
			clean = append(clean, label)
		}
	}
	return clean
}

func hasAll(have, want []string) bool {
	return !slices.ContainsFunc(want, func(label string) bool {
		return !slices.Contains(have, label)
	})
}

// snapshot returns a shallow copy. The store replaces the maps, slices and
// pointers inside a job or agent and never writes through them.
func snapshot[T any](v *T) *T {
	cp := *v
	return &cp
}

func newID() string {
	var buf [8]byte
	_, _ = rand.Read(buf[:])
	return fmt.Sprintf("%x", buf)
}
