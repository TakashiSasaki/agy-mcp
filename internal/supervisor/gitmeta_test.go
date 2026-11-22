package supervisor

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestCaptureEndGitMetadata(t *testing.T) {
	dir := t.TempDir()
	runGit := func(args ...string) string {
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

	runGit("init", "-b", "feature/wave2")
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit("add", "a.txt")
	runGit("commit", "-m", "first")
	wantHead := runGit("rev-parse", "HEAD")

	head, branch := captureEndGitMetadata(dir)
	if head != wantHead {
		t.Fatalf("head = %q, want %q", head, wantHead)
	}
	if branch != "feature/wave2" {
		t.Fatalf("branch = %q, want feature/wave2", branch)
	}

	nonGit := t.TempDir()
	if h, b := captureEndGitMetadata(nonGit); h != "" || b != "" {
		t.Fatalf("non-git dir returned (%q, %q), want empty", h, b)
	}
}
