//go:build !windows

package manager

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tphakala/agy-mcp/v2/internal/config"
)

// A cache keyed by the stable symlink would accept the replacement without a
// version probe, including when the replacement is too old.
func TestManagedAGYRechecksChangedSymlink(t *testing.T) {
	root := canonicalProjectTestRoot(t)
	old := filepath.Join(root, "old")
	replacement := filepath.Join(root, "replacement")
	for _, name := range []string{old, replacement} {
		if err := os.WriteFile(name, []byte("fixture"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(root, "current")
	if err := os.Symlink(old, link); err != nil {
		t.Fatal(err)
	}
	m := New(config.Config{AgyPath: link, StateDir: t.TempDir(), MaxConcurrency: 1})
	calls := 0
	m.readAgyVersion = func(_ context.Context, p string) (string, error) {
		calls++
		if p == replacement {
			return "1.0.0", nil
		}
		return "1.5.4", nil
	}
	if got, err := m.agyBinaryChecked(t.Context()); err != nil || got != old {
		t.Fatalf("initial: %s %v", got, err)
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(replacement, link); err != nil {
		t.Fatal(err)
	}
	if _, err := m.agyBinaryChecked(t.Context()); err == nil || !strings.Contains(err.Error(), "1.0.0") {
		t.Fatalf("replacement was not checked: %v", err)
	}
	if calls != 2 {
		t.Fatalf("version probes = %d, want 2", calls)
	}
}
