package mcptools

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/tphakala/agy-mcp/v2/internal/config"
	"github.com/tphakala/agy-mcp/v2/internal/jobstore"
	"github.com/tphakala/agy-mcp/v2/internal/manager"
)

func createDoneFixtureJob(t *testing.T, stateDir, id, response string, cloud *jobstore.CloudIntent, proc *jobstore.ProcessOutcome) string {
	t.Helper()
	store := jobstore.New(stateDir)
	start := time.Now().UTC().Add(-5 * time.Second)
	dir, err := store.Create(jobstore.Meta{
		ID:        id,
		StartedAt: start,
		Cwd:       "/tmp/repo",
		GitHead:   "1234567",
		GitBranch: "codex/local-enhancements",
		Cloud:     cloud,
	})
	if err != nil {
		t.Fatal(err)
	}
	resBytes := []byte(`{"status":"SUCCESS","response":"` + response + `","num_turns":1,"model":"gemini-4-neon-medium"}`)
	if err := jobstore.WriteResultDir(dir, resBytes); err != nil {
		t.Fatal(err)
	}
	if proc != nil {
		if err := jobstore.WriteProcessDir(dir, *proc); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.WriteExitCode(id, 0); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestAgyWaitAnySimultaneousFairnessAndSelectiveCollection(t *testing.T) {
	stateDir := t.TempDir()
	mgr := manager.New(config.Config{
		StateDir: stateDir,
		AgyPath:  filepath.Join(t.TempDir(), "missing-agy"),
	})
	createDoneFixtureJob(t, stateDir, "j-wa-a", "RES-A", nil, nil)
	createDoneFixtureJob(t, stateDir, "j-wa-b", "RES-B", nil, nil)
	cs := connect(t, mgr, nil)

	// include_result=false must not mark ANY job collected.
	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
		Name: toolAgyWaitAny,
		Arguments: map[string]any{
			"job_ids":        []string{"j-wa-a", "j-wa-b"},
			"include_result": false,
		},
	})
	if err != nil || res.IsError {
		t.Fatalf("agy_wait_any(include_result=false): err=%v res=%+v", err, res)
	}
	out := structuredMap(t, res)
	if out["completed"] != true {
		t.Fatalf("completed = %v, want true", out["completed"])
	}
	cj, ok := out["completed_job"].(map[string]any)
	if !ok {
		t.Fatalf("missing completed_job: %+v", out)
	}
	if cj["result_included"] != false || cj["result"] != nil {
		t.Fatalf("expected omitted result body, got %+v", cj)
	}
	if mgr.Collected("j-wa-a") || mgr.Collected("j-wa-b") {
		t.Fatal("include_result=false must not mark any job collected")
	}

	// Default include_result=true must mark ONLY the selected job collected, never the sibling.
	res1, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      toolAgyWaitAny,
		Arguments: map[string]any{"job_ids": []string{"j-wa-a", "j-wa-b"}},
	})
	if err != nil || res1.IsError {
		t.Fatalf("agy_wait_any #1: err=%v res=%+v", err, res1)
	}
	out1 := structuredMap(t, res1)
	firstID, _ := out1["job_id"].(string)
	otherID := "j-wa-b"
	if firstID == "j-wa-b" {
		otherID = "j-wa-a"
	}
	if !mgr.Collected(firstID) {
		t.Fatalf("selected job %s should be marked collected", firstID)
	}
	if mgr.Collected(otherID) {
		t.Fatalf("unrelated ready job %s must NOT be marked collected", otherID)
	}

	// Next call rotates fairly to the other simultaneous ready job.
	res2, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      toolAgyWaitAny,
		Arguments: map[string]any{"job_ids": []string{"j-wa-a", "j-wa-b"}},
	})
	if err != nil || res2.IsError {
		t.Fatalf("agy_wait_any #2: err=%v res=%+v", err, res2)
	}
	out2 := structuredMap(t, res2)
	if secondID, _ := out2["job_id"].(string); secondID != otherID {
		t.Fatalf("fair rotation expected %s, got %s", otherID, secondID)
	}
}

func TestAgyWaitAnyMissingAndInvalidInputs(t *testing.T) {
	stateDir := t.TempDir()
	mgr := manager.New(config.Config{
		StateDir: stateDir,
		AgyPath:  filepath.Join(t.TempDir(), "missing-agy"),
	})
	createDoneFixtureJob(t, stateDir, "j-wa-ok", "OK", nil, nil)
	cs := connect(t, mgr, nil)

	cases := []struct {
		name string
		args map[string]any
		want string
	}{
		{name: "empty list", args: map[string]any{"job_ids": []string{}}, want: "at least one"},
		{name: "invalid wait", args: map[string]any{"job_ids": []string{"j-wa-ok"}, "wait": "-5s"}, want: "invalid wait"},
		{name: "mixed missing id", args: map[string]any{"job_ids": []string{"j-wa-ok", "j-does-not-exist"}}, want: "j-does-not-exist"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: toolAgyWaitAny, Arguments: tc.args})
			if err == nil && !res.IsError {
				t.Fatalf("expected error, got %+v", res)
			}
			text := ""
			if err != nil {
				text = err.Error()
			} else {
				for _, c := range res.Content {
					if content, ok := c.(*mcp.TextContent); ok {
						text = content.Text
						break
					}
				}
			}
			if !strings.Contains(text, tc.want) {
				t.Fatalf("error = %q, want substring %q", text, tc.want)
			}
		})
	}
}

func TestAgyWaitAnyPendingCloudSyncDistinction(t *testing.T) {
	stateDir := t.TempDir()
	mgr := manager.New(config.Config{
		StateDir: stateDir,
		AgyPath:  filepath.Join(t.TempDir(), "missing-agy"),
	})
	doneDir := createDoneFixtureJob(t, stateDir, "j-cloud-1", "DONE-TEXT", &jobstore.CloudIntent{ProjectID: "p1"}, nil)
	if err := jobstore.WriteCloudSync(doneDir, jobstore.CloudSync{
		State:  jobstore.CloudPending,
		Reason: "waiting for daemon refresh",
	}); err != nil {
		t.Fatal(err)
	}
	cs := connect(t, mgr, nil)

	// wait_for_cloud=true times out and explicitly explains execution finished while cloud sync is pending.
	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
		Name: toolAgyWaitAny,
		Arguments: map[string]any{
			"job_ids":        []string{"j-cloud-1"},
			"wait":           "50ms",
			"wait_for_cloud": true,
		},
	})
	if err != nil || res.IsError {
		t.Fatalf("wait_for_cloud=true: err=%v res=%+v", err, res)
	}
	out := structuredMap(t, res)
	if out["completed"] != false {
		t.Fatalf("completed = %v, want false", out["completed"])
	}
	note, _ := out["note"].(string)
	if !strings.Contains(note, "finished execution") || !strings.Contains(note, "cloud confirmation is still pending") {
		t.Fatalf("note did not distinguish execution-finished vs pending cloud sync: %q", note)
	}
	if mgr.Collected("j-cloud-1") {
		t.Fatal("pending cloud sync timeout must not mark job collected")
	}

	// wait_for_cloud=false returns immediately with execution result and cloud_sync_state=pending.
	res, err = cs.CallTool(t.Context(), &mcp.CallToolParams{
		Name: toolAgyWaitAny,
		Arguments: map[string]any{
			"job_ids":        []string{"j-cloud-1"},
			"wait_for_cloud": false,
		},
	})
	if err != nil || res.IsError {
		t.Fatalf("wait_for_cloud=false: err=%v res=%+v", err, res)
	}
	out = structuredMap(t, res)
	if out["completed"] != true || out["job_id"] != "j-cloud-1" {
		t.Fatalf("unexpected wait_for_cloud=false output: %+v", out)
	}
	cj := out["completed_job"].(map[string]any)
	if cj["cloud_sync_state"] != jobstore.CloudPending {
		t.Fatalf("completed_job.cloud_sync_state = %v, want pending", cj["cloud_sync_state"])
	}
}

func TestAgyWaitAny45sCapAndInfoCatalog(t *testing.T) {
	t.Setenv(envSyncWaitCap, "")
	got, err := parseWait("10m")
	if err != nil {
		t.Fatalf("parseWait(10m): %v", err)
	}
	if got != 45*time.Second {
		t.Fatalf("parseWait(10m) = %s, want 45s cap", got)
	}

	cs := contractTestClient(t)
	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: toolAgyInfo})
	if err != nil || res.IsError {
		t.Fatalf("agy_info: err=%v res=%+v", err, res)
	}
	out := structuredMap(t, res)
	if out["max_inline_wait"] != "45s" {
		t.Fatalf("max_inline_wait = %v, want 45s", out["max_inline_wait"])
	}
	rawNames, _ := out["tool_names"].([]any)
	names := make([]string, 0, len(rawNames))
	for _, n := range rawNames {
		if s, ok := n.(string); ok {
			names = append(names, s)
		}
	}
	if !slices.Contains(names, toolAgyWaitAny) {
		t.Fatalf("agy_info.tool_names missing %q: %v", toolAgyWaitAny, names)
	}
}

func TestStatusWaitAndWaitAnyExposeGitChangeSummaryAndEffectiveModel(t *testing.T) {
	stateDir := t.TempDir()
	mgr := manager.New(config.Config{
		StateDir: stateDir,
		AgyPath:  filepath.Join(t.TempDir(), "missing-agy"),
	})
	start := time.Now().UTC().Add(-5 * time.Second)
	code := 0
	endHead := "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef"
	createDoneFixtureJob(t, stateDir, "j-wire-w3", "ok", nil, &jobstore.ProcessOutcome{
		Source:       jobstore.ProcessOutcomeSource,
		PID:          99,
		StartedAt:    &start,
		EndedAt:      time.Now().UTC(),
		ExitCode:     &code,
		EndGitHead:   endHead,
		EndGitBranch: "codex/local-enhancements",
		GitChangeSummary: &jobstore.GitChangeSummary{
			StartHead:               "1234567000000000000000000000000000000000",
			EndHead:                 endHead,
			HeadChanged:             true,
			CommitsAhead:            new(1),
			CommittedFilesChanged:   new(2),
			CommittedInsertions:     new(10),
			CommittedDeletions:      new(4),
			StartWorktreeDirty:      new(false),
			EndWorktreeDirty:        new(false),
			UncommittedFilesChanged: new(0),
			UncommittedInsertions:   new(0),
			UncommittedDeletions:    new(0),
			WorktreeBasis:           "clean_start",
		},
	})
	cs := connect(t, mgr, nil)

	for _, toolName := range []string{toolAgyStatus, toolAgyWait} {
		res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
			Name:      toolName,
			Arguments: map[string]any{"job_id": "j-wire-w3", "include_result": false},
		})
		if err != nil || res.IsError {
			t.Fatalf("%s: err=%v res=%+v", toolName, err, res)
		}
		out := structuredMap(t, res)
		assertWave3StatusFields(t, toolName, out, endHead)
	}

	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      toolAgyWaitAny,
		Arguments: map[string]any{"job_ids": []string{"j-wire-w3"}, "include_result": false},
	})
	if err != nil || res.IsError {
		t.Fatalf("agy_wait_any: err=%v res=%+v", err, res)
	}
	out := structuredMap(t, res)
	cj, ok := out["completed_job"].(map[string]any)
	if !ok {
		t.Fatalf("missing completed_job: %+v", out)
	}
	assertWave3StatusFields(t, toolAgyWaitAny, cj, endHead)
}

func assertWave3StatusFields(t *testing.T, toolName string, out map[string]any, endHead string) {
	t.Helper()
	if out["end_git_head"] != endHead {
		t.Fatalf("%s end_git_head = %v, want %q", toolName, out["end_git_head"], endHead)
	}
	if out["effective_model"] != "gemini-4-neon-medium" || out["effective_model_source"] != manager.ModelSourceCLIResult {
		t.Fatalf("%s effective_model = (%v, %v), want (gemini-4-neon-medium, cli_result)", toolName, out["effective_model"], out["effective_model_source"])
	}
	gcs, ok := out["git_change_summary"].(map[string]any)
	if !ok {
		t.Fatalf("%s missing git_change_summary: %+v", toolName, out)
	}
	if gcs["head_changed"] != true || gcs["committed_files_changed"] != float64(2) || gcs["worktree_basis"] != "clean_start" {
		t.Fatalf("%s unexpected git_change_summary: %+v", toolName, gcs)
	}
}
