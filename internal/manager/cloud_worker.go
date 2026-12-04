package manager

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/tphakala/agy-mcp/v2/internal/jobstore"
)

const (
	cloudPollInterval        = 2 * time.Second
	cloudDriftCheckCooldown  = 30 * time.Second
	cloudDriftRepairCooldown = 60 * time.Second
)

// RunCloudSyncWorker reconciles the shared job store independently of MCP
// connections. The profile lease allows one worker even if another job store
// is accidentally pointed at the same AGY profile.
func (m *Manager) RunCloudSyncWorker(ctx context.Context) error {
	if err := jobstore.MkdirAllDurable(m.cfg.StateDir, 0o700); err != nil {
		return err
	}
	identity, err := m.identifyCloudWorker(ctx)
	if err != nil {
		return err
	}
	if err := jobstore.MkdirAllDurable(m.cloudDir(), 0o700); err != nil {
		return err
	}
	lease, err := m.tryCloudLock(cloudWorkerName)
	if err != nil {
		return err
	}
	if lease == nil {
		return fmt.Errorf("another cloud sync worker owns this AGY profile")
	}
	defer func() { _ = lease.Close() }()
	check, cancel := context.WithTimeout(ctx, 5*time.Second)
	state, err := remoteControlCommand(check, "show", "-p", "LoadState", "--value", remoteControlService).Output()
	cancel()
	if err != nil || strings.TrimSpace(string(state)) != "loaded" {
		return fmt.Errorf("cloud sync requires the loaded %s user unit", remoteControlService)
	}
	store, err := readCloudJSON[string](filepath.Join(m.cloudDir(), cloudStoreFile))
	if errors.Is(err, os.ErrNotExist) {
		err = m.writeCloudJSON(cloudStoreFile, identity.Store)
	} else if err == nil && store != identity.Store {
		return fmt.Errorf("AGY profile is already associated with job store %s", store)
	}
	if err != nil {
		return err
	}
	if err := m.writeCloudJSON(cloudWorkerFile, identity); err != nil {
		return err
	}
	defer func() { _ = os.Remove(filepath.Join(m.cloudDir(), cloudWorkerFile)) }()
	agyVersion := identity.AGYVersion
	if agyVersion == "" {
		agyVersion = cloudAGYVersion
	}
	log.Printf("cloud sync worker ready for %s on AGY %s", identity.Store, agyVersion)

	ticker := time.NewTicker(cloudPollInterval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		if err := identity.checkAGY(identity.AGYPath); err != nil {
			return err
		}
		gate, err := m.tryCloudLock(cloudGateName)
		if err != nil {
			return err
		}
		if gate != nil {
			err := m.cloudRound(ctx)
			_ = gate.Close()
			if err != nil && ctx.Err() == nil {
				log.Printf("cloud sync worker: %v", err)
			}
		}
		select {
		case <-ctx.Done():
		case <-ticker.C:
		}
	}
	return nil
}

func (m *Manager) startCloudDaemon(ctx context.Context) error {
	if m.cloudStartDaemon != nil {
		return m.cloudStartDaemon(ctx)
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	return remoteControlCommand(ctx, "start", remoteControlService).Run()
}

func (m *Manager) cloudRound(ctx context.Context) error {
	journal, err := m.cloudJournal()
	if err != nil {
		return err
	}
	if journal.NeedsStart {
		if err := m.startCloudDaemon(ctx); err != nil {
			return fmt.Errorf("recover Remote Control after incomplete maintenance: %w", err)
		}
		log.Print("cloud sync recovered Remote Control after incomplete maintenance")
		return m.writeCloudJSON(cloudJournalFile, cloudMaintenance{LastRestart: m.now().UTC()})
	}

	jobs, _, err := m.cloudJobs()
	if err != nil || len(jobs) == 0 {
		return err
	}
	_, err = m.reconcileCloudJobs(ctx, jobs, false)
	return err
}

func (m *Manager) readCloudSnapshots() (cli, daemon map[string]daemonConversation, err error) {
	snapshotDir := filepath.Dir(m.conversationsDBPath)
	cli, cliErr := readConversationSummaries(filepath.Join(snapshotDir, cliSummariesFile))
	daemon, daemonErr := readDaemonConversations(m.conversationsDBPath)
	return cli, daemon, errors.Join(summaryReadError(cliErr), summaryReadError(daemonErr))
}

// The background worker stages local metadata and confirms observations. With
// an explicit refresh, process retries once and require readable snapshots
// before preparing to stop the daemon.
func (m *Manager) reconcileCloudJobs(ctx context.Context, jobs []cloudJob, explicit bool) ([]cloudJob, error) {
	cli, daemon, snapshotErr := m.readCloudSnapshots()
	if explicit && snapshotErr != nil {
		return nil, fmt.Errorf("read Remote Control summary snapshots: %w", snapshotErr)
	}

	// Pick the newest staged job per conversation so drift repair uses the latest
	// revision/title rather than whichever job ID appears first in directory order.
	newestStaged := make(map[string]string)
	for i := range jobs {
		job := &jobs[i]
		if !job.staged() {
			continue
		}
		cid := job.receipt.ConversationID
		prevID, exists := newestStaged[cid]
		if !exists || stagedJobNewer(job, findCloudJobByID(jobs, prevID)) {
			newestStaged[cid] = job.meta.ID
		}
	}

	batch := make([]cloudJob, 0, len(jobs))
	for i := range jobs {
		job := &jobs[i]
		if !job.staged() {
			if !explicit && job.receipt.RetryAt.After(m.now()) {
				continue
			}
			stage, cancel := context.WithTimeout(ctx, 5*time.Second)
			ready, err := m.stageCloudJob(stage, job, cli, daemon)
			cancel()
			if err != nil {
				return nil, err
			}
			if !ready {
				continue
			}
		}
		id, target := job.receipt.ConversationID, job.target()
		if snapshotErr == nil && cloudSnapshotsMatch(id, target, cli, daemon) {
			if err := m.confirmCloudJob(job); err != nil {
				return nil, err
			}
			continue
		}
		if snapshotErr == nil && job.staged() && newestStaged[id] == job.meta.ID &&
			!snapshotBlocksStagedBinding(cli[id], target, true) && !snapshotBlocksStagedBinding(daemon[id], target, true) {
			m.verifyAndRepairStagedDrift(ctx, job, explicit)
		}
		if job.receipt.State != jobstore.CloudPending || job.receipt.Reason != cloudManualRefresh {
			if err := job.write(jobstore.CloudPending, cloudManualRefresh, m.now()); err != nil {
				return nil, err
			}
		}
		batch = append(batch, *job)
	}
	m.pruneExpiredDriftCooldown()
	return batch, nil
}

func findCloudJobByID(jobs []cloudJob, id string) *cloudJob {
	for i := range jobs {
		if jobs[i].meta.ID == id {
			return &jobs[i]
		}
	}
	return nil
}

func stagedJobNewer(a, b *cloudJob) bool {
	if b == nil {
		return true
	}
	if a.receipt.Revision.Steps != b.receipt.Revision.Steps {
		return a.receipt.Revision.Steps > b.receipt.Revision.Steps
	}
	if !a.meta.StartedAt.Equal(b.meta.StartedAt) {
		return a.meta.StartedAt.After(b.meta.StartedAt)
	}
	return a.meta.ID > b.meta.ID
}

func (m *Manager) pruneExpiredDriftCooldown() {
	now := m.now()
	m.cloudDriftMu.Lock()
	for cid, until := range m.cloudDriftCooldown {
		if !now.Before(until) {
			delete(m.cloudDriftCooldown, cid)
		}
	}
	m.cloudDriftMu.Unlock()
}

func summaryReadError(err error) error {
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// verifyAndRepairStagedDrift performs a rate-limited, read-only check of
// conversation_summaries.db for an already-staged idle job and narrowly repairs
// clear summary reverts (project_id='default-cli-project'/empty or empty title)
// for the same persisted revision. Repair leaves annotation files and receipts
// intact and does not restart the daemon.
func (m *Manager) verifyAndRepairStagedDrift(ctx context.Context, job *cloudJob, explicit bool) {
	cid := job.receipt.ConversationID
	if !adoptionConversationID.MatchString(cid) || m.conversationsDBPath == "" {
		return
	}
	now := m.now()
	m.cloudDriftMu.Lock()
	if !explicit {
		if until, ok := m.cloudDriftCooldown[cid]; ok && now.Before(until) {
			m.cloudDriftMu.Unlock()
			return
		}
	}
	if m.cloudDriftCooldown == nil {
		m.cloudDriftCooldown = make(map[string]time.Time)
	}
	m.cloudDriftCooldown[cid] = now.Add(cloudDriftCheckCooldown)
	m.cloudDriftMu.Unlock()

	live, err := m.conversationLive(cid)
	if err != nil || live {
		return
	}
	currentProject, currentTitle, active, ok := m.readSummaryBinding(ctx, cid)
	if !ok || active {
		return
	}

	targetProject := job.meta.Cloud.ProjectID
	targetTitle := job.receipt.Title
	// Never overwrite a conversation the user intentionally moved to another project.
	if !repairableProjectBinding(currentProject, targetProject) {
		return
	}
	needsProjectRepair := (currentProject == defaultCLIProjectID || currentProject == "") &&
		targetProject != "" && targetProject != defaultCLIProjectID
	needsTitleRepair := currentTitle == "" && targetTitle != ""
	if !needsProjectRepair && !needsTitleRepair {
		return
	}

	m.cloudDriftMu.Lock()
	m.cloudDriftCooldown[cid] = m.now().Add(cloudDriftRepairCooldown)
	m.cloudDriftMu.Unlock()

	var repairTitle string
	if needsTitleRepair {
		repairTitle = targetTitle
	}
	repairCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	expected := stagedAdoptionGuard{
		summary:  adoptionBinding{project: currentProject, title: currentTitle},
		revision: job.receipt.Revision,
	}
	if _, err := m.persistAdoption(repairCtx, m.conversationsDBPath, AdoptConversationInput{
		ConversationID: cid,
		Project:        targetProject,
		Title:          repairTitle,
	}, &expected); err != nil {
		if !errors.Is(err, errConversationActive) && !errors.Is(err, errAdoptionBindingChanged) {
			log.Printf("cloud sync staged drift repair skipped for conversation %s: %v", cid, err)
		}
		return
	}
	log.Printf("cloud sync repaired staged summary drift for conversation %s (project=%s)", cid, targetProject)
}

func (m *Manager) readSummaryBinding(ctx context.Context, cid string) (projectID, title string, active, ok bool) {
	if err := checkAdoptionDB(m.conversationsDBPath); err != nil {
		return "", "", false, false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	readCtx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	db, err := sql.Open("sqlite", conversationDBURI(m.conversationsDBPath, "ro")+"&_pragma=busy_timeout%2850%29")
	if err != nil {
		return "", "", false, false
	}
	defer func() { _ = db.Close() }()
	err = db.QueryRowContext(readCtx, `SELECT COALESCE(project_id, ''), COALESCE(title, ''),
		COALESCE(not_fully_idle != 0 OR status IN ('CASCADE_RUN_STATUS_RUNNING', 'RUNNING'), 0)
		FROM conversation_summaries WHERE conversation_id = ?`, cid).Scan(&projectID, &title, &active)
	if err != nil {
		return "", "", false, false
	}
	return projectID, title, active, true
}

func cloudSnapshotsMatch(id string, target daemonConversation, cli, daemon map[string]daemonConversation) bool {
	cached, exists := cli[id]
	return cloudMatches(daemon[id], target) && (!exists || cloudMatches(cached, target))
}

// A snapshot can carry an edit without additional steps. Periodic repair is
// limited to its staged revision. Explicit refresh can use a newer snapshot
// with a compatible binding. Old snapshots are normal sync lag.
func snapshotBlocksStagedBinding(snapshot, target daemonConversation, requireSameRevision bool) bool {
	current, staged := snapshot.revision, target.revision
	if current.steps < staged.steps ||
		(current.steps == staged.steps && !current.modified.IsZero() && current.modified.Before(staged.modified)) {
		return false
	}
	if requireSameRevision && (current.steps > staged.steps || current.modified.After(staged.modified)) {
		return true
	}
	return !repairableProjectBinding(snapshot.project, target.project) ||
		snapshot.title != "" && snapshot.title != target.title
}

func (m *Manager) confirmCloudJob(job *cloudJob) error {
	if err := job.write(jobstore.CloudConfirmed, "", m.now()); err != nil {
		return err
	}
	m.cloudDriftMu.Lock()
	delete(m.cloudDriftCooldown, job.receipt.ConversationID)
	m.cloudDriftMu.Unlock()
	log.Printf("cloud sync confirmed job %s conversation %s steps=%d", job.meta.ID,
		job.receipt.ConversationID, job.receipt.Revision.Steps)
	return nil
}

// cloudRefreshTargets pins the newest locally persisted revision per ID. A
// later turn may change the title and cover several jobs in the same refresh.
func (m *Manager) cloudRefreshTargets(ctx context.Context, batch []cloudJob) (map[string]daemonConversation, error) {
	targets := make(map[string]daemonConversation)
	for i := range batch {
		job := &batch[i]
		id, target := job.receipt.ConversationID, job.target()
		prior, ok := targets[id]
		if ok && prior.project != target.project {
			return nil, fmt.Errorf("pending jobs disagree about the cloud project for conversation %s", id)
		}
		if !ok || target.revision.steps > prior.revision.steps ||
			(target.revision.steps == prior.revision.steps && !target.revision.modified.Before(prior.revision.modified)) {
			targets[id] = target
		}
	}
	cli, daemon, err := m.readCloudSnapshots()
	if err != nil {
		return nil, err
	}
	for id, target := range targets {
		pinned := jobstore.CloudRevision{Modified: target.revision.modified, Steps: target.revision.steps}
		local, err := m.cloudLocalConversation(ctx, id, cli[id], daemon[id], pinned)
		if err != nil {
			return nil, fmt.Errorf("inspect latest local revision of %s: %w", id, err)
		}
		if err := m.checkCloudProjectMove(local, target.project); err != nil {
			return nil, err
		}
		// When the local title is missing, its newer timestamp cannot
		// establish freshness for a title still supplied by the receipt.
		if local.title == "" &&
			(snapshotBlocksStagedBinding(cli[id], target, false) || snapshotBlocksStagedBinding(daemon[id], target, false)) {
			return nil, fmt.Errorf("cannot refresh conversation %s: Remote Control snapshots disagree with latest local metadata", id)
		}
		if local.title != "" && (local.revision.Steps > pinned.Steps || local.revision.Modified.After(pinned.Modified)) {
			target.title = local.title
		}
		target.revision = conversationRevision{modified: local.revision.Modified, steps: local.revision.Steps}
		targets[id] = target
	}
	return targets, nil
}

func (m *Manager) prepareCloudBatch(ctx context.Context, targets map[string]daemonConversation) error {
	if len(targets) == 0 {
		return nil
	}
	for id, target := range targets {
		if _, err := m.persistAdoption(ctx, m.conversationsDBPath,
			AdoptConversationInput{ConversationID: id, Project: target.project, Title: target.title}, nil); err != nil {
			return err
		}
	}
	// The daemon and all MCP-launched AGY writers are stopped. Preserve all
	// unrelated entries and keep the summary file identity checks.
	for _, file := range []string{cliSummariesFile, daemonSummariesFile} {
		if _, err := invalidateSummaryEntries(filepath.Join(filepath.Dir(m.conversationsDBPath), file),
			func(id string, summary daemonConversation) (bool, bool) {
				target, selected := targets[id]
				return selected, selected && !cloudMatches(summary, target)
			}); err != nil {
			return err
		}
	}
	return nil
}

func (m *Manager) verifyCloudBatch(ctx context.Context, batch []cloudJob, targets map[string]daemonConversation) (confirmed int, err error) {
	if len(batch) == 0 {
		return 0, nil
	}
	wait, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for len(batch) != 0 {
		cli, daemon, snapshotErr := m.readCloudSnapshots()
		if snapshotErr == nil {
			pending := batch[:0]
			for i := range batch {
				job := &batch[i]
				id := job.receipt.ConversationID
				if cloudSnapshotsMatch(id, targets[id], cli, daemon) &&
					cloudMatches(daemon[id], daemonConversation{project: job.target().project, title: targets[id].title, revision: job.target().revision}) {
					if err := m.confirmCloudJob(job); err != nil {
						return confirmed, err
					}
					confirmed++
				} else {
					pending = append(pending, *job)
				}
			}
			batch = pending
		}
		if len(batch) == 0 {
			return confirmed, nil
		}
		select {
		case <-wait.Done():
			return confirmed, ctx.Err()
		case <-ticker.C:
		}
	}
	return confirmed, nil
}

// GuardCloudWatchdog runs the existing host watchdog only while the profile
// is idle. The lock also prevents it from starting the daemon during refresh.
func (m *Manager) GuardCloudWatchdog(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("watchdog command is required")
	}
	gate, err := m.tryCloudLock(cloudGateName)
	if err != nil {
		return err
	}
	if gate == nil {
		return nil
	}
	defer func() { _ = gate.Close() }()
	journal, err := m.cloudJournal()
	if err != nil || journal.NeedsStart {
		return err
	}
	_, active, err := m.cloudJobs()
	if err != nil || active {
		return err
	}
	activeConversations, err := countActiveConversations(ctx, m.conversationsDBPath)
	if err != nil || activeConversations != 0 {
		return err
	}
	return probeCmd(ctx, args[0], args[1:]...).Run()
}
