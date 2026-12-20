package install

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nanocloud-io/nanocloud/internal/backup"
	"github.com/nanocloud-io/nanocloud/internal/backup/backuptest"
)

// writeBackups saves a backups.json through the real store, with a schedule
// for each subject and, for those with a status, how its last run went.
func writeBackups(t *testing.T, subjects map[string]*backup.StatusRecord) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "backups.json")
	st, err := backup.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	err = st.Update(func(s *backup.State) error {
		s.Policies, s.Status = map[string]backup.Policy{}, map[string]json.RawMessage{}
		for subject, rec := range subjects {
			s.Policies[subject] = backup.Proposed()
			if rec != nil {
				raw, merr := json.Marshal(rec)
				if merr != nil {
					return merr
				}
				s.Status[subject] = raw
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return path
}

func TestBackupsCheck_Wording(t *testing.T) {
	ok := func(at int64) *backup.StatusRecord { return &backup.StatusRecord{LastOKUnix: at, LastRunUnix: at} }
	failed := &backup.StatusRecord{LastOKUnix: 100, LastRunUnix: 200, LastFailedUnix: 200, Failures: 1, LastError: "disk full"}
	for name, tc := range map[string]struct {
		subjects map[string]*backup.StatusRecord
		want     string
		healthy  bool
	}{
		"all good":           {map[string]*backup.StatusRecord{"service/a": ok(5), "service/b": ok(6), "service/c": ok(7)}, "3 policies, last night all good", true},
		"one policy":         {map[string]*backup.StatusRecord{"service/a": ok(5)}, "1 policy, last night all good", true},
		"one failing":        {map[string]*backup.StatusRecord{"service/a": ok(5), "service/b": failed, "service/c": ok(7)}, "3 policies, 1 failing", false},
		"two failing":        {map[string]*backup.StatusRecord{"service/a": failed, "service/b": failed}, "2 policies, 2 failing", false},
		"failed then fixed":  {map[string]*backup.StatusRecord{"service/a": {LastFailedUnix: 100, LastOKUnix: 300, LastRunUnix: 300}}, "1 policy, last night all good", true},
		"nothing has run":    {map[string]*backup.StatusRecord{"service/a": nil, "service/b": nil}, "2 policies, none yet", true},
		"some have not run":  {map[string]*backup.StatusRecord{"service/a": ok(5), "service/b": nil}, "2 policies, last night all good", true},
		"no policies at all": {map[string]*backup.StatusRecord{}, "0 policies, none yet", true},
	} {
		t.Run(name, func(t *testing.T) {
			c := BackupsCheck(writeBackups(t, tc.subjects))
			if c.Name != "backups" || c.Message != tc.want || c.OK != tc.healthy || c.Required || c.Remedy != "" {
				t.Fatalf("check = %+v, want %q ok=%v, advisory and with no remedy", c, tc.want, tc.healthy)
			}
		})
	}
}

func TestBackupsCheck_OffWhenThereIsNoFile(t *testing.T) {
	dir := t.TempDir()
	c := BackupsCheck(filepath.Join(dir, "backups.json"))
	if c.Name != "backups" || c.Message != "backups are off" || !c.OK || c.Required {
		t.Fatalf("check = %+v", c)
	}
	// Looking must not create the file: doctor is read-only.
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatalf("the directory holds %v (%v)", entries, err)
	}
}

func TestBackupsCheck_UnreadableSaysSoWithoutQuotingIt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "backups.json")
	if err := os.WriteFile(path, []byte(`{"policies": NC-NOT-JSON`), 0o600); err != nil {
		t.Fatal(err)
	}
	c := BackupsCheck(path)
	if c.OK || c.Required || c.Message != "backups.json could not be read" {
		t.Fatalf("check = %+v", c)
	}
}

// The line is counts and nothing else: not a key, not a credential, not an
// error a run left, not a path or a name.
func TestBackupsCheck_NeverCarriesASecret(t *testing.T) {
	c := backuptest.New(t)
	key, cred := c.Plant("signing key"), c.Plant("destination credential")
	errText, name, path := c.Plant("last error"), c.Plant("subject name"), c.Plant("destination path")

	doc := map[string]any{
		"schema_version": 1, "box_id": "b-111111",
		"keys":         map[string][]byte{"ed25519": []byte(key), "dest/nas/secret_key": []byte(cred)},
		"destinations": map[string]any{"nas": map[string]any{"type": "folder", "path": "/mnt/" + path}},
		"policies":     map[string]any{"service/" + name: map[string]any{"enabled": true, "destination": "nas"}},
		"status": map[string]any{"service/" + name: map[string]any{
			"last_ok_unix": 1, "last_failed_unix": 2, "last_run_unix": 2, "failures": 1, "last_error": "FATAL password " + errText}},
	}
	b, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "backups.json")
	if err = os.WriteFile(file, b, 0o600); err != nil {
		t.Fatal(err)
	}

	line := BackupsCheck(file)
	if !strings.HasPrefix(line.Message, "1 policy, 1 failing") {
		t.Fatalf("the fixture is not the failing case: %+v", line)
	}
	c.CaptureString("doctor", line.Name+"|"+line.Message+"|"+line.Remedy)
	c.Check()
}
