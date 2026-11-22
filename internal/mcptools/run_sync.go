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
	// agy_wait. It sits well below the ~120s per-call timeout common MCP clients
	// (Claude Code among them) impose on a single tool call. Staying under that
	// ceiling is what lets agy-mcp's own graceful still-running result reach the
	// caller before the client abandons the call: that result carries the job_id
	// needed to reconcile the run with agy_wait or agy_status, whereas the client's
	// synthesized "timed out" failure discards agy-mcp's response and the job_id
	// with it, orphaning a job that is still running under its detached supervisor.
	//
	// The measured client cap is not perfectly deterministic (in one session a call
	// was abandoned at ~120s while another returned at ~157s), and progress
	// notifications do not extend it, so the ceiling keeps a wide margin rather than
	// sitting at the edge. See issue #178 for the characterization.
	syncWaitCeiling = 90 * time.Second

	// envSyncWaitCap overrides syncWaitCeiling for a client whose per-call timeout
	// differs from Claude Code's: one that tolerates longer calls can raise it, a
	// stricter one can lower it. The value is a Go duration; anything that does not
	// parse as a positive duration is ignored and the built-in ceiling stands.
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
	Wait         string `json:"wait,omitempty" jsonschema:"maximum wait as a positive Go duration such as 30s or 1m. Omitted or empty uses the effective ceiling (default 90s, see agy_info.max_inline_wait). Larger values clamp to the ceiling"`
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
		Description: "Delegate a prompt to an agy model and wait for execution (bounded by wait). Pass wait_for_cloud true to also wait for the cloud receipt. " +
			"Use when the answer is needed before your next step AND the task is bounded enough to finish within the wait: " +
			"a focused peer review, a second opinion, a rubber-duck question. " +
			"For open-ended work that routinely runs past the wait cap (web research, a whole-codebase review), " +
			"and for parallel work, prefer agy_run. Both run tools persist the conversation locally and report cloud sync separately. " +
			"If execution outlives the wait, use agy_wait or agy_status with the returned job_id. " +
			"If a transport failure could make job creation ambiguous, supply idempotency_key and reuse it on the retry. " +
			"Streams progress notifications while waiting when the client asks for them. include_result false omits terminal text and leaves it uncollected for agy_get_result. " +
			"The delegated agent runs with permission checks disabled: it can edit files under cwd and under any " +
			"dirs, and may reach the network. Say so in the prompt if the run must not touch the repo. " +
			"For work that may be skipped (a peer review, a second opinion, a rubber-duck pass), check agy_usage and pass priority optional so the run is refused while quota is low.",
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
