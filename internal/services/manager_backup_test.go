package services

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"strings"
	"testing"

	"github.com/nanocloud-io/nanocloud/internal/backup"
	"github.com/nanocloud-io/nanocloud/internal/backup/backuptest"
)

const (
	dumpPayload = "PGDMP\x00../../etc/passwd\x00; rm -rf / $(id) `id`\n\x1b[31m"
	// pwCanary is planted as the service's password; nothing that leaves the
	// manager may carry it.
	pwCanary = "Canary-pw-7c1d9e"
)

// readyServices creates ready postgres services, each with the canary as its
// password, and scripts the guest to behave like one.
func readyServices(t *testing.T, names ...string) *harness {
	t.Helper()
	h := newHarness(t)
	h.guest.set("ready")
	for _, name := range names {
		if _, err := h.m.Create(context.Background(), CreateRequest{Name: name, Recipe: "postgres", Params: map[string]string{"database": "shop"}}); err != nil {
			t.Fatal(err)
		}
		h.waitState(t, name, StateReady)
		if err := h.store.Update(name, func(i *Instance) { i.Params["password"] = pwCanary }); err != nil {
			t.Fatal(err)
		}
	}
	h.guest.stream = func(_ string, cmd string, _ io.Reader, out io.Writer) error {
		switch {
		case strings.Contains(cmd, "pg_dump"):
			_, err := io.WriteString(out, dumpPayload)
			return err
		case strings.Contains(cmd, "pg_stat_user_tables"):
			_, err := io.WriteString(out, "3 120\n")
			return err
		case strings.Contains(cmd, "pg_database_size"):
			_, err := io.WriteString(out, "9000 500\n")
			return err
		}
		return nil
	}
	return h
}

func exit(status int, stderr string) error {
	return &ExitError{Status: status, Stderr: stderr, err: fmt.Errorf("Process exited with status %d", status)}
}

func TestManager_DumpUsesTheRolesVMAndHostKey(t *testing.T) {
	h := readyServices(t, "db", "db2")
	var ips []string
	inner := h.guest.stream
	h.guest.stream = func(ip, cmd string, in io.Reader, out io.Writer) error {
		ips = append(ips, ip)
		return inner(ip, cmd, in, out)
	}
	inst, err := h.store.Get("db2")
	if err != nil {
		t.Fatal(err)
	}
	want := inst.hostKey("db2")
	if want == "" {
		t.Fatal("the service has no recorded host key; the test would prove nothing")
	}
	var seenKey string
	h.m.guest = keyRecorder{h.guest, &seenKey}

	var buf bytes.Buffer
	if _, err := h.m.Dump(context.Background(), "db2", &buf); err != nil {
		t.Fatal(err)
	}
	if seenKey != want {
		t.Errorf("dumped with host key %q, want the one recorded for the VM: %q", seenKey, want)
	}
	for _, ip := range ips {
		if ip != "10.0.0.6" {
			t.Errorf("db2 was dumped over %s, want its own VM at 10.0.0.6", ip)
		}
	}
	if len(ips) == 0 {
		t.Fatal("nothing reached the guest")
	}
}

// keyRecorder notes the host key each Stream was given.
type keyRecorder struct {
	Guest
	key *string
}

func (k keyRecorder) Stream(ctx context.Context, ip, hostKey, cmd string, in io.Reader, out io.Writer) (string, error) {
	*k.key = hostKey
	return k.Guest.Stream(ctx, ip, hostKey, cmd, in, out)
}

func TestManager_DumpRefusesNotReady(t *testing.T) {
	h := newHarness(t)
	var called bool
	h.guest.stream = func(string, string, io.Reader, io.Writer) error { called = true; return nil }
	if _, err := h.m.Create(context.Background(), CreateRequest{Name: "db", Recipe: "postgres"}); err != nil {
		t.Fatal(err)
	}
	h.waitState(t, "db", StateInstalling)

	var buf bytes.Buffer
	_, err := h.m.Dump(context.Background(), "db", &buf)
	if !errors.Is(err, ErrNotReady) {
		t.Fatalf("dump of an installing service: %v, want ErrNotReady", err)
	}
	if want := "db isn't ready (it's installing), so it can't be dumped. The backup will run when it is."; err.Error() != want {
		t.Errorf("message %q, want %q", err, want)
	}
	if called || buf.Len() != 0 {
		t.Error("a service that is not ready was reached or written to")
	}

	for name, call := range map[string]func() error{
		"free":   func() error { _, _, err := h.m.Free(context.Background(), "db"); return err },
		"counts": func() error { _, err := h.m.Counts(context.Background(), "db", "shop_nc_verify"); return err },
		"restore copy": func() error {
			return h.m.RestoreCopy(context.Background(), "db", "shop_nc_verify", strings.NewReader("x"))
		},
		"drop copy": func() error { return h.m.DropCopy(context.Background(), "db", "shop_nc_verify") },
		"restore":   func() error { return h.m.Restore(context.Background(), "db", strings.NewReader("x")) },
	} {
		if err := call(); !errors.Is(err, ErrNotReady) {
			t.Errorf("%s of an installing service: %v, want ErrNotReady", name, err)
		}
	}
	if called {
		t.Error("a method reached a service that is not ready")
	}
}

func TestManager_RefusesAServiceWithNoBackupBlock(t *testing.T) {
	h := newHarness(t)
	h.guest.set("ready")
	h.guest.stream = func(string, string, io.Reader, io.Writer) error {
		t.Error("a recipe with no backup block reached the guest")
		return nil
	}
	if _, err := h.m.Create(context.Background(), CreateRequest{Name: "files", Recipe: "s3"}); err != nil {
		t.Fatal(err)
	}
	h.waitState(t, "files", StateReady)
	if _, err := h.m.Dump(context.Background(), "files", io.Discard); !errors.Is(err, ErrNoBackup) {
		t.Fatalf("dump of an s3 service: %v, want ErrNoBackup", err)
	}
	if _, _, err := h.m.Free(context.Background(), "files"); !errors.Is(err, ErrNoBackup) {
		t.Fatalf("free of an s3 service: %v, want ErrNoBackup", err)
	}
	if _, err := h.m.Dump(context.Background(), "ghost", io.Discard); !errors.Is(err, ErrNotFound) {
		t.Fatalf("dump of no service: %v, want ErrNotFound", err)
	}
}

func TestDump_DescribesTheBackupWithoutAnySecret(t *testing.T) {
	h := readyServices(t, "db")
	var buf bytes.Buffer
	info, err := h.m.Dump(context.Background(), "db", &buf)
	if err != nil {
		t.Fatal(err)
	}
	if buf.String() != dumpPayload {
		t.Errorf("the writer got %q, not the guest's bytes", buf.String())
	}
	if info.File != "dump.pgdump" || info.Counts == nil || *info.Counts != (backup.Counts{Tables: 3, RowsEstimate: 120}) {
		t.Errorf("info = %+v", info)
	}
	if info.Spec.Recipe != "postgres" || info.Spec.Size != "medium" || info.Spec.Params["database"] != "shop" {
		t.Errorf("spec = %+v", info.Spec)
	}
	if !strings.Contains(info.Includes, "The shop database") || !strings.Contains(info.Excludes, "Users and passwords") {
		t.Errorf("includes %q, excludes %q", info.Includes, info.Excludes)
	}
	// Every param the recipe marks secret or generated must be gone, not
	// blanked: the runner cannot tell which ones they were.
	if _, ok := info.Spec.Params["password"]; ok {
		t.Error("the password param is in the spec")
	}
	js, _ := json.Marshal(info)
	if all := fmt.Sprintf("%+v %s", info, js); strings.Contains(all, pwCanary) {
		t.Errorf("the password reached the dump's description: %s", all)
	}
}

func TestDump_FailsWhenTheGuestDoesNotFinish(t *testing.T) {
	h := readyServices(t, "db")
	for name, c := range map[string]struct {
		stream func(string, string, io.Reader, io.Writer) error
		want   string
	}{
		"non-zero exit": {func(_, _ string, _ io.Reader, out io.Writer) error {
			io.WriteString(out, "PGDMP-half") //nolint:errcheck
			return exit(1, "pg_dump: error: connection to server failed\x00\n")
		}, "the dump failed (exit 1): pg_dump: error: connection to server failed"},
		"nothing at all": {func(string, string, io.Reader, io.Writer) error { return nil }, "the dump was empty"},
	} {
		t.Run(name, func(t *testing.T) {
			h.guest.stream = func(ip, cmd string, in io.Reader, out io.Writer) error {
				if strings.Contains(cmd, "pg_stat_user_tables") {
					io.WriteString(out, "3 120") //nolint:errcheck
					return nil
				}
				return c.stream(ip, cmd, in, out)
			}
			_, err := h.m.Dump(context.Background(), "db", io.Discard)
			if err == nil || !strings.HasPrefix(err.Error(), c.want) {
				t.Fatalf("error %v, want it to start %q", err, c.want)
			}
			if strings.ContainsRune(err.Error(), 0) {
				t.Errorf("the guest's NUL reached the error: %q", err)
			}
		})
	}
}

// What a guest writes to stderr is its own to choose: it may print the
// password the daemon holds, and it is never more than the tail Stream keeps.
func TestDump_StderrIsRedactedAndCapped(t *testing.T) {
	h := readyServices(t, "db")
	h.guest.stream = func(_ string, cmd string, _ io.Reader, out io.Writer) error {
		if strings.Contains(cmd, "pg_stat_user_tables") {
			io.WriteString(out, "3 120") //nolint:errcheck
			return nil
		}
		return exit(1, "FATAL: password authentication failed; password="+pwCanary+" url=postgres://app:"+pwCanary+"@db/shop")
	}
	_, err := h.m.Dump(context.Background(), "db", io.Discard)
	if err == nil {
		t.Fatal("a failed dump reported success")
	}
	if strings.Contains(err.Error(), pwCanary) {
		t.Errorf("the password survived into the error: %v", err)
	}
	if !strings.Contains(err.Error(), "authentication failed") {
		t.Errorf("the useful part of stderr was lost: %v", err)
	}

	// A guest cannot make the error as long as it likes.
	h.guest.stream = func(string, string, io.Reader, io.Writer) error {
		return exit(1, strings.Repeat("x", 64<<10))
	}
	_, err = h.m.Dump(context.Background(), "db", io.Discard)
	if err == nil {
		t.Fatal("a failed dump reported success")
	}
	if len(err.Error()) > stderrTail+100 {
		t.Errorf("error is %d bytes long, want about %d at most", len(err.Error()), stderrTail)
	}

	// Non-exit failures can carry stderr too (Stream appends it).
	h.guest.stream = func(string, string, io.Reader, io.Writer) error {
		return fmt.Errorf("session ended: leaked %s", pwCanary)
	}
	_, err = h.m.Dump(context.Background(), "db", io.Discard)
	if err == nil || strings.Contains(err.Error(), pwCanary) {
		t.Errorf("a transport error carried the password: %v", err)
	}
}

func TestDump_HostKeyChangeIsReportedAsTheDocSays(t *testing.T) {
	h := readyServices(t, "db")
	h.guest.stream = func(string, string, io.Reader, io.Writer) error { return ErrHostKeyChanged }
	_, err := h.m.Dump(context.Background(), "db", io.Discard)
	if !errors.Is(err, ErrHostKeyChanged) || !strings.HasPrefix(err.Error(), "db's machine presented a different SSH key than before") {
		t.Fatalf("error %v", err)
	}
}

func TestCounts_RejectsNonInteger(t *testing.T) {
	h := readyServices(t, "db")
	for name, answer := range map[string]string{
		"empty":         "",
		"one number":    "3",
		"three numbers": "3 4 5",
		"word":          "3 many",
		"negative":      "3 -4",
		"signed":        "+3 4",
		"float":         "3 4.5",
		"hex":           "0x3 4",
		"overflow":      "3 99999999999999999999",
		"nul":           "3\x00 4",
		"a path":        "../../etc/passwd 4",
		"too long":      "3 " + strings.Repeat("1", 4096),
		"padded":        "3 4" + strings.Repeat(" ", 4096),
	} {
		t.Run(name, func(t *testing.T) {
			h.guest.stream = func(_ string, _ string, _ io.Reader, out io.Writer) error {
				_, err := io.WriteString(out, answer)
				return err
			}
			c, err := h.m.Counts(context.Background(), "db", "shop_nc_verify")
			if err == nil {
				t.Fatalf("Counts accepted %q as %+v", answer, c)
			}
			if _, _, ferr := h.m.Free(context.Background(), "db"); ferr == nil {
				t.Fatalf("Free accepted %q", answer)
			}
			// The guest wrote it; the error must not repeat it.
			for _, bad := range []string{"etc/passwd", "many", "\x00"} {
				if strings.Contains(err.Error(), bad) {
					t.Errorf("the error echoes the guest's answer: %v", err)
				}
			}
		})
	}

	h.guest.stream = func(_ string, _ string, _ io.Reader, out io.Writer) error {
		_, err := io.WriteString(out, " 14\t1200000\n")
		return err
	}
	c, err := h.m.Counts(context.Background(), "db", "shop_nc_verify")
	if err != nil || c != (backup.Counts{Tables: 14, RowsEstimate: 1200000}) {
		t.Fatalf("Counts = %+v, %v", c, err)
	}
	free, need, err := h.m.Free(context.Background(), "db")
	if err != nil || free != 14 || need != 1200000 {
		t.Fatalf("Free = %d, %d, %v", free, need, err)
	}
}

// The dump is stored as the guest wrote it. Nothing in it picks the file's
// name, shortens it, or reaches a shell on this side.
func TestGuestOutputIsNeverInterpreted(t *testing.T) {
	h := readyServices(t, "db")
	var buf bytes.Buffer
	info, err := h.m.Dump(context.Background(), "db", &buf)
	if err != nil {
		t.Fatal(err)
	}
	if buf.String() != dumpPayload {
		t.Fatalf("the dump was changed on the way: %q", buf.String())
	}
	if info.File != "dump.pgdump" {
		t.Errorf("the guest chose the file name: %q", info.File)
	}
	if err := backup.CheckFile("service", info.File); err != nil {
		t.Errorf("the recipe's file name is not on the allowlist: %v", err)
	}
}

func TestRestoreCopy_FeedsTheDumpAndNamesTheCopy(t *testing.T) {
	h := readyServices(t, "db")
	var gotIn, gotCmd string
	h.guest.stream = func(_ string, cmd string, in io.Reader, _ io.Writer) error {
		b, _ := io.ReadAll(in)
		gotIn, gotCmd = string(b), cmd
		return nil
	}
	if err := h.m.RestoreCopy(context.Background(), "db", "shop_nc_verify", strings.NewReader("the dump")); err != nil {
		t.Fatal(err)
	}
	if gotIn != "the dump" || !strings.Contains(gotCmd, "createdb -O app shop_nc_verify") {
		t.Errorf("stdin %q, command %q", gotIn, gotCmd)
	}
	if strings.Contains(gotCmd, pwCanary) {
		t.Error("the password is on the command line")
	}
	for _, db := range []string{"", "a b", "x;y", "../x", "a`b"} {
		if err := h.m.RestoreCopy(context.Background(), "db", db, strings.NewReader("x")); err == nil {
			t.Errorf("copy name %q reached the guest", db)
		}
	}
}

func TestRestoreCopy_ExitThreeIsRestoredWithWarnings(t *testing.T) {
	h := readyServices(t, "db")
	for name, c := range map[string]struct {
		err       error
		warnings  bool
		wantInErr string
	}{
		"clean":    {nil, false, ""},
		"warnings": {exit(ExitRestoredWithWarnings, "pg_restore: error: permission denied to create extension \"file_fdw\"\n"), true, "file_fdw"},
		"failed":   {exit(1, "pg_restore: error: relation \"t\" already exists\n"), false, "the test restore failed (exit 1)"},
		"usage":    {exit(2, "bad"), false, "exit 2"},
	} {
		t.Run(name, func(t *testing.T) {
			h.guest.stream = func(string, string, io.Reader, io.Writer) error { return c.err }
			err := h.m.RestoreCopy(context.Background(), "db", "shop_nc_verify", strings.NewReader("x"))
			if got := errors.Is(err, backup.ErrRestoredWithWarnings); got != c.warnings {
				t.Fatalf("restored-with-warnings = %v, want %v (err %v)", got, c.warnings, err)
			}
			if (err == nil) != (c.err == nil) {
				t.Fatalf("err = %v for %v", err, c.err)
			}
			if c.wantInErr != "" && !strings.Contains(err.Error(), c.wantInErr) {
				t.Errorf("error %q lacks %q", err, c.wantInErr)
			}
		})
	}
	// The in-place restore reports the same outcome the same way.
	h.guest.stream = func(string, string, io.Reader, io.Writer) error { return exit(ExitRestoredWithWarnings, "x") }
	if err := h.m.Restore(context.Background(), "db", strings.NewReader("x")); !errors.Is(err, backup.ErrRestoredWithWarnings) {
		t.Errorf("Restore with exit 3: %v", err)
	}
}

func TestDropCopy_RunsTheRecipesDropAndReportsFailure(t *testing.T) {
	h := readyServices(t, "db")
	var gotCmd string
	h.guest.stream = func(_ string, cmd string, _ io.Reader, _ io.Writer) error { gotCmd = cmd; return nil }
	if err := h.m.DropCopy(context.Background(), "db", "shop_nc_verify"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(gotCmd, "dropdb --if-exists --force shop_nc_verify") {
		t.Errorf("command %q", gotCmd)
	}
	h.guest.stream = func(string, string, io.Reader, io.Writer) error { return exit(1, "dropdb: error: boom") }
	if err := h.m.DropCopy(context.Background(), "db", "shop_nc_verify"); err == nil {
		t.Error("a drop that failed reported success")
	}
}

func TestRestore_OnlyAScriptThatEndedOnItsOwnLeavesTheOldDatabase(t *testing.T) {
	h := readyServices(t, "db")
	for name, c := range map[string]struct {
		err      error
		kept     bool
		warnings bool
	}{
		"clean":          {nil, false, false},
		"script failed":  {exit(1, "ERROR: database is being accessed by other users"), true, false},
		"connection cut": {errors.New("ssh: connection lost"), false, false},
		"warnings":       {exit(ExitRestoredWithWarnings, "extension"), false, true},
	} {
		t.Run(name, func(t *testing.T) {
			h.guest.stream = func(string, string, io.Reader, io.Writer) error { return c.err }
			err := h.m.Restore(context.Background(), "db", strings.NewReader("x"))
			if got := errors.Is(err, backup.ErrNotReplaced); got != c.kept {
				t.Errorf("not-replaced = %v, want %v (err %v)", got, c.kept, err)
			}
			if got := errors.Is(err, backup.ErrRestoredWithWarnings); got != c.warnings {
				t.Errorf("warnings = %v, want %v (err %v)", got, c.warnings, err)
			}
		})
	}
}

func TestRestore_AnEngineWithoutASwapNeverClaimsTheOldDatabaseSurvived(t *testing.T) {
	h := readyServices(t)
	if _, err := h.m.Create(context.Background(), CreateRequest{Name: "my", Recipe: "mysql", Params: map[string]string{"database": "shop"}}); err != nil {
		t.Fatal(err)
	}
	h.waitState(t, "my", StateReady)
	h.guest.stream = func(string, string, io.Reader, io.Writer) error { return exit(1, "ERROR 1049 gone") }
	err := h.m.Restore(context.Background(), "my", strings.NewReader("x"))
	if err == nil || errors.Is(err, backup.ErrNotReplaced) {
		t.Fatalf("a restore that drops the database first reported %v", err)
	}
}

func TestSwaps_IsTrueOnlyWhereTheRecipeRenamesIn(t *testing.T) {
	h := readyServices(t, "db")
	if _, err := h.m.Create(context.Background(), CreateRequest{Name: "my", Recipe: "mysql", Params: map[string]string{"database": "shop"}}); err != nil {
		t.Fatal(err)
	}
	h.waitState(t, "my", StateReady)
	for name, want := range map[string]bool{"db": true, "my": false} {
		if got, err := h.m.Swaps(name); err != nil || got != want {
			t.Errorf("Swaps(%s) = %v, %v; want %v", name, got, err, want)
		}
	}
	if _, err := h.m.Swaps("nope"); err == nil {
		t.Error("an unknown service answered")
	}
}

// DropCopy takes any name a script may use, and the live database is one.
func TestDropCopy_NeverDropsTheLiveDatabase(t *testing.T) {
	h := readyServices(t, "db")
	called := false
	h.guest.stream = func(string, string, io.Reader, io.Writer) error { called = true; return nil }
	if err := h.m.DropCopy(context.Background(), "db", "shop"); err == nil || called {
		t.Fatalf("DropCopy of the live database: err %v, reached the guest %v", err, called)
	}
}

// A command sent to a guest is named in a log by what it does, never by its
// text: the text carries the service's own params, and a recipe edited later
// may put one in it that is a secret. The value planted is one a command
// really contains, so a line that quoted the command would carry it.
func TestSecretsCanary_NoCommandIsLogged(t *testing.T) {
	c := backuptest.New(t)
	prev := log.Writer()
	log.SetOutput(c.Writer("log"))
	t.Cleanup(func() { log.SetOutput(prev) })

	h := readyServices(t, "db")
	inDB := c.Plant("a param a command is built from")
	if err := h.store.Update("db", func(i *Instance) { i.Params["user"] = inDB }); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	var sent []string
	inner := h.guest.stream
	h.guest.stream = func(ip, cmd string, in io.Reader, out io.Writer) error {
		sent = append(sent, cmd)
		return inner(ip, cmd, in, out)
	}

	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	_, err := h.m.Dump(ctx, "db", io.Discard)
	must(err)
	_, _, err = h.m.Free(ctx, "db")
	must(err)
	_, err = h.m.Counts(ctx, "db", "app_restored_1202_ab12cd34ef56")
	must(err)
	must(h.m.RestoreCopy(ctx, "db", "app_restored_1202_ab12cd34ef56", strings.NewReader("x")))
	must(h.m.Restore(ctx, "db", strings.NewReader("x")))
	must(h.m.DropCopy(ctx, "db", "app_restored_1202_ab12cd34ef56"))
	if !strings.Contains(strings.Join(sent, "\n"), inDB) {
		t.Fatal("no command carried the planted value, so this test proves nothing")
	}

	// And when a command fails, what is said about it.
	h.guest.stream = func(string, string, io.Reader, io.Writer) error {
		return exit(1, "FATAL: pg_dump: server closed the connection")
	}
	_, err = h.m.Dump(ctx, "db", io.Discard)
	c.CaptureString("dump error", fmt.Sprint(err))
	err = h.m.RestoreCopy(ctx, "db", "app_restored_1202_ab12cd34ef56", strings.NewReader("x"))
	c.CaptureString("restore error", fmt.Sprint(err))
	evs, _ := h.events.Since(0, 100)
	b, _ := json.Marshal(evs) //nolint:errcheck // plain structs marshal
	c.Capture("events", b)
	c.Check()
}

// A bash that a signal ended has no exit status, which says nothing of whether
// the swap had got as far as renaming the old database away.
func TestRestore_ABashEndedBySignalNeverClaimsTheOldDatabaseSurvived(t *testing.T) {
	h := readyServices(t, "db")
	h.guest.stream = func(string, string, io.Reader, io.Writer) error { return exit(-1, "") }
	err := h.m.Restore(context.Background(), "db", strings.NewReader("x"))
	if err == nil || errors.Is(err, backup.ErrNotReplaced) {
		t.Fatalf("a restore ended by a signal reported %v", err)
	}
}

func TestRestoreCopy_AnExistingCopyIsReportedAsSuch(t *testing.T) {
	h := readyServices(t, "db")
	h.guest.stream = func(string, string, io.Reader, io.Writer) error {
		return exit(ExitCopyExists, "a database named shop_restored already exists")
	}
	err := h.m.RestoreCopy(context.Background(), "db", "shop_restored", strings.NewReader("x"))
	if !errors.Is(err, backup.ErrCopyExists) {
		t.Fatalf("RestoreCopy over an existing copy: %v", err)
	}
}
