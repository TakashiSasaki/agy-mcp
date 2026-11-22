package supervisor

import (
	"context"
	"encoding/hex"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/tphakala/agy-mcp/v2/internal/jobstore"
)

const (
	worktreeBasisCleanStart       = "clean_start"
	worktreeBasisPreexistingDirty = "preexisting_dirty"
	worktreeBasisUnknown          = "unknown"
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

// captureEndGitOutcome collects post-execution Git HEAD, branch, and a grounded
// before/after change summary. Uncommitted working-tree diff stats are reported
// only when startDirty was explicitly false (clean_start) so pre-existing dirty
// edits are never misattributed to the job.
func captureEndGitOutcome(cwd, startHead string, startDirty *bool) (head, branch string, summary *jobstore.GitChangeSummary) {
	head, branch = captureEndGitMetadata(cwd)
	if head == "" {
		return "", "", nil
	}

	basis := worktreeBasisUnknown
	var startDirtyCopy *bool
	if startDirty != nil {
		v := *startDirty
		startDirtyCopy = &v
		if v {
			basis = worktreeBasisPreexistingDirty
		} else {
			basis = worktreeBasisCleanStart
		}
	}

	s := &jobstore.GitChangeSummary{
		EndHead:            head,
		StartWorktreeDirty: startDirtyCopy,
		WorktreeBasis:      basis,
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	if startHead != "" {
		if out, err := exec.CommandContext(ctx, "git", "-C", cwd, "rev-parse", "--verify", startHead+"^{commit}").Output(); err == nil {
			startFull := strings.ToLower(strings.TrimSpace(string(out)))
			if validGitCommitID(startFull) {
				s.StartHead = startFull
				s.HeadChanged = startFull != head
				if s.HeadChanged {
					if cntOut, err := exec.CommandContext(ctx, "git", "-C", cwd, "rev-list", "--count", startFull+".."+head).Output(); err == nil {
						if n, err := strconv.Atoi(strings.TrimSpace(string(cntOut))); err == nil && n >= 0 {
							s.CommitsAhead = new(n)
						}
					}
					if diffOut, err := exec.CommandContext(ctx, "git", "-C", cwd, "diff", "--numstat", startFull, head).Output(); err == nil {
						files, ins, del := parseGitNumstat(string(diffOut))
						s.CommittedFilesChanged = new(files)
						s.CommittedInsertions = new(ins)
						s.CommittedDeletions = new(del)
					}
				} else {
					s.CommitsAhead = new(0)
					s.CommittedFilesChanged = new(0)
					s.CommittedInsertions = new(0)
					s.CommittedDeletions = new(0)
				}
			}
		}
	}

	if stOut, err := exec.CommandContext(ctx, "git", "-C", cwd, "status", "--porcelain", "-uno").Output(); err == nil {
		endDirty := strings.TrimSpace(string(stOut)) != ""
		s.EndWorktreeDirty = new(endDirty)
		if basis == worktreeBasisCleanStart {
			if endDirty {
				if diffOut, err := exec.CommandContext(ctx, "git", "-C", cwd, "diff", "--numstat", "HEAD").Output(); err == nil {
					files, ins, del := parseGitNumstat(string(diffOut))
					s.UncommittedFilesChanged = new(files)
					s.UncommittedInsertions = new(ins)
					s.UncommittedDeletions = new(del)
				}
			} else {
				s.UncommittedFilesChanged = new(0)
				s.UncommittedInsertions = new(0)
				s.UncommittedDeletions = new(0)
			}
		}
	}

	return head, branch, s
}

func parseGitNumstat(output string) (files, insertions, deletions int) {
	for line := range strings.Lines(output) {
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "\t", 3)
		if len(parts) < 3 {
			continue
		}
		files++
		if parts[0] != "-" {
			if n, err := strconv.Atoi(parts[0]); err == nil && n > 0 {
				insertions += n
			}
		}
		if parts[1] != "-" {
			if n, err := strconv.Atoi(parts[1]); err == nil && n > 0 {
				deletions += n
			}
		}
	}
	return files, insertions, deletions
}
