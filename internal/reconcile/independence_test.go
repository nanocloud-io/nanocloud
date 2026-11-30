package reconcile

import (
	"os/exec"
	"strings"
	"testing"
)

// The loop is the single owner of VM power state and must stay responsive
// after a power cut, so it never learns about backups and never waits for one.
// The dependency is what would let someone make it do both, so it is pinned
// here, through every package it imports.
func TestReconcile_HasNoBackupDependency(t *testing.T) {
	out, err := exec.Command("go", "list", "-deps", ".").CombinedOutput()
	if err != nil {
		t.Fatalf("go list: %v\n%s", err, out)
	}
	for _, pkg := range strings.Fields(string(out)) {
		if strings.HasSuffix(pkg, "/internal/backup") || strings.Contains(pkg, "/internal/backup/") {
			t.Fatalf("the reconcile loop depends on %s", pkg)
		}
	}
}
