package backup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nanocloud-io/nanocloud/internal/backup/backuptest"
)

const copyName = "app_restored_1202_ab12cd34ef56"

// fakeReplacer stands in for the guest's live database. It keeps what it was
// given, and check runs as the restore begins so a test can look at what
// exists by then.
type fakeReplacer struct {
	log   *callLog
	check func()
	fn    func(ctx context.Context) error

	mu  sync.Mutex
	got [][]byte
}

func (f *fakeReplacer) Restore(ctx context.Context, _ string, r io.Reader) error {
	f.log.add("replace")
	if f.check != nil {
		f.check()
	}
	b, err := io.ReadAll(r)
	f.mu.Lock()
	f.got = append(f.got, b)
	f.mu.Unlock()
	if err != nil {
		return err
	}
	if f.fn != nil {
		return f.fn(ctx)
	}
	return nil
}

func (f *fakeReplacer) Swaps(string) (bool, error) { return true, nil }

func (f *fakeReplacer) calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.got)
}

func (f *fakeReplacer) dumps() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, b := range f.got {
		out = append(out, string(b))
	}
	return out
}

// restoreRig is a rig whose dumper writes a different dump every time, so a
// test can tell the backup being restored from the one taken of the live
// database, and whose every call lands in one ordered log.
type restoreRig struct {
	*rig
	rp    *fakeReplacer
	log   *callLog
	dumps atomic.Int32
}

func newRestoreRig(t *testing.T, mod ...func(*Config)) *restoreRig {
	t.Helper()
	g := &restoreRig{log: &callLog{}}
	g.rp = &fakeReplacer{log: g.log}
	g.rig = newRig(t, func(_ context.Context, _ string, w io.Writer) (DumpInfo, error) {
		g.log.add("dump")
		text := payload
		if n := g.dumps.Add(1); n > 1 {
			text = fmt.Sprintf("live-state-%d", n)
		}
		_, err := io.WriteString(w, text)
		return okInfo(), err
	}, append([]func(*Config){func(c *Config) { c.Replacer = g.rp }}, mod...)...)
	return g
}

// firstBackup takes the backup that later gets restored.
func (g *restoreRig) firstBackup() Job {
	g.t.Helper()
	j := g.runDB()
	if j.State != JobSucceeded {
		g.t.Fatalf("the first backup = %+v", j)
	}
	return j
}

func (g *restoreRig) request(mode, id string) Request {
	req := Request{Kind: "service", Subject: "db", Trigger: TriggerManual, RestoreID: id, Mode: mode,
		Dest: g.dest, DestName: "disk", IfIdle: true}
	if mode == ModeCopy {
		req.CopyName = copyName
	}
	return req
}

func (g *restoreRig) restore(mode, id string) Job {
	g.t.Helper()
	jid, err := g.r.Submit(g.request(mode, id))
	if err != nil {
		g.t.Fatal(err)
	}
	return g.wait(jid)
}

func (g *restoreRig) undoRecord() (UndoRecord, bool) {
	g.t.Helper()
	st, err := g.store.Load()
	if err != nil {
		g.t.Fatal(err)
	}
	rec, ok := st.Undo["service/db"]
	return rec, ok
}

// triggers maps each finished backup of db to the trigger its manifest records.
func (g *restoreRig) triggers() map[string]string {
	g.t.Helper()
	out := map[string]string{}
	for _, id := range g.ids("db") {
		k, err := NewKey(g.store.BoxID(), "service", "db", id, "manifest.json")
		if err != nil {
			g.t.Fatal(err)
		}
		m, err := readManifest(context.Background(), g.mem, k)
		if err != nil {
			g.t.Fatal(err)
		}
		out[id] = m.Trigger
	}
	return out
}

func (g *restoreRig) untouched(first Job, calls int, rcalls int) {
	g.t.Helper()
	if n := g.rp.calls(); n != 0 {
		g.t.Errorf("the live database was replaced %d times", n)
	}
	if got := len(g.log.all()); got != calls {
		g.t.Errorf("calls = %v, want %d of them: a before-restore backup was taken", g.log.all(), calls)
	}
	if got := len(g.rs.log()); got != rcalls {
		g.t.Errorf("the guest's scratch restore ran again: %v", g.rs.log())
	}
	if _, ok := g.undoRecord(); ok {
		g.t.Error("an undo record was written for a restore that never began")
	}
	g.stagingEmpty()
	if st := g.status("db"); st.LastOKID != first.BackupID {
		g.t.Errorf("last good backup = %q, want %q", st.LastOKID, first.BackupID)
	}
}

// What the manifest and its signature vouch for, and what the destination
// can still change after they were written.
func TestRestore_VerifiesBeforeTouchingAnything(t *testing.T) {
	tampers := map[string]func(g *restoreRig, id string){
		"manifest changed": func(g *restoreRig, id string) {
			g.put(id, "manifest.json", bytes.Replace(g.read(id, "manifest.json"), []byte("closet"), []byte("closxt"), 1))
		},
		"unsigned": func(g *restoreRig, id string) {
			k, err := NewKey(g.store.BoxID(), "service", "db", id, SigFile)
			if err == nil {
				err = g.mem.Delete(context.Background(), k)
			}
			if err != nil {
				t.Fatal(err)
			}
		},
		"signed by another box": func(g *restoreRig, id string) {
			sig, err := openStore(t).Sign(g.read(id, "manifest.json"))
			if err != nil {
				t.Fatal(err)
			}
			g.put(id, SigFile, sig)
		},
		"data changed, same length": func(g *restoreRig, id string) {
			g.put(id, "dump.pgdump", bytes.Repeat([]byte("x"), len(payload)))
		},
		"data cut short":   func(g *restoreRig, id string) { g.put(id, "dump.pgdump", []byte(payload[:5])) },
		"data with a tail": func(g *restoreRig, id string) { g.put(id, "dump.pgdump", []byte(payload+"; DROP")) },
	}
	for name, tamper := range tampers {
		for _, mode := range []string{ModeReplace, ModeCopy} {
			t.Run(name+"/"+mode, func(t *testing.T) {
				g := newRestoreRig(t)
				first := g.firstBackup()
				calls, rcalls := len(g.log.all()), len(g.rs.log())
				tamper(g, first.BackupID)

				j := g.restore(mode, first.BackupID)
				if j.State != JobFailed {
					t.Fatalf("job = %+v", j)
				}
				g.untouched(first, calls, rcalls)
			})
		}
	}
}

// The live database is dropped or renamed only after a backup of it exists,
// and the undo record is what points at that backup.
func TestRestore_TakesBeforeRestoreBackupFirst(t *testing.T) {
	g := newRestoreRig(t)
	first := g.firstBackup()
	var seen map[string]string
	var undo UndoRecord
	var undone bool
	g.rp.check = func() {
		seen = g.triggers()
		undo, undone = g.undoRecord()
	}

	j := g.restore(ModeReplace, first.BackupID)
	if j.State != JobSucceeded || j.Mode != ModeReplace || j.BackupID != first.BackupID {
		t.Fatalf("job = %+v", j)
	}
	if want := []string{StepFetch, StepBefore, StepRestore}; !slices.Equal(j.Steps, want) {
		t.Fatalf("steps = %v, want %v", j.Steps, want)
	}
	if want := []string{"dump", "dump", "replace"}; !slices.Equal(g.log.all(), want) {
		t.Fatalf("order = %v, want %v", g.log.all(), want)
	}
	var before string
	for id, trig := range seen {
		if trig == TriggerBeforeRestore {
			before = id
		}
	}
	if before == "" {
		t.Fatalf("no before-restore backup existed when the database was replaced: %v", seen)
	}
	if !undone || undo.BackupID != before || undo.RestoredID != first.BackupID || undo.Destination != "disk" || undo.AtUnix == 0 {
		t.Fatalf("undo record at the swap = %+v (%v), want one pointing at %s", undo, undone, before)
	}
	if got := g.rp.dumps(); !slices.Equal(got, []string{payload}) {
		t.Fatalf("the live database got %q", got)
	}
	// A backup taken only to be undone is not the night's good one.
	if st := g.status("db"); st.LastOKID != first.BackupID {
		t.Fatalf("last good backup moved to %q", st.LastOKID)
	}
	g.stagingEmpty()
}

func TestRestore_AFailedBeforeRestoreBackupReplacesNothing(t *testing.T) {
	cases := map[string]func(g *restoreRig){
		"the dump fails": func(g *restoreRig) {
			g.dump.fn = func(context.Context, string, io.Writer) (DumpInfo, error) { return DumpInfo{}, errInjected }
		},
		"it cannot be stored": func(g *restoreRig) { g.dest.failOn = "manifest.json" },
		"its test restore fails": func(g *restoreRig) {
			g.rs.restore = func(context.Context, string, io.Reader) error { return errors.New("pg_restore: boom") }
		},
	}
	for name, setUp := range cases {
		t.Run(name, func(t *testing.T) {
			g := newRestoreRig(t)
			first := g.firstBackup()
			setUp(g)

			j := g.restore(ModeReplace, first.BackupID)
			if j.State != JobFailed || !strings.Contains(j.Error, "nothing was replaced") {
				t.Fatalf("job = %+v", j)
			}
			if g.rp.calls() != 0 {
				t.Fatal("the live database was replaced without a backup of it")
			}
			if _, ok := g.undoRecord(); ok {
				t.Fatal("an undo record points at a backup that is not there")
			}
			g.stagingEmpty()
			if st := g.status("db"); st.LastOKID != first.BackupID || st.Failures != 0 {
				t.Fatalf("a failed restore touched the backup status: %+v", st)
			}
			if g.r.Busy("service", "db") {
				t.Fatal("a failed restore was queued to be retried")
			}
		})
	}
}

func TestRestore_UndoReplaysTheBeforeRestoreBackupAndIsUndoableItself(t *testing.T) {
	g := newRestoreRig(t)
	first := g.firstBackup()
	if j := g.restore(ModeReplace, first.BackupID); j.State != JobSucceeded {
		t.Fatalf("restore = %+v", j)
	}
	rec, ok := g.undoRecord()
	if !ok || rec.BackupID == first.BackupID {
		t.Fatalf("undo record = %+v (%v)", rec, ok)
	}

	j := g.restore(ModeUndo, rec.BackupID)
	if j.State != JobSucceeded || j.Mode != ModeUndo {
		t.Fatalf("undo = %+v", j)
	}
	// The first restore put the backup in; the undo put back what was there.
	if got, want := g.rp.dumps(), []string{payload, "live-state-2"}; !slices.Equal(got, want) {
		t.Fatalf("the live database was given %q, want %q", got, want)
	}
	again, _ := g.undoRecord()
	if again.BackupID == rec.BackupID || again.BackupID == first.BackupID || again.RestoredID != rec.BackupID {
		t.Fatalf("after the undo the record is %+v, was %+v", again, rec)
	}
	trig := g.triggers()
	if trig[rec.BackupID] != TriggerBeforeRestore || trig[again.BackupID] != TriggerBeforeRestore {
		t.Fatalf("triggers = %v", trig)
	}
}

func TestRestore_WhatAFailedSwapSaysAboutTheOldDatabase(t *testing.T) {
	cases := map[string]struct {
		err       error
		state     JobState
		want      string
		wantNot   string
		wantNote  string
		wantUndo  bool
		wantEvent string
	}{
		"swap rolled back": {err: fmt.Errorf("%w: the restore failed (exit 1): boom", ErrNotReplaced), state: JobFailed,
			want: "was not replaced", wantNot: "may have been changed", wantUndo: false, wantEvent: KindRestoreFailed},
		"no swap, or a lost connection": {err: errors.New("the connection was lost"), state: JobFailed,
			want: "may have been changed", wantNot: "was not replaced", wantUndo: true, wantEvent: KindRestoreFailed},
		"restored with warnings": {err: fmt.Errorf("%w: file_fdw", ErrRestoredWithWarnings), state: JobSucceeded,
			wantNote: "file_fdw", wantUndo: true, wantEvent: KindRestored},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			g := newRestoreRig(t)
			first := g.firstBackup()
			g.rp.fn = func(context.Context) error { return tc.err }

			j := g.restore(ModeReplace, first.BackupID)
			if j.State != tc.state || !strings.Contains(j.Error, tc.want) || (tc.wantNot != "" && strings.Contains(j.Error, tc.wantNot)) ||
				!strings.Contains(j.Note, tc.wantNote) {
				t.Fatalf("job = %+v", j)
			}
			// Undo is how a half-done restore is mended, so a restore that
			// changed nothing leaves none.
			if _, ok := g.undoRecord(); ok != tc.wantUndo {
				t.Fatalf("undo record present = %v", ok)
			}
			if got := g.ev.kinds(); got[len(got)-1] != tc.wantEvent {
				t.Fatalf("events = %v", got)
			}
			if st := g.status("db"); st.Failures != 0 || st.LastError != "" {
				t.Fatalf("a restore counted as a failed night: %+v", st)
			}
			if g.r.Busy("service", "db") {
				t.Fatal("a failed restore was queued to be retried")
			}
		})
	}
}

// Once the swap has begun, cancelling must not cut a script off between its
// statements: for an engine with no swap that leaves half a database.
func TestRestore_ACancelDuringTheSwapDoesNotInterruptIt(t *testing.T) {
	g := newRestoreRig(t)
	first := g.firstBackup()
	entered, release := make(chan struct{}), make(chan struct{})
	var ctxErr atomic.Value
	g.rp.fn = func(ctx context.Context) error {
		close(entered)
		<-release
		ctxErr.Store(fmt.Sprint(ctx.Err()))
		return nil
	}
	jid, err := g.r.Submit(g.request(ModeReplace, first.BackupID))
	if err != nil {
		t.Fatal(err)
	}
	<-entered
	if err = g.r.Cancel(jid); err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	close(release)
	j := g.wait(jid)
	if got := ctxErr.Load(); got != "<nil>" {
		t.Fatalf("the swap's context ended with %v", got)
	}
	if j.State != JobSucceeded {
		t.Fatalf("job = %+v", j)
	}
}

func TestRestore_RefusesABackupThatFailedItsTestRestore(t *testing.T) {
	g := newRestoreRig(t)
	first := g.firstBackup()
	g.put(first.BackupID, "verify.json", []byte(`{"format":1,"result":"failed","reason":"x"}`))
	calls, rcalls := len(g.log.all()), len(g.rs.log())
	if j := g.restore(ModeReplace, first.BackupID); j.State != JobFailed || !strings.Contains(j.Error, "test restore") {
		t.Fatalf("replace = %+v", j)
	}
	g.untouched(first, calls, rcalls)
	// A copy only adds a database to look at, so a bad backup may still be opened.
	if j := g.restore(ModeCopy, first.BackupID); j.State != JobSucceeded {
		t.Fatalf("copy = %+v", j)
	}
}

// A scratch database that fills the guest's disk would take the live one down
// with it, so what cannot be shown to fit is not started.
func TestRestore_RefusesWhenTheVMLacksRoomOrCannotSay(t *testing.T) {
	for name, setUp := range map[string]func(*restoreRig){
		"not enough":     func(g *restoreRig) { g.rs.free = 1 },
		"cannot be said": func(g *restoreRig) { g.rs.freeErr = errors.New("no ssh") },
	} {
		for _, mode := range []string{ModeReplace, ModeCopy} {
			t.Run(name+"/"+mode, func(t *testing.T) {
				g := newRestoreRig(t)
				first := g.firstBackup()
				calls := len(g.log.all())
				setUp(g)
				rcalls := len(g.rs.log()) + 1 // the check itself
				j := g.restore(mode, first.BackupID)
				if j.State != JobFailed || !strings.Contains(j.Error, "nothing was changed") {
					t.Fatalf("job = %+v", j)
				}
				g.untouched(first, calls, rcalls)
			})
		}
	}
}

func TestRestoreCopy_RestoresIntoTheNamedCopyAndNothingElse(t *testing.T) {
	g := newRestoreRig(t)
	first := g.firstBackup()
	rcalls := len(g.rs.log())

	j := g.restore(ModeCopy, first.BackupID)
	if j.State != JobSucceeded || j.Mode != ModeCopy || j.Copy != copyName {
		t.Fatalf("job = %+v", j)
	}
	if want := []string{StepFetch, StepRestore}; !slices.Equal(j.Steps, want) {
		t.Fatalf("steps = %v, want %v", j.Steps, want)
	}
	if got := g.rs.log()[rcalls:]; !slices.Equal(got, []string{"free", "restore:" + copyName}) {
		t.Fatalf("the guest was asked %v", got)
	}
	if string(g.rs.restored) != payload {
		t.Fatalf("the copy was fed %q", g.rs.restored)
	}
	if g.rp.calls() != 0 || len(g.log.all()) != 1 {
		t.Fatalf("a copy touched the live database or took a backup: %v", g.log.all())
	}
	if _, ok := g.undoRecord(); ok {
		t.Fatal("a copy left an undo record")
	}
	if got := g.ev.kinds(); got[len(got)-1] != KindRestored {
		t.Fatalf("events = %v", got)
	}
}

func TestRestoreCopy_DropsWhatItStartedWhenItFails(t *testing.T) {
	g := newRestoreRig(t)
	first := g.firstBackup()
	g.rs.restore = func(context.Context, string, io.Reader) error { return errors.New("pg_restore: boom") }
	rcalls := len(g.rs.log())
	if j := g.restore(ModeCopy, first.BackupID); j.State != JobFailed || !strings.Contains(j.Error, "boom") {
		t.Fatalf("job = %+v", j)
	}
	if got := g.rs.log()[rcalls:]; !slices.Equal(got, []string{"free", "restore:" + copyName, "drop:" + copyName}) {
		t.Fatalf("the guest was asked %v", got)
	}
}

// A copy's name reaches a script, and DropCopy would drop whatever it is given.
func TestRestoreCopy_TheNameMustBeACopyOfThisBackupsDatabase(t *testing.T) {
	g := newRestoreRig(t)
	first := g.firstBackup()
	for _, bad := range []string{"", "app", "app_restored_1202", "app_restored_1202_ab12", "app_restored_1202_ab12cd34ef56;drop", "app_restored_1202_AB12CD34EF56",
		"../app_restored_1202_ab12cd34ef56", strings.Repeat("a", MaxDatabaseName+1) + "_restored_1202_ab12cd34ef56"} {
		req := g.request(ModeCopy, first.BackupID)
		req.CopyName = bad
		if _, err := g.r.Submit(req); err == nil {
			t.Errorf("copy name %q was accepted", bad)
		}
	}
	// Well formed, but of some other database than the backup's.
	rcalls := len(g.rs.log())
	req := g.request(ModeCopy, first.BackupID)
	req.CopyName = "other_restored_1202_ab12cd34ef56"
	jid, err := g.r.Submit(req)
	if err != nil {
		t.Fatal(err)
	}
	if j := g.wait(jid); j.State != JobFailed || len(g.rs.log()) != rcalls {
		t.Fatalf("job = %+v, guest %v", j, g.rs.log()[rcalls:])
	}
}

func TestRestore_SubmitRefusals(t *testing.T) {
	g := newRestoreRig(t)
	first := g.firstBackup()
	for name, mod := range map[string]func(*Request){
		"a bad backup id":  func(r *Request) { r.RestoreID = "../x" },
		"an unknown mode":  func(r *Request) { r.Mode = "new" },
		"a verify as well": func(r *Request) { r.VerifyID = first.BackupID },
		"a vm":             func(r *Request) { r.Kind = "vm"; r.Subject = "web" },
		"no destination":   func(r *Request) { r.Dest = nil },
	} {
		req := g.request(ModeReplace, first.BackupID)
		mod(&req)
		if _, err := g.r.Submit(req); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	bare := newRig(t, okDump)
	req := g.request(ModeReplace, first.BackupID)
	req.Dest = bare.dest
	if _, err := bare.r.Submit(req); err == nil {
		t.Error("a runner with no way to replace a database accepted a replace")
	}
}

// A restore and a backup of the same subject must not overlap.
func TestRestore_RefusesABusySubject(t *testing.T) {
	g := newRestoreRig(t)
	first := g.firstBackup()
	hold := make(chan struct{})
	g.dump.fn = func(ctx context.Context, s string, w io.Writer) (DumpInfo, error) {
		<-hold
		return okDump(ctx, s, w)
	}
	bid, err := g.r.Submit(Request{Kind: "service", Subject: "db", Trigger: TriggerManual, Dest: g.dest, DestName: "disk"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = g.r.Submit(g.request(ModeReplace, first.BackupID)); !errors.Is(err, ErrBusy) {
		t.Fatalf("a restore of a subject that is being backed up = %v", err)
	}
	close(hold)
	g.wait(bid)
	// And the other way round: while a restore is queued, nothing else is.
	g.dump.fn = okDump
	rid, err := g.r.Submit(g.request(ModeCopy, first.BackupID))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = g.r.Submit(Request{Kind: "service", Subject: "db", Trigger: TriggerManual, Dest: g.dest, DestName: "disk", IfIdle: true}); !errors.Is(err, ErrBusy) {
		t.Fatalf("a backup of a subject that is being restored = %v", err)
	}
	g.wait(rid)
}

func TestRestore_NothingSecretReachesTheRecord(t *testing.T) {
	c := backuptest.New(t)
	captureLog(t, c)
	pw := c.Plant("service-password")
	g := newRestoreRig(t)
	if err := g.store.Update(func(st *State) error {
		st.Keys = map[string]secret{"service-password": secret(pw)}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	first := g.firstBackup()
	g.rp.fn = func(context.Context) error {
		return fmt.Errorf("psql: \x1b[31mconnection to postgres://app:%s@10.0.0.2/db failed\x00", pw)
	}
	j := g.restore(ModeReplace, first.BackupID)
	if j.State != JobFailed || !strings.Contains(j.Error, redacted) || strings.ContainsAny(j.Error, "\x1b\x00") {
		t.Fatalf("job = %s %q: the error was not redacted, so this test proves nothing", j.State, j.Error)
	}
	all, err := json.Marshal(g.r.Jobs())
	if err != nil {
		t.Fatal(err)
	}
	evs, err := json.Marshal(g.ev.all())
	if err != nil {
		t.Fatal(err)
	}
	c.Capture("jobs", all)
	c.Capture("events", evs)
	c.Capture("backups.json outside keys", withoutKeysField(t, g.store.file.Path(), pw))
	c.CaptureDir(g.stage)
	c.Check()
}

func TestRestore_EventsDoNotNameTheSubject(t *testing.T) {
	g := newRestoreRig(t)
	first := g.firstBackup()
	g.ev.evs = nil
	g.restore(ModeReplace, first.BackupID)
	g.restore(ModeCopy, first.BackupID)
	g.rp.fn = func(context.Context) error { return errInjected }
	g.restore(ModeReplace, first.BackupID)
	checkEvents(t, g.ev, "db", []string{KindRestored, KindRestored, KindRestoreFailed})
}

// A daemon that died while a restore ran says so, and does not pretend a
// night's backup failed.
func TestRecover_AnInterruptedRestoreSaysSoAndLeavesTheBackupRecordAlone(t *testing.T) {
	g := newRecRig(t)
	dir := g.crashed("j-00000004", "service", "db")
	g.record("j-00000004", InflightRecord{Kind: "service", Subject: "db", BackupID: "20261202T040000Z-aaaa", Destination: "disk",
		Staging: dir, Phase: StepRestore, StartedUnix: g.started.Unix()})
	g.recover()

	if rec, err := StatusOf(g.state(), "service", "db"); err != nil || rec.LastError != "" || rec.LastFailedUnix != 0 {
		t.Fatalf("a restore was recorded as a failed backup: %+v (%v)", rec, err)
	}
	evs := g.ev.all()
	if len(evs) != 1 || evs[0].Kind != KindInterrupted || evs[0].Subject != "db" ||
		!strings.Contains(evs[0].Message, "restore") || strings.Contains(evs[0].Message, "db") {
		t.Fatalf("events = %+v", evs)
	}
	if len(g.state().Inflight) != 0 {
		t.Fatal("the record outlived its cleanup")
	}
}

// retryWaiting leaves a scheduled run failed and waiting an hour for its retry,
// then puts the dumper right again.
func (g *restoreRig) retryWaiting() {
	g.t.Helper()
	g.dump.fn = func(context.Context, string, io.Writer) (DumpInfo, error) {
		g.log.add("dump")
		return DumpInfo{}, errInjected
	}
	jid, err := g.r.Submit(Request{Kind: "service", Subject: "db", Trigger: TriggerSchedule, Dest: g.dest, DestName: "disk"})
	if err != nil {
		g.t.Fatal(err)
	}
	if j := g.wait(jid); j.State != JobFailed || j.RetryAtUnix == 0 || !g.r.Busy("service", "db") {
		g.t.Fatalf("the scheduled run did not leave a retry waiting: %+v", j)
	}
	g.dump.fn = func(_ context.Context, _ string, w io.Writer) (DumpInfo, error) {
		g.log.add("dump")
		_, werr := io.WriteString(w, "live-state")
		return okInfo(), werr
	}
}

func (g *restoreRig) pendingRetries() int {
	g.r.mu.Lock()
	defer g.r.mu.Unlock()
	return len(g.r.retrying)
}

// A failed night is when someone needs a restore, often because the database
// is why it failed, so a retry that only waits for its timer must not block
// one, and must not run a dump beside it afterwards.
func TestRestore_IsAcceptedWhileARetryWaitsAndCancelsIt(t *testing.T) {
	for mode, dumps := range map[string]int{ModeReplace: 3, ModeUndo: 3, ModeCopy: 2} {
		t.Run(mode, func(t *testing.T) {
			g := newRestoreRig(t, func(c *Config) { c.RetryDelays = []time.Duration{time.Hour} })
			first := g.firstBackup()
			g.retryWaiting()

			jid, err := g.r.Submit(g.request(mode, first.BackupID))
			if err != nil {
				t.Fatalf("a restore was refused while a retry waited: %v", err)
			}
			if n := g.pendingRetries(); n != 0 {
				t.Fatalf("the restore left %d retries waiting", n)
			}
			if j := g.wait(jid); j.State != JobSucceeded {
				t.Fatalf("job = %+v", j)
			}
			if g.r.Busy("service", "db") {
				t.Fatal("the subject is still busy once the restore is over")
			}
			n := 0
			for _, c := range g.log.all() {
				if c == "dump" {
					n++
				}
			}
			if n != dumps {
				t.Fatalf("%d dumps, want %d (first, the failed run, and %d for the restore)", n, dumps, dumps-2)
			}
			for _, j := range g.r.Jobs() {
				if j.State == JobQueued || j.State == JobRunning {
					t.Fatalf("a job is still to run: %+v", j)
				}
			}
		})
	}
}

// Only what is queued or running blocks a restore, and a refused one changes
// nothing.
func TestRestore_IsRefusedWhileAJobIsQueuedOrRunning(t *testing.T) {
	g := newRestoreRig(t)
	first := g.firstBackup()
	hold := make(chan struct{})
	g.dump.fn = func(ctx context.Context, s string, w io.Writer) (DumpInfo, error) {
		if s == "other" {
			select {
			case <-hold:
			case <-ctx.Done():
				return DumpInfo{}, ctx.Err()
			}
		}
		return okDump(ctx, s, w)
	}
	other, err := g.r.Submit(Request{Kind: "service", Subject: "other", Trigger: TriggerManual, Dest: g.dest, DestName: "disk"})
	if err != nil {
		t.Fatal(err)
	}
	queued, err := g.r.Submit(Request{Kind: "service", Subject: "db", Trigger: TriggerManual, Dest: g.dest, DestName: "disk"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = g.r.Submit(g.request(ModeReplace, first.BackupID)); !errors.Is(err, ErrBusy) {
		t.Fatalf("a restore of a subject with a queued job = %v", err)
	}
	close(hold)
	g.wait(other)
	g.wait(queued)
}

// A retry that waits still counts for everyone but a restore: a backup the
// user asks for, or the scheduler, must not start one beside it.
func TestBackup_IsStillRefusedWhileARetryWaits(t *testing.T) {
	g := newRestoreRig(t, func(c *Config) { c.RetryDelays = []time.Duration{time.Hour} })
	g.firstBackup()
	g.retryWaiting()
	if !g.r.Busy("service", "db") {
		t.Fatal("a subject waiting for its retry reads as idle")
	}
	_, err := g.r.Submit(Request{Kind: "service", Subject: "db", Trigger: TriggerManual, Dest: g.dest, DestName: "disk", IfIdle: true})
	if !errors.Is(err, ErrBusy) {
		t.Fatalf("back up now while a retry waits = %v", err)
	}
	if g.pendingRetries() != 1 {
		t.Fatal("a refused backup cancelled the retry")
	}
}

// A MySQL restore run over a Postgres dump drops the database, creates it
// empty and then fails to read the dump, so a backup is only ever put back
// into the kind of service it came from, before anything runs.
func TestRestore_RefusesABackupOfAnotherKindOfService(t *testing.T) {
	for _, mode := range []string{ModeReplace, ModeCopy, ModeUndo} {
		t.Run(mode, func(t *testing.T) {
			g := newRestoreRig(t)
			first := g.firstBackup()
			calls, rcalls := len(g.log.all()), len(g.rs.log())
			g.rs.recipe = "mysql"

			j := g.restore(mode, first.BackupID)
			if j.State != JobFailed || !strings.Contains(j.Error, "postgres") || !strings.Contains(j.Error, "mysql") {
				t.Fatalf("job = %+v", j)
			}
			g.untouched(first, calls, rcalls)
		})
	}
}

// A restore that failed before it changed anything must not take away the
// way back from the one before it.
func TestRestore_AFailedSwapThatChangedNothingKeepsThePreviousUndoRecord(t *testing.T) {
	g := newRestoreRig(t)
	first := g.firstBackup()
	notReplaced := fmt.Errorf("%w: the restore failed (exit 1): boom", ErrNotReplaced)

	g.rp.fn = func(context.Context) error { return notReplaced }
	if j := g.restore(ModeReplace, first.BackupID); j.State != JobFailed {
		t.Fatalf("restore = %+v", j)
	}
	if rec, ok := g.undoRecord(); ok {
		t.Fatalf("a restore that replaced nothing left an undo record: %+v", rec)
	}

	g.rp.fn = nil
	if j := g.restore(ModeReplace, first.BackupID); j.State != JobSucceeded {
		t.Fatalf("restore = %+v", j)
	}
	before, ok := g.undoRecord()
	if !ok {
		t.Fatal("a restore that worked left no undo record")
	}
	g.rp.fn = func(context.Context) error { return notReplaced }
	if j := g.restore(ModeReplace, first.BackupID); j.State != JobFailed {
		t.Fatalf("restore = %+v", j)
	}
	if after, _ := g.undoRecord(); after != before {
		t.Fatalf("undo record after a failed restore = %+v, was %+v", after, before)
	}
}

// What is already in the guest is not the job's to remove, so a copy that
// already exists is reported and left alone.
func TestRestoreCopy_NeverDropsACopyItDidNotCreate(t *testing.T) {
	g := newRestoreRig(t)
	first := g.firstBackup()
	g.rs.restore = func(_ context.Context, db string, r io.Reader) error {
		if db != copyName {
			return nil
		}
		return fmt.Errorf("%w: %s", ErrCopyExists, db)
	}
	j := g.restore(ModeCopy, first.BackupID)
	if j.State != JobFailed || !strings.Contains(j.Error, "already exists") {
		t.Fatalf("job = %+v", j)
	}
	if slices.Contains(g.rs.log(), "drop:"+copyName) {
		t.Fatalf("the existing copy was dropped: %v", g.rs.log())
	}
}

func TestNewCopyName_IsNotLikelyToRepeat(t *testing.T) {
	at := time.Date(2026, 12, 2, 4, 0, 0, 0, time.UTC)
	name := NewCopyName("app", at)
	if !ValidCopyName(name) {
		t.Fatalf("%q is not a valid copy name", name)
	}
	if suffix := name[strings.LastIndex(name, "_")+1:]; len(suffix) < 12 {
		t.Fatalf("%q has %d random hex digits, want 48 bits of them", name, len(suffix))
	}
}

// Every name made from a database name has to fit under the engines' 63-byte
// identifier limit, and the checks on those names must agree with each other.
func TestDatabaseNames_EveryLengthFitsEveryNameMadeFromIt(t *testing.T) {
	at := time.Date(2026, 12, 2, 4, 0, 0, 0, time.UTC)
	for n := 1; n <= MaxDatabaseName+1; n++ {
		db := strings.Repeat("a", n)
		supported := n <= MaxDatabaseName
		if got := scratchBase.MatchString(db); got != supported {
			t.Errorf("length %d: scratchBase = %v, want %v", n, got, supported)
		}
		if !supported {
			continue
		}
		if scratch := db + scratchSuffix; len(scratch) > 63 {
			t.Errorf("length %d: scratch name is %d bytes", n, len(scratch))
		}
		if copied := NewCopyName(db, at); len(copied) > 63 || !ValidCopyName(copied) {
			t.Errorf("length %d: copy name %q (%d bytes) is refused or too long", n, copied, len(copied))
		}
	}
	if ValidCopyName(NewCopyName(strings.Repeat("a", MaxDatabaseName+1), at)) {
		t.Error("a copy of a database with too long a name was accepted")
	}
}

// A swap that is still running when the daemon is told to stop is not cut
// off, but nothing waits for it for as long as a dump may run.
func TestRunner_ShutdownDoesNotWaitForeverForASwap(t *testing.T) {
	g := newRestoreRig(t, func(c *Config) { c.ShutdownWait = 20 * time.Millisecond })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ran := make(chan struct{})
	go func() { g.r.Run(ctx); close(ran) }()
	first := g.wait(g.submit("service", "db", 0))
	if first.State != JobSucceeded {
		t.Fatalf("first backup = %+v", first)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	letGo := func() { once.Do(func() { close(release) }) }
	t.Cleanup(letGo)
	g.rp.fn = func(context.Context) error {
		close(entered)
		<-release
		return nil
	}
	jid, err := g.r.Submit(g.request(ModeReplace, first.BackupID))
	if err != nil {
		t.Fatal(err)
	}
	<-entered
	cancel()
	select {
	case <-ran:
	case <-time.After(3 * time.Second):
		t.Fatal("Run is still waiting for a swap it cannot cancel")
	}
	letGo()
	if j := g.wait(jid); j.State != JobSucceeded {
		t.Fatalf("the swap was cut off: %+v", j)
	}
}
