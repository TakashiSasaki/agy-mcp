//go:build linux

package mcptools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/tphakala/agy-mcp/v2/internal/config"
	"github.com/tphakala/agy-mcp/v2/internal/jobstore"
	"github.com/tphakala/agy-mcp/v2/internal/manager"
	"github.com/tphakala/agy-mcp/v2/internal/procstat"
	"github.com/tphakala/agy-mcp/v2/internal/streamjson"
)

func TestAgyListJobsExposesRunningProgress(t *testing.T) {
	stateDir := t.TempDir()
	mgr := manager.New(config.Config{
		StateDir: stateDir,
		AgyPath:  filepath.Join(t.TempDir(), "missing-agy"),
	})
	cs := connect(t, mgr, nil)

	bootBytes, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		t.Skipf("cannot read boot_id: %v", err)
	}
	stat, err := procstat.Read(os.Getpid())
	if err != nil {
		t.Fatalf("procstat.Read: %v", err)
	}

	store := jobstore.New(stateDir)
	updatedAt := time.Date(2026, 11, 22, 6, 15, 0, 0, time.UTC)
	runDir, err := store.Create(jobstore.Meta{
		ID:             "j-mcp-running",
		StartedAt:      time.Now().UTC().Add(-15 * time.Second),
		PID:            os.Getpid(),
		StartTimeTicks: stat.StartTicks,
		BootID:         strings.TrimSpace(string(bootBytes)),
		Cwd:            "/tmp/repo",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := jobstore.WriteProgressDir(runDir, jobstore.Progress{
		StepIndex: 7,
		StepType:  "tool",
		StepState: streamjson.StateActive,
		ToolName:  "run_command",
		UpdatedAt: updatedAt,
	}); err != nil {
		t.Fatal(err)
	}

	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      toolAgyListJobs,
		Arguments: map[string]any{"state": "running"},
	})
	if err != nil || res.IsError {
		t.Fatalf("agy_list_jobs: %+v, %v", res, err)
	}
	out := structuredMap(t, res)
	jobs, ok := out["jobs"].([]any)
	if !ok || len(jobs) != 1 {
		t.Fatalf("unexpected jobs: %+v", out)
	}
	job := jobs[0].(map[string]any)
	if job["step_index"] != float64(7) {
		t.Fatalf("step_index = %v, want 7", job["step_index"])
	}
	if job["tool_name"] != "run_command" {
		t.Fatalf("tool_name = %v, want run_command", job["tool_name"])
	}
	if elapsed, ok := job["elapsed"].(string); !ok || elapsed == "" {
		t.Fatalf("elapsed = %v, want non-empty string", job["elapsed"])
	}
	if job["progress_updated_at"] != updatedAt.UTC().Format(time.RFC3339Nano) {
		t.Fatalf("progress_updated_at = %v, want %q", job["progress_updated_at"], updatedAt.UTC().Format(time.RFC3339Nano))
	}
}
