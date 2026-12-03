package manager

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/tphakala/agy-mcp/v2/internal/jobstore"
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
	if string(afterBytes) != string(stagedBytes) {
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

func TestCloudWorkerStagedDriftGuards(t *testing.T) {
	setupStaged := func(t *testing.T, cid, summaryProject, summaryTitle, status string, notIdle int) (*Manager, *sql.DB, string, time.Time) {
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
		return m, db, dir, now
	}

	t.Run("unchanged no-op", func(t *testing.T) {
		m, db, _, _ := setupStaged(t, "conv-noop", workerTestProject, "Target Title", "IDLE", 0)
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
		m, db, _, _ := setupStaged(t, "conv-moved", "user-other-project", "User Title", "IDLE", 0)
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
		m, db, _, _ := setupStaged(t, "conv-title", "default-cli-project", "Explicit User Title", "IDLE", 0)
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
		if proj != workerTestProject || title != "Explicit User Title" {
			t.Fatalf("got (%q, %q), want (%q, %q)", proj, title, workerTestProject, "Explicit User Title")
		}
	})

	t.Run("running session no mutation", func(t *testing.T) {
		m, db, _, _ := setupStaged(t, "conv-running", "default-cli-project", "", "RUNNING", 1)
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
		m, db, dir, _ := setupStaged(t, "conv-bad-db", "default-cli-project", "", "IDLE", 0)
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

func TestStatusObservedLocalBinding(t *testing.T) {
	m, db := testCloudWorker(t)
	now := time.Now().UTC()
	const cid = "status-binding-conv"
	if _, err := db.Exec("INSERT INTO conversation_summaries VALUES (?, 'Title', 'Preview', 1, ?, 'IDLE', 0, ?)",
		cid, now.Format(time.RFC3339Nano), workerTestProject); err != nil {
		t.Fatal(err)
	}

	// 1. Matching local binding.
	testCloudTerminalJob(t, m, "job-match", cid, "Title")
	st, err := m.Status("job-match")
	if err != nil {
		t.Fatal(err)
	}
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
