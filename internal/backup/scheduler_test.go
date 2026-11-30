package backup

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"
)

// fixedClock stands still until a test moves it, so a tick sees the time the
// test chose and nothing else.
type fixedClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fixedClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fixedClock) set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = t
}

var (
	dec2at0625    = time.Date(2026, 12, 2, 6, 25, 0, 0, time.UTC)
	nightlyPolicy = Policy{Enabled: true, When: When{Every: "day", At: "04:00"}, Destination: "disk", Keep: Rules{Daily: 7}}
)

type schedRig struct {
	*rig
	clk    *fixedClock
	states map[string]VMState
	s      *Scheduler
}

// newSched returns a scheduler whose daemon started at since, with the clock
// at now.
func newSched(t *testing.T, now, since time.Time) *schedRig {
	t.Helper()
	clk := &fixedClock{t: now}
	g := &schedRig{clk: clk, states: map[string]VMState{}}
	g.rig = newRig(t, okDump, func(c *Config) { c.Now = clk.now })
	var err error
	g.s, err = NewScheduler(SchedulerConfig{
		Runner: g.r, Since: since,
		Dests:  func(string) (Destination, error) { return g.dest, nil },
		States: func() map[string]VMState { return g.states },
	})
	if err != nil {
		t.Fatal(err)
	}
	return g
}

func (g *schedRig) policy(subject string, p Policy) {
	g.t.Helper()
	raw, err := json.Marshal(p)
	if err == nil {
		err = g.store.Update(func(st *State) error {
			if st.Policies == nil {
				st.Policies = map[string]json.RawMessage{}
			}
			st.Policies["service/"+subject] = raw
			return nil
		})
	}
	if err != nil {
		g.t.Fatal(err)
	}
}

func (g *schedRig) lastRun(subject string, t time.Time) {
	g.t.Helper()
	if err := setStatus(g.store, "service", subject, func(r *StatusRecord) { r.LastRunUnix = t.Unix() }); err != nil {
		g.t.Fatal(err)
	}
}

func (g *schedRig) tick() []Job {
	g.s.Tick(context.Background())
	return g.r.Jobs()
}

// Three nights off is one run, however many ticks see it and whether or not
// the run has started yet; and once it has finished, the next tick owes none.
func TestScheduler_CatchUpAfterThreeNightsIsOneRun(t *testing.T) {
	g := newSched(t, dec2at0625, dec2at0625.Add(-20*time.Minute))
	g.policy("db", nightlyPolicy)
	g.lastRun("db", time.Date(2026, 11, 29, 4, 0, 0, 0, time.UTC))

	for i := range 3 {
		if jobs := g.tick(); len(jobs) != 1 {
			t.Fatalf("after tick %d there are %d jobs, want 1", i+1, len(jobs))
		}
	}
	if j := g.r.Jobs()[0]; j.Trigger != TriggerSchedule || j.Subject != "db" || j.Kind != "service" {
		t.Fatalf("job = %+v", j)
	}

	g.start()
	if j := g.wait(g.r.Jobs()[0].ID); j.State != JobSucceeded {
		t.Fatalf("catch-up run ended %s: %s", j.State, j.Error)
	}
	if jobs := g.tick(); len(jobs) != 1 {
		t.Fatalf("a finished catch-up left %d jobs after the next tick, want 1", len(jobs))
	}
}

// No backup starts while a VM is still restarting, and none at all in the
// first minutes after the daemon starts.
func TestScheduler_WaitsForSettle(t *testing.T) {
	g := newSched(t, dec2at0625, dec2at0625.Add(-6*time.Minute))
	g.policy("db", nightlyPolicy)
	g.lastRun("db", time.Date(2026, 12, 1, 4, 0, 0, 0, time.UTC))
	g.states["web"] = VMState{Attempts: 2}

	if jobs := g.tick(); len(jobs) != 0 {
		t.Fatalf("a backup was queued while a VM was restarting: %+v", jobs)
	}
	g.states["web"] = VMState{}
	if jobs := g.tick(); len(jobs) != 1 {
		t.Fatalf("a settled box queued %d jobs, want 1", len(jobs))
	}
}

func TestScheduler_SkipsPausedAndDisabledPolicies(t *testing.T) {
	g := newSched(t, dec2at0625, dec2at0625.Add(-20*time.Minute))
	for name, mod := range map[string]func(*Policy){
		"paused":   func(p *Policy) { p.Paused = true },
		"disabled": func(p *Policy) { p.Enabled = false },
	} {
		p := nightlyPolicy
		mod(&p)
		g.policy(name, p)
		g.lastRun(name, time.Date(2026, 12, 1, 4, 0, 0, 0, time.UTC))
	}
	if jobs := g.tick(); len(jobs) != 0 {
		t.Fatalf("a policy that is off was run: %+v", jobs)
	}
}

// A policy that has never run has no anchor to count from, and one the clock
// put in the future would hold the schedule until then. Either way the
// scheduler stores the anchor itself, since nextRun on its own slides forward
// with now and is never due.
func TestScheduler_AnchorsNewAndFuturePolicies(t *testing.T) {
	const noon = 12
	at := func(day, hour int) time.Time { return time.Date(2026, 12, day, hour, 0, 0, 0, time.UTC) }
	for name, tc := range map[string]struct {
		last time.Time // zero: no status at all
	}{
		"never ran":  {},
		"future run": {last: at(5, 4)},
	} {
		t.Run(name, func(t *testing.T) {
			g := newSched(t, at(2, noon), at(2, 0))
			g.policy("db", nightlyPolicy)
			if !tc.last.IsZero() {
				g.lastRun("db", tc.last)
			}
			if jobs := g.tick(); len(jobs) != 0 {
				t.Fatalf("ran at once instead of waiting for its slot: %+v", jobs)
			}
			if got := g.status("db").LastRunUnix; got != at(2, noon).Unix() {
				t.Fatalf("anchor = %d, want now (%d)", got, at(2, noon).Unix())
			}
			g.clk.set(at(3, 4).Add(time.Minute))
			if jobs := g.tick(); len(jobs) != 1 {
				t.Fatalf("the first slot queued %d jobs, want 1", len(jobs))
			}
		})
	}
}

func TestScheduler_RunStopsWithItsContext(t *testing.T) {
	g := newSched(t, dec2at0625, dec2at0625)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	done := make(chan struct{})
	go func() { g.s.Run(ctx); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return after its context ended")
	}
}

func TestNewScheduler_NeedsARunnerAndDestinations(t *testing.T) {
	if _, err := NewScheduler(SchedulerConfig{}); err == nil {
		t.Fatal("a scheduler with nothing to drive was accepted")
	}
	g := newRig(t, okDump)
	if _, err := NewScheduler(SchedulerConfig{Runner: g.r}); err == nil {
		t.Fatalf("a scheduler with no way to find a destination was accepted")
	}
}
