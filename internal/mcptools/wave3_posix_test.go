//go:build linux || darwin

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
	"github.com/tphakala/agy-mcp/v2/internal/testutil"
)

// TestAgyWaitAnyReturnsFastestRealJobWithoutOverserializing spawns two real
// child-process jobs (slow=3s, fast=150ms) and verifies agy_wait_any returns
// the fast job first well before the slow job finishes, without marking the
// slow job collected.
func TestAgyWaitAnyReturnsFastestRealJobWithoutOverserializing(t *testing.T) {
	fakeAgy := testutil.WriteFakeAgy(t, testutil.FakeAgy{Stdout: "OK", Exit: 0})
	sup := filepath.Join(t.TempDir(), "fake-sup-speed")
	supScript := `#!/bin/sh
set -eu
jobdir="$2"
if grep -q "SLOW_JOB" "$jobdir/meta.json"; then
  sleep 3
  printf '{"status":"SUCCESS","response":"SLOW_DONE","num_turns":1}' > "$jobdir/result.json"
else
  sleep 0.15
  printf '{"status":"SUCCESS","response":"FAST_DONE","num_turns":1}' > "$jobdir/result.json"
fi
printf '0\n' > "$jobdir/exit_code"
`
	if err := os.WriteFile(sup, []byte(supScript), 0o700); err != nil {
		t.Fatal(err)
	}

	stateDir := t.TempDir()
	cachePath := filepath.Join(t.TempDir(), "last_conversations.json")
	if err := os.WriteFile(cachePath, []byte(`{}`), 0o644); err != nil {
		t.Fatal(err)
	}
	mgr := manager.New(config.Config{
		AgyPath:               fakeAgy,
		SupervisorExe:         sup,
		StateDir:              stateDir,
		MaxConcurrency:        4,
		DefaultTimeout:        30 * time.Second,
		ConversationIDWait:    100 * time.Millisecond,
		ConversationCacheFile: cachePath,
	})
	cs := connect(t, mgr, nil)

	startJob := func(prompt string) string {
		t.Helper()
		res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
			Name:      toolAgyRun,
			Arguments: map[string]any{"prompt": prompt, "cwd": t.TempDir()},
		})
		if err != nil || res.IsError {
			t.Fatalf("agy_run(%s): err=%v res=%+v", prompt, err, res)
		}
		id, _ := structMap(t, res.StructuredContent)["job_id"].(string)
		if id == "" {
			t.Fatal("empty job_id")
		}
		return id
	}

	slowID := startJob("SLOW_JOB")
	fastID := startJob("FAST_JOB")

	start := time.Now()
	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
		Name: toolAgyWaitAny,
		Arguments: map[string]any{
			"job_ids": []string{slowID, fastID},
			"wait":    "15s",
		},
	})
	elapsed := time.Since(start)
	if err != nil || res.IsError {
		t.Fatalf("agy_wait_any: err=%v res=%+v", err, res)
	}
	out := structMap(t, res.StructuredContent)
	if out["completed"] != true {
		t.Fatalf("completed = %v, want true", out["completed"])
	}
	if out["job_id"] != fastID {
		t.Fatalf("job_id = %v, want fast job %q (elapsed=%s)", out["job_id"], fastID, elapsed)
	}
	if elapsed >= 2500*time.Millisecond {
		t.Fatalf("agy_wait_any took %s, appears to have serialized behind slow job", elapsed)
	}
	if !mgr.Collected(fastID) {
		t.Fatal("fast job should be marked collected")
	}
	if mgr.Collected(slowID) {
		t.Fatal("slow job must not be marked collected")
	}

	// Wait for the slow job to finish cleanly before TempDir cleanup.
	waitForDone(t, mgr, slowID, "SLOW_DONE", 15*time.Second)
}

func TestAgyWaitAnyMixedRunningAndPendingCloudSync(t *testing.T) {
	mgr, stateDir := newTestManager(t, testutil.FakeAgy{Stdout: "RUNNING_DONE", Exit: 0, Sleep: 2 * time.Second})
	cs := connect(t, mgr, nil)

	runRes, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      toolAgyRun,
		Arguments: map[string]any{"prompt": "slow", "cwd": t.TempDir()},
	})
	if err != nil || runRes.IsError {
		t.Fatalf("agy_run: err=%v res=%+v", err, runRes)
	}
	runningID, _ := structMap(t, runRes.StructuredContent)["job_id"].(string)

	doneDir := createDoneFixtureJob(t, stateDir, "j-mixed-cloud", "CLOUD_TEXT", &jobstore.CloudIntent{ProjectID: "p1"}, nil)
	if err := jobstore.WriteCloudSync(doneDir, jobstore.CloudSync{
		State:  jobstore.CloudPending,
		Reason: "awaiting remote refresh",
	}); err != nil {
		t.Fatal(err)
	}

	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
		Name: toolAgyWaitAny,
		Arguments: map[string]any{
			"job_ids":        []string{runningID, "j-mixed-cloud"},
			"wait":           "50ms",
			"wait_for_cloud": true,
		},
	})
	if err != nil || res.IsError {
		t.Fatalf("agy_wait_any(mixed): err=%v res=%+v", err, res)
	}
	out := structMap(t, res.StructuredContent)
	if out["completed"] != false {
		t.Fatalf("completed = %v, want false", out["completed"])
	}
	note, _ := out["note"].(string)
	if !strings.Contains(note, "still running") || !strings.Contains(note, "cloud confirmation still pending") {
		t.Fatalf("note did not distinguish running vs pending cloud sync: %q", note)
	}

	waitForDone(t, mgr, runningID, "RUNNING_DONE", 15*time.Second)
}
