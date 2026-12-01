package services

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/nanocloud-io/nanocloud/internal/backup"
)

const backupCanary = "Canary-pw-9f3a1c"

// backupTemplates lists every command of a recipe's backup block, with whether
// it takes the {{.db}} of the copy it works on.
func backupTemplates(b *BackupSpec) map[string]string {
	return map[string]string{
		"dump": b.Dump, "restore": b.Restore, "restore_copy": b.RestoreCopy,
		"drop_copy": b.DropCopy, "count": b.Count, "free": b.Free,
		"includes": b.Includes, "excludes": b.Excludes,
	}
}

// renderedBackup renders one command of a shipped recipe the way the manager
// will: over a real instance, whose password the template must never see.
func renderedBackup(t *testing.T, recipe, command string) string {
	t.Helper()
	r, ok := RecipeByID(recipe)
	if !ok || r.Backup == nil {
		t.Fatalf("%s has no backup block", recipe)
	}
	inst, err := newInstance(CreateRequest{Name: "db", Recipe: recipe, SSHPublicKey: testUserKey})
	if err != nil {
		t.Fatal(err)
	}
	inst.Params["password"] = backupCanary
	out, err := r.RenderBackup(backupTemplates(r.Backup)[command], inst.Params, "app_nc_verify")
	if err != nil {
		t.Fatalf("%s %s: %v", recipe, command, err)
	}
	return out
}

func TestCatalog_BackupTemplatesRender(t *testing.T) {
	for _, id := range []string{"postgres", "mysql"} {
		r, _ := RecipeByID(id)
		for name := range backupTemplates(r.Backup) {
			got := renderedBackup(t, id, name)
			if strings.TrimSpace(got) == "" || strings.Contains(got, "{{") || strings.Contains(got, "<no value>") {
				t.Errorf("%s %s rendered as %q", id, name, got)
			}
			if strings.Contains(got, backupCanary) {
				t.Errorf("%s %s carries the password:\n%s", id, name, got)
			}
		}
	}
}

func TestCatalog_BackupTemplatesUseNoSecretParams(t *testing.T) {
	base := `id: demo
name: Demo
category: x
description: d
image: ubuntu-24.04
sizes: [{id: s, label: S, vcpus: 1, memory_mb: 512, disk_gb: 5}]
install: echo hi
params:
  - {id: database, label: D, default: app}
  - {id: password, label: P, generate: 8, secret: true}
  - {id: token, label: T, default: abc, secret: true}
  - {id: salt, label: S, generate: 8}
`
	block := func(dump string) string {
		return base + "backup:\n  ext: sql\n  includes: i\n  excludes: e\n  free: echo 1 1\n" +
			"  restore: cat\n  restore_copy: cat\n  drop_copy: ':'\n  count: echo 1 1\n  dump: " + dump + "\n"
	}
	if _, err := loadCatalog(fstest.MapFS{"catalog/demo.yaml": {Data: []byte(block("dump {{.database}}"))}}); err != nil {
		t.Fatalf("a backup block with non-secret params must load: %v", err)
	}
	for name, dump := range map[string]string{
		"secret":     "dump -p {{.password}}",
		"secret set": "dump -p {{.token}}",
		"generated":  "dump -s {{.salt}}",
		"unknown":    "dump {{.nope}}",
		"no copy":    "dump {{.db}}",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := loadCatalog(fstest.MapFS{"catalog/demo.yaml": {Data: []byte(block(dump))}})
			if err == nil {
				t.Fatalf("loaded a backup template using %s", dump)
			}
		})
	}
}

// A recipe built without going through load must still never see a secret.
func TestRenderBackup_RefusesSecretParam(t *testing.T) {
	r := Recipe{Params: []Param{{ID: "database"}, {ID: "password", Secret: true}, {ID: "salt", Generate: 4}}}
	params := map[string]string{"database": "app", "password": backupCanary, "salt": "zzzz"}
	for _, tpl := range []string{"{{.password}}", "{{.salt}}"} {
		if out, err := r.RenderBackup("x "+tpl, params, ""); err == nil {
			t.Errorf("%s rendered: %q", tpl, out)
		}
	}
	if out, err := r.RenderBackup("pg_dump {{.database}}", params, ""); err != nil || out != "pg_dump app" {
		t.Errorf("render = %q, %v", out, err)
	}
}

func TestRenderBackup_CopyNameIsChecked(t *testing.T) {
	r := Recipe{Params: []Param{{ID: "database"}}}
	params := map[string]string{"database": "app"}
	for _, db := range []string{"a b", "x;y", "../x", "a`b", "", strings.Repeat("a", 64)} {
		if out, err := r.RenderBackup("drop {{.db}}", params, db); err == nil {
			t.Errorf("copy name %q rendered: %q", db, out)
		}
	}
	if out, err := r.RenderBackup("drop {{.db}}", params, "app_restored_1202"); err != nil || out != "drop app_restored_1202" {
		t.Errorf("render = %q, %v", out, err)
	}
}

// Recipes without a backup block (every one but the databases) stay valid.
func TestLoadCatalog_BackupBlockIsOptional(t *testing.T) {
	doc := `id: demo
name: Demo
category: x
description: d
image: ubuntu-24.04
sizes: [{id: s, label: S, vcpus: 1, memory_mb: 512, disk_gb: 5}]
install: echo hi
`
	rs, err := loadCatalog(fstest.MapFS{"catalog/demo.yaml": {Data: []byte(doc)}})
	if err != nil || rs[0].Backup != nil {
		t.Fatalf("recipe without a backup block: %v, %+v", err, rs)
	}
	for _, id := range []string{"kubernetes", "s3", "observability"} {
		if r, _ := RecipeByID(id); r.Backup != nil {
			t.Errorf("%s has a backup block", id)
		}
	}
}

func TestBackupScripts_AreValidBash(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not installed")
	}
	for _, id := range []string{"postgres", "mysql"} {
		r, _ := RecipeByID(id)
		for name := range backupTemplates(r.Backup) {
			if name == "includes" || name == "excludes" {
				continue
			}
			script := renderedBackup(t, id, name)
			if out, err := exec.Command(bash, "-n", "-c", script).CombinedOutput(); err != nil {
				t.Errorf("%s %s: bash -n: %v\n%s\n%s", id, name, err, out, script)
			}
		}
	}
}

// The spike's corrections, each pinned to the text that carries it.
func TestBackup_SpikeCorrections(t *testing.T) {
	dump := renderedBackup(t, "mysql", "dump")
	for _, want := range []string{"--single-transaction", "--routines", "--triggers", "--events", "pipefail", "-- Dump completed"} {
		if !strings.Contains(dump, want) {
			t.Errorf("mysql dump lacks %q:\n%s", want, dump)
		}
	}
	if got := renderedBackup(t, "postgres", "restore_copy"); !strings.Contains(got, "createdb -O app") {
		t.Errorf("postgres copy is not created for the service user:\n%s", got)
	}

	swap := renderedBackup(t, "postgres", "restore")
	for _, want := range []string{"createdb -O app", "ON_ERROR_STOP=1"} {
		if !strings.Contains(swap, want) {
			t.Errorf("postgres replace lacks %q", want)
		}
	}
	if stop, kill := strings.Index(swap, "ALLOW_CONNECTIONS false"), strings.Index(swap, "pg_terminate_backend"); stop < 0 || kill < 0 || stop > kill {
		t.Errorf("postgres replace must refuse connections before it terminates them:\n%s", swap)
	}
	if !strings.Contains(swap, "ALLOW_CONNECTIONS true") {
		t.Error("postgres replace never lets connections back in after a failure")
	}

	replace := renderedBackup(t, "mysql", "restore")
	if !strings.Contains(replace, "DROP DATABASE") || !strings.Contains(replace, "CREATE DATABASE") || strings.Contains(replace, "RENAME") {
		t.Errorf("mysql replace is drop, create and restore, never a rename:\n%s", replace)
	}
	if got := renderedBackup(t, "mysql", "restore_copy"); !strings.Contains(got, `SET sql_log_bin=0`) || !strings.Contains(got, "GRANT ALL PRIVILEGES ON `app_nc_verify`.*") {
		t.Errorf("mysql copy skips the binlog and grants the literal copy:\n%s", got)
	}
	if got := renderedBackup(t, "mysql", "drop_copy"); !strings.Contains(got, "REVOKE ALL PRIVILEGES ON `app_nc_verify`.*") {
		t.Errorf("mysql drop must revoke the per-copy grant:\n%s", got)
	}
	if got := renderedBackup(t, "postgres", "free"); !strings.Contains(got, "* 115 / 100") {
		t.Errorf("postgres free-space rule is 1.15x:\n%s", got)
	}
	if got := renderedBackup(t, "mysql", "free"); !strings.Contains(got, "* 110 / 100") {
		t.Errorf("mysql free-space rule is 1.1x:\n%s", got)
	}
}

// run executes a rendered script under bash with stub commands ahead of the
// real ones on PATH, so the shell logic runs without a database. Stubs log
// their arguments to $STUB_LOG.
func run(t *testing.T, script, stdin string, stubs map[string]string, env ...string) (stdout, stderr string, status int) {
	t.Helper()
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not installed")
	}
	dir := t.TempDir()
	stubs["sudo"] = "[ \"$1\" = -n ] && shift\nexec \"$@\"\n"
	stubs["runuser"] = "shift 3\nexec \"$@\"\n"
	for name, body := range stubs {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/bash\n"+body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command(bash, "-c", script)
	cmd.Env = append(os.Environ(), append(env, "PATH="+dir+":"+os.Getenv("PATH"), "STUB_LOG="+filepath.Join(dir, "log"))...)
	cmd.Stdin = strings.NewReader(stdin)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	status = 0
	if err := cmd.Run(); err != nil {
		ee, ok := err.(*exec.ExitError)
		if !ok {
			t.Fatal(err)
		}
		status = ee.ExitCode()
	}
	log, _ := os.ReadFile(filepath.Join(dir, "log"))
	return out.String(), errb.String() + "\nLOG\n" + string(log), status
}

const logArgs = "echo \"$(basename \"$0\") $*\" >> \"$STUB_LOG\"\n"

func TestMySQLDump_FailsWithoutItsTrailer(t *testing.T) {
	script := renderedBackup(t, "mysql", "dump")
	stub := func(trailer string, rc int) map[string]string {
		return map[string]string{"mysqldump": fmt.Sprintf("echo 'CREATE TABLE t (id int);'\n%s\nexit %d\n", trailer, rc)}
	}
	trailer := "echo '-- Dump completed on 2026-11-30 16:59:33'"
	for name, c := range map[string]struct {
		stub map[string]string
		ok   bool
	}{
		"complete":                    {stub(trailer, 0), true},
		"truncated, mysqldump says 0": {stub(":", 0), false},
		"mysqldump failed":            {stub(trailer, 2), false},
	} {
		t.Run(name, func(t *testing.T) {
			out, errs, status := run(t, script, "", c.stub)
			if (status == 0) != c.ok {
				t.Fatalf("status %d, want ok=%v\n%s", status, c.ok, errs)
			}
			zr, err := gzip.NewReader(strings.NewReader(out))
			if err != nil {
				t.Fatal(err)
			}
			text, _ := io.ReadAll(zr)
			if !strings.Contains(string(text), "CREATE TABLE") {
				t.Errorf("dump body lost on the way through: %q", text)
			}
		})
	}
}

// pg_restore exits 1 for an extension only a superuser may create, with all
// data restored. That is a reported outcome of its own, never a failure and
// never a plain success.
func TestPostgresRestore_ExtensionErrorsAreTheirOwnOutcome(t *testing.T) {
	extension := `pg_restore: error: could not execute query: ERROR:  permission denied to create extension "file_fdw"
HINT:  Must be superuser to create this extension.
pg_restore: error: could not execute query: ERROR:  extension "file_fdw" does not exist
pg_restore: warning: errors ignored on restore: 2`
	for _, command := range []string{"restore_copy", "restore"} {
		script := renderedBackup(t, "postgres", command)
		for name, c := range map[string]struct {
			rc, want int
			stderr   string
			dropped  bool
		}{
			"clean":               {0, 0, "", false},
			"extensions only":     {1, ExitRestoredWithWarnings, extension, false},
			"extension and other": {1, 1, extension + "\npg_restore: error: could not execute query: ERROR:  relation \"t\" already exists", true},
			"failed, no detail":   {1, 1, "", true},
		} {
			t.Run(command+"/"+name, func(t *testing.T) {
				stubs := map[string]string{
					"pg_restore": "cat >/dev/null\nprintf '%s\\n' \"$STUB_ERR\" >&2\nexit $STUB_RC\n",
					"createdb":   logArgs, "dropdb": logArgs, "psql": logArgs,
				}
				_, errs, status := run(t, script, "dump", stubs, "STUB_ERR="+c.stderr, fmt.Sprintf("STUB_RC=%d", c.rc))
				if status != c.want {
					t.Fatalf("status %d, want %d\n%s", status, c.want, errs)
				}
				// Replace clears a leftover scratch before it starts, so one drop is baseline there.
				target, baseline := "app_nc_verify", 0
				if command == "restore" {
					target, baseline = "app_restoring", 1
				}
				drops := strings.Count(errs, "dropdb --if-exists --force "+target)
				if (drops > baseline) != c.dropped {
					t.Errorf("scratch dropped = %v, want %v\n%s", drops > baseline, c.dropped, errs)
				}
			})
		}
	}
}

func TestPostgresReplace_SwapOrderAndUndo(t *testing.T) {
	script := renderedBackup(t, "postgres", "restore")
	stubs := func() map[string]string {
		return map[string]string{
			"pg_restore": "cat >/dev/null\nexit 0\n",
			"createdb":   logArgs, "dropdb": logArgs,
			"psql": logArgs + "if [ -n \"$STUB_FAIL\" ]; then case \"$*\" in *\"$STUB_FAIL\"*) exit 1;; esac; fi\n",
		}
	}
	index := func(log, s string) int { return strings.Index(log, s) }

	_, log, status := run(t, script, "dump", stubs())
	if status != 0 {
		t.Fatalf("status %d\n%s", status, log)
	}
	order := []string{`ALLOW_CONNECTIONS false`, `pg_terminate_backend`, `"app" RENAME TO "app_before_restore"`, `"app_restoring" RENAME TO "app"`, `DROP DATABASE "app_before_restore"`}
	for i := 1; i < len(order); i++ {
		if index(log, order[i-1]) < 0 || index(log, order[i-1]) > index(log, order[i]) {
			t.Errorf("%q must come before %q:\n%s", order[i-1], order[i], log)
		}
	}

	// Losing the second rename leaves no app at all: the old one goes back.
	_, log, status = run(t, script, "dump", stubs(), `STUB_FAIL="app_restoring" RENAME`)
	if status == 0 {
		t.Fatal("a failed swap reported success")
	}
	for _, want := range []string{`"app_before_restore" RENAME TO "app"`, "ALLOW_CONNECTIONS true", "dropdb --if-exists --force app_restoring"} {
		if !strings.Contains(log, want) {
			t.Errorf("failed swap did not %q:\n%s", want, log)
		}
	}

	// Failing before anything moved must not try to move anything back.
	_, log, status = run(t, script, "dump", stubs(), "STUB_FAIL=pg_terminate_backend")
	if status == 0 || strings.Contains(log, `"app_before_restore" RENAME TO "app"`) || !strings.Contains(log, "ALLOW_CONNECTIONS true") {
		t.Errorf("status %d, undo before any rename:\n%s", status, log)
	}
}

// mysqlStub answers the two queries the count script makes: the table list,
// and one COUNT(*) per table. Every call is logged.
func mysqlStub(rowsOut string) map[string]string {
	return map[string]string{"mysql": logArgs + `case "$*" in
*information_schema.tables*) printf '%b\n' "$STUB_TABLES" ;;
*"COUNT(*)"*) ` + rowsOut + ` ;;
*) exit 9 ;;
esac
`}
}

// InnoDB's TABLE_ROWS read about 6 for a 1000-row table on the spike host, so
// a count built on it would fail the drill's 10% rule on a small database
// that restored perfectly. The count must be a real count.
func TestMySQLCount_IsExactNotAnEstimate(t *testing.T) {
	script := renderedBackup(t, "mysql", "count")
	if strings.Contains(script, "TABLE_ROWS") {
		t.Fatalf("mysql count reads the engine's estimate:\n%s", script)
	}
	out, errs, status := run(t, script, "", mysqlStub("echo 1000"), `STUB_TABLES=orders\nitems\nusers`)
	if status != 0 || strings.TrimSpace(out) != "3 3000" {
		t.Fatalf("status %d, out %q, want 3 tables and 3000 rows\n%s", status, out, errs)
	}
	for _, table := range []string{"orders", "items", "users"} {
		if !strings.Contains(errs, "COUNT(*) FROM `app_nc_verify`.`"+table+"`") {
			t.Errorf("table %s was never counted:\n%s", table, errs)
		}
	}

	// A table name is data; a backtick in it must not end the identifier.
	_, errs, status = run(t, script, "", mysqlStub("echo 5"), "STUB_TABLES=we`ird")
	if status != 0 || !strings.Contains(errs, "`app_nc_verify`.`we``ird`") {
		t.Errorf("status %d; the name was not quoted as one identifier:\n%s", status, errs)
	}

	// A database with no tables is zero and zero, not an error.
	if out, _, status = run(t, script, "", mysqlStub("echo 7"), "STUB_TABLES="); status != 0 || strings.TrimSpace(out) != "0 0" {
		t.Errorf("empty database: status %d, out %q", status, out)
	}
}

func TestMySQLCount_FailsRatherThanGuess(t *testing.T) {
	script := renderedBackup(t, "mysql", "count")
	for name, rows := range map[string]string{
		"query fails":     "echo 'ERROR 1146: no such table' >&2; exit 1",
		"not a number":    "echo none",
		"nothing printed": ":",
	} {
		t.Run(name, func(t *testing.T) {
			out, errs, status := run(t, script, "", mysqlStub(rows), "STUB_TABLES=a")
			if status == 0 {
				t.Fatalf("status 0, out %q: a count that did not happen was reported\n%s", out, errs)
			}
		})
	}
}

// DROP DATABASE leaves the grant behind and REVOKE on a grant that was never
// there raises 1141, so a drop of a copy that is already gone must still end
// well; any other revoke failure must not.
func TestMySQLDropCopy_ToleratesAGrantThatIsGone(t *testing.T) {
	script := renderedBackup(t, "mysql", "drop_copy")
	stub := func(revoke string) map[string]string {
		return map[string]string{"mysql": logArgs + "case \"$*\" in *REVOKE*) " + revoke + " ;; esac\n"}
	}
	_, errs, status := run(t, script, "", stub("echo \"ERROR 1141 (42000): There is no such grant defined for user 'app' on host '%'\" >&2; exit 1"))
	if status != 0 || !strings.Contains(errs, "DROP DATABASE IF EXISTS `app_nc_verify`") {
		t.Errorf("a missing grant: status %d\n%s", status, errs)
	}
	_, errs, status = run(t, script, "", stub("echo 'ERROR 1045 (28000): Access denied' >&2; exit 1"))
	if status == 0 || strings.Contains(errs, "DROP DATABASE") {
		t.Errorf("another revoke failure: status %d\n%s", status, errs)
	}
}

// A copy that is already there is not the restore's to build over or, when it
// fails, to drop, so the script says so before it creates anything.
func TestRestoreCopy_ScriptsStopBeforeCreatingACopyThatExists(t *testing.T) {
	for _, tc := range []struct {
		recipe string
		stubs  map[string]string
		made   string
	}{
		{"postgres", map[string]string{
			"psql": logArgs + "[ -n \"$STUB_EXISTS\" ] && echo 1\nexit 0\n", "createdb": logArgs, "dropdb": logArgs,
			"pg_restore": "cat >/dev/null\n",
		}, "createdb"},
		{"mysql", map[string]string{
			"mysql": logArgs + "[ -n \"$STUB_EXISTS\" ] && echo 1\nexit 0\n", "gunzip": "cat >/dev/null\n",
		}, "CREATE DATABASE"},
	} {
		t.Run(tc.recipe, func(t *testing.T) {
			script := renderedBackup(t, tc.recipe, "restore_copy")
			_, log, status := run(t, script, "dump", tc.stubs, "STUB_EXISTS=1")
			if status != ExitCopyExists || strings.Contains(log, tc.made) || strings.Contains(log, "drop") {
				t.Fatalf("an existing copy: status %d, want %d, nothing created or dropped\n%s", status, ExitCopyExists, log)
			}
			if _, log, status = run(t, script, "dump", tc.stubs); status != 0 || !strings.Contains(log, tc.made) {
				t.Fatalf("a new copy: status %d, want 0 and %q\n%s", status, tc.made, log)
			}
		})
	}
}

// The names a backup makes from a database name (a scratch copy, a copy to
// open, the one a swap builds) must fit under both engines' 63-byte limit, so
// the recipes may not admit a name longer than backups support.
func TestRecipes_DatabaseNameLimitIsWhatBackupsSupport(t *testing.T) {
	for _, id := range []string{"postgres", "mysql"} {
		r, _ := RecipeByID(id)
		p, ok := r.param("database")
		if !ok || p.Pattern == "" {
			t.Fatalf("%s has no database param with a pattern", id)
		}
		re := regexp.MustCompile(p.Pattern)
		for n := 1; n <= 70; n++ {
			if got, want := re.MatchString(strings.Repeat("a", n)), n <= backup.MaxDatabaseName; got != want {
				t.Errorf("%s: a database name of %d characters is accepted = %v, want %v", id, n, got, want)
				break
			}
		}
	}
}

func TestLoadCatalog_BackupRefusesADatabaseNameLongerThanBackupsSupport(t *testing.T) {
	doc := func(pattern string) fstest.MapFS {
		return fstest.MapFS{"catalog/demo.yaml": {Data: []byte(`id: demo
name: Demo
category: x
description: d
image: ubuntu-24.04
sizes: [{id: s, label: S, vcpus: 1, memory_mb: 512, disk_gb: 5}]
install: echo hi
params:
  - {id: database, label: D, default: app, pattern: '` + pattern + `'}
backup:
  ext: sql
  includes: i
  excludes: e
  free: echo 1 1
  restore: cat
  restore_copy: cat
  drop_copy: ':'
  count: echo 1 1
  dump: dump {{.database}}
`)}}
	}
	if _, err := loadCatalog(doc(`^[a-z]{1,36}$`)); err != nil {
		t.Fatalf("a pattern within the limit: %v", err)
	}
	if _, err := loadCatalog(doc(`^[a-z]{1,62}$`)); err == nil || !strings.Contains(err.Error(), "database") {
		t.Fatalf("a pattern that admits names too long to back up: %v", err)
	}
}
