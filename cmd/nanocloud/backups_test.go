package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nanocloud-io/nanocloud/internal/backup"
	"github.com/nanocloud-io/nanocloud/internal/events"
	"github.com/nanocloud-io/nanocloud/internal/reconcile"
	"github.com/nanocloud-io/nanocloud/internal/services"
)

// fixedDisk stands in for the host's view of a disk, so a test does not depend
// on what the machine running it keeps its temp directory on.
func fixedDisk(dir string) backup.Evidence {
	dev, _ := backup.FolderDev(dir) //nolint:errcheck // a zero Dev only makes the placement level 1
	return backup.Evidence{Dev: dev, FS: "ext4", Media: backup.MediaFixed}
}

func testServices(t *testing.T, dir string) *services.Manager {
	t.Helper()
	m, err := services.New(services.NewStore(filepath.Join(dir, "services.json")), nil, filepath.Join(dir, "service_ed25519"))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// The scheduler's settle gate reads attempts, give-ups and degraded states, so
// every one has to survive the copy out of the reconcile loop's type.
func TestVMStates_CopiesWhatTheSettleGateReads(t *testing.T) {
	got := vmStates(map[string]reconcile.VMHealth{
		"web": {Attempts: 3},
		"db":  {GaveUp: true, Degraded: true},
	})
	want := map[string]backup.VMState{"web": {Attempts: 3}, "db": {GaveUp: true, Degraded: true}}
	if len(got) != len(want) || got["web"] != want["web"] || got["db"] != want["db"] {
		t.Fatalf("vmStates = %+v, want %+v", got, want)
	}
}

// The feed renders Event.VM as a chip beside the message, and its kinds are a
// closed set the frontend switches on.
func TestBackupEvents_SubjectGoesInTheChipNotTheMessage(t *testing.T) {
	for _, k := range []struct{ backup, feed string }{
		{backup.KindSucceeded, events.KindBackupSucceeded},
		{backup.KindFailed, events.KindBackupFailed},
		{backup.KindAtRisk, events.KindBackupAtRisk},
		{backup.KindVerified, events.KindBackupVerified},
		{backup.KindVerifyFailed, events.KindBackupVerifyFailed},
		{backup.KindInterrupted, events.KindBackupInterrupted},
		{backup.KindRestored, events.KindBackupRestored},
		{backup.KindRestoreFailed, events.KindBackupRestoreFailed},
		{backup.KindDeleted, events.KindBackupDeleted},
	} {
		ring := events.New(4)
		backupEvents(ring)(backup.Event{Level: backup.LevelWarn, Kind: k.backup, Subject: "orders-db", Message: "backup failed (attempt 1/3)", Detail: "disk full"})
		got, _ := ring.Since(0, 10)
		if len(got) != 1 {
			t.Fatalf("%s: %d events in the feed", k.backup, len(got))
		}
		e := got[0]
		if e.Kind != k.feed || e.VM != "orders-db" || e.Level != events.LevelWarn || e.Detail != "disk full" || strings.Contains(e.Message, "orders-db") {
			t.Fatalf("%s reached the feed as %+v", k.backup, e)
		}
	}
}

func TestBackups_WithoutServicesThereAreNone(t *testing.T) {
	if b := newBackups(backupDeps{StateDir: t.TempDir(), Probe: fixedDisk}); b != nil {
		t.Fatal("backups were set up with nothing to back up")
	}
	// nil is the disabled state, and the daemon calls it like any other.
	var b *backupSystem
	b.run(context.Background())
}

// Startup recovery is the one place a destination is swept: a backup folder
// that never got its manifest goes, and so does the record that named it.
func TestBackups_StartupSweepsWhatACrashedJobLeft(t *testing.T) {
	dir := t.TempDir()
	st, err := backup.Open(filepath.Join(dir, "backups.json"))
	if err != nil {
		t.Fatal(err)
	}
	rec, err := json.Marshal(backup.InflightRecord{Kind: "service", Subject: "db", BackupID: "x", Destination: "this-disk", Phase: backup.StepUpload})
	if err != nil {
		t.Fatal(err)
	}
	if err = st.Update(func(s *backup.State) error {
		s.Inflight = map[string]json.RawMessage{"j-0000abcd": rec}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	half := filepath.Join(dir, "backups", "nanocloud", st.BoxID(), "service", "db", backup.NewID(time.Now()))
	if err = os.MkdirAll(half, 0o700); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(half, "dump.pgdump"), []byte("half"), 0o600); err != nil {
		t.Fatal(err)
	}

	ring := events.New(8)
	b := newBackups(backupDeps{StateDir: dir, Services: testServices(t, dir), Events: ring, Probe: fixedDisk})
	if b == nil {
		t.Fatal("backups were not set up")
	}
	b.recover(context.Background())

	if _, err = os.Stat(half); err == nil {
		t.Fatal("the folder without a manifest survived startup recovery")
	}
	after, err := st.Load()
	if err != nil || len(after.Inflight) != 0 {
		t.Fatalf("record left behind (err %v): %v", err, after.Inflight)
	}
	if got, _ := ring.Since(0, 10); len(got) != 1 || got[0].Kind != events.KindBackupInterrupted || got[0].VM != "db" {
		t.Fatalf("feed = %+v", got)
	}
}

// The daemon's lifecycle owns the scheduler: it stops with the context.
func TestBackups_RunStopsWithItsContext(t *testing.T) {
	dir := t.TempDir()
	b := newBackups(backupDeps{StateDir: dir, Services: testServices(t, dir), Probe: fixedDisk})
	if b == nil {
		t.Fatal("backups were not set up")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	done := make(chan struct{})
	go func() { b.run(ctx); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("run did not return after its context ended")
	}
}

// A nil *Catalog inside the api's interface reads as present, and the routes
// would then run on nothing instead of answering "unavailable".
func TestBackups_TheAPIGetsNothingWhenBackupsAreOff(t *testing.T) {
	var off *backupSystem
	if off.api() != nil {
		t.Fatal("switched-off backups were handed to the api as present")
	}
	dir := t.TempDir()
	on := newBackups(backupDeps{StateDir: dir, Services: testServices(t, dir), Probe: fixedDisk})
	if on == nil || on.api() == nil {
		t.Fatal("running backups were not handed to the api")
	}
}

// A restore over a live database is queued only when the runner was given the
// thing that does it; without it every Replace would be refused at the door.
func TestBackups_TheRunnerCanReplaceADatabase(t *testing.T) {
	dir := t.TempDir()
	b := newBackups(backupDeps{StateDir: dir, Services: testServices(t, dir), Probe: fixedDisk})
	if b == nil {
		t.Fatal("backups were not set up")
		return
	}
	_, err := b.runner.Submit(backup.Request{Kind: "service", Subject: "db", Trigger: backup.TriggerManual,
		RestoreID: "20261202T040000Z-ab12", Mode: backup.ModeReplace, Dest: backup.NewMemDestination(backup.Placement{Level: 1}), DestName: "mem"})
	if err != nil {
		t.Fatalf("a replace was refused: %v", err)
	}
}

// started reports that it ran, and then runs until its context is done.
type started struct {
	name string
	said chan<- string
}

func (s started) Run(ctx context.Context) {
	s.said <- s.name
	<-ctx.Done()
}

// Recovery sweeps destinations and removes folders that have no manifest, so a
// job that is already running would lose the folder it is writing. Nothing may
// start before it is done.
func TestStartBackups_RecoversBeforeAnythingRuns(t *testing.T) {
	said := make(chan string, 3)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		startBackups(ctx, func(context.Context) { said <- "recover" }, started{"queue", said}, started{"scheduler", said})
		close(done)
	}()

	var order []string
	for range 3 {
		select {
		case s := <-said:
			order = append(order, s)
		case <-time.After(3 * time.Second):
			t.Fatalf("only %v had started", order)
		}
	}
	cancel()
	<-done
	if order[0] != "recover" {
		t.Fatalf("started in the order %v: recovery must come first", order)
	}
}
