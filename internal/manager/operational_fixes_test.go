package manager

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tphakala/agy-mcp/v2/internal/jobstore"
	"github.com/tphakala/agy-mcp/v2/internal/streamjson"
)

func TestStatusReconcilesStaleProgressFromEventsJournal(t *testing.T) {
	boot := readBootID()
	m := newManager(t, managerOpts{})
	staleTime := time.Date(2026, 11, 22, 5, 28, 25, 0, time.UTC)
	freshTime := time.Date(2026, 11, 22, 5, 34, 48, 0, time.UTC)

	dir, err := m.store.Create(jobstore.Meta{
		ID:        "j-stale-prog",
		StartedAt: staleTime.Add(-1 * time.Minute),
		PID:       os.Getpid(),
		BootID:    boot,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Simulate progress.json stuck at step 9 while events.ndjson advanced to step 80.
	if err := jobstore.WriteProgressDir(dir, jobstore.Progress{
		ConversationID: "conv-1",
		StepIndex:      9,
		StepType:       "tool",
		StepState:      streamjson.StateActive,
		ToolName:       "run_command",
		UpdatedAt:      staleTime,
	}); err != nil {
		t.Fatal(err)
	}

	evLine1, _ := json.Marshal(jobstore.JournalRecord{
		ObservedAt: staleTime,
		Event:      json.RawMessage(`{"event":"step_update","step_update":{"step_index":9,"state":"ACTIVE","step_type":"tool","tool_name":"run_command"}}`),
	})
	evLine2, _ := json.Marshal(jobstore.JournalRecord{
		ObservedAt: freshTime,
		Event:      json.RawMessage(`{"event":"step_update","step_update":{"step_index":80,"state":"ACTIVE","step_type":"tool","tool_info":{"name":"edit_file"}}}`),
	})
	if err := os.WriteFile(filepath.Join(dir, jobstore.EventsFile), append(append(evLine1, '\n'), append(evLine2, '\n')...), 0o600); err != nil {
		t.Fatal(err)
	}

	st, err := m.Status("j-stale-prog")
	if err != nil {
		t.Fatal(err)
	}
	if st.StepIndex != 80 {
		t.Fatalf("StepIndex = %d, want 80 (reconciled from events.ndjson)", st.StepIndex)
	}
	if st.ToolName != "edit_file" {
		t.Fatalf("ToolName = %q, want edit_file (from tool_info.name)", st.ToolName)
	}
	if !st.ProgressUpdatedAt.Equal(freshTime) {
		t.Fatalf("ProgressUpdatedAt = %v, want %v", st.ProgressUpdatedAt, freshTime)
	}
}

func TestStatusExtractsEffectiveModelFromResultAndStep(t *testing.T) {
	boot := readBootID()
	m := newManager(t, managerOpts{})

	t.Run("result payload model populates effective_model with cli_result source", func(t *testing.T) {
		dir, err := m.store.Create(jobstore.Meta{
			ID:        "j-eff-result",
			StartedAt: time.Now().Add(-5 * time.Second),
			PID:       0,
			BootID:    boot,
			Model:     "gemini-4-neon-medium",
		})
		if err != nil {
			t.Fatal(err)
		}
		writeResultPayload(t, dir, streamjson.Result{
			ConversationID: "conv-r",
			Status:         streamjson.StatusSuccess,
			Response:       "ok",
			Model:          "gemini-4-neon-medium-202611",
			NumTurns:       1,
		})
		_ = m.store.WriteExitCode("j-eff-result", 0)

		st, err := m.Status("j-eff-result")
		if err != nil {
			t.Fatal(err)
		}
		if st.EffectiveModel == nil || *st.EffectiveModel != "gemini-4-neon-medium-202611" {
			t.Fatalf("EffectiveModel = %v, want gemini-4-neon-medium-202611", st.EffectiveModel)
		}
		if st.EffectiveModelSource != ModelSourceCLIResult {
			t.Fatalf("EffectiveModelSource = %q, want %q", st.EffectiveModelSource, ModelSourceCLIResult)
		}
	})

	t.Run("step progress effective_model populates cli_step source", func(t *testing.T) {
		dir, err := m.store.Create(jobstore.Meta{
			ID:        "j-eff-step",
			StartedAt: time.Now().Add(-5 * time.Second),
			PID:       0,
			BootID:    boot,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := jobstore.WriteProgressDir(dir, jobstore.Progress{
			ConversationID: "conv-s",
			InitModel:      "gemini-4-neon-medium",
			EffectiveModel: "gemini-4-neon-medium-actual",
			StepIndex:      2,
			StepType:       streamjson.StepTypeAgentResponse,
			UpdatedAt:      time.Now(),
		}); err != nil {
			t.Fatal(err)
		}
		writeResultPayload(t, dir, streamjson.Result{
			ConversationID: "conv-s",
			Status:         streamjson.StatusSuccess,
			Response:       "ok",
			NumTurns:       1,
		})
		_ = m.store.WriteExitCode("j-eff-step", 0)

		st, err := m.Status("j-eff-step")
		if err != nil {
			t.Fatal(err)
		}
		if st.EffectiveModel == nil || *st.EffectiveModel != "gemini-4-neon-medium-actual" {
			t.Fatalf("EffectiveModel = %v, want gemini-4-neon-medium-actual", st.EffectiveModel)
		}
		if st.EffectiveModelSource != ModelSourceCLIStep {
			t.Fatalf("EffectiveModelSource = %q, want %q", st.EffectiveModelSource, ModelSourceCLIStep)
		}
	})
}

func TestAcquireCloudGateRetriesTransientContention(t *testing.T) {
	m := newManager(t, managerOpts{})
	m.conversationsDBPath = filepath.Join(t.TempDir(), "conversation_summaries.db")
	if err := os.MkdirAll(m.cloudDir(), 0o700); err != nil {
		t.Fatal(err)
	}

	holder, err := m.tryCloudLock(cloudGateName)
	if err != nil || holder == nil {
		t.Fatalf("initial lock failed: holder=%v err=%v", holder, err)
	}
	go func() {
		time.Sleep(80 * time.Millisecond)
		_ = holder.Close()
	}()

	gate, waited, err := m.acquireCloudGate(1 * time.Second)
	if err != nil {
		t.Fatalf("acquireCloudGate returned error: %v", err)
	}
	if gate == nil {
		t.Fatalf("acquireCloudGate failed to acquire after transient release (waited=%v)", waited)
	}
	_ = gate.Close()
	if waited <= 0 {
		t.Fatalf("expected positive wait duration under contention, got %v", waited)
	}
}

func TestAcquireCloudGateExhaustsBudgetWhenHeld(t *testing.T) {
	m := newManager(t, managerOpts{})
	m.conversationsDBPath = filepath.Join(t.TempDir(), "conversation_summaries.db")
	if err := os.MkdirAll(m.cloudDir(), 0o700); err != nil {
		t.Fatal(err)
	}

	holder, err := m.tryCloudLock(cloudGateName)
	if err != nil || holder == nil {
		t.Fatalf("initial lock failed: holder=%v err=%v", holder, err)
	}
	defer func() { _ = holder.Close() }()

	gate, waited, err := m.acquireCloudGate(120 * time.Millisecond)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if gate != nil {
		_ = gate.Close()
		t.Fatal("expected nil gate while lock remains held")
	}
	if waited < 100*time.Millisecond {
		t.Fatalf("waited = %v, want at least ~100ms", waited)
	}
}

func TestResolveProjectTargetAmbiguousListsMostActiveFirst(t *testing.T) {
	regDir := t.TempDir()
	dbPath := filepath.Join(t.TempDir(), "conversation_summaries.db")

	for _, p := range []struct {
		id, name, root string
	}{
		{"proj-empty", "agy-mcp", "/data/agy-mcp-empty"},
		{"proj-active", "agy-mcp", "/data/agy-mcp"},
	} {
		data, err := json.Marshal(map[string]any{
			"id": p.id, "name": p.name,
			"projectResources": map[string]any{
				"resources": []map[string]string{{"folderUri": p.root}},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(regDir, p.id+".json"), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`CREATE TABLE conversation_summaries (conversation_id TEXT, project_id TEXT, last_modified_time INTEGER);
		INSERT INTO conversation_summaries VALUES ('c1', 'proj-active', 1795320000);
		INSERT INTO conversation_summaries VALUES ('c2', 'proj-active', 1795325000);`)
	if err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	m := newManager(t, managerOpts{})
	m.SetProjectDirsForTest(regDir, t.TempDir())
	m.conversationsDBPath = dbPath

	_, err = m.resolveProjectTarget("agy-mcp", "")
	if err == nil {
		t.Fatal("expected ambiguous error")
	}
	msg := err.Error()
	idxActive := strings.Index(msg, "proj-active")
	idxEmpty := strings.Index(msg, "proj-empty")
	if idxActive < 0 || idxEmpty < 0 || idxActive >= idxEmpty {
		t.Fatalf("ambiguous error should list proj-active before proj-empty: %q", msg)
	}
	if !strings.Contains(msg, "2 conversations") || !strings.Contains(msg, "0 conversations") {
		t.Fatalf("ambiguous error should include conversation counts: %q", msg)
	}
}
