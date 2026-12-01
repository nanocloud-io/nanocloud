package services

import (
	"fmt"
	"regexp"
	"strings"
)

// ExitRestoredWithWarnings is the status a restore script exits with when
// the data is in but pg_restore could not create an extension that needs a
// superuser. It is an outcome of its own: not a failure, and not a clean
// restore to call verified without saying so.
const ExitRestoredWithWarnings = 3

// ExitCopyExists is the status a restore_copy script exits with when a
// database of that name is already there, before it has created anything.
const ExitCopyExists = 4

// maxBackupDatabaseName is the longest database name a backup supports; it
// must equal backup.MaxDatabaseName (manager_backup.go checks that).
const maxBackupDatabaseName = 36

// BackupSpec says how a database recipe is dumped and restored. Every command
// is a bash script over the recipe's non-secret params; the manager runs it
// as `bash -c <script>` on the service's VM, so an `exit` ends the script.
//
// A secret or generated param is refused at load: a command line is visible
// to every process on the guest, so the scripts authenticate by peer or
// socket instead (Postgres via runuser, MySQL as root over its socket).
//
// Commands that work on a database other than the live one (RestoreCopy,
// DropCopy, Count) also take {{.db}}, the copy's name.
type BackupSpec struct {
	// Ext names the dump file: dump.<Ext>.
	Ext string `yaml:"ext"`
	// Dump writes the dump to stdout and must fail when it is incomplete.
	Dump string `yaml:"dump"`
	// Restore replaces the live database with the dump on stdin.
	Restore string `yaml:"restore"`
	// Swap is true when Restore builds the new database beside the old and
	// swaps them, so that a script that fails leaves the old one alone.
	// Without it the database is dropped before the dump goes in.
	Swap bool `yaml:"swap"`
	// RestoreCopy creates database {{.db}} for the service's user from the
	// dump on stdin, leaving the live one alone.
	RestoreCopy string `yaml:"restore_copy"`
	// DropCopy removes {{.db}} and anything granted on it, and succeeds when
	// it is already gone.
	DropCopy string `yaml:"drop_copy"`
	// Count prints "<tables> <rows>" for {{.db}}: tables exact, rows exact or
	// an estimate, whichever the engine can give cheaply.
	Count string `yaml:"count"`
	// Free prints "<free bytes> <bytes a scratch restore needs>".
	Free string `yaml:"free"`
	// Includes and Excludes are the sentences a backup says about itself.
	Includes string `yaml:"includes"`
	Excludes string `yaml:"excludes"`
}

var (
	backupExtPattern = regexp.MustCompile(`^[a-z0-9]+(\.[a-z0-9]+)*$`)
	// backupDBPattern is what a copy's name may be before it reaches a script.
	backupDBPattern = regexp.MustCompile(`^[A-Za-z0-9_]{1,63}$`)
)

// backupValues are the names a backup template may use: the params that are
// neither secret nor generated, taken from params (and from "x" when it is nil).
func (r Recipe) backupValues(params map[string]string) map[string]string {
	values := map[string]string{}
	for _, p := range r.Params {
		if p.Secret || p.Generate > 0 {
			continue
		}
		if params == nil {
			values[p.ID] = "x"
		} else if v, ok := params[p.ID]; ok {
			values[p.ID] = v
		}
	}
	return values
}

// BackupParams is what a backup may record of an instance's params: nothing
// secret or generated.
func (r Recipe) BackupParams(params map[string]string) map[string]string {
	return r.backupValues(params)
}

// RenderBackup renders one of the recipe's backup templates over params,
// which may include secrets: those are dropped, so a template naming one
// fails instead of putting it on a command line. db is the copy's name for
// the templates that take it.
func (r Recipe) RenderBackup(text string, params map[string]string, db string) (string, error) {
	values := r.backupValues(params)
	if db != "" {
		if !backupDBPattern.MatchString(db) {
			return "", fmt.Errorf("services: %q is not a database name a backup may use", db)
		}
		values["db"] = db
	}
	return render(text, values)
}

func (r Recipe) validateBackup() error {
	b := r.Backup
	switch {
	case b == nil:
		return nil
	case len(r.Roles) > 0:
		return fmt.Errorf("backup: only a recipe without roles can be dumped")
	case !backupExtPattern.MatchString(b.Ext):
		return fmt.Errorf("backup: ext %q must be lowercase letters and digits, such as sql.gz", b.Ext)
	}
	if _, ok := r.param("db"); ok {
		return fmt.Errorf("backup: param id \"db\" is the name of the copy")
	}
	if err := r.checkDatabaseNameLimit(); err != nil {
		return err
	}
	for _, c := range []struct {
		what, text string
		copy       bool
	}{
		{"dump", b.Dump, false}, {"restore", b.Restore, false}, {"restore_copy", b.RestoreCopy, true},
		{"drop_copy", b.DropCopy, true}, {"count", b.Count, true}, {"free", b.Free, false},
		{"includes", b.Includes, false}, {"excludes", b.Excludes, false},
	} {
		if strings.TrimSpace(c.text) == "" {
			return fmt.Errorf("backup: needs %s", c.what)
		}
		db := ""
		if c.copy {
			db = "x"
		}
		if _, err := r.RenderBackup(c.text, nil, db); err != nil {
			return fmt.Errorf("backup %s: %w (a backup may use only params that are not secret or generated)", c.what, err)
		}
	}
	return nil
}

// checkDatabaseNameLimit refuses a recipe whose database param admits a name
// longer than backups support: the names made from it (a scratch copy, a copy
// to open, the one a swap builds) would pass an engine's 63-byte limit.
// shortcut: probes with repeated "a", "A", "0" and "_" and so misses a pattern
// that admits only longer names built from other characters; revisit if a
// recipe ever has one.
func (r Recipe) checkDatabaseNameLimit() error {
	p, ok := r.param("database")
	if !ok {
		return nil
	}
	if p.Pattern == "" {
		return nil // the shipped recipes are checked to have one by a test
	}
	re, err := regexp.Compile(p.Pattern)
	if err != nil {
		return fmt.Errorf("backup: param \"database\": %w", err)
	}
	for _, c := range []string{"a", "A", "0", "_"} {
		if re.MatchString(strings.Repeat(c, maxBackupDatabaseName+1)) {
			return fmt.Errorf("backup: param \"database\" admits names longer than %d characters, which a backup cannot make copies of", maxBackupDatabaseName)
		}
	}
	return nil
}
