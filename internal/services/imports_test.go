package services

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Only the file that adapts the manager to the backup runner may know the
// backup package. The service view, list and recipes must not: what a service
// says about its backups is added by the API around it.
func TestServicesPackage_OnlyTheBackupAdapterImportsBackup(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil || len(files) == 0 {
		t.Fatalf("no source files (%v)", err)
	}
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") || name == "manager_backup.go" {
			continue
		}
		src, rerr := os.ReadFile(name)
		if rerr != nil {
			t.Fatal(rerr)
		}
		f, perr := parser.ParseFile(token.NewFileSet(), name, src, parser.ImportsOnly)
		if perr != nil {
			t.Fatal(perr)
		}
		for _, imp := range f.Imports {
			if strings.HasSuffix(strings.Trim(imp.Path.Value, `"`), "/internal/backup") {
				t.Errorf("%s imports the backup package", name)
			}
		}
	}
}
