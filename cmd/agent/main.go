// Package main is the entry point for the oficina agent.
package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"sync"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/albertocavalcante/oficina/internal/executor"
	"github.com/albertocavalcante/oficina/internal/models"
)

const (
	httpTimeout           = 30 * time.Second
	logFlushInterval      = 500 * time.Millisecond
	logBatchSize          = 50
	logBatchBytes         = 1 << 20 // long lines must not add up to a huge upload
	pollRetryDelay        = 5 * time.Second
	longPollClientTimeout = 35 * time.Second
	logChannelSize        = 256

	// heartbeatInterval must stay well below the server's offline threshold:
	// a running job fails when its agent is silent for longer than that.
	heartbeatInterval = 15 * time.Second

	// Once the agent is stopping, its uploads get these much longer. Together
	// they stay under the 10 seconds a container runtime waits before SIGKILL.
	logStopGrace     = 4 * time.Second
	resultStopGrace  = 8 * time.Second
	attemptStopGrace = 3 * time.Second
	uploadAttempts   = 4
	resultRetryDelay = time.Second
	errAgentStopped  = "agent stopped"
)

func main() {
	var (
		serverURL string
		name      string
		labels    []string
	)

	cmd := &cobra.Command{
		Use:   "oficina-agent",
		Short: "Oficina polling agent",
		RunE: func(_ *cobra.Command, _ []string) error {
			if name == "" {
				h, _ := os.Hostname()
				name = h
			}

			logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{
				Level: slog.LevelInfo,
			}))

			ctx, stop := notifyShutdown(context.Background())
			defer stop()
			// A second signal ends the agent at once.
			context.AfterFunc(ctx, stop)

			agent := &agentRunner{
				serverURL:  serverURL,
				name:       name,
				instanceID: newInstanceID(),
				labels:     labels,
				logger:     logger,
				client:     &http.Client{Timeout: httpTimeout},
				pollClient: &http.Client{Timeout: longPollClientTimeout},
				retryDelay: resultRetryDelay,
				heartbeat:  heartbeatInterval,
			}

			return agent.run(ctx)
		},
	}

	cmd.Flags().StringVar(&serverURL, "server", "http://localhost:8080", "oficina server URL")
	cmd.Flags().StringVar(&name, "name", "", "agent name (default: hostname)")
	cmd.Flags().StringSliceVar(&labels, "labels", nil, "agent labels (e.g. windows,x64)")

	if err := cmd.Execute(); err != nil {
		os.Exit(1)
	}
}

// notifyShutdown cancels the context on Ctrl+C and on SIGTERM, which service
// managers and container runtimes send.
func notifyShutdown(parent context.Context) (context.Context, context.CancelFunc) {
	return signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
}

// errUnknownAgent reports that the server has no record of this agent.
var errUnknownAgent = errors.New("the server does not know this agent")

type agentRunner struct {
	serverURL  string
	name       string
	instanceID string     // tells this process apart from others with its name
	idMu       sync.Mutex // guards agentID, which a heartbeat can change
	agentID    string
	labels     []string
	logger     *slog.Logger
	client     *http.Client // short requests (register, logs, result)
	pollClient *http.Client // long-poll with extended timeout
	retryDelay time.Duration
	heartbeat  time.Duration // interval between heartbeats during a job
}

func (a *agentRunner) run(ctx context.Context) error {
	if err := a.join(ctx); err != nil {
		return fmt.Errorf("registration failed: %w", err)
	}

	// rejoined is set between registering again and the next accepted poll.
	rejoined := false

	// Poll loop.
	a.logger.Info("polling for jobs", "server", a.serverURL)
	for {
		select {
		case <-ctx.Done():
			a.logger.Info("shutting down")
			return nil
		default:
		}

		job, err := a.pollForJob(ctx)
		// A server that forgets the agent again at once is asked again only
		// after the usual pause.
		if errors.Is(err, errUnknownAgent) && !rejoined {
			rejoined = true
			a.logger.Warn("registering again", "reason", err)
			err = a.join(ctx)
		} else {
			rejoined = false
		}
		if err != nil {
			if ctx.Err() != nil {
				continue // stopping, the request was cancelled
			}
			a.logger.Error("poll error", "error", err)
			select {
			case <-ctx.Done():
			case <-time.After(pollRetryDelay):
			}
			continue
		}
		if job == nil {
			continue // long-poll returned 204, loop immediately
		}

		a.logger.Info("job received", "id", job.ID, "name", job.Name)
		a.executeJob(ctx, job)
	}
}

// join registers with the server and adopts the ID it assigns.
func (a *agentRunner) join(ctx context.Context) error {
	agent, err := a.register(ctx)
	if err != nil {
		return err
	}
	a.idMu.Lock()
	a.agentID = agent.ID
	a.idMu.Unlock()
	a.logger.Info("registered with server", "agent_id", agent.ID, "name", agent.Name)
	return nil
}

// id returns the ID the server assigned to this agent.
func (a *agentRunner) id() string {
	a.idMu.Lock()
	defer a.idMu.Unlock()
	return a.agentID
}

func newInstanceID() string {
	var buf [16]byte
	_, _ = rand.Read(buf[:])
	return hex.EncodeToString(buf[:])
}

func (a *agentRunner) register(ctx context.Context) (*models.Agent, error) {
	req := models.AgentRegisterRequest{
		Name:       a.name,
		InstanceID: a.instanceID,
		OS:         runtime.GOOS,
		Arch:       runtime.GOARCH,
		Labels:     a.labels,
	}

	body, _ := json.Marshal(req)
	httpReq, err := http.NewRequestWithContext(ctx, "POST", a.serverURL+"/api/agents/register", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := a.client.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("server answered %s", resp.Status)
	}

	var agent models.Agent
	if err := json.NewDecoder(resp.Body).Decode(&agent); err != nil {
		return nil, err
	}
	return &agent, nil
}

func (a *agentRunner) pollForJob(ctx context.Context) (*models.Job, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", a.serverURL+"/api/agent/next", http.NoBody)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Agent-ID", a.id())

	resp, err := a.pollClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNoContent:
		return nil, nil
	case http.StatusNotFound:
		return nil, errUnknownAgent
	default:
		return nil, fmt.Errorf("server answered %s", resp.Status)
	}

	var job models.Job
	if err := json.NewDecoder(resp.Body).Decode(&job); err != nil {
		return nil, err
	}
	return &job, nil
}

// sendHeartbeats tells the server that the agent is alive while it works and
// is not polling. It runs until ctx is done.
func (a *agentRunner) sendHeartbeats(ctx context.Context) {
	interval := cmp.Or(a.heartbeat, heartbeatInterval)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}

		err := a.beat(ctx, interval)
		if errors.Is(err, errUnknownAgent) {
			// A busy agent does not poll, so this is where it finds out.
			a.logger.Warn("registering again", "reason", err)
			err = a.join(ctx)
		}
		if err != nil && ctx.Err() == nil {
			a.logger.Warn("heartbeat failed", "error", err)
		}
	}
}

// beatClient never reuses a connection. A heartbeat that hits its deadline just
// as its response arrives makes the transport close that connection, which a
// pooled one may by then be lending to a log or result upload.
var beatClient = &http.Client{Transport: unpooledTransport()}

func unpooledTransport() *http.Transport {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DisableKeepAlives = true
	return transport
}

// beat sends one heartbeat. It gives up after timeout, so that a stalled
// request does not hold back the next one.
func (a *agentRunner) beat(ctx context.Context, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, "POST", a.serverURL+"/api/agent/heartbeat", http.NoBody)
	if err != nil {
		return err
	}
	req.Header.Set("X-Agent-ID", a.id())
	resp, err := beatClient.Do(req)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return errUnknownAgent
	}
	return nil
}

func (a *agentRunner) executeJob(ctx context.Context, job *models.Job) {
	// Heartbeats continue while the agent stops, until the job is reported.
	beatCtx, stopBeats := context.WithCancel(context.WithoutCancel(ctx))
	defer stopBeats()
	var beats sync.WaitGroup
	beats.Go(func() { a.sendHeartbeats(beatCtx) })
	// The poll loop may register again only once the heartbeats are over.
	defer func() {
		stopBeats()
		beats.Wait()
	}()

	// Uploads outlive a stopping agent. Each grace counts from the stop, and is
	// shared by all the uploads of its kind.
	logCtx, cancelLogs := cancelAfterStop(context.WithoutCancel(ctx), ctx, logStopGrace)
	defer cancelLogs()
	resultCtx, cancelResult := cancelAfterStop(context.WithoutCancel(ctx), ctx, resultStopGrace)
	defer cancelResult()

	// Buffer log lines and flush periodically.
	var logBuf []models.LogLine
	logBytes := 0
	batches, lost := 0, 0
	// While the uploads fail, each later batch is tried only once: retrying them
	// all would hold back the command, whose output waits behind the uploads.
	logAttempts := uploadAttempts
	flushTicker := time.NewTicker(logFlushInterval)
	defer flushTicker.Stop()

	logCh := make(chan models.LogLine, logChannelSize)
	doneCh := make(chan executor.Result, 1)

	// Run command in goroutine.
	go func() {
		result := executor.Run(ctx, job, func(line models.LogLine) {
			logCh <- line
		})
		doneCh <- result
	}()

	// Collect and flush logs.
	flush := func() {
		if len(logBuf) == 0 {
			return
		}
		batches++
		batch := models.AgentLogBatch{Seq: batches, Lines: logBuf}
		err := a.sendLogs(logCtx, ctx, job.ID, batch, logAttempts)
		logAttempts = uploadAttempts
		if err != nil {
			logAttempts = 1
			a.logger.Error("failed to send logs", "job_id", job.ID, "lines", len(logBuf), "error", err)
			lost += len(logBuf)
		}
		logBuf, logBytes = logBuf[:0], 0
	}
	add := func(line models.LogLine) {
		logBuf = append(logBuf, line)
		logBytes += len(line.Text)
		if len(logBuf) >= logBatchSize || logBytes >= logBatchBytes {
			flush()
		}
	}

	var result executor.Result
	running := true
	for running {
		select {
		case line := <-logCh:
			add(line)
		case <-flushTicker.C:
			flush()
		case result = <-doneCh:
			running = false
			// Say why a command that was killed with the agent failed.
			if ctx.Err() != nil && result.ExitCode != 0 && result.Error == "" {
				result.Error = errAgentStopped
			}
		}
	}

	// Drain remaining log lines.
	close(logCh)
	for line := range logCh {
		add(line)
	}
	flush()

	// Report result.
	a.sendResult(resultCtx, ctx, job.ID, models.AgentJobResult{
		ExitCode:     result.ExitCode,
		Error:        result.Error,
		LostLogLines: lost,
	})
	a.logger.Info("job finished", "id", job.ID, "exit_code", result.ExitCode)
}

// cancelAfterStop returns a child of parent that is also cancelled grace after
// stopping is done.
func cancelAfterStop(parent, stopping context.Context, grace time.Duration) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(parent)
	unregister := context.AfterFunc(stopping, func() {
		select {
		case <-ctx.Done():
		case <-time.After(grace):
			cancel()
		}
	})
	return ctx, func() {
		unregister()
		cancel()
	}
}

func (a *agentRunner) sendLogs(
	ctx, stopping context.Context, jobID string, batch models.AgentLogBatch, attempts int,
) error {
	body, _ := json.Marshal(batch)
	return a.deliver(ctx, stopping, jobID, "log", body, attempts)
}

// sendResult matters most: a lost result would leave the job running.
func (a *agentRunner) sendResult(ctx, stopping context.Context, jobID string, result models.AgentJobResult) {
	body, _ := json.Marshal(result)
	if err := a.deliver(ctx, stopping, jobID, "result", body, uploadAttempts); err != nil {
		a.logger.Error("failed to send result", "job_id", jobID, "error", err)
	}
}

// deliver reports part of a job's outcome, retrying network and server errors.
// ctx bounds the whole upload; stopping says that the agent is shutting down,
// which shortens each attempt.
func (a *agentRunner) deliver(
	ctx, stopping context.Context, jobID, what string, body []byte, attempts int,
) error {
	var err error
	for attempt := 1; attempt <= attempts; attempt++ {
		// A stalled attempt must leave time for another one.
		attemptCtx, cancelAttempt := cancelAfterStop(ctx, stopping, attemptStopGrace)
		var retry bool
		retry, err = a.report(attemptCtx, jobID, what, body)
		cancelAttempt()
		if !retry || ctx.Err() != nil {
			break
		}
		if attempt < attempts {
			select {
			case <-ctx.Done():
			case <-time.After(a.retryDelay):
			}
		}
	}
	return err
}

// report posts part of a job's outcome. retry is true when another attempt
// could succeed.
func (a *agentRunner) report(ctx context.Context, jobID, what string, body []byte) (retry bool, err error) {
	req, err := http.NewRequestWithContext(ctx, "POST", a.serverURL+"/api/agent/jobs/"+jobID+"/"+what, bytes.NewReader(body))
	if err != nil {
		return false, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Agent-ID", a.id())

	resp, err := a.client.Do(req)
	if err != nil {
		return true, err
	}
	_ = resp.Body.Close()
	if resp.StatusCode >= http.StatusBadRequest {
		return resp.StatusCode >= http.StatusInternalServerError,
			fmt.Errorf("server answered %s", resp.Status)
	}
	return false, nil
}
