// Package jobstore persists agy-mcp job state to disk so jobs survive a
// manager restart.
package jobstore

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Meta describes a job. The identity fields are set at creation. PID and
// StartTimeTicks are filled in afterward by an atomic rewrite (UpdateMeta) once
// the supervisor has been spawned.
//
// ConversationID is set at creation for a continuation only, from the id the
// caller supplied or the one continue_latest resolved. A fresh run's id is never
// recorded here at all: agy names it in the init event of its stream, which
// necessarily arrives after Create, and the supervisor records it in
// progress.json. Anything that needs a fresh run's conversation id must read
// progress.json, which is why Status and conversationLive both scan it.
type Meta struct {
	ExpectedGitBranch string        `json:"expected_git_branch,omitempty"`
	ExpectedGitHead   string        `json:"expected_git_head,omitempty"`
	TaskLabel         string        `json:"task_label,omitempty"`
	ArtifactDirs      []string      `json:"artifact_dirs,omitempty"`
	ID                string        `json:"id"`
	AgyPath           string        `json:"agy_path"`
	Args              []string      `json:"args"`
	Cwd               string        `json:"cwd"`
	ExecutionCwd      string        `json:"execution_cwd,omitempty"`
	GitBranch         string        `json:"git_branch,omitempty"`
	GitHead           string        `json:"git_head,omitempty"`
	GitDirty          *bool         `json:"git_dirty,omitempty"`
	Model             string        `json:"model,omitempty"`
	ConversationID    string        `json:"conversation_id,omitempty"`
	WorkspaceLockKey  string        `json:"workspace_lock_key,omitempty"`
	WorkspaceLockMode string        `json:"workspace_lock_mode,omitempty"`
	Cloud             *CloudIntent  `json:"cloud,omitempty"`
	IdempotencyKey    string        `json:"idempotency_key,omitempty"`
	RequestKey        string        `json:"request_key,omitempty"`   // hash of the normalized request, set only with an idempotency_key; compared on a replay
	CwdAliasKey       string        `json:"cwd_alias_key,omitempty"` // request hash with the originally submitted absolute cwd before resolving symlinks
	Prompt            string        `json:"prompt"`
	StartedAt         time.Time     `json:"started_at"`
	PID               int           `json:"pid"`
	StartTimeTicks    uint64        `json:"start_time_ticks,omitempty"` // supervisor start time (Linux /proc ticks, Windows FILETIME); 0 = unknown
	BootID            string        `json:"boot_id"`
	Timeout           time.Duration `json:"timeout,omitempty"`
}

// Exit-code sentinels the supervisor writes to the exit_code file and the
// manager interprets when deriving status. The 128+signal values follow the
// shell convention; 124 follows GNU timeout's convention for a timed-out
// command.
const (
	ExitTimeout   = 124 // hard timeout fired; the agy process group was terminated
	ExitSpawnFail = 127 // the supervisor could not start agy
	ExitSIGINT    = 130 // agy exited via SIGINT (128+2); treated as a cancel
	ExitSIGTERM   = 143 // agy terminated by SIGTERM (128+15); cancel or timeout kill
)

// Job-directory file contract. Every package that touches a job dir (jobstore,
// supervisor, manager, and the test fakes) must reference these names rather
// than spelling the literals, so renaming a file is a single edit that the
// compiler propagates instead of a silent skew caught only at integration time.
const (
	MetaFile             = "meta.json"         // job metadata (atomic rewrite)
	OutFile              = "out"               // response text, appended as agy streams it
	ErrFile              = "err"               // captured agy stderr
	ExitCodeFile         = "exit_code"         // completion sentinel
	CancelFile           = "cancel"            // manager -> supervisor cancel request sentinel
	ProgressFile         = "progress.json"     // latest stream position (atomic rewrite)
	ResultFile           = "result.json"       // terminal stream-json result payload (written once)
	EventsFile           = "events.ndjson"     // timestamped CLI events, appended while running
	CaptureFile          = "capture.json"      // journal generation and capture completeness
	TerminalObservedFile = "terminal_observed" // marker prefix; suffixed with supervisor PID/start ticks, created once
	ProcessFile          = "process.json"      // supervisor-observed agy process outcome
	// CollectedFile is the marker an MCP tool writes as it returns a job's
	// terminal outcome, so hook-wait can skip a wake that would carry nothing new
	// (issue #194). It does not prove the client received the response. Existence
	// is the whole signal.
	CollectedFile = "collected"
	// DismissedFile is the marker agy_cancel writes after a successful cancel
	// call, whatever state the job was in. It suppresses the finish wake only when the job then ends
	// cancelled, so a job that finishes on its own after the request still wakes
	// (issue #194). Existence is the whole signal.
	DismissedFile = "dismissed"
)

// MetaPath, OutPath, ErrPath, ExitCodePath, ProgressPath and ResultPath join a
// job directory with the corresponding file name. They are the shared spelling
// for callers that hold only the directory (the supervisor, the manager's
// status reader) rather than a store id.
func MetaPath(dir string) string     { return filepath.Join(dir, MetaFile) }
func OutPath(dir string) string      { return filepath.Join(dir, OutFile) }
func ErrPath(dir string) string      { return filepath.Join(dir, ErrFile) }
func ExitCodePath(dir string) string { return filepath.Join(dir, ExitCodeFile) }
func ProgressPath(dir string) string { return filepath.Join(dir, ProgressFile) }
func ResultPath(dir string) string   { return filepath.Join(dir, ResultFile) }

// Progress is the supervisor's running summary of a job's stream position. It
// exists so the conversation id agy reports in its init event is readable by
// the manager while the job is still running, and so a progress notification
// can name the step the run is on.
//
// It is deliberately a separate file rather than a field on Meta. The manager
// rewrites meta.json after spawning the supervisor (to record the supervisor
// ExecutionTelemetry records factual, secret-free counters observed from agy's
// stream-json events and stderr. Absent when unobserved (e.g. legacy jobs).
type ExecutionTelemetry struct {
	CommandExitObserved    int  `json:"command_exit_observed" jsonschema:"count of run_command DONE events whose output matched 'Command exited with code N.'"`
	NonzeroCommandExits    int  `json:"nonzero_command_exits" jsonschema:"count of observed run_command exits where N != 0"`
	AgentResponseSegments  int  `json:"agent_response_segments" jsonschema:"count of distinct agent_response step indices that emitted text deltas"`
	BackgroundWaitObserved bool `json:"background_wait_observed" jsonschema:"true when agy stderr logged waiting on outstanding background task(s) while idle"`
}

// Progress is the supervisor's live view of a job, written to progress.json.
//
// It sits in its own file rather than in meta.json for concurrency: the manager
// updates meta.json once, just after spawning the child (to fill in the child
// PID), so a supervisor writing the same file would race that update, and no
// lock could arbitrate it: the two are separate processes. Splitting the file
// gives each of them a file with exactly one writer, which is what makes the
// atomic rewrite sufficient on its own.
type Progress struct {
	ConversationID string `json:"conversation_id,omitempty"`
	// InitModel is the model string agy emitted on its pre-execution stream-json
	// init event (init.model). Empty when agy omitted it or exited before init.
	InitModel string `json:"init_model,omitempty"`
	// EffectiveModel is any post-generation execution model reported on a
	// step_update or result event. Empty when agy did not emit one.
	EffectiveModel string `json:"effective_model,omitempty"`
	// StepIndex is the last CLI step index, exposed by manager.Status alongside
	// StepType and UpdatedAt. Repeated ACTIVE updates advance the timestamp as
	// a heartbeat even when the step index stays the same.
	StepIndex int                 `json:"step_index"`
	StepType  string              `json:"step_type,omitempty"`
	StepState string              `json:"step_state,omitempty"`
	ToolName  string              `json:"tool_name,omitempty"`
	Telemetry *ExecutionTelemetry `json:"telemetry,omitempty"`
	UpdatedAt time.Time           `json:"updated_at"`
}

// WriteProgressDir atomically rewrites a job's progress file.
func WriteProgressDir(dir string, p Progress) error {
	b, err := json.Marshal(p)
	if err != nil {
		return err
	}
	return writeFileAtomic(dir, ProgressFile, b)
}

// ReadProgressDir reads a job's progress file. ok is false when the file is
// absent or undecodable: progress is a hint, never a correctness gate, so a
// caller treats a failed read as "nothing known yet" rather than an error.
func ReadProgressDir(dir string) (Progress, bool) {
	b, err := readReplaced(ProgressPath(dir))
	if err != nil {
		return Progress{}, false
	}
	var p Progress
	if err := json.Unmarshal(b, &p); err != nil {
		return Progress{}, false
	}
	return p, true
}

// WriteResultDir atomically writes a job's terminal result payload. The bytes
// are the marshalled stream-json result event; jobstore owns the file, not its
// schema, so the payload passes through opaque.
func WriteResultDir(dir string, b []byte) error {
	return writeFileAtomicDurable(dir, ResultFile, b)
}

// ReadResultDir returns a job's terminal result payload. A missing file yields
// (nil, nil): the run never reached a terminal result, which is what marks its
// captured output as partial.
//
// Any other read failure is returned as an error rather than folded into that
// absence. The distinction is load bearing: this payload decides a job's state,
// result, error and accounting, so reporting an unreadable file as "never
// written" would silently downgrade a complete answer to a partial one and tell
// the caller their result may be truncated when it is on disk and whole.
func ReadResultDir(dir string) ([]byte, error) {
	b, err := readReplaced(ResultPath(dir))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return b, nil
}

// CancelPath is the manager -> supervisor cancel sentinel in a job directory.
// On Windows the manager creates this file to request cancellation and the
// supervisor polls for it (Windows has no POSIX signal to deliver to an
// arbitrary process); on Linux cancel is delivered as SIGTERM instead.
func CancelPath(dir string) string { return filepath.Join(dir, CancelFile) }

// LoadDir reads and parses meta.json directly from a job directory. The
// supervisor knows only the job dir (not the store root or the id), so this
// lets it share Load's real read+unmarshal instead of re-implementing it.
func LoadDir(dir string) (Meta, error) {
	var m Meta
	b, err := readReplaced(MetaPath(dir))
	if err != nil {
		return m, err
	}
	if err := json.Unmarshal(b, &m); err != nil {
		return m, err
	}
	return m, nil
}

// WriteExitCodeDir writes the completion sentinel into a job directory. It is
// the single implementation shared by the supervisor (which knows only the dir)
// and Store.WriteExitCode (which resolves an id to its dir).
//
// The write is atomic (temp file + rename), mirroring writeMetaAtomic: a plain
// os.WriteFile truncates before writing, so a manager polling ExitCode in that
// window would read an empty file, fail to parse it, and misclassify a finished
// or cancelled job as still running or interrupted. A rename makes the sentinel
// appear in one step, never empty. 0600 matches the rest of the job-dir
// contract: the sentinel is not sensitive, but a uniform owner-only mode is
// simpler to reason about.
func WriteExitCodeDir(dir string, code int) error {
	return writeFileAtomicDurable(dir, ExitCodeFile, []byte(strconv.Itoa(code)))
}

// WriteCancelDir creates a job's cancel sentinel, the manager's Windows-only
// route for asking a supervisor to stop (unix delivers SIGTERM instead, so this
// has no caller there). Existence is the whole signal, so the file is empty.
//
// It goes through writeFileAtomic rather than hand-rolling a temp and a rename,
// so the job dir has one atomic writer instead of two. Note that the contention
// retry writeFileAtomic brings with it is not what motivates this: nothing ever
// opens the sentinel, since the supervisor's poll only Stats it, so this
// destination is the one that cannot be held by a reader.
func WriteCancelDir(dir string) error {
	return writeFileAtomic(dir, CancelFile, nil)
}

// CollectedPath joins a job directory with the collected marker's name.
func CollectedPath(dir string) string { return filepath.Join(dir, CollectedFile) }

// WriteCollectedDir creates a job's collected marker. It is idempotent and
// carries no content, so it goes through the same atomic writer as the other
// job-dir files.
func WriteCollectedDir(dir string) error {
	return writeFileAtomic(dir, CollectedFile, nil)
}

// CollectedDir reports whether the collected marker exists in dir. Any stat
// error other than absence counts as not collected: the caller's fallback is a
// wake, and a redundant wake is better than a lost one.
func CollectedDir(dir string) bool {
	_, err := os.Stat(CollectedPath(dir))
	return err == nil
}

// DismissedPath joins a job directory with the dismissed marker's name.
func DismissedPath(dir string) string { return filepath.Join(dir, DismissedFile) }

// WriteDismissedDir creates a job's dismissed marker. It is idempotent and
// carries no content.
func WriteDismissedDir(dir string) error {
	return writeFileAtomic(dir, DismissedFile, nil)
}

// DismissedDir reports whether the dismissed marker exists in dir. Any stat
// error other than absence counts as not dismissed, which leaves the wake owed.
func DismissedDir(dir string) bool {
	_, err := os.Stat(DismissedPath(dir))
	return err == nil
}

// writeFileAtomic writes b to dir/name via a uniquely-named temp file and a
// rename, so a reader never observes a partially written file and a crash
// mid-write leaves either the previous contents or none, never a torn mix. It
// is the single implementation behind every job-directory write (meta, exit
// code, progress, result, cancel), so none of them can drift into a non-atomic
// shortcut. out and err are the only job-dir files it does not publish; the
// supervisor appends to those as agy streams, so they are never replaced.
//
// The rename retries a destination another process holds open; see
// retryContended for why that is reachable on Windows and nowhere else.
//
// The rename itself is NOT crash-durable: tmp.Sync flushes the file's data, but
// a crash right after the rename can still lose the new directory entry. The
// write-once files whose loss would misreport a job close that gap with
// writeFileAtomicDurable; the per-step progress file and the cancel sentinel stay
// here (a directory fsync on the progress hot path would cost more than a hint
// whose loss reads as "nothing known yet", and a lost cancel is a recoverable
// control signal).
//
// 0600 throughout: these files record prompts, agy output and job metadata,
// which often embed source code, so they must not be readable by other users on
// a multi-user host. os.CreateTemp asks for 0600 (os/tempfile.go:49, go1.26.5),
// but that request still passes through the process umask, so the file can land
// tighter than 0600. The explicit Chmod sets the mode outright, which pins the
// contract against both a umask and a future change to CreateTemp's default.
func writeFileAtomic(dir, name string, b []byte) error {
	tmp, err := os.CreateTemp(dir, name+"-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(b); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	// Flush the data before the rename so a crash cannot leave a renamed but
	// empty or short file, which a reader would parse as corrupt rather than
	// absent.
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Chmod(tmpName, 0o600); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := renameReplace(tmpName, filepath.Join(dir, name)); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}

// writeFileAtomicDurable publishes b with writeFileAtomic and then fsyncs the
// directory, so the rename survives a crash and not just the file's data. It is
// for the low-frequency files whose loss would misreport a job afterwards: meta.json
// (its absence orphans the dir), result.json (its absence downgrades a complete
// answer to partial), process.json (the supervisor's exit receipt), and the
// exit_code sentinel (the ordinary completion signal).
//
// The directory fsync is BEST EFFORT. The file is already published by the time
// it runs, so a failure must not fail the write: a filesystem that cannot fsync a
// directory (some FUSE / network mounts return EINVAL) would otherwise turn a
// successful write into an error, and Create/UpdateMeta would then wipe a fresh
// job dir or tear down a running supervisor over a durability miss on a file that
// is already on disk. Losing the fsync only forfeits crash durability, so it is
// logged (a real I/O error stays visible) and swallowed; the write still
// succeeds. On mainstream local filesystems the fsync succeeds and durability is
// achieved.
func writeFileAtomicDurable(dir, name string, b []byte) error {
	if err := writeFileAtomic(dir, name, b); err != nil {
		return err
	}
	if err := fsyncDir(dir); err != nil {
		log.Printf("jobstore: directory fsync for %q failed; %s is atomic but not crash-durable: %v", dir, name, err)
	}
	return nil
}

// WritePrivateFileAtomic publishes a private state file using the same atomic
// replacement and durability rules as job receipts. Name is a file basename.
func WritePrivateFileAtomic(dir, name string, data []byte) error {
	return writeFileAtomicDurable(dir, name, data)
}

// missingAncestors returns the ancestor directories of dir that do not exist yet,
// deepest first (dir itself, then its parent, and so on), stopping at the first
// ancestor that already exists. This is the set os.MkdirAll(dir) will have to
// create, computed BEFORE the call because MkdirAll does not report which dirs it
// made. A Stat that fails for a reason other than "does not exist" stops the walk:
// MkdirAll will surface that error, and guessing which ancestors it created past an
// unreadable one risks an fsync on a path this process never made.
func missingAncestors(dir string) []string {
	var missing []string
	for p := filepath.Clean(dir); ; {
		if _, err := os.Stat(p); err == nil || !errors.Is(err, fs.ErrNotExist) {
			break // p already exists, or we cannot tell; stop climbing
		}
		missing = append(missing, p)
		parent := filepath.Dir(p)
		if parent == p {
			break // reached the filesystem root
		}
		p = parent
	}
	return missing
}

// MkdirAllDurable creates dir and any missing ancestors with perm, then fsyncs the
// parent of each directory it had to create so the CREATION of dir (its entry in
// its parent) survives a crash, not just the files later written into it. Plain
// os.MkdirAll leaves those new directory entries only in the parent's page cache,
// so a power loss right after it can lose the whole newly created tree: a job dir
// and its meta.json (issue #118), or the shared state root (issue #119).
//
// Both the job store (Store.Create) and the manager's cross-process lock dir create
// directories through this, so whichever of them first creates the shared state
// root does so durably, not just the deeper dir it was aiming at.
//
// The parent fsyncs are best-effort, in the same spirit as writeFileAtomicDurable's
// own dir fsync: a directory-fsync-hostile filesystem logs and continues rather
// than failing the create. On mainstream local filesystems every fsync succeeds and
// the dir creation is crash-durable.
func MkdirAllDurable(dir string, perm os.FileMode) error {
	// Capture which ancestors are missing before creating them; MkdirAll does not
	// report what it made. missing is deepest first, so slices.Backward fsyncs the
	// parents from the root down: each new dir's entry is made durable in its parent
	// before the loop reaches the dir nested inside it. So a crash leaves a durable
	// run from an existing ancestor down, never a flushed inner dir whose entry in
	// its parent is not yet on disk.
	missing := missingAncestors(dir)
	if err := os.MkdirAll(dir, perm); err != nil {
		return err
	}
	for _, d := range slices.Backward(missing) {
		parent := filepath.Dir(d)
		if err := fsyncDir(parent); err != nil {
			log.Printf("jobstore: parent-dir fsync for %q failed; creation of %q is not crash-durable: %v", parent, d, err)
		}
	}
	return nil
}

// ErrInvalidID is returned when a job id is not a safe path segment.
var ErrInvalidID = errors.New("invalid job id")

// Store is a directory-backed collection of jobs.
//
// Store holds no mutex on purpose. It once needed one to make a since-deleted
// load-modify-rewrite (SetConversationID) atomic against a concurrent
// UpdateMeta; with the conversation-cache capture gone there is no
// read-modify-write left, and every remaining writer hands in a complete Meta.
// What protects a reader is writeMetaAtomic's temp-file-and-rename, not a lock,
// and that holds across the manager/supervisor process boundary where a mutex
// could not reach anyway.
type Store struct {
	root string
}

// New returns a Store rooted at dir/jobs.
func New(dir string) *Store { return &Store{root: filepath.Join(dir, "jobs")} }

func (s *Store) jobDir(id string) string { return filepath.Join(s.root, id) }

// validJobID reports whether id is a safe single path segment, with no path
// separators or parent-directory traversal, so it can never escape the store
// root when joined into a filesystem path. filepath.IsLocal layers on the
// platform-specific hazards a hand-rolled check misses: on Windows it rejects
// reserved device names (CON, NUL, COM1, ...) and any colon form (drive-relative
// "C:foo", NTFS alternate data stream "foo:bar"). Trailing dots and spaces are
// rejected explicitly (IsLocal allows them): Win32 path normalization strips
// them per component, so "job1." would alias job1's directory on Windows.
// Server-generated ids always pass; this guards against a malicious
// client-supplied job_id reaching the store.
func validJobID(id string) bool {
	if id == "" || id == "." || id == ".." {
		return false
	}
	if strings.ContainsAny(id, `/\`) {
		return false
	}
	if !filepath.IsLocal(id) {
		return false
	}
	if strings.HasSuffix(id, ".") || strings.HasSuffix(id, " ") {
		return false
	}
	return filepath.Base(id) == id
}

// Create writes meta.json for a new job and returns its directory.
func (s *Store) Create(m Meta) (string, error) {
	if !validJobID(m.ID) {
		return "", ErrInvalidID
	}
	dir := s.jobDir(m.ID)
	// 0700: job dirs hold prompts and full agy output (which often embed source
	// code), so they must not be readable by other users on a multi-user host.
	// MkdirAllDurable (not a bare os.MkdirAll) fsyncs each newly created ancestor's
	// parent so the CREATION of the job dir survives a crash, matching the file-write
	// durability writeMetaAtomic gives meta.json below (issue #118).
	if err := MkdirAllDurable(dir, 0o700); err != nil {
		return "", err
	}
	// Write meta.json with the same temp+rename pattern UpdateMeta uses, so a crash
	// mid-write can never leave a torn or zero-length meta.json that Load fails to
	// parse (which would orphan the dir). A unique id is being created, so no other
	// writer touches this dir and no lock is needed.
	if err := writeMetaAtomic(dir, m); err != nil {
		// Remove the just-created dir so a failed Create leaves no orphan: a dir
		// without a readable meta.json is reaped only after the TTL by GarbageCollect.
		_ = os.RemoveAll(dir)
		return "", err
	}
	return dir, nil
}

// Load reads a job's Meta and checks that it belongs to the requested job.
func (s *Store) Load(id string) (Meta, error) {
	if !validJobID(id) {
		return Meta{}, ErrInvalidID
	}
	meta, err := LoadDir(s.jobDir(id))
	if err != nil {
		return Meta{}, err
	}
	// A valid JSON value such as null can decode to a zero Meta. Treat it
	// as damaged metadata so an idempotent replay cannot overlook the job.
	if meta.ID != id {
		return Meta{}, fmt.Errorf("metadata ID does not match job %q", id)
	}
	return meta, nil
}

// UpdateMeta atomically rewrites a job's meta.json. The caller supplies a
// complete Meta, so there is nothing to serialize: writeMetaAtomic's rename is
// what stops a concurrent reader (such as the freshly spawned supervisor) from
// observing a partially written file.
func (s *Store) UpdateMeta(m Meta) error {
	if !validJobID(m.ID) {
		return ErrInvalidID
	}
	return writeMetaAtomic(s.jobDir(m.ID), m)
}

// writeMetaAtomic writes m to dir/meta.json by writing a uniquely-named temp file
// and renaming it into place, so a reader never observes a partially written file
// and a crash mid-write leaves either the old meta.json or none, never a torn one.
// It assumes the caller has validated m.ID and that dir already exists.
func writeMetaAtomic(dir string, m Meta) error {
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomicDurable(dir, MetaFile, b)
}

// Remove deletes an abandoned creation or orphan directory.
func (s *Store) Remove(id string) error {
	if !validJobID(id) {
		return ErrInvalidID
	}
	return os.RemoveAll(s.jobDir(id))
}

const retiredJobsDir = ".agy-retired-jobs"

// Retire atomically detaches a collected job from the live store before
// deleting evidence. A failed deletion leaves only a detached directory.
func (s *Store) Retire(id string) error {
	if !validJobID(id) {
		return ErrInvalidID
	}
	root, err := os.OpenRoot(filepath.Dir(s.root))
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	if err := root.Mkdir(retiredJobsDir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	info, err := root.Lstat(retiredJobsDir)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("retired jobs path is not a directory")
	}
	source := filepath.Join(filepath.Base(s.root), id)
	destination := filepath.Join(retiredJobsDir, id)
	if err := retryContended(func() error { return root.Rename(source, destination) }); err != nil {
		return err
	}
	if err := root.RemoveAll(destination); err != nil {
		log.Printf("jobstore: retired job %s awaits disk cleanup: %v", id, err)
	}
	return nil
}

// CleanupRetired retries deletion of directories already detached from jobs.
func (s *Store) CleanupRetired() error {
	parent, err := os.OpenRoot(filepath.Dir(s.root))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = parent.Close() }()
	info, err := parent.Lstat(retiredJobsDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("retired jobs path is not a directory")
	}
	root, err := parent.OpenRoot(retiredJobsDir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	opened, err := root.Stat(".")
	if err != nil {
		return err
	}
	if !os.SameFile(info, opened) {
		return fmt.Errorf("retired jobs directory changed before cleanup")
	}
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return err
	}
	for _, entry := range entries {
		err = errors.Join(err, root.RemoveAll(entry.Name()))
	}
	return err
}

// Dir returns the on-disk directory for a job (out, err, exit_code live here).
// Like the other Store methods it guards the id, so a malicious client-supplied
// job_id can never produce a path that escapes the store root, even for a future
// caller that does not Load (and thus validate) the id first.
func (s *Store) Dir(id string) (string, error) {
	if !validJobID(id) {
		return "", ErrInvalidID
	}
	return s.jobDir(id), nil
}

// WriteExitCode writes the completion sentinel for a job id. Production writes
// the sentinel from the supervisor (which holds only the dir, via
// WriteExitCodeDir); this id-based form is the seam tests use to stage a
// terminal job. Both share WriteExitCodeDir so the on-disk contract is one
// implementation.
func (s *Store) WriteExitCode(id string, code int) error {
	if !validJobID(id) {
		return ErrInvalidID
	}
	return WriteExitCodeDir(s.jobDir(id), code)
}

// CompletedAt returns the best available estimate of when a job finished, as a
// file modification time. It prefers the exit_code sentinel (written once at a
// clean exit and never rewritten, so its mtime is a stable end timestamp). For a
// job recovered without a sentinel (e.g. a supervisor killed by a reboot) it
// falls back to result.json, which the supervisor writes once after agy has been
// reaped (issue #233), and then to the out file and the err file for a job that
// died before any result payload. Those two bound when the job stopped
// producing, but out is created at spawn, so they can read as the spawn time
// when the run streamed no text. ok is false only when none of these exist, in
// which case callers treat the job as still in progress for timing purposes.
func (s *Store) CompletedAt(id string) (time.Time, bool) {
	if !validJobID(id) {
		return time.Time{}, false
	}
	dir := s.jobDir(id)
	for _, name := range []string{ExitCodeFile, ResultFile, OutFile, ErrFile} {
		if info, err := os.Stat(filepath.Join(dir, name)); err == nil {
			return info.ModTime(), true
		}
	}
	return time.Time{}, false
}

// ExitCode returns the recorded exit code and whether it is present.
func (s *Store) ExitCode(id string) (int, bool) {
	if !validJobID(id) {
		return 0, false
	}
	b, err := readReplaced(ExitCodePath(s.jobDir(id)))
	if err != nil {
		return 0, false
	}
	code, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		return 0, false
	}
	return code, true
}

// MarkCollected records that a tool is returning a job's outcome to a client.
func (s *Store) MarkCollected(id string) error {
	if !validJobID(id) {
		return ErrInvalidID
	}
	return WriteCollectedDir(s.jobDir(id))
}

// Collected reports whether MarkCollected was recorded for the job.
func (s *Store) Collected(id string) bool {
	if !validJobID(id) {
		return false
	}
	return CollectedDir(s.jobDir(id))
}

// MarkDismissed records that a client asked a job to stop.
func (s *Store) MarkDismissed(id string) error {
	if !validJobID(id) {
		return ErrInvalidID
	}
	return WriteDismissedDir(s.jobDir(id))
}

// Dismissed reports whether MarkDismissed was recorded for the job.
func (s *Store) Dismissed(id string) bool {
	if !validJobID(id) {
		return false
	}
	return DismissedDir(s.jobDir(id))
}

// List returns all known job IDs.
func (s *Store) List() ([]string, error) {
	entries, err := os.ReadDir(s.root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, e := range entries {
		if e.IsDir() {
			ids = append(ids, e.Name())
		}
	}
	return ids, nil
}
