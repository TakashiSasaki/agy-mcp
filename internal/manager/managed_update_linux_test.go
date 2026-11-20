package manager

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/tphakala/agy-mcp/v2/internal/jobstore"
)

// Removing the active-conversation check runs the cutover during a turn;
// removing the admission lock lets the child take the same lock.
func TestGuardCloudWatchdogProtectsManagedUpdate(t *testing.T) {
	flock, err := exec.LookPath("flock")
	if err != nil {
		t.Skip("flock unavailable")
	}
	m, db := testCloudWorker(t)
	marker := filepath.Join(t.TempDir(), "ran")
	script := filepath.Join(t.TempDir(), "check.sh")
	body := "#!/bin/sh\nif \"$1\" -n \"$2\" true; then exit 2; fi\nprintf done > \"$3\"\n"
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	args := []string{script, flock, filepath.Join(m.cloudDir(), "admission.lock"), marker}
	if _, err := db.Exec("INSERT INTO conversation_summaries (conversation_id, status, not_fully_idle) VALUES ('ongoing', 'RUNNING', 1)"); err != nil {
		t.Fatal(err)
	}
	if err := m.GuardCloudWatchdog(t.Context(), args); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("cutover ran with an active conversation: %v", err)
	}
	if _, err := db.Exec("UPDATE conversation_summaries SET status='IDLE', not_fully_idle=0"); err != nil {
		t.Fatal(err)
	}
	if err := m.GuardCloudWatchdog(t.Context(), args); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(marker); err != nil || string(b) != "done" {
		t.Fatalf("idle cutover did not hold admission lock: %q %v", b, err)
	}
}

func TestGuardCloudWatchdogDefersForLiveSupervisor(t *testing.T) {
	m, _ := testCloudWorker(t)
	ticks, ok := readStartTimeTicks(os.Getpid())
	if !ok || readBootID() == "" {
		t.Skip("process identity unavailable")
	}
	if _, err := m.store.Create(jobstore.Meta{ID: "live-job", PID: os.Getpid(), StartTimeTicks: ticks, BootID: readBootID()}); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(t.TempDir(), "ran")
	if err := m.GuardCloudWatchdog(t.Context(), []string{"/bin/sh", "-c", "printf done > \"$1\"", "guard-test", marker}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("cutover ran while a supervisor was alive: %v", err)
	}
}
