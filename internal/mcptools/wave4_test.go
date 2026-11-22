package mcptools

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/tphakala/agy-mcp/v2/internal/config"
	"github.com/tphakala/agy-mcp/v2/internal/jobstore"
	"github.com/tphakala/agy-mcp/v2/internal/manager"
	"github.com/tphakala/agy-mcp/v2/internal/streamjson"
	_ "modernc.org/sqlite"
)

func TestAgyListJobsExposesTerminalMetadataOverMCP(t *testing.T) {
	stateDir := t.TempDir()
	mgr := manager.New(config.Config{
		StateDir: stateDir,
		AgyPath:  filepath.Join(t.TempDir(), "missing-agy"),
	})
	cs := connect(t, mgr, nil)

	store := jobstore.New(stateDir)
	doneHead := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	failHead := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

	doneDir, err := store.Create(jobstore.Meta{
		ID:        "j-mcp-done",
		StartedAt: time.Now().UTC().Add(-20 * time.Second),
		Cwd:       "/tmp/repo",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := jobstore.WriteProcessDir(doneDir, jobstore.ProcessOutcome{
		Source:       jobstore.ProcessOutcomeSource,
		ExitCode:     new(0),
		EndGitHead:   doneHead,
		EndGitBranch: "codex/local-enhancements",
	}); err != nil {
		t.Fatal(err)
	}
	donePayload, _ := json.Marshal(streamjson.Result{Status: streamjson.StatusSuccess, Response: "ok", NumTurns: 1})
	if err := os.WriteFile(filepath.Join(doneDir, jobstore.ResultFile), donePayload, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := store.WriteExitCode("j-mcp-done", 0); err != nil {
		t.Fatal(err)
	}

	failDir, err := store.Create(jobstore.Meta{
		ID:        "j-mcp-failed",
		StartedAt: time.Now().UTC().Add(-10 * time.Second),
		Cwd:       "/tmp/repo",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := jobstore.WriteProcessDir(failDir, jobstore.ProcessOutcome{
		Source:       jobstore.ProcessOutcomeSource,
		ExitCode:     new(1),
		EndGitHead:   failHead,
		EndGitBranch: "codex/local-enhancements",
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(failDir, jobstore.ErrFile),
		[]byte(`AGY_ERROR: {"status":"INVALID_ARGUMENT","retryable":false,"short_error":"bad model"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := store.WriteExitCode("j-mcp-failed", 1); err != nil {
		t.Fatal(err)
	}

	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      toolAgyListJobs,
		Arguments: map[string]any{},
	})
	if err != nil || res.IsError {
		t.Fatalf("agy_list_jobs: %+v, %v", res, err)
	}
	out := structuredMap(t, res)
	jobs, ok := out["jobs"].([]any)
	if !ok || len(jobs) != 2 {
		t.Fatalf("unexpected jobs: %+v", out)
	}

	byID := make(map[string]map[string]any, len(jobs))
	for _, item := range jobs {
		m := item.(map[string]any)
		byID[m["job_id"].(string)] = m
	}

	done := byID["j-mcp-done"]
	if done["end_git_head"] != doneHead || done["end_git_branch"] != "codex/local-enhancements" {
		t.Fatalf("done job missing end git metadata: %+v", done)
	}
	if _, hasReason := done["failure_reason"]; hasReason {
		t.Fatalf("done job should omit failure_reason: %+v", done)
	}
	if _, hasRetryable := done["retryable"]; hasRetryable {
		t.Fatalf("done job should omit retryable: %+v", done)
	}

	failed := byID["j-mcp-failed"]
	if failed["end_git_head"] != failHead || failed["end_git_branch"] != "codex/local-enhancements" {
		t.Fatalf("failed job missing end git metadata: %+v", failed)
	}
	if failed["failure_reason"] != manager.ReasonAgyError {
		t.Fatalf("failed job failure_reason = %v, want %q", failed["failure_reason"], manager.ReasonAgyError)
	}
	retryable, hasRetryable := failed["retryable"]
	if !hasRetryable || retryable != false {
		t.Fatalf("failed job retryable = (%v, present=%v), want (false, true)", retryable, hasRetryable)
	}
}

func TestAgyListProjectsDuplicateRootDisambiguationOverMCP(t *testing.T) {
	tempDir := t.TempDir()
	projectsDir := filepath.Join(tempDir, "projects")
	dataDir := filepath.Join(tempDir, "data")
	sharedRoot := filepath.Join(tempDir, "agy-mcp")
	uniqueRoot := filepath.Join(tempDir, "unique-repo")
	for _, dir := range []string{projectsDir, dataDir, sharedRoot, uniqueRoot} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	writeProj := func(filename, id, name, root string) {
		t.Helper()
		b, err := json.Marshal(map[string]any{
			"id":   id,
			"name": name,
			"projectResources": map[string]any{
				"resources": []map[string]any{{"folderUri": root}},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(projectsDir, filename), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	writeProj("dup-inactive.json", "914f77b1-0000-0000-0000-000000000000", "agy-mcp", sharedRoot)
	writeProj("dup-active.json", "c5f32b28-0000-0000-0000-000000000000", "agy-mcp", sharedRoot)
	writeProj("unique.json", "unique-proj-id", "unique-repo", uniqueRoot)

	dbPath := filepath.Join(tempDir, "conversation_summaries.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`
		CREATE TABLE conversation_summaries (
			conversation_id TEXT,
			project_id TEXT,
			last_modified_time INTEGER
		);
		INSERT INTO conversation_summaries VALUES ('c1', 'c5f32b28-0000-0000-0000-000000000000', 1795320000);
		INSERT INTO conversation_summaries VALUES ('c2', 'c5f32b28-0000-0000-0000-000000000000', 1795325000);
	`); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	mgr := manager.New(config.Config{StateDir: t.TempDir()})
	mgr.SetProjectDirsForTest(projectsDir, dataDir)
	mgr.SetConversationsDBPathForTest(dbPath)
	cs := connect(t, mgr, nil)

	for _, compact := range []bool{true, false} {
		res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
			Name: toolAgyListProjects,
			Arguments: map[string]any{
				"compact": compact,
			},
		})
		if err != nil || res.IsError {
			t.Fatalf("agy_list_projects(compact=%v): %+v, %v", compact, res, err)
		}
		sc := structuredMap(t, res)
		field := "projects"
		if compact {
			field = "compact_projects"
		}
		items, ok := sc[field].([]any)
		if !ok || len(items) != 3 {
			t.Fatalf("compact=%v: expected 3 items in %s, got %+v", compact, field, sc)
		}
		first := items[0].(map[string]any)
		second := items[1].(map[string]any)
		third := items[2].(map[string]any)

		if first["id"] != "c5f32b28-0000-0000-0000-000000000000" {
			t.Fatalf("compact=%v: first project = %v, want active c5f32b28", compact, first["id"])
		}
		if first["preferred"] != true || first["duplicate_root_count"] != float64(2) {
			t.Fatalf("compact=%v: active duplicate project missing disambiguation hints: %+v", compact, first)
		}
		if second["id"] != "914f77b1-0000-0000-0000-000000000000" {
			t.Fatalf("compact=%v: second project = %v, want inactive 914f77b1", compact, second["id"])
		}
		if _, hasPreferred := second["preferred"]; hasPreferred {
			t.Fatalf("compact=%v: inactive duplicate should omit preferred: %+v", compact, second)
		}
		if second["duplicate_root_count"] != float64(2) {
			t.Fatalf("compact=%v: inactive duplicate missing duplicate_root_count=2: %+v", compact, second)
		}
		if third["id"] != "unique-proj-id" {
			t.Fatalf("compact=%v: third project = %v, want unique-proj-id", compact, third["id"])
		}
		if _, hasPreferred := third["preferred"]; hasPreferred {
			t.Fatalf("compact=%v: unique project should omit preferred: %+v", compact, third)
		}
		if _, hasDup := third["duplicate_root_count"]; hasDup {
			t.Fatalf("compact=%v: unique project should omit duplicate_root_count: %+v", compact, third)
		}
	}
}
