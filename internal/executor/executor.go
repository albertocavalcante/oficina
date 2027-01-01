// Package executor runs commands and streams output.
package executor

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"time"
	"unicode/utf8"

	"github.com/albertocavalcante/oficina/internal/models"
)

const (
	shellCmd     = "cmd"
	maxLineBytes = 1 << 20
)

// Result holds the outcome of a command execution.
type Result struct {
	ExitCode int
	Error    string
}

// Run executes a job command and calls onLine for each output line.
func Run(ctx context.Context, job *models.Job, onLine func(models.LogLine)) Result {
	shell, flag := shellCommand(job.Shell)
	cmd := exec.CommandContext(ctx, shell, flag, job.Command) //nolint:gosec // executing user-provided commands is the core purpose
	setupProcessGroup(cmd)

	// Inherit parent environment and overlay job-specific variables.
	cmd.Env = os.Environ()
	for k, v := range job.Env {
		cmd.Env = append(cmd.Env, fmt.Sprintf("%s=%s", k, v))
	}

	// Merge stdout and stderr via a pipe.
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return Result{ExitCode: 1, Error: fmt.Sprintf("stdout pipe: %v", err)}
	}
	cmd.Stderr = cmd.Stdout // merge stderr into stdout

	if err := cmd.Start(); err != nil {
		return Result{ExitCode: 1, Error: fmt.Sprintf("start: %v", err)}
	}

	readErr := readLines(stdout, func(text string) {
		onLine(models.LogLine{
			Timestamp: time.Now(),
			Stream:    "stdout",
			Text:      text,
		})
	})
	if readErr != nil {
		// Keep draining so the command cannot block on a full pipe.
		_, _ = io.Copy(io.Discard, stdout)
	}

	if err := cmd.Wait(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return Result{ExitCode: exitErr.ExitCode()}
		}
		return Result{ExitCode: 1, Error: fmt.Sprintf("wait: %v", err)}
	}

	if readErr != nil {
		return Result{ExitCode: 1, Error: fmt.Sprintf("read output: %v", readErr)}
	}

	return Result{ExitCode: 0}
}

// readLines calls emit for each line of r, without its line ending. A line
// longer than maxLineBytes is delivered in several pieces to bound memory.
func readLines(r io.Reader, emit func(string)) error {
	br := bufio.NewReader(r)
	var line []byte
	split := false // the current line has already been emitted in part
	for {
		chunk, err := br.ReadSlice('\n')
		line = append(line, chunk...)
		complete := err == nil

		for len(line) > maxLineBytes+len("\r\n") {
			n := maxLineBytes
			for n > maxLineBytes-utf8.UTFMax && !utf8.RuneStart(line[n]) {
				n--
			}
			emit(string(line[:n]))
			line = append(line[:0], line[n:]...)
			split = true
		}

		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}

		text := line
		if complete {
			text = bytes.TrimSuffix(text[:len(text)-1], []byte("\r"))
		}
		if len(text) > maxLineBytes {
			n := maxLineBytes
			for n > maxLineBytes-utf8.UTFMax && !utf8.RuneStart(text[n]) {
				n--
			}
			emit(string(text[:n]))
			text = text[n:]
			split = true
		}
		// An empty line is output too, but an empty rest of a split line is not.
		if len(text) > 0 || (complete && !split) {
			emit(string(text))
		}
		line, split = line[:0], false

		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

func shellCommand(shell string) (executable, flag string) {
	if shell != "" {
		switch shell {
		case "pwsh", "powershell":
			return shell, "-Command"
		case shellCmd:
			return shellCmd, "/C"
		case "python", "python3":
			return shell, "-c"
		default:
			return shell, "-c"
		}
	}
	if runtime.GOOS == "windows" {
		return shellCmd, "/C"
	}
	return "sh", "-c"
}
