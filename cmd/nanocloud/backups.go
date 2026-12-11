package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/nanocloud-io/nanocloud/internal/api"
	"github.com/nanocloud-io/nanocloud/internal/backup"
	"github.com/nanocloud-io/nanocloud/internal/events"
	"github.com/nanocloud-io/nanocloud/internal/reconcile"
	"github.com/nanocloud-io/nanocloud/internal/services"
	"github.com/nanocloud-io/nanocloud/internal/version"
)

// backupSystem is what the daemon runs for backups. A nil one is backups
// switched off, which every method accepts.
type backupSystem struct {
	runner *backup.Runner
	sched  *backup.Scheduler
	rec    backup.RecoverConfig
	dests  *backup.Catalog
	desk   *backup.Desk
}

// backupDeps is what newBackups builds on.
type backupDeps struct {
	StateDir string
	// Pools returns the VM disk pools as they are now, which backups may not
	// live in; nil reads as none.
	Pools    func() []string
	Services *services.Manager
	Events   *events.Ring
	// States is the reconcile loop's view of every VM; nil reads as none.
	States func() map[string]backup.VMState
	// Probe is how the folder's disk is told apart; nil asks the host.
	Probe func(dir string) backup.Evidence
}

// newBackups opens backups.json beside the other state and builds the runner
// and the scheduler over it. Anything that cannot be set up, such as a store
// a newer release wrote or no services manager, is logged and returns nil:
// backups are off, the daemon is not.
func newBackups(d backupDeps) *backupSystem {
	stateDir, svc := d.StateDir, d.Services
	off := func(err error) *backupSystem {
		log.Printf("warning: backups unavailable: %v", err)
		return nil
	}
	if svc == nil {
		return off(errors.New("services are"))
	}
	root := filepath.Join(stateDir, "backups")
	if err := os.MkdirAll(root, 0o700); err != nil {
		return off(err)
	}
	storePath := filepath.Join(stateDir, "backups.json")
	store, err := backup.Open(storePath)
	if err != nil {
		return off(fmt.Errorf("%w\nRe-install the newer release, or move %s aside", err, storePath))
	}
	dev, err := backup.FolderDev(root)
	if err != nil {
		return off(err)
	}
	var pools []string
	if d.Pools != nil {
		pools = d.Pools()
	}
	folder, err := backup.NewFolder(backup.FolderSpec{Root: root, Dev: dev, Pools: pools, StateDir: stateDir, Probe: d.Probe, BuiltIn: true})
	if err != nil {
		return off(err)
	}
	dests, err := backup.NewCatalog(backup.CatalogConfig{Store: store, ThisDisk: folder, ThisDiskPath: root,
		Pools: d.Pools, StateDir: stateDir, Probe: d.Probe})
	if err != nil {
		return off(err)
	}
	host, _ := os.Hostname() //nolint:errcheck // provenance only; an empty name is fine
	staging := filepath.Join(root, ".staging")
	emit := backupEvents(d.Events)
	runner, err := backup.New(backup.Config{Store: store, StagingDir: staging, Dumper: svc, Restorer: svc, Replacer: svc,
		Hostname: host, Version: version.Version, Events: emit, Location: time.Local})
	if err != nil {
		return off(err)
	}
	sched, err := backup.NewScheduler(backup.SchedulerConfig{Runner: runner, States: d.States,
		Dests: dests.Get})
	if err != nil {
		return off(err)
	}
	desk, err := backup.NewDesk(backup.DeskConfig{Catalog: dests, Runner: runner})
	if err != nil {
		return off(err)
	}
	// No hypervisor yet: nothing backs up a VM, so no libvirt job can be left running.
	return &backupSystem{runner: runner, sched: sched, dests: dests, desk: desk,
		rec: backup.RecoverConfig{Store: store, StagingDir: staging, Dests: dests.Usable(), Events: emit, Now: time.Now}}
}

// api is what the HTTP routes use. It is a nil interface, not an interface
// holding a nil pointer, when backups are off, so the routes can tell.
func (b *backupSystem) api() api.Backups {
	if b == nil {
		return nil
	}
	return b.desk
}

// recover cleans up after a daemon that stopped mid-job. It runs before the
// runner takes a job, since it sweeps destinations.
func (b *backupSystem) recover(ctx context.Context) {
	if err := backup.Recover(ctx, b.rec); err != nil {
		log.Printf("warning: backup recovery: %v", err)
	}
}

// run recovers, then runs the queue and the scheduler until ctx is done.
func (b *backupSystem) run(ctx context.Context) {
	if b == nil {
		return
	}
	startBackups(ctx, b.recover, b.runner, b.sched)
}

// loop is something that runs until its context is done.
type loop interface{ Run(ctx context.Context) }

// startBackups runs sweep to its end, and only then starts the queue and the
// scheduler, because recovery sweeps destinations and a live job's folder has
// no manifest yet. It returns when both have stopped.
func startBackups(ctx context.Context, sweep func(context.Context), queue, sched loop) {
	sweep(ctx)
	var wg sync.WaitGroup
	wg.Go(func() { queue.Run(ctx) })
	sched.Run(ctx)
	wg.Wait()
}

// vmStates copies the reconcile loop's view of each VM into what the
// scheduler's settle gate reads, so neither package imports the other.
func vmStates(h map[string]reconcile.VMHealth) map[string]backup.VMState {
	out := make(map[string]backup.VMState, len(h))
	for id, s := range h {
		out[id] = backup.VMState{GaveUp: s.GaveUp, Degraded: s.Degraded, Attempts: s.Attempts}
	}
	return out
}

// backupEvents appends what the runner announces to the feed. The subject
// goes in the VM chip: the message is a predicate and never names it.
func backupEvents(ring *events.Ring) func(backup.Event) {
	return func(e backup.Event) {
		ring.Append(events.Event{Level: e.Level, Kind: e.Kind, VM: e.Subject, Message: e.Message, Detail: e.Detail})
	}
}
