package backup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"
)

// DefaultTick is how often the scheduler looks for a run that is due.
const DefaultTick = time.Minute

// Policy is one subject's schedule as backups.json keeps it, under the key
// "<kind>/<name>". The key, not the document, says what it is for.
type Policy struct {
	Enabled bool `json:"enabled"`
	When    When `json:"when"`
	// Destination names where its backups go.
	Destination string `json:"destination"`
	Keep        Rules  `json:"keep"`
	Paused      bool   `json:"paused"`
}

// SchedulerConfig is what a Scheduler needs. Nothing in it changes after
// NewScheduler. The clock, the zone and the store are the runner's, so a
// policy is judged on the same time its runs are stamped with.
type SchedulerConfig struct {
	Runner *Runner
	// Dests finds a policy's destination by name.
	Dests func(name string) (Destination, error)
	// States is the reconcile loop's view of every VM, copied into VMState by
	// whoever wires the two. Nil reads as "nothing is restarting".
	States func() map[string]VMState
	// Since is when the daemon started, which the settle gate counts from;
	// the zero value means now.
	Since time.Time
	// Every is the time between ticks; zero means DefaultTick.
	Every time.Duration
}

// Scheduler turns policies into queued runs. It only ever asks the runner for
// a backup: it never starts or stops a VM, because the reconcile loop owns
// power state.
type Scheduler struct {
	cfg SchedulerConfig
	r   *Runner
	// told is the last problem logged per policy, so one that persists is
	// logged once rather than every tick. Only Tick touches it, and Tick is
	// not called concurrently.
	told map[string]string
}

// NewScheduler returns a Scheduler; start it with Run.
func NewScheduler(cfg SchedulerConfig) (*Scheduler, error) {
	if cfg.Runner == nil || cfg.Dests == nil {
		return nil, errors.New("backup: a scheduler needs a runner and a way to find destinations")
	}
	if cfg.Since.IsZero() {
		cfg.Since = cfg.Runner.cfg.Now()
	}
	if cfg.Every <= 0 {
		cfg.Every = DefaultTick
	}
	return &Scheduler{cfg: cfg, r: cfg.Runner, told: make(map[string]string)}, nil
}

// Run ticks until ctx is done. A fresh install has no policies and each tick
// then costs one read of backups.json.
func (s *Scheduler) Run(ctx context.Context) {
	t := time.NewTicker(s.cfg.Every)
	defer t.Stop()
	for {
		s.Tick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Tick queues a run for every policy that is due and not already queued,
// running or waiting to be retried.
func (s *Scheduler) Tick(ctx context.Context) {
	st, err := s.r.cfg.Store.Load()
	if err != nil {
		s.tell("", err)
		return
	}
	var states map[string]VMState
	if s.cfg.States != nil {
		states = s.cfg.States()
	}
	keys := make([]string, 0, len(st.Policies))
	for k := range st.Policies {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, key := range keys {
		if ctx.Err() != nil {
			return
		}
		s.tell(key, s.consider(st, key, states))
	}
}

// consider decides one policy.
func (s *Scheduler) consider(st State, key string, states map[string]VMState) error {
	kind, name, ok := strings.Cut(key, "/")
	var p Policy
	if !ok {
		return fmt.Errorf("policy %q is not <kind>/<name>", key)
	}
	if err := json.Unmarshal(st.Policies[key], &p); err != nil {
		return fmt.Errorf("policy %q is unreadable: %w", key, err)
	}
	if !p.Enabled || p.Paused || s.r.Busy(kind, name) {
		return nil
	}
	rec, err := StatusOf(st, kind, name)
	if err != nil {
		return err
	}
	now := s.r.cfg.Now()
	// nextRun counts from the last run, and with none, or one dated ahead of
	// this clock, it counts from now and so is never reached. Store the
	// corrected time and let the next tick find the slot after it.
	if rec.LastRunUnix == 0 || rec.LastRunUnix > now.Unix() {
		return setStatus(s.r.cfg.Store, kind, name, func(r *StatusRecord) { r.LastRunUnix = now.Unix() })
	}
	owed, err := due(p.When, time.Unix(rec.LastRunUnix, 0), now, s.r.cfg.Location, states, s.cfg.Since)
	if err != nil || !owed {
		return err
	}
	dest, err := s.cfg.Dests(p.Destination)
	if err != nil {
		return fmt.Errorf("destination %q: %w", p.Destination, err)
	}
	_, err = s.r.Submit(Request{Kind: kind, Subject: name, Trigger: TriggerSchedule, Keep: p.Keep, Dest: dest, DestName: p.Destination})
	return err
}

// tell logs err once for as long as it stays the same, and forgets it when
// the policy next passes.
func (s *Scheduler) tell(key string, err error) {
	if err == nil {
		delete(s.told, key)
		return
	}
	if msg := s.r.red.String(err.Error()); s.told[key] != msg {
		s.told[key] = msg
		log.Printf("backup: scheduler: %s", msg)
	}
}
