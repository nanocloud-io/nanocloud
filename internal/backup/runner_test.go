package backup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nanocloud-io/nanocloud/internal/backup/backuptest"
)

var errInjected = errors.New("injected failure")

type dumpFunc func(ctx context.Context, service string, w io.Writer) (DumpInfo, error)

type fakeDumper struct {
	fn      dumpFunc
	entered chan struct{} // one value per call, for tests that act mid-dump
}

func (f *fakeDumper) Dump(ctx context.Context, service string, w io.Writer) (DumpInfo, error) {
	select {
	case f.entered <- struct{}{}:
	default:
	}
	return f.fn(ctx, service, w)
}

func okInfo() DumpInfo {
	return DumpInfo{
		File:   "dump.pgdump",
		Spec:   ServiceSpec{Recipe: "postgres", Size: "small", Params: map[string]string{"database": "app"}},
		Counts: &Counts{Tables: 3, RowsEstimate: 120},
	}
}

const payload = "PGDMP-not-really-a-dump-but-bytes-are-bytes"

func okDump(_ context.Context, _ string, w io.Writer) (DumpInfo, error) {
	_, err := io.WriteString(w, payload)
	return okInfo(), err
}

// blockDump runs until its job is cancelled or times out.
func blockDump(ctx context.Context, _ string, w io.Writer) (DumpInfo, error) {
	_, _ = io.WriteString(w, payload) // so there is something staged to clean up
	<-ctx.Done()
	return DumpInfo{}, ctx.Err()
}

// clock is a Now that moves one second on every read, so no two events share
// a time and the order of Started is the order jobs ran in.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(time.Second)
	return c.t
}

func (c *clock) set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = t
}

// failDest records every Put and can refuse the one for a given file.
type failDest struct {
	Destination
	failOn string

	mu   sync.Mutex
	puts []string
}

func (d *failDest) Put(ctx context.Context, key ObjectKey, r io.Reader) (int64, error) {
	p, _ := key.Path() //nolint:errcheck // the key was built by NewKey
	d.mu.Lock()
	d.puts = append(d.puts, p)
	d.mu.Unlock()
	if d.failOn != "" && strings.HasSuffix(p, "/"+d.failOn) {
		return 0, errInjected
	}
	return d.Destination.Put(ctx, key, r)
}

func (d *failDest) files() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []string
	for _, p := range d.puts {
		out = append(out, p[strings.LastIndex(p, "/")+1:])
	}
	return out
}

type rig struct {
	t     *testing.T
	store *Store
	mem   *MemDestination
	dest  *failDest
	stage string
	dump  *fakeDumper
	rs    *fakeRestorer
	clk   *clock
	ev    *evlog
	r     *Runner
}

func newRig(t *testing.T, fn dumpFunc, mod ...func(*Config)) *rig {
	t.Helper()
	g := &rig{t: t, store: openStore(t), mem: NewMemDestination(Placement{Level: 1}),
		stage: filepath.Join(t.TempDir(), "backups", ".staging"),
		dump:  &fakeDumper{fn: fn, entered: make(chan struct{}, 16)}, rs: newFakeRestorer(),
		clk: &clock{t: time.Date(2026, 12, 2, 4, 0, 0, 0, time.UTC)}, ev: &evlog{}}
	g.dest = &failDest{Destination: g.mem}
	cfg := Config{Store: g.store, StagingDir: g.stage, Dumper: g.dump, Restorer: g.rs, Hostname: "closet",
		Version: "v0.1.97", Now: g.clk.now, Events: g.ev.add, Location: time.UTC}
	for _, m := range mod {
		m(&cfg)
	}
	var err error
	if g.r, err = New(cfg); err != nil {
		t.Fatal(err)
	}
	return g
}

func (g *rig) start() {
	g.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { g.r.Run(ctx); close(done) }()
	g.t.Cleanup(func() { cancel(); <-done })
}

func (g *rig) submit(kind, subject string, size int64) string {
	g.t.Helper()
	id, err := g.r.Submit(Request{Kind: kind, Subject: subject, Trigger: "manual", Dest: g.dest, DestName: "disk", Size: size})
	if err != nil {
		g.t.Fatal(err)
	}
	return id
}

func (g *rig) wait(id string) Job {
	g.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	j, err := g.r.Wait(ctx, id)
	if err != nil {
		g.t.Fatalf("waiting for job %s: %v", id, err)
	}
	return j
}

// nothingLeft is what a job that did not produce a backup must leave: no
// object in the destination, nothing in staging, no good backup recorded and
// no in-flight record.
func (g *rig) nothingLeft(subject string) {
	g.t.Helper()
	p, err := NewPrefix(g.store.BoxID(), "", "")
	if err != nil {
		g.t.Fatal(err)
	}
	objs, err := g.mem.List(context.Background(), p)
	if err != nil || len(objs) != 0 {
		g.t.Errorf("destination holds %v (err %v)", objs, err)
	}
	if es, rerr := os.ReadDir(g.stage); rerr == nil && len(es) != 0 {
		g.t.Errorf("staging still holds %d entries", len(es))
	}
	st, err := g.store.Load()
	if err != nil {
		g.t.Fatal(err)
	}
	if rec := g.status(subject); rec.LastOKID != "" {
		g.t.Errorf("a failed job recorded a last good backup: %+v", rec)
	}
	if len(st.Inflight) != 0 {
		g.t.Errorf("in-flight record left behind: %v", st.Inflight)
	}
}

func TestRunner_OneJobAtATime(t *testing.T) {
	var active, peak atomic.Int32
	g := newRig(t, func(ctx context.Context, s string, w io.Writer) (DumpInfo, error) {
		n := active.Add(1)
		defer active.Add(-1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
		return okDump(ctx, s, w)
	})
	var ids []string
	for _, n := range []string{"a", "b", "c", "d"} {
		ids = append(ids, g.submit("service", n, 0))
	}
	g.start()
	for _, id := range ids {
		if j := g.wait(id); j.State != JobSucceeded {
			t.Fatalf("job %s ended %s: %s", id, j.State, j.Error)
		}
	}
	if peak.Load() != 1 {
		t.Fatalf("%d jobs ran at once, want 1", peak.Load())
	}
}

func TestRunner_DatabasesFirst(t *testing.T) {
	g := newRig(t, okDump)
	// Queued before the worker exists, so only the ordering rules decide.
	names := map[string]string{
		g.submit("vm", "big", 100):      "big",
		g.submit("vm", "small", 10):     "small",
		g.submit("service", "alpha", 0): "alpha",
		g.submit("service", "beta", 0):  "beta",
	}
	g.start()
	var jobs []Job
	for id := range names {
		jobs = append(jobs, g.wait(id))
	}
	slices.SortFunc(jobs, func(a, b Job) int { return int(a.StartedUnix - b.StartedUnix) })
	var got []string
	for _, j := range jobs {
		got = append(got, j.Subject)
	}
	if want := []string{"alpha", "beta", "small", "big"}; !slices.Equal(got, want) {
		t.Fatalf("ran in order %v, want %v", got, want)
	}
}

func TestRunner_FailedJobLeavesNothingAndNoLastOK(t *testing.T) {
	tests := []struct {
		name    string
		dump    dumpFunc
		failOn  string
		timeout time.Duration
		cancel  bool
		want    JobState
	}{
		{name: "dump fails", want: JobFailed, dump: func(_ context.Context, _ string, w io.Writer) (DumpInfo, error) {
			_, _ = io.WriteString(w, payload)
			return DumpInfo{}, errInjected
		}},
		{name: "dump is empty", want: JobFailed, dump: func(context.Context, string, io.Writer) (DumpInfo, error) {
			return okInfo(), nil
		}},
		{name: "data upload fails", want: JobFailed, dump: okDump, failOn: "dump.pgdump"},
		{name: "signature upload fails", want: JobFailed, dump: okDump, failOn: SigFile},
		{name: "manifest upload fails", want: JobFailed, dump: okDump, failOn: "manifest.json"},
		{name: "cancelled mid-dump", want: JobCancelled, dump: blockDump, cancel: true},
		{name: "timed out", want: JobFailed, dump: blockDump, timeout: 30 * time.Millisecond},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := newRig(t, tc.dump, func(c *Config) { c.Timeout = tc.timeout })
			g.dest.failOn = tc.failOn
			id := g.submit("service", "db", 0)
			g.start()
			if tc.cancel {
				<-g.dump.entered
				if err := g.r.Cancel(id); err != nil {
					t.Fatal(err)
				}
			}
			if j := g.wait(id); j.State != tc.want {
				t.Fatalf("job ended %s (%s), want %s", j.State, j.Error, tc.want)
			}
			g.nothingLeft("db")
		})
	}
}

// A manifest-less folder on a real disk is what Sweep exists for, but a job
// that has already failed should not be the one leaving it.
func TestRunner_LateFailureLeavesNoFolderOnDisk(t *testing.T) {
	g := newRig(t, okDump)
	f, root := newTestFolder(t)
	g.dest = &failDest{Destination: f, failOn: "manifest.json"}
	id := g.submit("service", "db", 0)
	g.start()
	if j := g.wait(id); j.State != JobFailed {
		t.Fatalf("job ended %s", j.State)
	}
	if len(g.dest.files()) != 3 {
		t.Fatalf("stored %v: the failure did not come after the data and signature", g.dest.files())
	}
	subject := filepath.Join(root, "nanocloud", g.store.BoxID(), "service", "db")
	if es, err := os.ReadDir(subject); err == nil && len(es) != 0 {
		t.Fatalf("backup folders left in %s: %v", subject, es)
	}
}

func TestBackup_ContainsOnlyAllowlistedFiles(t *testing.T) {
	g := newRig(t, okDump)
	id := g.submit("service", "db", 0)
	g.start()
	if j := g.wait(id); j.State != JobSucceeded {
		t.Fatalf("job ended %s: %s", j.State, j.Error)
	}
	if len(g.dest.files()) == 0 {
		t.Fatal("nothing was stored, so there is nothing to check")
	}
	for _, p := range g.dest.puts {
		k, err := ParseKey(p)
		if err != nil {
			t.Errorf("stored %q, which is not a backup key: %v", p, err)
			continue
		}
		file := p[strings.LastIndex(p, "/")+1:]
		if file != "manifest.json" && file != SigFile && file != "verify.json" && CheckFile("service", file) != nil {
			t.Errorf("stored %s, a file a service backup may not hold (%v)", p, k)
		}
	}
	if es, err := os.ReadDir(g.stage); err == nil && len(es) != 0 {
		t.Errorf("staging was not emptied: %v", es)
	}

	// A dump may not choose a name that is not on the list, or one that would
	// replace the manifest or the signature.
	for _, bad := range []string{"service_ed25519", "../../escape", "manifest.json", SigFile, "dump.pgdump/x", ""} {
		t.Run("refuses "+bad, func(t *testing.T) {
			g := newRig(t, func(ctx context.Context, s string, w io.Writer) (DumpInfo, error) {
				info, err := okDump(ctx, s, w)
				info.File = bad
				return info, err
			})
			id := g.submit("service", "db", 0)
			g.start()
			if j := g.wait(id); j.State != JobFailed {
				t.Fatalf("job ended %s", j.State)
			}
			if len(g.dest.files()) != 0 {
				t.Fatalf("stored %v", g.dest.files())
			}
			g.nothingLeft("db")
		})
	}
}

func TestRunner_SuccessWritesSignedManifestLast(t *testing.T) {
	var during State
	g := newRig(t, nil)
	g.dump.fn = func(ctx context.Context, s string, w io.Writer) (DumpInfo, error) {
		var err error
		if during, err = g.store.Load(); err != nil {
			t.Error(err)
		}
		return okDump(ctx, s, w)
	}
	id := g.submit("service", "db", 0)
	g.start()
	job := g.wait(id)
	if job.State != JobSucceeded {
		t.Fatalf("job ended %s: %s", job.State, job.Error)
	}

	if want := []string{"dump.pgdump", SigFile, "manifest.json", "verify.json"}; !slices.Equal(g.dest.files(), want) {
		t.Fatalf("stored %v, want %v", g.dest.files(), want)
	}
	var rec InflightRecord
	if len(during.Inflight) != 1 {
		t.Fatalf("%d in-flight records during the dump, want 1", len(during.Inflight))
	}
	if err := json.Unmarshal(during.Inflight[id], &rec); err != nil || rec.Subject != "db" ||
		rec.Destination != "disk" || rec.Phase != StepDump || !strings.HasPrefix(rec.Staging, g.stage) {
		t.Fatalf("in-flight record = %+v (%v)", rec, err)
	}

	ctx := context.Background()
	get := func(file string) []byte {
		t.Helper()
		k, err := NewKey(g.store.BoxID(), "service", "db", job.BackupID, file)
		if err != nil {
			t.Fatal(err)
		}
		rc, err := g.mem.Get(ctx, k)
		if err != nil {
			t.Fatal(err)
		}
		defer rc.Close() //nolint:errcheck // in-memory reader
		b, err := io.ReadAll(rc)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	pub, err := g.store.PublicKey()
	if err != nil {
		t.Fatal(err)
	}
	m, err := Check(pub, get("manifest.json"), get(SigFile), "nanocloud/"+g.store.BoxID()+"/service/db/"+job.BackupID+"/manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(payload))
	if len(m.Files) != 1 || m.Files[0].SHA256 != hex.EncodeToString(sum[:]) || m.Files[0].Bytes != int64(len(payload)) ||
		m.Trigger != "manual" || m.Hostname != "closet" || m.Counts == nil || m.Counts.Tables != 3 ||
		m.Spec.ServiceSpec == nil || m.Spec.Params["database"] != "app" {
		t.Fatalf("manifest = %+v", m)
	}
	if !bytes.Equal(get("dump.pgdump"), []byte(payload)) {
		t.Fatal("the stored dump is not what the dumper wrote")
	}

	st, err := g.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	var status StatusRecord
	if err = json.Unmarshal(st.Status["service/db"], &status); err != nil || status.LastOKID != job.BackupID {
		t.Fatalf("status = %+v (%v)", status, err)
	}
	if len(st.Inflight) != 0 {
		t.Fatalf("in-flight record kept after success: %v", st.Inflight)
	}
	if es, rerr := os.ReadDir(g.stage); rerr == nil && len(es) != 0 {
		t.Fatalf("staging not emptied: %v", es)
	}
	if job.Bytes != int64(len(payload)) {
		t.Fatalf("progress = %d bytes, want %d", job.Bytes, len(payload))
	}
}

func TestRunner_StoresClampedLastRun(t *testing.T) {
	real := time.Date(2026, 12, 2, 4, 0, 0, 0, time.UTC)
	var g *rig
	g = newRig(t, func(ctx context.Context, s string, w io.Writer) (DumpInfo, error) {
		g.clk.set(real) // the clock is corrected while the job runs
		return okDump(ctx, s, w)
	})
	g.clk.set(real.Add(36 * time.Hour)) // the job starts on a clock that is ahead
	id := g.submit("service", "db", 0)
	g.start()
	if j := g.wait(id); j.State != JobSucceeded {
		t.Fatalf("job ended %s: %s", j.State, j.Error)
	}
	st, err := g.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	var rec StatusRecord
	if err = json.Unmarshal(st.Status["service/db"], &rec); err != nil {
		t.Fatal(err)
	}
	if rec.LastRunUnix > rec.LastOKUnix {
		t.Fatalf("last run %s is later than the time it was recorded, %s",
			time.Unix(rec.LastRunUnix, 0).UTC(), time.Unix(rec.LastOKUnix, 0).UTC())
	}
}

func TestRunner_SecretInADumperErrorNeverReachesTheRecord(t *testing.T) {
	c := backuptest.New(t)
	captureLog(t, c)
	pw := c.Plant("service-password")
	g := newRig(t, func(_ context.Context, _ string, w io.Writer) (DumpInfo, error) {
		_, _ = io.WriteString(w, payload)
		// The stderr tail of a guest tool that echoes what it was given,
		// in the shapes a tool prints it, with control characters mixed in.
		return DumpInfo{}, fmt.Errorf("pg_dump: \x1b[31mconnection to postgres://app:%s@10.0.0.2/db failed\x00 (password %s)", pw, pw)
	})
	if err := g.store.Update(func(st *State) error {
		st.Keys = map[string]secret{"service-password": secret(pw)}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	id := g.submit("service", "db", 0)
	g.start()
	j := g.wait(id)
	if j.State != JobFailed || !strings.Contains(j.Error, redacted) || strings.ContainsAny(j.Error, "\x1b\x00") {
		t.Fatalf("job = %s %q: the error was not redacted, so this test proves nothing", j.State, j.Error)
	}
	all, err := json.Marshal(g.r.Jobs())
	if err != nil {
		t.Fatal(err)
	}
	c.Capture("jobs", all)
	c.CaptureString("job error", j.Error)
	c.Capture("backups.json outside keys", withoutKeysField(t, g.store.file.Path(), pw))
	c.CaptureDir(g.stage)

	// A secret that reached a manifest cannot be taken back, so it stops the job.
	g2 := newRig(t, func(_ context.Context, _ string, w io.Writer) (DumpInfo, error) {
		_, _ = io.WriteString(w, payload)
		info := okInfo()
		info.Spec.Params = map[string]string{"database": pw}
		return info, nil
	})
	if err = g2.store.Update(func(st *State) error {
		st.Keys = map[string]secret{"service-password": secret(pw)}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	id = g2.submit("service", "db", 0)
	g2.start()
	j = g2.wait(id)
	if j.State != JobFailed {
		t.Fatalf("a manifest carrying a secret was written: %s", j.State)
	}
	c.CaptureString("manifest refusal", j.Error)
	g2.nothingLeft("db")
	c.Check()
}

func TestRunner_JobErrorIsBounded(t *testing.T) {
	g := newRig(t, func(context.Context, string, io.Writer) (DumpInfo, error) {
		return DumpInfo{}, errors.New(strings.Repeat("é", 10000))
	})
	id := g.submit("service", "db", 0)
	g.start()
	j := g.wait(id)
	if len(j.Error) > maxJobError+len("…") || !strings.HasSuffix(j.Error, "…") {
		t.Fatalf("recorded %d bytes of error", len(j.Error))
	}
}

func TestRunner_CancelledQueuedJobNeverRuns(t *testing.T) {
	var mu sync.Mutex
	var ran []string
	g := newRig(t, func(ctx context.Context, s string, w io.Writer) (DumpInfo, error) {
		mu.Lock()
		ran = append(ran, s)
		mu.Unlock()
		return okDump(ctx, s, w)
	})
	id := g.submit("service", "db", 0)
	if err := g.r.Cancel(id); err != nil {
		t.Fatal(err)
	}
	if err := g.r.Cancel(id); !errors.Is(err, ErrNoJob) {
		t.Fatalf("cancelling a finished job = %v, want ErrNoJob", err)
	}
	g.start()
	if j := g.wait(id); j.State != JobCancelled {
		t.Fatalf("job ended %s", j.State)
	}
	g.wait(g.submit("service", "other", 0))
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(ran, []string{"other"}) {
		t.Fatalf("dumped %v, want only the job that was not cancelled", ran)
	}
}

func TestRunner_RefusesDestinationsThatNeedEncryption(t *testing.T) {
	g := newRig(t, okDump)
	nas := &failDest{Destination: NewMemDestination(Placement{Level: 3, NonLocal: true})}
	if _, err := g.r.Submit(Request{Kind: "service", Subject: "db", Dest: nas}); err == nil {
		t.Fatal("a plaintext backup was accepted for a non-local destination")
	}
}

// staged is the reserve the host keeps free, as the folder destination
// computes it for a small disk, and the rest of what StagingSpace may report.
const stagedReserve = 5 << 30

// A guest chooses how much it dumps, and staging shares a disk with the VMs.
func TestRunner_ADumpThatOutgrowsTheHostIsStopped(t *testing.T) {
	var written atomic.Int64
	g := newRig(t, func(_ context.Context, _ string, w io.Writer) (DumpInfo, error) {
		chunk := make([]byte, 64<<10)
		// Ends by itself so that a missing cap fails the test instead of hanging it.
		for written.Load() < 64<<20 {
			n, err := w.Write(chunk)
			written.Add(int64(n))
			if err != nil {
				return DumpInfo{}, err
			}
		}
		return okInfo(), nil
	}, func(c *Config) {
		c.StagingSpace = func() (int64, int64, error) { return stagedReserve + 1<<20, 100 << 30, nil }
	})
	id := g.submit("service", "db", 0)
	g.start()
	if j := g.wait(id); j.State != JobFailed || !strings.Contains(j.Error, "room") {
		t.Fatalf("job = %s %q, want it stopped for lack of room", j.State, j.Error)
	}
	if n := written.Load(); n > 2<<20 {
		t.Fatalf("%d bytes were staged with 1 MiB of room", n)
	}
	g.nothingLeft("db")
}

// The room is also looked at while the dump runs: another job, or a guest's
// own disk image growing, may take it after the first look.
func TestRunner_ADumpIsStoppedWhenTheHostRunsOutOfRoomMidway(t *testing.T) {
	var free, written atomic.Int64
	free.Store(100 << 30)
	g := newRig(t, func(_ context.Context, _ string, w io.Writer) (DumpInfo, error) {
		chunk := make([]byte, 64<<10)
		for written.Load() < 64<<20 {
			n, err := w.Write(chunk)
			if written.Add(int64(n)) >= 3<<20 {
				free.Store(1 << 30)
			}
			if err != nil {
				return DumpInfo{}, err
			}
		}
		return okInfo(), nil
	}, func(c *Config) {
		c.StageCheckEvery = 1 << 20
		c.StagingSpace = func() (int64, int64, error) { return free.Load(), 100 << 30, nil }
	})
	id := g.submit("service", "db", 0)
	g.start()
	if j := g.wait(id); j.State != JobFailed || !strings.Contains(j.Error, "space") {
		t.Fatalf("job = %s %q, want it stopped for lack of space", j.State, j.Error)
	}
	if n := written.Load(); n > 8<<20 {
		t.Fatalf("%d bytes were staged after the room ran out", n)
	}
	g.nothingLeft("db")
}

// What a restore fetches is bounded by what the manifest says, but a backup
// bigger than the host can stage must not be started either.
func TestRestore_AFetchThatCannotBeStagedIsRefused(t *testing.T) {
	var room atomic.Int64
	room.Store(1 << 40)
	g := newRestoreRig(t, func(c *Config) {
		c.StagingSpace = func() (int64, int64, error) { return room.Load(), 100 << 30, nil }
	})
	first := g.firstBackup()
	calls, rcalls := len(g.log.all()), len(g.rs.log())
	room.Store(stagedReserve + 10) // the dump is longer than that
	for _, mode := range []string{ModeReplace, ModeCopy} {
		j := g.restore(mode, first.BackupID)
		if j.State != JobFailed || !strings.Contains(j.Error, "room") {
			t.Fatalf("%s: job = %+v", mode, j)
		}
		g.untouched(first, calls, rcalls)
	}
}

// The room is looked at again while a restore stages its dump, as it is for a
// backup: the first look can be right and the disk full a moment later.
func TestRestore_AFetchIsStoppedWhenTheHostRunsOutOfRoomMidway(t *testing.T) {
	var armed atomic.Bool
	var looks atomic.Int64
	g := newRestoreRig(t, func(c *Config) {
		c.StageCheckEvery = 1
		c.StagingSpace = func() (int64, int64, error) {
			if armed.Load() && looks.Add(1) > 1 {
				return 1 << 30, 100 << 30, nil // under the reserve
			}
			return 100 << 30, 100 << 30, nil
		}
	})
	first := g.firstBackup()
	armed.Store(true)
	calls, rcalls := len(g.log.all()), len(g.rs.log())
	for _, mode := range []string{ModeReplace, ModeCopy} {
		looks.Store(0)
		j := g.restore(mode, first.BackupID)
		if j.State != JobFailed || !strings.Contains(j.Error, "space") {
			t.Fatalf("%s: job = %+v, want it stopped for lack of space", mode, j)
		}
		g.untouched(first, calls, rcalls)
	}
}

// The runner's last look at a manifest only knows the secrets backups.json
// holds. A service's own password reaches it only if the dumper let it
// through, and keeping it out is the services manager's job, not the runner's.
func TestRunner_ManifestTripwireOnlySeesWhatTheStoreHolds(t *testing.T) {
	const known, unknown = "store_held_secret_1", "service_only_secret_2"
	for name, tc := range map[string]struct {
		leak string
		want JobState
	}{"a key the store holds": {known, JobFailed}, "a secret only the service knows": {unknown, JobSucceeded}} {
		t.Run(name, func(t *testing.T) {
			g := newRig(t, func(_ context.Context, _ string, w io.Writer) (DumpInfo, error) {
				_, _ = io.WriteString(w, payload)
				info := okInfo()
				info.Spec.Params = map[string]string{"database": tc.leak}
				return info, nil
			})
			if err := g.store.Update(func(st *State) error {
				st.Keys = map[string]secret{"key": secret(known)}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			id := g.submit("service", "db", 0)
			g.start()
			if j := g.wait(id); j.State != tc.want {
				t.Fatalf("job = %s %q, want %s", j.State, j.Error, tc.want)
			}
		})
	}
}
