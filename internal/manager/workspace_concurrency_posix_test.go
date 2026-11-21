//go:build linux || darwin

package manager

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/tphakala/agy-mcp/v2/internal/testutil"
)

func TestStartJobEnforcesSharedConcurrencyCapAcrossManagers(t *testing.T) {
	stateDir := t.TempDir()
	agy := testutil.WriteFakeAgy(t, testutil.FakeAgy{Stdout: "done", Sleep: 30 * time.Second})
	sup := testutil.WriteFakeSupervisor(t, testutil.FakeSupervisor{AgyPath: agy})
	m1 := newManager(t, managerOpts{stateDir: stateDir, agyPath: "/usr/bin/agy", supervisorExe: sup, maxConcurrency: 2, defaultTimeout: time.Minute, withCacheFile: true})
	m2 := newManager(t, managerOpts{stateDir: stateDir, agyPath: "/usr/bin/agy", supervisorExe: sup, maxConcurrency: 2, defaultTimeout: time.Minute, withCacheFile: true})

	job1, err := m1.StartJob(StartRequest{Prompt: "one", Cwd: t.TempDir()})
	if err != nil {
		t.Fatalf("m1 first job: %v", err)
	}
	killJob(t, m1, job1.ID)

	job2, err := m2.StartJob(StartRequest{Prompt: "two", Cwd: t.TempDir()})
	if err != nil {
		t.Fatalf("m2 second job: %v", err)
	}
	killJob(t, m2, job2.ID)

	_, err = m2.StartJob(StartRequest{Prompt: "three", Cwd: t.TempDir()})
	startErr, ok := errors.AsType[*StartError](err)
	if !ok || startErr.Code != "capacity_exceeded" || startErr.NextAction != "wait_for_capacity" || !startErr.Retryable || startErr.JobStarted == nil || *startErr.JobStarted {
		t.Fatalf("third job across sibling managers = %v, want shared capacity_exceeded refusal", err)
	}
}

func TestStartJobSerializesSameGitWorktreeByDefaultAcrossManagers(t *testing.T) {
	stateDir := t.TempDir()
	base := t.TempDir()
	repo := filepath.Join(base, "repo")
	createTestGitRepo(t, repo)
	sub := filepath.Join(repo, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	wt2 := filepath.Join(base, "wt2")
	cmd := exec.Command("git", "-C", repo, "worktree", "add", "-b", "branch-2", wt2)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git worktree add: %v (%s)", err, string(out))
	}
	nonGit := t.TempDir()

	agy := testutil.WriteFakeAgy(t, testutil.FakeAgy{Stdout: "done", Sleep: 30 * time.Second})
	sup := testutil.WriteFakeSupervisor(t, testutil.FakeSupervisor{AgyPath: agy})
	m1 := newManager(t, managerOpts{stateDir: stateDir, agyPath: "/usr/bin/agy", supervisorExe: sup, maxConcurrency: 4, defaultTimeout: time.Minute, withCacheFile: true})
	m2 := newManager(t, managerOpts{stateDir: stateDir, agyPath: "/usr/bin/agy", supervisorExe: sup, maxConcurrency: 4, defaultTimeout: time.Minute, withCacheFile: true})

	job1, err := m1.StartJob(StartRequest{Prompt: "edit repo", Cwd: repo})
	if err != nil {
		t.Fatalf("m1 repo job: %v", err)
	}
	killJob(t, m1, job1.ID)

	// Same Git worktree root and subdirectory must both be refused with workspace_busy.
	for _, conflictingCwd := range []string{repo, sub} {
		_, err := m2.StartJob(StartRequest{Prompt: "concurrent edit", Cwd: conflictingCwd})
		startErr, ok := errors.AsType[*StartError](err)
		if !ok || startErr.Code != "workspace_busy" || startErr.NextAction != "wait_for_workspace" || !startErr.Retryable || startErr.JobStarted == nil || *startErr.JobStarted {
			t.Fatalf("same worktree %q = %v, want workspace_busy refusal", conflictingCwd, err)
		}
	}

	// Linked worktree (separate checkout) and non-Git directory proceed concurrently.
	job2, err := m2.StartJob(StartRequest{Prompt: "wt2 job", Cwd: wt2})
	if err != nil {
		t.Fatalf("second worktree job failed: %v", err)
	}
	killJob(t, m2, job2.ID)

	job3, err := m2.StartJob(StartRequest{Prompt: "non-git job", Cwd: nonGit})
	if err != nil {
		t.Fatalf("non-git dir job failed: %v", err)
	}
	killJob(t, m2, job3.ID)
}

func TestStartJobWorkspaceLockSharedAndExclusiveModes(t *testing.T) {
	stateDir := t.TempDir()
	repo := filepath.Join(t.TempDir(), "repo")
	createTestGitRepo(t, repo)
	nonGit := t.TempDir()

	agy := testutil.WriteFakeAgy(t, testutil.FakeAgy{Stdout: "done", Sleep: 30 * time.Second})
	sup := testutil.WriteFakeSupervisor(t, testutil.FakeSupervisor{AgyPath: agy})
	m1 := newManager(t, managerOpts{stateDir: stateDir, agyPath: "/usr/bin/agy", supervisorExe: sup, maxConcurrency: 6, defaultTimeout: time.Minute, withCacheFile: true})
	m2 := newManager(t, managerOpts{stateDir: stateDir, agyPath: "/usr/bin/agy", supervisorExe: sup, maxConcurrency: 6, defaultTimeout: time.Minute, withCacheFile: true})

	// Two shared runs in the same Git worktree succeed concurrently.
	s1, err := m1.StartJob(StartRequest{Prompt: "read1", Cwd: repo, WorkspaceLock: WorkspaceLockShared})
	if err != nil {
		t.Fatalf("first shared job: %v", err)
	}
	killJob(t, m1, s1.ID)

	s2, err := m2.StartJob(StartRequest{Prompt: "read2", Cwd: repo, WorkspaceLock: WorkspaceLockShared})
	if err != nil {
		t.Fatalf("second shared job: %v", err)
	}
	killJob(t, m2, s2.ID)

	// Exclusive (auto) run in the same Git worktree is blocked while shared runs are active.
	_, err = m2.StartJob(StartRequest{Prompt: "write", Cwd: repo})
	if startErr, ok := errors.AsType[*StartError](err); !ok || startErr.Code != "workspace_busy" {
		t.Fatalf("auto run during shared runs = %v, want workspace_busy", err)
	}

	// Explicit exclusive lock in a non-Git dir blocks both exclusive and auto (unlocked) runs there.
	ex, err := m1.StartJob(StartRequest{Prompt: "non-git exclusive", Cwd: nonGit, WorkspaceLock: WorkspaceLockExclusive})
	if err != nil {
		t.Fatalf("exclusive non-git job: %v", err)
	}
	killJob(t, m1, ex.ID)

	for _, mode := range []string{"", WorkspaceLockAuto, WorkspaceLockExclusive, WorkspaceLockShared} {
		_, err := m2.StartJob(StartRequest{Prompt: "collide", Cwd: nonGit, WorkspaceLock: mode})
		if startErr, ok := errors.AsType[*StartError](err); !ok || startErr.Code != "workspace_busy" {
			t.Fatalf("mode %q against active exclusive non-git lock = %v, want workspace_busy", mode, err)
		}
	}
}

func TestRuntimeInfoCountsSharedStoreLiveJobs(t *testing.T) {
	stateDir := t.TempDir()
	agy := testutil.WriteFakeAgy(t, testutil.FakeAgy{Stdout: "done", Sleep: 30 * time.Second})
	sup := testutil.WriteFakeSupervisor(t, testutil.FakeSupervisor{AgyPath: agy})
	m1 := newManager(t, managerOpts{stateDir: stateDir, agyPath: "/usr/bin/agy", supervisorExe: sup, maxConcurrency: 4, defaultTimeout: time.Minute, withCacheFile: true})
	m2 := newManager(t, managerOpts{stateDir: stateDir, agyPath: "/usr/bin/agy", supervisorExe: sup, maxConcurrency: 4, defaultTimeout: time.Minute, withCacheFile: true})

	job, err := m1.StartJob(StartRequest{Prompt: "live", Cwd: t.TempDir()})
	if err != nil {
		t.Fatalf("StartJob: %v", err)
	}
	killJob(t, m1, job.ID)

	info, err := m2.RuntimeInfo(t.Context(), false)
	if err != nil {
		t.Fatalf("RuntimeInfo: %v", err)
	}
	if info.ConcurrencyScope != "shared_store" || info.RunningJobs != 1 {
		t.Fatalf("sibling RuntimeInfo = %+v, want ConcurrencyScope=shared_store RunningJobs=1", info)
	}
}
