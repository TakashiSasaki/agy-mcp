//go:build !windows

package supervisor

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tphakala/agy-mcp/v2/internal/jobstore"
)

func TestSupervisorRecordsGroundedGitChangeSummary(t *testing.T) {
	t.Run("clean start records committed and uncommitted stats", func(t *testing.T) {
		repoDir, runGit := initWave3GitRepo(t, "codex/local-enhancements")
		startHead := runGit("rev-parse", "HEAD")

		fakeAgy := filepath.Join(t.TempDir(), "fake-agy")
		script := `#!/bin/sh
set -eu
echo "committed line" >> a.txt
GIT_AUTHOR_NAME=Test GIT_AUTHOR_EMAIL=test@example.com GIT_COMMITTER_NAME=Test GIT_COMMITTER_EMAIL=test@example.com git add a.txt
GIT_AUTHOR_NAME=Test GIT_AUTHOR_EMAIL=test@example.com GIT_COMMITTER_NAME=Test GIT_COMMITTER_EMAIL=test@example.com git commit -q -m "job commit"
echo "working tree edit" >> b.txt
printf '{"event":"result","result":{"status":"SUCCESS","response":"done","num_turns":1}}\n'
`
		if err := os.WriteFile(fakeAgy, []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}

		store := jobstore.New(t.TempDir())
		jobDir, err := store.Create(jobstore.Meta{
			ID:           "j-sup-change-clean",
			AgyPath:      fakeAgy,
			Args:         []string{"-p", "--output-format", "stream-json"},
			Cwd:          repoDir,
			ExecutionCwd: repoDir,
			GitHead:      startHead[:7],
			GitBranch:    "codex/local-enhancements",
			GitDirty:     new(false),
			StartedAt:    time.Now().UTC(),
			Timeout:      30 * time.Second,
		})
		if err != nil {
			t.Fatal(err)
		}

		if err := Run(jobDir); err != nil {
			t.Fatalf("supervisor.Run: %v", err)
		}

		proc, err := jobstore.ReadProcessDir(jobDir)
		if err != nil {
			t.Fatalf("ReadProcessDir: %v", err)
		}
		if proc.GitChangeSummary == nil {
			t.Fatal("ProcessOutcome.GitChangeSummary is nil")
		}
		s := proc.GitChangeSummary
		if !s.HeadChanged || s.CommitsAhead == nil || *s.CommitsAhead != 1 {
			t.Fatalf("expected 1 commit ahead, got %+v", s)
		}
		if s.CommittedFilesChanged == nil || *s.CommittedFilesChanged != 1 {
			t.Fatalf("CommittedFilesChanged = %v, want 1", s.CommittedFilesChanged)
		}
		if s.WorktreeBasis != worktreeBasisCleanStart {
			t.Fatalf("WorktreeBasis = %q, want clean_start", s.WorktreeBasis)
		}
		if s.UncommittedFilesChanged == nil || *s.UncommittedFilesChanged != 1 {
			t.Fatalf("UncommittedFilesChanged = %v, want 1", s.UncommittedFilesChanged)
		}
	})

	t.Run("preexisting dirty start omits uncommitted counts", func(t *testing.T) {
		repoDir, runGit := initWave3GitRepo(t, "codex/local-enhancements")
		startHead := runGit("rev-parse", "HEAD")
		if err := os.WriteFile(filepath.Join(repoDir, "b.txt"), []byte("dirty before\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		fakeAgy := filepath.Join(t.TempDir(), "fake-agy")
		script := `#!/bin/sh
set -eu
printf '{"event":"result","result":{"status":"SUCCESS","response":"read-only","num_turns":1}}\n'
`
		if err := os.WriteFile(fakeAgy, []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}

		store := jobstore.New(t.TempDir())
		jobDir, err := store.Create(jobstore.Meta{
			ID:           "j-sup-change-dirty",
			AgyPath:      fakeAgy,
			Args:         []string{"-p", "--output-format", "stream-json"},
			Cwd:          repoDir,
			ExecutionCwd: repoDir,
			GitHead:      startHead[:7],
			GitBranch:    "codex/local-enhancements",
			GitDirty:     new(true),
			StartedAt:    time.Now().UTC(),
			Timeout:      30 * time.Second,
		})
		if err != nil {
			t.Fatal(err)
		}

		if err := Run(jobDir); err != nil {
			t.Fatalf("supervisor.Run: %v", err)
		}

		proc, err := jobstore.ReadProcessDir(jobDir)
		if err != nil {
			t.Fatalf("ReadProcessDir: %v", err)
		}
		if proc.GitChangeSummary == nil {
			t.Fatal("ProcessOutcome.GitChangeSummary is nil")
		}
		if proc.GitChangeSummary.WorktreeBasis != worktreeBasisPreexistingDirty {
			t.Fatalf("WorktreeBasis = %q, want preexisting_dirty", proc.GitChangeSummary.WorktreeBasis)
		}
		if proc.GitChangeSummary.UncommittedFilesChanged != nil {
			t.Fatalf("preexisting dirty job must omit uncommitted counts, got %+v", proc.GitChangeSummary)
		}
	})
}
