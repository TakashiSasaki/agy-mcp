package manager

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tphakala/agy-mcp/v2/internal/jobstore"
	"github.com/tphakala/agy-mcp/v2/internal/streamjson"
)

func TestListJobsIncludesTerminalGitAndFailureMetadata(t *testing.T) {
	boot := readBootID()
	m := newManager(t, managerOpts{})

	doneHead := "1111111111111111111111111111111111111111"
	failRetryableHead := "2222222222222222222222222222222222222222"
	failPermanentHead := "3333333333333333333333333333333333333333"
	cancelledHead := "4444444444444444444444444444444444444444"

	// 1. Done job with EndGitHead and EndGitBranch.
	doneDir, err := m.store.Create(jobstore.Meta{
		ID:        "j-w4-done",
		StartedAt: time.Now().UTC().Add(-40 * time.Second),
		BootID:    boot,
		Cwd:       "/tmp/repo",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := jobstore.WriteProcessDir(doneDir, jobstore.ProcessOutcome{
		Source:       jobstore.ProcessOutcomeSource,
		ExitCode:     new(0),
		EndGitHead:   doneHead,
		EndGitBranch: "codex/local-enhancements",
	}); err != nil {
		t.Fatal(err)
	}
	writeResultPayload(t, doneDir, streamjson.Result{
		Status:   streamjson.StatusSuccess,
		Response: "ok",
		NumTurns: 1,
	})
	if err := m.store.WriteExitCode("j-w4-done", 0); err != nil {
		t.Fatal(err)
	}

	// 2. Failed job with retryable=true (quota wall via AGY_ERROR).
	failRetryDir, err := m.store.Create(jobstore.Meta{
		ID:        "j-w4-fail-retryable",
		StartedAt: time.Now().UTC().Add(-30 * time.Second),
		BootID:    boot,
		Cwd:       "/tmp/repo",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := jobstore.WriteProcessDir(failRetryDir, jobstore.ProcessOutcome{
		Source:       jobstore.ProcessOutcomeSource,
		ExitCode:     new(1),
		EndGitHead:   failRetryableHead,
		EndGitBranch: "feature/retry",
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(failRetryDir, jobstore.ErrFile),
		[]byte(`AGY_ERROR: {"status":"RESOURCE_EXHAUSTED","retryable":true,"short_error":"quota exceeded"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := m.store.WriteExitCode("j-w4-fail-retryable", 1); err != nil {
		t.Fatal(err)
	}

	// 3. Failed job with retryable=false.
	failPermDir, err := m.store.Create(jobstore.Meta{
		ID:        "j-w4-fail-permanent",
		StartedAt: time.Now().UTC().Add(-20 * time.Second),
		BootID:    boot,
		Cwd:       "/tmp/repo",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := jobstore.WriteProcessDir(failPermDir, jobstore.ProcessOutcome{
		Source:       jobstore.ProcessOutcomeSource,
		ExitCode:     new(1),
		EndGitHead:   failPermanentHead,
		EndGitBranch: "feature/perm",
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(failPermDir, jobstore.ErrFile),
		[]byte(`AGY_ERROR: {"status":"INVALID_ARGUMENT","retryable":false,"short_error":"model unavailable"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := m.store.WriteExitCode("j-w4-fail-permanent", 1); err != nil {
		t.Fatal(err)
	}

	// 4. Cancelled job with EndGitHead and EndGitBranch.
	cancelDir, err := m.store.Create(jobstore.Meta{
		ID:        "j-w4-cancelled",
		StartedAt: time.Now().UTC().Add(-10 * time.Second),
		BootID:    boot,
		Cwd:       "/tmp/repo",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := jobstore.WriteProcessDir(cancelDir, jobstore.ProcessOutcome{
		Source:       jobstore.ProcessOutcomeSource,
		ExitCode:     new(jobstore.ExitSIGTERM),
		EndGitHead:   cancelledHead,
		EndGitBranch: "feature/cancel",
	}); err != nil {
		t.Fatal(err)
	}
	if err := m.store.WriteExitCode("j-w4-cancelled", jobstore.ExitSIGTERM); err != nil {
		t.Fatal(err)
	}

	// 5. Running job must omit terminal metadata.
	ticks, _ := readStartTimeTicks(os.Getpid())
	_, err = m.store.Create(jobstore.Meta{
		ID:             "j-w4-running",
		StartedAt:      time.Now().UTC().Add(-5 * time.Second),
		PID:            os.Getpid(),
		StartTimeTicks: ticks,
		BootID:         boot,
		Cwd:            "/tmp/repo",
	})
	if err != nil {
		t.Fatal(err)
	}

	page, err := m.ListJobs(JobQuery{})
	if err != nil {
		t.Fatalf("ListJobs: %v", err)
	}
	if len(page.Jobs) != 5 {
		t.Fatalf("got %d jobs, want 5", len(page.Jobs))
	}

	byID := make(map[string]JobSummary, len(page.Jobs))
	for _, j := range page.Jobs {
		byID[j.JobID] = j
	}

	done := byID["j-w4-done"]
	if done.State != StateDone || done.EndGitHead != doneHead || done.EndGitBranch != "codex/local-enhancements" {
		t.Fatalf("done summary = %+v, want done with EndGit=(%q, %q)", done, doneHead, "codex/local-enhancements")
	}
	if done.FailureReason != "" || done.Retryable != nil {
		t.Fatalf("done job should not carry failure metadata: %+v", done)
	}

	failRetry := byID["j-w4-fail-retryable"]
	if failRetry.State != StateFailed || failRetry.FailureReason != ReasonQuotaExhausted {
		t.Fatalf("failRetry summary = %+v, want failed/quota_exhausted", failRetry)
	}
	if failRetry.Retryable == nil || !*failRetry.Retryable {
		t.Fatalf("failRetry.Retryable = %v, want *true", failRetry.Retryable)
	}
	if failRetry.EndGitHead != failRetryableHead || failRetry.EndGitBranch != "feature/retry" {
		t.Fatalf("failRetry EndGit = (%q, %q), want (%q, %q)", failRetry.EndGitHead, failRetry.EndGitBranch, failRetryableHead, "feature/retry")
	}

	failPerm := byID["j-w4-fail-permanent"]
	if failPerm.State != StateFailed || failPerm.FailureReason != ReasonAgyError {
		t.Fatalf("failPerm summary = %+v, want failed/agy_error", failPerm)
	}
	if failPerm.Retryable == nil || *failPerm.Retryable {
		t.Fatalf("failPerm.Retryable = %v, want *false", failPerm.Retryable)
	}
	if failPerm.EndGitHead != failPermanentHead || failPerm.EndGitBranch != "feature/perm" {
		t.Fatalf("failPerm EndGit = (%q, %q), want (%q, %q)", failPerm.EndGitHead, failPerm.EndGitBranch, failPermanentHead, "feature/perm")
	}
	// Verify explicit retryable:false survives JSON marshaling with omitempty.
	rawFailPerm, err := json.Marshal(failPerm)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rawFailPerm), `"retryable":false`) {
		t.Fatalf("expected explicit retryable:false in JSON, got %s", rawFailPerm)
	}

	cancelled := byID["j-w4-cancelled"]
	if cancelled.State != StateCancelled || cancelled.EndGitHead != cancelledHead || cancelled.EndGitBranch != "feature/cancel" {
		t.Fatalf("cancelled summary = %+v, want cancelled with EndGit=(%q, %q)", cancelled, cancelledHead, "feature/cancel")
	}
	if cancelled.FailureReason != "" || cancelled.Retryable != nil {
		t.Fatalf("cancelled job should not carry failure metadata: %+v", cancelled)
	}

	running := byID["j-w4-running"]
	if running.State != StateRunning {
		t.Fatalf("running state = %q, want running", running.State)
	}
	if running.EndGitHead != "" || running.EndGitBranch != "" || running.FailureReason != "" || running.Retryable != nil {
		t.Fatalf("running job should omit terminal metadata: %+v", running)
	}
}

func TestAnnotateAndSortProjectsDisambiguatesDuplicateRoots(t *testing.T) {
	projects := []ProjectInfo{
		// Duplicate root /data/agy-mcp: inactive entry listed first in input.
		{
			ID:                "914f77b1-inactive",
			Name:              "agy-mcp",
			Root:              "/data/agy-mcp",
			IsCloudSynced:     true,
			SyncScope:         "cloud",
			ConversationCount: 0,
		},
		{
			ID:                "c5f32b28-active",
			Name:              "agy-mcp",
			Root:              "/data/agy-mcp",
			IsCloudSynced:     true,
			SyncScope:         "cloud",
			ConversationCount: 38,
			LastActiveTime:    "2026-11-22T12:00:00Z",
		},
		// Duplicate root with DIFFERENT names: tie on conversation_count broken by LastActiveTime.
		{
			ID:                "beta-older",
			Name:              "Alpha Alias",
			Root:              "/data/beta",
			IsCloudSynced:     true,
			SyncScope:         "cloud",
			ConversationCount: 5,
			LastActiveTime:    "2026-11-20T09:00:00Z",
		},
		{
			ID:                "beta-newer",
			Name:              "Beta Primary",
			Root:              "/data/beta",
			IsCloudSynced:     true,
			SyncScope:         "cloud",
			ConversationCount: 5,
			LastActiveTime:    "2026-11-21T09:00:00Z",
		},
		// Duplicate root with 0 conversations and no LastActiveTime: cloud_synced wins over local_only.
		{
			ID:            "gamma-local",
			Name:          "gamma",
			Root:          "/data/gamma",
			IsCloudSynced: false,
			SyncScope:     "local_only",
		},
		{
			ID:            "gamma-cloud",
			Name:          "gamma",
			Root:          "/data/gamma",
			IsCloudSynced: true,
			SyncScope:     "cloud",
		},
		// Single multi-root project ID across two distinct roots: must NOT be marked duplicate.
		{
			ID:                "multi-id",
			Name:              "multi",
			Root:              "/data/multi-a",
			IsCloudSynced:     true,
			SyncScope:         "cloud",
			ConversationCount: 2,
		},
		{
			ID:                "multi-id",
			Name:              "multi",
			Root:              "/data/multi-b",
			IsCloudSynced:     true,
			SyncScope:         "cloud",
			ConversationCount: 2,
		},
	}

	annotateAndSortProjects(projects)

	gotIDs := make([]string, len(projects))
	for i, p := range projects {
		gotIDs[i] = p.ID
	}
	wantIDs := []string{
		"c5f32b28-active",
		"914f77b1-inactive",
		"beta-newer",
		"beta-older",
		"gamma-cloud",
		"gamma-local",
		"multi-id",
		"multi-id",
	}
	for i := range wantIDs {
		if gotIDs[i] != wantIDs[i] {
			t.Fatalf("order[%d] = %q, want %q (full order: %v)", i, gotIDs[i], wantIDs[i], gotIDs)
		}
	}

	// Verify Preferred and DuplicateRootCount on each group.
	if !projects[0].Preferred || projects[0].DuplicateRootCount != 2 {
		t.Errorf("projects[0] (active agy-mcp) = Preferred:%v Dup:%d, want true, 2", projects[0].Preferred, projects[0].DuplicateRootCount)
	}
	if projects[1].Preferred || projects[1].DuplicateRootCount != 2 {
		t.Errorf("projects[1] (inactive agy-mcp) = Preferred:%v Dup:%d, want false, 2", projects[1].Preferred, projects[1].DuplicateRootCount)
	}
	if !projects[2].Preferred || projects[2].DuplicateRootCount != 2 {
		t.Errorf("projects[2] (beta-newer) = Preferred:%v Dup:%d, want true, 2", projects[2].Preferred, projects[2].DuplicateRootCount)
	}
	if projects[3].Preferred || projects[3].DuplicateRootCount != 2 {
		t.Errorf("projects[3] (beta-older) = Preferred:%v Dup:%d, want false, 2", projects[3].Preferred, projects[3].DuplicateRootCount)
	}
	if !projects[4].Preferred || projects[4].DuplicateRootCount != 2 {
		t.Errorf("projects[4] (gamma-cloud) = Preferred:%v Dup:%d, want true, 2", projects[4].Preferred, projects[4].DuplicateRootCount)
	}
	if projects[5].Preferred || projects[5].DuplicateRootCount != 2 {
		t.Errorf("projects[5] (gamma-local) = Preferred:%v Dup:%d, want false, 2", projects[5].Preferred, projects[5].DuplicateRootCount)
	}
	if projects[6].Preferred || projects[6].DuplicateRootCount != 0 || projects[7].Preferred || projects[7].DuplicateRootCount != 0 {
		t.Errorf("multi-root unique ID should not be marked duplicate: %+v, %+v", projects[6], projects[7])
	}
}
