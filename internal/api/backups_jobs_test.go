package api_test

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nanocloud-io/nanocloud/internal/backup"
	"github.com/nanocloud-io/nanocloud/internal/backup/backuptest"
)

// calls is every request a fake was given, worded as the command it stands in
// for would be, so a test can read what was asked of the guest.
type calls struct {
	mu   sync.Mutex
	list []string
}

func (c *calls) note(format string, args ...any) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.list = append(c.list, fmt.Sprintf(format, args...))
}

func (c *calls) all() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return strings.Join(c.list, "\n")
}

// fakeDumper stands in for the guests. It writes a little, then waits for
// release when held, so a job can be caught mid-run.
type fakeDumper struct {
	calls
	mu   sync.Mutex
	gate chan struct{}
	err  error
	text string
	// spec, when set, describes each dump instead of the fixed one.
	spec func(service string) backup.ServiceSpec
}

func newFakeDumper() *fakeDumper { return &fakeDumper{} }

func (d *fakeDumper) hold() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.gate = make(chan struct{})
}

func (d *fakeDumper) release() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.gate != nil {
		close(d.gate)
		d.gate = nil
	}
}

func (d *fakeDumper) fail(err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.err = err
}

// say makes later dumps write text, so one taken of the live database can be
// told from the backup that is being restored.
func (d *fakeDumper) say(text string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.text = text
}

func (d *fakeDumper) Dump(ctx context.Context, service string, w io.Writer) (backup.DumpInfo, error) {
	d.note("dump %s", service)
	d.mu.Lock()
	gate, err, text, spec := d.gate, d.err, d.text, d.spec
	d.mu.Unlock()
	if text == "" {
		text = "PGDMP-bytes"
	}
	if _, werr := io.WriteString(w, text); werr != nil {
		return backup.DumpInfo{}, werr
	}
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return backup.DumpInfo{}, ctx.Err()
		}
	}
	if err != nil {
		return backup.DumpInfo{}, err
	}
	info := backup.DumpInfo{File: "dump.pgdump",
		Spec:   backup.ServiceSpec{Recipe: "postgres", Size: "small", Params: map[string]string{"database": "app"}},
		Counts: &backup.Counts{Tables: 3, RowsEstimate: 120}}
	if spec != nil {
		info.Spec = spec(service)
	}
	return info, nil
}

// fakeRestorer is the guest's scratch databases: it keeps the names it was
// asked to create and to drop.
type fakeRestorer struct {
	calls
	mu      sync.Mutex
	copies  []string
	dropped []string
	// recipe is what every service reads as; empty means postgres.
	recipe string
}

func (f *fakeRestorer) Recipe(string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.recipe == "" {
		return "postgres", nil
	}
	return f.recipe, nil
}

func (f *fakeRestorer) setRecipe(r string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.recipe = r
}

func (f *fakeRestorer) Free(_ context.Context, service string) (int64, int64, error) {
	f.note("free %s", service)
	return 1 << 30, 1 << 20, nil
}
func (f *fakeRestorer) RestoreCopy(_ context.Context, service, db string, r io.Reader) error {
	f.note("restore-copy %s %s", service, db)
	f.mu.Lock()
	f.copies = append(f.copies, db)
	f.mu.Unlock()
	_, err := io.Copy(io.Discard, r)
	return err
}
func (f *fakeRestorer) Counts(_ context.Context, service, db string) (backup.Counts, error) {
	f.note("count %s %s", service, db)
	return backup.Counts{Tables: 3, RowsEstimate: 120}, nil
}
func (f *fakeRestorer) DropCopy(_ context.Context, service, db string) error {
	f.note("drop-copy %s %s", service, db)
	f.mu.Lock()
	f.dropped = append(f.dropped, db)
	f.mu.Unlock()
	return nil
}

// fakeReplacer is the live database: it keeps every dump put in its place.
type fakeReplacer struct {
	calls
	mu    sync.Mutex
	swaps bool
	err   error
	got   []string
}

func (f *fakeReplacer) Restore(_ context.Context, service string, r io.Reader) error {
	f.note("restore %s", service)
	b, err := io.ReadAll(r)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.got = append(f.got, string(b))
	return errors.Join(err, f.err)
}

func (f *fakeReplacer) Swaps(string) (bool, error) { return f.swaps, nil }

func (f *fakeReplacer) dumps() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.got...)
}

func (f *fakeReplacer) fail(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = err
}

type jobsBody struct {
	Jobs []backup.Job `json:"jobs"`
}

func (f backupFixture) jobs(t *testing.T) []backup.Job {
	t.Helper()
	rec := f.as(false, http.MethodGet, "/backups/jobs", "")
	var b jobsBody
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &b) != nil {
		t.Fatalf("jobs = %d %s", rec.Code, rec.Body)
	}
	return b.Jobs
}

// until polls the jobs until ok says so.
func (f backupFixture) until(t *testing.T, what string, ok func([]backup.Job) bool) []backup.Job {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if js := f.jobs(t); ok(js) {
			return js
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s; jobs = %+v", what, f.jobs(t))
	return nil
}

func settled(js []backup.Job) bool {
	for _, j := range js {
		if j.State == backup.JobQueued || j.State == backup.JobRunning {
			return false
		}
	}
	return len(js) > 0
}

// post sends a request that answers 202 and returns the job it started.
func (f backupFixture) post(t *testing.T, session bool, path, body string) string {
	t.Helper()
	rec := f.as(session, http.MethodPost, path, body)
	var b struct {
		Job string `json:"job"`
	}
	if rec.Code != http.StatusAccepted || json.Unmarshal(rec.Body.Bytes(), &b) != nil || !strings.HasPrefix(b.Job, "j-") {
		t.Fatalf("POST %s = %d %s", path, rec.Code, rec.Body)
	}
	return b.Job
}

// backUp takes a backup of the service and returns its id.
func (f backupFixture) backUp(t *testing.T, name string) string {
	t.Helper()
	id := f.post(t, false, "/backups/service/"+name, "")
	js := f.until(t, "the backup", settled)
	for _, j := range js {
		if j.ID == id {
			if j.State != backup.JobSucceeded || j.BackupID == "" {
				t.Fatalf("backup job = %+v", j)
			}
			return j.BackupID
		}
	}
	t.Fatalf("job %s is not listed", id)
	return ""
}

func TestBackupNow_Returns202AndQueues(t *testing.T) {
	f := newBackupFixture(t, localDisk)
	f.dumper.hold()

	first := f.post(t, false, "/backups/service/db", "") // a token may
	second := f.post(t, false, "/backups/service/db2", `{"destination":"this-disk"}`)
	js := f.until(t, "the first to run", func(js []backup.Job) bool {
		return len(js) == 2 && js[0].State == backup.JobRunning && js[0].Bytes > 0
	})
	if js[0].ID != first || js[1].ID != second || js[1].State != backup.JobQueued {
		t.Fatalf("jobs = %+v", js)
	}
	if j := js[0]; j.Action != backup.ActionBackup || j.Subject != "db" || j.Trigger != backup.TriggerManual || j.Step == "" || len(j.Steps) == 0 {
		t.Fatalf("the running job reads %+v", j)
	}

	// The same service again is "already running", in words.
	rec := f.as(false, http.MethodPost, "/backups/service/db", "")
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "already") {
		t.Fatalf("a second request for the same service = %d %s", rec.Code, rec.Body)
	}
	f.dumper.release()
	for _, j := range f.until(t, "both to finish", settled) {
		if j.State != backup.JobSucceeded {
			t.Fatalf("job = %+v", j)
		}
	}
}

func TestBackupNow_Refusals(t *testing.T) {
	f := newBackupFixture(t, localDisk)
	for name, tc := range map[string]struct {
		path, body string
		code       int
		text       string
	}{
		"no such service":         {"/backups/service/nope", "", 404, "no service"},
		"a recipe with no backup": {"/backups/service/files", "", 422, "cannot back up"},
		"a service not ready":     {"/backups/service/db3", "", 409, "isn't ready"},
		"a VM":                    {"/backups/vm/web", "", 422, "VM backups are not available"},
		"a bad name":              {"/backups/service/Bad_Name", "", 400, "not a valid"},
		"an unknown destination":  {"/backups/service/db", `{"destination":"nowhere"}`, 404, "no destination"},
		"an unknown field":        {"/backups/service/db", `{"keep":1}`, 400, "fields are destination"},
	} {
		rec := f.as(true, http.MethodPost, tc.path, tc.body)
		if rec.Code != tc.code || !strings.Contains(rec.Body.String(), tc.text) {
			t.Errorf("%s: %d %q, want %d containing %q", name, rec.Code, rec.Body.String(), tc.code, tc.text)
		}
	}
	f.mem.Unreachable(true)
	if rec := f.as(true, http.MethodPost, "/backups/service/db", ""); rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("a destination that cannot be reached = %d %s", rec.Code, rec.Body)
	}
	if js := f.jobs(t); len(js) != 0 {
		t.Errorf("refused requests queued %+v", js)
	}
}

func TestBackupNow_AFailureIsAJobNotAnError(t *testing.T) {
	f := newBackupFixture(t, localDisk)
	f.dumper.fail(errors.New("pg_dump: boom"))
	f.post(t, false, "/backups/service/db", "")
	js := f.until(t, "the failure", settled)
	if js[0].State != backup.JobFailed || !strings.Contains(js[0].Error, "boom") {
		t.Fatalf("job = %+v", js[0])
	}
}

type subjectsBody struct {
	Subjects []struct {
		backup.SubjectView
		Recipe     string `json:"recipe"`
		Backupable bool   `json:"backupable"`
		Reason     string `json:"reason"`
		Deleted    bool   `json:"deleted"`
	} `json:"subjects"`
	Destinations []backup.DestinationView `json:"destinations"`
	Jobs         []backup.Job             `json:"jobs"`
	Counts       map[string]int           `json:"counts"`
}

func TestBackupSubjects_ListsServicesWithABackupBlock(t *testing.T) {
	f := newBackupFixture(t, localDisk)
	id := f.backUp(t, "db")
	if rec := f.as(true, http.MethodPut, "/backups/service/gone/policy", nightlyBody("this-disk")); rec.Code != http.StatusOK {
		t.Fatal(rec.Body)
	}
	f.dumper.hold()
	running := f.post(t, false, "/backups/service/db2", "")
	f.until(t, "db2 to run", func(js []backup.Job) bool {
		return js[len(js)-1].ID == running && js[len(js)-1].State == backup.JobRunning
	})

	rec := f.as(false, http.MethodGet, "/backups", "")
	var b subjectsBody
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &b) != nil {
		t.Fatalf("GET /backups = %d %s", rec.Code, rec.Body)
	}
	got := map[string]int{}
	var names []string
	for i, s := range b.Subjects {
		got[s.Name] = i
		names = append(names, s.Name)
	}
	if _, ok := got["files"]; ok {
		t.Errorf("a service with no backup block is listed: %v", names)
	}
	for _, n := range []string{"db", "db2", "db3", "gone"} {
		if _, ok := got[n]; !ok {
			t.Fatalf("%s is not listed: %v", n, names)
		}
	}
	db := b.Subjects[got["db"]]
	if db.Kind != "service" || db.Recipe != "postgres" || !db.Backupable || db.Deleted || db.Health != backup.HealthOK ||
		db.LastGood == nil || db.LastGood.ID != id || db.LastGood.Bytes == 0 || db.LastGood.Verify == nil ||
		db.LastGood.Verify.Result != backup.VerifyVerified || db.LastGood.Counts == nil || db.Busy {
		t.Fatalf("db = %+v last good %+v", db, db.LastGood)
	}
	if db2 := b.Subjects[got["db2"]]; !db2.Busy || db2.Job == nil || db2.Job.State != backup.JobRunning {
		t.Fatalf("db2 = %+v", db2)
	}
	if gone := b.Subjects[got["gone"]]; !gone.Deleted || gone.Policy == nil {
		t.Fatalf("gone = %+v", gone)
	}
	if len(b.Destinations) != 1 || b.Counts["ok"] != 1 || len(b.Jobs) != 2 {
		t.Fatalf("destinations %d, counts %v, jobs %d", len(b.Destinations), b.Counts, len(b.Jobs))
	}
}

func TestBackupSubjects_VMsAreListedAndNotBackable(t *testing.T) {
	f := newBackupFixtureWith(t, localDisk, nil, libvirtManager(t))
	var b subjectsBody
	if rec := f.as(false, http.MethodGet, "/backups", ""); rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &b) != nil {
		t.Fatalf("GET /backups = %d %s", rec.Code, rec.Body)
	}
	for _, s := range b.Subjects {
		if s.Kind == "vm" && s.Name == "test" {
			if s.Backupable || !strings.Contains(s.Reason, "not available") {
				t.Fatalf("a VM reads %+v", s)
			}
			return
		}
	}
	t.Fatalf("the libvirt test VM is not among %+v", b.Subjects)
}

func TestBackupList_ShowsWhatCanBeTrusted(t *testing.T) {
	f := newBackupFixture(t, localDisk)
	good := f.backUp(t, "db")
	forged := f.backUp(t, "db")
	// Still a manifest that parses: only the signature can tell it was changed.
	k, err := backup.NewKey(f.store.BoxID(), "service", "db", forged, "manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	rc, err := f.mem.Get(context.Background(), k)
	if err != nil {
		t.Fatal(err)
	}
	man, _ := io.ReadAll(rc)
	rc.Close() //nolint:errcheck // test read
	if _, err = f.mem.Put(context.Background(), k, strings.NewReader(strings.Replace(string(man), `"manual"`, `"schedule"`, 1))); err != nil {
		t.Fatal(err)
	}

	var l struct {
		Backups     []backup.BackupView `json:"backups"`
		Truncated   bool                `json:"truncated"`
		Unreachable []string            `json:"unreachable"`
	}
	rec := f.as(false, http.MethodGet, "/backups/service/db", "")
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &l) != nil || len(l.Backups) != 2 || l.Unreachable == nil {
		t.Fatalf("list = %d %s", rec.Code, rec.Body)
	}
	byID := map[string]backup.BackupView{l.Backups[0].ID: l.Backups[0], l.Backups[1].ID: l.Backups[1]}
	if b := byID[good]; !b.Trusted || !b.Good || b.Destination != "this-disk" || b.Counts == nil {
		t.Fatalf("good = %+v", b)
	}
	if b := byID[forged]; b.Trusted || b.Good || b.Counts != nil || b.Problem == "" {
		t.Fatalf("a replaced manifest reads %+v", b)
	}
	// A subject that is gone still lists what its destination holds, and a
	// subject with nothing lists nothing.
	for path, code := range map[string]int{"/backups/vm/web": 200, "/backups/service/Bad_Name": 400} {
		if rec = f.as(false, http.MethodGet, path, ""); rec.Code != code {
			t.Errorf("GET %s = %d", path, rec.Code)
		}
	}
}

func TestBackupVerify_RunsTheDrillAgain(t *testing.T) {
	f := newBackupFixture(t, localDisk)
	id := f.backUp(t, "db")
	k, err := backup.NewKey(f.store.BoxID(), "service", "db", id, "verify.json")
	if err == nil {
		_, err = f.mem.Put(context.Background(), k, strings.NewReader(`{"format":1,"result":"not_verified","reason":"stale"}`))
	}
	if err != nil {
		t.Fatal(err)
	}

	job := f.post(t, false, "/backups/service/db/"+id+"/verify", "") // a token may
	var verify backup.Job
	for _, j := range f.until(t, "the check", settled) {
		if j.ID == job {
			verify = j
		}
	}
	if verify.State != backup.JobSucceeded || verify.Action != backup.ActionVerify || verify.BackupID != id {
		t.Fatalf("verify job = %+v", verify)
	}
	var l struct {
		Backups []backup.BackupView `json:"backups"`
	}
	rec := f.as(false, http.MethodGet, "/backups/service/db", "")
	if err = json.Unmarshal(rec.Body.Bytes(), &l); err != nil || len(l.Backups) != 1 || l.Backups[0].Verify == nil || l.Backups[0].Verify.Result != backup.VerifyVerified {
		t.Fatalf("after the check: %s", rec.Body)
	}

	for name, tc := range map[string]struct {
		path string
		code int
	}{
		"an id nobody holds": {"/backups/service/db/20200101T000000Z-ffff/verify", 404},
		"not an id":          {"/backups/service/db/notanid/verify", 400},
		"a VM":               {"/backups/vm/web/" + id + "/verify", 422},
		"no such service":    {"/backups/service/nope/" + id + "/verify", 404},
	} {
		if rec = f.as(true, http.MethodPost, tc.path, ""); rec.Code != tc.code {
			t.Errorf("%s: %d %s, want %d", name, rec.Code, rec.Body, tc.code)
		}
	}
}

func TestBackupJobs_ATokenCanCancel(t *testing.T) {
	f := newBackupFixture(t, localDisk)
	f.dumper.hold()
	id := f.post(t, false, "/backups/service/db", "")
	f.until(t, "it to run", func(js []backup.Job) bool { return len(js) == 1 && js[0].State == backup.JobRunning })

	if rec := f.as(false, http.MethodDelete, "/backups/jobs/"+id, ""); rec.Code != http.StatusNoContent {
		t.Fatalf("cancel = %d %s", rec.Code, rec.Body)
	}
	js := f.until(t, "the cancel", settled)
	if js[0].State != backup.JobCancelled {
		t.Fatalf("job = %+v", js[0])
	}
	if objs, err := f.mem.List(context.Background(), mustPrefix(t, f)); err != nil || len(objs) != 0 {
		t.Fatalf("a cancelled backup left %v (%v)", objs, err)
	}
	for path, code := range map[string]int{"/backups/jobs/" + id: 404, "/backups/jobs/j-ffffffff": 404, "/backups/jobs/notajob": 400} {
		if rec := f.as(false, http.MethodDelete, path, ""); rec.Code != code {
			t.Errorf("DELETE %s = %d", path, rec.Code)
		}
	}
}

func mustPrefix(t *testing.T, f backupFixture) backup.ObjectPrefix {
	t.Helper()
	p, err := backup.NewPrefix(f.store.BoxID(), "", "")
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestServicesList_CarriesBackupSummary(t *testing.T) {
	f := newBackupFixture(t, localDisk)
	read := func() map[string]json.RawMessage {
		t.Helper()
		rec := f.as(true, http.MethodGet, "/services", "")
		var list []struct {
			Name   string          `json:"name"`
			Backup json.RawMessage `json:"backup"`
		}
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &list) != nil {
			t.Fatalf("GET /services = %d %s", rec.Code, rec.Body)
		}
		out := map[string]json.RawMessage{}
		for _, s := range list {
			out[s.Name] = s.Backup
		}
		return out
	}
	type summary struct {
		State      string `json:"state"`
		LastOKUnix int64  `json:"last_ok_unix"`
		Level      int    `json:"level"`
	}
	decode := func(raw json.RawMessage) summary {
		t.Helper()
		var s summary
		if err := json.Unmarshal(raw, &s); err != nil {
			t.Fatalf("%s: %v", raw, err)
		}
		return s
	}

	before := read()
	if s := decode(before["db"]); s.State != "none" || s.LastOKUnix != 0 || s.Level != 1 {
		t.Fatalf("db before any backup = %s", before["db"])
	}
	if len(before["files"]) != 0 {
		t.Fatalf("a service that cannot be backed up carries a summary: %s", before["files"])
	}

	f.backUp(t, "db")
	if s := decode(read()["db"]); s.State != "ok" || s.LastOKUnix == 0 {
		t.Fatalf("db after a backup = %+v", s)
	}
	f.dumper.fail(errors.New("boom"))
	f.backUp2Fails(t, "db")
	if s := decode(read()["db"]); s.State != "failing" {
		t.Fatalf("db after a failed backup = %+v", s)
	}
}

// backUp2Fails starts a backup and waits for it to fail.
func (f backupFixture) backUp2Fails(t *testing.T, name string) {
	t.Helper()
	id := f.post(t, false, "/backups/service/"+name, "")
	for _, j := range f.until(t, "the failure", settled) {
		if j.ID == id && j.State != backup.JobFailed {
			t.Fatalf("job = %+v", j)
		}
	}
}

// Nothing a request, the store, the guest or a hostile destination holds may
// come back on a response, in the log or in the feed.
func TestBackupJobs_SecretsCanary(t *testing.T) {
	c := backuptest.New(t)
	prev := log.Writer()
	log.SetOutput(c.Writer("log"))
	t.Cleanup(func() { log.SetOutput(prev) })

	f := newBackupFixture(t, localDisk)
	id := f.backUp(t, "db")
	st, err := f.store.Load()
	if err != nil || len(st.Keys) == 0 {
		t.Fatalf("no key to plant (%v)", err)
	}
	var keyHex string
	for name, k := range st.Keys {
		c.Watch("backups.json key "+name, []byte(k))
		keyHex = hex.EncodeToString([]byte(k))
	}
	sent := c.Plant("secret sent in a request")
	grab := func(label, method, path, body string, session bool) {
		t.Helper()
		rec := f.as(session, method, path, body)
		c.Capture(label, rec.Body.Bytes())
		c.CaptureString(label+" headers", rec.Header().Get("Location")+rec.Header().Get("Set-Cookie"))
	}

	// A hostile destination writes the signing key into the record it owns.
	k, err := backup.NewKey(f.store.BoxID(), "service", "db", id, "verify.json")
	if err == nil {
		_, err = f.mem.Put(context.Background(), k, strings.NewReader(fmt.Sprintf(`{"format":1,"result":"failed","reason":"restore said %s"}`, keyHex)))
	}
	if err != nil {
		t.Fatal(err)
	}
	// A guest that quotes the key in its error.
	f.dumper.fail(fmt.Errorf("pg_dump: password %s rejected", keyHex))
	f.post(t, false, "/backups/service/db2", "")
	f.until(t, "the failure", settled)

	grab("subjects", http.MethodGet, "/backups", "", false)
	grab("jobs", http.MethodGet, "/backups/jobs", "", false)
	grab("list", http.MethodGet, "/backups/service/db", "", false)
	grab("now with secret", http.MethodPost, "/backups/service/db", `{"destination":"`+sent+`"}`, false)
	grab("now with field", http.MethodPost, "/backups/service/db", `{"secret":"`+sent+`"}`, false)
	grab("verify", http.MethodPost, "/backups/service/db/"+id+"/verify", "", false)
	f.until(t, "the check", settled)
	grab("subjects after", http.MethodGet, "/backups", "", false)
	grab("list after", http.MethodGet, "/backups/service/db", "", false)
	grab("services", http.MethodGet, "/services", "", true)

	evs, _ := f.events.Since(0, 100)
	b, _ := json.Marshal(evs) //nolint:errcheck // plain structs marshal
	c.Capture("events", b)
	c.Check()
}
