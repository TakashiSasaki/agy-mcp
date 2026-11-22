package manager

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/tphakala/agy-mcp/v2/internal/jobstore"
	"github.com/tphakala/agy-mcp/v2/internal/streamjson"
)

func stageDoneJob(t *testing.T, m *Manager, id, response string, cloud *jobstore.CloudIntent) string {
	t.Helper()
	dir, err := m.store.Create(jobstore.Meta{
		ID:        id,
		StartedAt: time.Now().UTC().Add(-5 * time.Second),
		BootID:    readBootID(),
		Cwd:       "/tmp/work",
		Cloud:     cloud,
	})
	if err != nil {
		t.Fatal(err)
	}
	writeResultPayload(t, dir, streamjson.Result{
		Status:   streamjson.StatusSuccess,
		Response: response,
		NumTurns: 1,
	})
	if err := m.store.WriteExitCode(id, 0); err != nil {
		t.Fatal(err)
	}
	return dir
}

func stageRunningJob(t *testing.T, m *Manager, id string) {
	t.Helper()
	ticks, _ := readStartTimeTicks(os.Getpid())
	_, err := m.store.Create(jobstore.Meta{
		ID:             id,
		StartedAt:      time.Now().UTC().Add(-5 * time.Second),
		PID:            os.Getpid(),
		StartTimeTicks: ticks,
		BootID:         readBootID(),
		Cwd:            "/tmp/work",
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestWaitAnyValidationAndErrors(t *testing.T) {
	m := newManager(t, managerOpts{})
	stageDoneJob(t, m, "j-valid", "ok", nil)

	if _, err := m.WaitAny(t.Context(), nil, time.Now().Add(time.Second), false, nil); err == nil {
		t.Fatal("expected error for empty job_ids")
	}
	if _, err := m.WaitAny(t.Context(), []string{"  "}, time.Now().Add(time.Second), false, nil); err == nil {
		t.Fatal("expected error for blank job_id")
	}

	tooMany := make([]string, MaxWaitAnyJobs+1)
	for i := range tooMany {
		tooMany[i] = fmt.Sprintf("j-%d", i)
	}
	if _, err := m.WaitAny(t.Context(), tooMany, time.Now().Add(time.Second), false, nil); err == nil || !strings.Contains(err.Error(), "exceeds maximum") {
		t.Fatalf("expected max-count error, got %v", err)
	}

	// Missing id in a mixed list with a done job must fail fast instead of being masked.
	if _, err := m.WaitAny(t.Context(), []string{"j-valid", "j-missing"}, time.Now().Add(time.Second), false, nil); err == nil || !strings.Contains(err.Error(), "j-missing") {
		t.Fatalf("expected missing-job error naming j-missing, got %v", err)
	}
}

func TestWaitAnySimultaneousFairnessAndUncollected(t *testing.T) {
	m := newManager(t, managerOpts{})
	ids := []string{"j-fair-1", "j-fair-2", "j-fair-3"}
	for _, id := range ids {
		stageDoneJob(t, m, id, "result-"+id, nil)
	}

	picked := map[string]int{}
	for range 6 {
		res, err := m.WaitAny(t.Context(), ids, time.Now().Add(time.Second), false, nil)
		if err != nil {
			t.Fatalf("WaitAny: %v", err)
		}
		if !res.Completed {
			t.Fatal("expected Completed=true")
		}
		if len(res.ReadyJobIDs) != 3 || len(res.PendingJobIDs) != 0 {
			t.Fatalf("ready=%v pending=%v, want 3 ready / 0 pending", res.ReadyJobIDs, res.PendingJobIDs)
		}
		picked[res.Selected.JobID]++
	}
	for _, id := range ids {
		if picked[id] != 2 {
			t.Fatalf("fairness count for %s = %d, want 2 (counts=%v)", id, picked[id], picked)
		}
		if m.Collected(id) {
			t.Fatalf("WaitAny must never mark %s collected", id)
		}
	}
}

func TestWaitAnyCloudSyncDistinction(t *testing.T) {
	m := newManager(t, managerOpts{})
	cloud := &jobstore.CloudIntent{ProjectID: "proj-1"}
	doneDir := stageDoneJob(t, m, "j-cloud-done", "exec-finished", cloud)
	if err := jobstore.WriteCloudSync(doneDir, jobstore.CloudSync{
		State:  jobstore.CloudPending,
		Reason: "awaiting refresh",
	}); err != nil {
		t.Fatal(err)
	}
	stageRunningJob(t, m, "j-cloud-running")

	// With waitCloud=false, execution-done job is ready immediately.
	res, err := m.WaitAny(t.Context(), []string{"j-cloud-running", "j-cloud-done"}, time.Now().Add(time.Second), false, nil)
	if err != nil {
		t.Fatalf("WaitAny(waitCloud=false): %v", err)
	}
	if !res.Completed || res.Selected.JobID != "j-cloud-done" || res.Selected.CloudSyncState != jobstore.CloudPending {
		t.Fatalf("unexpected waitCloud=false result: %+v", res)
	}

	// With waitCloud=true, pending cloud sync keeps j-cloud-done unready until deadline.
	res, err = m.WaitAny(t.Context(), []string{"j-cloud-running", "j-cloud-done"}, time.Now().Add(40*time.Millisecond), true, nil)
	if err != nil {
		t.Fatalf("WaitAny(waitCloud=true): %v", err)
	}
	if res.Completed || len(res.ReadyJobIDs) != 0 || len(res.PendingJobIDs) != 2 {
		t.Fatalf("expected timeout with 2 pending, got %+v", res)
	}
	if res.Summaries[0].State != StateRunning || res.Summaries[1].State != StateDone || res.Summaries[1].CloudSyncState != jobstore.CloudPending {
		t.Fatalf("summaries did not distinguish running vs cloud-pending: %+v", res.Summaries)
	}

	// Once cloud receipt confirms, waitCloud=true returns immediately.
	now := time.Now().UTC()
	if err := jobstore.WriteCloudSync(doneDir, jobstore.CloudSync{
		State:          jobstore.CloudConfirmed,
		ConversationID: "conv-cloud-1",
		Title:          "Cloud Job",
		Revision:       jobstore.CloudRevision{Modified: now, Steps: 1},
		SettledAt:      now,
	}); err != nil {
		t.Fatal(err)
	}
	res, err = m.WaitAny(t.Context(), []string{"j-cloud-running", "j-cloud-done"}, time.Now().Add(time.Second), true, nil)
	if err != nil {
		t.Fatalf("WaitAny(confirmed): %v", err)
	}
	if !res.Completed || res.Selected.JobID != "j-cloud-done" || res.Selected.CloudSyncState != jobstore.CloudConfirmed {
		t.Fatalf("expected confirmed completion, got %+v", res)
	}
}

func TestStatusExposesGitChangeSummaryOnlyWhenTerminal(t *testing.T) {
	m := newManager(t, managerOpts{})
	dir := stageDoneJob(t, m, "j-git-summary", "ok", nil)
	start := time.Now().UTC().Add(-5 * time.Second)
	code := 0
	endHead := "1111111111111111111111111111111111111111"
	if err := jobstore.WriteProcessDir(dir, jobstore.ProcessOutcome{
		Source:       jobstore.ProcessOutcomeSource,
		PID:          42,
		StartedAt:    &start,
		EndedAt:      time.Now().UTC(),
		ExitCode:     &code,
		EndGitHead:   endHead,
		EndGitBranch: "codex/local-enhancements",
		GitChangeSummary: &jobstore.GitChangeSummary{
			StartHead:             "0000000000000000000000000000000000000000",
			EndHead:               endHead,
			HeadChanged:           true,
			CommitsAhead:          new(1),
			CommittedFilesChanged: new(2),
			CommittedInsertions:   new(15),
			CommittedDeletions:    new(3),
			WorktreeBasis:         "clean_start",
		},
	}); err != nil {
		t.Fatal(err)
	}

	st, err := m.Status("j-git-summary")
	if err != nil {
		t.Fatal(err)
	}
	if st.GitChangeSummary == nil || !st.GitChangeSummary.HeadChanged || *st.GitChangeSummary.CommittedFilesChanged != 2 {
		t.Fatalf("unexpected GitChangeSummary: %+v", st.GitChangeSummary)
	}

	stageRunningJob(t, m, "j-git-running")
	runSt, err := m.Status("j-git-running")
	if err != nil {
		t.Fatal(err)
	}
	if runSt.GitChangeSummary != nil {
		t.Fatalf("running job should omit GitChangeSummary, got %+v", runSt.GitChangeSummary)
	}
}
