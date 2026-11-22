package jobstore

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"time"
)

const MaxEventJournalBytes int64 = 64 << 20

// Capture describes evidence capture, independently of agent/task success.
type Capture struct {
	Generation     string `json:"generation" jsonschema:"unique journal generation; changes if capture is restarted"`
	MaxBytes       int64  `json:"max_bytes" jsonschema:"journal storage limit in bytes"`
	Closed         bool   `json:"closed" jsonschema:"the supervisor closed this capture; this is not a task-success verdict"`
	Truncated      bool   `json:"truncated" jsonschema:"some events could not be retained because of a limit or write failure"`
	DroppedEvents  int64  `json:"dropped_events" jsonschema:"events observed but not retained in this journal"`
	MalformedLines int    `json:"malformed_lines" jsonschema:"unreadable CLI lines omitted by the decoder; their event count is unknown"`
	Error          string `json:"error,omitempty" jsonschema:"capture failure code; absent for an otherwise healthy capture"`
}

type JournalRecord struct {
	ObservedAt time.Time       `json:"observed_at"`
	Event      json.RawMessage `json:"event"`
}

// ProcessOutcomeSource identifies receipts written by the supervisor.
const ProcessOutcomeSource = "supervisor"

const maxProcessReceiptBytes = 4096

// GitChangeSummary summarizes Git-tracked repository changes observed between
// job start and job completion. It never attributes pre-existing dirty
// worktree edits to the job.
type GitChangeSummary struct {
	StartHead               string `json:"start_head,omitempty" jsonschema:"resolved full Git commit ID at job start, when resolvable"`
	EndHead                 string `json:"end_head,omitempty" jsonschema:"resolved full Git commit ID at job completion"`
	HeadChanged             bool   `json:"head_changed" jsonschema:"true when HEAD moved between job start and completion"`
	CommitsAhead            *int   `json:"commits_ahead,omitempty" jsonschema:"number of commits reachable from end_head but not start_head; omitted when start_head is unavailable"`
	CommittedFilesChanged   *int   `json:"committed_files_changed,omitempty" jsonschema:"tracked files changed between start_head and end_head; 0 when HEAD did not move"`
	CommittedInsertions     *int   `json:"committed_insertions,omitempty" jsonschema:"lines inserted in committed diff between start_head and end_head"`
	CommittedDeletions      *int   `json:"committed_deletions,omitempty" jsonschema:"lines deleted in committed diff between start_head and end_head"`
	StartWorktreeDirty      *bool  `json:"start_worktree_dirty,omitempty" jsonschema:"whether tracked files in the worktree were already modified when the job started; absent if unknown"`
	EndWorktreeDirty        *bool  `json:"end_worktree_dirty,omitempty" jsonschema:"whether tracked files in the worktree were modified when the job ended (untracked files excluded); absent if unavailable"`
	UncommittedFilesChanged *int   `json:"uncommitted_files_changed,omitempty" jsonschema:"tracked working-tree files differing from end_head; reported only when worktree_basis is clean_start and omitted when preexisting_dirty or unknown"`
	UncommittedInsertions   *int   `json:"uncommitted_insertions,omitempty" jsonschema:"lines inserted in tracked working-tree diff against end_head; reported only when worktree_basis is clean_start"`
	UncommittedDeletions    *int   `json:"uncommitted_deletions,omitempty" jsonschema:"lines deleted in tracked working-tree diff against end_head; reported only when worktree_basis is clean_start"`
	WorktreeBasis           string `json:"worktree_basis" jsonschema:"clean_start when uncommitted diff is attributable to this job window, preexisting_dirty when the worktree was already dirty at start (uncommitted counts omitted to avoid false attribution), or unknown when start cleanliness was not recorded"`
}

// ProcessOutcome describes agy, never a shell command launched by the model.
type ProcessOutcome struct {
	Source            string            `json:"source" jsonschema:"supervisor; observes the agy CLI process, not individual model tool commands"`
	PID               int               `json:"pid,omitempty" jsonschema:"agy process ID when it was started"`
	StartedAt         *time.Time        `json:"started_at,omitempty" jsonschema:"time the supervisor started agy; absent when spawning failed"`
	EndedAt           time.Time         `json:"ended_at" jsonschema:"time the supervisor reaped agy or observed spawn failure"`
	ExitCode          *int              `json:"exit_code" jsonschema:"observed agy exit status with shell-style signal codes; null if spawning failed"`
	SignalTermination *bool             `json:"signal_termination,omitempty" jsonschema:"whether AGY was terminated by a signal according to the OS wait status; absent on old receipts or when spawning failed"`
	TimedOut          bool              `json:"timed_out" jsonschema:"the supervisor deadline caused process termination"`
	Cancelled         bool              `json:"cancelled" jsonschema:"the supervisor cancellation caused process termination"`
	EndGitHead        string            `json:"end_git_head,omitempty" jsonschema:"full Git commit object ID of execution_cwd observed when the job ended; absent outside Git or when unavailable"`
	EndGitBranch      string            `json:"end_git_branch,omitempty" jsonschema:"git branch of execution_cwd observed when the job ended; absent outside Git or on detached HEAD"`
	GitChangeSummary  *GitChangeSummary `json:"git_change_summary,omitempty" jsonschema:"grounded before/after Git change summary for execution_cwd; omits uncommitted counts when worktree was dirty or unknown at start"`
}

// ExitSentinel maps the observed process exit to the job completion code.
// A timeout or cancellation retains its meaning even after SIGKILL escalation.
func ExitSentinel(raw int, timedOut, cancelled bool) int {
	switch {
	case timedOut:
		return ExitTimeout
	case cancelled:
		return ExitSIGTERM
	default:
		return raw
	}
}

// ProcessCompletion holds the compatible sentinel and the provenance needed to
// distinguish an ordinary CLI exit from a supervisor action or a signal.
type ProcessCompletion struct {
	Code         int
	OrdinaryExit bool
	RecordedAt   time.Time
}

// ReadProcessCompletion recovers the completion code and receipt file timestamp
// when the ordinary completion marker could not be published. The supervisor
// writes the receipt after cleanup, while EndedAt describes the CLI process.
func ReadProcessCompletion(dir string) (ProcessCompletion, bool) {
	data, info, err := readReplacedFile(filepath.Join(dir, ProcessFile), maxProcessReceiptBytes)
	if err != nil {
		return ProcessCompletion{}, false
	}
	// Keep the raw field so an explicit null (spawn failure) is distinguishable
	// from an incomplete receipt with no exit_code field.
	var o struct {
		ProcessOutcome
		ExitCode json.RawMessage `json:"exit_code"`
	}
	if json.Unmarshal(data, &o) != nil || o.Source != ProcessOutcomeSource || o.EndedAt.IsZero() {
		return ProcessCompletion{}, false
	}
	if string(o.ExitCode) == "null" {
		if o.PID != 0 || o.StartedAt != nil || o.TimedOut || o.Cancelled || o.SignalTermination != nil {
			return ProcessCompletion{}, false
		}
		return ProcessCompletion{Code: ExitSpawnFail, RecordedAt: info.ModTime()}, true
	}
	var code int
	if json.Unmarshal(o.ExitCode, &code) != nil || o.PID <= 0 || o.StartedAt == nil || o.StartedAt.IsZero() || code < 0 ||
		(o.TimedOut && o.Cancelled) || (code == 0 && (o.TimedOut || o.Cancelled)) ||
		(o.SignalTermination != nil && *o.SignalTermination && code <= 128) {
		return ProcessCompletion{}, false
	}
	return ProcessCompletion{
		Code: ExitSentinel(code, o.TimedOut, o.Cancelled), OrdinaryExit: o.exitedNormally(code), RecordedAt: info.ModTime(),
	}, true
}

func (o ProcessOutcome) exitedNormally(code int) bool {
	if o.TimedOut || o.Cancelled {
		return false
	}
	if o.SignalTermination != nil {
		return !*o.SignalTermination
	}
	// Legacy receipts cannot distinguish numeric 130/143 from SIGINT/SIGTERM.
	return code == ExitTimeout || code == ExitSpawnFail
}

func WriteProcessDir(dir string, outcome ProcessOutcome) error {
	data, err := json.Marshal(outcome)
	if err != nil {
		return err
	}
	return writeFileAtomicDurable(dir, ProcessFile, data)
}

func ReadProcessDir(dir string) (*ProcessOutcome, error) {
	data, _, err := readReplacedFile(filepath.Join(dir, ProcessFile), maxProcessReceiptBytes)
	if err != nil {
		return nil, err
	}
	var outcome ProcessOutcome
	if err := json.Unmarshal(data, &outcome); err != nil {
		return nil, err
	}
	return &outcome, nil
}

func ReadCaptureDir(dir string) (*Capture, error) {
	data, err := readReplaced(filepath.Join(dir, CaptureFile))
	if err != nil {
		return nil, err
	}
	var capture Capture
	if err := json.Unmarshal(data, &capture); err != nil {
		return nil, err
	}
	if capture.Generation == "" {
		return nil, &os.PathError{Op: "read", Path: CaptureFile, Err: os.ErrInvalid}
	}
	return &capture, nil
}

type Journal struct {
	dir   string
	file  *os.File
	bytes int64
	state Capture
}

// OpenJournal publishes its generation before accepting event bytes. Writes are
// unbuffered, so hard termination retains every completed append.
func OpenJournal(dir string) (*Journal, error) {
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return nil, err
	}
	j := &Journal{dir: dir, state: Capture{Generation: hex.EncodeToString(id[:]), MaxBytes: MaxEventJournalBytes}}
	f, err := os.OpenFile(filepath.Join(dir, EventsFile), os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	j.file = f
	if err := j.persist(); err != nil {
		_ = f.Close()
		return nil, err
	}
	return j, nil
}

func (j *Journal) persist() error {
	data, err := json.Marshal(j.state)
	if err != nil {
		return err
	}
	return writeFileAtomic(j.dir, CaptureFile, data)
}

// Append keeps the provider event without treating narrative as a command result.
// Capture failure never interrupts the independent result decoder.
func (j *Journal) Append(raw []byte) {
	if j.state.Truncated {
		j.state.DroppedEvents++
		return
	}
	var line bytes.Buffer
	encoder := json.NewEncoder(&line)
	encoder.SetEscapeHTML(false)
	err := encoder.Encode(JournalRecord{ObservedAt: time.Now().UTC(), Event: json.RawMessage(raw)})
	if err == nil && j.bytes+int64(line.Len()) > j.state.MaxBytes {
		err = io.ErrShortBuffer
	}
	if err == nil {
		var n int
		n, err = j.file.Write(line.Bytes())
		j.bytes += int64(n)
		if err == nil && n != line.Len() {
			err = io.ErrShortWrite
		}
	}
	if err != nil {
		j.state.Truncated = true
		j.state.DroppedEvents++
		j.state.Error = "capture_write_failed"
		if errors.Is(err, io.ErrShortBuffer) {
			j.state.Error = "capture_limit_reached"
		}
		_ = j.persist()
	}
}

func (j *Journal) Close() {
	j.state.Closed = true
	if err := j.file.Close(); err != nil {
		j.state.Truncated = true
		j.state.Error = "capture_close_failed"
	}
	_ = j.persist()
}

func (j *Journal) NoteMalformed(lines int) {
	if lines == 0 {
		return
	}
	j.state.MalformedLines = lines
	j.state.Truncated = true
	if j.state.Error == "" {
		j.state.Error = "malformed_cli_lines"
	}
}
