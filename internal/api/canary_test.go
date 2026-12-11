package api_test

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/nanocloud-io/nanocloud/internal/api"
	"github.com/nanocloud-io/nanocloud/internal/backup"
	"github.com/nanocloud-io/nanocloud/internal/backup/backuptest"
	"github.com/nanocloud-io/nanocloud/internal/install"
	"github.com/nanocloud-io/nanocloud/internal/services"
)

// flaky is a desk that fails a save or a delete when told to, with whatever
// words the test gives it: a destination's own error is the one thing the
// daemon cannot control.
type flaky struct {
	*backup.Desk
	setErr, removeErr, deleteErr error
}

func (w *flaky) RemovePolicy(kind, name string) error {
	if w.removeErr != nil {
		return w.removeErr
	}
	return w.Desk.RemovePolicy(kind, name)
}

func (w *flaky) Forget(kind, name string) error {
	if w.removeErr != nil {
		return w.removeErr
	}
	return w.Desk.Forget(kind, name)
}

func (w *flaky) SetPolicy(kind, name string, p backup.Policy) (backup.PolicyView, error) {
	if w.setErr != nil {
		return backup.PolicyView{}, w.setErr
	}
	return w.Desk.SetPolicy(kind, name, p)
}

func (w *flaky) DeleteSubject(ctx context.Context, kind, name string) (backup.DeleteResult, error) {
	if w.deleteErr != nil {
		return backup.DeleteResult{}, w.deleteErr
	}
	return w.Desk.DeleteSubject(ctx, kind, name)
}

// logTee keeps a copy of what is logged, so a test can tell that a line it
// means to scrub was written at all.
type logTee struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *logTee) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logTee) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// canaryRun is one fixture under the canary: what was planted in it, and a
// way to send a request and keep everything it answered.
type canaryRun struct {
	t   *testing.T
	c   *backuptest.Canary
	f   backupFixture
	tag string
	svc *services.Store
	// params are the database service's, kept for after it is deleted.
	params map[string]string
	// guest scrubs what a service's guest says back with the service's own
	// secrets, as the services manager does before an error reaches the runner.
	guest *backup.Redactor

	dbPassword, vmPassword, s3Key, credential, sent string
}

// plantStoreKey writes a credential into backups.json's keys, the way a
// destination type that needs one will.
func plantStoreKey(t *testing.T, path, name, value string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	doc := map[string]json.RawMessage{}
	keys := map[string][]byte{}
	if err = json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	if raw, ok := doc["keys"]; ok {
		if err = json.Unmarshal(raw, &keys); err != nil {
			t.Fatal(err)
		}
	}
	keys[name] = []byte(value)
	if doc["keys"], err = json.Marshal(keys); err != nil {
		t.Fatal(err)
	}
	out, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, out, 0o600); err != nil {
		t.Fatal(err)
	}
}

// armCanary plants a secret in every place the daemon holds one: a service's
// password and keys, a destination's credential, the signing key, the daemon's
// SSH key, an API token, a session and the login.
func armCanary(t *testing.T, c *backuptest.Canary, f backupFixture, tag string) *canaryRun {
	t.Helper()
	r := &canaryRun{t: t, c: c, f: f, tag: tag, svc: services.NewStore(filepath.Join(f.dir, "services.json"))}
	r.dbPassword, r.vmPassword = c.Plant(tag+" database password"), c.Plant(tag+" service console password")
	r.s3Key, r.credential = c.Plant(tag+" s3 secret key"), c.Plant(tag+" destination credential")
	r.sent = c.Plant(tag + " secret sent in a request")
	r.guest = backup.NewRedactor([]byte(r.dbPassword), []byte(r.s3Key))

	for name, fn := range map[string]func(*services.Instance){
		"db": func(i *services.Instance) {
			i.Params = map[string]string{"database": "app", "user": "app", "password": r.dbPassword}
			i.VMPassword = r.vmPassword
		},
		"files": func(i *services.Instance) {
			i.Params = map[string]string{"access_key": "AKIAEXAMPLE", "secret_key": r.s3Key}
		},
	} {
		if err := r.svc.Update(name, fn); err != nil {
			t.Fatal(err)
		}
	}
	inst, err := r.svc.Get("db")
	if err != nil {
		t.Fatal(err)
	}
	r.params = inst.Params
	plantStoreKey(t, filepath.Join(f.dir, "backups.json"), "dest/nas/secret_key", r.credential)
	if _, err = f.store.Sign([]byte("{}")); err != nil {
		t.Fatal(err)
	}
	st, err := f.store.Load()
	if err != nil || len(st.Keys) < 2 {
		t.Fatalf("keys to plant: %d (%v)", len(st.Keys), err)
	}
	for name, k := range st.Keys {
		c.Watch(tag+" backups.json key "+name, []byte(k))
	}

	c.Watch(tag+" api token", []byte(strings.TrimPrefix(f.bearer, "Authorization: Bearer ")))
	c.Watch(tag+" login password", []byte(testPassword))
	for _, line := range strings.Split(f.session, "\n") {
		if _, v, ok := strings.Cut(line, ": "); ok {
			c.Watch(tag+" session", []byte(strings.TrimPrefix(v, "nanocloud_session=")))
		}
	}
	pem, err := os.ReadFile(filepath.Join(f.dir, "service_ed25519"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(pem)), "\n")
	c.Watch(tag+" daemon ssh key", []byte(lines[len(lines)/2]))
	return r
}

// call sends a request and keeps everything that came back: the body and
// every header.
func (r *canaryRun) call(label string, session bool, method, path, body string) *httptest.ResponseRecorder {
	r.t.Helper()
	rec := r.f.as(session, method, path, body)
	r.keep(label, rec)
	return rec
}

func (r *canaryRun) keep(label string, rec *httptest.ResponseRecorder) {
	label = r.tag + " " + label
	r.c.Capture(label, rec.Body.Bytes())
	r.c.CaptureString(label+" headers", headerText(rec))
}

// headerText is every header of an answer, name and value.
func headerText(rec *httptest.ResponseRecorder) string {
	var h strings.Builder
	for k, v := range rec.Header() {
		h.WriteString(k + ": " + strings.Join(v, ",") + "\n")
	}
	return h.String()
}

// service sends a request whose answer is a service or a list of them. A
// service's own credentials (its console password, the connection strings and
// files it is built from) are what that page is for, so those fields are left
// out; everything else on it, such as the backup summary, is read.
func (r *canaryRun) service(label string, session bool, method, path, body string) *httptest.ResponseRecorder {
	r.t.Helper()
	rec := r.f.as(session, method, path, body)
	r.keepService(label, rec)
	return rec
}

// keepService is keep for a service's answer.
func (r *canaryRun) keepService(label string, rec *httptest.ResponseRecorder) {
	r.t.Helper()
	var v any
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
		r.t.Fatalf("%s = %d %s", label, rec.Code, rec.Body)
	}
	var strip func(any)
	strip = func(n any) {
		switch n := n.(type) {
		case map[string]any:
			for _, k := range []string{"outputs", "files", "vm_password"} {
				delete(n, k)
			}
			for _, c := range n {
				strip(c)
			}
		case []any:
			for _, c := range n {
				strip(c)
			}
		}
	}
	strip(v)
	b, _ := json.Marshal(v) //nolint:errcheck // decoded JSON marshals
	r.c.Capture(r.tag+" "+label, b)
	r.c.CaptureString(r.tag+" "+label+" headers", headerText(rec))
}

// job starts a request that answers 202 with a job, waits for it to end, and
// returns the job.
func (r *canaryRun) job(label string, session bool, method, path, body string) backup.Job {
	r.t.Helper()
	rec := r.call(label, session, method, path, body)
	var b struct {
		Job string `json:"job"`
	}
	if rec.Code != http.StatusAccepted || json.Unmarshal(rec.Body.Bytes(), &b) != nil {
		r.t.Fatalf("%s = %d %s", label, rec.Code, rec.Body)
	}
	return r.f.finished(r.t, b.Job)
}

// backUpAs runs a backup of a service through the routes, as a token, and
// returns its id.
func (r *canaryRun) backUp(name string) string {
	r.t.Helper()
	j := r.job("back up "+name, false, http.MethodPost, "/backups/service/"+name, "")
	if j.State != backup.JobSucceeded || j.BackupID == "" {
		r.t.Fatalf("backup of %s = %+v", name, j)
	}
	return j.BackupID
}

// doctor is the line `nanocloud doctor` prints about backups.
func (r *canaryRun) doctor() {
	c := install.BackupsCheck(filepath.Join(r.f.dir, "backups.json"))
	r.c.CaptureString(r.tag+" doctor", c.Name+"|"+c.Message+"|"+c.Remedy)
}

// settle ends the run: it reads every surface that is not an answer to a
// request, so that a secret that went somewhere quiet is found too.
func (r *canaryRun) settle() {
	t, c, f := r.t, r.c, r.f
	t.Helper()
	evs, _ := f.events.Since(0, 1000)
	b, _ := json.Marshal(evs) //nolint:errcheck // plain structs marshal
	c.Capture(r.tag+" events", b)

	// What the guests were asked, and the commands the recipes would send.
	c.CaptureString(r.tag+" argv dumper", f.dumper.all())
	c.CaptureString(r.tag+" argv restorer", f.rs.all())
	c.CaptureString(r.tag+" argv replacer", f.rp.all())
	for _, id := range []string{"postgres", "mysql"} {
		rec, ok := services.RecipeByID(id)
		if !ok || rec.Backup == nil {
			t.Fatalf("recipe %s has no backup block", id)
		}
		for _, text := range []string{rec.Backup.Dump, rec.Backup.Restore, rec.Backup.RestoreCopy, rec.Backup.DropCopy,
			rec.Backup.Count, rec.Backup.Free, rec.Backup.Includes, rec.Backup.Excludes} {
			cmd, err := rec.RenderBackup(text, r.params, "app_restored_1202_ab12cd34ef56")
			if err != nil {
				t.Fatal(err)
			}
			c.CaptureString(r.tag+" argv "+id, cmd)
		}
	}

	// Every file under the destination, by name and by content.
	objs, err := f.mem.List(context.Background(), mustPrefixAll(t, f))
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range objs {
		p, _ := o.Key.Path() //nolint:errcheck // the destination listed it
		c.CaptureString(r.tag+" destination", p+"\n")
		rc, gerr := f.mem.Get(context.Background(), o.Key)
		if gerr != nil {
			t.Fatal(gerr)
		}
		data, rerr := io.ReadAll(rc)
		_ = rc.Close() //nolint:errcheck // an in-memory reader
		if rerr != nil {
			t.Fatal(rerr)
		}
		c.Capture(r.tag+" destination "+p, data)
	}

	// The daemon's own files. Three are meant to hold a secret and are read
	// by what they must hold: services.json, backups.json's keys and the
	// daemon's SSH key. Settings and staging hold none; auth.json holds hashes.
	c.CaptureDir(f.dir, "services.json", "service_ed25519", "backups.json")
	c.Capture(r.tag+" backups.json without its keys", withoutKeys(t, filepath.Join(f.dir, "backups.json")))
	auth, err := os.ReadFile(f.authFile)
	if err != nil {
		t.Fatal(err)
	}
	c.Capture(r.tag+" auth.json", auth)
	r.doctor()
}

func mustPrefixAll(t *testing.T, f backupFixture) backup.ObjectPrefix {
	t.Helper()
	p, err := backup.NewPrefix(f.store.BoxID(), "", "")
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// withoutKeys is backups.json minus the one section that holds secrets.
func withoutKeys(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	doc := map[string]json.RawMessage{}
	if err = json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	if _, ok := doc["keys"]; !ok {
		t.Fatal("backups.json has no keys section: nothing was planted in it")
	}
	delete(doc, "keys")
	out, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// Every secret the daemon holds is planted, a realistic run drives the real
// routes, and every place something can come out is read. A hit anywhere
// outside the files that are meant to hold the secret fails the test, and the
// hit names the secret and where it surfaced.
func TestSecretsCanary(t *testing.T) {
	c := backuptest.New(t)
	prev := log.Writer()
	logged := &logTee{}
	log.SetOutput(io.MultiWriter(c.Writer("log"), logged))
	t.Cleanup(func() { log.SetOutput(prev) })

	f := newBackupFixture(t, localDisk)
	r := armCanary(t, c, f, "a")
	nas := t.TempDir()

	// Destinations: a credential sent to a folder, one added, tested, edited.
	r.call("add with a credential", true, http.MethodPost, "/backups/destinations",
		`{"name":"nas","type":"folder","path":"`+nas+`","secret_key":"`+r.sent+`"}`)
	r.call("add", true, http.MethodPost, "/backups/destinations", folderBody("nas", nas))
	r.call("test", true, http.MethodPost, "/backups/destinations/test", `{"name":"nas"}`)
	r.call("edit", true, http.MethodPatch, "/backups/destinations/nas", `{"path":"`+nas+`","secret":"`+r.sent+`"}`)
	r.call("token add", false, http.MethodPost, "/backups/destinations", folderBody("tok", nas))
	r.call("destinations", false, http.MethodGet, "/backups/destinations", "")

	// A schedule, then a backup, a verification and every listing.
	r.call("proposal", false, http.MethodGet, "/backups/proposal?recipe=postgres", "")
	r.call("preview", false, http.MethodPost, "/backups/policy-preview", `{"when":{"every":"day","at":"04:00"}}`)
	r.call("policy", true, http.MethodPut, "/backups/service/db/policy", nightlyBody("this-disk"))
	r.call("pause", true, http.MethodPost, "/backups/service/db/policy/pause", `{"paused":true}`)
	r.call("policies", false, http.MethodGet, "/backups/policies", "")
	// Postgres dumps describe themselves from the service's real params.
	f.dumper.spec = func(service string) backup.ServiceSpec {
		inst, err := r.svc.Get(service)
		if err != nil {
			t.Error(err)
			return backup.ServiceSpec{}
		}
		rec, _ := services.RecipeByID(inst.Recipe)
		return backup.ServiceSpec{Recipe: inst.Recipe, Size: inst.Size, Params: rec.BackupParams(inst.Params)}
	}
	id := r.backUp("db")
	r.job("verify", false, http.MethodPost, "/backups/service/db/"+id+"/verify", "")
	r.call("jobs", false, http.MethodGet, "/backups/jobs", "")
	r.call("overview", false, http.MethodGet, "/backups", "")
	r.call("list", false, http.MethodGet, "/backups/service/db", "")
	r.service("services", true, http.MethodGet, "/services", "")
	r.service("service", true, http.MethodGet, "/services/db", "")

	// Restores: as a copy, in place and undone.
	cp := r.job("restore as a copy", false, http.MethodPost, "/backups/service/db/"+id+"/restore", `{"mode":"copy"}`)
	r.call("drop the copy", true, http.MethodDelete, "/backups/service/db/copies/"+cp.Copy, "")
	r.job("replace", false, http.MethodPost, "/backups/service/db/"+id+"/restore", `{"mode":"replace"}`)
	r.job("undo", false, http.MethodPost, "/backups/service/db/undo-restore", "")
	r.call("a secret as the mode", false, http.MethodPost, "/backups/service/db/"+id+"/restore", `{"mode":"`+r.sent+`"}`)

	// Tools that echo what they were given: a guest that quotes its password
	// and the box's signing key, once failing a restore and once a night.
	st, err := f.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	echo := func(base error) error {
		var key string
		for name, k := range st.Keys {
			if !strings.HasPrefix(name, "dest/") {
				key = hex.EncodeToString([]byte(k))
			}
		}
		return r.guest.Error(fmt.Errorf("%w: FATAL: password %s for access key %s rejected (box key %s, dest %s)",
			base, r.dbPassword, r.s3Key, key, r.credential))
	}
	f.rp.fail(echo(backup.ErrRestoredWithWarnings))
	if j := r.job("replace with warnings", false, http.MethodPost, "/backups/service/db/"+id+"/restore", `{"mode":"replace"}`); j.State != backup.JobSucceeded || j.Note == "" {
		t.Fatalf("job = %+v", j)
	}
	f.rp.fail(echo(errors.New("psql")))
	r.job("replace that fails", false, http.MethodPost, "/backups/service/db/"+id+"/restore", `{"mode":"replace"}`)
	f.dumper.fail(echo(errors.New("pg_dump")))
	if j := r.job("a failing night", false, http.MethodPost, "/backups/service/db2", ""); j.State != backup.JobFailed {
		t.Fatalf("job = %+v", j)
	}
	r.call("list after", false, http.MethodGet, "/backups/service/db2", "")
	r.call("jobs after", false, http.MethodGet, "/backups/jobs", "")

	// Settings are read and written, and hold nothing of backups.
	r.call("settings", true, http.MethodPatch, "/settings", `{"self_healing":true}`)
	r.call("read settings", false, http.MethodGet, "/settings", "")

	// ran stays false when the subtest skips for want of libvirt.
	ran := false
	t.Run("a service is created and deleted", func(t *testing.T) { canaryLifecycle(t, c); ran = true })
	// These lines quote a destination's words; they must have been written,
	// or the scrubbing above was never tried.
	for _, line := range []string{"was not saved: destination said: credential [redacted] refused",
		"backups: destination said: credential [redacted] refused",
		"was not forgotten: destination said: credential [redacted] refused",
		"deleting the backups of deleted service \"db2\": destination said: credential [redacted] refused"} {
		if ran && !strings.Contains(logged.String(), line) {
			t.Errorf("the log does not hold %q:\n%s", line, logged)
		}
	}

	r.settle()
	c.Check()
}

// canaryLifecycle is the half that needs libvirt: creating a service with the
// schedule it was offered, and deleting one with its backups.
func canaryLifecycle(t *testing.T, c *backuptest.Canary) {
	var fl *flaky
	f := newBackupFixtureWith(t, localDisk, nil, libvirtManager(t), func(d *backup.Desk) api.Backups {
		fl = &flaky{Desk: d}
		return fl
	})
	r := armCanary(t, c, f, "b")

	r.call("proposal", false, http.MethodGet, "/backups/proposal?recipe=postgres", "")
	body := func(name, dest string) string {
		return `{"name":"` + name + `","recipe":"postgres","size":"small","backup":` + nightlyBody(dest) + `}`
	}
	r.call("token creates with a schedule", false, http.MethodPost, "/services", body("w1", "this-disk"))
	r.call("create to a secret destination", true, http.MethodPost, "/services", body("w1", r.sent))
	rec := f.createService(t, true, "w1", "postgres", chosen("this-disk"))
	r.keepService("create", rec)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("create = %d %s", rec.Code, rec.Body)
	}
	// The password the daemon generated for it is one more thing to look for.
	made, err := r.svc.Get("w1")
	if err != nil {
		t.Fatal(err)
	}
	c.Watch("b generated password", []byte(made.Params["password"]))
	c.Watch("b generated console password", []byte(made.VMPassword))

	// A destination that fails the save after the service is made.
	fl.setErr = fmt.Errorf("destination said: credential %s refused", r.credential)
	rec = f.createService(t, true, "w2", "postgres", chosen("this-disk"))
	r.keepService("create with a failing save", rec)
	if rec.Code != http.StatusAccepted || !strings.Contains(rec.Body.String(), "backup_error") {
		t.Fatalf("create = %d %s", rec.Code, rec.Body)
	}
	// The same failure on the route that saves one, which answers without it.
	r.call("save that fails", true, http.MethodPut, "/backups/service/db/policy", nightlyBody("this-disk"))
	fl.setErr = nil

	// A schedule that cannot be removed along with its deleted service.
	fl.removeErr = fmt.Errorf("destination said: credential %s refused", r.credential)
	r.call("delete whose schedule stays", true, http.MethodDelete, "/services/w2", "")
	fl.removeErr = nil

	f.backUpDirect(t, "db")
	f.backUpDirect(t, "db2")
	r.call("policy", true, http.MethodPut, "/backups/service/db/policy", nightlyBody("this-disk"))
	// A delete whose backups cannot all go, and the words that come with it.
	fl.deleteErr = fmt.Errorf("destination said: credential %s refused", r.credential)
	r.call("delete with a failing destination", true, http.MethodDelete, "/services/db2", `{"delete_backups":true,"confirm":"db2"}`)
	fl.deleteErr = nil
	r.call("token delete with the tick", false, http.MethodDelete, "/services/db", `{"delete_backups":true,"confirm":"db"}`)
	r.call("delete with a secret as the name", true, http.MethodDelete, "/services/db", `{"delete_backups":true,"confirm":"`+r.sent+`"}`)
	rec = r.call("delete with the tick", true, http.MethodDelete, "/services/db", `{"delete_backups":true,"confirm":"db"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete = %d %s", rec.Code, rec.Body)
	}
	r.call("overview", false, http.MethodGet, "/backups", "")
	r.service("services", true, http.MethodGet, "/services", "")
	r.settle()
}

// A canary that cannot see is worse than none: a secret logged, in any of the
// shapes it takes on the way out, must be reported.
func TestSecretsCanary_DetectsAPlantedLeak(t *testing.T) {
	c := backuptest.New(t)
	prev := log.Writer()
	log.SetOutput(c.Writer("log"))
	t.Cleanup(func() { log.SetOutput(prev) })

	raw, hexed, b64 := c.Plant("raw"), c.Plant("hex"), c.Plant("base64")
	c.Plant("never logged")
	log.Printf("connect failed: %s", raw)
	log.Printf("key=%x", hexed)
	log.Printf("blob %s", base64.StdEncoding.EncodeToString([]byte("prefix:"+b64)))

	var got []string
	for _, l := range c.Leaks() {
		got = append(got, l.Secret+" in "+l.Surface)
	}
	sort.Strings(got)
	if want := []string{"base64 in log", "hex in log", "raw in log"}; !slices.Equal(got, want) {
		t.Fatalf("leaks = %v, want %v", got, want)
	}
}
