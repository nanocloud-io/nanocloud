package backup

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

func TestStore_RefusesNewerSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "backups.json")
	newer := []byte(`{"schema_version": 2, "box_id": "b-4c1e9a", "policies": {"service/db": {"paused": true}}}`)
	if err := os.WriteFile(path, newer, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(path); !errors.Is(err, ErrSchemaTooNew) {
		t.Fatalf("Open = %v, want ErrSchemaTooNew", err)
	}
	if got, _ := os.ReadFile(path); string(got) != string(newer) {
		t.Errorf("a refused file was rewritten:\n%s", got)
	}
}

func TestStore_FileIsPrivate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "backups.json")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Update(func(st *State) error {
		st.Keys = map[string]secret{"signing": secret("k")}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("backups.json is %v, want 0600", fi.Mode().Perm())
	}
	if _, err := os.Stat(path + ".lock"); err != nil {
		t.Errorf("no flock sidecar: %v", err)
	}
}

func TestStore_BoxIDIsStable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "backups.json")
	first, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`^b-[0-9a-f]{6}$`).MatchString(first.BoxID()) {
		t.Fatalf("box id %q, want b-<6 hex>", first.BoxID())
	}
	if err = first.Update(func(st *State) error {
		st.Policies = map[string]json.RawMessage{"service/db": json.RawMessage(`{}`)}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	again, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if again.BoxID() != first.BoxID() {
		t.Errorf("box id changed on reopen: %q → %q", first.BoxID(), again.BoxID())
	}
}

func TestStore_KeysRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "backups.json")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Update(func(st *State) error {
		st.Keys = map[string]secret{"signing": secret("hunter2")}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	st, err := s.Load()
	if err != nil {
		t.Fatal(err)
	}
	if string(st.Keys["signing"]) != "hunter2" {
		t.Errorf("key read back as %q, want the bytes written", []byte(st.Keys["signing"]))
	}
}
