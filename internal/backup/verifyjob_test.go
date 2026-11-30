package backup

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

// submitVerify queues a test restore of backup id, the way the API does.
func (g *rig) submitVerify(id string) (string, error) {
	return g.r.Submit(Request{Kind: "service", Subject: "db", Trigger: TriggerManual, VerifyID: id,
		Dest: g.dest, DestName: "disk", IfIdle: true})
}

func (g *rig) verifyJob(id string) Job {
	g.t.Helper()
	jid, err := g.submitVerify(id)
	if err != nil {
		g.t.Fatal(err)
	}
	return g.wait(jid)
}

// put overwrites one object of the backup, as someone with write access to
// the destination could.
func (g *rig) put(id, file string, data []byte) {
	g.t.Helper()
	k, err := NewKey(g.store.BoxID(), "service", "db", id, file)
	if err == nil {
		_, err = g.mem.Put(context.Background(), k, bytes.NewReader(data))
	}
	if err != nil {
		g.t.Fatal(err)
	}
}

func (g *rig) read(id, file string) []byte {
	g.t.Helper()
	k, err := NewKey(g.store.BoxID(), "service", "db", id, file)
	if err != nil {
		g.t.Fatal(err)
	}
	rc, err := g.mem.Get(context.Background(), k)
	if err != nil {
		g.t.Fatal(err)
	}
	defer rc.Close() //nolint:errcheck // test read
	b, _ := io.ReadAll(rc)
	return b
}

func (g *rig) stagingEmpty() {
	g.t.Helper()
	if es, err := os.ReadDir(g.stage); err == nil && len(es) != 0 {
		g.t.Errorf("staging still holds %d entries", len(es))
	}
}

func TestVerifyJob_ReRunsTheDrillAndRewritesVerifyJSON(t *testing.T) {
	g := newRig(t, okDump)
	first := g.runDB()
	// A stale record, so only a rewrite can make it read verified again.
	g.put(first.BackupID, "verify.json", []byte(`{"format":1,"result":"not_verified","reason":"old"}`))
	before := g.status("db")
	calls := len(g.rs.log())

	j := g.verifyJob(first.BackupID)
	if j.State != JobSucceeded || j.Action != ActionVerify || j.BackupID != first.BackupID {
		t.Fatalf("job = %+v", j)
	}
	if v := g.verifyOf(first); v.Result != VerifyVerified || v.Reason != "" {
		t.Fatalf("verify.json was not rewritten: %+v", v)
	}
	if len(g.rs.log()) == calls || string(g.rs.restored) != payload {
		t.Fatalf("the drill did not run again on the stored dump: %v", g.rs.log())
	}
	if after := g.status("db"); after != before {
		t.Fatalf("checking an old backup touched the schedule's record: %+v -> %+v", before, after)
	}
	g.stagingEmpty()
	if got := g.ev.kinds(); got[len(got)-1] != KindVerified {
		t.Fatalf("events = %v", got)
	}
}

func TestVerifyJob_RefusesAManifestThatFailsItsSignature(t *testing.T) {
	g := newRig(t, okDump)
	first := g.runDB()
	calls := len(g.rs.log())
	g.put(first.BackupID, "manifest.json", bytes.Replace(g.read(first.BackupID, "manifest.json"), []byte("closet"), []byte("closxt"), 1))

	j := g.verifyJob(first.BackupID)
	if j.State != JobFailed || !strings.Contains(j.Error, "signed") {
		t.Fatalf("job = %+v", j)
	}
	if len(g.rs.log()) != calls {
		t.Fatalf("a manifest nobody vouched for reached the guest: %v", g.rs.log())
	}
	g.stagingEmpty()
}

func TestVerifyJob_ChecksTheHashBeforeAnythingIsRestored(t *testing.T) {
	g := newRig(t, okDump)
	first := g.runDB()
	calls := len(g.rs.log())
	// The same length, so only the checksum can tell.
	g.put(first.BackupID, "dump.pgdump", bytes.Repeat([]byte("x"), len(payload)))

	j := g.verifyJob(first.BackupID)
	if j.State != JobFailed || !strings.Contains(j.Error, "damaged") {
		t.Fatalf("job = %+v", j)
	}
	if len(g.rs.log()) != calls {
		t.Fatalf("a dump that fails its checksum reached the guest: %v", g.rs.log())
	}
	g.stagingEmpty()
}

// A drill that finds a bad restore says so on the backup, in the feed and in
// the job, but it is not a night that failed: the schedule and the last good
// backup are left alone.
func TestVerifyJob_AFailedDrillIsRecordedWithoutFailingTheNight(t *testing.T) {
	g := newRig(t, okDump)
	first := g.runDB()
	before := g.status("db")
	g.rs.restore = func(context.Context, string, io.Reader) error { return errors.New("pg_restore: boom") }

	j := g.verifyJob(first.BackupID)
	if j.State != JobFailed || j.Verify != VerifyFailed || !strings.Contains(j.Error, "boom") {
		t.Fatalf("job = %+v", j)
	}
	if v := g.verifyOf(first); v.Result != VerifyFailed {
		t.Fatalf("verify.json = %+v", v)
	}
	if after := g.status("db"); after != before {
		t.Fatalf("a failed check counted as a failed night: %+v -> %+v", before, after)
	}
	got := g.ev.kinds()
	if last := got[len(got)-1]; last != KindVerifyFailed {
		t.Fatalf("events = %v", got)
	}
	for _, k := range got[1:] {
		if k == KindFailed {
			t.Fatalf("events = %v", got)
		}
	}
}

func TestVerifyJob_NeverRetriesAndHasItsOwnSteps(t *testing.T) {
	g := newRig(t, okDump, func(c *Config) { c.RetryDelays = []time.Duration{time.Millisecond} })
	first := g.runDB()
	g.rs.restore = func(context.Context, string, io.Reader) error { return errors.New("boom") }
	jid, err := g.r.Submit(Request{Kind: "service", Subject: "db", Trigger: TriggerSchedule, VerifyID: first.BackupID,
		Dest: g.dest, DestName: "disk"})
	if err != nil {
		t.Fatal(err)
	}
	j := g.wait(jid)
	if want := []string{StepFetch, StepVerify}; !slices.Equal(j.Steps, want) {
		t.Fatalf("steps = %v, want %v", j.Steps, want)
	}
	time.Sleep(30 * time.Millisecond)
	if n := len(g.r.Jobs()); n != 2 || g.r.Busy("service", "db") {
		t.Fatalf("a failed check was retried: %d jobs", n)
	}
}

func TestSubmit_IfIdleRefusesABusySubject(t *testing.T) {
	g := newRig(t, okDump)
	g.submit("service", "db", 0) // queued: the runner is not started
	_, err := g.r.Submit(Request{Kind: "service", Subject: "db", Trigger: TriggerManual, Dest: g.dest, DestName: "disk", IfIdle: true})
	if !errors.Is(err, ErrBusy) {
		t.Fatalf("a second request for a busy subject = %v", err)
	}
	if _, err = g.r.Submit(Request{Kind: "service", Subject: "other", Trigger: TriggerManual, Dest: g.dest, DestName: "disk", IfIdle: true}); err != nil {
		t.Fatalf("another subject was refused: %v", err)
	}
	if _, err = g.r.Submit(Request{Kind: "service", Subject: "db", Trigger: TriggerManual, Dest: g.dest, DestName: "disk"}); err != nil {
		t.Fatalf("a request that did not ask to be refused was: %v", err)
	}
}

func TestRecover_AnInterruptedVerifyLeavesTheBackupsRecordAlone(t *testing.T) {
	g := newRecRig(t)
	dir := g.crashed("j-00000003", "service", "db")
	g.record("j-00000003", InflightRecord{Kind: "service", Subject: "db", BackupID: "20261202T040000Z-aaaa",
		Staging: dir, Phase: StepVerify, StartedUnix: g.started.Unix()})
	g.recover()

	if _, err := os.Stat(dir); err == nil {
		t.Fatal("the dump staged for the check survived recovery")
	}
	rec, err := StatusOf(g.state(), "service", "db")
	if err != nil || rec.LastError != "" || rec.LastFailedUnix != 0 {
		t.Fatalf("an unfinished check marked the backups as failed: %+v (%v)", rec, err)
	}
	if evs := g.ev.all(); len(evs) != 0 {
		t.Fatalf("events = %+v", evs)
	}
	if len(g.state().Inflight) != 0 {
		t.Fatal("the record outlived its cleanup")
	}
}
