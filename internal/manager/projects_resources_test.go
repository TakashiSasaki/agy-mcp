package manager

import (
	"encoding/json"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/tphakala/agy-mcp/v2/internal/config"
	"github.com/tphakala/agy-mcp/v2/internal/jobstore"
)

// Git can print the long form of a Windows temporary path whose environment
// uses an 8.3 alias. Construct expectations from the canonical checkout root.
func canonicalProjectTestRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return root
}

func projectFileURI(path, host string) string {
	urlPath := filepath.ToSlash(path)
	if filepath.VolumeName(path) != "" && !strings.HasPrefix(urlPath, "/") {
		urlPath = "/" + urlPath
	}
	return (&url.URL{Scheme: "file", Host: host, Path: urlPath}).String()
}

func writeProjectResources(t *testing.T, dir, file, id, name string, resources ...string) {
	t.Helper()
	items := make([]map[string]string, 0, len(resources))
	for _, resource := range resources {
		items = append(items, map[string]string{"folderUri": resource})
	}
	data, err := json.Marshal(map[string]any{"id": id, "name": name, "projectResources": map[string]any{"resources": items}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, file), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// Mutation guards: decoding URL.Path and retaining a record per identity/root
// are necessary for encoded directories, multiple resources and shared roots.
func TestProjectResourceDiscoveryPreservesRootsAndIDs(t *testing.T) {
	root := t.TempDir()
	first, second := filepath.Join(root, "first space # %20 日本語"), filepath.Join(root, "second")
	for _, path := range []string{first, second} {
		if err := os.MkdirAll(path, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	projectsDir := t.TempDir()
	uri := projectFileURI(first, "")
	writeProjectResources(t, projectsDir, "a.json", "multi", "Same name", uri, second)
	writeProjectResources(t, projectsDir, "b.json", "alias", "Same name", uri)
	m := &Manager{projectsDir: projectsDir, dataDir: t.TempDir()}
	projects, err := m.ListProjects("")
	if err != nil {
		t.Fatal(err)
	}
	if len(projects) != 3 {
		t.Fatalf("resource or identity lost: %+v", projects)
	}
	for _, p := range projects {
		if p.Root != first && p.Root != second {
			t.Fatalf("URI not decoded correctly: %+v", p)
		}
	}
	out, err := m.ResolveWorkspace("multi", "")
	if err != nil {
		t.Fatal(err)
	}
	if out.Resolved || !out.Ambiguous || len(out.Candidates) != 2 || out.Path != "" {
		t.Fatalf("multiple roots silently selected: %+v", out)
	}
	out, err = m.ResolveWorkspace("alias", "")
	if err != nil {
		t.Fatal(err)
	}
	if !out.Resolved || out.Path != first {
		t.Fatalf("shared-root registration overwritten: %+v", out)
	}
	again, err := m.ListProjects("")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(projects, again) {
		t.Fatalf("listing unstable: %+v then %+v", projects, again)
	}
	// Repeated identical resources are one selection, not an artificial ambiguity.
	writeProjectResources(t, projectsDir, "c.json", "repeated", "Repeated", second, second)
	out, err = m.ResolveWorkspace("repeated", "")
	if err != nil {
		t.Fatal(err)
	}
	if !out.Resolved || out.Path != second {
		t.Fatalf("identical resource duplicated: %+v", out)
	}
}

func TestProjectResourcePathsRejectNonlocalURIs(t *testing.T) {
	local := filepath.Join(t.TempDir(), "space %20 #")
	u := projectFileURI(local, "localhost")
	if got, ok := projectResourcePath(u); !ok || got != local {
		t.Fatalf("local URI: %q %t", got, ok)
	}
	for _, input := range []string{"", "relative/path", "https://example.com/path", "file://remote.example/tmp/repo", "file:///tmp/%zz", "file:relative", "file:///tmp/repo?query", "file:///tmp/repo#fragment", "file:///tmp/%00repo", "/tmp/\x00repo"} {
		if got, ok := projectResourcePath(input); ok {
			t.Errorf("unsafe resource %q accepted as %q", input, got)
		}
	}
}

// Mutation guard: ordinary repositories require worktree enumeration too;
// porcelain -z preserves whitespace and newline characters in checkout paths.
func TestProjectOrdinaryRepositoryLinkedWorktrees(t *testing.T) {
	root := canonicalProjectTestRoot(t)
	repo := filepath.Join(root, "main repo")
	createTestGitRepo(t, repo)
	linked := filepath.Join(root, "linked space\ntrailing ") //nolint:gocritic // Exercise a legal POSIX newline and trailing-space filename, not a path separator.
	if runtime.GOOS == "windows" {
		linked = filepath.Join(root, "linked space")
	}
	cmd := exec.Command("git", "-C", repo, "worktree", "add", "-b", "feature/topic", linked)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("worktree: %v %s", err, output)
	}
	projectsDir := t.TempDir()
	writeProjectResources(t, projectsDir, "repo.json", "ordinary", "ordinary", repo)
	m := &Manager{projectsDir: projectsDir, dataDir: t.TempDir()}
	out, err := m.ResolveWorkspace("ordinary", "")
	if err != nil {
		t.Fatal(err)
	}
	if out.Resolved || !out.Ambiguous || len(out.Candidates) != 2 {
		t.Fatalf("ordinary linked worktrees lost: %+v", out)
	}
	out, err = m.ResolveWorkspace("ordinary", "feature/topic")
	if err != nil {
		t.Fatal(err)
	}
	if !out.Resolved || out.Path != linked || out.Branch != "feature/topic" {
		t.Fatalf("linked path corrupted or unavailable: %+v", out)
	}
}

func TestResolveWorkspaceDuplicateSameRootAndDifferentRootCollision(t *testing.T) {
	root := canonicalProjectTestRoot(t)
	repo := filepath.Join(root, "dup-repo")
	createTestGitRepo(t, repo)
	linked := filepath.Join(root, "dup-repo-feature")
	if output, err := exec.Command("git", "-C", repo, "worktree", "add", "-b", "feature/d4", linked).CombinedOutput(); err != nil {
		t.Fatalf("worktree: %v %s", err, output)
	}

	otherRepo := filepath.Join(root, "other-repo")
	createTestGitRepo(t, otherRepo)

	projectsDir := t.TempDir()
	// Same canonical root registered under two different IDs with the same name.
	writeProjectResources(t, projectsDir, "dup-a.json", "dup-id-a", "dup-repo", repo)
	writeProjectResources(t, projectsDir, "dup-b.json", "dup-id-b", "dup-repo", repo)
	// Different roots registered with the same name "collide".
	writeProjectResources(t, projectsDir, "col-a.json", "col-id-a", "collide", repo)
	writeProjectResources(t, projectsDir, "col-b.json", "col-id-b", "collide", otherRepo)

	m := &Manager{projectsDir: projectsDir, dataDir: t.TempDir()}

	// Same-root duplicate registrations resolve to the worktree cleanly instead of
	// failing with identical ID-free project candidates.
	out, err := m.ResolveWorkspace("dup-repo", "feature/d4")
	if err != nil {
		t.Fatal(err)
	}
	if !out.Resolved || out.Ambiguous || out.Path != linked || out.Branch != "feature/d4" {
		t.Fatalf("duplicate same-root with branch should resolve: %+v", out)
	}

	// Explicit ID selector still works.
	out, err = m.ResolveWorkspace("dup-id-b", "feature/d4")
	if err != nil {
		t.Fatal(err)
	}
	if !out.Resolved || out.Path != linked {
		t.Fatalf("explicit ID selector failed: %+v", out)
	}

	// Without branch, worktree ambiguity (not project ambiguity) is still reported.
	out, err = m.ResolveWorkspace("dup-repo", "")
	if err != nil {
		t.Fatal(err)
	}
	if out.Resolved || !out.Ambiguous || len(out.Candidates) != 2 {
		t.Fatalf("expected worktree ambiguity for duplicate same-root without branch: %+v", out)
	}

	// Different roots remain fail-closed and include distinct project IDs.
	out, err = m.ResolveWorkspace("collide", "")
	if err != nil {
		t.Fatal(err)
	}
	if out.Resolved || !out.Ambiguous || len(out.Candidates) != 2 {
		t.Fatalf("different-root collision should stay ambiguous: %+v", out)
	}
	joined := strings.Join(out.Candidates, "\n")
	if !strings.Contains(joined, "col-id-a") || !strings.Contains(joined, "col-id-b") {
		t.Fatalf("ambiguous candidates must include project IDs: %v", out.Candidates)
	}
}

func TestIsCwdOutsideProjectRoots(t *testing.T) {
	base := canonicalProjectTestRoot(t)
	projectRoot := filepath.Join(base, "mnemosyne-mcp-bridge")
	insideSubdir := filepath.Join(projectRoot, "sub", "dir")
	siblingPrefix := filepath.Join(base, "mnemosyne-mcp-bridge-other")
	outsideDir := filepath.Join(base, "empty")
	for _, d := range []string{insideSubdir, siblingPrefix, outsideDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	symlinkInside := filepath.Join(base, "symlink-to-inside")
	if err := os.Symlink(insideSubdir, symlinkInside); err != nil {
		t.Skipf("symlinks unsupported: %v", err)
	}

	projectsDir := t.TempDir()
	writeProjectResources(t, projectsDir, "bridge.json", "bridge-id", "mnemosyne-mcp-bridge", projectRoot)
	m := &Manager{projectsDir: projectsDir, dataDir: t.TempDir()}

	if m.isCwdOutsideProjectRoots(projectRoot, "bridge-id") {
		t.Error("exact project root reported as outside")
	}
	if m.isCwdOutsideProjectRoots(insideSubdir, "bridge-id") {
		t.Error("subdirectory of project root reported as outside")
	}
	if m.isCwdOutsideProjectRoots(symlinkInside, "bridge-id") {
		t.Error("symlink pointing inside project root reported as outside")
	}
	if !m.isCwdOutsideProjectRoots(outsideDir, "bridge-id") {
		t.Error("unrelated directory should be reported as outside")
	}
	if !m.isCwdOutsideProjectRoots(siblingPrefix, "bridge-id") {
		t.Error("sibling prefix directory should be reported as outside")
	}
	if m.isCwdOutsideProjectRoots(outsideDir, "unknown-id") {
		t.Error("project with no registered roots should not report outside")
	}

	job := startedJob("job-1", "conv-1", &jobstore.CloudIntent{ProjectID: "bridge-id", CwdOutsideProjectRoot: true})
	if !job.CwdOutsideProjectRoot || !strings.Contains(job.CwdWarning, "bridge-id") {
		t.Fatalf("startedJob did not surface cwd warning: %+v", job)
	}
}

func TestStatusExecutionTelemetryObservedVsUnobserved(t *testing.T) {
	stateDir := t.TempDir()
	mgr := New(config.Config{StateDir: stateDir})

	// Unobserved legacy job: progress.json has no telemetry.
	legacyDir, err := mgr.store.Create(jobstore.Meta{ID: "job-legacy", Cwd: t.TempDir(), PID: -1})
	if err != nil {
		t.Fatal(err)
	}
	if err := jobstore.WriteProgressDir(legacyDir, jobstore.Progress{StepIndex: 1}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(legacyDir, jobstore.ExitCodeFile), []byte("0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(jobstore.ErrPath(legacyDir), []byte("root agent idle; waiting up to 5s for 1 background task(s)\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	stLegacy, err := mgr.Status("job-legacy")
	if err != nil {
		t.Fatal(err)
	}
	if stLegacy.ExecutionTelemetry != nil {
		t.Fatalf("expected nil telemetry for legacy job without telemetry, got %+v", stLegacy.ExecutionTelemetry)
	}

	// Observed job with background_wait_observed in stderr and state=done preserved.
	obsDir, err := mgr.store.Create(jobstore.Meta{ID: "job-obs", Cwd: t.TempDir(), PID: -1})
	if err != nil {
		t.Fatal(err)
	}
	if err := jobstore.WriteProgressDir(obsDir, jobstore.Progress{
		StepIndex: 2,
		Telemetry: &jobstore.ExecutionTelemetry{
			CommandExitObserved:   1,
			NonzeroCommandExits:   1,
			AgentResponseSegments: 2,
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(jobstore.ErrPath(obsDir), []byte("root agent idle; waiting up to 5s for 1 background task(s)\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := jobstore.WriteResultDir(obsDir, []byte(`{"status":"SUCCESS","response":"completed"}`)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(obsDir, jobstore.ExitCodeFile), []byte("0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	stObs, err := mgr.Status("job-obs")
	if err != nil {
		t.Fatal(err)
	}
	if stObs.State != StateDone {
		t.Fatalf("expected StateDone preserved, got %q", stObs.State)
	}
	if stObs.ExecutionTelemetry == nil ||
		stObs.ExecutionTelemetry.CommandExitObserved != 1 ||
		stObs.ExecutionTelemetry.NonzeroCommandExits != 1 ||
		stObs.ExecutionTelemetry.AgentResponseSegments != 2 ||
		!stObs.ExecutionTelemetry.BackgroundWaitObserved {
		t.Fatalf("unexpected ExecutionTelemetry: %+v", stObs.ExecutionTelemetry)
	}
}

func TestResolveProjectTargetUsesChronologicalLastActiveOrder(t *testing.T) {
	mgr, db := testCloudWorker(t)
	projectsDir := t.TempDir()
	mgr.projectsDir = projectsDir

	root := canonicalProjectTestRoot(t)
	writeProjectResources(t, projectsDir, "proj-older-tz.json", "proj-older-tz", "shared", root)
	writeProjectResources(t, projectsDir, "proj-newer-utc.json", "proj-newer-utc", "shared", root)

	// Both have 1 conversation. "2026-12-03T10:00:00+09:00" (01:00Z) is older than
	// "2026-12-03T02:00:00Z", even though lexicographically "10" > "02".
	if _, err := db.Exec("INSERT INTO conversation_summaries VALUES ('c-old', 'Old', '', 1, '2026-12-03T10:00:00+09:00', 'IDLE', 0, 'proj-older-tz')"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO conversation_summaries VALUES ('c-new', 'New', '', 1, '2026-12-03T02:00:00Z', 'IDLE', 0, 'proj-newer-utc')"); err != nil {
		t.Fatal(err)
	}

	_, err := mgr.resolveProjectTarget(root, "")
	if err == nil {
		t.Fatal("expected ambiguous project error")
	}
	msg := err.Error()
	idxNew := strings.Index(msg, "proj-newer-utc")
	idxOld := strings.Index(msg, "proj-older-tz")
	if idxNew < 0 || idxOld < 0 || idxNew > idxOld {
		t.Fatalf("expected proj-newer-utc ordered before proj-older-tz, got %q", msg)
	}
}
