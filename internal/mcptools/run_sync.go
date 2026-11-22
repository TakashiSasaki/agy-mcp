package mcptools

import (
	"context"
	"os"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/tphakala/agy-mcp/v2/internal/manager"
)

const (
	// syncWaitCeiling is the built-in inline-wait ceiling for agy_run_sync and
	// agy_wait. Standard MCP clients commonly enforce a ~60s per-call timeout
	// (DEADLINE_EXCEEDED), so 45s leaves a safe margin for agy-mcp's graceful
	// still-running response (carrying job_id) to reach the caller before the
	// client abandons the call and orphans the running job.
	//
	// Progress notifications do not reliably extend client per-call deadlines,
	// so the ceiling keeps headroom below 60s. Clients with longer or shorter
	// timeouts can override it via AGY_MCP_SYNC_WAIT_CAP. See issue #178.
	syncWaitCeiling = 45 * time.Second

	// envSyncWaitCap overrides syncWaitCeiling for a client whose per-call timeout
	// differs from the ~60s default: one that tolerates longer calls can raise it,
	// a stricter one can lower it. The value is a Go duration; anything that does
	// not parse as a positive duration is ignored and the built-in ceiling stands.
	envSyncWaitCap = "AGY_MCP_SYNC_WAIT_CAP"
)

// maxSyncWait resolves the effective inline-wait ceiling: AGY_MCP_SYNC_WAIT_CAP
// when it parses as a positive Go duration, otherwise the built-in
// syncWaitCeiling. It is both the clamp for a caller-supplied wait and the default
// when the caller names none (parseWait), so agy_run_sync and agy_wait cannot
// drift on either. Longer runs are for agy_run + agy_wait/agy_status, re-issued
// until the job is terminal.
func maxSyncWait() time.Duration {
	if v := os.Getenv(envSyncWaitCap); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			return d
		}
	}
	return syncWaitCeiling
}

// runSyncInput is runInput plus the inline wait cap.
type runSyncInput struct {
	IncludeResult *bool `json:"include_result,omitempty" jsonschema:"include terminal result body (default true); false returns metadata without collecting the job; retrieve text with agy_get_result"`
	runInput
	Wait         string `json:"wait,omitempty" jsonschema:"maximum wait as a positive Go duration such as 30s or 45s. Omitted or empty uses the effective ceiling (default 45s, see agy_info.max_inline_wait). Larger values clamp to the ceiling"`
	WaitForCloud bool   `json:"wait_for_cloud,omitempty" jsonschema:"also wait for the cloud receipt to settle (default false). A wait observes a refresh initiated separately by an operator"`
}

type runSyncOutput struct {
	JobID string `json:"job_id" jsonschema:"handle for this run; still valid after the inline wait runs out, for agy_wait, agy_status or agy_cancel"`
	statusOutput
	Note string `json:"note,omitempty" jsonschema:"set when execution or cloud sync outlives the inline wait; explains how to follow the same job"`
}

// registerRunSync adds the agy_run_sync tool: start a job, wait inline for it
// (bounded), streaming progress notifications when the client asked for them.
func registerRunSync(s *toolServer, mgr *manager.Manager, start func(manager.StartRequest) (manager.Job, error)) {
	addStartTool(s, &mcp.Tool{
		Name:        toolAgyRunSync,
		Title:       "Delegate to agy (wait inline)",
		Annotations: annDelegate,
		Description: "Delegate a prompt to an agy model and wait inline (bounded by wait; pass wait_for_cloud true to also wait for cloud confirmation). " +
			"Use for bounded tasks expected to finish within the wait (focused peer review, second opinion, rubber-duck); prefer agy_run for long, open-ended, or parallel tasks. " +
			"If execution outlives wait, follow the returned job_id with agy_wait or agy_status. " +
			"Streams progress notifications when requested. include_result false omits terminal text and leaves it uncollected for agy_get_result. " +
			"Check agy_usage before skippable work with priority optional.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in runSyncInput) (*mcp.CallToolResult, runSyncOutput, error) {
		wait, err := parseWait(in.Wait)
		if err != nil {
			return nil, runSyncOutput{}, invalidRunError(err)
		}
		startReq, err := in.toStartRequest()
		if err != nil {
			return nil, runSyncOutput{}, invalidRunError(err)
		}
		job, err := start(startReq)
		if err != nil {
			return nil, runSyncOutput{}, err
		}
		out, err := awaitJob(ctx, req, mgr, job.ID, time.Now().Add(wait), in.IncludeResult, in.WaitForCloud)
		if err != nil {
			return nil, runSyncOutput{}, &manager.StartError{Code: "wait_interrupted", NextAction: "inspect_job", JobID: job.ID, JobStarted: new(true), Err: err}
		}
		return nil, out, nil
	})
}
