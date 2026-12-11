//go:build !windows

package backup

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func (g *rig) objectsOf(subject string) []Object {
	g.t.Helper()
	p, err := NewPrefix(g.store.BoxID(), "service", subject)
	if err != nil {
		g.t.Fatal(err)
	}
	objs, err := g.mem.List(context.Background(), p)
	if err != nil {
		g.t.Fatal(err)
	}
	return objs
}

func TestDesk_DeleteSubject_RemovesItsBackupsAndNothingElse(t *testing.T) {
	g := newRig(t, okDump)
	g.runDB()
	if j := g.wait(g.submit("service", "gone", 0)); j.State != JobSucceeded {
		t.Fatal(j.Error)
	}
	// A half-written backup of the same subject is its junk, not a survivor.
	g.put2("gone", "20261201T040000Z-dddd", "dump.pgdump", []byte("x"))
	dbBefore := len(g.objectsOf("db"))

	res, err := g.desk(t).DeleteSubject(context.Background(), "service", "gone")
	if err != nil {
		t.Fatal(err)
	}
	if res.Deleted != 1 || len(res.Left) != 0 {
		t.Fatalf("result = %+v, want one backup deleted and nothing left", res)
	}
	if left := g.objectsOf("gone"); len(left) != 0 {
		t.Fatalf("the subject still holds %d objects", len(left))
	}
	if got := len(g.objectsOf("db")); got != dbBefore || got == 0 {
		t.Fatalf("another subject holds %d objects, had %d", got, dbBefore)
	}
	st, err := g.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := st.Status["service/gone"]; ok {
		t.Error("the subject's status record outlived its last backup, so it would list as a subject with nothing")
	}
	if _, ok := st.Status["service/db"]; !ok {
		t.Error("another subject's status record was dropped")
	}
}

// orderDest records the order its objects are deleted in.
type orderDest struct {
	Destination
	mu      sync.Mutex
	deleted []string
}

func (o *orderDest) Delete(ctx context.Context, k ObjectKey) error {
	p, _ := k.Path() //nolint:errcheck // a key that does not parse is recorded empty
	o.mu.Lock()
	o.deleted = append(o.deleted, p)
	o.mu.Unlock()
	return o.Destination.Delete(ctx, k)
}

// A backup whose manifest goes first is invisible; one that loses a file
// first is listed as complete and cannot be restored.
func TestDesk_DeleteSubject_TheManifestGoesFirst(t *testing.T) {
	g := newRig(t, okDump)
	g.start()
	if j := g.wait(g.submit("service", "gone", 0)); j.State != JobSucceeded {
		t.Fatal(j.Error)
	}
	od := &orderDest{Destination: g.mem}
	cat, err := NewCatalog(CatalogConfig{Store: g.store, ThisDisk: od, Now: g.clk.now, ThisDiskPath: "/var/lib/nano-cloud/backups"})
	if err != nil {
		t.Fatal(err)
	}
	d, err := NewDesk(DeskConfig{Catalog: cat, Runner: g.r})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = d.DeleteSubject(context.Background(), "service", "gone"); err != nil {
		t.Fatal(err)
	}
	if len(od.deleted) < 2 || !strings.HasSuffix(od.deleted[0], "/manifest.json") {
		t.Fatalf("deleted in the order %v", od.deleted)
	}
}

// Whoever reads the feed later must be able to tell that history was deleted,
// when, and how much; a delete that took nothing is not history.
func TestDesk_DeleteSubject_SaysHistoryWasDeleted(t *testing.T) {
	g := newRig(t, okDump)
	g.start()
	for range 2 {
		if j := g.wait(g.submit("service", "gone", 0)); j.State != JobSucceeded {
			t.Fatal(j.Error)
		}
	}
	d := g.desk(t)
	before := len(g.ev.all())

	if _, err := d.DeleteSubject(context.Background(), "service", "nothing-here"); err != nil {
		t.Fatal(err)
	}
	if got := g.ev.all()[before:]; len(got) != 0 {
		t.Fatalf("deleting nothing announced %+v", got)
	}

	g.mem.Unreachable(true)
	if res, err := d.DeleteSubject(context.Background(), "service", "gone"); err != nil || res.Deleted != 0 {
		t.Fatalf("an unreachable destination: %+v, %v", res, err)
	}
	if got := g.ev.all()[before:]; len(got) != 0 {
		t.Fatalf("a delete that could not reach anything announced %+v", got)
	}
	g.mem.Unreachable(false)

	if res, err := d.DeleteSubject(context.Background(), "service", "gone"); err != nil || res.Deleted != 2 {
		t.Fatalf("delete = %+v, %v", res, err)
	}
	got := g.ev.all()[before:]
	if len(got) != 1 {
		t.Fatalf("a delete of two backups announced %+v", got)
	}
	e := got[0]
	if e.Kind != KindDeleted || e.Level != LevelInfo || e.Subject != "gone" || e.Detail != "2 backups" || strings.Contains(e.Message, "gone") {
		t.Fatalf("event = %+v", e)
	}
}

func TestDesk_DeleteSubject_AnUnreachableDestinationKeepsEverything(t *testing.T) {
	g := newRig(t, okDump)
	g.start()
	if j := g.wait(g.submit("service", "gone", 0)); j.State != JobSucceeded {
		t.Fatal(j.Error)
	}
	held := len(g.objectsOf("gone"))
	g.mem.Unreachable(true)

	res, err := g.desk(t).DeleteSubject(context.Background(), "service", "gone")
	if err != nil {
		t.Fatal(err)
	}
	if res.Deleted != 0 || !slices.Equal(res.Left, []string{ThisDisk}) {
		t.Fatalf("result = %+v, want nothing deleted and %s left", res, ThisDisk)
	}
	g.mem.Unreachable(false)
	if got := len(g.objectsOf("gone")); got != held {
		t.Fatalf("holds %d objects, had %d", got, held)
	}
	if st, _ := g.store.Load(); st.Status["service/gone"] == nil { //nolint:errcheck // the assertion fails on a bad load
		t.Error("the status record went while its backups stayed")
	}
}

func TestDesk_DeleteSubject_RefusesWhileAJobIsQueued(t *testing.T) {
	g := newRig(t, okDump) // not started, so the job stays queued
	g.submit("service", "gone", 0)
	if _, err := g.desk(t).DeleteSubject(context.Background(), "service", "gone"); !errors.Is(err, ErrBusy) {
		t.Fatalf("err = %v, want ErrBusy", err)
	}
}

func TestDesk_Subjects_SaysWhatEachDestinationHolds(t *testing.T) {
	g := newRig(t, okDump)
	g.runDB()
	g.seed("db", "20261101T040000Z-aaaa", "schedule", goodVerify())       // older, and finished
	g.put2("db", "20261101T040000Z-eeee", "dump.pgdump", []byte("stray")) // unfinished: bytes, not a backup
	var want int64
	for _, o := range g.objectsOf("db") {
		want += o.Size
	}
	g.put2("other", "20261101T040000Z-ffff", "dump.pgdump", []byte("not db's"))

	subs, err := g.desk(t).Subjects(context.Background(), []SubjectRef{{"service", "db"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range subs {
		if s.Name != "db" {
			continue
		}
		h, ok := s.Held[ThisDisk]
		if !ok || h.Bytes != want || h.Backups != 2 {
			t.Fatalf("held = %+v, want %d bytes in 2 backups", s.Held, want)
		}
		if got := time.Unix(h.OldestUnix, 0).UTC().Format(idLayout); got != "20261101T040000Z" {
			t.Fatalf("oldest = %s, want the older backup's time", got)
		}
		return
	}
	t.Fatal("db is not listed")
}

func TestCatalog_CheckPolicy_RefusesWhatSetPolicyWould_AndWritesNothing(t *testing.T) {
	g := newRig(t, okDump)
	d := g.desk(t)
	good := Policy{Enabled: true, When: When{Every: "day", At: "04:00"}, Destination: ThisDisk, Keep: Rules{Daily: 7}}
	if err := d.CheckPolicy("service", "db", good); err != nil {
		t.Fatalf("a usable policy: %v", err)
	}
	for name, tc := range map[string]struct {
		kind, name string
		mod        func(*Policy)
	}{
		"unknown destination": {"service", "db", func(p *Policy) { p.Destination = "nowhere" }},
		"no destination":      {"service", "db", func(p *Policy) { p.Destination = "" }},
		"bad schedule":        {"service", "db", func(p *Policy) { p.When.Every = "month" }},
		"keeps nothing":       {"service", "db", func(p *Policy) { p.Keep = Rules{} }},
		"a VM":                {"vm", "web", func(*Policy) {}},
		"bad name":            {"service", "Bad Name", func(*Policy) {}},
	} {
		p := good
		tc.mod(&p)
		var refused PolicyRefused
		if err := d.CheckPolicy(tc.kind, tc.name, p); !errors.As(err, &refused) {
			t.Errorf("%s: err = %v, want a PolicyRefused", name, err)
		}
	}
	if st, _ := g.store.Load(); len(st.Policies) != 0 { //nolint:errcheck // the assertion fails on a bad load
		t.Fatalf("a check saved %+v", st.Policies)
	}
}
