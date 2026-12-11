//go:build !windows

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
	"sync/atomic"
	"testing"
	"time"
)

func (g *rig) desk(t *testing.T, mod ...func(*DeskConfig)) *Desk {
	t.Helper()
	cat, err := NewCatalog(CatalogConfig{Store: g.store, ThisDisk: g.mem, Now: g.clk.now, ThisDiskPath: "/var/lib/nano-cloud/backups"})
	if err != nil {
		t.Fatal(err)
	}
	cfg := DeskConfig{Catalog: cat, Runner: g.r}
	for _, m := range mod {
		m(&cfg)
	}
	d, err := NewDesk(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func (g *rig) setPolicy(kind, name string, p Policy) {
	g.t.Helper()
	err := g.store.Update(func(st *State) error {
		if st.Policies == nil {
			st.Policies = map[string]Policy{}
		}
		st.Policies[kind+"/"+name] = p
		return nil
	})
	if err != nil {
		g.t.Fatal(err)
	}
}

func TestDesk_BackupsOf_DistrustsWhatItCannotVouchFor(t *testing.T) {
	g := newRig(t, okDump)
	good := g.runDB()
	// Complete-looking backups nobody on this box signed.
	g.seed("db", "20261201T040000Z-aaaa", "schedule", goodVerify())
	g.seed("db", "20261130T040000Z-bbbb", "schedule", goodVerify())
	g.put("20261130T040000Z-bbbb", "manifest.json", []byte("{"))
	d := g.desk(t)

	l, err := d.BackupsOf(context.Background(), "service", "db")
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, b := range l.Backups {
		ids = append(ids, b.ID)
	}
	if want := []string{good.BackupID, "20261201T040000Z-aaaa", "20261130T040000Z-bbbb"}; !slices.Equal(ids, want) {
		t.Fatalf("listed %v, want %v (newest first)", ids, want)
	}
	b := l.Backups[0]
	if !b.Trusted || !b.Good || b.Destination != ThisDisk || b.Bytes != int64(len(payload)) || b.Verify == nil ||
		b.Verify.Result != VerifyVerified || b.Counts == nil || b.Counts.Tables != 3 || b.Trigger != "manual" {
		t.Fatalf("the signed backup reads %+v", b)
	}
	for _, b = range l.Backups[1:] {
		if b.Trusted || b.Good || !strings.Contains(b.Problem, "Nano Cloud won't restore it") {
			t.Fatalf("an unsigned backup reads %+v", b)
		}
		if b.Bytes != 0 || b.Counts != nil || b.Trigger != "" || b.Verify != nil || b.StartedUnix != 0 {
			t.Fatalf("something unsigned was shown as fact: %+v", b)
		}
	}
}

func TestDesk_BackupsOf_NoVerifyRecordIsNotGood(t *testing.T) {
	g := newRig(t, okDump)
	j := g.runDB()
	k, err := NewKey(g.store.BoxID(), "service", "db", j.BackupID, "verify.json")
	if err == nil {
		err = g.mem.Delete(context.Background(), k)
	}
	if err != nil {
		t.Fatal(err)
	}
	l, err := g.desk(t).BackupsOf(context.Background(), "service", "db")
	if err != nil || len(l.Backups) != 1 {
		t.Fatalf("list = %+v (%v)", l, err)
	}
	if b := l.Backups[0]; !b.Trusted || b.Good || b.Verify != nil {
		t.Fatalf("a backup never test-restored reads %+v", b)
	}
}

// countDest counts what a Get hands out.
type countDest struct {
	Destination
	read atomic.Int64
}

type countReader struct {
	io.ReadCloser
	n *atomic.Int64
}

func (c countReader) Read(p []byte) (int, error) {
	n, err := c.ReadCloser.Read(p)
	c.n.Add(int64(n))
	return n, err
}

func (d *countDest) Get(ctx context.Context, k ObjectKey) (io.ReadCloser, error) {
	rc, err := d.Destination.Get(ctx, k)
	if err != nil {
		return nil, err
	}
	return countReader{rc, &d.read}, nil
}

// A share others can write to can hold a manifest of any size.
func TestDesk_BackupsOf_ReadsABoundedManifest(t *testing.T) {
	g := newRig(t, okDump)
	j := g.runDB()
	g.put(j.BackupID, "manifest.json", bytes.Repeat([]byte("a"), 4*maxManifest))
	g.put(j.BackupID, SigFile, bytes.Repeat([]byte("s"), 1<<20))
	cd := &countDest{Destination: g.mem}
	d := g.desk(t, func(c *DeskConfig) {
		c.Catalog.cfg.ThisDisk = cd
	})
	l, err := d.BackupsOf(context.Background(), "service", "db")
	if err != nil || len(l.Backups) != 1 || l.Backups[0].Trusted {
		t.Fatalf("list = %+v (%v)", l, err)
	}
	if n := cd.read.Load(); n > maxManifest+1024 {
		t.Fatalf("read %d bytes of a hostile manifest and signature", n)
	}
}

// hangDest answers a Get only when the caller gives up.
type hangDest struct{ Destination }

func (hangDest) Get(ctx context.Context, _ ObjectKey) (io.ReadCloser, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestDesk_BackupsOf_GivesUpOnADestinationThatHangs(t *testing.T) {
	g := newRig(t, okDump)
	g.runDB()
	d := g.desk(t, func(c *DeskConfig) {
		c.Catalog.cfg.ThisDisk = hangDest{g.mem}
		c.ListTimeout = 50 * time.Millisecond
	})
	done := make(chan error, 1)
	go func() {
		_, err := d.BackupsOf(context.Background(), "service", "db")
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the listing is still waiting on a destination that never answers")
	}
}

func TestDesk_BackupsOf_StopsAtACap(t *testing.T) {
	g := newRig(t, okDump)
	for i := range MaxListed + 5 {
		g.seed("db", fmt.Sprintf("20260101T0000%02dZ-%04x", i%60, i), "schedule", nil)
	}
	l, err := g.desk(t).BackupsOf(context.Background(), "service", "db")
	if err != nil || len(l.Backups) != MaxListed || !l.Truncated {
		t.Fatalf("listed %d, truncated %t (%v)", len(l.Backups), l.Truncated, err)
	}
}

func TestDesk_BackupsOf_ReportsAnUnreachableDestination(t *testing.T) {
	g := newRig(t, okDump)
	g.runDB()
	g.mem.Unreachable(true)
	l, err := g.desk(t).BackupsOf(context.Background(), "service", "db")
	if err != nil || len(l.Backups) != 0 || !slices.Equal(l.Unreachable, []string{ThisDisk}) {
		t.Fatalf("list = %+v (%v)", l, err)
	}
}

func TestDesk_Subjects(t *testing.T) {
	g := newRig(t, okDump)
	j := g.runDB()
	if gj := g.wait(g.submit("service", "gone", 0)); gj.State != JobSucceeded {
		t.Fatal(gj.Error)
	}
	// What a destination test leaves, and a half-written backup: neither is a
	// subject whose backups exist.
	g.put2("nanocloud-test", "20261201T040000Z-cccc", "dump.sql.gz", []byte("x"))
	g.put2("half", "20261201T040000Z-dddd", "dump.pgdump", []byte("x"))
	g.setPolicy("service", "db", Policy{Enabled: true, When: When{Every: "day", At: "04:00"}, Destination: ThisDisk, Keep: Rules{Daily: 7}})
	d := g.desk(t)

	subs, err := d.Subjects(context.Background(), []SubjectRef{{"service", "db"}, {"vm", "web"}})
	if err != nil {
		t.Fatal(err)
	}
	by := map[string]SubjectView{}
	var names []string
	for _, s := range subs {
		by[s.Kind+"/"+s.Name] = s
		names = append(names, s.Kind+"/"+s.Name)
	}
	if want := []string{"service/db", "service/gone", "vm/web"}; !slices.Equal(names, want) {
		t.Fatalf("subjects = %v, want %v", names, want)
	}
	db := by["service/db"]
	if db.Health != HealthOK || db.Policy == nil || db.Policy.Destination != ThisDisk || db.LastOKID != j.BackupID ||
		db.LastGood == nil || db.LastGood.ID != j.BackupID || db.LastGood.Bytes != int64(len(payload)) ||
		db.LastGood.Verify == nil || db.LastGood.Verify.Result != VerifyVerified || db.Busy {
		t.Fatalf("db = %+v last good %+v", db, db.LastGood)
	}
	if web := by["vm/web"]; web.Health != HealthNone || web.Policy != nil || web.LastGood != nil {
		t.Fatalf("web = %+v", web)
	}
	if gone := by["service/gone"]; gone.LastGood == nil || gone.Policy != nil {
		t.Fatalf("a subject whose policy was dropped but whose backups remain = %+v", gone)
	}
}

func (g *rig) put2(subject, id, file string, data []byte) {
	g.t.Helper()
	k, err := NewKey(g.store.BoxID(), "service", subject, id, file)
	if err == nil {
		_, err = g.mem.Put(context.Background(), k, bytes.NewReader(data))
	}
	if err != nil {
		g.t.Fatal(err)
	}
}

func TestDesk_Subjects_SaysWhenAJobIsQueued(t *testing.T) {
	g := newRig(t, okDump) // not started, so the job stays queued
	id := g.submit("service", "db", 0)
	subs, err := g.desk(t).Subjects(context.Background(), []SubjectRef{{"service", "db"}, {"service", "other"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range subs {
		switch s.Name {
		case "db":
			if !s.Busy || s.Job == nil || s.Job.ID != id || s.Job.State != JobQueued {
				t.Fatalf("db = %+v", s)
			}
		case "other":
			if s.Busy || s.Job != nil {
				t.Fatalf("other = %+v", s)
			}
		}
	}
}

func TestDesk_BackupNow(t *testing.T) {
	g := newRig(t, okDump)
	d := g.desk(t)
	ctx := context.Background()

	id, err := d.BackupNow(ctx, "service", "db", "")
	if err != nil {
		t.Fatal(err)
	}
	var queued Job
	for _, j := range d.Jobs() {
		if j.ID == id {
			queued = j
		}
	}
	if queued.State != JobQueued || queued.Trigger != TriggerManual || queued.Action != ActionBackup {
		t.Fatalf("queued job = %+v", queued)
	}
	if _, err = d.BackupNow(ctx, "service", "db", ""); !errors.Is(err, ErrBusy) {
		t.Fatalf("a second request while one is queued = %v", err)
	}
	var refused PolicyRefused
	if _, err = d.BackupNow(ctx, "vm", "web", ""); !errors.As(err, &refused) || refused.Reason != VMUnavailable {
		t.Fatalf("a VM = %v", err)
	}
	if _, err = d.BackupNow(ctx, "service", "x", "nowhere"); !errors.Is(err, ErrDestUnknown) {
		t.Fatalf("an unknown destination = %v", err)
	}
	if _, err = d.BackupNow(ctx, "service", "Bad Name", ""); err == nil {
		t.Fatal("an invalid name was accepted")
	}
	g.mem.Unreachable(true)
	var folder FolderRefused
	if _, err = d.BackupNow(ctx, "service", "x", ""); !errors.As(err, &folder) {
		t.Fatalf("a destination that cannot be reached = %v", err)
	}
}

func TestDesk_BackupNow_UsesThePoliciesDestinationByDefault(t *testing.T) {
	g := newRig(t, okDump)
	g.setPolicy("service", "db", Policy{Enabled: true, When: When{Every: "day", At: "04:00"}, Destination: "gone-away", Keep: Rules{Daily: 1}})
	if _, err := g.desk(t).BackupNow(context.Background(), "service", "db", ""); !errors.Is(err, ErrDestUnknown) {
		t.Fatalf("with no destination given, the policy's was not used: %v", err)
	}
}

func TestDesk_Verify(t *testing.T) {
	g := newRig(t, okDump)
	j := g.runDB()
	d := g.desk(t)
	ctx := context.Background()

	if _, err := d.Verify(ctx, "service", "db", "20200101T000000Z-ffff"); !errors.Is(err, ErrBackupUnknown) {
		t.Fatalf("an id nobody holds = %v", err)
	}
	if _, err := d.Verify(ctx, "service", "db", "../../x"); err == nil {
		t.Fatal("an id that is not an id was accepted")
	}
	var refused PolicyRefused
	if _, err := d.Verify(ctx, "vm", "web", j.BackupID); !errors.As(err, &refused) {
		t.Fatalf("a VM = %v", err)
	}
	id, err := d.Verify(ctx, "service", "db", j.BackupID)
	if err != nil {
		t.Fatal(err)
	}
	if vj := g.wait(id); vj.State != JobSucceeded || vj.Action != ActionVerify {
		t.Fatalf("job = %+v", vj)
	}
}

func TestDesk_Cancel(t *testing.T) {
	g := newRig(t, okDump)
	d := g.desk(t)
	id, err := d.BackupNow(context.Background(), "service", "db", "")
	if err != nil {
		t.Fatal(err)
	}
	if err = d.Cancel(id); err != nil {
		t.Fatal(err)
	}
	if err = d.Cancel("j-00000000"); !errors.Is(err, ErrNoJob) {
		t.Fatalf("cancelling an unknown job = %v", err)
	}
}

// capped hands back what it read of a listing and says there was more.
type capped struct {
	Destination
	keep int
}

func (c capped) List(ctx context.Context, p ObjectPrefix) ([]Object, error) {
	objs, err := c.Destination.List(ctx, p)
	if err != nil || len(objs) <= c.keep {
		return objs, err
	}
	return objs[:c.keep], ErrTruncated
}

func (g *rig) deskOver(t *testing.T, d Destination) *Desk {
	t.Helper()
	cat, err := NewCatalog(CatalogConfig{Store: g.store, ThisDisk: d, Now: g.clk.now, ThisDiskPath: "/var/lib/nano-cloud/backups"})
	if err != nil {
		t.Fatal(err)
	}
	desk, err := NewDesk(DeskConfig{Catalog: cat, Runner: g.r})
	if err != nil {
		t.Fatal(err)
	}
	return desk
}

func TestDesk_ADestinationListingThatWasCutShortIsSaidSo(t *testing.T) {
	g := newRig(t, okDump)
	g.runDB()
	g.seed("db", "20261201T040000Z-aaaa", "schedule", goodVerify())
	g.seed("db", "20261130T040000Z-bbbb", "schedule", goodVerify())
	d := g.deskOver(t, capped{g.mem, 4})

	l, err := d.BackupsOf(context.Background(), "service", "db")
	if err != nil {
		t.Fatal(err)
	}
	if !l.Truncated || len(l.Unreachable) != 0 || len(l.Backups) == 0 {
		t.Fatalf("list = %d backups, truncated %v, unreachable %v; the destination is readable, only long", len(l.Backups), l.Truncated, l.Unreachable)
	}
}

// Deleting what a cut-short listing showed must not read as deleting it all.
func TestDesk_DeleteSubject_AListingCutShortLeavesTheRestForNextTime(t *testing.T) {
	g := newRig(t, okDump)
	g.runDB()
	g.seed("db", "20261201T040000Z-aaaa", "schedule", goodVerify())
	g.seed("db", "20261130T040000Z-bbbb", "schedule", goodVerify())
	total := len(g.objectsOf("db"))
	d := g.deskOver(t, capped{g.mem, 4})

	res, err := d.DeleteSubject(context.Background(), "service", "db")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Left) != 1 {
		t.Fatalf("result = %+v: backups beyond the listing remain", res)
	}
	if left := len(g.objectsOf("db")); left == 0 || left >= total {
		t.Fatalf("%d of %d objects remain, want some deleted and some left", left, total)
	}
	if _, ok := g.status2("db"); !ok {
		t.Error("the subject's records went while its backups remain")
	}
}

func (g *rig) status2(subject string) (json.RawMessage, bool) {
	g.t.Helper()
	st, err := g.store.Load()
	if err != nil {
		g.t.Fatal(err)
	}
	raw, ok := st.Status["service/"+subject]
	return raw, ok
}

// The desk tells someone asking at once, rather than queueing a job that is
// bound to fail, when a backup is of another kind of service.
func TestDesk_RestoreRefusesABackupOfAnotherKindOfService(t *testing.T) {
	g := newRestoreRig(t)
	first := g.firstBackup()
	d := g.desk(t)
	g.rs.recipe = "mysql"

	for _, mode := range []string{ModeReplace, ModeCopy} {
		_, err := d.Restore(context.Background(), "service", "db", first.BackupID, mode)
		var refused PolicyRefused
		if !errors.As(err, &refused) || !strings.Contains(refused.Reason, "mysql") {
			t.Fatalf("%s: err = %v, want a refusal that says what the service is", mode, err)
		}
	}
	if n := len(g.r.Jobs()); n != 1 {
		t.Fatalf("a refused restore queued a job: %d jobs", n)
	}
}

func TestDesk_UndoRestoreRefusesABackupOfAnotherKindOfService(t *testing.T) {
	g := newRestoreRig(t)
	first := g.firstBackup()
	if j := g.restore(ModeReplace, first.BackupID); j.State != JobSucceeded {
		t.Fatalf("restore = %+v", j)
	}
	jobs := len(g.r.Jobs())
	// The rig's runner calls its destination "disk"; the desk's catalog, "this-disk".
	if err := g.store.Update(func(st *State) error {
		rec := st.Undo["service/db"]
		rec.Destination = ThisDisk
		st.Undo["service/db"] = rec
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	g.rs.recipe = "mysql"

	_, err := g.desk(t).UndoRestore(context.Background(), "service", "db")
	var refused PolicyRefused
	if !errors.As(err, &refused) || !strings.Contains(refused.Reason, "mysql") {
		t.Fatalf("err = %v, want a refusal that says what the service is", err)
	}
	if n := len(g.r.Jobs()); n != jobs {
		t.Fatalf("a refused undo queued a job")
	}
}
