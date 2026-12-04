package manager

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tphakala/agy-mcp/v2/internal/config"
	"github.com/tphakala/agy-mcp/v2/internal/jobstore"
	"github.com/tphakala/agy-mcp/v2/internal/protohelper"
)

func TestBuildAgyArgsProjectFlag(t *testing.T) {
	const uuid = "c5f32b28-1111-2222-3333-444444444444"

	// New cloud-scoped job receives --project <uuid> once, before --json-schema and -p.
	got := buildAgyArgsWithProject(StartRequest{
		Prompt:     "run task",
		Model:      "gemini-3.1-pro-high",
		Cwd:        "/work",
		JSONSchema: `{"type":"object"}`,
		Timeout:    time.Minute,
	}, uuid)
	want := []string{
		"--dangerously-skip-permissions",
		"--print-timeout", "1m0s",
		"--output-format", "stream-json",
		"--disable-slash-commands",
		"--model", "gemini-3.1-pro-high",
		"--add-dir", "/work",
		"--project", uuid,
		"--json-schema", `{"type":"object"}`,
		"-p", "run task",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("buildAgyArgs new cloud job =\n  %q\nwant\n  %q", got, want)
	}

	// Resumed conversation omits --project and keeps --conversation.
	resumed := buildAgyArgsWithProject(StartRequest{
		Prompt:         "continue",
		Cwd:            "/work",
		ConversationID: "conv-123",
		Timeout:        time.Minute,
	}, uuid)
	if slices.Contains(resumed, "--project") {
		t.Fatalf("resumed job must not pass --project: %q", resumed)
	}
	if i := slices.Index(resumed, "--conversation"); i < 0 || i+1 >= len(resumed) || resumed[i+1] != "conv-123" {
		t.Fatalf("resumed job missing --conversation: %q", resumed)
	}

	// Non-cloud job omits --project.
	nonCloud := buildAgyArgs(StartRequest{Prompt: "hi", Timeout: time.Minute})
	if slices.Contains(nonCloud, "--project") {
		t.Fatalf("non-cloud job must not pass --project: %q", nonCloud)
	}

	// Malformed project IDs are never forwarded as --project.
	for _, bad := range []string{"", "-flag", "has space", "bad\nnewline", "\xff"} {
		badArgs := buildAgyArgsWithProject(StartRequest{
			Prompt:  "hi",
			Timeout: time.Minute,
		}, bad)
		if slices.Contains(badArgs, "--project") {
			t.Fatalf("malformed project id %q must not pass --project: %q", bad, badArgs)
		}
	}

	// requestKey depends only on StartRequest, not on buildAgyArgsWithProject.
	baseReq := StartRequest{Prompt: "hi", Cwd: "/work", Project: "My Project", Timeout: time.Minute}
	if requestKey(baseReq) == "" {
		t.Fatal("requestKey returned empty")
	}
}

func TestCloudWorkerRepairsStagedSummaryDrift(t *testing.T) {
	m, db := testCloudWorker(t)
	now := time.Now().UTC()
	m.now = func() time.Time { return now }
	const cid = "staged-drift-conv"

	trajectory := testAdoptionTrajectory(t, m.cfg.StateDir, cid)
	if _, err := trajectory.Exec("CREATE TABLE steps (idx INTEGER PRIMARY KEY); INSERT INTO steps VALUES (0)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO conversation_summaries VALUES (?, 'Target Title', 'Preview', 1, ?, 'IDLE', 0, ?)",
		cid, now.Format(time.RFC3339Nano), workerTestProject); err != nil {
		t.Fatal(err)
	}
	dir := testCloudTerminalJob(t, m, "job-staged-drift", cid, "Target Title")
	jobs, _, err := m.cloudJobs()
	if err != nil {
		t.Fatal(err)
	}
	// Initial pass stages the job.
	if _, err := m.reconcileCloudJobs(t.Context(), jobs, false); err != nil {
		t.Fatal(err)
	}
	stagedReceipt, err := jobstore.ReadCloudSync(dir)
	if err != nil || stagedReceipt.ConversationID != cid || stagedReceipt.Title != "Target Title" {
		t.Fatalf("expected staged receipt, got %+v err=%v", stagedReceipt, err)
	}

	stagedBytes, err := os.ReadFile(filepath.Join(dir, jobstore.CloudSyncFile))
	if err != nil {
		t.Fatal(err)
	}

	// Simulate AGY CLI daemon reverting conversation_summaries.db to default-cli-project and empty title.
	if _, err := db.Exec("UPDATE conversation_summaries SET project_id = 'default-cli-project', title = '' WHERE conversation_id = ?", cid); err != nil {
		t.Fatal(err)
	}

	// Reconcile repairs the drift without rewriting the receipt.
	jobs, _, err = m.cloudJobs()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.reconcileCloudJobs(t.Context(), jobs, false); err != nil {
		t.Fatal(err)
	}
	var gotProject, gotTitle string
	if err := db.QueryRow("SELECT project_id, title FROM conversation_summaries WHERE conversation_id = ?", cid).Scan(&gotProject, &gotTitle); err != nil {
		t.Fatal(err)
	}
	if gotProject != workerTestProject || gotTitle != "Target Title" {
		t.Fatalf("repaired summary = (%q, %q), want (%q, %q)", gotProject, gotTitle, workerTestProject, "Target Title")
	}
	afterBytes, err := os.ReadFile(filepath.Join(dir, jobstore.CloudSyncFile))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(afterBytes, stagedBytes) {
		t.Fatalf("drift repair rewrote receipt:\nbefore=%s\nafter=%s", stagedBytes, afterBytes)
	}

	// Cooldown prevents hot-loop writes if reverted immediately without advancing time.
	if _, err := db.Exec("UPDATE conversation_summaries SET project_id = 'default-cli-project', title = '' WHERE conversation_id = ?", cid); err != nil {
		t.Fatal(err)
	}
	jobs, _, err = m.cloudJobs()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.reconcileCloudJobs(t.Context(), jobs, false); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow("SELECT project_id FROM conversation_summaries WHERE conversation_id = ?", cid).Scan(&gotProject); err != nil {
		t.Fatal(err)
	}
	if gotProject != "default-cli-project" {
		t.Fatalf("expected cooldown to skip immediate second repair, got %q", gotProject)
	}

	// Advancing past repair cooldown allows repair again.
	now = now.Add(cloudDriftRepairCooldown + time.Second)
	if _, err := m.reconcileCloudJobs(t.Context(), jobs, false); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow("SELECT project_id, title FROM conversation_summaries WHERE conversation_id = ?", cid).Scan(&gotProject, &gotTitle); err != nil {
		t.Fatal(err)
	}
	if gotProject != workerTestProject || gotTitle != "Target Title" {
		t.Fatalf("post-cooldown repair = (%q, %q), want (%q, %q)", gotProject, gotTitle, workerTestProject, "Target Title")
	}
}

func stagedDriftFixture(t *testing.T, cid, summaryProject, summaryTitle, status string, notIdle int) (*Manager, *sql.DB, string) {
	t.Helper()
	m, db := testCloudWorker(t)
	now := time.Now().UTC()
	m.now = func() time.Time { return now }
	trajectory := testAdoptionTrajectory(t, m.cfg.StateDir, cid)
	if _, err := trajectory.Exec("CREATE TABLE steps (idx INTEGER PRIMARY KEY); INSERT INTO steps VALUES (0)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO conversation_summaries VALUES (?, ?, 'Preview', 1, ?, ?, ?, ?)",
		cid, summaryTitle, now.Format(time.RFC3339Nano), status, notIdle, summaryProject); err != nil {
		t.Fatal(err)
	}
	dir := testCloudTerminalJob(t, m, "job-"+cid, cid, "Target Title")
	if err := jobstore.WriteCloudSync(dir, jobstore.CloudSync{
		State:          jobstore.CloudPending,
		Reason:         cloudManualRefresh,
		ConversationID: cid,
		Title:          "Target Title",
		Revision:       jobstore.CloudRevision{Modified: now, Steps: 1},
	}); err != nil {
		t.Fatal(err)
	}
	return m, db, dir
}

func TestCloudWorkerStagedDriftGuards(t *testing.T) {
	t.Run("unchanged no-op", func(t *testing.T) {
		m, db, _ := stagedDriftFixture(t, "conv-noop", workerTestProject, "Target Title", "IDLE", 0)
		jobs, _, err := m.cloudJobs()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := m.reconcileCloudJobs(t.Context(), jobs, false); err != nil {
			t.Fatal(err)
		}
		var proj, title string
		if err := db.QueryRow("SELECT project_id, title FROM conversation_summaries WHERE conversation_id = ?", "conv-noop").Scan(&proj, &title); err != nil {
			t.Fatal(err)
		}
		if proj != workerTestProject || title != "Target Title" {
			t.Fatalf("unexpected change: (%q, %q)", proj, title)
		}
	})

	t.Run("user-moved project not overwritten", func(t *testing.T) {
		m, db, _ := stagedDriftFixture(t, "conv-moved", "user-other-project", "User Title", "IDLE", 0)
		jobs, _, err := m.cloudJobs()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := m.reconcileCloudJobs(t.Context(), jobs, false); err != nil {
			t.Fatal(err)
		}
		var proj, title string
		if err := db.QueryRow("SELECT project_id, title FROM conversation_summaries WHERE conversation_id = ?", "conv-moved").Scan(&proj, &title); err != nil {
			t.Fatal(err)
		}
		if proj != "user-other-project" || title != "User Title" {
			t.Fatalf("user-moved conversation overwritten: (%q, %q)", proj, title)
		}
	})

	t.Run("explicit title preserved on project revert", func(t *testing.T) {
		m, db, _ := stagedDriftFixture(t, "conv-title", "default-cli-project", " Explicit User Title ", "IDLE", 0)
		jobs, _, err := m.cloudJobs()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := m.reconcileCloudJobs(t.Context(), jobs, false); err != nil {
			t.Fatal(err)
		}
		var proj, title string
		if err := db.QueryRow("SELECT project_id, title FROM conversation_summaries WHERE conversation_id = ?", "conv-title").Scan(&proj, &title); err != nil {
			t.Fatal(err)
		}
		if proj != workerTestProject || title != " Explicit User Title " {
			t.Fatalf("got (%q, %q), want (%q, %q)", proj, title, workerTestProject, " Explicit User Title ")
		}
	})

	t.Run("running session no mutation", func(t *testing.T) {
		m, db, _ := stagedDriftFixture(t, "conv-running", "default-cli-project", "", "RUNNING", 1)
		jobs, _, err := m.cloudJobs()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := m.reconcileCloudJobs(t.Context(), jobs, false); err != nil {
			t.Fatal(err)
		}
		var proj, title string
		if err := db.QueryRow("SELECT project_id, title FROM conversation_summaries WHERE conversation_id = ?", "conv-running").Scan(&proj, &title); err != nil {
			t.Fatal(err)
		}
		if proj != "default-cli-project" || title != "" {
			t.Fatalf("running session mutated: (%q, %q)", proj, title)
		}
	})

	t.Run("malformed or missing DB leaves job intact", func(t *testing.T) {
		m, db, dir := stagedDriftFixture(t, "conv-bad-db", "default-cli-project", "", "IDLE", 0)
		_ = db.Close()
		if err := os.WriteFile(m.conversationsDBPath, []byte("not-a-sqlite-db"), 0o600); err != nil {
			t.Fatal(err)
		}
		jobs, _, err := m.cloudJobs()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := m.reconcileCloudJobs(t.Context(), jobs, false); err != nil {
			t.Fatalf("reconcileCloudJobs failed on corrupt DB: %v", err)
		}
		receipt, err := jobstore.ReadCloudSync(dir)
		if err != nil || receipt.State != jobstore.CloudPending || receipt.Reason != cloudManualRefresh {
			t.Fatalf("corrupt DB damaged staged receipt: %+v err=%v", receipt, err)
		}
	})
}

func TestStagedRepairPreservesConcurrentBindingChanges(t *testing.T) {
	for _, tc := range []struct {
		name, project, title string
	}{
		{name: "moved", project: "user-other-project"},
		{name: "renamed", project: defaultCLIProjectID, title: "User Title"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const cid = "conv-concurrent-change"
			m, db, dir := stagedDriftFixture(t, cid, defaultCLIProjectID, "", "IDLE", 0)
			project, title, active, ok := m.readSummaryBinding(t.Context(), cid)
			if !ok || active {
				t.Fatalf("expected readable idle summary, active=%v ok=%v", active, ok)
			}
			if _, err := db.Exec("UPDATE conversation_summaries SET project_id = ?, title = ? WHERE conversation_id = ?", tc.project, tc.title, cid); err != nil {
				t.Fatal(err)
			}
			receipt, err := jobstore.ReadCloudSync(dir)
			if err != nil {
				t.Fatal(err)
			}
			observed := stagedAdoptionGuard{
				summary:  adoptionBinding{project: project, title: title},
				revision: receipt.Revision,
			}
			if _, err := m.persistAdoption(t.Context(), m.conversationsDBPath, AdoptConversationInput{
				ConversationID: cid, Project: workerTestProject, Title: "Target Title",
			}, &observed); !errors.Is(err, errAdoptionBindingChanged) {
				t.Fatalf("staged repair should skip a changed binding, got %v", err)
			}
			project, title, _, ok = m.readSummaryBinding(t.Context(), cid)
			if !ok || project != tc.project || title != tc.title {
				t.Fatalf("staged repair changed the user's binding to (%q, %q)", project, title)
			}
		})
	}
}

// Removing the trajectory project check lets a staged receipt undo a move
// when the summary has reverted but the attached trajectory still has it.
func TestStagedRepairPreservesDifferentTrajectoryProject(t *testing.T) {
	for _, tc := range []struct {
		name     string
		explicit bool
	}{
		{name: "worker"},
		{name: "explicit refresh reconciliation", explicit: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const cid, otherProject = "conv-trajectory-moved", "different-project"
			m, db, dir := stagedDriftFixture(t, cid, defaultCLIProjectID, "", "IDLE", 0)
			writeProjectResources(t, m.projectsDir, "different.json", otherProject, "Different project", projectFileURI(t.TempDir(), ""))
			trajectory := openStagedTestTrajectory(t, m, cid)
			data := protohelper.MakeLengthDelimited(trajectoryProjectField, []byte(otherProject))
			if _, err := trajectory.Exec("UPDATE trajectory_metadata_blob SET data = ? WHERE id = 'main'", data); err != nil {
				t.Fatal(err)
			}
			reconcileStagedTestJobs(t, m, tc.explicit)
			assertTrajectoryProject(t, trajectory, otherProject)
			assertStagedSummary(t, db, cid, defaultCLIProjectID, "")
			requireCloudReceipt(t, dir, jobstore.CloudPending, cloudManualRefresh, 1)
		})
	}
}

// Removing the exact-ID check lets a different registration with the old ID
// as its display name take over this staged conversation.
func TestStagedRepairRequiresRecordedProjectID(t *testing.T) {
	const cid = "conv-retired-project"
	m, db, _ := stagedDriftFixture(t, cid, defaultCLIProjectID, "", "IDLE", 0)
	writeProjectResources(t, m.projectsDir, "test.json", "different-project", workerTestProject, projectFileURI(t.TempDir(), ""))
	reconcileStagedTestJobs(t, m, false)
	assertStagedSummary(t, db, cid, defaultCLIProjectID, "")
}

// Removing the revision check makes a leftover old receipt restore a title
// after a newer turn already settled for the same conversation.
func TestStagedRepairPreservesNewerConfirmedRevision(t *testing.T) {
	const cid = "conv-newer-confirmed"
	m, db, oldDir := stagedDriftFixture(t, cid, workerTestProject, "New Title", "IDLE", 0)
	trajectory := openStagedTestTrajectory(t, m, cid)
	moved := protohelper.MakeLengthDelimited(trajectoryProjectField, []byte(workerTestProject))
	if _, err := trajectory.Exec("UPDATE trajectory_metadata_blob SET data = ? WHERE id = 'main'; INSERT INTO steps VALUES (1), (2)", moved); err != nil {
		t.Fatal(err)
	}
	newRev := conversationRevision{steps: 3, modified: m.now().Add(time.Minute)}
	newDir := testCloudTerminalJob(t, m, "job-newer", cid, "New Title")
	if err := jobstore.WriteCloudSync(newDir, jobstore.CloudSync{
		State: jobstore.CloudPending, Reason: cloudManualRefresh, ConversationID: cid, Title: "New Title",
		Revision: jobstore.CloudRevision{Steps: newRev.steps, Modified: newRev.modified},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE conversation_summaries SET step_count = ?, last_modified_time = ? WHERE conversation_id = ?",
		newRev.steps, newRev.modified.Format(time.RFC3339Nano), cid); err != nil {
		t.Fatal(err)
	}
	daemonPath := filepath.Join(m.cfg.StateDir, daemonSummariesFile)
	if err := os.WriteFile(daemonPath, testDaemonConversation(cid, workerTestProject, "New Title", newRev), 0o600); err != nil {
		t.Fatal(err)
	}
	reconcileStagedTestJobs(t, m, false)
	requireCloudReceipt(t, newDir, jobstore.CloudConfirmed, "", 3)
	requireCloudReceipt(t, oldDir, jobstore.CloudPending, cloudManualRefresh, 1)

	if _, err := db.Exec("UPDATE conversation_summaries SET title = '' WHERE conversation_id = ?", cid); err != nil {
		t.Fatal(err)
	}
	now := newRev.modified.Add(cloudDriftRepairCooldown)
	m.now = func() time.Time { return now }
	reconcileStagedTestJobs(t, m, false)
	assertStagedSummary(t, db, cid, workerTestProject, "")
}

// Removing the annotation check would restore the staged title to the summary
// despite an independent nonempty title already stored for the same revision.
func TestStagedRepairPreservesExistingAnnotationTitle(t *testing.T) {
	const cid = "conv-existing-annotation"
	m, db, _ := stagedDriftFixture(t, cid, defaultCLIProjectID, "", "IDLE", 0)
	dir := filepath.Join(m.cfg.StateDir, "annotations")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, cid+".pbtxt")
	const annotation = "title:\"New Title\"\ntags:\"keep\"\n"
	if err := os.WriteFile(path, []byte(annotation), 0o600); err != nil {
		t.Fatal(err)
	}

	reconcileStagedTestJobs(t, m, false)

	assertStagedSummary(t, db, cid, defaultCLIProjectID, "")
	if raw, err := os.ReadFile(path); err != nil || string(raw) != annotation {
		t.Fatalf("staged repair changed annotation: %q, %v", raw, err)
	}
}

// Without the snapshot check, an older receipt can restore a stale title
// after a rename that kept the trajectory's step count unchanged.
func TestStagedRepairHonorsCurrentSnapshots(t *testing.T) {
	for _, tc := range []struct {
		name, file      string
		snapshotAdvance time.Duration
		summaryAdvance  time.Duration
	}{
		{name: "newer daemon snapshot", file: daemonSummariesFile, snapshotAdvance: time.Minute},
		{name: "conflicting CLI snapshot at the pinned revision", file: cliSummariesFile},
		{name: "blank summary newer than the conflicting snapshot", file: cliSummariesFile,
			snapshotAdvance: time.Minute, summaryAdvance: 2 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const cid = "conv-snapshot-title"
			m, db, dir := stagedDriftFixture(t, cid, defaultCLIProjectID, "", "IDLE", 0)
			m.restartDaemonCmd = func(context.Context, func(context.Context) error) (bool, error) {
				t.Fatal("conflicting snapshot reached daemon restart")
				return false, nil
			}
			if tc.summaryAdvance != 0 {
				modified := m.now().Add(tc.summaryAdvance).Format(time.RFC3339Nano)
				if _, err := db.Exec("UPDATE conversation_summaries SET last_modified_time = ? WHERE conversation_id = ?", modified, cid); err != nil {
					t.Fatal(err)
				}
			}
			rev := conversationRevision{steps: 1, modified: m.now().Add(tc.snapshotAdvance)}
			path := filepath.Join(m.cfg.StateDir, tc.file)
			if err := os.WriteFile(path, testDaemonConversation(cid, workerTestProject, "Current title", rev), 0o600); err != nil {
				t.Fatal(err)
			}

			reconcileStagedTestJobs(t, m, false)
			assertStagedSummary(t, db, cid, defaultCLIProjectID, "")
			requireCloudReceipt(t, dir, jobstore.CloudPending, cloudManualRefresh, 1)

			out, err := m.restartPendingCloudJobs(t.Context(), false, true, nil)
			if err == nil || !strings.Contains(err.Error(), "snapshots disagree with latest local metadata") {
				t.Fatalf("explicit refresh did not reject the conflicting title: %+v, %v", out, err)
			}
			assertStagedSummary(t, db, cid, defaultCLIProjectID, "")
			requireCloudReceipt(t, dir, jobstore.CloudPending, cloudManualRefresh, 1)
		})
	}
}

// Requiring the receipt's exact revision at explicit preflight would block a
// normal refresh even when the newer snapshot corroborates the staged title.
func TestCloudRefreshTargetsAcceptsCompatibleNewerSnapshot(t *testing.T) {
	const cid = "conv-compatible-snapshot"
	m, _, _ := stagedDriftFixture(t, cid, defaultCLIProjectID, "", "IDLE", 0)
	rev := conversationRevision{steps: 1, modified: m.now().Add(time.Minute)}
	path := filepath.Join(m.cfg.StateDir, daemonSummariesFile)
	if err := os.WriteFile(path, testDaemonConversation(cid, workerTestProject, "Target Title", rev), 0o600); err != nil {
		t.Fatal(err)
	}
	jobs, _, err := m.cloudJobs()
	if err != nil {
		t.Fatal(err)
	}
	targets, err := m.cloudRefreshTargets(t.Context(), jobs)
	if err != nil {
		t.Fatal(err)
	}
	want := daemonConversation{project: workerTestProject, title: "Target Title", revision: rev}
	if got := targets[cid]; !got.matches(want) || !want.matches(got) {
		t.Fatalf("explicit target = %+v, want %+v", got, want)
	}
}

// Removing the raw-summary field checks lets repair replace bindings even
// when only the indexed columns reverted.
func TestStagedRepairPreservesConflictingRawSummary(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  []byte
	}{
		{
			name: "moved project",
			raw:  protohelper.MakeLengthDelimited(summaryTrajectoryField, protohelper.MakeLengthDelimited(trajectoryProjectField, []byte("different-project"))),
		},
		{
			name: "edited title",
			raw:  protohelper.MakeLengthDelimited(summaryAnnotationsField, protohelper.MakeLengthDelimited(annotationTitleField, []byte("New Title"))),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const cid = "conv-raw-summary"
			m, db, _ := stagedDriftFixture(t, cid, defaultCLIProjectID, "", "IDLE", 0)
			if _, err := db.Exec("ALTER TABLE conversation_summaries ADD COLUMN raw_summary BLOB"); err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec("UPDATE conversation_summaries SET raw_summary = ? WHERE conversation_id = ?", tc.raw, cid); err != nil {
				t.Fatal(err)
			}
			reconcileStagedTestJobs(t, m, false)
			assertStagedSummary(t, db, cid, defaultCLIProjectID, "")
			var raw []byte
			if err := db.QueryRow("SELECT raw_summary FROM conversation_summaries WHERE conversation_id = ?", cid).Scan(&raw); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(raw, tc.raw) {
				t.Fatal("staged repair replaced conflicting raw summary metadata")
			}
		})
	}
}

func openStagedTestTrajectory(t *testing.T, m *Manager, cid string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", conversationDBURI(filepath.Join(m.cfg.StateDir, "conversations", cid+".db"), "rw"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func reconcileStagedTestJobs(t *testing.T, m *Manager, explicit bool) {
	t.Helper()
	jobs, _, err := m.cloudJobs()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.reconcileCloudJobs(t.Context(), jobs, explicit); err != nil {
		t.Fatal(err)
	}
}

func assertStagedSummary(t *testing.T, db *sql.DB, cid, wantProject, wantTitle string) {
	t.Helper()
	var project, title string
	if err := db.QueryRow("SELECT project_id, title FROM conversation_summaries WHERE conversation_id = ?", cid).Scan(&project, &title); err != nil {
		t.Fatal(err)
	}
	if project != wantProject || title != wantTitle {
		t.Fatalf("summary = (%q, %q), want (%q, %q)", project, title, wantProject, wantTitle)
	}
}

func TestStatusObservedLocalBinding(t *testing.T) {
	m, db := testCloudWorker(t)
	now := time.Now().UTC()
	const cid = "status-binding-conv"
	if _, err := db.Exec("INSERT INTO conversation_summaries VALUES (?, 'Title', 'Preview', 1, ?, 'IDLE', 0, ?)",
		cid, now.Format(time.RFC3339Nano), workerTestProject); err != nil {
		t.Fatal(err)
	}

	// 1. Hot Status() must not read SQLite; ObserveLocalBindingForResponse enriches matching local binding.
	testCloudTerminalJob(t, m, "job-match", cid, "Title")
	st, err := m.Status("job-match")
	if err != nil {
		t.Fatal(err)
	}
	if st.LocalProjectID != "" || st.LocalBindingVerified != nil {
		t.Fatalf("Status() must not read local binding DB, got (%q, %v)", st.LocalProjectID, st.LocalBindingVerified)
	}
	m.ObserveLocalBindingForResponse(t.Context(), &st)
	if st.LocalProjectID != workerTestProject || st.LocalBindingVerified == nil || !*st.LocalBindingVerified {
		t.Fatalf("matching binding = (%q, %v), want (%q, true)", st.LocalProjectID, st.LocalBindingVerified, workerTestProject)
	}

	// 2. Mismatched local binding (reverted to default-cli-project).
	if _, err := db.Exec("UPDATE conversation_summaries SET project_id = 'default-cli-project' WHERE conversation_id = ?", cid); err != nil {
		t.Fatal(err)
	}
	st, err = m.Status("job-match")
	if err != nil {
		t.Fatal(err)
	}
	m.ObserveLocalBindingForResponse(t.Context(), &st)
	if st.LocalProjectID != "default-cli-project" || st.LocalBindingVerified == nil || *st.LocalBindingVerified {
		t.Fatalf("mismatched binding = (%q, %v), want (default-cli-project, false)", st.LocalProjectID, st.LocalBindingVerified)
	}

	// 3. Unreadable/missing DB leaves LocalBindingVerified nil (tri-state).
	_ = db.Close()
	if err := os.Remove(m.conversationsDBPath); err != nil {
		t.Fatal(err)
	}
	st, err = m.Status("job-match")
	if err != nil {
		t.Fatal(err)
	}
	m.ObserveLocalBindingForResponse(t.Context(), &st)
	if st.LocalProjectID != "" || st.LocalBindingVerified != nil {
		t.Fatalf("missing DB = (%q, %v), want empty/nil", st.LocalProjectID, st.LocalBindingVerified)
	}

	// 4. Non-cloud job omits local binding fields.
	nonCloudDir, err := m.store.Create(jobstore.Meta{
		ID:             "job-noncloud",
		ConversationID: cid,
		StartedAt:      now,
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = nonCloudDir
	if err := m.store.WriteExitCode("job-noncloud", 0); err != nil {
		t.Fatal(err)
	}
	st, err = m.Status("job-noncloud")
	if err != nil {
		t.Fatal(err)
	}
	m.ObserveLocalBindingForResponse(t.Context(), &st)
	if st.LocalProjectID != "" || st.LocalBindingVerified != nil {
		t.Fatalf("non-cloud job = (%q, %v), want empty/nil", st.LocalProjectID, st.LocalBindingVerified)
	}
	// Verify tri-state JSON encoding for false vs nil.
	falseVal := false
	b, err := json.Marshal(struct {
		LocalProjectID       string `json:"local_project_id,omitempty"`
		LocalBindingVerified *bool  `json:"local_binding_verified,omitempty"`
	}{LocalProjectID: "default-cli-project", LocalBindingVerified: &falseVal})
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != `{"local_project_id":"default-cli-project","local_binding_verified":false}` {
		t.Fatalf("unexpected JSON for false binding: %s", b)
	}
	if err := os.WriteFile(filepath.Join(m.cfg.StateDir, "marker"), []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestLocalBindingLockedSQLiteDoesNotStallHotPaths(t *testing.T) {
	m, db := testCloudWorker(t)
	now := time.Now().UTC()
	const cid = "locked-binding-conv"
	if _, err := db.Exec("INSERT INTO conversation_summaries VALUES (?, 'Title', 'Preview', 1, ?, 'IDLE', 0, ?)",
		cid, now.Format(time.RFC3339Nano), workerTestProject); err != nil {
		t.Fatal(err)
	}

	const totalJobs = 100
	jobIDs64 := make([]string, 0, 64)
	for i := range totalJobs {
		id := fmt.Sprintf("locked-job-%03d", i)
		testCloudTerminalJob(t, m, id, cid, "Title")
		if i < 64 {
			jobIDs64 = append(jobIDs64, id)
		}
	}

	// Hold an exclusive SQLite lock on the synthetic DB so any unguarded reader blocks.
	lockDB, err := sql.Open("sqlite", m.conversationsDBPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lockDB.Close() }()
	if _, err := lockDB.Exec("BEGIN EXCLUSIVE"); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = lockDB.Exec("ROLLBACK") }()

	startList := time.Now()
	page, err := m.ListJobs(JobQuery{Limit: totalJobs})
	if err != nil {
		t.Fatalf("ListJobs: %v", err)
	}
	if len(page.Jobs) != totalJobs {
		t.Fatalf("ListJobs returned %d jobs, want %d", len(page.Jobs), totalJobs)
	}
	if elapsed := time.Since(startList); elapsed > 2*time.Second {
		t.Fatalf("ListJobs stalled under SQLite lock: %v", elapsed)
	}

	startWait := time.Now()
	res, err := m.WaitAny(t.Context(), jobIDs64, time.Now().Add(200*time.Millisecond), false, nil)
	if err != nil {
		t.Fatalf("WaitAny: %v", err)
	}
	if !res.Completed {
		t.Fatal("expected WaitAny to return completed job")
	}
	if elapsed := time.Since(startWait); elapsed > 2*time.Second {
		t.Fatalf("WaitAny 64-job poll stalled under SQLite lock: %v", elapsed)
	}

	startObs := time.Now()
	st, err := m.Status(jobIDs64[0])
	if err != nil {
		t.Fatal(err)
	}
	m.ObserveLocalBindingForResponse(t.Context(), &st)
	if elapsed := time.Since(startObs); elapsed > 500*time.Millisecond {
		t.Fatalf("ObserveLocalBindingForResponse stalled under SQLite lock: %v", elapsed)
	}
	if st.LocalProjectID != "" || st.LocalBindingVerified != nil {
		t.Fatalf("locked DB must leave local binding unknown/nil, got (%q, %v)", st.LocalProjectID, st.LocalBindingVerified)
	}
}

func TestReconcileCloudJobsUsesNewestStagedRevisionAndCleansCooldown(t *testing.T) {
	m, db := testCloudWorker(t)
	now := time.Now().UTC()
	const cid = "multi-staged-conv"
	trajectory := testAdoptionTrajectory(t, m.cfg.StateDir, cid)
	if _, err := trajectory.Exec("CREATE TABLE steps (idx INTEGER PRIMARY KEY); INSERT INTO steps VALUES (0), (1), (2)"); err != nil {
		t.Fatal(err)
	}

	// Insert reverted summary so drift repair triggers.
	if _, err := db.Exec("INSERT INTO conversation_summaries VALUES (?, '', 'Preview', 1, ?, 'IDLE', 0, 'default-cli-project')",
		cid, now.Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}

	writeStaged := func(id, title string, steps int, started time.Time) {
		t.Helper()
		dir, err := m.store.Create(jobstore.Meta{
			ID:             id,
			ConversationID: cid,
			StartedAt:      started,
			Cloud:          &jobstore.CloudIntent{ProjectID: workerTestProject, Title: title},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := m.store.WriteExitCode(id, 0); err != nil {
			t.Fatal(err)
		}
		if err := jobstore.WriteCloudSync(dir, jobstore.CloudSync{
			State:          jobstore.CloudPending,
			Reason:         cloudManualRefresh,
			ConversationID: cid,
			Title:          title,
			Revision:       jobstore.CloudRevision{Modified: started, Steps: steps},
		}); err != nil {
			t.Fatal(err)
		}
	}

	// "a-old" sorts before "z-new" in store.List(), but "z-new" has higher Steps.
	writeStaged("a-old", "Old Title", 1, now.Add(-2*time.Minute))
	writeStaged("z-new", "Newest Title", 3, now.Add(-1*time.Minute))

	jobs, _, err := m.cloudJobs()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.reconcileCloudJobs(t.Context(), jobs, false); err != nil {
		t.Fatalf("reconcileCloudJobs: %v", err)
	}

	var gotProject, gotTitle string
	if err := db.QueryRow("SELECT project_id, title FROM conversation_summaries WHERE conversation_id = ?", cid).Scan(&gotProject, &gotTitle); err != nil {
		t.Fatal(err)
	}
	if gotProject != workerTestProject || gotTitle != "Newest Title" {
		t.Fatalf("repaired summary = (%q, %q), want (%q, %q)", gotProject, gotTitle, workerTestProject, "Newest Title")
	}

	// Once snapshots match and confirmCloudJob runs, cooldown entry is removed.
	snapshotDir := filepath.Dir(m.conversationsDBPath)
	snap := testDaemonConversation(cid, workerTestProject, "Newest Title", conversationRevision{modified: now, steps: 3})
	for _, name := range []string{cliSummariesFile, daemonSummariesFile} {
		if err := os.WriteFile(filepath.Join(snapshotDir, name), snap, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	jobs, _, err = m.cloudJobs()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.reconcileCloudJobs(t.Context(), jobs, false); err != nil {
		t.Fatalf("reconcileCloudJobs confirm: %v", err)
	}
	m.cloudDriftMu.Lock()
	_, stillPresent := m.cloudDriftCooldown[cid]
	m.cloudDriftMu.Unlock()
	if stillPresent {
		t.Fatalf("expected cooldown entry for %s to be cleaned after confirmation", cid)
	}
}

func TestFindIdempotentJobRestoresCwdOutsideProjectRootWarning(t *testing.T) {
	m := New(config.Config{StateDir: t.TempDir()})
	outside := t.TempDir()
	req := StartRequest{
		Prompt:         "hello",
		Cwd:            outside,
		IdempotencyKey: "idem-outside-warn",
	}
	args := buildAgyArgs(req)
	dir, err := m.store.Create(jobstore.Meta{
		ID:             "job-idem-outside",
		IdempotencyKey: req.IdempotencyKey,
		RequestKey:     requestKey(req),
		Cwd:            outside,
		ExecutionCwd:   outside,
		PID:            -1,
		StartedAt:      time.Now().UTC(),
		Cloud: &jobstore.CloudIntent{
			ProjectID:             workerTestProject,
			CwdOutsideProjectRoot: true,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = dir
	if err := m.store.WriteExitCode("job-idem-outside", 0); err != nil {
		t.Fatal(err)
	}

	job, found, err := m.findIdempotentJob(req, args)
	if err != nil || !found {
		t.Fatalf("findIdempotentJob = (%+v, %v, %v), want found", job, found, err)
	}
	if !job.CwdOutsideProjectRoot || job.CwdWarning == "" {
		t.Fatalf("expected CwdOutsideProjectRoot=true and non-empty CwdWarning on replay, got %+v", job)
	}
}
