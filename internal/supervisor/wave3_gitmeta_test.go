package supervisor

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func initWave3GitRepo(t *testing.T, branch string) (dir string, runGit func(...string) string) {
	t.Helper()
	dir = t.TempDir()
	runGit = func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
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
	runGit("init", "-b", branch)
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("line1\nline2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "b.txt"), []byte("base\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit("add", "a.txt", "b.txt")
	runGit("commit", "-m", "initial")
	return dir, runGit
}

func TestCaptureEndGitOutcomeCommittedAndUncommittedCleanStart(t *testing.T) {
	dir, runGit := initWave3GitRepo(t, "codex/wave3")
	startHead := runGit("rev-parse", "HEAD")

	// Commit a change to a.txt (+2, -1) and leave an uncommitted edit in b.txt (+1, -0).
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("line1\nline2-edited\nline3\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit("add", "a.txt")
	runGit("commit", "-m", "second")
	endHead := runGit("rev-parse", "HEAD")

	if err := os.WriteFile(filepath.Join(dir, "b.txt"), []byte("base\nextra\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	head, branch, summary := captureEndGitOutcome(dir, startHead[:7], new(false))
	if head != endHead || branch != "codex/wave3" {
		t.Fatalf("head/branch = (%q, %q), want (%q, codex/wave3)", head, branch, endHead)
	}
	if summary == nil {
		t.Fatal("expected non-nil GitChangeSummary")
	}
	if summary.StartHead != startHead || summary.EndHead != endHead || !summary.HeadChanged {
		t.Fatalf("heads mismatch: %+v", summary)
	}
	if summary.CommitsAhead == nil || *summary.CommitsAhead != 1 {
		t.Fatalf("CommitsAhead = %v, want 1", summary.CommitsAhead)
	}
	if summary.CommittedFilesChanged == nil || *summary.CommittedFilesChanged != 1 ||
		summary.CommittedInsertions == nil || *summary.CommittedInsertions != 2 ||
		summary.CommittedDeletions == nil || *summary.CommittedDeletions != 1 {
		t.Fatalf("committed diff mismatch: %+v", summary)
	}
	if summary.WorktreeBasis != worktreeBasisCleanStart {
		t.Fatalf("WorktreeBasis = %q, want %q", summary.WorktreeBasis, worktreeBasisCleanStart)
	}
	if summary.EndWorktreeDirty == nil || !*summary.EndWorktreeDirty {
		t.Fatalf("EndWorktreeDirty = %v, want true", summary.EndWorktreeDirty)
	}
	if summary.UncommittedFilesChanged == nil || *summary.UncommittedFilesChanged != 1 ||
		summary.UncommittedInsertions == nil || *summary.UncommittedInsertions != 1 ||
		summary.UncommittedDeletions == nil || *summary.UncommittedDeletions != 0 {
		t.Fatalf("uncommitted diff mismatch: %+v", summary)
	}
}

func TestCaptureEndGitOutcomePreexistingDirtyOmitsUncommittedCounts(t *testing.T) {
	dir, runGit := initWave3GitRepo(t, "codex/wave3")
	startHead := runGit("rev-parse", "HEAD")

	// Simulate pre-existing dirty edit before job started.
	if err := os.WriteFile(filepath.Join(dir, "b.txt"), []byte("dirty before start\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	_, _, summary := captureEndGitOutcome(dir, startHead[:7], new(true))
	if summary == nil {
		t.Fatal("expected non-nil GitChangeSummary")
	}
	if summary.WorktreeBasis != worktreeBasisPreexistingDirty {
		t.Fatalf("WorktreeBasis = %q, want %q", summary.WorktreeBasis, worktreeBasisPreexistingDirty)
	}
	if summary.HeadChanged {
		t.Fatalf("HeadChanged = true, want false")
	}
	if summary.CommittedFilesChanged == nil || *summary.CommittedFilesChanged != 0 {
		t.Fatalf("CommittedFilesChanged = %v, want 0", summary.CommittedFilesChanged)
	}
	if summary.EndWorktreeDirty == nil || !*summary.EndWorktreeDirty {
		t.Fatalf("EndWorktreeDirty = %v, want true", summary.EndWorktreeDirty)
	}
	if summary.UncommittedFilesChanged != nil || summary.UncommittedInsertions != nil || summary.UncommittedDeletions != nil {
		t.Fatalf("preexisting_dirty must omit uncommitted counts to avoid false attribution, got %+v", summary)
	}
}

func TestCaptureEndGitOutcomeUnknownStartDirtyOmitsUncommittedCounts(t *testing.T) {
	dir, runGit := initWave3GitRepo(t, "codex/wave3")
	startHead := runGit("rev-parse", "HEAD")
	if err := os.WriteFile(filepath.Join(dir, "b.txt"), []byte("changed\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	_, _, summary := captureEndGitOutcome(dir, startHead, nil)
	if summary == nil {
		t.Fatal("expected non-nil GitChangeSummary")
	}
	if summary.WorktreeBasis != worktreeBasisUnknown {
		t.Fatalf("WorktreeBasis = %q, want %q", summary.WorktreeBasis, worktreeBasisUnknown)
	}
	if summary.UncommittedFilesChanged != nil {
		t.Fatalf("unknown start cleanliness must omit uncommitted counts, got %+v", summary)
	}
}

func TestCaptureEndGitOutcomeNonGitReturnsNil(t *testing.T) {
	head, branch, summary := captureEndGitOutcome(t.TempDir(), "abc1234", new(false))
	if head != "" || branch != "" || summary != nil {
		t.Fatalf("non-git returned (%q, %q, %+v), want empty/nil", head, branch, summary)
	}
}

func TestParseGitNumstatBinaryAndText(t *testing.T) {
	raw := "10\t2\tfoo.go\n-\t-\tassets/logo.png\n0\t5\tbar.txt\n"
	files, ins, del := parseGitNumstat(raw)
	if files != 3 || ins != 10 || del != 7 {
		t.Fatalf("parseGitNumstat = (%d, %d, %d), want (3, 10, 7)", files, ins, del)
	}
}
