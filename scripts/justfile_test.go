//go:build !windows

package scripts_test

import (
	"context"
	"os/exec"
	"runtime"
	"strings"
	"testing"
)

// install.sh prefers a binary it finds in dist/, so the recipe that installs the
// server has to rebuild that binary, or an old one is installed again.
func TestServerServiceRecipeRebuilds(t *testing.T) {
	if _, err := exec.LookPath("just"); err != nil {
		t.Skip("just is not installed")
	}
	cmd := exec.CommandContext(context.Background(), "just", "--dry-run", "install-server-service")
	cmd.Dir = ".."
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("just: %v\n%s", err, out)
	}
	plan := string(out)
	build := strings.Index(plan, "-o dist/oficina-server-"+runtime.GOOS+"-"+runtime.GOARCH+" ./cmd/server")
	install := strings.Index(plan, "scripts/install.sh --component server")
	if build < 0 || install < build {
		t.Errorf("the server is not built before it is installed:\n%s", plan)
	}
}
