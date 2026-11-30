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

// evlog is the sink a runner reports events to.
type evlog struct {
	mu  sync.Mutex
	evs []Event
}

func (l *evlog) add(e Event) {
	l.mu.Lock()
	l.evs = append(l.evs, e)
	l.mu.Unlock()
}

func (l *evlog) all() []Event {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.evs)
}

func (l *evlog) kinds() []string {
	var out []string
	for _, e := range l.all() {
		out = append(out, e.Kind)
	}
	return out
}

func (g *rig) status(subject string) StatusRecord {
	g.t.Helper()
	st, err := g.store.Load()
	if err != nil {
		g.t.Fatal(err)
	}
	rec, err := StatusOf(st, "service", subject)
	if err != nil {
		g.t.Fatal(err)
	}
	return rec
}

// seed puts a finished backup straight into the destination.
func (g *rig) seed(subject, id, trigger string, v *Verify) {
	g.t.Helper()
	put := func(file string, data []byte) {
		k, err := NewKey(g.store.BoxID(), "service", subject, id, file)
		if err == nil {
			_, err = g.mem.Put(context.Background(), k, bytes.NewReader(data))
		}
		if err != nil {
			g.t.Fatal(err)
		}
	}
	info := okInfo()
	man, err := Encode(Manifest{
		Kind: "service", Subject: subject, ID: id, BoxID: g.store.BoxID(), Trigger: trigger,
		Files: []File{{Name: info.File, Bytes: int64(len(payload)), SHA256: strings.Repeat("0", 64)}},
		Spec:  Spec{ServiceSpec: &info.Spec},
	})
	if err != nil {
		g.t.Fatal(err)
	}
	put(info.File, []byte(payload))
	put(SigFile, []byte("sig"))
	put("manifest.json", man)
	if v != nil {
		data, merr := json.Marshal(v)
		if merr != nil {
			g.t.Fatal(merr)
		}
		put("verify.json", data)
	}
}

// ids returns the backup ids that still have a manifest.
func (g *rig) ids(subject string) []string {
	g.t.Helper()
	p, err := NewPrefix(g.store.BoxID(), "service", subject)
	if err != nil {
		g.t.Fatal(err)
	}
	objs, err := g.mem.List(context.Background(), p)
	if err != nil {
		g.t.Fatal(err)
	}
	var out []string
	for _, o := range objs {
		if s, _ := o.Key.Path(); strings.HasSuffix(s, "/manifest.json") { //nolint:errcheck // built by NewKey
			parts := strings.Split(s, "/")
			out = append(out, parts[4])
		}
	}
	return out
}

func goodVerify() *Verify { return &Verify{Format: 1, Result: VerifyVerified} }

// idle waits until nothing is running, queued or waiting to retry.
func (g *rig) idle(subject string) []Job {
	g.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		busy := g.r.Busy("service", subject)
		js := g.r.Jobs()
		for _, j := range js {
			busy = busy || j.State == JobQueued || j.State == JobRunning
		}
		if !busy && len(js) > 0 {
			return js
		}
		time.Sleep(2 * time.Millisecond)
	}
	g.t.Fatal("the runner never went idle")
	return nil
}

func (g *rig) submitAs(trigger, subject string, keep Rules) string {
	g.t.Helper()
	id, err := g.r.Submit(Request{Kind: "service", Subject: subject, Trigger: trigger, Dest: g.dest, DestName: "disk", Keep: keep})
	if err != nil {
		g.t.Fatal(err)
	}
	return id
}

var oldIDs = []string{
	"20261120T040000Z-aaa1", "20261121T040000Z-aaa2", "20261122T040000Z-aaa3",
	"20261123T040000Z-aaa4", "20261124T040000Z-aaa5",
}

func TestRunner_PrunesOnlyAfterGoodRun(t *testing.T) {
	keep := Rules{Daily: 1}
	t.Run("a failed dump prunes nothing", func(t *testing.T) {
		g := newRig(t, func(context.Context, string, io.Writer) (DumpInfo, error) { return DumpInfo{}, errInjected })
		for _, id := range oldIDs {
			g.seed("db", id, "schedule", goodVerify())
		}
		g.start()
		if j := g.wait(g.submitAs("manual", "db", keep)); j.State != JobFailed {
			t.Fatalf("job ended %s", j.State)
		}
		if got := g.ids("db"); len(got) != len(oldIDs) {
			t.Fatalf("a failed run pruned: %v is left", got)
		}
	})
	t.Run("a failed test restore prunes nothing", func(t *testing.T) {
		g := newRig(t, okDump)
		g.rs.restore = func(context.Context, string, io.Reader) error { return errors.New("psql: syntax error") }
		for _, id := range oldIDs {
			g.seed("db", id, "schedule", goodVerify())
		}
		g.start()
		if j := g.wait(g.submitAs("manual", "db", keep)); j.State != JobFailed || j.Pruned != 0 {
			t.Fatalf("job ended %s, pruned %d", j.State, j.Pruned)
		}
		if got := g.ids("db"); len(got) != len(oldIDs)+1 {
			t.Fatalf("%v is left, want every old backup and the failed one", got)
		}
	})
	t.Run("a good run prunes what retention drops", func(t *testing.T) {
		g := newRig(t, okDump)
		for _, id := range oldIDs {
			g.seed("db", id, "schedule", goodVerify())
		}
		g.start()
		j := g.wait(g.submitAs("manual", "db", keep))
		if j.State != JobSucceeded || j.Pruned != len(oldIDs) {
			t.Fatalf("job ended %s, pruned %d: %s", j.State, j.Pruned, j.Error)
		}
		if got := g.ids("db"); len(got) != 1 || got[0] != j.BackupID {
			t.Fatalf("%v is left, want only %s", got, j.BackupID)
		}
	})
}

type deleteLog struct {
	Destination
	mu   sync.Mutex
	dels []string
}

func (d *deleteLog) Delete(ctx context.Context, key ObjectKey) error {
	p, _ := key.Path() //nolint:errcheck // built by NewKey
	d.mu.Lock()
	d.dels = append(d.dels, p)
	d.mu.Unlock()
	return d.Destination.Delete(ctx, key)
}

func TestPrune_DeletesManifestFirst(t *testing.T) {
	g := newRig(t, okDump)
	dl := &deleteLog{Destination: g.mem}
	g.dest = &failDest{Destination: dl}
	for _, id := range oldIDs {
		g.seed("db", id, "schedule", goodVerify())
	}
	g.start()
	if j := g.wait(g.submitAs("manual", "db", Rules{Daily: 1})); j.State != JobSucceeded {
		t.Fatalf("job ended %s: %s", j.State, j.Error)
	}
	seen := map[string]bool{}
	files := 0
	for _, p := range dl.dels {
		id := strings.Split(p, "/")[4]
		files++
		if !seen[id] && !strings.HasSuffix(p, "/manifest.json") {
			t.Fatalf("%s was deleted before its manifest", p)
		}
		seen[id] = true
	}
	if len(seen) != len(oldIDs) || files != 4*len(oldIDs) {
		t.Fatalf("deleted %d files of %d backups, want %d of %d: %v", files, len(seen), 4*len(oldIDs), len(oldIDs), dl.dels)
	}
}

func TestPrune_AbsentVerifyIsNotGood(t *testing.T) {
	g := newRig(t, okDump)
	g.seed("db", oldIDs[0], "schedule", nil) // never checked
	g.seed("db", oldIDs[1], "schedule", goodVerify())
	g.start()
	if j := g.wait(g.submitAs("manual", "db", Rules{Daily: 1})); j.State != JobSucceeded {
		t.Fatalf("job ended %s: %s", j.State, j.Error)
	}
	if got := g.ids("db"); !slices.Contains(got, oldIDs[0]) || slices.Contains(got, oldIDs[1]) {
		t.Fatalf("%v is left: the unchecked backup must stay, the verified one go", got)
	}
}

func TestPrune_ReadsTriggerFromManifest(t *testing.T) {
	g := newRig(t, okDump)
	// Both are a day and a half old, outside every slot but the 7-day grace
	// that only a before-restore backup gets.
	g.seed("db", "20261130T160000Z-bbb1", TriggerBeforeRestore, goodVerify())
	g.seed("db", "20261130T170000Z-bbb2", "schedule", goodVerify())
	g.start()
	if j := g.wait(g.submitAs("manual", "db", Rules{Daily: 1})); j.State != JobSucceeded {
		t.Fatalf("job ended %s: %s", j.State, j.Error)
	}
	got := g.ids("db")
	if !slices.Contains(got, "20261130T160000Z-bbb1") || slices.Contains(got, "20261130T170000Z-bbb2") {
		t.Fatalf("%v is left: the before-restore backup must stay, the scheduled one go", got)
	}
}

func TestRunner_FailuresSurviveRestart(t *testing.T) {
	fail := atomic.Bool{}
	fail.Store(true)
	dump := func(ctx context.Context, s string, w io.Writer) (DumpInfo, error) {
		if fail.Load() {
			return DumpInfo{}, errors.New("pg_dump: server closed the connection")
		}
		return okDump(ctx, s, w)
	}
	g := newRig(t, dump)
	g.start()
	if j := g.wait(g.submitAs("manual", "db", Rules{})); j.State != JobFailed {
		t.Fatalf("job ended %s", j.State)
	}
	rec := g.status("db")
	if rec.Failures != 1 || rec.LastFailedUnix == 0 || !strings.Contains(rec.LastError, "server closed") {
		t.Fatalf("status after one failure = %+v", rec)
	}

	// A new process: nothing in memory, only backups.json.
	s2, err := Open(g.store.file.Path())
	if err != nil {
		t.Fatal(err)
	}
	r2, err := New(Config{Store: s2, StagingDir: g.stage, Dumper: g.dump, Restorer: g.rs, Now: g.clk.now, Events: g.ev.add})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { r2.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	wait := func(id string) Job {
		wctx, wcancel := context.WithTimeout(ctx, 10*time.Second)
		defer wcancel()
		j, werr := r2.Wait(wctx, id)
		if werr != nil {
			t.Fatal(werr)
		}
		return j
	}
	submit := func() string {
		id, serr := r2.Submit(Request{Kind: "service", Subject: "db", Trigger: "manual", Dest: g.dest, DestName: "disk"})
		if serr != nil {
			t.Fatal(serr)
		}
		return id
	}
	if wait(submit()).State != JobFailed {
		t.Fatal("second run did not fail")
	}
	if rec = g.status("db"); rec.Failures != 2 {
		t.Fatalf("failures = %d after a restart and a second failure, want 2", rec.Failures)
	}
	fail.Store(false)
	if j := wait(submit()); j.State != JobSucceeded {
		t.Fatalf("job ended %s: %s", j.State, j.Error)
	}
	if rec = g.status("db"); rec.Failures != 0 || rec.LastError != "" || rec.LastOKID == "" {
		t.Fatalf("status after a success = %+v", rec)
	}
}

func TestRunner_RetriesScheduledRunsThenGivesUp(t *testing.T) {
	tests := []struct {
		name         string
		trigger      string
		failFirst    int // how many dumps fail before one works
		wantAttempts int
		wantKinds    []string
		wantFailures int
	}{
		{"fails every time", TriggerSchedule, 99, 3, []string{KindFailed}, 1},
		{"works on the retry", TriggerSchedule, 1, 2, []string{KindVerified, KindSucceeded}, 0},
		{"a manual run is not retried", "manual", 99, 1, []string{KindFailed}, 1},
		{"a before-restore backup is not retried", TriggerBeforeRestore, 99, 1, []string{KindFailed}, 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			g := newRig(t, func(ctx context.Context, s string, w io.Writer) (DumpInfo, error) {
				if int(calls.Add(1)) <= tc.failFirst {
					return DumpInfo{}, errInjected
				}
				return okDump(ctx, s, w)
			}, func(c *Config) { c.RetryDelays = []time.Duration{5 * time.Millisecond, 10 * time.Millisecond} })
			g.start()
			g.submitAs(tc.trigger, "db", Rules{})
			jobs := g.idle("db")
			if len(jobs) != tc.wantAttempts {
				t.Fatalf("%d attempts, want %d", len(jobs), tc.wantAttempts)
			}
			for i, j := range jobs {
				if j.Attempt != i+1 {
					t.Errorf("job %d is attempt %d", i, j.Attempt)
				}
				if last := i == len(jobs)-1; last == (j.RetryAtUnix != 0) {
					t.Errorf("attempt %d: retry_at = %d, last = %v", j.Attempt, j.RetryAtUnix, last)
				}
			}
			if got := g.ev.kinds(); !slices.Equal(got, tc.wantKinds) {
				t.Errorf("events = %v, want %v: only the last attempt announces a failure", got, tc.wantKinds)
			}
			if f := g.status("db").Failures; f != tc.wantFailures {
				t.Errorf("failures = %d, want %d: a night counts once, not once per attempt", f, tc.wantFailures)
			}
		})
	}
}

func TestRunner_ARetrySkippedAfterASuccess(t *testing.T) {
	var calls atomic.Int32
	g := newRig(t, func(ctx context.Context, s string, w io.Writer) (DumpInfo, error) {
		if calls.Add(1) == 1 {
			return DumpInfo{}, errInjected
		}
		return okDump(ctx, s, w)
	}, func(c *Config) { c.RetryDelays = []time.Duration{200 * time.Millisecond} })
	g.start()
	g.submitAs(TriggerSchedule, "db", Rules{})
	deadline := time.Now().Add(5 * time.Second)
	for !g.r.Busy("service", "db") && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	g.wait(g.submitAs("manual", "db", Rules{})) // somebody backs up by hand while it waits
	if jobs := g.idle("db"); len(jobs) != 2 {
		t.Fatalf("%d jobs ran: the retry went ahead although the subject had a good backup since", len(jobs))
	}
}

func TestEvents_DoNotNameTheSubject(t *testing.T) {
	const subject = "orders-db"
	runs := map[string]struct {
		mod  func(*rig)
		want []string
	}{
		"verified": {func(*rig) {}, []string{KindVerified, KindSucceeded}},
		"failed verification": {func(g *rig) {
			g.rs.restore = func(context.Context, string, io.Reader) error { return errors.New("psql: syntax error") }
		}, []string{KindVerifyFailed}},
		"not verified": {func(g *rig) { g.rs.free = 0 }, []string{KindSucceeded}},
	}
	for name, tc := range runs {
		t.Run(name, func(t *testing.T) {
			g := newRig(t, okDump)
			tc.mod(g)
			g.start()
			g.wait(g.submitAs("manual", subject, Rules{}))
			checkEvents(t, g.ev, subject, tc.want)
		})
	}
	t.Run("failed, then at risk", func(t *testing.T) {
		g := newRig(t, func(context.Context, string, io.Writer) (DumpInfo, error) { return DumpInfo{}, errInjected })
		g.start()
		for range AtRiskNights {
			g.wait(g.submitAs("manual", subject, Rules{}))
		}
		checkEvents(t, g.ev, subject, []string{KindFailed, KindFailed, KindFailed, KindAtRisk})
	})
}

func checkEvents(t *testing.T, l *evlog, subject string, want []string) {
	t.Helper()
	if got := l.kinds(); !slices.Equal(got, want) {
		t.Fatalf("events = %v, want %v", got, want)
	}
	for _, e := range l.all() {
		if e.Subject != subject {
			t.Errorf("%s names its subject %q, want %q", e.Kind, e.Subject, subject)
		}
		if strings.Contains(e.Message, subject) {
			t.Errorf("%s message %q names the subject; the feed already shows it as a chip", e.Kind, e.Message)
		}
	}
}

func TestEvents_AtRiskOncePerStreak(t *testing.T) {
	g := newRig(t, func(context.Context, string, io.Writer) (DumpInfo, error) { return DumpInfo{}, errInjected })
	g.start()
	for range AtRiskNights + 2 {
		g.wait(g.submitAs("manual", "db", Rules{}))
	}
	n := 0
	for _, k := range g.ev.kinds() {
		if k == KindAtRisk {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("%d at-risk events over %d failed nights, want 1: %v", n, AtRiskNights+2, g.ev.kinds())
	}
}

func TestEvents_AndStatusNeverCarryASecret(t *testing.T) {
	c := backuptest.New(t)
	captureLog(t, c)
	pw := c.Plant("service-password")
	g := newRig(t, func(_ context.Context, _ string, w io.Writer) (DumpInfo, error) {
		_, _ = io.WriteString(w, payload)
		return DumpInfo{}, fmt.Errorf("pg_dump: connection to postgres://app:%s@10.0.0.2/db failed", pw)
	})
	if err := g.store.Update(func(st *State) error {
		st.Keys = map[string]secret{"service-password": secret(pw)}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	g.start()
	g.wait(g.submitAs("manual", "db", Rules{}))
	ev, err := json.Marshal(g.ev.all())
	if err != nil {
		t.Fatal(err)
	}
	st, err := json.Marshal(g.status("db"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(ev, []byte(redacted)) {
		t.Fatalf("events %s carry no redaction marker, so this proves nothing", ev)
	}
	c.Capture("events", ev)
	c.Capture("status", st)
	c.Check()
}

func TestHealth(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	ago := func(d time.Duration) int64 { return now.Add(-d).Unix() }
	const day = 24 * time.Hour
	tests := []struct {
		name  string
		rec   StatusRecord
		every string
		want  Health
	}{
		{"never run", StatusRecord{}, "day", HealthNone},
		{"last night", StatusRecord{LastOKUnix: ago(8 * time.Hour)}, "day", HealthOK},
		{"two nights and two hours is still on time", StatusRecord{LastOKUnix: ago(2*day + 2*time.Hour)}, "day", HealthOK},
		{"a day more than that is stale", StatusRecord{LastOKUnix: ago(2*day + 3*time.Hour)}, "day", HealthStale},
		{"a weekly policy has longer to go", StatusRecord{LastOKUnix: ago(10 * day)}, "week", HealthOK},
		{"no policy is never stale", StatusRecord{LastOKUnix: ago(90 * day)}, "", HealthOK},
		{"one failed night", StatusRecord{LastOKUnix: ago(30 * time.Hour), Failures: 1}, "day", HealthFailing},
		{"failing beats stale", StatusRecord{LastOKUnix: ago(9 * day), Failures: 1}, "day", HealthFailing},
		{"three failed nights", StatusRecord{LastOKUnix: ago(4 * day), Failures: AtRiskNights}, "day", HealthAtRisk},
		{"failed with no good one ever", StatusRecord{Failures: 1}, "day", HealthFailing},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.rec.Health(tc.every, now); got != tc.want {
				t.Fatalf("health = %q, want %q", got, tc.want)
			}
		})
	}
}
