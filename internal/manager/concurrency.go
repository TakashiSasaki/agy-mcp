package manager

import (
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// Workspace lock modes accepted by StartRequest.WorkspaceLock.
const (
	WorkspaceLockAuto      = "auto"
	WorkspaceLockExclusive = "exclusive"
	WorkspaceLockShared    = "shared"
)

// gate enforces a global concurrency cap and per-conversation serialization so
// concurrent agy sessions on one conversation cannot trigger the known
// session-lock hang. It is in-process only; crossLock (keylock.go) extends the same per-key
// serialization across sibling agy-mcp processes that share one state dir. The
// Manager pairs them in admit/releaseKey/forceAdmit (admit.go). StartJob also
// enforces the global concurrency cap and workspace lock policy across sibling
// processes sharing AGY_MCP_STATE_DIR via acquireAdmissionLock and scanLiveJobs.
type gate struct {
	mu       sync.Mutex
	max      int
	inFlight int
	keys     map[string]bool
}

func newGate(maxJobs int) *gate {
	if maxJobs <= 0 {
		maxJobs = 1
	}
	return &gate{max: maxJobs, keys: map[string]bool{}}
}

// acquireOutcome reports whether tryAcquire reserved a slot and, when it did
// not, why. The caller turns the cause into a precise error instead of always
// blaming a conversation/directory conflict (a refusal can also be the global
// cap, which is a different thing to tell the user).
type acquireOutcome int

const (
	acquireOK      acquireOutcome = iota // slot reserved
	acquireKeyBusy                       // another job already holds this conversation key
	acquireAtCap                         // the global concurrency cap is reached
)

// tryAcquire reserves a slot. An empty key skips per-key serialization but still
// counts against the global cap. The per-key check comes first so that when both
// causes apply (the cap is full and this key is already held) the more specific
// key conflict is reported.
func (g *gate) tryAcquire(key string) acquireOutcome {
	g.mu.Lock()
	defer g.mu.Unlock()
	if key != "" && g.keys[key] {
		return acquireKeyBusy
	}
	if g.inFlight >= g.max {
		return acquireAtCap
	}
	g.inFlight++
	if key != "" {
		g.keys[key] = true
	}
	return acquireOK
}

// cap returns the configured global concurrency cap, so callers can name the
// limit in an at-capacity error. It is set once in newGate and never mutated.
func (g *gate) cap() int { return g.max }

func (g *gate) hasInFlight() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.inFlight > 0
}

// forceAcquire reserves a slot and key for a job that is already running (a
// restored job whose agy session exists regardless of the gate), so the gate
// accounts for it. Unlike tryAcquire it ignores the cap: a live job must be
// counted even when live jobs exceed max (for example the cap was lowered across a
// restart), which then correctly blocks new runs until enough restored jobs drain.
// It still returns false without double-counting when the key is already held, so
// the caller starts exactly one liveness watcher per key.
func (g *gate) forceAcquire(key string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if key != "" && g.keys[key] {
		return false
	}
	g.inFlight++
	if key != "" {
		g.keys[key] = true
	}
	return true
}

func (g *gate) release(key string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.inFlight > 0 {
		g.inFlight--
	} else {
		// A release without a matching acquire means a gate-lifecycle bug (a double
		// release, or a release on a key that was never acquired). The clamp keeps
		// inFlight from going negative and silently raising the cap; log it so the
		// regression surfaces instead of hiding.
		log.Printf("gate release underflow for key %q (released more than acquired)", key)
	}
	if key != "" {
		delete(g.keys, key)
	}
}

// keyFor returns the serialization key for a request.
//
// A run with a resolved conversation id serializes on that conversation, because
// two agy runs touching one conversation can trigger the session-lock hang. That
// is a constraint of agy itself and is unrelated to how agy-mcp learns a run's
// conversation id.
//
// A fresh run (no conversation id) returns "" here and uses workspace lock
// policy (resolveWorkspaceLock) rather than the conversation key lock.
func keyFor(req StartRequest) string {
	if req.ConversationID != "" {
		return "conv:" + req.ConversationID
	}
	return ""
}

// findGitWorktreeRoot walks upward from canonical dir to locate the nearest Git
// worktree root (a .git directory or gitfile carrying a "gitdir:" line).
func findGitWorktreeRoot(dir string) string {
	if dir == "" {
		return ""
	}
	cur := filepath.Clean(dir)
	for {
		dotGit := filepath.Join(cur, ".git")
		info, err := os.Lstat(dotGit)
		if err == nil {
			if info.IsDir() {
				return cur
			}
			if info.Mode().IsRegular() {
				f, oerr := os.Open(dotGit)
				if oerr == nil {
					var buf [4096]byte
					n, _ := io.ReadFull(f, buf[:])
					_ = f.Close()
					if strings.HasPrefix(strings.TrimSpace(string(buf[:n])), "gitdir:") {
						return cur
					}
				}
			}
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return ""
		}
		cur = parent
	}
}

// resolveWorkspaceLock derives the effective workspace lock target key and mode
// from canonical cwd and requested WorkspaceLock mode.
func resolveWorkspaceLock(cwd, mode string) (lockKey, resolvedMode string) {
	if cwd == "" {
		return "", ""
	}
	root := findGitWorktreeRoot(cwd)
	target := "cwd:" + cwd
	if root != "" {
		target = "wt:" + root
	}
	switch mode {
	case WorkspaceLockExclusive:
		return target, WorkspaceLockExclusive
	case WorkspaceLockShared:
		return target, WorkspaceLockShared
	default:
		// "", WorkspaceLockAuto: exclusive on Git worktrees, unlocked outside Git.
		if root != "" {
			return target, WorkspaceLockExclusive
		}
		return "", ""
	}
}

// workspaceLocksConflict reports whether a running job's workspace lock policy
// conflicts with an incoming request's workspace lock policy.
func workspaceLocksConflict(activeCwd, activeKey, activeMode, reqCwd, reqKey, reqMode string) bool {
	if activeKey == "" && activeMode == "" {
		activeKey, activeMode = resolveWorkspaceLock(activeCwd, "")
	}
	if activeKey != "" && reqKey != "" && activeKey == reqKey {
		return reqMode == WorkspaceLockExclusive || activeMode == WorkspaceLockExclusive
	}
	if reqMode == WorkspaceLockExclusive && activeKey == "" && activeCwd != "" && reqCwd != "" && activeCwd == reqCwd {
		return true
	}
	if activeMode == WorkspaceLockExclusive && reqKey == "" && activeCwd != "" && reqCwd != "" && activeCwd == reqCwd {
		return true
	}
	return false
}
