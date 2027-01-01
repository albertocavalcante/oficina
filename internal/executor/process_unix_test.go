//go:build !windows

package executor

import (
	"context"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/albertocavalcante/oficina/internal/models"
)

// A child in its own process group survives the group kill and keeps the
// output pipe open.
func TestCancelWithEscapedChild(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	start := time.Now()
	Run(ctx, &models.Job{Command: "set -m; sleep 20 & echo $!; wait", Shell: bashShell}, func(l models.LogLine) {
		if pid, err := strconv.Atoi(l.Text); err == nil {
			t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
		}
		cancel()
	})

	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Errorf("Run returned only after %v", elapsed)
	}
}
