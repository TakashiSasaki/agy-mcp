//go:build linux

package manager

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/tphakala/agy-mcp/v2/internal/config"
)

func TestParseSystemdDaemonShow(t *testing.T) {
	for _, tc := range []struct {
		name, raw, path string
	}{
		{
			name: "systemd output",
			raw: "MainPID=722577\n" +
				"ExecStart={ path=/home/ubuntu/.local/opt/agy/managed/current/agy ; argv[]=/home/ubuntu/.local/opt/agy/managed/current/agy remote-control serve ; ignore_errors=no }\n" +
				"ActiveState=active\n",
			path: "/home/ubuntu/.local/opt/agy/managed/current/agy",
		},
		{
			name: "leading whitespace and unterminated last line",
			raw:  "MainPID=722577\r\n \tExecStart={ path=/test/current bin/agy}\r\nActiveState=active",
			path: "/test/current bin/agy",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			active, pid, execPath := parseSystemdDaemonShow(tc.raw)
			if active != "active" || pid != 722577 || execPath != tc.path {
				t.Fatalf("parseSystemdDaemonShow = (%q, %d, %q), want (active, 722577, %q)", active, pid, execPath, tc.path)
			}
		})
	}
}

func TestInspectDaemonExecutableState(t *testing.T) {
	dir := t.TempDir()
	managed := filepath.Join(dir, "managed")
	relA := filepath.Join(managed, "releases", "aaa")
	relB := filepath.Join(managed, "releases", "bbb")
	if err := os.MkdirAll(relA, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(relB, 0o755); err != nil {
		t.Fatal(err)
	}
	binA := filepath.Join(relA, "agy")
	binB := filepath.Join(relB, "agy")
	if err := os.WriteFile(binA, []byte("a"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(binB, []byte("b"), 0o755); err != nil {
		t.Fatal(err)
	}
	currentLink := filepath.Join(managed, "current")
	if err := os.Symlink(relA, currentLink); err != nil {
		t.Fatal(err)
	}
	execPath := filepath.Join(currentLink, "agy")

	statWithProc := func(procTarget string) func(string) (os.FileInfo, error) {
		return func(path string) (os.FileInfo, error) {
			if path == "/proc/42/exe" {
				return os.Stat(procTarget)
			}
			return os.Stat(path)
		}
	}

	// 1. Current without staged
	state, advice, staged := inspectDaemonExecutableState(
		t.Context(),
		func(context.Context) (string, int, string, error) { return "active", 42, execPath, nil },
		statWithProc(binA),
	)
	if state != "current" || advice != "" || staged {
		t.Fatalf("current without staged = (%q, %q, %v)", state, advice, staged)
	}

	// 2. Current with staged release present
	stagedLink := filepath.Join(managed, "staged")
	if err := os.Symlink(relB, stagedLink); err != nil {
		t.Fatal(err)
	}
	state, advice, staged = inspectDaemonExecutableState(
		t.Context(),
		func(context.Context) (string, int, string, error) { return "active", 42, execPath, nil },
		statWithProc(binA),
	)
	if state != "current" || advice != "" || !staged {
		t.Fatalf("current with staged = (%q, %q, %v)", state, advice, staged)
	}

	// 3. Replaced (current switched to relB while daemon still runs binA)
	if err := os.Remove(currentLink); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(relB, currentLink); err != nil {
		t.Fatal(err)
	}
	state, advice, staged = inspectDaemonExecutableState(
		t.Context(),
		func(context.Context) (string, int, string, error) { return "active", 42, execPath, nil },
		statWithProc(binA),
	)
	if state != "replaced" || advice == "" || !staged {
		t.Fatalf("replaced = (%q, %q, %v)", state, advice, staged)
	}

	// 4. Missing installed path
	if err := os.Remove(currentLink); err != nil {
		t.Fatal(err)
	}
	state, advice, _ = inspectDaemonExecutableState(
		t.Context(),
		func(context.Context) (string, int, string, error) { return "active", 42, execPath, nil },
		statWithProc(binA),
	)
	if state != "missing" || advice == "" {
		t.Fatalf("missing = (%q, %q)", state, advice)
	}

	// 5. Inactive service
	state, advice, staged = inspectDaemonExecutableState(
		t.Context(),
		func(context.Context) (string, int, string, error) { return "inactive", 0, execPath, nil },
		os.Stat,
	)
	if state != "inactive" || advice != "" || staged {
		t.Fatalf("inactive = (%q, %q, %v)", state, advice, staged)
	}

	// 6. Query error -> unknown
	state, advice, staged = inspectDaemonExecutableState(
		t.Context(),
		func(context.Context) (string, int, string, error) { return "", 0, "", errors.New("no bus") },
		os.Stat,
	)
	if state != "unknown" || advice != "" || staged {
		t.Fatalf("query error = (%q, %q, %v)", state, advice, staged)
	}
}

func TestRuntimeInfoIncludesDaemonState(t *testing.T) {
	agy := writeProbeScript(t, "version", "")
	m := New(config.Config{AgyPath: agy, StateDir: t.TempDir()})
	m.daemonStateProbe = func(context.Context) (string, string, bool) {
		return "replaced", "restart when idle", true
	}
	info, err := m.RuntimeInfo(t.Context(), false)
	if err != nil {
		t.Fatalf("RuntimeInfo: %v", err)
	}
	if info.DaemonExecutableState != "replaced" || info.DaemonAdvice != "restart when idle" || !info.DaemonStagedPresent {
		t.Fatalf("daemon info = (%q, %q, %v)", info.DaemonExecutableState, info.DaemonAdvice, info.DaemonStagedPresent)
	}
}
