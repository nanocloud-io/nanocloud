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
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/nanocloud-io/nanocloud/internal/backup"
	"github.com/nanocloud-io/nanocloud/internal/backup/backuptest"
	"github.com/nanocloud-io/nanocloud/internal/hypervisor"
	"github.com/nanocloud-io/nanocloud/internal/metadata"
	"github.com/nanocloud-io/nanocloud/internal/vm"
)

var copyName = regexp.MustCompile(`^app_restored_\d{4}_[0-9a-f]{12}$`)

type restoreReply struct {
	Job  string `json:"job"`
	Copy string `json:"copy"`
}

type listBody struct {
	Backups []backup.BackupView `json:"backups"`
	Replace string              `json:"replace"`
	Undo    *backup.UndoRecord  `json:"undo"`
}

func (f backupFixture) list(t *testing.T, name string) listBody {
	t.Helper()
	var l listBody
	rec := f.as(false, http.MethodGet, "/backups/service/"+name, "")
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &l) != nil {
		t.Fatalf("list = %d %s", rec.Code, rec.Body)
	}
	return l
}

// finished waits for the job and returns it.
func (f backupFixture) finished(t *testing.T, id string) backup.Job {
	t.Helper()
	for _, j := range f.until(t, "the job to finish", settled) {
		if j.ID == id {
			return j
		}
	}
	t.Fatalf("job %s is not listed", id)
	return backup.Job{}
}

// restoreOK asks for a restore that is accepted and returns the reply.
func (f backupFixture) restoreOK(t *testing.T, session bool, name, id, body string) restoreReply {
	t.Helper()
	rec := f.as(session, http.MethodPost, "/backups/service/"+name+"/"+id+"/restore", body)
	var r restoreReply
	if rec.Code != http.StatusAccepted || json.Unmarshal(rec.Body.Bytes(), &r) != nil || !strings.HasPrefix(r.Job, "j-") {
		t.Fatalf("restore %s = %d %s", body, rec.Code, rec.Body)
	}
	return r
}

// A token may restore only because a restore takes a backup of what it
// replaces before it replaces anything, so the work can be undone.
func TestRestore_ATokenMayReplaceBecauseItBacksUpFirst(t *testing.T) {
	f := newBackupFixture(t, localDisk)
	id := f.backUp(t, "db")
	f.dumper.say("LIVE-STATE")

	r := f.restoreOK(t, false, "db", id, `{"mode":"replace"}`)
	j := f.finished(t, r.Job)
	if j.State != backup.JobSucceeded || j.Mode != backup.ModeReplace || j.BackupID != id || r.Copy != "" {
		t.Fatalf("job = %+v, reply %+v", j, r)
	}
	if got := f.rp.dumps(); !slices.Equal(got, []string{"PGDMP-bytes"}) {
		t.Fatalf("the live database was given %q", got)
	}
	l := f.list(t, "db")
	var before string
	for _, b := range l.Backups {
		if b.Trigger == backup.TriggerBeforeRestore {
			before = b.ID
			if !b.Trusted || !b.Good {
				t.Errorf("the backup taken before the restore is %+v", b)
			}
		}
	}
	if before == "" || l.Undo == nil || l.Undo.BackupID != before || l.Undo.RestoredID != id || l.Replace != backup.ReplaceSwap {
		t.Fatalf("before-restore backup %q, undo %+v, replace %q", before, l.Undo, l.Replace)
	}

	// A token cannot delete what a restore made, though a session can.
	copyReply := f.restoreOK(t, false, "db", id, `{"mode":"copy"}`)
	f.finished(t, copyReply.Job)
	if rec := f.as(false, http.MethodDelete, "/backups/service/db/copies/"+copyReply.Copy, ""); rec.Code != http.StatusForbidden {
		t.Fatalf("a token dropping a copy = %d", rec.Code)
	}
	if slices.Contains(f.rs.dropped, copyReply.Copy) {
		t.Fatal("a refused request dropped the copy")
	}
}

func TestRestore_ReportsWhetherReplacingLeavesAWindow(t *testing.T) {
	f := newBackupFixture(t, localDisk)
	f.backUp(t, "db")
	f.rp.swaps = false
	if l := f.list(t, "db"); l.Replace != backup.ReplaceWindow {
		t.Fatalf("replace = %q", l.Replace)
	}
}

func TestRestore_Refusals(t *testing.T) {
	f := newBackupFixture(t, localDisk)
	id, id2 := f.backUp(t, "db"), f.backUp(t, "db2")
	f.dumper.hold()
	f.post(t, false, "/backups/service/db2", "") // db2 is being backed up
	jobs := len(f.jobs(t))
	for name, tc := range map[string]struct {
		path, body string
		code       int
		text       string
	}{
		"no such service":         {"/backups/service/nope/" + id + "/restore", `{"mode":"replace"}`, 404, "no service"},
		"a recipe with no backup": {"/backups/service/files/" + id + "/restore", `{"mode":"replace"}`, 422, "cannot back up"},
		"a service not ready":     {"/backups/service/db3/" + id + "/restore", `{"mode":"replace"}`, 409, "isn't ready"},
		"a VM":                    {"/backups/vm/web/" + id + "/restore", `{"mode":"replace"}`, 422, "VM backups are not available"},
		"a bad name":              {"/backups/service/Bad_Name/" + id + "/restore", `{"mode":"replace"}`, 400, "not a valid"},
		"a bad id":                {"/backups/service/db/not-an-id/restore", `{"mode":"replace"}`, 400, "not a backup id"},
		"no such backup":          {"/backups/service/db/" + someID + "/restore", `{"mode":"replace"}`, 404, "no backup"},
		"no mode":                 {"/backups/service/db/" + id + "/restore", `{}`, 400, "mode"},
		"no body":                 {"/backups/service/db/" + id + "/restore", ``, 400, "mode"},
		"a mode that is not yet":  {"/backups/service/db/" + id + "/restore", `{"mode":"new"}`, 422, "not available"},
		"a recovery kit":          {"/backups/service/db/" + id + "/restore", `{"mode":"replace","recovery_kit":"AGE-SECRET-KEY-1QQQ"}`, 400, "fields are mode"},
		"a busy subject":          {"/backups/service/db2/" + id2 + "/restore", `{"mode":"replace"}`, 409, "already"},
	} {
		rec := f.as(true, http.MethodPost, tc.path, tc.body)
		if rec.Code != tc.code || !strings.Contains(rec.Body.String(), tc.text) || strings.Contains(rec.Body.String(), "AGE-SECRET") {
			t.Errorf("%s: %d %q, want %d containing %q", name, rec.Code, rec.Body.String(), tc.code, tc.text)
		}
	}
	if n := len(f.jobs(t)); n != jobs {
		t.Errorf("refused requests queued %d jobs", n-jobs)
	}
	if len(f.rp.dumps()) != 0 {
		t.Error("a refused request replaced the database")
	}
}

// What a destination holds is whatever its writers put there; only a manifest
// this box signed may be restored from.
func TestRestore_RefusesWhatThisBoxDidNotSign(t *testing.T) {
	f := newBackupFixture(t, localDisk)
	id := f.backUp(t, "db")
	k, err := backup.NewKey(f.store.BoxID(), "service", "db", id, "manifest.json")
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
	jobs, copies := len(f.jobs(t)), len(f.rs.copies)
	for _, body := range []string{`{"mode":"replace"}`, `{"mode":"copy"}`} {
		rec := f.as(true, http.MethodPost, "/backups/service/db/"+id+"/restore", body)
		if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "isn't signed by this box") {
			t.Errorf("%s = %d %s", body, rec.Code, rec.Body)
		}
	}
	if len(f.jobs(t)) != jobs || len(f.rp.dumps()) != 0 || len(f.rs.copies) != copies {
		t.Error("a backup nobody vouched for was queued or restored")
	}
}

func TestRestoreCopy_AnswersWithTheCopyAndDropsItOnRequest(t *testing.T) {
	f := newBackupFixture(t, localDisk)
	id := f.backUp(t, "db")

	r := f.restoreOK(t, false, "db", id, `{"mode":"copy"}`)
	if !copyName.MatchString(r.Copy) {
		t.Fatalf("reply = %+v", r)
	}
	j := f.finished(t, r.Job)
	if j.State != backup.JobSucceeded || j.Mode != backup.ModeCopy || j.Copy != r.Copy {
		t.Fatalf("job = %+v", j)
	}
	if !slices.Contains(f.rs.copies, r.Copy) || len(f.rp.dumps()) != 0 {
		t.Fatalf("copies %v, the live database was given %v", f.rs.copies, f.rp.dumps())
	}
	if l := f.list(t, "db"); l.Undo != nil {
		t.Fatalf("a copy left something to undo: %+v", l.Undo)
	}

	if rec := f.as(true, http.MethodDelete, "/backups/service/db/copies/"+r.Copy, ""); rec.Code != http.StatusNoContent {
		t.Fatalf("dropping the copy = %d %s", rec.Code, rec.Body)
	}
	if !slices.Contains(f.rs.dropped, r.Copy) {
		t.Fatalf("dropped %v", f.rs.dropped)
	}
}

// Dropping is a script that takes any name, and the live database has one.
func TestDropCopy_OnlyNamesARestoreCouldHaveMade(t *testing.T) {
	f := newBackupFixture(t, localDisk)
	for _, name := range []string{"app", "app_nc_verify", "app_restored_1202", "APP_restored_1202_ZZZZ", "app_restored_1202_ab12cd34ef56x"} {
		if rec := f.as(true, http.MethodDelete, "/backups/service/db/copies/"+name, ""); rec.Code != http.StatusBadRequest {
			t.Errorf("DELETE copies/%s = %d", name, rec.Code)
		}
	}
	if rec := f.as(true, http.MethodDelete, "/backups/service/db3/copies/app_restored_1202_ab12cd34ef56", ""); rec.Code != http.StatusConflict {
		t.Errorf("a service that is not ready = %d", rec.Code)
	}
	if len(f.rs.dropped) != 0 {
		t.Fatalf("a refused request dropped %v", f.rs.dropped)
	}
}

func TestUndoRestore_ReplaysTheBackupTakenBeforeTheRestore(t *testing.T) {
	f := newBackupFixture(t, localDisk)
	id := f.backUp(t, "db")
	f.dumper.say("LIVE-STATE")
	if j := f.finished(t, f.restoreOK(t, false, "db", id, `{"mode":"replace"}`).Job); j.State != backup.JobSucceeded {
		t.Fatalf("restore = %+v", j)
	}
	first := f.list(t, "db").Undo
	if first == nil {
		t.Fatal("no undo after a restore")
	}

	undo := f.post(t, false, "/backups/service/db/undo-restore", "") // a token may
	j := f.finished(t, undo)
	if j.State != backup.JobSucceeded || j.Mode != backup.ModeUndo || j.BackupID != first.BackupID {
		t.Fatalf("undo = %+v, want one restoring %s", j, first.BackupID)
	}
	// The restore put the backup in; the undo put back what the live database held.
	if got := f.rp.dumps(); !slices.Equal(got, []string{"PGDMP-bytes", "LIVE-STATE"}) {
		t.Fatalf("the live database was given %q", got)
	}
	again := f.list(t, "db").Undo
	if again == nil || again.BackupID == first.BackupID || again.RestoredID != first.BackupID {
		t.Fatalf("after the undo the record is %+v, was %+v: it must be undoable too", again, first)
	}
}

func TestUndoRestore_Refusals(t *testing.T) {
	f := newBackupFixture(t, localDisk)
	if rec := f.as(true, http.MethodPost, "/backups/service/db/undo-restore", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("with nothing to undo = %d %s", rec.Code, rec.Body)
	}
	id := f.backUp(t, "db")
	if j := f.finished(t, f.restoreOK(t, true, "db", id, `{"mode":"replace"}`).Job); j.State != backup.JobSucceeded {
		t.Fatalf("restore = %+v", j)
	}
	if rec := f.as(true, http.MethodPost, "/backups/service/db3/undo-restore", ""); rec.Code != http.StatusConflict {
		t.Fatalf("undo of a service that is not ready = %d", rec.Code)
	}

	// The backup it points at is gone: the record alone is not a way back.
	u := f.list(t, "db").Undo
	k, err := backup.NewKey(f.store.BoxID(), "service", "db", u.BackupID, "manifest.json")
	if err == nil {
		err = f.mem.Delete(context.Background(), k)
	}
	if err != nil {
		t.Fatal(err)
	}
	before := len(f.rp.dumps())
	rec := f.as(true, http.MethodPost, "/backups/service/db/undo-restore", "")
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "can't be undone") || len(f.rp.dumps()) != before {
		t.Fatalf("undo of a backup that is gone = %d %s", rec.Code, rec.Body)
	}
}

// powerWatch is a hypervisor that notes every call that would start, stop or
// change a machine.
type powerWatch struct {
	hypervisor.Backend
	mu    sync.Mutex
	calls []string
}

func (p *powerWatch) note(call string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls = append(p.calls, call)
	return errors.New("not allowed")
}

func (p *powerWatch) Start(n string) error   { return p.note("start " + n) }
func (p *powerWatch) Stop(n string) error    { return p.note("stop " + n) }
func (p *powerWatch) Destroy(n string) error { return p.note("destroy " + n) }
func (p *powerWatch) Delete(n string) error  { return p.note("delete " + n) }
func (p *powerWatch) Create(vm.VMCreateParams) error {
	return p.note("create")
}
func (p *powerWatch) DefineFromSpec(metadata.VMEntry, string, string) error {
	return p.note("define")
}
func (p *powerWatch) RedefineFromSpec(metadata.VMEntry, string, string) error {
	return p.note("redefine")
}

// A restore is the user's act on the database and must not touch the machine
// it runs on: the service stays up, and the reconcile loop stays the only
// thing that decides a machine's power.
func TestRestore_NeverStartsOrStopsAMachine(t *testing.T) {
	watch := &powerWatch{Backend: disconnectedManager()}
	f := newBackupFixtureWith(t, localDisk, nil, watch)
	id := f.backUp(t, "db")

	r := f.restoreOK(t, true, "db", id, `{"mode":"replace"}`)
	f.finished(t, r.Job)
	c := f.restoreOK(t, true, "db", id, `{"mode":"copy"}`)
	f.finished(t, c.Job)
	f.finished(t, f.post(t, true, "/backups/service/db/undo-restore", ""))
	if rec := f.as(true, http.MethodDelete, "/backups/service/db/copies/"+c.Copy, ""); rec.Code != http.StatusNoContent {
		t.Fatalf("drop = %d", rec.Code)
	}
	if len(watch.calls) != 0 {
		t.Fatalf("a restore touched the machines: %v", watch.calls)
	}
}

// Nothing a request, the store, the guest or a hostile destination holds may
// come back on a restore's response, in the job, in the log or in the feed.
func TestRestore_SecretsCanary(t *testing.T) {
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
	grab := func(label, method, path, body string) {
		t.Helper()
		rec := f.as(true, method, path, body)
		c.Capture(label, rec.Body.Bytes())
		c.CaptureString(label+" headers", rec.Header().Get("Location")+rec.Header().Get("Set-Cookie"))
	}

	// A destination that wrote the key into the record it owns, and a guest
	// that quotes it back when the restore fails.
	k, err := backup.NewKey(f.store.BoxID(), "service", "db", id, "verify.json")
	if err == nil {
		_, err = f.mem.Put(context.Background(), k, strings.NewReader(fmt.Sprintf(`{"format":1,"result":"failed","reason":"restore said %s"}`, keyHex)))
	}
	if err != nil {
		t.Fatal(err)
	}
	f.rp.fail(errors.New("psql: password " + keyHex + " rejected"))
	good := f.backUp(t, "db2")

	grab("replace of a failed backup", http.MethodPost, "/backups/service/db/"+id+"/restore", `{"mode":"replace"}`)
	grab("replace", http.MethodPost, "/backups/service/db2/"+good+"/restore", `{"mode":"replace"}`)
	f.until(t, "the replace", settled)
	grab("copy", http.MethodPost, "/backups/service/db/"+id+"/restore", `{"mode":"copy"}`)
	f.until(t, "the copy", settled)
	grab("a secret as the mode", http.MethodPost, "/backups/service/db/"+id+"/restore", `{"mode":"`+sent+`"}`)
	grab("a secret as a field", http.MethodPost, "/backups/service/db/"+id+"/restore", `{"mode":"copy","`+sent+`":"x"}`)
	grab("undo", http.MethodPost, "/backups/service/db2/undo-restore", "")
	f.until(t, "the undo", settled)
	grab("drop with a secret", http.MethodDelete, "/backups/service/db/copies/"+sent, "")
	grab("list", http.MethodGet, "/backups/service/db", "")
	grab("list db2", http.MethodGet, "/backups/service/db2", "")
	grab("jobs", http.MethodGet, "/backups/jobs", "")
	grab("subjects", http.MethodGet, "/backups", "")

	evs, _ := f.events.Since(0, 100)
	b, _ := json.Marshal(evs) //nolint:errcheck // plain structs marshal
	c.Capture("events", b)
	c.Check()
}

// After a failed scheduled night the database may be why, and a restore is
// what is wanted, while back up now keeps waiting for the retry.
func TestRestore_IsAcceptedWhileARetryWaits(t *testing.T) {
	f := newBackupFixture(t, localDisk)
	id := f.backUp(t, "db")
	f.dumper.fail(errors.New("pg_dump: boom"))
	jid, err := f.runner.Submit(backup.Request{Kind: "service", Subject: "db", Trigger: backup.TriggerSchedule, Dest: f.mem, DestName: "this-disk"})
	if err != nil {
		t.Fatal(err)
	}
	if j := f.finished(t, jid); j.State != backup.JobFailed || j.RetryAtUnix == 0 {
		t.Fatalf("the scheduled run = %+v", j)
	}
	f.dumper.fail(nil)

	if rec := f.as(false, http.MethodPost, "/backups/service/db", ""); rec.Code != http.StatusConflict {
		t.Fatalf("back up now while a retry waits = %d %s", rec.Code, rec.Body)
	}
	r := f.restoreOK(t, false, "db", id, `{"mode":"replace"}`)
	if j := f.finished(t, r.Job); j.State != backup.JobSucceeded {
		t.Fatalf("restore = %+v", j)
	}
	if rec := f.as(false, http.MethodPost, "/backups/service/db", ""); rec.Code != http.StatusAccepted {
		t.Fatalf("back up now once the restore called the retry off = %d %s", rec.Code, rec.Body)
	}
}

// A MySQL restore run over a Postgres dump drops the database and then fails to
// read it, so a backup is refused for a service of another kind before any job.
func TestRestore_RefusesABackupOfAnotherKindOfService(t *testing.T) {
	f := newBackupFixture(t, localDisk)
	id := f.backUp(t, "db")
	if j := f.finished(t, f.restoreOK(t, true, "db", id, `{"mode":"replace"}`).Job); j.State != backup.JobSucceeded {
		t.Fatalf("restore = %+v", j)
	}
	jobs, dumps := len(f.jobs(t)), len(f.rp.dumps())
	f.rs.setRecipe("mysql")

	for name, path := range map[string]string{
		"replace": "/backups/service/db/" + id + "/restore", "undo": "/backups/service/db/undo-restore"} {
		body := `{"mode":"replace"}`
		if name == "undo" {
			body = ""
		}
		rec := f.as(true, http.MethodPost, path, body)
		if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "mysql") {
			t.Errorf("%s = %d %s, want 422 saying what the service is", name, rec.Code, rec.Body)
		}
	}
	if rec := f.as(true, http.MethodPost, "/backups/service/db/"+id+"/restore", `{"mode":"copy"}`); rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("copy = %d %s", rec.Code, rec.Body)
	}
	if n := len(f.jobs(t)); n != jobs || len(f.rp.dumps()) != dumps {
		t.Errorf("a refused restore queued work: %d jobs, was %d", n, jobs)
	}
}
