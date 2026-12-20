package backup

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// callLog is the order things happened in, across every fake.
type callLog struct {
	mu sync.Mutex
	l  []string
}

func (c *callLog) add(s string) {
	c.mu.Lock()
	c.l = append(c.l, s)
	c.mu.Unlock()
}

func (c *callLog) all() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.l)
}

// fakeHypervisor notes whether the job's staging was still there when each
// call came, since a libvirt job may be writing into it until it is aborted.
type fakeHypervisor struct {
	log      *callLog
	staging  string
	abortErr error
}

func (h *fakeHypervisor) seen() string {
	if _, err := os.Stat(h.staging); err != nil {
		return "staging gone"
	}
	return "staging present"
}

func (h *fakeHypervisor) Thaw(_ context.Context, vm string) error {
	h.log.add("thaw " + vm + ", " + h.seen())
	return nil
}

func (h *fakeHypervisor) AbortBackup(_ context.Context, vm string) error {
	h.log.add("abort " + vm + ", " + h.seen())
	return h.abortErr
}

// sweepDest is a destination that can sweep, like a Folder.
type sweepDest struct {
	Destination
	log      *callLog
	staging  string
	sweepErr error
}

func (d *sweepDest) Sweep(_ context.Context, box string) (int, error) {
	state := "staging present"
	if _, err := os.Stat(d.staging); err != nil {
		state = "staging gone"
	}
	d.log.add("sweep " + box[:2] + ", " + state)
	return 0, d.sweepErr
}

type recRig struct {
	t       *testing.T
	store   *Store
	stage   string // the daemon's staging directory
	log     *callLog
	ev      *evlog
	dest    *sweepDest
	hv      *fakeHypervisor
	cfg     RecoverConfig
	started time.Time
}

func newRecRig(t *testing.T) *recRig {
	t.Helper()
	g := &recRig{t: t, store: openStore(t), stage: filepath.Join(t.TempDir(), ".staging"), log: &callLog{}, ev: &evlog{},
		started: time.Date(2026, 12, 2, 4, 0, 0, 0, time.UTC)}
	g.dest = &sweepDest{Destination: NewMemDestination(Placement{Level: 1}), log: g.log}
	g.hv = &fakeHypervisor{log: g.log}
	g.cfg = RecoverConfig{Store: g.store, StagingDir: g.stage, Dests: map[string]Destination{"disk": g.dest},
		Hypervisor: g.hv, Events: g.ev.add, Now: func() time.Time { return g.started.Add(time.Hour) }}
	return g
}

// crashed leaves what a daemon killed mid-job would: a staging directory with
// a partial dump, and the record that says so.
func (g *recRig) crashed(jobID, kind, subject string) string {
	g.t.Helper()
	dir := filepath.Join(g.stage, jobID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		g.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "dump.partial"), []byte("half"), 0o600); err != nil {
		g.t.Fatal(err)
	}
	g.record(jobID, InflightRecord{Kind: kind, Subject: subject, BackupID: "20261202T040000Z-aaaa", Destination: "disk",
		Staging: dir, Phase: StepUpload, StartedUnix: g.started.Unix()})
	return dir
}

func (g *recRig) record(jobID string, rec InflightRecord) {
	g.t.Helper()
	raw, err := json.Marshal(rec)
	if err == nil {
		err = g.store.Update(func(st *State) error {
			if st.Inflight == nil {
				st.Inflight = map[string]json.RawMessage{}
			}
			st.Inflight[jobID] = raw
			return nil
		})
	}
	if err != nil {
		g.t.Fatal(err)
	}
}

func (g *recRig) state() State {
	g.t.Helper()
	st, err := g.store.Load()
	if err != nil {
		g.t.Fatal(err)
	}
	return st
}

func (g *recRig) recover() {
	g.t.Helper()
	if err := Recover(context.Background(), g.cfg); err != nil {
		g.t.Fatal(err)
	}
}

// QEMU can outlive the daemon, so a libvirt backup job may still be writing
// into staging until it is aborted: thaw, then abort, then delete staging,
// and only then sweep the destination for a folder without a manifest.
func TestRunner_StartupRecoveryOrder(t *testing.T) {
	g := newRecRig(t)
	dir := g.crashed("j-00000001", "vm", "web")
	g.hv.staging, g.dest.staging = dir, dir
	g.recover()

	want := []string{"thaw web, staging present", "abort web, staging present", "sweep b-, staging gone"}
	if got := g.log.all(); !slices.Equal(got, want) {
		t.Fatalf("recovery did\n  %q\nwant\n  %q", got, want)
	}
	if len(g.state().Inflight) != 0 {
		t.Fatalf("the record outlived its cleanup: %v", g.state().Inflight)
	}
}

// An interrupted run is not a good one and is not a spent night: the last good
// backup and the last run time stay as they were, so the run is still owed.
func TestRecover_InterruptedRunIsRecordedButNeverGood(t *testing.T) {
	g := newRecRig(t)
	dir := g.crashed("j-00000002", "service", "db")
	g.hv.staging, g.dest.staging = dir, dir
	before := StatusRecord{LastOKUnix: 111, LastOKID: "20261201T040000Z-bbbb", LastRunUnix: 222}
	if err := setStatus(g.store, "service", "db", func(r *StatusRecord) { *r = before }); err != nil {
		t.Fatal(err)
	}
	g.recover()

	rec, err := StatusOf(g.state(), "service", "db")
	if err != nil {
		t.Fatal(err)
	}
	if rec.LastOKUnix != before.LastOKUnix || rec.LastOKID != before.LastOKID || rec.LastRunUnix != before.LastRunUnix || rec.Failures != 0 {
		t.Fatalf("the interrupted run changed the good backup or the schedule: %+v", rec)
	}
	if rec.LastFailedUnix != g.cfg.Now().Unix() || !strings.Contains(rec.LastError, "stopped") {
		t.Fatalf("the interruption was not recorded plainly: %+v", rec)
	}
	if _, err := os.Stat(dir); err == nil {
		t.Fatal("staging survived recovery")
	}
	evs := g.ev.all()
	if len(evs) != 1 || evs[0].Kind != KindInterrupted || evs[0].Subject != "db" || strings.Contains(evs[0].Message, "db") {
		t.Fatalf("events = %+v", evs)
	}
	for _, c := range g.log.all() {
		if strings.HasPrefix(c, "thaw") || strings.HasPrefix(c, "abort") {
			t.Fatalf("a service job has no libvirt job to abort, but %q was called", c)
		}
	}
}

// With the libvirt job still alive nothing is deleted: not staging, not the
// destination's folder, not the record that names them.
func TestRecover_ALiveBackupJobLeavesEverythingAlone(t *testing.T) {
	g := newRecRig(t)
	dir := g.crashed("j-00000003", "vm", "web")
	g.hv.staging, g.dest.staging = dir, dir
	g.hv.abortErr = errors.New("libvirt is busy")
	g.recover()

	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("staging was deleted under a job that may still be writing: %v", err)
	}
	if len(g.state().Inflight) != 1 {
		t.Fatalf("the record was dropped: %v", g.state().Inflight)
	}
	for _, c := range g.log.all() {
		if strings.HasPrefix(c, "sweep") {
			t.Fatalf("the destination was swept while a job could still write: %v", g.log.all())
		}
	}
}

// A destination that cannot be reached keeps its record so the next start
// tries again; one that no longer exists cannot ever be cleaned, so the
// record goes.
func TestRecover_KeepsTheRecordOnlyWhileTheDestinationCanBeRetried(t *testing.T) {
	g := newRecRig(t)
	g.dest.sweepErr = ErrUnreachable
	g.crashed("j-00000004", "service", "db")
	g.recover()
	if len(g.state().Inflight) != 1 {
		t.Fatalf("an unswept destination lost its record: %v", g.state().Inflight)
	}

	g.cfg.Dests = map[string]Destination{}
	g.recover()
	if len(g.state().Inflight) != 0 {
		t.Fatalf("a record for a destination that is gone stays forever: %v", g.state().Inflight)
	}
}

// backups.json is root's, but a record is still only a name: the directory
// removed is always one inside staging, never the path the record carries.
func TestRecover_NeverDeletesOutsideStaging(t *testing.T) {
	g := newRecRig(t)
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "keep"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	g.record("j-00000005", InflightRecord{Kind: "service", Subject: "db", Destination: "disk", Staging: outside})
	rel, err := filepath.Rel(g.stage, outside)
	if err != nil {
		t.Fatal(err)
	}
	g.record(rel, InflightRecord{Kind: "service", Subject: "db2", Destination: "disk"})
	g.recover()
	if _, err := os.Stat(filepath.Join(outside, "keep")); err != nil {
		t.Fatalf("recovery deleted a directory outside staging: %v", err)
	}
}
