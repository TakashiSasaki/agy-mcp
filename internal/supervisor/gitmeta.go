package supervisor

import (
	"context"
	"encoding/hex"
	"os/exec"
	"strings"
	"time"
)

func validGitCommitID(head string) bool {
	if len(head) != 40 && len(head) != 64 {
		return false
	}
	_, err := hex.DecodeString(head)
	return err == nil
}

// captureEndGitMetadata best-effort reads the post-execution full Git commit
// SHA and branch of cwd. Failures or non-Git directories return empty strings.
func captureEndGitMetadata(cwd string) (head, branch string) {
	if cwd == "" {
		return "", ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	out, err := exec.CommandContext(ctx, "git", "-C", cwd, "rev-parse", "--verify", "HEAD^{commit}").Output()
	if err != nil {
		return "", ""
	}
	h := strings.ToLower(strings.TrimSpace(string(out)))
	if !validGitCommitID(h) {
		return "", ""
	}
	head = h

	if bOut, err := exec.CommandContext(ctx, "git", "-C", cwd, "symbolic-ref", "-q", "HEAD").Output(); err == nil {
		if b, ok := strings.CutPrefix(strings.TrimSpace(string(bOut)), "refs/heads/"); ok && b != "" {
			branch = b
		}
	}
	return head, branch
}
