package backup

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nanocloud-io/nanocloud/internal/backup/backuptest"
	"github.com/nanocloud-io/nanocloud/internal/metadata"
)

// captureLog sends the standard logger, which slog's default handler also
// uses, to a canary surface for the rest of the test.
func captureLog(t *testing.T, c *backuptest.Canary) {
	t.Helper()
	prev := log.Writer()
	log.SetOutput(c.Writer("log"))
	t.Cleanup(func() { log.SetOutput(prev) })
}

// withoutKeysField returns backups.json minus its keys section, the one
// place a secret is allowed to sit, and checks that the section does hold it:
// otherwise a store that stopped persisting keys would pass.
func withoutKeysField(t *testing.T, path string, mustHold ...string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]json.RawMessage
	if err = json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	for _, v := range mustHold {
		if !bytes.Contains(doc["keys"], []byte(base64.StdEncoding.EncodeToString([]byte(v)))) {
			t.Fatalf("keys section does not hold the planted value, so this test proves nothing:\n%s", doc["keys"])
		}
	}
	delete(doc, "keys")
	out, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestSecretsCanary_BackupsJSONKeepsKeysInTheirOwnField(t *testing.T) {
	c := backuptest.New(t)
	captureLog(t, c)
	s := openStore(t)
	s3 := c.Plant("s3-secret-key")
	if err := s.Update(func(st *State) error {
		st.Keys = map[string]secret{"s3": secret(s3)}
		st.Policies = map[string]json.RawMessage{"vm/web": json.RawMessage(`{"paused":false}`)}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// Signing creates the daemon's own key, which the test did not choose.
	if _, err := s.Sign([]byte("{}")); err != nil {
		t.Fatal(err)
	}
	st, err := s.Load()
	if err != nil {
		t.Fatal(err)
	}
	c.Watch("signing-key", st.Keys[signingKeyName])

	path := s.file.Path()
	c.Capture("backups.json outside keys", withoutKeysField(t, path, s3, string(st.Keys[signingKeyName])))
	c.CaptureDir(filepath.Dir(path), filepath.Base(path))
	c.Check()
}

func TestSecretsCanary_StateAndErrorsNeverPrintAKey(t *testing.T) {
	c := backuptest.New(t)
	s := openStore(t)
	s3 := c.Plant("s3-secret-key")
	if err := s.Update(func(st *State) error {
		st.Keys = map[string]secret{"s3": secret(s3)}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	st, err := s.Load()
	if err != nil {
		t.Fatal(err)
	}
	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%d"} {
		c.CaptureString("fmt "+verb, fmt.Sprintf(verb, st)+fmt.Sprintf(verb, st.Keys)+fmt.Sprintf(verb, s))
	}
	for name, v := range map[string]any{"State": st, "Keys": st.Keys} {
		b, merr := json.Marshal(v)
		if merr != nil {
			t.Fatal(merr)
		}
		c.Capture("json "+name, b)
	}

	// A keys section that does not decode must not echo what is in it.
	bad := filepath.Join(t.TempDir(), "backups.json")
	if err = os.WriteFile(bad, []byte(`{"box_id":"b-111111","keys":{"s3":"`+s3+`"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = Open(bad)
	if err == nil {
		t.Fatal("Open accepted a keys section that is not base64")
	}
	c.CaptureString("Open error", err.Error())
	c.Check()
}

func TestSecretsCanary_ManifestAndSignatureCarryNoSecret(t *testing.T) {
	c := backuptest.New(t)
	captureLog(t, c)
	pw := c.Plant("db-password")
	admin := c.Plant("db-admin-key")

	e := serviceVMEntry()
	e.CloudInit.RunCmd = []string{"psql -c \"ALTER USER app PASSWORD '" + pw + "'\""}
	// A script written to the guest may carry the value encoded.
	e.CloudInit.WriteFiles = []metadata.WriteFile{{Path: "/opt/install.sh",
		Content: "echo " + base64.StdEncoding.EncodeToString([]byte("x"+pw)) + " | base64 -d"}}
	vm := vmManifest()
	vm.Spec = Spec{VMSpec: SanitizeVM(e, "default")}

	params := []Param{{ID: "database"}, {ID: "password", Secret: true}, {ID: "admin_key", Generate: true}}
	svc := serviceManifest()
	svc.Spec = Spec{ServiceSpec: &ServiceSpec{Recipe: "postgres", Params: SanitizeParams(params,
		map[string]string{"database": "app", "password": pw, "admin_key": admin, "stray": pw})}}

	s := openStore(t)
	pub, err := s.PublicKey()
	if err != nil {
		t.Fatal(err)
	}
	for name, m := range map[string]Manifest{"vm": vm, "service": svc} {
		data := encodeOrFail(t, m)
		sig, serr := s.Sign(data)
		if serr != nil {
			t.Fatal(serr)
		}
		c.Capture(name+" manifest.json", data)
		c.Capture(name+" manifest.sig", sig)
		c.CaptureString(name+" manifest fmt", fmt.Sprintf("%+v %#v", m, m))

		// Both refusals are shown to the user, so their text is a surface.
		_, e1 := Check(pub, append(data, ' '), sig, manifestKey(t, m))
		_, e2 := Check(pub, data, sig, "elsewhere/"+manifestKey(t, m))
		c.CaptureString(name+" Check errors", fmt.Sprint(e1, e2))
	}
	c.Check()
}

func TestSecretsCanary_FolderErrorsAreRedactedAtTheBoundary(t *testing.T) {
	c := backuptest.New(t)
	captureLog(t, c)
	f, root := newTestFolder(t)
	secretKey := c.Plant("s3-secret-key")
	r := NewRedactor([]byte(secretKey))

	key, err := NewKey(testBox, "vm", "web", testID, "vda.qcow2")
	if err != nil {
		t.Fatal(err)
	}
	// The source is a tool that echoes the credential it was given, and the
	// URL form is how an HTTP client would show it.
	echo := fmt.Errorf("dump: rejected key %s at https://AKIAEXAMPLE:%s@s3.example.com/b?secret=%s", secretKey, secretKey, secretKey)
	_, err = f.Put(context.Background(), key, &failingReader{err: echo})
	if err == nil || !strings.Contains(err.Error(), secretKey) {
		t.Fatalf("the simulated tool did not leak through Put (%v), so this test proves nothing", err)
	}
	c.CaptureString("redacted Put error", r.Error(err).Error())

	other, kerr := NewKey(testBox, "vm", "web", testID, "vdb.qcow2")
	if kerr != nil {
		t.Fatal(kerr)
	}
	_, gerr := f.Get(context.Background(), other)
	if !errors.Is(gerr, ErrNotFound) {
		t.Fatalf("Get of a missing object = %v", gerr)
	}
	c.CaptureString("Get error", r.Error(gerr).Error())
	c.CaptureDir(root) // a failed upload must leave nothing behind either
	c.Check()
}
