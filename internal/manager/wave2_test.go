package manager

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tphakala/agy-mcp/v2/internal/jobstore"
	"github.com/tphakala/agy-mcp/v2/internal/streamjson"
)

func initTempGitRepo(t *testing.T, branch string) (dir, head string) {
	t.Helper()
	dir = t.TempDir()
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
	runGit("init", "-b", branch)
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("hello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit("add", "README.md")
	runGit("commit", "-m", "initial")
	head = runGit("rev-parse", "HEAD")
	return dir, head
}

func TestServerBehindWorktree(t *testing.T) {
	fullHead := "0cab85fd6ed67b8390f9b0fd79a9adbe6ab3a546"
	otherHead := "1111111111111111111111111111111111111111"

	cases := []struct {
		name         string
		serverVer    string
		worktreeHead string
		want         bool
	}{
		{name: "matching short sha", serverVer: "v2.11.0+local.0cab85f", worktreeHead: fullHead, want: false},
		{name: "matching dirty build", serverVer: "v2.11.0+local.0cab85f.dirty", worktreeHead: fullHead, want: false},
		{name: "matching uppercase sha", serverVer: "v2.11.0+local.0CAB85F", worktreeHead: fullHead, want: false},
		{name: "behind worktree", serverVer: "v2.11.0+local.0cab85f", worktreeHead: otherHead, want: true},
		{name: "behind worktree dirty", serverVer: "v2.11.0+local.0cab85f.dirty", worktreeHead: otherHead, want: true},
		{name: "release version without local sha", serverVer: "v2.11.0", worktreeHead: fullHead, want: false},
		{name: "dev version", serverVer: "dev", worktreeHead: fullHead, want: false},
		{name: "empty worktree head", serverVer: "v2.11.0+local.0cab85f", worktreeHead: "", want: false},
		{name: "non-hex local token", serverVer: "v2.11.0+local.nothex!", worktreeHead: fullHead, want: false},
		{name: "too short local token", serverVer: "v2.11.0+local.0cab", worktreeHead: fullHead, want: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ServerBehindWorktree(tc.serverVer, tc.worktreeHead)
			if got != tc.want {
				t.Fatalf("ServerBehindWorktree(%q, %q) = %v, want %v", tc.serverVer, tc.worktreeHead, got, tc.want)
			}
		})
	}
}

func TestInspectStagedBinary(t *testing.T) {
	dir := t.TempDir()
	exePath := filepath.Join(dir, "agy-mcp")
	stagedPath := exePath + ".new"

	t.Run("absent staged binary", func(t *testing.T) {
		path, present := inspectStagedBinary(func() (string, error) { return exePath, nil }, os.Stat)
		if present || path != "" {
			t.Fatalf("got (%q, %v), want (\"\", false)", path, present)
		}
	})

	t.Run("regular staged binary present", func(t *testing.T) {
		if err := os.WriteFile(stagedPath, []byte("binary"), 0o700); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = os.Remove(stagedPath) }()

		path, present := inspectStagedBinary(func() (string, error) { return exePath, nil }, os.Stat)
		if !present || path != stagedPath {
			t.Fatalf("got (%q, %v), want (%q, true)", path, present, stagedPath)
		}
	})

	t.Run("directory at staged path is ignored", func(t *testing.T) {
		if err := os.Mkdir(stagedPath, 0o700); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = os.RemoveAll(stagedPath) }()

		path, present := inspectStagedBinary(func() (string, error) { return exePath, nil }, os.Stat)
		if present || path != "" {
			t.Fatalf("got (%q, %v), want (\"\", false)", path, present)
		}
	})

	t.Run("executable lookup error is non-fatal", func(t *testing.T) {
		path, present := inspectStagedBinary(func() (string, error) { return "", errors.New("boom") }, os.Stat)
		if present || path != "" {
			t.Fatalf("got (%q, %v), want (\"\", false)", path, present)
		}
	})
}

func TestRuntimeInfoPopulatesWorktreeHead(t *testing.T) {
	repoDir, head := initTempGitRepo(t, "codex/local-enhancements")

	m := newManager(t, managerOpts{})
	m.canonicalWorktree = repoDir
	info, err := m.RuntimeInfo(t.Context(), false)
	if err != nil {
		t.Fatalf("RuntimeInfo: %v", err)
	}
	if info.WorktreeHead != head {
		t.Fatalf("WorktreeHead = %q, want %q", info.WorktreeHead, head)
	}

	// Non-git / missing worktree must stay non-fatal with empty WorktreeHead.
	m.canonicalWorktree = filepath.Join(t.TempDir(), "does-not-exist")
	info, err = m.RuntimeInfo(t.Context(), false)
	if err != nil {
		t.Fatalf("RuntimeInfo missing worktree: %v", err)
	}
	if info.WorktreeHead != "" {
		t.Fatalf("WorktreeHead = %q, want empty for missing worktree", info.WorktreeHead)
	}
}

func TestStatusExposesEndGitHeadForTerminalStates(t *testing.T) {
	boot := readBootID()
	m := newManager(t, managerOpts{})
	start := time.Now().UTC().Add(-10 * time.Second)
	endHead := "abcdef0123456789abcdef0123456789abcdef01"

	cases := []struct {
		name       string
		id         string
		exitCode   int
		cancelled  bool
		wantState  string
		wantHead   string
		wantBranch string
	}{
		{name: "done", id: "j-end-done", exitCode: 0, wantState: StateDone, wantHead: endHead, wantBranch: "codex/local-enhancements"},
		{name: "failed", id: "j-end-fail", exitCode: 1, wantState: StateFailed, wantHead: endHead, wantBranch: "codex/local-enhancements"},
		{name: "cancelled", id: "j-end-cancel", exitCode: jobstore.ExitSIGTERM, cancelled: true, wantState: StateCancelled, wantHead: endHead, wantBranch: "codex/local-enhancements"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir, err := m.store.Create(jobstore.Meta{
				ID:        tc.id,
				StartedAt: start,
				PID:       0,
				BootID:    boot,
				GitHead:   "1234567",
				GitBranch: "codex/local-enhancements",
			})
			if err != nil {
				t.Fatal(err)
			}
			if tc.exitCode == 0 {
				writeResultPayload(t, dir, streamjson.Result{
					Status:   streamjson.StatusSuccess,
					Response: "ok",
					NumTurns: 1,
				})
			}
			code := tc.exitCode
			if err := jobstore.WriteProcessDir(dir, jobstore.ProcessOutcome{
				Source:       jobstore.ProcessOutcomeSource,
				PID:          42,
				StartedAt:    &start,
				EndedAt:      time.Now().UTC(),
				ExitCode:     &code,
				Cancelled:    tc.cancelled,
				EndGitHead:   tc.wantHead,
				EndGitBranch: tc.wantBranch,
			}); err != nil {
				t.Fatal(err)
			}
			if err := m.store.WriteExitCode(tc.id, tc.exitCode); err != nil {
				t.Fatal(err)
			}

			st, err := m.Status(tc.id)
			if err != nil {
				t.Fatal(err)
			}
			if st.State != tc.wantState {
				t.Fatalf("State = %q, want %q", st.State, tc.wantState)
			}
			if st.EndGitHead != tc.wantHead || st.EndGitBranch != tc.wantBranch {
				t.Fatalf("EndGit = (%q, %q), want (%q, %q)", st.EndGitHead, st.EndGitBranch, tc.wantHead, tc.wantBranch)
			}
		})
	}

	t.Run("running job omits end_git_head", func(t *testing.T) {
		ticks, _ := readStartTimeTicks(os.Getpid())
		_, err := m.store.Create(jobstore.Meta{
			ID:             "j-end-running",
			StartedAt:      start,
			PID:            os.Getpid(),
			StartTimeTicks: ticks,
			BootID:         boot,
			GitHead:        "1234567",
		})
		if err != nil {
			t.Fatal(err)
		}
		st, err := m.Status("j-end-running")
		if err != nil {
			t.Fatal(err)
		}
		if st.State != StateRunning {
			t.Fatalf("State = %q, want running", st.State)
		}
		if st.EndGitHead != "" || st.EndGitBranch != "" {
			t.Fatalf("running job unexpectedly populated EndGit = (%q, %q)", st.EndGitHead, st.EndGitBranch)
		}
	})
}

func TestListJobsIncludesReconciledProgressForRunningJobsOnly(t *testing.T) {
	boot := readBootID()
	m := newManager(t, managerOpts{})
	staleTime := time.Date(2026, 11, 22, 6, 0, 0, 0, time.UTC)
	freshTime := time.Date(2026, 11, 22, 6, 2, 0, 0, time.UTC)

	ticks, _ := readStartTimeTicks(os.Getpid())
	runDir, err := m.store.Create(jobstore.Meta{
		ID:             "j-list-running",
		StartedAt:      time.Now().UTC().Add(-25 * time.Second),
		PID:            os.Getpid(),
		StartTimeTicks: ticks,
		BootID:         boot,
		Cwd:            "/tmp/work",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := jobstore.WriteProgressDir(runDir, jobstore.Progress{
		StepIndex: 3,
		StepType:  "tool",
		ToolName:  "read_file",
		UpdatedAt: staleTime,
	}); err != nil {
		t.Fatal(err)
	}
	evLine, _ := json.Marshal(jobstore.JournalRecord{
		ObservedAt: freshTime,
		Event:      json.RawMessage(`{"event":"step_update","step_update":{"step_index":12,"state":"ACTIVE","step_type":"tool","tool_info":{"name":"edit_file"}}}`),
	})
	if err := os.WriteFile(filepath.Join(runDir, jobstore.EventsFile), append(evLine, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}

	doneDir, err := m.store.Create(jobstore.Meta{
		ID:        "j-list-done",
		StartedAt: time.Now().UTC().Add(-60 * time.Second),
		PID:       0,
		BootID:    boot,
		Cwd:       "/tmp/work",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := jobstore.WriteProgressDir(doneDir, jobstore.Progress{
		StepIndex: 5,
		StepType:  "tool",
		ToolName:  "run_command",
		UpdatedAt: staleTime,
	}); err != nil {
		t.Fatal(err)
	}
	writeResultPayload(t, doneDir, streamjson.Result{
		Status:   streamjson.StatusSuccess,
		Response: "done",
		NumTurns: 1,
	})
	if err := m.store.WriteExitCode("j-list-done", 0); err != nil {
		t.Fatal(err)
	}

	page, err := m.ListJobs(JobQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Jobs) != 2 {
		t.Fatalf("got %d jobs, want 2", len(page.Jobs))
	}

	byID := map[string]JobSummary{}
	for _, j := range page.Jobs {
		byID[j.JobID] = j
	}

	running := byID["j-list-running"]
	if running.State != StateRunning {
		t.Fatalf("running job state = %q, want running", running.State)
	}
	if running.StepIndex != 12 {
		t.Fatalf("running StepIndex = %d, want 12", running.StepIndex)
	}
	if running.ToolName != "edit_file" {
		t.Fatalf("running ToolName = %q, want edit_file", running.ToolName)
	}
	if running.Elapsed == "" {
		t.Fatal("running Elapsed is empty, want rounded duration")
	}
	if running.ProgressUpdatedAt != freshTime.UTC().Format(time.RFC3339Nano) {
		t.Fatalf("running ProgressUpdatedAt = %q, want %q", running.ProgressUpdatedAt, freshTime.UTC().Format(time.RFC3339Nano))
	}

	done := byID["j-list-done"]
	if done.State != StateDone {
		t.Fatalf("done job state = %q, want done", done.State)
	}
	if done.StepIndex != 0 || done.ToolName != "" || done.Elapsed != "" {
		t.Fatalf("terminal job should omit live progress fields, got StepIndex=%d ToolName=%q Elapsed=%q", done.StepIndex, done.ToolName, done.Elapsed)
	}
}
