package mcptools

import (
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/tphakala/agy-mcp/v2/internal/config"
	"github.com/tphakala/agy-mcp/v2/internal/jobstore"
	"github.com/tphakala/agy-mcp/v2/internal/manager"
)

func TestCloudRunRequiresProjectOnProductionServer(t *testing.T) {
	mgr := testManager(t)
	cs := connectTestServer(t, NewServer(mgr), mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil))
	for _, name := range []string{toolAgyRun, ToolAgyRunSync} {
		for _, args := range []map[string]any{{"prompt": "missing"}, {"prompt": "blank", "project": "  "}} {
			result, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: args})
			if err != nil || !result.IsError {
				t.Fatalf("%s accepted missing project: %+v %v", name, result, err)
			}
			out := structMap(t, result.StructuredContent)
			if out["start_error_code"] != startInvalidArgument || out["job_started"] != false {
				t.Fatalf("%s did not refuse before job creation: %+v", name, out)
			}
		}
	}
}

func TestCloudWaitReturnsExecutionUnlessCloudWasRequested(t *testing.T) {
	cfg := config.Config{StateDir: t.TempDir()}
	store := jobstore.New(cfg.StateDir)
	const jobID = "job-cloud-pending"
	if _, err := store.Create(jobstore.Meta{
		ID: jobID, StartedAt: time.Now(), Cloud: &jobstore.CloudIntent{ProjectID: "project"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.WriteExitCode(jobID, 0); err != nil {
		t.Fatal(err)
	}
	cs := connectTestServer(t, NewServer(manager.New(cfg)), mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil))
	for _, waitForCloud := range []bool{false, true} {
		params := map[string]any{"job_id": jobID, "wait": "1ms", "include_result": false}
		if waitForCloud {
			params["wait_for_cloud"] = true
		}
		result, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: toolAgyWait, Arguments: params})
		if err != nil || result.IsError {
			t.Fatalf("agy_wait: %+v %v", result, err)
		}
		out := structMap(t, result.StructuredContent)
		note, _ := out["note"].(string)
		if out["state"] != manager.StateDone || out["cloud_sync_state"] != jobstore.CloudPending ||
			waitForCloud != strings.Contains(note, "explicit Remote Control refresh") {
			t.Fatalf("wait_for_cloud=%v: %+v", waitForCloud, out)
		}
	}
}
