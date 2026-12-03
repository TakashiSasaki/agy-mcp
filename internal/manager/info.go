package manager

import (
	"context"
	"os"
	"runtime"
	"strings"
	"time"
)

const (
	executableStateUnknown  = "unknown"
	executableStateCurrent  = "current"
	executableStateMissing  = "missing"
	executableStateReplaced = "replaced"

	defaultCanonicalWorktree = "/data/agy-mcp/codex/local-enhancements"
)

type RuntimeInfo struct {
	ExecutableState       string `json:"executable_state" jsonschema:"Linux snapshot comparing this process executable inode with its current filesystem path: current, replaced, missing or unknown; other platforms report unknown. current does not establish the latest release or matching client tool metadata"`
	ExecutableAdvice      string `json:"executable_advice,omitempty" jsonschema:"recovery guidance when this process executable was replaced or its path disappeared; no restart is performed"`
	Hostname              string `json:"hostname,omitempty" jsonschema:"server host name; paths in tool arguments refer to this host, not the caller's machine; absent if unavailable"`
	OS                    string `json:"os" jsonschema:"server operating system, for interpreting server-side paths and execution capabilities"`
	Architecture          string `json:"architecture" jsonschema:"server process architecture"`
	DefaultCwd            string `json:"default_cwd" jsonschema:"server process execution directory (not a user task target; agy_run and agy_run_sync always require an explicit cwd)"`
	DefaultModel          string `json:"default_model,omitempty" jsonschema:"configured model ID; absence means agy's own default is used"`
	DefaultTimeout        string `json:"default_timeout" jsonschema:"configured job duration limit, distinct from the inline wait limit"`
	JobTTL                string `json:"job_ttl" jsonschema:"minimum retention after completion or durable first observed death without a terminal receipt; live jobs are retained and zero disables automatic expiry"`
	MaxConcurrency        int    `json:"max_concurrency" jsonschema:"maximum admitted live jobs enforced across processes sharing the state directory"`
	RunningJobs           int    `json:"running_jobs" jsonschema:"live jobs currently running across processes sharing the state directory"`
	ConcurrencyScope      string `json:"concurrency_scope" jsonschema:"shared_store; global cap and workspace locks are enforced across sibling servers sharing AGY_MCP_STATE_DIR"`
	AgyVersion            string `json:"agy_version,omitempty" jsonschema:"version verified by the CLI version probe; absent when unavailable or unsupported"`
	AgyStatus             string `json:"agy_status" jsonschema:"ok or unavailable according to the binary and minimum-version check"`
	AuthStatus            string `json:"auth_status" jsonschema:"not_checked, ok or unavailable; ok verifies model listing, not permission to execute every model"`
	AuthCheckedAt         string `json:"auth_checked_at,omitempty" jsonschema:"UTC RFC 3339 timestamp of this optional model-list authentication probe"`
	AuthDetail            string `json:"auth_detail,omitempty" jsonschema:"authentication probe diagnostic; CLI integration warnings do not by themselves imply auth failure"`
	ReadOnlyEnforced      bool   `json:"read_only_enforced" jsonschema:"false: this runtime does not provide a verified read-only execution backend"`
	BuildBranch           string `json:"build_branch,omitempty" jsonschema:"git branch for this enhanced server build ('codex/local-enhancements')"`
	CanonicalWorktree     string `json:"canonical_worktree,omitempty" jsonschema:"canonical git worktree path hosting source enhancements"`
	WorktreeHead          string `json:"worktree_head,omitempty" jsonschema:"current Git HEAD commit SHA of canonical_worktree when available"`
	ServerBehindWorktree  bool   `json:"server_behind_worktree" jsonschema:"true when server_version embeds a commit hash that differs from worktree_head"`
	StagedBinaryPath      string `json:"staged_binary_path,omitempty" jsonschema:"path to a staged replacement binary (<executable_path>.new) awaiting restart, when present on disk"`
	StagedBinaryPresent   bool   `json:"staged_binary_present" jsonschema:"true when a staged replacement binary exists at <executable_path>.new"`
	DaemonExecutableState string `json:"daemon_executable_state" jsonschema:"Linux snapshot comparing the running antigravity-cli-daemon.service executable inode with its configured ExecStart path: current, replaced, missing, inactive or unknown; other platforms report unknown"`
	DaemonAdvice          string `json:"daemon_advice,omitempty" jsonschema:"recovery guidance when antigravity-cli-daemon.service is running a replaced or missing executable; no restart is performed"`
	DaemonStagedPresent   bool   `json:"daemon_staged_present" jsonschema:"true when a staged agy release exists beside the daemon's current path and differs from the running daemon binary"`
}

func stagedBinaryState() (path string, present bool) {
	return inspectStagedBinary(os.Executable, os.Stat)
}

func inspectStagedBinary(executable func() (string, error), stat func(string) (os.FileInfo, error)) (path string, present bool) {
	exe, err := executable()
	if err != nil || exe == "" {
		return "", false
	}
	candidate := exe + ".new"
	info, err := stat(candidate)
	if err != nil || !info.Mode().IsRegular() {
		return "", false
	}
	return candidate, true
}

func worktreeHead(ctx context.Context, worktree string) string {
	if worktree == "" {
		return ""
	}
	probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	head, err := readGitHead(probeCtx, worktree)
	if err != nil {
		return ""
	}
	return head
}

// ServerBehindWorktree reports whether serverVersion embeds a +local.<sha>
// commit hash that differs from worktreeHead. Returns false when either
// revision is unavailable or unparseable.
func ServerBehindWorktree(serverVersion, worktreeHead string) bool {
	if worktreeHead == "" {
		return false
	}
	serverCommit := extractVersionCommit(serverVersion)
	if serverCommit == "" {
		return false
	}
	wh := strings.ToLower(strings.TrimSpace(worktreeHead))
	sc := strings.ToLower(serverCommit)
	return !strings.HasPrefix(wh, sc) && !strings.HasPrefix(sc, wh)
}

func extractVersionCommit(ver string) string {
	_, after, ok := strings.Cut(ver, "+local.")
	if !ok || after == "" {
		return ""
	}
	token, _, _ := strings.Cut(after, ".")
	if len(token) < 7 {
		return ""
	}
	for i := 0; i < len(token); i++ {
		c := token[i]
		switch {
		case c >= '0' && c <= '9', c >= 'a' && c <= 'f', c >= 'A' && c <= 'F':
		default:
			return ""
		}
	}
	return token
}

// RuntimeInfo never starts a model turn. Version checking is read-only; the
// optional auth check lists models and does not run Doctor's file-write probe.
func (m *Manager) RuntimeInfo(ctx context.Context, checkAuth bool) (RuntimeInfo, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return RuntimeInfo{}, err
	}
	cwd, err = normalizeCwd(cwd)
	if err != nil {
		return RuntimeInfo{}, err
	}
	m.gate.mu.Lock()
	maximum, running := m.gate.max, m.gate.inFlight
	m.gate.mu.Unlock()
	if sharedRunning, err := m.countLiveJobs(); err == nil && sharedRunning > running {
		running = sharedRunning
	}
	canonical := m.canonicalWorktree
	if canonical == "" {
		canonical = defaultCanonicalWorktree
	}
	out := RuntimeInfo{
		OS: runtime.GOOS, Architecture: runtime.GOARCH,
		DefaultCwd: cwd, DefaultModel: modelID(m.cfg.DefaultModel), DefaultTimeout: m.cfg.DefaultTimeout.String(),
		JobTTL: m.cfg.JobTTL.String(), MaxConcurrency: maximum, RunningJobs: running,
		ConcurrencyScope: "shared_store", AgyStatus: "unavailable", AuthStatus: "not_checked",
		BuildBranch:       "codex/local-enhancements",
		CanonicalWorktree: canonical,
	}
	out.ExecutableState, out.ExecutableAdvice = executableState()
	daemonProbe := m.daemonStateProbe
	if daemonProbe == nil {
		daemonProbe = daemonExecutableState
	}
	out.DaemonExecutableState, out.DaemonAdvice, out.DaemonStagedPresent = daemonProbe(ctx)
	out.WorktreeHead = worktreeHead(ctx, canonical)
	out.StagedBinaryPath, out.StagedBinaryPresent = stagedBinaryState()
	out.Hostname, _ = os.Hostname()
	_, version, ok := m.checkAgyVersion(ctx)
	if ok {
		out.AgyVersion, out.AgyStatus = version.String(), "ok"
	}
	if checkAuth {
		check := m.checkAgyReachable(ctx)
		out.AuthStatus = "unavailable"
		if check.Status == CheckPass {
			out.AuthStatus = "ok"
		}
		out.AuthDetail, out.AuthCheckedAt = check.Detail, m.now().UTC().Format(time.RFC3339Nano)
	}
	return out, nil
}
