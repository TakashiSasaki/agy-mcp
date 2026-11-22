package mcptools

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/tphakala/agy-mcp/v2/internal/config"
	"github.com/tphakala/agy-mcp/v2/internal/jobstore"
	"github.com/tphakala/agy-mcp/v2/internal/manager"
)

func TestStatusAndWaitExposeEndGitHead(t *testing.T) {
	stateDir := t.TempDir()
	mgr := manager.New(config.Config{
		StateDir: stateDir,
		AgyPath:  filepath.Join(t.TempDir(), "missing-agy"),
	})
	cs := connect(t, mgr, nil)

	store := jobstore.New(stateDir)
	start := time.Now().UTC().Add(-5 * time.Second)
	endHead := "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef"
	dir, err := store.Create(jobstore.Meta{
		ID:        "j-wire-endgit",
		StartedAt: start,
		Cwd:       "/tmp/repo",
		GitHead:   "1234567",
		GitBranch: "codex/local-enhancements",
	})
	if err != nil {
		t.Fatal(err)
	}
	resBytes := []byte(`{"status":"SUCCESS","response":"ok","num_turns":1}`)
	if err := jobstore.WriteResultDir(dir, resBytes); err != nil {
		t.Fatal(err)
	}
	code := 0
	if err := jobstore.WriteProcessDir(dir, jobstore.ProcessOutcome{
		Source:       jobstore.ProcessOutcomeSource,
		PID:          99,
		StartedAt:    &start,
		EndedAt:      time.Now().UTC(),
		ExitCode:     &code,
		EndGitHead:   endHead,
		EndGitBranch: "codex/local-enhancements",
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.WriteExitCode("j-wire-endgit", 0); err != nil {
		t.Fatal(err)
	}

	for _, toolName := range []string{toolAgyStatus, toolAgyWait} {
		res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
			Name:      toolName,
			Arguments: map[string]any{"job_id": "j-wire-endgit"},
		})
		if err != nil || res.IsError {
			t.Fatalf("%s: %+v, %v", toolName, res, err)
		}
		out := structuredMap(t, res)
		if out["end_git_head"] != endHead {
			t.Fatalf("%s end_git_head = %v, want %q", toolName, out["end_git_head"], endHead)
		}
		if out["end_git_branch"] != "codex/local-enhancements" {
			t.Fatalf("%s end_git_branch = %v, want codex/local-enhancements", toolName, out["end_git_branch"])
		}
	}
}

func TestInfoIncludesWave2RuntimeFields(t *testing.T) {
	cs := contractTestClient(t)
	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: toolAgyInfo})
	if err != nil || res.IsError {
		t.Fatalf("agy_info: %+v, %v", res, err)
	}
	out := structuredMap(t, res)
	rt, ok := out["runtime"].(map[string]any)
	if !ok {
		t.Fatalf("runtime missing: %+v", out)
	}
	if _, ok := rt["server_behind_worktree"].(bool); !ok {
		t.Fatalf("server_behind_worktree missing or non-bool: %+v", rt)
	}
	if _, ok := rt["staged_binary_present"].(bool); !ok {
		t.Fatalf("staged_binary_present missing or non-bool: %+v", rt)
	}
}
