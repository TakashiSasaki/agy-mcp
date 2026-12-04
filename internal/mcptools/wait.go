package mcptools

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/tphakala/agy-mcp/v2/internal/manager"
)

// waitInput is the input for agy_wait.
type waitInput struct {
	IncludeResult *bool  `json:"include_result,omitempty" jsonschema:"include terminal result body (default true); false returns metadata without collecting the job; retrieve text with agy_get_result"`
	JobID         string `json:"job_id" jsonschema:"job id to wait for, as returned by agy_run or agy_run_sync"`
	Wait          string `json:"wait,omitempty" jsonschema:"maximum wait as a positive Go duration. Omitted or empty uses the effective ceiling (default 45s, see agy_info.max_inline_wait). Larger values clamp to the ceiling"`
	WaitForCloud  bool   `json:"wait_for_cloud,omitempty" jsonschema:"also wait for the cloud receipt to settle (default false). A wait observes a refresh initiated separately by an operator"`
}

// waitAnyInput is the input for agy_wait_any.
type waitAnyInput struct {
	JobIDs        []string `json:"job_ids" jsonschema:"non-empty list of job ids to watch concurrently (maximum 64 distinct ids); fails fast if any id is empty or unknown"`
	Wait          string   `json:"wait,omitempty" jsonschema:"maximum wait as a positive Go duration. Omitted or empty uses the effective ceiling (default 45s, see agy_info.max_inline_wait). Larger values clamp to the ceiling"`
	IncludeResult *bool    `json:"include_result,omitempty" jsonschema:"include terminal result body for the single selected completed job (default true); false omits result text and marks no job collected. Unrelated jobs are never marked collected"`
	WaitForCloud  bool     `json:"wait_for_cloud,omitempty" jsonschema:"also wait for the cloud receipt to settle before treating a job as ready (default false). Distinguishes execution completion from pending cloud sync"`
}

// waitAnyJobSummary is a lightweight snapshot of one watched job.
type waitAnyJobSummary struct {
	JobID             string `json:"job_id" jsonschema:"watched job id"`
	TaskLabel         string `json:"task_label,omitempty" jsonschema:"caller-supplied label for identifying the job"`
	State             string `json:"state" jsonschema:"running, done, failed or cancelled"`
	CloudSyncState    string `json:"cloud_sync_state,omitempty" jsonschema:"pending, unavailable, confirmed or failed, separately from execution state"`
	CloudSyncReason   string `json:"cloud_sync_reason,omitempty" jsonschema:"reason for a pending, unavailable or failed cloud sync observation"`
	Elapsed           string `json:"elapsed" jsonschema:"wall-clock time the job has run, frozen at completion once terminal"`
	ProgressUpdatedAt string `json:"progress_updated_at,omitempty" jsonschema:"UTC RFC 3339 timestamp of the last CLI progress update"`
	StepIndex         int    `json:"step_index,omitempty" jsonschema:"last observed CLI step index when available"`
	StepType          string `json:"step_type,omitempty" jsonschema:"last observed CLI step type when available"`
	ToolName          string `json:"tool_name,omitempty" jsonschema:"last observed tool name executed by agy when available"`
	ResultAvailable   bool   `json:"result_available" jsonschema:"whether this job currently has recoverable result text"`
	Collected         bool   `json:"collected" jsonschema:"whether this job was already marked collected; unrelated ready jobs stay uncollected"`
	Ready             bool   `json:"ready" jsonschema:"true when this job satisfied the wait condition (terminal execution, plus settled cloud sync when wait_for_cloud is true)"`
}

// waitAnyOutput is the output for agy_wait_any.
type waitAnyOutput struct {
	Completed     bool                `json:"completed" jsonschema:"true when at least one watched job satisfied the wait condition before the wait cap; false when the cap was reached with none ready"`
	JobID         string              `json:"job_id,omitempty" jsonschema:"selected ready job id when completed is true; absent when the wait cap was reached"`
	CompletedJob  *statusResponse     `json:"completed_job,omitempty" jsonschema:"full status of the single selected completed job (with result when include_result is true); absent when completed is false"`
	ReadyJobIDs   []string            `json:"ready_job_ids" jsonschema:"all watched job ids that satisfied the wait condition at return time; other ready jobs besides job_id are not marked collected"`
	PendingJobIDs []string            `json:"pending_job_ids" jsonschema:"watched job ids still running or still awaiting cloud sync"`
	Jobs          []waitAnyJobSummary `json:"jobs" jsonschema:"lightweight per-job snapshots in caller order, without result bodies"`
	Note          string              `json:"note,omitempty" jsonschema:"set when completed is false; distinguishes still-running jobs from jobs whose execution finished while cloud sync is still pending"`
	Quota         *quotaSummaryOutput `json:"quota,omitempty" jsonschema:"agy quota per group as the server last read it (see agy_usage); absent when unavailable"`
}

// registerWait adds the agy_wait tool: block on an existing job until it
// finishes (bounded), streaming progress notifications when the client asked
// for them. It shares agy_run_sync's wait phase, so one agy_wait call
// replaces an agy_status poll loop.
func registerWait(s *toolServer, mgr *manager.Manager) {
	addTool(s, &mcp.Tool{
		Name:        toolAgyWait,
		Title:       "Wait for an agy job",
		Annotations: annReadLocal,
		Description: "Block until execution finishes (bounded by wait). Pass wait_for_cloud true to also wait for the cloud receipt. " +
			"Accepts any job_id, whether it came from agy_run or from an agy_run_sync that " +
			"outlived its inline wait. Prefer one agy_wait over repeated agy_status polling " +
			"when the next step depends on the job's result; use agy_status instead for a " +
			"single non-blocking check. If the connection delays other calls behind a long wait, " +
			"use agy_status or pass a shorter wait for the same job. Streams progress notifications while waiting when the " +
			"client asks for them. Read state for execution and cloud_sync_state for sync. " +
			"Follow the same job_id when execution is still running. Cloud confirmation can require an explicit Remote Control refresh. include_result false omits terminal text and leaves it uncollected for agy_get_result." + inlineWaitGuide,
	}, func(ctx context.Context, req *mcp.CallToolRequest, in waitInput) (*mcp.CallToolResult, runSyncOutput, error) {
		wait, err := parseWait(in.Wait)
		if err != nil {
			return nil, runSyncOutput{}, err
		}
		// An unknown job needs no separate pre-check: WaitTerminal's first action is
		// the same Status read, and it returns before any polling, so awaitJob's
		// "status read failed" path already fails a typo'd id fast. The pre-check only
		// duplicated a potentially large out-file read on every wait against a
		// terminal job.
		out, err := awaitJob(ctx, req, mgr, in.JobID, time.Now().Add(wait), in.IncludeResult, in.WaitForCloud)
		if err != nil {
			return nil, runSyncOutput{}, err
		}
		return nil, out, nil
	})
}

// registerWaitAny adds the agy_wait_any tool: concurrently watch multiple jobs
// in one bounded call and return as soon as the first one satisfies the wait
// condition, without overserializing or marking unrelated jobs collected.
func registerWaitAny(s *toolServer, mgr *manager.Manager) {
	addTool(s, &mcp.Tool{
		Name:        toolAgyWaitAny,
		Title:       "Wait for any agy job to complete",
		Annotations: annReadLocal,
		Description: "Block until the first job in job_ids reaches a terminal execution state (bounded by wait), without serializing behind slower sibling jobs. " +
			"Pass wait_for_cloud true to also wait for cloud receipt settlement before treating a job as ready. " +
			"Prefer agy_wait_any when fanning out parallel agy_run jobs so you can react to whichever finishes first; use agy_wait for a single job or agy_status for a non-blocking snapshot. " +
			"Validates all job_ids up front and fails fast on empty or unknown ids. When multiple jobs are ready simultaneously, selection rotates fairly across them, and only the single selected completed_job is marked collected (and only when include_result is true); unrelated ready jobs stay uncollected. " +
			"On wait cap overrun, note distinguishes jobs still running from jobs that finished execution with cloud sync still pending." + inlineWaitGuide,
	}, func(ctx context.Context, req *mcp.CallToolRequest, in waitAnyInput) (*mcp.CallToolResult, waitAnyOutput, error) {
		wait, err := parseWait(in.Wait)
		if err != nil {
			return nil, waitAnyOutput{}, err
		}

		token := req.Params.GetProgressToken()
		heartbeat := progressHeartbeat()
		started := time.Now()
		lastNotified := time.Time{}
		lastSig := ""

		onTick := func(summaries []manager.WaitAnySummary) {
			if token == nil {
				return
			}
			now := time.Now()
			runningCount, cloudPendingCount := 0, 0
			var sigParts []string
			for i := range summaries {
				sm := &summaries[i]
				if sm.State == manager.StateRunning {
					runningCount++
				} else {
					cloudPendingCount++
				}
				sigParts = append(sigParts, fmt.Sprintf("%s:%s:%s:%d:%s", sm.JobID, sm.State, sm.StepType, sm.StepIndex, sm.ToolName))
			}
			sig := strings.Join(sigParts, "|")
			heartbeatDue := lastNotified.IsZero() || now.Sub(lastNotified) >= heartbeat
			if sig == lastSig && !heartbeatDue {
				return
			}
			lastNotified = now
			lastSig = sig

			msg := fmt.Sprintf("waiting on %d job(s): %d running", len(summaries), runningCount)
			if cloudPendingCount > 0 {
				msg += fmt.Sprintf(", %d awaiting cloud sync", cloudPendingCount)
			}
			nctx, ncancel := context.WithTimeout(ctx, manager.WaitPollInterval)
			_ = req.Session.NotifyProgress(nctx, &mcp.ProgressNotificationParams{
				ProgressToken: token,
				Progress:      now.Sub(started).Seconds(),
				Message:       msg,
			})
			ncancel()
		}

		res, err := mgr.WaitAny(ctx, in.JobIDs, started.Add(wait), in.WaitForCloud, onTick)
		if err != nil {
			if cerr := ctx.Err(); cerr != nil && errors.Is(err, cerr) {
				return nil, waitAnyOutput{}, fmt.Errorf("wait_any cancelled; use agy_wait_any or agy_status to check jobs: %w", err)
			}
			return nil, waitAnyOutput{}, err
		}

		include := in.IncludeResult == nil || *in.IncludeResult
		return nil, waitAnyResponse(ctx, mgr, &res, include), nil
	})
}

func waitAnyResponse(ctx context.Context, mgr *manager.Manager, res *manager.WaitAnyResult, include bool) waitAnyOutput {
	out := waitAnyOutput{
		Completed:     res.Completed,
		ReadyJobIDs:   res.ReadyJobIDs,
		PendingJobIDs: res.PendingJobIDs,
		Jobs:          make([]waitAnyJobSummary, 0, len(res.Summaries)),
		Quota:         quotaFor(mgr),
	}
	if out.ReadyJobIDs == nil {
		out.ReadyJobIDs = []string{}
	}
	if out.PendingJobIDs == nil {
		out.PendingJobIDs = []string{}
	}

	if res.Completed {
		mgr.ObserveLocalBindingForResponse(ctx, &res.Selected)
		selectedID := res.Selected.JobID
		if include && res.Selected.State != manager.StateRunning {
			markCollected(mgr, selectedID)
		}
		stOut := toStatusOutput(res.Selected)
		if !include {
			stOut.Result, stOut.ResultIncluded = "", false
			if stOut.ResultAvailable {
				stOut.NextAction = nextActionGetResult
			}
		}
		stOut.Quota = out.Quota
		out.JobID = selectedID
		out.CompletedJob = &statusResponse{JobID: selectedID, statusOutput: stOut}
	}

	runningCount, cloudPendingCount := 0, 0
	for i := range res.Summaries {
		sm := &res.Summaries[i]
		if !sm.Ready {
			if sm.State == manager.StateRunning {
				runningCount++
			} else {
				cloudPendingCount++
			}
		}
		collected := sm.Collected
		if res.Completed && include && sm.JobID == res.Selected.JobID && res.Selected.State != manager.StateRunning {
			collected = true
		}
		out.Jobs = append(out.Jobs, waitAnyJobSummary{
			JobID:             sm.JobID,
			TaskLabel:         sm.TaskLabel,
			State:             sm.State,
			CloudSyncState:    sm.CloudSyncState,
			CloudSyncReason:   sm.CloudSyncReason,
			Elapsed:           sm.Elapsed.Round(time.Second).String(),
			ProgressUpdatedAt: formatQuotaTime(sm.ProgressUpdatedAt),
			StepIndex:         sm.StepIndex,
			StepType:          sm.StepType,
			ToolName:          sm.ToolName,
			ResultAvailable:   sm.ResultAvailable,
			Collected:         collected,
			Ready:             sm.Ready,
		})
	}

	if !res.Completed {
		switch {
		case runningCount > 0 && cloudPendingCount > 0:
			out.Note = fmt.Sprintf("wait cap reached; %d job(s) are still running and %d job(s) finished execution with cloud confirmation still pending (which may require an explicit Remote Control refresh). Call agy_wait_any with the remaining job_ids, or agy_wait / agy_status per job. Do not re-send prompts.", runningCount, cloudPendingCount)
		case cloudPendingCount > 0:
			out.Note = fmt.Sprintf("wait cap reached; all %d watched job(s) finished execution, but cloud confirmation is still pending and may require an explicit Remote Control refresh. Call agy_wait_any with wait_for_cloud false or agy_status to inspect execution results without waiting for cloud sync.", cloudPendingCount)
		default:
			out.Note = fmt.Sprintf("wait cap reached; this is not a failure, %d watched job(s) are still running. Call agy_wait_any with these job_ids to block until the next finishes, or agy_status per job. Do not re-send prompts.", runningCount)
		}
	}

	return out
}
