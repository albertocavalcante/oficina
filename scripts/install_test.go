//go:build !windows

// Package scripts_test runs the install script against temporary directories.
// System commands are replaced by stubs that only record how they were called.
package scripts_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

const helperEnv = "INSTALL_TEST_SLEEP"

// The test binary stands in for the agent: with helperEnv set it just runs.
func TestMain(m *testing.M) {
	if os.Getenv(helperEnv) != "" {
		_, _ = os.Stdout.WriteString("running\n")
		time.Sleep(time.Minute)
		return
	}
	os.Exit(m.Run())
}

type sandbox struct {
	dir, installDir, home, calls string
}

// newSandbox copies the script next to a prebuilt binary and stubs uname to
// report the given system.
func newSandbox(t *testing.T, system string) *sandbox {
	t.Helper()
	root := t.TempDir()
	s := &sandbox{
		dir:        filepath.Join(root, "src"),
		installDir: filepath.Join(root, "bin"),
		home:       filepath.Join(root, "home"),
		calls:      filepath.Join(root, "calls"),
	}
	for _, d := range []string{s.dir, s.installDir, filepath.Join(s.home, "Library", "LaunchAgents"), filepath.Join(root, "stubs")} {
		if err := os.MkdirAll(d, 0o755); err != nil { //nolint:gosec // inside the test's temporary directory
			t.Fatal(err)
		}
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	record := "#!/bin/sh\necho \"$(basename \"$0\") $*\" >>\"$CALLS\"\n"
	files := map[string]string{
		filepath.Join(s.dir, "oficina-agent-"+strings.ToLower(system)+"-amd64"): read(t, self),
		filepath.Join(s.dir, "install.sh"):                                      read(t, "install.sh"),
		filepath.Join(root, "stubs", "uname"):                                   "#!/bin/sh\n[ \"$1\" = -s ] && echo " + system + " || echo x86_64\n",
		filepath.Join(root, "stubs", "systemctl"):                               record,
		filepath.Join(root, "stubs", "launchctl"):                               record,
		filepath.Join(root, "stubs", "restorecon"):                              record,
		filepath.Join(root, "stubs", "sudo"):                                    "#!/bin/sh\nif [ \"$1\" = tee ]; then cat >/dev/null; else \"$@\"; fi\n",
	}
	for path, content := range files {
		if err := os.WriteFile(path, []byte(content), 0o755); err != nil { //nolint:gosec // the stubs must be executable
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", filepath.Join(root, "stubs")+":"+os.Getenv("PATH"))
	t.Setenv("HOME", s.home)
	t.Setenv("CALLS", s.calls)
	return s
}

func read(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path) //nolint:gosec // paths built by the test
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func (s *sandbox) install(t *testing.T, args ...string) {
	t.Helper()
	all := append([]string{filepath.Join(s.dir, "install.sh"), "--server", "http://localhost:1", "--name", "a1", "--install-dir", s.installDir}, args...)
	out, err := exec.CommandContext(context.Background(), "bash", all...).CombinedOutput() //nolint:gosec // runs the script under test
	if err != nil {
		t.Fatalf("install.sh: %v\n%s", err, out)
	}
}

func TestUpgradeWhileRunning(t *testing.T) {
	s := newSandbox(t, "Linux")
	s.install(t)
	installed := filepath.Join(s.installDir, "oficina-agent")

	cmd := exec.CommandContext(t.Context(), installed) //nolint:gosec // runs the copy the test installed
	cmd.Env = append(os.Environ(), helperEnv+"=1")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	if _, err := stdout.Read(make([]byte, 1)); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(installed)
	if err != nil {
		t.Fatal(err)
	}

	s.install(t)

	after, err := os.Stat(installed)
	if err != nil {
		t.Fatal(err)
	}
	if os.SameFile(before, after) {
		t.Error("the running binary was overwritten in place")
	}
	if after.Mode().Perm() != 0o755 {
		t.Errorf("mode = %v, want 0755", after.Mode().Perm())
	}
	if entries, _ := os.ReadDir(s.installDir); len(entries) != 1 {
		t.Errorf("install dir holds %v, want only the binary", entries)
	}
}

func TestServiceRunsTheNewBinary(t *testing.T) {
	const writable = 2 // W_OK
	if syscall.Access("/etc/systemd/system", writable) == nil {
		t.Skip("the script would write to the real /etc/systemd/system")
	}
	tests := []struct {
		system string
		want   []string // the last service manager calls, in order
	}{
		{"Linux", []string{"systemctl daemon-reload", "systemctl enable oficina-agent", "systemctl restart oficina-agent"}},
		{"Darwin", []string{"launchctl unload", "launchctl load"}},
	}
	for _, tt := range tests {
		t.Run(tt.system, func(t *testing.T) {
			s := newSandbox(t, tt.system)
			s.install(t, "--service")

			var calls []string
			for line := range strings.Lines(read(t, s.calls)) {
				if strings.HasPrefix(line, "restorecon") {
					continue
				}
				line = strings.TrimSpace(line)
				if strings.HasPrefix(line, "launchctl") {
					line = strings.Join(strings.Fields(line)[:2], " ")
				}
				calls = append(calls, line)
			}
			if !slices.Equal(calls, tt.want) {
				t.Errorf("calls = %q, want %q", calls, tt.want)
			}
		})
	}
}
