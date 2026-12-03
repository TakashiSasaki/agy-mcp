package mcptools

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/tphakala/agy-mcp/v2/internal/manager"
)

// parseWait validates a caller-supplied inline wait, clamping it to the shared
// ceiling (maxSyncWait) and using that same ceiling as the default when the
// caller names none. agy_run_sync and agy_wait both call it, so the two cannot
// drift on either the default or the cap.
func parseWait(s string) (time.Duration, error) {
	if s == "" {
		return maxSyncWait(), nil
	}
	// parsePositiveDuration is the shared parse-and-positivity half; the wait's own
	// policy is to clamp a too-large value to the sync cap rather than reject it,
	// which is where it legitimately diverges from the timeout validator.
	d, err := parsePositiveDuration("wait", s, "45s")
	if err != nil {
		return 0, err
	}
	return min(d, maxSyncWait()), nil
}

const defaultProgressHeartbeat = 10 * time.Second

func progressHeartbeat() time.Duration {
	if v := os.Getenv("AGY_MCP_PROGRESS_HEARTBEAT"); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			return d
		}
	}
	return defaultProgressHeartbeat
}

// awaitJob blocks until the job is terminal or the deadline passes, emitting
// MCP progress notifications when the client supplied a progress token.
// Notifications are throttled to fire on step changes or a 10s heartbeat to avoid
// overwhelming network transports while remaining responsive.
func awaitJob(ctx context.Context, req *mcp.CallToolRequest, mgr *manager.Manager, jobID string, deadline time.Time, includeResult *bool, waitForCloud bool) (runSyncOutput, error) {
	token := req.Params.GetProgressToken()
	lastNotified := time.Duration(-1)
	lastStepType := ""
	lastStepIndex := -1
	lastToolName := ""
	heartbeat := progressHeartbeat()
	onTick := func(st manager.Status) {
		sec := st.Elapsed.Truncate(time.Second)
		if token == nil {
			return
		}
		stepChanged := (st.StepType != "" && st.StepType != lastStepType) ||
			(st.StepIndex > 0 && st.StepIndex != lastStepIndex) ||
			(st.ToolName != "" && st.ToolName != lastToolName)
		heartbeatDue := lastNotified < 0 || sec-lastNotified >= heartbeat
		if !stepChanged && !heartbeatDue {
			return
		}
		lastNotified = sec
		lastStepType = st.StepType
		lastStepIndex = st.StepIndex
		lastToolName = st.ToolName
		// Best effort: the result, not the notifications, is the contract. Bound
		// each send to one poll tick so a client that stopped draining the stream
		// cannot park the wait loop past its cap.
		nctx, ncancel := context.WithTimeout(ctx, manager.WaitPollInterval)
		// Name the step agy is on when the stream has reported one, so the message
		// says what the run is doing rather than only how long it has been at it.
		msg := fmt.Sprintf("job %s running (%s)", jobID, sec)
		if st.State != manager.StateRunning {
			msg = fmt.Sprintf("job %s execution %s; cloud sync %s", jobID, st.State, st.CloudSyncState)
		} else if st.StepType == "tool" && st.ToolName != "" {
			msg += fmt.Sprintf(": %s (step %d)", st.ToolName, st.StepIndex)
		} else if st.StepType != "" {
			msg += fmt.Sprintf(": %s (step %d)", st.StepType, st.StepIndex)
		}
		_ = req.Session.NotifyProgress(nctx, &mcp.ProgressNotificationParams{
			ProgressToken: token,
			Progress:      st.Elapsed.Seconds(),
			Message:       msg,
		})
		ncancel()
	}
	wait := mgr.WaitTerminal
	if waitForCloud {
		wait = mgr.WaitCloudJob
	}
	st, terminal, err := wait(ctx, jobID, deadline, onTick)
	if err != nil {
		// Classify by error identity, not context state: ctx can already be
		// Done() in the same poll tick as an unrelated Status() read failure,
		// so checking ctx.Err() != nil alone would mislabel that failure as a
		// cancellation. Only report cancellation when WaitTerminal's error is
		// actually the context error.
		if cerr := ctx.Err(); cerr != nil && errors.Is(err, cerr) {
			// The client gave up on the call; the job stays alive under its
			// detached supervisor. Carry the job id in the error so a
			// gracefully-cancelling client can still find the job.
			return runSyncOutput{}, fmt.Errorf("wait cancelled; use agy_wait or agy_status with job %s: %w", jobID, err)
		}
		return runSyncOutput{}, fmt.Errorf("job %s status read failed: %w", jobID, err)
	}
	mgr.ObserveLocalBindingForResponse(ctx, &st)
	out := runSyncOutput{JobID: jobID, statusOutput: toStatusOutput(st)}
	out.Quota = quotaFor(mgr)
	include := includeResult == nil || *includeResult
	if !include {
		out.Result, out.ResultIncluded = "", false
		if out.ResultAvailable {
			out.NextAction = nextActionGetResult
		}
	}
	if st.State != manager.StateRunning {
		if include {
			markCollected(mgr, jobID)
		}
	}
	if !terminal && st.State == manager.StateRunning {
		// Name agy_wait first: one blocking call is cheaper than an agy_status poll
		// loop, and the note is the instruction a caller actually acts on at overrun
		// (the tool description is far away by then). Saying the job is still running
		// also has to be unambiguous, or a caller reads "not done" as "failed" and
		// re-sends the same prompt, paying for the work twice.
		detail := ""
		if st.StepType == "tool" && st.ToolName != "" {
			detail = fmt.Sprintf(" Last tool: %s (step %d).", st.ToolName, st.StepIndex)
		} else if st.StepType != "" && st.ToolName != "" {
			detail = fmt.Sprintf(" Last activity: %s (step %d; last tool: %s).", st.StepType, st.StepIndex, st.ToolName)
		} else if st.StepType != "" {
			detail = fmt.Sprintf(" Last activity: %s (step %d).", st.StepType, st.StepIndex)
		} else if st.ToolName != "" {
			detail = fmt.Sprintf(" Last tool: %s (step %d).", st.ToolName, st.StepIndex)
		}
		out.Note = fmt.Sprintf("wait cap reached; this is not a failure, the job is still running.%s Call agy_wait with this job_id to block until it finishes, or agy_status to check it now. Do not re-send the prompt.", detail)
	} else if !terminal {
		out.Note = "execution finished. Cloud confirmation is still pending and may require an explicit Remote Control refresh."
	}
	return out, nil
}

// markCollected records that this tool is returning the job's terminal
// outcome, so hook-wait can skip a wake that would
// repeat it (issue #194). Handlers call it with the full terminal outcome or
// the final result page in hand. Running jobs, summary-only snapshots and
// intermediate pages must not suppress the wake that job still owes.
// The write is best effort: a failed write leaves the marker absent, which costs
// one redundant wake and never a lost one.
func markCollected(mgr *manager.Manager, jobID string) {
	_ = mgr.MarkCollected(jobID)
}
