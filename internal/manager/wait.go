package manager

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/tphakala/agy-mcp/v2/internal/jobstore"
)

// WaitPollInterval is how often WaitTerminal re-reads job status and invokes
// onTick. Status reads a few small files, so this is cheap. It is exported so
// callers that bound per-tick work (mcptools' progress-notification send) share
// the one cadence rather than hard-coding a matching literal.
const WaitPollInterval = 250 * time.Millisecond

// MaxWaitAnyJobs caps how many distinct job IDs a single WaitAny call accepts
// so a caller cannot force unbounded per-tick disk scans.
const MaxWaitAnyJobs = 64

// WaitAnySummary is a lightweight snapshot of one watched job returned alongside
// WaitAnyResult. It omits Result text so unrelated terminal jobs are neither
// copied onto the wire nor marked collected.
type WaitAnySummary struct {
	JobID             string
	TaskLabel         string
	State             string
	CloudSyncState    string
	CloudSyncReason   string
	Elapsed           time.Duration
	ProgressUpdatedAt time.Time
	StepIndex         int
	StepType          string
	ToolName          string
	ResultAvailable   bool
	Collected         bool
	Ready             bool
}

// WaitAnyResult is the outcome of Manager.WaitAny.
type WaitAnyResult struct {
	Completed     bool
	Selected      Status
	ReadyJobIDs   []string
	PendingJobIDs []string
	Summaries     []WaitAnySummary
}

func isWaitReady(st Status, waitCloud bool) bool {
	return st.State != StateRunning && (!waitCloud || st.CloudSyncState == "" ||
		st.CloudSyncState == jobstore.CloudConfirmed || st.CloudSyncState == jobstore.CloudFailed)
}

// WaitTerminal polls the job until it reaches a terminal state, the deadline
// passes, or ctx is cancelled. It returns the latest observed Status and
// whether the job was terminal when the wait ended. The deadline is observed
// on poll ticks only, so a wait can overshoot it by up to one poll interval.
//
// onTick, if non-nil, is invoked once per poll from the calling goroutine
// while the job is still running; it must not block longer than the poll
// interval (it is for progress reporting, not work).
//
// A terminal status is returned as soon as it is observed. Earlier versions
// kept polling a done, id-less job to outlast agy's conversation-cache flush
// lag, because the id was inferred from that cache after the run. The
// supervisor now records the id from agy's init event long before the job ends,
// so a terminal job's id is already on disk and there is nothing left to wait
// for.
func (m *Manager) WaitTerminal(ctx context.Context, id string, deadline time.Time, onTick func(Status)) (Status, bool, error) {
	return m.waitJob(ctx, id, deadline, onTick, false)
}

// WaitCloudJob waits for execution and the cloud worker's final receipt. Jobs
// created before cloud integration complete on their execution state alone.
func (m *Manager) WaitCloudJob(ctx context.Context, id string, deadline time.Time, onTick func(Status)) (Status, bool, error) {
	return m.waitJob(ctx, id, deadline, onTick, true)
}

func (m *Manager) waitJob(ctx context.Context, id string, deadline time.Time, onTick func(Status), waitCloud bool) (Status, bool, error) {
	ticker := time.NewTicker(WaitPollInterval)
	defer ticker.Stop()
	for {
		st, err := m.Status(id)
		if err != nil {
			return Status{}, false, err
		}
		if isWaitReady(st, waitCloud) {
			return st, true, nil
		}
		if time.Now().After(deadline) {
			return st, false, nil
		}
		if onTick != nil {
			onTick(st)
		}
		select {
		case <-ctx.Done():
			return st, false, ctx.Err()
		case <-ticker.C:
		}
	}
}

// WaitAny polls all distinct ids concurrently in one non-overserializing loop
// until at least one job satisfies the wait condition (terminal execution, or
// terminal + settled cloud sync when waitCloud is true), the deadline passes,
// or ctx is cancelled.
//
// Every id is validated on every pass, so a missing or invalid id fails fast
// even when another job in ids is already terminal. When multiple jobs are
// ready in the same tick, selection rotates fairly across ready indices using
// an atomic per-Manager counter. WaitAny never marks any job collected.
func (m *Manager) WaitAny(ctx context.Context, ids []string, deadline time.Time, waitCloud bool, onTick func([]WaitAnySummary)) (WaitAnyResult, error) {
	if len(ids) == 0 {
		return WaitAnyResult{}, fmt.Errorf("invalid job_ids: must contain at least one job_id")
	}
	unique := make([]string, 0, len(ids))
	seen := make(map[string]struct{}, len(ids))
	for _, raw := range ids {
		if strings.TrimSpace(raw) == "" {
			return WaitAnyResult{}, fmt.Errorf("invalid job_id: empty")
		}
		if _, dup := seen[raw]; dup {
			continue
		}
		seen[raw] = struct{}{}
		unique = append(unique, raw)
	}
	if len(unique) > MaxWaitAnyJobs {
		return WaitAnyResult{}, fmt.Errorf("job_ids count %d exceeds maximum of %d", len(unique), MaxWaitAnyJobs)
	}

	ticker := time.NewTicker(WaitPollInterval)
	defer ticker.Stop()

	for {
		statuses := make([]Status, len(unique))
		summaries := make([]WaitAnySummary, len(unique))
		readyIdx := make([]int, 0, len(unique))
		readyIDs := make([]string, 0, len(unique))
		pendingIDs := make([]string, 0, len(unique))

		for i, id := range unique {
			st, err := m.Status(id)
			if err != nil {
				return WaitAnyResult{}, fmt.Errorf("job %s status read failed: %w", id, err)
			}
			statuses[i] = st
			ready := isWaitReady(st, waitCloud)
			summaries[i] = WaitAnySummary{
				JobID:             id,
				TaskLabel:         st.TaskLabel,
				State:             st.State,
				CloudSyncState:    st.CloudSyncState,
				CloudSyncReason:   st.CloudSyncReason,
				Elapsed:           st.Elapsed,
				ProgressUpdatedAt: st.ProgressUpdatedAt,
				StepIndex:         st.StepIndex,
				StepType:          st.StepType,
				ToolName:          st.ToolName,
				ResultAvailable:   st.Result != "",
				Collected:         m.Collected(id),
				Ready:             ready,
			}
			if ready {
				readyIdx = append(readyIdx, i)
				readyIDs = append(readyIDs, id)
			} else {
				pendingIDs = append(pendingIDs, id)
			}
		}

		if len(readyIdx) > 0 {
			pick := readyIdx[int(m.waitAnyTurn.Add(1)-1)%len(readyIdx)]
			return WaitAnyResult{
				Completed:     true,
				Selected:      statuses[pick],
				ReadyJobIDs:   readyIDs,
				PendingJobIDs: pendingIDs,
				Summaries:     summaries,
			}, nil
		}

		if time.Now().After(deadline) {
			return WaitAnyResult{
				Completed:     false,
				ReadyJobIDs:   readyIDs,
				PendingJobIDs: pendingIDs,
				Summaries:     summaries,
			}, nil
		}

		if onTick != nil {
			onTick(summaries)
		}

		select {
		case <-ctx.Done():
			return WaitAnyResult{
				Completed:     false,
				ReadyJobIDs:   readyIDs,
				PendingJobIDs: pendingIDs,
				Summaries:     summaries,
			}, ctx.Err()
		case <-ticker.C:
		}
	}
}
