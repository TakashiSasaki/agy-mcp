package manager

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tphakala/agy-mcp/v2/internal/jobstore"
	"github.com/tphakala/agy-mcp/v2/internal/protohelper"
)

var adoptionConversationID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

var errConversationActive = errors.New("conversation is busy. Wait for it to become idle before adopting")
var errAdoptionBindingChanged = errors.New("conversation metadata changed or conflicts with staged repair")

// AdoptConversation persists the project and title for the same conversation
// ID, then separately observes the Remote Control daemon's summary.
func (m *Manager) AdoptConversation(ctx context.Context, in AdoptConversationInput) (*AdoptConversationResult, error) {
	in.ConversationID = strings.TrimSpace(in.ConversationID)
	if in.ConversationID == "" {
		return nil, errors.New("conversation_id is required")
	}
	if !adoptionConversationID.MatchString(in.ConversationID) {
		return nil, errors.New("conversation_id must be a valid conversation identifier")
	}
	release, managed, err := m.cloudManualGate()
	if err != nil {
		return nil, err
	}
	defer release()
	if managed {
		pending, err := m.cloudConversationPending(in.ConversationID)
		if err != nil {
			return nil, err
		}
		if pending {
			return nil, errors.New("conversation has a job awaiting cloud sync. Use agy_restart_sync_daemon to refresh pending jobs")
		}
	}
	if m.xlock != nil {
		key := keyFor(StartRequest{ConversationID: in.ConversationID})
		locked, err := m.xlock.tryLock(key)
		if err != nil {
			return nil, fmt.Errorf("lock conversation for adoption: %w", err)
		}
		if !locked {
			return nil, errors.New("conversation is busy. Wait for the active operation before adopting")
		}
		defer m.xlock.unlock(key)
	}
	if m.store != nil {
		live, err := m.conversationLive(in.ConversationID)
		if err != nil {
			return nil, err
		}
		if live {
			return nil, errors.New("conversation is busy. Wait for the active job before adopting")
		}
	}

	dbPath := m.conversationsDBPath
	if dbPath == "" {
		dbPath = defaultConversationsDBPath()
	}
	res, err := m.persistAdoption(ctx, dbPath, in, nil)
	if err != nil {
		return nil, err
	}
	m.refreshAdoption(ctx, dbPath, in, res, managed)
	return res, nil
}

type adoptionBinding struct {
	project string
	title   string
}

type stagedAdoptionGuard struct {
	summary  adoptionBinding
	revision jobstore.CloudRevision
}

type adoptionRecord struct {
	adoptionBinding
	preview  string
	raw      []byte
	active   bool
	revision conversationRevision
}

func (m *Manager) persistAdoption(ctx context.Context, dbPath string, in AdoptConversationInput, guard *stagedAdoptionGuard) (*AdoptConversationResult, error) {
	if err := checkAdoptionDB(dbPath); err != nil {
		return nil, fmt.Errorf("open conversation summary: %w", err)
	}
	db, err := sql.Open("sqlite", conversationDBURI(dbPath, "rw")+"&_txlock=immediate&_pragma=busy_timeout%282000%29")
	if err != nil {
		return nil, fmt.Errorf("open conversation summary: %w", err)
	}
	defer func() { _ = db.Close() }()
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin conversation adoption: %w", err)
	}
	defer func() { _ = conn.Close() }()
	trajectoryPath := filepath.Join(filepath.Dir(dbPath), "conversations", in.ConversationID+".db")
	if guard != nil {
		// Attach first so BEGIN IMMEDIATE reserves writes on both databases
		// before repair checks either binding or the trajectory revision.
		if err := attachAdoptionTrajectory(ctx, conn.ExecContext, trajectoryPath); err != nil {
			return nil, fmt.Errorf("open conversation trajectory: %w", err)
		}
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin conversation adoption: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	record, err := readAdoptionRecord(ctx, tx, in.ConversationID)
	if err != nil {
		return nil, err
	}
	if record.active {
		return nil, errConversationActive
	}
	// AGY can update the summary between the worker's read and this transaction.
	if guard != nil && record.adoptionBinding != guard.summary {
		return nil, errAdoptionBindingChanged
	}
	project, err := m.resolveProjectTarget(in.Project, record.project)
	if err != nil {
		return nil, err
	}
	if guard != nil && project.ID != in.Project {
		return nil, errAdoptionBindingChanged
	}
	title := adoptionTitle(in.Title, record.title, record.preview, in.ConversationID)
	annotationPath := filepath.Join(filepath.Dir(dbPath), "annotations", in.ConversationID+".pbtxt")
	if guard == nil {
		if err := attachAdoptionTrajectory(ctx, tx.ExecContext, trajectoryPath); err != nil {
			return nil, fmt.Errorf("update conversation trajectory: %w", err)
		}
	} else if err := checkStagedAdoption(ctx, tx, &record, guard, annotationPath, project.ID, title); err != nil {
		return nil, fmt.Errorf("verify staged repair: %w", err)
	}
	trajectoryUpdated, err := updateAdoptionTrajectory(ctx, tx, project.ID, guard != nil)
	if err != nil {
		return nil, fmt.Errorf("update conversation trajectory: %w", err)
	}
	summaryUpdated, err := updateAdoptionSummary(ctx, tx, record, in.ConversationID, project.ID, title)
	if err != nil {
		return nil, fmt.Errorf("update conversation summary: %w", err)
	}
	var restoreAnnotation func() error
	if guard == nil {
		restoreAnnotation, err = writeAdoptionAnnotation(annotationPath, title)
		if err != nil {
			return nil, fmt.Errorf("update conversation annotation: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		if restoreAnnotation != nil {
			err = errors.Join(err, restoreAnnotation())
		}
		return nil, fmt.Errorf("commit conversation adoption: %w", err)
	}
	annotationUpdated := restoreAnnotation != nil
	return &AdoptConversationResult{
		Success:               true,
		AlreadyConverted:      !summaryUpdated && !trajectoryUpdated && !annotationUpdated,
		ConversationID:        in.ConversationID,
		ProjectID:             project.ID,
		ProjectName:           project.Name,
		Title:                 title,
		MetadataUpdated:       summaryUpdated,
		TrajectoryBlobUpdated: trajectoryUpdated,
		AnnotationsUpdated:    annotationUpdated,
		revision:              record.revision,
	}, nil
}

func checkAdoptionDB(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("database path %q must be a regular file", path)
	}
	return nil
}

func conversationDBURI(path, mode string) string {
	u := url.URL{Path: filepath.ToSlash(path)}
	return "file:" + u.EscapedPath() + "?mode=" + mode
}

func readAdoptionRecord(ctx context.Context, tx *sql.Tx, id string) (adoptionRecord, error) {
	var record adoptionRecord
	var hasRawSummary bool
	err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM pragma_table_info('conversation_summaries') WHERE name = 'raw_summary')").Scan(&hasRawSummary)
	if err != nil {
		return record, fmt.Errorf("inspect conversation summary schema: %w", err)
	}
	rawColumn := "NULL"
	if hasRawSummary {
		rawColumn = "raw_summary"
	}
	query := `SELECT COALESCE(project_id, ''), COALESCE(title, ''), COALESCE(preview, ''),
		COALESCE(not_fully_idle != 0 OR status IN ('CASCADE_RUN_STATUS_RUNNING', 'RUNNING'), 0),
		step_count, last_modified_time, ` + rawColumn +
		" FROM conversation_summaries WHERE conversation_id = ?"
	var modified sql.NullString
	err = tx.QueryRowContext(ctx, query, id).Scan(
		&record.project, &record.title, &record.preview, &record.active, &record.revision.steps, &modified, &record.raw)
	if errors.Is(err, sql.ErrNoRows) {
		return record, fmt.Errorf("conversation %q not found", id)
	}
	if err != nil {
		return record, fmt.Errorf("read conversation summary: %w", err)
	}
	record.revision.modified, _ = parseSQLiteTimestamp(modified.String)
	return record, nil
}

func attachAdoptionTrajectory(ctx context.Context, exec func(context.Context, string, ...any) (sql.Result, error), path string) error {
	if err := checkAdoptionDB(path); err != nil {
		return err
	}
	_, err := exec(ctx, "ATTACH DATABASE ? AS adopted_trajectory", conversationDBURI(path, "rw"))
	return err
}

func updateAdoptionTrajectory(ctx context.Context, tx *sql.Tx, project string, guarded bool) (bool, error) {
	var original []byte
	err := tx.QueryRowContext(ctx, "SELECT data FROM adopted_trajectory.trajectory_metadata_blob WHERE id = 'main'").Scan(&original)
	if err != nil {
		return false, err
	}
	if guarded {
		if err := checkStagedProject(original, project); err != nil {
			return false, err
		}
	}
	updated, err := protohelper.SetFieldBytes(original, trajectoryProjectField, []byte(project))
	if err != nil || bytes.Equal(updated, original) {
		return false, err
	}
	return oneAdoptionRow(tx.ExecContext(ctx, "UPDATE adopted_trajectory.trajectory_metadata_blob SET data = ? WHERE id = 'main'", updated))
}

func checkStagedAdoption(ctx context.Context, tx *sql.Tx, record *adoptionRecord, guard *stagedAdoptionGuard, annotationPath, project, title string) error {
	var steps int
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM adopted_trajectory.steps").Scan(&steps); err != nil {
		return err
	}
	pinned := guard.revision
	if steps != pinned.Steps || record.revision.steps > pinned.Steps ||
		(record.revision.steps == pinned.Steps && (record.revision.modified.IsZero() || record.revision.modified.After(pinned.Modified))) {
		return errAdoptionBindingChanged
	}
	fields, err := protohelper.ParseFields(record.raw)
	if err != nil {
		return err
	}
	for _, field := range fields {
		switch field.FieldNum {
		case summaryTrajectoryField:
			if err := checkStagedProject(field.LengthBytes, project); err != nil {
				return err
			}
		case summaryAnnotationsField:
			if err := checkStagedProtoValue(field.LengthBytes, annotationTitleField, func(current string) bool {
				return current == "" || current == title
			}); err != nil {
				return err
			}
		default:
			continue
		}
		if field.WireType != 2 {
			return errAdoptionBindingChanged
		}
	}
	return checkStagedAnnotationTitle(annotationPath, title)
}

func repairableProjectBinding(current, target string) bool {
	return current == "" || current == defaultCLIProjectID || current == target
}

func checkStagedProject(data []byte, target string) error {
	return checkStagedProtoValue(data, trajectoryProjectField, func(current string) bool {
		return repairableProjectBinding(current, target)
	})
}

func checkStagedProtoValue(data []byte, fieldNum int, repairable func(string) bool) error {
	fields, err := protohelper.ParseFields(data)
	if err != nil {
		return err
	}
	for _, field := range fields {
		if field.FieldNum == fieldNum && (field.WireType != 2 || !repairable(string(field.LengthBytes))) {
			return errAdoptionBindingChanged
		}
	}
	return nil
}

func updateAdoptionSummary(ctx context.Context, tx *sql.Tx, record adoptionRecord, id, project, title string) (bool, error) {
	if len(record.raw) != 0 {
		updated, err := protohelper.SetSubFieldBytes(record.raw, summaryAnnotationsField, annotationTitleField, []byte(title))
		if err != nil {
			return false, err
		}
		updated, err = protohelper.SetSubFieldBytes(updated, summaryTrajectoryField, trajectoryProjectField, []byte(project))
		if err != nil {
			return false, err
		}
		if !bytes.Equal(updated, record.raw) {
			return oneAdoptionRow(tx.ExecContext(ctx, "UPDATE conversation_summaries SET project_id = ?, title = ?, raw_summary = ? WHERE conversation_id = ?",
				project, title, updated, id))
		}
	}
	if record.project == project && record.title == title {
		return false, nil
	}
	// AGY derives workspace URIs from the original trajectory. Its startup
	// reconciliation restored them after a summary-only append on agy 1.5.3.
	return oneAdoptionRow(tx.ExecContext(ctx, "UPDATE conversation_summaries SET project_id = ?, title = ? WHERE conversation_id = ?", project, title, id))
}

func oneAdoptionRow(result sql.Result, err error) (bool, error) {
	if err != nil {
		return false, err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	if count != 1 {
		return false, fmt.Errorf("expected to update one conversation row, updated %d", count)
	}
	return true, nil
}

// The annotations observed on agy 1.5.3 contain scalar fields and quoted
// strings. Consume unrelated strings and comments as tokens so a title-like
// string in a tag or comment stays intact.
var annotationTokens = regexp.MustCompile(`(?:^|[[:space:],;])title\s*:\s*("(?:[^"\\]|\\.)*"|'(?:[^'\\]|\\.)*')|"(?:[^"\\]|\\.)*"|'(?:[^'\\]|\\.)*'|#[^\r\n]*`)

func writeAdoptionAnnotation(path, title string) (restore func() error, err error) {
	original, err := readAdoptionAnnotation(path)
	existed := err == nil
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	updated, err := annotationWithTitle(string(original), title)
	if err != nil || updated == string(original) {
		return nil, err
	}
	dir, name := filepath.Dir(path), filepath.Base(path)
	if err := jobstore.MkdirAllDurable(dir, 0o700); err != nil {
		return nil, err
	}
	if err := jobstore.WritePrivateFileAtomic(dir, name, []byte(updated)); err != nil {
		return nil, err
	}
	return func() error {
		current, err := readAdoptionAnnotation(path)
		if err != nil {
			return fmt.Errorf("read annotation for rollback: %w", err)
		}
		if string(current) != updated {
			return errors.New("annotation changed before rollback. Check its title before retrying adoption")
		}
		if !existed {
			return os.Remove(path)
		}
		return jobstore.WritePrivateFileAtomic(dir, name, original)
	}, nil
}

func readAdoptionAnnotation(path string) ([]byte, error) {
	const maxAnnotationBytes = 1 << 20
	file, _, err := jobstore.OpenRegularFile(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(io.LimitReader(file, maxAnnotationBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxAnnotationBytes {
		return nil, errors.New("annotation file exceeds size limit")
	}
	return data, nil
}

func annotationTitleSpan(content string) (start, end int, err error) {
	for _, match := range annotationTokens.FindAllStringSubmatchIndex(content, -1) {
		if match[2] < 0 {
			continue
		}
		if end != 0 {
			return 0, 0, errors.New("annotation contains multiple titles")
		}
		start, end = match[2], match[3]
	}
	return start, end, nil
}

func checkStagedAnnotationTitle(path, title string) error {
	data, err := readAdoptionAnnotation(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	start, end, err := annotationTitleSpan(string(data))
	if err != nil {
		return err
	}
	if end == 0 {
		return nil
	}
	current, err := strconv.Unquote(string(data[start:end]))
	if err != nil || current != "" && current != title {
		return errAdoptionBindingChanged
	}
	return nil
}

func annotationWithTitle(content, title string) (string, error) {
	start, end, err := annotationTitleSpan(content)
	if err != nil {
		return "", err
	}
	quoted := strconv.Quote(title)
	if end == 0 {
		return "title:" + quoted + "\n" + content, nil
	}
	if current, err := strconv.Unquote(content[start:end]); err == nil && current == title {
		return content, nil
	}
	return content[:start] + quoted + content[end:], nil
}

func adoptionTitle(requested, current, preview, id string) string {
	if title := strings.TrimSpace(requested); title != "" {
		return title
	}
	if strings.TrimSpace(current) != "" {
		return current
	}
	preview = strings.TrimSpace(strings.NewReplacer("\n", " ", "\r", "").Replace(preview))
	if preview == "" {
		return "Adopted Conversation " + id[:min(len(id), 8)]
	}
	runes := []rune(preview)
	if len(runes) > 60 {
		return string(runes[:60]) + "..."
	}
	return preview
}

func (m *Manager) resolveProjectTarget(query, current string) (*ProjectInfo, error) {
	dir := m.projectsDir
	if dir == "" {
		dir = defaultProjectsConfigDir()
	}
	projects, _, _ := discoverRegisteredProjects(dir)
	query = strings.TrimSpace(query)
	if query == "" {
		for _, project := range projects {
			if project.IsCloudSynced && project.ID == current {
				return project, nil
			}
		}
		return nil, errors.New("project is required for a conversation outside a registered cloud project")
	}
	var best *ProjectInfo
	bestRank := 0
	matches := make([]*ProjectInfo, 0, 2)
	seenMatch := make(map[string]bool)
	for _, project := range projects {
		if !project.IsCloudSynced {
			continue
		}
		var rank int
		switch {
		case strings.EqualFold(project.ID, query):
			rank = 3
		case strings.EqualFold(project.Name, query):
			rank = 2
		case filepath.Clean(query) == project.Root:
			rank = 1
		default:
			continue
		}
		switch {
		case rank > bestRank:
			best, bestRank = project, rank
			matches = append(matches[:0], project)
			clear(seenMatch)
			seenMatch[project.ID] = true
		case rank == bestRank && !seenMatch[project.ID]:
			seenMatch[project.ID] = true
			matches = append(matches, project)
		}
	}
	if len(matches) > 1 {
		stats, _ := m.GetProjectConversationStats()
		candidates := make([]ProjectInfo, 0, len(matches))
		for _, proj := range matches {
			c := *proj
			if s, ok := stats[c.ID]; ok {
				c.ConversationCount = s.Count
				c.LastActiveTime = s.LastActive
			}
			candidates = append(candidates, c)
		}
		slices.SortFunc(candidates, func(a, b ProjectInfo) int {
			if a.ConversationCount != b.ConversationCount {
				if a.ConversationCount > b.ConversationCount {
					return -1
				}
				return 1
			}
			if cmp := CompareProjectLastActiveDesc(a.LastActiveTime, b.LastActiveTime); cmp != 0 {
				return cmp
			}
			if a.Root != b.Root {
				return strings.Compare(a.Root, b.Root)
			}
			return strings.Compare(a.ID, b.ID)
		})
		parts := make([]string, 0, len(candidates))
		for i := range candidates {
			c := &candidates[i]
			if c.LastActiveTime != "" {
				parts = append(parts, fmt.Sprintf("%s (%s, %d conversations, last active %s)", c.ID, c.Root, c.ConversationCount, c.LastActiveTime))
			} else {
				parts = append(parts, fmt.Sprintf("%s (%s, %d conversations)", c.ID, c.Root, c.ConversationCount))
			}
		}
		return nil, fmt.Errorf("target project %q is ambiguous. Pass its project ID. Candidates (most active first): %s", query, strings.Join(parts, "; "))
	}
	if best == nil {
		return nil, fmt.Errorf("target project %q must be a registered cloud project", query)
	}
	return best, nil
}

func (m *Manager) refreshAdoption(ctx context.Context, dbPath string, in AdoptConversationInput, res *AdoptConversationResult, managed bool) {
	summaries, _ := readDaemonConversations(dbPath)
	cliCachePath := filepath.Join(filepath.Dir(dbPath), cliSummariesFile)
	cliSummaries, cliErr := readConversationSummaries(cliCachePath)
	cli, cliFound := cliSummaries[in.ConversationID]
	target := daemonConversation{project: res.ProjectID, title: res.Title, revision: res.revision.latest(cli.revision)}
	res.CloudSyncState = daemonConversationState(summaries, in.ConversationID, target)
	cliStale := (cliFound && !cli.matches(target)) || (cliErr != nil && !errors.Is(cliErr, os.ErrNotExist))

	// A title-only RPC is safe once the daemon already has the target project.
	// A daemon holding the previous project needs the complete local record.
	if res.AnnotationsUpdated && summaries[in.ConversationID].project == res.ProjectID {
		res.RPCNotified = notifyLanguageServerAnnotationUpdate(ctx, in.ConversationID, res.Title)
		if res.RPCNotified {
			summaries, _ = readDaemonConversations(dbPath)
			res.CloudSyncState = daemonConversationState(summaries, in.ConversationID, target)
		}
	}
	switch {
	case in.RestartDaemon == nil || !*in.RestartDaemon:
		res.DaemonRestartReason = "restart not requested"
		return
	case res.CloudSyncState == ConversationSyncConfirmed && !in.ForceRestart && !cliStale:
		res.DaemonRestartReason = "daemon already has the adopted conversation revision"
		return
	}
	prepare := func(ctx context.Context) error {
		// Recheck the local binding after stopping the daemon in case it
		// flushed its older summary during shutdown.
		in.Project, in.Title = res.ProjectID, res.Title
		persisted, err := m.persistAdoption(ctx, dbPath, in, nil)
		if err != nil {
			return err
		}
		res.MetadataUpdated = res.MetadataUpdated || persisted.MetadataUpdated
		res.TrajectoryBlobUpdated = res.TrajectoryBlobUpdated || persisted.TrajectoryBlobUpdated
		res.AnnotationsUpdated = res.AnnotationsUpdated || persisted.AnnotationsUpdated
		res.AlreadyConverted = res.AlreadyConverted && persisted.AlreadyConverted
		target.revision = target.revision.latest(persisted.revision)
		res.CLICacheInvalidated, err = invalidateCachedConversation(cliCachePath, in.ConversationID, target)
		if err != nil {
			return fmt.Errorf("refresh CLI summary: %w", err)
		}
		daemonCachePath := filepath.Join(filepath.Dir(dbPath), daemonSummariesFile)
		res.DaemonCacheInvalidated, err = invalidateCachedConversation(daemonCachePath, in.ConversationID, target)
		if err != nil {
			return fmt.Errorf("refresh daemon summary: %w", err)
		}
		return nil
	}
	restart, err := m.restartPendingCloudJobs(ctx, in.ForceRestart, managed, prepare)
	if restart != nil {
		res.DaemonRestarted, res.DaemonRestartReason, res.ActiveSessionsCount = restart.DaemonRestarted, restart.DaemonRestartReason, restart.ActiveSessionsCount
	}
	if err != nil {
		res.DaemonRestartReason = err.Error()
	}
	if err != nil || !res.DaemonRestarted {
		return
	}
	res.CloudSyncState = waitForDaemonConversation(ctx, dbPath, in.ConversationID, target)
	res.PostRestartVerified = res.CloudSyncState == ConversationSyncConfirmed
}

func notifyLanguageServerAnnotationUpdate(ctx context.Context, id, title string) bool {
	address := os.Getenv("ANTIGRAVITY_LS_ADDRESS")
	if address == "" {
		return false
	}
	endpoint := "http://" + address + "/exa.language_server_pb.LanguageServerService/UpdateConversationAnnotations"
	payload := map[string]any{"cascade_id": id, "annotations": map[string]string{"title": title}, "merge_annotations": true}
	body, err := json.Marshal(payload)
	if err != nil {
		return false
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return false
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Connect-Protocol-Version", "1")
	if token := os.Getenv("ANTIGRAVITY_CSRF_TOKEN"); token != "" {
		req.Header.Set("x-codeium-csrf-token", token)
	}
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer func() { _ = resp.Body.Close() }()
	return resp.StatusCode == http.StatusOK
}
