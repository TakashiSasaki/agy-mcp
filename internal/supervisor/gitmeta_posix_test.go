//go:build !windows

package supervisor

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tphakala/agy-mcp/v2/internal/jobstore"
)

func TestSupervisorRecordsPostCommitEndGitHead(t *testing.T) {
	repoDir := t.TempDir()
	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repoDir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}

	runGit("init", "-b", "codex/local-enhancements")
	if err := os.WriteFile(filepath.Join(repoDir, "file.txt"), []byte("start\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit("add", "file.txt")
	runGit("commit", "-m", "initial")
	startHead := runGit("rev-parse", "HEAD")

	fakeAgy := filepath.Join(t.TempDir(), "fake-agy")
	script := `#!/bin/sh
set -eu
echo "updated" >> file.txt
GIT_AUTHOR_NAME=Test GIT_AUTHOR_EMAIL=test@example.com GIT_COMMITTER_NAME=Test GIT_COMMITTER_EMAIL=test@example.com git add file.txt
GIT_AUTHOR_NAME=Test GIT_AUTHOR_EMAIL=test@example.com GIT_COMMITTER_NAME=Test GIT_COMMITTER_EMAIL=test@example.com git commit -q -m "job commit"
printf '{"event":"result","result":{"status":"SUCCESS","response":"committed","num_turns":1}}\n'
`
	if err := os.WriteFile(fakeAgy, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	store := jobstore.New(t.TempDir())
	jobDir, err := store.Create(jobstore.Meta{
		ID:           "j-sup-git",
		AgyPath:      fakeAgy,
		Args:         []string{"-p", "--output-format", "stream-json"},
		Cwd:          repoDir,
		ExecutionCwd: repoDir,
		GitHead:      startHead[:7],
		GitBranch:    "codex/local-enhancements",
		StartedAt:    time.Now().UTC(),
		Timeout:      30 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}

	if err := Run(jobDir); err != nil {
		t.Fatalf("supervisor.Run: %v", err)
	}

	endHead := runGit("rev-parse", "HEAD")
	if endHead == startHead {
		t.Fatal("expected fake agy to advance HEAD")
	}

	proc, err := jobstore.ReadProcessDir(jobDir)
	if err != nil {
		t.Fatalf("ReadProcessDir: %v", err)
	}
	if proc.EndGitHead != endHead {
		t.Fatalf("ProcessOutcome.EndGitHead = %q, want %q", proc.EndGitHead, endHead)
	}
	if proc.EndGitBranch != "codex/local-enhancements" {
		t.Fatalf("ProcessOutcome.EndGitBranch = %q, want codex/local-enhancements", proc.EndGitBranch)
	}
}
