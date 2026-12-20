package services

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"

	"github.com/nanocloud-io/nanocloud/internal/backup"
)

// ErrNoBackup means the service's recipe has no backup block, so there is
// nothing to dump.
var ErrNoBackup = errors.New("services: this kind of service cannot be backed up")

// The manager is what the backup runner drives, through these two interfaces.
var (
	_ backup.Dumper   = (*Manager)(nil)
	_ backup.Restorer = (*Manager)(nil)
	_ backup.Replacer = (*Manager)(nil)
)

// The recipes' database name limit is declared in backupspec.go, where this
// package may not import backup; this fails to compile if the two part ways.
var _ [backup.MaxDatabaseName - maxBackupDatabaseName]struct{}
var _ [maxBackupDatabaseName - backup.MaxDatabaseName]struct{}

// maxAnswer bounds what Free and Counts read from the guest: a couple of
// numbers, so anything longer is not an answer.
const maxAnswer = 256

// wholeNumber is a decimal that cannot overflow an int64. ParseInt alone would
// also take a sign.
var wholeNumber = regexp.MustCompile(`^[0-9]{1,18}$`)

// backupTarget is one service resolved for a backup command: where to reach
// it, and the redactor for what its guest says back.
type backupTarget struct {
	inst   Instance
	recipe Recipe
	spec   *BackupSpec
	ip     string
	key    string
	red    *backup.Redactor
}

// target resolves a ready service that has a backup block. what finishes the
// refusal sentence ("... so it can't be <what>.") and tail follows it.
func (m *Manager) target(ctx context.Context, name, what, tail string) (backupTarget, error) {
	inst, err := m.store.Get(name)
	if err != nil {
		return backupTarget{}, err
	}
	recipe, _ := RecipeByID(inst.Recipe)
	if recipe.Backup == nil {
		return backupTarget{}, errorOf(ErrNoBackup, "%s is %s, which Nano Cloud cannot back up", inst.Name, recipe.Name)
	}
	vms, known := m.liveVMs(ctx)
	v := m.view(ctx, inst, vms, known)
	if v.State != StateReady || v.IP == "" {
		state := v.State
		if state == StateReady {
			state = "waiting for an address"
		}
		return backupTarget{}, errorOf(ErrNotReady, "%s isn't ready (it's %s), so it can't be %s.%s", inst.Name, state, what, tail)
	}

	// The guest's own words are untrusted, and may include anything the
	// daemon holds for this service.
	red := backup.NewRedactor([]byte(inst.VMPassword))
	for _, p := range recipe.Params {
		if p.Secret || p.Generate > 0 {
			red.Add([]byte(inst.Params[p.ID]))
		}
	}
	return backupTarget{inst: inst, recipe: recipe, spec: recipe.Backup, ip: v.IP, key: inst.hostKey(primaryVM(inst)), red: red}, nil
}

// stream runs one of the recipe's commands on the service's VM.
func (m *Manager) stream(ctx context.Context, t backupTarget, text, db string, stdin io.Reader, stdout io.Writer) error {
	script, err := t.recipe.RenderBackup(text, t.inst.Params, db)
	if err != nil {
		return err
	}
	_, err = m.guest.Stream(ctx, t.ip, t.key, "bash -c "+shellQuote(script), stdin, stdout)
	return err
}

// clean makes guest text safe to put in an error: at most the last 4 KiB, no
// control characters, no bytes that are not UTF-8, and none of the service's
// own secrets.
func (t backupTarget) clean(s string) string {
	if len(s) > stderrTail {
		s = s[len(s)-stderrTail:]
	}
	s = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' || (r >= 0x20 && r != 0x7f) {
			return r
		}
		return ' '
	}, strings.ToValidUTF8(s, "?"))
	return strings.TrimSpace(t.red.String(s))
}

// fail turns what Stream returned into an error fit to show: what failed, the
// exit status and the cleaned tail of stderr.
func (t backupTarget) fail(what string, err error) error {
	var exit *ExitError
	switch {
	case err == nil:
		return nil
	case errors.Is(err, ErrHostKeyChanged):
		return errorOf(ErrHostKeyChanged, "%s's machine presented a different SSH key than before, so Nano Cloud refused to connect. If you rebuilt it, Retry the service first.", t.inst.Name)
	case errors.As(err, &exit):
		text := fmt.Sprintf("%s failed (exit %d)", what, exit.Status)
		if msg := t.clean(exit.Stderr); msg != "" {
			text += ": " + msg
		}
		return &scriptError{text: text, exit: exit}
	}
	return t.red.Error(err)
}

// scriptError is a command that ended with a status of its own, as opposed to
// a connection that was lost or a context that ended while it ran.
type scriptError struct {
	text string
	exit *ExitError
}

func (e *scriptError) Error() string { return e.text }
func (e *scriptError) Unwrap() error { return e.exit }

// answer is a bounded buffer: a command that was asked for a number and
// writes more than a number's worth is not answering.
type answer struct{ buf bytes.Buffer }

func (a *answer) Write(p []byte) (int, error) {
	if a.buf.Len()+len(p) > maxAnswer {
		return 0, errors.New("the answer is longer than numbers can be")
	}
	return a.buf.Write(p)
}

// numbers runs a command that must print want whole numbers and nothing else.
// The guest wrote them, so a malformed answer is reported without repeating it.
func (m *Manager) numbers(ctx context.Context, t backupTarget, what, text, db string, want int) ([]int64, error) {
	var a answer
	if err := t.fail(what, m.stream(ctx, t, text, db, nil, &a)); err != nil {
		return nil, err
	}
	fields := strings.Fields(a.buf.String())
	out := make([]int64, 0, want)
	for _, f := range fields {
		if !wholeNumber.MatchString(f) {
			break
		}
		n, _ := strconv.ParseInt(f, 10, 64) // matched above, cannot overflow
		out = append(out, n)
	}
	if len(fields) != want || len(out) != want {
		return nil, fmt.Errorf("%s did not answer with %d whole numbers", what, want)
	}
	return out, nil
}

func (m *Manager) count(ctx context.Context, t backupTarget, db string) (backup.Counts, error) {
	n, err := m.numbers(ctx, t, "the table count", t.spec.Count, db, 2)
	if err != nil {
		return backup.Counts{}, err
	}
	return backup.Counts{Tables: n[0], RowsEstimate: n[1]}, nil
}

// written counts what passes through to the dump's writer.
type written struct {
	w io.Writer
	n int64
}

func (c *written) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

// Dump streams the service's database dump into w, as the guest wrote it, and
// describes it. A dump that ends in failure, or that is empty, is an error:
// the recipe's script is what makes an incomplete dump fail (pg_dump's own
// status, mysqldump's trailer), so exit 0 means the guest says it finished.
func (m *Manager) Dump(ctx context.Context, name string, w io.Writer) (backup.DumpInfo, error) {
	t, err := m.target(ctx, name, "dumped", " The backup will run when it is.")
	if err != nil {
		return backup.DumpInfo{}, err
	}
	// Counted first, so a service that cannot answer is refused before a byte
	// is written, and as close to the dump's own snapshot as it can be.
	counts, err := m.count(ctx, t, t.inst.Params["database"])
	if err != nil {
		return backup.DumpInfo{}, err
	}
	includes, err := t.recipe.RenderBackup(t.spec.Includes, t.inst.Params, "")
	if err != nil {
		return backup.DumpInfo{}, err
	}
	excludes, err := t.recipe.RenderBackup(t.spec.Excludes, t.inst.Params, "")
	if err != nil {
		return backup.DumpInfo{}, err
	}

	out := &written{w: w}
	if err := t.fail("the dump", m.stream(ctx, t, t.spec.Dump, "", nil, out)); err != nil {
		return backup.DumpInfo{}, err
	}
	if out.n == 0 {
		return backup.DumpInfo{}, errors.New("the dump was empty")
	}
	return backup.DumpInfo{
		File: "dump." + t.spec.Ext,
		// Only what BackupParams lets through.
		Spec:     backup.ServiceSpec{Recipe: t.inst.Recipe, Size: t.inst.Size, Params: t.recipe.BackupParams(t.inst.Params)},
		Counts:   &counts,
		Includes: includes,
		Excludes: excludes,
	}, nil
}

// Free reports the free space on the service's VM and the space a scratch
// restore of its database needs.
func (m *Manager) Free(ctx context.Context, name string) (guestFree, dbSize int64, err error) {
	t, err := m.target(ctx, name, "checked for room", "")
	if err != nil {
		return 0, 0, err
	}
	n, err := m.numbers(ctx, t, "the free-space check", t.spec.Free, "", 2)
	if err != nil {
		return 0, 0, err
	}
	return n[0], n[1], nil
}

// Counts reports the tables and rows now in database db, a scratch copy.
func (m *Manager) Counts(ctx context.Context, name, db string) (backup.Counts, error) {
	t, err := m.target(ctx, name, "checked", "")
	if err != nil {
		return backup.Counts{}, err
	}
	return m.count(ctx, t, db)
}

// restore feeds r to one of the recipe's restore commands. Exit status
// ExitRestoredWithWarnings is the data being in with something optional
// missing, which is returned as backup.ErrRestoredWithWarnings and not as a
// failure.
func (m *Manager) restore(ctx context.Context, t backupTarget, what, text, db string, r io.Reader) error {
	err := m.stream(ctx, t, text, db, r, io.Discard)
	var exit *ExitError
	if errors.As(err, &exit) && exit.Status == ExitRestoredWithWarnings {
		return fmt.Errorf("%w: %s", backup.ErrRestoredWithWarnings, t.clean(exit.Stderr))
	}
	return t.fail(what, err)
}

// RestoreCopy creates database intoDB from the dump on r, leaving the live
// database alone. The caller owns dropping the copy, except when intoDB was
// there already: that is ErrCopyExists, and nothing was created or touched.
func (m *Manager) RestoreCopy(ctx context.Context, name, intoDB string, r io.Reader) error {
	t, err := m.target(ctx, name, "restored into", "")
	if err != nil {
		return err
	}
	err = m.restore(ctx, t, "the test restore", t.spec.RestoreCopy, intoDB, r)
	var exit *ExitError
	if errors.As(err, &exit) && exit.Status == ExitCopyExists {
		return fmt.Errorf("%w: %w", backup.ErrCopyExists, err)
	}
	return err
}

// Recipe reports which recipe the service was made from, such as "postgres".
func (m *Manager) Recipe(name string) (string, error) {
	inst, err := m.store.Get(name)
	return inst.Recipe, err
}

// Restore replaces the service's live database with the dump on r. It does
// not check the dump: the caller must have verified its signature and hashes,
// because a dump is code the guest will run.
//
// Where the recipe swaps, a script that ends in failure has rolled back, so
// the old database is still there; a lost connection says nothing of the
// kind, and is returned as it is. So is a bash that a signal ended: it has no
// status, and nothing says the swap had not got as far as the rename.
func (m *Manager) Restore(ctx context.Context, name string, r io.Reader) error {
	t, err := m.target(ctx, name, "restored", "")
	if err != nil {
		return err
	}
	err = m.restore(ctx, t, "the restore", t.spec.Restore, "", r)
	var script *scriptError
	if t.spec.Swap && errors.As(err, &script) && script.exit.Status > 0 {
		return fmt.Errorf("%w: %w", backup.ErrNotReplaced, err)
	}
	return err
}

// Swaps reports whether the service's restore builds the new database beside
// the old one, which is the only way a failed restore can keep the old.
func (m *Manager) Swaps(name string) (bool, error) {
	inst, err := m.store.Get(name)
	if err != nil {
		return false, err
	}
	recipe, _ := RecipeByID(inst.Recipe)
	if recipe.Backup == nil {
		return false, errorOf(ErrNoBackup, "%s is %s, which Nano Cloud cannot back up", inst.Name, recipe.Name)
	}
	return recipe.Backup.Swap, nil
}

// DropCopy removes database db and anything granted on it. It succeeds when
// the database is already gone, because the recipe's script says so.
func (m *Manager) DropCopy(ctx context.Context, name, db string) error {
	t, err := m.target(ctx, name, "cleaned up", "")
	if err != nil {
		return err
	}
	// The script drops whatever it is named, and the live database has a name.
	if db == t.inst.Params["database"] {
		return fmt.Errorf("services: %q is the service's own database, not a copy", db)
	}
	return t.fail("dropping the copy", m.stream(ctx, t, t.spec.DropCopy, db, nil, io.Discard))
}
