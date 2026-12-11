package api_test

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nanocloud-io/nanocloud/internal/backup"
	"github.com/nanocloud-io/nanocloud/internal/backup/backuptest"
	"github.com/nanocloud-io/nanocloud/internal/events"
)

// lifecycleFixture is the backup fixture over libvirt's test driver, since
// creating and deleting a service goes through the VM API.
func lifecycleFixture(t *testing.T) backupFixture {
	t.Helper()
	return newBackupFixtureWith(t, localDisk, nil, libvirtManager(t))
}

func (f backupFixture) policies(t *testing.T) map[string]backup.PolicyView {
	t.Helper()
	rec := f.as(false, http.MethodGet, "/backups/policies", "")
	var b struct {
		Policies []backup.PolicyView `json:"policies"`
	}
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &b) != nil {
		t.Fatalf("GET /backups/policies = %d %s", rec.Code, rec.Body)
	}
	out := map[string]backup.PolicyView{}
	for _, p := range b.Policies {
		out[p.Subject] = p
	}
	return out
}

// backUpDirect takes a backup through the runner: the seeded services have no
// VMs on libvirt's test driver, so the route that checks readiness refuses them.
func (f backupFixture) backUpDirect(t *testing.T, name string) {
	t.Helper()
	id, err := f.runner.Submit(backup.Request{Kind: "service", Subject: name, Trigger: backup.TriggerManual, Dest: f.mem, DestName: backup.ThisDisk})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if j, err := f.runner.Wait(ctx, id); err != nil || j.State != backup.JobSucceeded {
		t.Fatalf("backup of %s = %+v (%v)", name, j, err)
	}
}

// exists reports whether the services manager knows name.
func (f backupFixture) exists(name string) bool {
	return f.as(true, http.MethodGet, "/services/"+name, "").Code == http.StatusOK
}

// createService posts a create and, when it was accepted, deletes the service
// when the test ends so no build is left running over the test's directories.
func (f backupFixture) createService(t *testing.T, session bool, name, recipe, backupJSON string) *httptest.ResponseRecorder {
	t.Helper()
	body := `{"name":"` + name + `","recipe":"` + recipe + `","size":"small"` + backupJSON + `}`
	rec := f.as(session, http.MethodPost, "/services", body)
	if rec.Code == http.StatusAccepted {
		t.Cleanup(func() { f.as(true, http.MethodDelete, "/services/"+strings.TrimSpace(name), "") })
	}
	return rec
}

func chosen(dest string) string {
	return `,"backup":` + nightlyBody(dest)
}

func TestServiceCreate_WritesPolicyOnlyOnSuccess(t *testing.T) {
	f := lifecycleFixture(t)

	// "db" is taken: the create fails, so nothing may be scheduled for it.
	if rec := f.createService(t, true, "db", "postgres", chosen("this-disk")); rec.Code == http.StatusAccepted {
		t.Fatalf("creating a service whose name is taken = %d", rec.Code)
	}
	if got := f.policies(t); len(got) != 0 {
		t.Fatalf("a failed create left %+v", got)
	}

	// The name is trimmed by the services manager; the schedule follows its name.
	rec := f.createService(t, true, " fresh ", "postgres", chosen("this-disk"))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("create = %d %s", rec.Code, rec.Body)
	}
	var made struct {
		Name   string             `json:"name"`
		Policy *backup.PolicyView `json:"backup_policy"`
		Error  string             `json:"backup_error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &made); err != nil || made.Name != "fresh" || made.Policy == nil || made.Error != "" {
		t.Fatalf("response = %s (%v)", rec.Body, err)
	}
	got, ok := f.policies(t)["service/fresh"]
	want := backup.Policy{Enabled: true, When: backup.When{Every: "day", At: "04:00"}, Destination: "this-disk",
		Keep: backup.Rules{Daily: 7, Weekly: 4, Monthly: 3}}
	if !ok || got.Enabled != want.Enabled || got.When.Every != "day" || got.When.At != "04:00" ||
		got.Destination != want.Destination || got.Keep != want.Keep || got.Paused {
		t.Fatalf("policies = %+v", f.policies(t))
	}
	if made.Policy.Subject != "service/fresh" || got.Sentence != made.Policy.Sentence {
		t.Fatalf("the response names %+v, the store holds %+v", made.Policy, got)
	}
}

func TestServiceCreate_RefusesBadBackupBeforeCreatingAnything(t *testing.T) {
	f := lifecycleFixture(t)
	for name, tc := range map[string]struct {
		session   bool
		recipe    string
		backup    string
		want      int
		mustSay   string
		mustNotBe string
	}{
		"bad schedule": {true, "postgres", strings.Replace(chosen("this-disk"), `"every":"day"`, `"every":"month"`, 1), http.StatusBadRequest, "day", ""},
		"keeps nothing": {true, "postgres", strings.Replace(chosen("this-disk"), `"keep":{"daily":7,"weekly":4,"monthly":3}`,
			`"keep":{"daily":0,"weekly":0,"monthly":0}`, 1), http.StatusBadRequest, "At least one", ""},
		"unknown destination":             {true, "postgres", chosen("nowhere"), http.StatusUnprocessableEntity, "no destination", ""},
		"no destination":                  {true, "postgres", chosen(""), http.StatusUnprocessableEntity, "no destination", ""},
		"a recipe without a backup block": {true, "s3", chosen("this-disk"), http.StatusUnprocessableEntity, "cannot be backed up", ""},
		"a token may not set a policy":    {false, "postgres", chosen("this-disk"), http.StatusForbidden, "browser session", ""},
	} {
		t.Run(name, func(t *testing.T) {
			rec := f.createService(t, tc.session, "newdb", tc.recipe, tc.backup)
			if rec.Code != tc.want || !strings.Contains(rec.Body.String(), tc.mustSay) {
				t.Fatalf("create = %d %q, want %d saying %q", rec.Code, rec.Body, tc.want, tc.mustSay)
			}
			if f.exists("newdb") {
				t.Error("a refused request still created the service")
			}
			if got := f.policies(t); len(got) != 0 {
				t.Errorf("a refused request left %+v", got)
			}
		})
	}
}

// Q1: the schedule is what the person saw and kept, never something added behind their back.
func TestServiceCreate_NoPolicyUnlessTheClientSendsOne(t *testing.T) {
	f := lifecycleFixture(t)
	for name, tc := range map[string]struct{ name, backup string }{
		"no field":           {"plain", ""},
		"null":               {"nulled", `,"backup":null`},
		"switched off":       {"off", `,"backup":{"enabled":false}`},
		"off and incomplete": {"offodd", `,"backup":{"enabled":false,"destination":"nowhere","when":{"every":"month"}}`},
	} {
		t.Run(name, func(t *testing.T) {
			if rec := f.createService(t, true, tc.name, "postgres", tc.backup); rec.Code != http.StatusAccepted {
				t.Fatalf("create = %d %s", rec.Code, rec.Body)
			}
			if got := f.policies(t); len(got) != 0 {
				t.Fatalf("a schedule appeared that nobody asked for: %+v", got)
			}
		})
	}
	// A token can still create a service; it just cannot choose a schedule.
	if rec := f.createService(t, false, "tokened", "postgres", ""); rec.Code != http.StatusAccepted {
		t.Fatalf("token create = %d %s", rec.Code, rec.Body)
	}
}

func TestBackupProposal(t *testing.T) {
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	f := newBackupFixtureAt(t, localDisk, func() time.Time { return now })

	for _, session := range []bool{true, false} {
		rec := f.as(session, http.MethodGet, "/backups/proposal?recipe=postgres", "")
		var p struct {
			Recipe           string       `json:"recipe"`
			Offered          bool         `json:"offered"`
			Enabled          bool         `json:"enabled"`
			When             backup.When  `json:"when"`
			Keep             backup.Rules `json:"keep"`
			Destination      string       `json:"destination"`
			DestinationLabel string       `json:"destination_label"`
			Level            int          `json:"level"`
			LevelWord        string       `json:"level_word"`
			Usable           bool         `json:"usable"`
			Problem          string       `json:"problem"`
			Sentence         string       `json:"sentence"`
			Timezone         string       `json:"timezone"`
			FirstRun         string       `json:"first_run"`
			FirstRunUnix     int64        `json:"first_run_unix"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil || rec.Code != http.StatusOK {
			t.Fatalf("session=%v proposal = %d %s", session, rec.Code, rec.Body)
		}
		if p.Recipe != "postgres" || !p.Offered || !p.Enabled || !p.Usable || p.Problem != "" ||
			p.When.Every != "day" || p.When.At != "04:00" || len(p.When.Days) != 0 || p.Keep != (backup.Rules{Daily: 7, Weekly: 4, Monthly: 3}) ||
			p.Destination != "this-disk" || p.DestinationLabel != "This disk" || p.Level != 1 || p.LevelWord != "Same disk only" ||
			p.Sentence != "Every night at 04:00, keep 7 daily, 4 weekly, 3 monthly" || p.Timezone == "" ||
			p.FirstRun != "2026-12-02T04:00:00Z" || p.FirstRunUnix != time.Date(2026, 12, 2, 4, 0, 0, 0, time.UTC).Unix() {
			t.Fatalf("session=%v proposal = %+v", session, p)
		}
	}
	if got := f.policies(t); len(got) != 0 {
		t.Fatalf("asking for a proposal saved %+v", got)
	}

	for path, tc := range map[string]struct {
		want int
		says string
	}{
		"/backups/proposal?recipe=s3":    {http.StatusOK, `"offered":false`},
		"/backups/proposal?recipe=redis": {http.StatusNotFound, "no such service recipe"},
		"/backups/proposal":              {http.StatusBadRequest, "recipe"},
	} {
		if rec := f.as(false, http.MethodGet, path, ""); rec.Code != tc.want || !strings.Contains(rec.Body.String(), tc.says) {
			t.Errorf("GET %s = %d %q, want %d saying %q", path, rec.Code, rec.Body, tc.want, tc.says)
		}
	}
}

// A destination that cannot take backups right now is said so, and the switch
// is not proposed on; creating the service is never blocked by it.
func TestBackupProposal_SaysWhenTheDestinationRefuses(t *testing.T) {
	f := newBackupFixture(t, localDisk)
	f.mem.Unreachable(true)
	rec := f.as(false, http.MethodGet, "/backups/proposal?recipe=postgres", "")
	var p struct {
		Enabled bool   `json:"enabled"`
		Usable  bool   `json:"usable"`
		Problem string `json:"problem"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil || rec.Code != http.StatusOK || p.Enabled || p.Usable || p.Problem == "" {
		t.Fatalf("proposal = %d %s", rec.Code, rec.Body)
	}
}

func TestServiceDelete_DropsPolicyKeepsBackups(t *testing.T) {
	f := lifecycleFixture(t)
	f.backUpDirect(t, "db")
	if rec := f.as(true, http.MethodPut, "/backups/service/db/policy", nightlyBody("this-disk")); rec.Code != http.StatusOK {
		t.Fatalf("PUT policy = %d %s", rec.Code, rec.Body)
	}
	before := f.as(false, http.MethodGet, "/backups/service/db", "").Body.String()

	if rec := f.as(true, http.MethodDelete, "/services/db", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE = %d %s", rec.Code, rec.Body)
	}
	if _, ok := f.policies(t)["service/db"]; ok {
		t.Error("the deleted service is still scheduled")
	}
	if after := f.as(false, http.MethodGet, "/backups/service/db", "").Body.String(); after != before {
		t.Errorf("its backups changed:\n%s\n%s", before, after)
	}
	var ov struct {
		Subjects []struct {
			Name    string `json:"name"`
			Deleted bool   `json:"deleted"`
		} `json:"subjects"`
	}
	if err := json.Unmarshal(f.as(false, http.MethodGet, "/backups", "").Body.Bytes(), &ov); err != nil {
		t.Fatal(err)
	}
	for _, s := range ov.Subjects {
		if s.Name == "db" && s.Deleted {
			return
		}
	}
	t.Fatalf("db is not listed as deleted: %+v", ov.Subjects)
}

// The delete is done; a hook that cannot finish is the log's business.
func TestServiceDelete_AHookFailureNeverFailsTheDelete(t *testing.T) {
	f := lifecycleFixture(t)
	if err := os.WriteFile(filepath.Join(f.dir, "backups.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if rec := f.as(true, http.MethodDelete, "/services/db", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE = %d %s", rec.Code, rec.Body)
	}
	if f.exists("db") {
		t.Error("the service survived its delete")
	}
	rec := f.as(true, http.MethodDelete, "/services/db2", `{"delete_backups":true,"confirm":"db2"}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "problem") {
		t.Fatalf("DELETE with the tick over an unreadable store = %d %s", rec.Code, rec.Body)
	}
	if f.exists("db2") {
		t.Error("the service survived its delete")
	}
}

type deleted struct {
	Deleted int    `json:"deleted_backups"`
	Problem string `json:"backups_problem"`
}

func TestServiceDelete_TheTickDeletesItsBackupsAfterTheDelete(t *testing.T) {
	f := lifecycleFixture(t)
	f.backUpDirect(t, "db")
	f.backUpDirect(t, "db2")
	if rec := f.as(true, http.MethodPut, "/backups/service/db/policy", nightlyBody("this-disk")); rec.Code != http.StatusOK {
		t.Fatalf("PUT policy = %d %s", rec.Code, rec.Body)
	}

	// Backups with no service behind them: the service delete fails first, and the backups stay.
	f.backUpDirect(t, "gone")
	if rec := f.as(true, http.MethodDelete, "/services/gone", `{"delete_backups":true,"confirm":"gone"}`); rec.Code != http.StatusNotFound {
		t.Fatalf("DELETE of an unknown service = %d %s", rec.Code, rec.Body)
	}
	var kept backup.BackupList
	if err := json.Unmarshal(f.as(false, http.MethodGet, "/backups/service/gone", "").Body.Bytes(), &kept); err != nil || len(kept.Backups) != 1 {
		t.Fatalf("a delete that failed took backups with it: %+v (%v)", kept.Backups, err)
	}

	rec := f.as(true, http.MethodDelete, "/services/db", `{"delete_backups":true,"confirm":"db"}`)
	var d deleted
	if err := json.Unmarshal(rec.Body.Bytes(), &d); err != nil || rec.Code != http.StatusOK || d.Deleted != 1 || d.Problem != "" {
		t.Fatalf("DELETE = %d %s", rec.Code, rec.Body)
	}
	if f.exists("db") {
		t.Error("the service survived its delete")
	}
	if _, ok := f.policies(t)["service/db"]; ok {
		t.Error("the schedule survived")
	}
	var l backup.BackupList
	if err := json.Unmarshal(f.as(false, http.MethodGet, "/backups/service/db", "").Body.Bytes(), &l); err != nil || len(l.Backups) != 0 {
		t.Fatalf("db still has %+v (%v)", l.Backups, err)
	}
	if err := json.Unmarshal(f.as(false, http.MethodGet, "/backups/service/db2", "").Body.Bytes(), &l); err != nil || len(l.Backups) != 1 {
		t.Fatalf("db2's backups = %+v (%v)", l.Backups, err)
	}
	// A subject with nothing left is not listed at all.
	if strings.Contains(f.as(false, http.MethodGet, "/backups", "").Body.String(), `"name":"db"`) {
		t.Error("a deleted subject with no backups is still listed")
	}
	// The feed says that history was deleted, once, without naming it in the text.
	evs, _ := f.events.Since(0, 100)
	var said []events.Event
	for _, e := range evs {
		if e.Kind == events.KindBackupDeleted {
			said = append(said, e)
		}
	}
	if len(said) != 1 || said[0].VM != "db" || said[0].Detail != "1 backup" || said[0].Level != events.LevelInfo || strings.Contains(said[0].Message, "db") {
		t.Fatalf("the feed said %+v about the deleted backups", said)
	}
}

func TestServiceDelete_TheTickNeedsASessionAndTheName(t *testing.T) {
	f := lifecycleFixture(t)
	f.backUpDirect(t, "db")
	for name, tc := range map[string]struct {
		session bool
		body    string
		want    int
		says    string
	}{
		"a token":          {false, `{"delete_backups":true,"confirm":"db"}`, http.StatusForbidden, "browser session"},
		"no name":          {true, `{"delete_backups":true}`, http.StatusBadRequest, "type the service's name"},
		"another name":     {true, `{"delete_backups":true,"confirm":"db2"}`, http.StatusBadRequest, "type the service's name"},
		"a stranger field": {true, `{"delete_backup":true,"confirm":"db"}`, http.StatusBadRequest, "delete_backups"},
		"bad body":         {true, `{`, http.StatusBadRequest, "invalid request"},
	} {
		t.Run(name, func(t *testing.T) {
			rec := f.as(tc.session, http.MethodDelete, "/services/db", tc.body)
			if rec.Code != tc.want || !strings.Contains(rec.Body.String(), tc.says) {
				t.Fatalf("DELETE = %d %q, want %d saying %q", rec.Code, rec.Body, tc.want, tc.says)
			}
			if !f.exists("db") {
				t.Fatal("a refused request deleted the service")
			}
			var l backup.BackupList
			if err := json.Unmarshal(f.as(false, http.MethodGet, "/backups/service/db", "").Body.Bytes(), &l); err != nil || len(l.Backups) != 1 {
				t.Fatalf("a refused request changed the backups: %+v (%v)", l.Backups, err)
			}
		})
	}
	// Without the tick a token deletes a service as it always could, and the backups stay.
	if rec := f.as(false, http.MethodDelete, "/services/db", `{"delete_backups":false}`); rec.Code != http.StatusNoContent {
		t.Fatalf("token DELETE = %d %s", rec.Code, rec.Body)
	}
	var l backup.BackupList
	if err := json.Unmarshal(f.as(false, http.MethodGet, "/backups/service/db", "").Body.Bytes(), &l); err != nil || len(l.Backups) != 1 {
		t.Fatalf("backups = %+v (%v)", l.Backups, err)
	}
}

func TestServiceDelete_AnUnreachableDestinationSaysSoAndKeepsTheBackups(t *testing.T) {
	f := lifecycleFixture(t)
	f.backUpDirect(t, "db")
	f.mem.Unreachable(true)
	rec := f.as(true, http.MethodDelete, "/services/db", `{"delete_backups":true,"confirm":"db"}`)
	var d deleted
	if err := json.Unmarshal(rec.Body.Bytes(), &d); err != nil || rec.Code != http.StatusOK || d.Deleted != 0 ||
		!strings.Contains(d.Problem, "this-disk") || !strings.Contains(d.Problem, "kept") {
		t.Fatalf("DELETE = %d %s", rec.Code, rec.Body)
	}
	if f.exists("db") {
		t.Error("the service survived its delete")
	}
	f.mem.Unreachable(false)
	var l backup.BackupList
	if err := json.Unmarshal(f.as(false, http.MethodGet, "/backups/service/db", "").Body.Bytes(), &l); err != nil || len(l.Backups) != 1 {
		t.Fatalf("backups = %+v (%v)", l.Backups, err)
	}
}

func plantVMPolicy(t *testing.T, f backupFixture, name string) {
	t.Helper()
	err := f.store.Update(func(st *backup.State) error {
		st.Policies = map[string]backup.Policy{"vm/" + name: {Enabled: true, When: backup.When{Every: "day", At: "04:00"},
			Destination: "this-disk", Keep: backup.Rules{Daily: 7}}}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestVMDelete_DropsItsPolicyOnlyOnceTheVMIsGone(t *testing.T) {
	// A VM that cannot be deleted keeps its schedule.
	f := newBackupFixture(t, localDisk) // its hypervisor cannot connect
	plantVMPolicy(t, f, "ghost")
	if rec := f.as(true, http.MethodDelete, "/vms/ghost", ""); rec.Code < 500 {
		t.Fatalf("DELETE on a host that cannot reach libvirt = %d", rec.Code)
	}
	if _, ok := f.policies(t)["vm/ghost"]; !ok {
		t.Fatal("a delete that failed took the schedule with it")
	}

	g := lifecycleFixture(t)
	plantVMPolicy(t, g, "ghost")
	if rec := g.as(true, http.MethodDelete, "/vms/ghost", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE = %d %s", rec.Code, rec.Body)
	}
	if got := g.policies(t); len(got) != 0 {
		t.Fatalf("the deleted VM is still scheduled: %+v", got)
	}
}

func TestBackupOverview_CountsWhatDeletedBackupsHoldPerDestination(t *testing.T) {
	f := lifecycleFixture(t)
	f.backUpDirect(t, "db")
	f.backUpDirect(t, "db2") // still a service, so its backups are not "of deleted things"
	type held struct {
		Bytes int64 `json:"bytes"`
	}
	type overview struct {
		Subjects []struct {
			Name string          `json:"name"`
			Held map[string]held `json:"held"`
		} `json:"subjects"`
		DeletedUse []struct {
			Destination string `json:"destination"`
			Subjects    int    `json:"subjects"`
			Backups     int    `json:"backups"`
			Bytes       int64  `json:"bytes"`
			OldestUnix  int64  `json:"oldest_unix"`
			Nag         bool   `json:"nag"`
		} `json:"deleted_use"`
	}
	read := func() overview {
		t.Helper()
		var o overview
		if err := json.Unmarshal(f.as(false, http.MethodGet, "/backups", "").Body.Bytes(), &o); err != nil {
			t.Fatal(err)
		}
		return o
	}
	o := read()
	var bytes int64
	for _, s := range o.Subjects {
		if s.Name == "db" {
			bytes = s.Held["this-disk"].Bytes
		}
	}
	if bytes == 0 || len(o.DeletedUse) != 0 {
		t.Fatalf("before any delete: db holds %d bytes, deleted use = %+v", bytes, o.DeletedUse)
	}

	if rec := f.as(true, http.MethodDelete, "/services/db", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE = %d %s", rec.Code, rec.Body)
	}
	// The destination's size decides whether it is a nag: more than 80% full
	// and more than 10% of it held by what was deleted.
	// Unknown size comes first: a destination that has told its size cannot unsay it.
	for _, tc := range []struct {
		name                      string
		usedPercent, sharePercent int64
		known, want               bool
	}{
		{"size unknown", 0, 0, false, false},
		{"crowded", 90, 20, true, true},
		{"full but mostly live", 90, 5, true, false},
		{"crowded but roomy", 70, 20, true, false},
	} {
		name := tc.name
		if tc.known {
			total := bytes * 100 / tc.sharePercent
			f.mem.SetSpace(total*(100-tc.usedPercent)/100, total)
		}
		o = read()
		if len(o.DeletedUse) != 1 {
			t.Fatalf("%s: deleted use = %+v", name, o.DeletedUse)
		}
		u := o.DeletedUse[0]
		if u.Destination != "this-disk" || u.Subjects != 1 || u.Backups != 1 || u.Bytes != bytes || u.OldestUnix == 0 || u.Nag != tc.want {
			t.Errorf("%s: %+v, want %d bytes in one backup of one subject and nag=%v", name, u, bytes, tc.want)
		}
	}
}

func TestServiceBackupLifecycle_SecretsCanary(t *testing.T) {
	c := backuptest.New(t)
	prev := log.Writer()
	log.SetOutput(c.Writer("log"))
	t.Cleanup(func() { log.SetOutput(prev) })

	f := lifecycleFixture(t)
	f.backUpDirect(t, "db")
	st, err := f.store.Load()
	if err != nil || len(st.Keys) == 0 {
		t.Fatalf("no key to plant (%v)", err)
	}
	for name, k := range st.Keys {
		c.Watch("backups.json key "+name, []byte(k))
	}
	sent := c.Plant("secret sent in a request")
	grab := func(label string, session bool, method, path, body string) {
		t.Helper()
		rec := f.as(session, method, path, body)
		c.Capture(label, rec.Body.Bytes())
		c.CaptureString(label+" headers", rec.Header().Get("Location")+rec.Header().Get("Set-Cookie"))
	}

	grab("proposal", false, http.MethodGet, "/backups/proposal?recipe=postgres", "")
	grab("proposal of a secret", false, http.MethodGet, "/backups/proposal?recipe="+sent, "")
	grab("create to a secret destination", true, http.MethodPost, "/services", `{"name":"x","recipe":"postgres","size":"small","backup":`+nightlyBody(sent)+`}`)
	grab("create with a secret schedule", true, http.MethodPost, "/services",
		`{"name":"x","recipe":"postgres","size":"small","backup":{"enabled":true,"destination":"this-disk","when":{"every":"`+sent+`","at":"04:00"},"keep":{"daily":1}}}`)
	grab("token create", false, http.MethodPost, "/services", `{"name":"x","recipe":"postgres","size":"small","backup":`+nightlyBody("this-disk")+`}`)
	grab("delete with a secret as the name", true, http.MethodDelete, "/services/db", `{"delete_backups":true,"confirm":"`+sent+`"}`)
	grab("delete with a secret field", true, http.MethodDelete, "/services/db", `{"`+sent+`":true}`)
	grab("token delete with the tick", false, http.MethodDelete, "/services/db", `{"delete_backups":true,"confirm":"db"}`)
	f.mem.Unreachable(true)
	grab("delete with the destination down", true, http.MethodDelete, "/services/db", `{"delete_backups":true,"confirm":"db"}`)
	f.mem.Unreachable(false)
	grab("overview", false, http.MethodGet, "/backups", "")

	evs, _ := f.events.Since(0, 100)
	b, _ := json.Marshal(evs) //nolint:errcheck // plain structs marshal
	c.Capture("events", b)
	c.Check()
}

// A service made later under the same name is a different machine: it must
// not inherit the last restore to undo or the last good backup of the old one,
// though the old one's backups stay listed.
func TestServiceDelete_ForgetsWhatANewServiceOfTheSameNameMustNotInherit(t *testing.T) {
	f := lifecycleFixture(t)
	f.backUpDirect(t, "db")
	first := f.list(t, "db").Backups[0].ID
	id, err := f.runner.Submit(backup.Request{Kind: "service", Subject: "db", Trigger: backup.TriggerManual, RestoreID: first,
		Mode: backup.ModeReplace, Dest: f.mem, DestName: backup.ThisDisk})
	if err != nil {
		t.Fatal(err)
	}
	if j := f.finished(t, id); j.State != backup.JobSucceeded {
		t.Fatalf("restore = %+v", j)
	}
	if f.list(t, "db").Undo == nil {
		t.Fatal("the restore left nothing to undo, so this test proves nothing")
	}
	kept := len(f.list(t, "db").Backups)

	if rec := f.as(true, http.MethodDelete, "/services/db", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE = %d %s", rec.Code, rec.Body)
	}
	l := f.list(t, "db")
	if l.Undo != nil || len(l.Backups) != kept {
		t.Fatalf("after the delete: undo %+v, %d backups, want none and %d", l.Undo, len(l.Backups), kept)
	}
	var ov struct {
		Subjects []struct {
			Name       string `json:"name"`
			LastOKUnix int64  `json:"last_ok_unix"`
			LastOKID   string `json:"last_ok_id"`
		} `json:"subjects"`
	}
	if err := json.Unmarshal(f.as(false, http.MethodGet, "/backups", "").Body.Bytes(), &ov); err != nil {
		t.Fatal(err)
	}
	for _, s := range ov.Subjects {
		if s.Name == "db" && (s.LastOKUnix != 0 || s.LastOKID != "") {
			t.Fatalf("the deleted service still has a last good backup: %+v", s)
		}
	}
}
