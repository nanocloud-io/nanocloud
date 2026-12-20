package backup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeRestorer is a guest that records what the drill asks of it.
type fakeRestorer struct {
	mu         sync.Mutex
	calls      []string
	free, need int64
	freeErr    error
	restore    func(ctx context.Context, db string, r io.Reader) error
	recipe     string // what Recipe says the service is
	counts     Counts
	restored   []byte
	dropCtxErr []error // ctx.Err() as each DropCopy saw it
	entered    chan struct{}
}

func newFakeRestorer() *fakeRestorer {
	return &fakeRestorer{recipe: "postgres", free: 1 << 30, need: 1 << 20, counts: Counts{Tables: 3, RowsEstimate: 120},
		entered: make(chan struct{}, 4)}
}

func (f *fakeRestorer) note(c string) {
	f.mu.Lock()
	f.calls = append(f.calls, c)
	f.mu.Unlock()
}

func (f *fakeRestorer) log() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

func (f *fakeRestorer) Recipe(string) (string, error) { return f.recipe, nil }

func (f *fakeRestorer) Free(context.Context, string) (int64, int64, error) {
	f.note("free")
	return f.free, f.need, f.freeErr
}

func (f *fakeRestorer) RestoreCopy(ctx context.Context, _, db string, r io.Reader) error {
	f.note("restore:" + db)
	select {
	case f.entered <- struct{}{}:
	default:
	}
	if f.restore != nil {
		return f.restore(ctx, db, r)
	}
	b, err := io.ReadAll(r)
	f.mu.Lock()
	f.restored = b
	f.mu.Unlock()
	return err
}

func (f *fakeRestorer) Counts(_ context.Context, _, db string) (Counts, error) {
	f.note("counts:" + db)
	return f.counts, nil
}

func (f *fakeRestorer) DropCopy(ctx context.Context, _, db string) error {
	f.note("drop:" + db)
	f.mu.Lock()
	f.dropCtxErr = append(f.dropCtxErr, ctx.Err())
	f.mu.Unlock()
	return nil
}

func blockRestore(ctx context.Context, _ string, _ io.Reader) error {
	<-ctx.Done()
	return ctx.Err()
}

// runDB takes one database backup and returns the finished job.
func (g *rig) runDB() Job {
	g.t.Helper()
	id := g.submit("service", "db", 0)
	g.start()
	return g.wait(id)
}

func (g *rig) verifyOf(j Job) Verify {
	g.t.Helper()
	v, err := ReadVerify(context.Background(), g.mem, g.store.BoxID(), "service", "db", j.BackupID)
	if err != nil {
		g.t.Fatalf("reading verify.json: %v", err)
	}
	return v
}

func (g *rig) complete(j Job) bool {
	g.t.Helper()
	ok, err := Complete(context.Background(), g.mem, g.store.BoxID(), "service", "db", j.BackupID)
	if err != nil {
		g.t.Fatal(err)
	}
	return ok
}

func (g *rig) lastOK() bool {
	g.t.Helper()
	return g.status("db").LastOKID != ""
}

func TestDrill_RunsAfterEveryDatabaseBackup(t *testing.T) {
	g := newRig(t, okDump)
	j := g.runDB()
	if j.State != JobSucceeded || j.Verify != VerifyVerified {
		t.Fatalf("job ended %s (verify %q): %s", j.State, j.Verify, j.Error)
	}
	want := []string{"free", "drop:app_nc_verify", "restore:app_nc_verify", "counts:app_nc_verify", "drop:app_nc_verify"}
	if got := g.rs.log(); !slices.Equal(got, want) {
		t.Fatalf("the guest was asked %v, want %v", got, want)
	}
	if string(g.rs.restored) != payload {
		t.Fatalf("the scratch copy was fed %q, not the dump", g.rs.restored)
	}
	v := g.verifyOf(j)
	if v.Result != VerifyVerified || v.Counts == nil || *v.Counts != (Counts{Tables: 3, RowsEstimate: 120}) || !v.Good() {
		t.Fatalf("verify.json = %+v", v)
	}
	if !g.lastOK() {
		t.Fatal("a verified backup was not recorded as good")
	}
}

// A restore that reports warnings has put the data in, so the drill still
// counts it: the verdict follows the counts, and the warning is kept as the
// reason instead of being dropped or turned into a failure.
func TestDrill_RestoredWithWarningsIsStillCounted(t *testing.T) {
	warn := func(context.Context, string, io.Reader) error {
		return fmt.Errorf("%w: pg_restore: error: permission denied to create extension \"file_fdw\"", ErrRestoredWithWarnings)
	}
	g := newRig(t, okDump)
	g.rs.restore = warn
	j := g.runDB()
	v := g.verifyOf(j)
	if j.State != JobSucceeded || v.Result != VerifyVerified || v.Counts == nil || !strings.Contains(v.Reason, "file_fdw") {
		t.Fatalf("job %s, verify.json = %+v: want verified with the warning as its reason", j.State, v)
	}

	g = newRig(t, okDump)
	g.rs.restore = warn
	g.rs.counts.Tables = 2
	if j = g.runDB(); j.Verify != VerifyFailed {
		t.Fatalf("warnings hid a wrong count: verify %q", j.Verify)
	}
}

func TestDrill_NeverRunsForAVM(t *testing.T) {
	g := newRig(t, okDump)
	id := g.submit("vm", "vm1", 1)
	g.start()
	g.wait(id)
	if got := g.rs.log(); len(got) != 0 {
		t.Fatalf("a VM backup drove the database drill: %v", got)
	}
}

func TestDrill_SkippedIsNotVerified(t *testing.T) {
	for name, tc := range map[string]struct {
		mod    func(*fakeRestorer)
		dump   dumpFunc
		reason string
	}{
		"not enough space": {mod: func(f *fakeRestorer) { f.free, f.need = 1100<<20, 2300<<20 }, reason: "has 1.1 GB free"},
		"free unreadable":  {mod: func(f *fakeRestorer) { f.freeErr = errInjected }, reason: "free space could not be checked"},
		"no counts": {dump: func(ctx context.Context, s string, w io.Writer) (DumpInfo, error) {
			info, err := okDump(ctx, s, w)
			info.Counts = nil
			return info, err
		}, reason: "no table counts"},
	} {
		t.Run(name, func(t *testing.T) {
			dump := tc.dump
			if dump == nil {
				dump = okDump
			}
			g := newRig(t, dump)
			if tc.mod != nil {
				tc.mod(g.rs)
			}
			j := g.runDB()
			if j.State != JobSucceeded || j.Verify != VerifyNotVerified {
				t.Fatalf("job ended %s (verify %q): %s", j.State, j.Verify, j.Error)
			}
			for _, c := range g.rs.log() {
				if strings.HasPrefix(c, "restore") {
					t.Fatalf("a skipped drill still restored: %v", g.rs.log())
				}
			}
			v := g.verifyOf(j)
			if v.Result != VerifyNotVerified || !strings.Contains(v.Reason, tc.reason) {
				t.Fatalf("verify.json = %+v, want not_verified mentioning %q", v, tc.reason)
			}
			if !v.Good() || !g.lastOK() {
				t.Fatal("a skipped drill must leave the backup good, only unverified")
			}
		})
	}
}

func TestDrill_FailedIsNotGood(t *testing.T) {
	for name, tc := range map[string]struct {
		mod func(*fakeRestorer)
	}{
		"restore error": {func(f *fakeRestorer) {
			f.restore = func(context.Context, string, io.Reader) error { return errors.New("psql: syntax error") }
		}},
		"a table is missing": {func(f *fakeRestorer) { f.counts.Tables = 2 }},
		"rows are far off":   {func(f *fakeRestorer) { f.counts.RowsEstimate = 60 }},
	} {
		t.Run(name, func(t *testing.T) {
			g := newRig(t, okDump)
			tc.mod(g.rs)
			j := g.runDB()
			if j.State != JobFailed || j.Verify != VerifyFailed {
				t.Fatalf("job ended %s (verify %q): %s", j.State, j.Verify, j.Error)
			}
			if !g.complete(j) {
				t.Fatal("a failed drill removed the backup")
			}
			v := g.verifyOf(j)
			if v.Result != VerifyFailed || v.Good() {
				t.Fatalf("verify.json = %+v counts as good", v)
			}
			if g.lastOK() {
				t.Fatal("a backup that failed its drill was recorded as the last good one")
			}

			// Retention must not read the newer, failed backup as a reason to
			// prune the older good ones.
			s := Subject{"service", "db"}
			items := []Item{
				{Subject: s, ID: "20261129T040000Z-aaaa", Trigger: "schedule", Good: true},
				{Subject: s, ID: "20261130T040000Z-bbbb", Trigger: "schedule", Good: true},
				{Subject: s, ID: j.BackupID, Trigger: "manual", Good: v.Good()},
			}
			now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
			if _, drop := Retain(items, map[Subject]Rules{s: {Daily: 1}}, now, time.UTC); len(drop) != 0 {
				t.Fatalf("retention pruned %v behind a backup that failed verification", drop)
			}
		})
	}
}

func TestDrill_FailureKeepsBackupButCleansStaging(t *testing.T) {
	g := newRig(t, okDump)
	g.rs.counts.Tables = 9
	j := g.runDB()
	if !strings.Contains(j.Error, "kept") {
		t.Fatalf("job error %q does not say the backup was kept", j.Error)
	}
	st, err := g.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Inflight) != 0 {
		t.Errorf("in-flight record left behind: %v", st.Inflight)
	}
	if es, rerr := os.ReadDir(g.stage); rerr == nil && len(es) != 0 {
		t.Errorf("staging still holds %d entries", len(es))
	}
}

func TestDrill_DropsTheScratchWhateverHappens(t *testing.T) {
	for name, tc := range map[string]struct {
		mod    func(*rig)
		cancel bool
	}{
		"passes": {},
		"restore fails": {mod: func(g *rig) {
			g.rs.restore = func(context.Context, string, io.Reader) error { return errInjected }
		}},
		"counts differ": {mod: func(g *rig) { g.rs.counts.Tables = 1 }},
		"cancelled midway": {cancel: true, mod: func(g *rig) {
			g.rs.restore = blockRestore
		}},
	} {
		t.Run(name, func(t *testing.T) {
			g := newRig(t, okDump)
			if tc.mod != nil {
				tc.mod(g)
			}
			id := g.submit("service", "db", 0)
			g.start()
			if tc.cancel {
				<-g.rs.entered
				if err := g.r.Cancel(id); err != nil {
					t.Fatal(err)
				}
			}
			j := g.wait(id)
			if tc.cancel {
				if j.State != JobCancelled {
					t.Fatalf("job ended %s", j.State)
				}
				g.nothingLeft("db")
			}
			log := g.rs.log()
			if len(log) < 3 || log[len(log)-1] != "drop:app_nc_verify" {
				t.Fatalf("the scratch database was not the last thing touched: %v", log)
			}
			for i, e := range g.rs.dropCtxErr {
				if e != nil {
					t.Errorf("drop %d ran on a dead context (%v), so a cancelled job leaves the copy behind", i, e)
				}
			}
		})
	}
}

func TestDrill_HasItsOwnTimeout(t *testing.T) {
	g := newRig(t, okDump, func(c *Config) { c.DrillTimeout = 50 * time.Millisecond })
	g.rs.restore = blockRestore
	j := g.runDB()
	if j.State != JobFailed || j.Verify != VerifyFailed {
		t.Fatalf("job ended %s (verify %q): %s", j.State, j.Verify, j.Error)
	}
	if v := g.verifyOf(j); !strings.Contains(v.Reason, "timed out") || !g.complete(j) {
		t.Fatalf("verify.json = %+v", v)
	}
}

func TestDrill_NothingSecretIsRecorded(t *testing.T) {
	const secret = "hunter2-very-secret"
	g := newRig(t, okDump, func(c *Config) { c.Redactor = NewRedactor([]byte(secret)) })
	g.rs.restore = func(context.Context, string, io.Reader) error {
		return errors.New("psql: password " + secret + " rejected")
	}
	j := g.runDB()
	raw, err := g.mem.Get(context.Background(), mustKey(t, g, j.BackupID, "verify.json"))
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(raw)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(data, []byte(secret)) || strings.Contains(j.Error, secret) {
		t.Fatalf("a secret reached the record: %s / %s", data, j.Error)
	}
}

func mustKey(t *testing.T, g *rig, id, file string) ObjectKey {
	t.Helper()
	k, err := NewKey(g.store.BoxID(), "service", "db", id, file)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func TestCountsMatch(t *testing.T) {
	want := Counts{Tables: 14, RowsEstimate: 1000}
	for name, tc := range map[string]struct {
		got Counts
		ok  bool
	}{
		"same":              {Counts{14, 1000}, true},
		"rows 10% more":     {Counts{14, 1100}, true},
		"rows 10% fewer":    {Counts{14, 900}, true},
		"rows 11% more":     {Counts{14, 1110}, false},
		"rows 11% fewer":    {Counts{14, 890}, false},
		"a table missing":   {Counts{13, 1000}, false},
		"an extra table":    {Counts{15, 1000}, false},
		"nothing came back": {Counts{}, false},
	} {
		if got := countsMatch(want, tc.got); got != tc.ok {
			t.Errorf("%s: countsMatch = %v, want %v", name, got, tc.ok)
		}
	}
	if !countsMatch(Counts{}, Counts{}) || countsMatch(Counts{}, Counts{RowsEstimate: 1}) {
		t.Error("an empty database must match only an empty copy")
	}
}

func TestReadVerify_RefusesWhatItCannotTrust(t *testing.T) {
	g := newRig(t, okDump)
	put := func(id, body string) {
		t.Helper()
		if _, err := g.mem.Put(context.Background(), mustKey(t, g, id, "verify.json"), strings.NewReader(body)); err != nil {
			t.Fatal(err)
		}
	}
	read := func(id string) (Verify, error) {
		return ReadVerify(context.Background(), g.mem, g.store.BoxID(), "service", "db", id)
	}
	if _, err := read("20261202T040000Z-0000"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a backup with no verify.json gave %v, want ErrNotFound", err)
	}
	for id, body := range map[string]string{
		"20261202T040000Z-0001": `{"format":1,"result":"fine"}`,
		"20261202T040000Z-0002": `{"format":2,"result":"verified"}`,
		"20261202T040000Z-0003": `not json`,
		"20261202T040000Z-0004": `{"format":1,"result":"verified","reason":"` + strings.Repeat("x", maxVerifyBytes) + `"}`,
	} {
		put(id, body)
		if v, err := read(id); err == nil || v.Good() {
			t.Errorf("accepted %.40s: %+v", body, v)
		}
	}
	if (Verify{}).Good() {
		t.Error("a zero Verify counts as good")
	}
}
