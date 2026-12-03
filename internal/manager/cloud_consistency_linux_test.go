//go:build linux

package manager

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tphakala/agy-mcp/v2/internal/config"
	"github.com/tphakala/agy-mcp/v2/internal/testutil"
)

func TestStartJobCloudPassesCanonicalProjectFlagToFakeAgy(t *testing.T) {
	const projectUUID = "c5f32b28-1111-2222-3333-444444444444"
	const projectName = "Consistency Test"

	root := t.TempDir()
	stateDir := filepath.Join(root, "state")
	projectsDir := filepath.Join(root, "projects")
	workDir := filepath.Join(root, "work")
	for _, dir := range []string{stateDir, projectsDir, workDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	fake := testutil.FakeAgy{
		Stdout:         "done",
		ConversationID: "conv-cloud-1",
	}
	realFakeAgy := testutil.WriteFakeAgy(t, fake)
	argsLog := filepath.Join(root, "agy.args")
	wrapperAgy := filepath.Join(root, "agy-wrapper")
	script := fmt.Sprintf("#!/usr/bin/env bash\nif [ \"$1\" != \"--version\" ]; then\n  printf '%%s\\n' \"$@\" > %q\nfi\nexec %q \"$@\"\n", argsLog, realFakeAgy)
	if err := os.WriteFile(wrapperAgy, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	sup := filepath.Join(root, "fake-supervisor")
	supScript := "#!/usr/bin/env bash\njobDir=\"$2\"\npython3 -c 'import json,sys,subprocess; m=json.load(open(sys.argv[1]+\"/meta.json\")); sys.exit(subprocess.call([m[\"agy_path\"]]+m[\"args\"]))' \"$jobDir\" > \"$jobDir/out\" 2> \"$jobDir/err\"\necho 0 > \"$jobDir/exit_code\"\n"
	if err := os.WriteFile(sup, []byte(supScript), 0o700); err != nil {
		t.Fatal(err)
	}

	writeProjectResources(t, projectsDir, "proj.json", projectUUID, projectName, projectFileURI(workDir, ""))

	cfg := config.Config{
		StateDir:       stateDir,
		AgyPath:        wrapperAgy,
		SupervisorExe:  sup,
		DefaultTimeout: time.Minute,
		MaxConcurrency: 2,
	}
	m := New(cfg)
	m.SetProjectDirsForTest(projectsDir, stateDir)
	m.conversationsDBPath = filepath.Join(stateDir, "conversation_summaries.db")
	if err := os.MkdirAll(m.cloudDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	lease, err := m.tryCloudLock(cloudWorkerName)
	if err != nil || lease == nil {
		t.Fatalf("acquire cloud worker lease: %v (lease=%v)", err, lease)
	}
	defer func() { _ = lease.Close() }()
	resolvedStore, err := filepath.EvalSymlinks(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	ticks, ok := readStartTimeTicks(os.Getpid())
	if !ok {
		t.Fatal("readStartTimeTicks failed for current process")
	}
	resolvedAgy, err := filepath.EvalSymlinks(wrapperAgy)
	if err != nil {
		t.Fatal(err)
	}
	agyInfo, err := os.Stat(resolvedAgy)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.writeCloudJSON(cloudWorkerFile, cloudWorkerIdentity{
		PID:      os.Getpid(),
		Ticks:    ticks,
		BootID:   readBootID(),
		Store:    resolvedStore,
		AGYPath:  resolvedAgy,
		AGYSize:  agyInfo.Size(),
		AGYMTime: agyInfo.ModTime(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := m.writeCloudJSON(cloudJournalFile, cloudMaintenance{}); err != nil {
		t.Fatal(err)
	}

	job, err := m.StartJob(StartRequest{
		Prompt:  "hello cloud",
		Project: projectName,
		Model:   "gemini-3.1-pro-high",
		Cwd:     workDir,
		Timeout: time.Minute,
	})
	if err != nil {
		t.Fatalf("StartJob cloud failed: %v", err)
	}
	deferJobDone(t, m, job.ID)

	if job.CloudProjectID != projectUUID {
		t.Fatalf("job.CloudProjectID = %q, want %q", job.CloudProjectID, projectUUID)
	}
	waitDeadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(waitDeadline) {
		if _, err := os.Stat(argsLog); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	raw, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatalf("read fake agy args log: %v", err)
	}
	args := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
	idx := slices.Index(args, "--project")
	if idx < 0 || idx+1 >= len(args) || args[idx+1] != projectUUID {
		t.Fatalf("fake agy args missing --project %s: %q", projectUUID, args)
	}
	if slices.Contains(args[idx+1:], "--project") {
		t.Fatalf("fake agy args passed duplicate --project: %q", args)
	}
	if mIdx := slices.Index(args, "--model"); mIdx < 0 || mIdx+1 >= len(args) || args[mIdx+1] != "gemini-3.1-pro-high" {
		t.Fatalf("fake agy args missing --model: %q", args)
	}

	// Non-cloud job must not pass --project.
	if err := os.Remove(argsLog); err != nil {
		t.Fatal(err)
	}
	nonCloud, err := m.StartJob(StartRequest{
		Prompt:  "hello local",
		Cwd:     workDir,
		Timeout: time.Minute,
	})
	if err != nil {
		t.Fatalf("StartJob non-cloud failed: %v", err)
	}
	deferJobDone(t, m, nonCloud.ID)
	waitDeadline = time.Now().Add(10 * time.Second)
	for time.Now().Before(waitDeadline) {
		if _, err := os.Stat(argsLog); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	raw, err = os.ReadFile(argsLog)
	if err != nil {
		t.Fatalf("read non-cloud fake agy args log: %v", err)
	}
	nonCloudArgs := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
	if slices.Contains(nonCloudArgs, "--project") {
		t.Fatalf("non-cloud job must not pass --project: %q", nonCloudArgs)
	}
}
