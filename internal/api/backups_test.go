package api_test

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
	_ "time/tzdata" // the zone cases must run on a host with no zoneinfo, not skip

	"github.com/nanocloud-io/nanocloud/internal/api"
	"github.com/nanocloud-io/nanocloud/internal/auth"
	"github.com/nanocloud-io/nanocloud/internal/backup"
	"github.com/nanocloud-io/nanocloud/internal/backup/backuptest"
	"github.com/nanocloud-io/nanocloud/internal/config"
	"github.com/nanocloud-io/nanocloud/internal/events"
	"github.com/nanocloud-io/nanocloud/internal/hypervisor"
	"github.com/nanocloud-io/nanocloud/internal/services"
	"github.com/nanocloud-io/nanocloud/internal/settings"
	"github.com/nanocloud-io/nanocloud/internal/template"
)

type backupFixture struct {
	srv     http.Handler
	store   *backup.Store
	mem     *backup.MemDestination
	runner  *backup.Runner
	dumper  *fakeDumper
	rs      *fakeRestorer
	rp      *fakeReplacer
	dir     string
	pool    string
	session string
	bearer  string
	events  *events.Ring
	// authFile is where the login and the tokens are kept, hashed.
	authFile string
}

func localDisk(dir string) backup.Evidence {
	dev, _ := backup.FolderDev(dir) //nolint:errcheck // a zero Dev only makes the placement level 1
	return backup.Evidence{Dev: dev, FS: "ext4", Media: backup.MediaFixed}
}

func sharedDisk(dir string) backup.Evidence {
	e := localDisk(dir)
	e.FS = "nfs"
	return e
}

func newBackupFixture(t *testing.T, probe func(string) backup.Evidence) backupFixture {
	t.Helper()
	return newBackupFixtureAt(t, probe, nil)
}

// newBackupFixtureAt is newBackupFixture with the server's clock set.
func newBackupFixtureAt(t *testing.T, probe func(string) backup.Evidence, now func() time.Time) backupFixture {
	t.Helper()
	return newBackupFixtureWith(t, probe, now, nil)
}

// newBackupFixtureWith also gives the server a hypervisor, when vmm is not nil.
// The runner is running, over fakes that stand in for the guests, and the
// services manager holds a Postgres called "db" and an S3 called "files".
//
// wrap, when given, puts something in front of the desk the server uses, so a
// test can make the backup system fail where a real one would.
func newBackupFixtureWith(t *testing.T, probe func(string) backup.Evidence, now func() time.Time, vmm hypervisor.Backend, wrap ...func(*backup.Desk) api.Backups) backupFixture {
	t.Helper()
	dir, pool := t.TempDir(), t.TempDir()
	store, err := backup.Open(filepath.Join(dir, "backups.json"))
	if err != nil {
		t.Fatal(err)
	}
	mem := backup.NewMemDestination(backup.Placement{Level: 1})
	cat, err := backup.NewCatalog(backup.CatalogConfig{Store: store,
		ThisDisk: mem, ThisDiskPath: "/var/lib/nano-cloud/backups",
		Pools: func() []string { return []string{pool} }, Probe: probe, Reserve: func(int64) int64 { return 0 }})
	if err != nil {
		t.Fatal(err)
	}
	ring := events.New(64)
	dumper, rs, rp := newFakeDumper(), &fakeRestorer{}, &fakeReplacer{swaps: true}
	runner, err := backup.New(backup.Config{Store: store, StagingDir: filepath.Join(dir, "staging"), Dumper: dumper,
		Restorer: rs, Replacer: rp, Location: time.UTC,
		Events: func(e backup.Event) {
			ring.Append(events.Event{Level: e.Level, Kind: e.Kind, VM: e.Subject, Message: e.Message, Detail: e.Detail})
		}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { runner.Run(ctx); close(done) }()
	t.Cleanup(func() { dumper.release(); cancel(); <-done })
	desk, err := backup.NewDesk(backup.DeskConfig{Catalog: cat, Runner: runner})
	if err != nil {
		t.Fatal(err)
	}

	svcStore := services.NewStore(filepath.Join(dir, "services.json"))
	for _, inst := range []services.Instance{
		{Name: "db", Recipe: "postgres", State: services.StateReady},
		{Name: "db2", Recipe: "mysql", State: services.StateReady},
		{Name: "db3", Recipe: "postgres", State: services.StateInstalling},
		{Name: "files", Recipe: "s3", State: services.StateReady},
	} {
		inst.Size, inst.VMs = "small", []string{inst.Name + "-1"}
		if err = svcStore.Create(inst); err != nil {
			t.Fatal(err)
		}
	}
	mgr, err := services.New(svcStore, ring, filepath.Join(dir, "service_ed25519"))
	if err != nil {
		t.Fatal(err)
	}

	// The services manager reads VMs through this API, so one is needed even
	// when it cannot connect.
	if vmm == nil {
		vmm = disconnectedManager()
	}
	authFile := filepath.Join(t.TempDir(), "auth.json")
	authStore := auth.New(authFile)
	if err = authStore.SetPassword(testPassword); err != nil {
		t.Fatal(err)
	}
	prefs, err := settings.Open(filepath.Join(dir, "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	var backups api.Backups = desk
	if len(wrap) > 0 {
		backups = wrap[0](desk)
	}
	srv := api.New(api.Deps{WebFS: minimalWebFS(), Cfg: &config.Config{}, Auth: authStore, Backups: backups, Events: ring, Now: now,
		Services: mgr, VMManager: vmm, Settings: prefs, Templates: template.New(filepath.Join(t.TempDir(), "templates.json"))})
	token, _, err := authStore.CreateToken("ci")
	if err != nil {
		t.Fatal(err)
	}
	return backupFixture{srv: srv, store: store, mem: mem, runner: runner, dumper: dumper, rs: rs, rp: rp, dir: dir, pool: pool,
		session: login(t, srv), bearer: "Authorization: Bearer " + token, events: ring, authFile: authFile}
}

func (f backupFixture) as(session bool, method, path, body string) *httptest.ResponseRecorder {
	h := f.bearer
	if session {
		h = f.session
	}
	return do(f.srv, method, path, body, h)
}

func folderBody(name, path string) string {
	b, _ := json.Marshal(map[string]string{"name": name, "type": "folder", "path": path}) //nolint:errcheck // strings always marshal
	return string(b)
}

type destRoute struct {
	method, path, body string
	session            bool
}

var destRoutes = []destRoute{
	{http.MethodGet, "/backups/destinations", "", false},
	{http.MethodPost, "/backups/destinations", `{"name":"x","type":"folder","path":"/nonexistent/x"}`, true},
	{http.MethodPatch, "/backups/destinations/x", `{"path":"/nonexistent/y"}`, true},
	{http.MethodDelete, "/backups/destinations/x", "", true},
	{http.MethodPost, "/backups/destinations/test", `{"name":"x"}`, true},
	{http.MethodGet, "/backups/policies", "", false},
	{http.MethodPost, "/backups/policy-preview", `{"when":{"every":"day","at":"04:00"}}`, false},
	{http.MethodPut, "/backups/service/x/policy", nightlyBody("this-disk"), true},
	{http.MethodDelete, "/backups/service/x/policy", "", true},
	{http.MethodPost, "/backups/service/x/policy/pause", "", true},
	{http.MethodPut, "/backups/vm/x/policy", nightlyBody("this-disk"), true},
	{http.MethodDelete, "/backups/vm/x/policy", "", true},
	{http.MethodPost, "/backups/vm/x/policy/pause", "", true},
	// A token may do what can be undone, and look at everything.
	{http.MethodGet, "/backups", "", false},
	{http.MethodGet, "/backups/proposal?recipe=postgres", "", false},
	{http.MethodGet, "/backups/jobs", "", false},
	{http.MethodDelete, "/backups/jobs/j-00000000", "", false},
	{http.MethodGet, "/backups/service/x", "", false},
	{http.MethodGet, "/backups/vm/x", "", false},
	{http.MethodPost, "/backups/service/x", "", false},
	{http.MethodPost, "/backups/vm/x", "", false},
	{http.MethodPost, "/backups/service/x/" + someID + "/verify", "", false},
	{http.MethodPost, "/backups/vm/x/" + someID + "/verify", "", false},
	// A restore that replaces backs up what it replaces first and can be
	// undone, so a token may; dropping the copy it made is a delete, so it may not.
	{http.MethodPost, "/backups/service/x/" + someID + "/restore", `{"mode":"replace"}`, false},
	{http.MethodPost, "/backups/service/x/" + someID + "/restore", `{"mode":"copy"}`, false},
	{http.MethodPost, "/backups/vm/x/" + someID + "/restore", `{"mode":"replace"}`, false},
	{http.MethodPost, "/backups/service/x/undo-restore", "", false},
	{http.MethodPost, "/backups/vm/x/undo-restore", "", false},
	{http.MethodDelete, "/backups/service/x/copies/app_restored_1202_ab12cd34ef56", "", true},
}

const someID = "20261202T040000Z-ab12"

var (
	idSegment  = regexp.MustCompile(`/\d{8}T\d{6}Z-[0-9a-f]{4}/`)
	jobSegment = regexp.MustCompile(`/j-[0-9a-f]{8}$`)
	dbSegment  = regexp.MustCompile(`/copies/[^/]+$`)
)

// pattern is the mux pattern a row's path is registered under.
func (rt destRoute) pattern() string {
	path, _, _ := strings.Cut(rt.path, "?")
	p := strings.Replace(path, "/x", "/{name}", 1)
	p = idSegment.ReplaceAllString(p, "/{id}/")
	p = jobSegment.ReplaceAllString(p, "/{id}")
	p = dbSegment.ReplaceAllString(p, "/copies/{db}")
	return rt.method + " " + p
}

func TestBackupRoutes_NeedLogin(t *testing.T) {
	f := newBackupFixture(t, localDisk)
	for _, rt := range destRoutes {
		if rec := do(f.srv, rt.method, rt.path, rt.body); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s %s without a login = %d", rt.method, rt.path, rec.Code)
		}
		if rec := do(f.srv, rt.method, rt.path, rt.body, "Authorization: Bearer nc_nope"); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s %s with a bad token = %d", rt.method, rt.path, rec.Code)
		}
	}
}

// Every backup route is classified here, and the test reads backups.go so a
// route added without a row fails instead of defaulting to "a token may".
func TestBackupRoutes_SessionOnly(t *testing.T) {
	f := newBackupFixture(t, localDisk)
	src, err := os.ReadFile("backups.go")
	if err != nil {
		t.Fatal(err)
	}
	listed := map[string]bool{}
	for _, rt := range destRoutes {
		listed[rt.pattern()] = true
	}
	for _, m := range regexp.MustCompile(`HandleFunc\("([A-Z]+ /backups[^"]*)"`).FindAllStringSubmatch(string(src), -1) {
		if !listed[m[1]] {
			t.Errorf("route %q is registered but has no auth class in this test", m[1])
		}
	}
	for _, rt := range destRoutes {
		tok := f.as(false, rt.method, rt.path, rt.body)
		if rt.session && tok.Code != http.StatusForbidden {
			t.Errorf("token %s %s = %d, want 403", rt.method, rt.path, tok.Code)
		}
		if !rt.session && tok.Code == http.StatusForbidden {
			t.Errorf("token %s %s = 403, but a token may read", rt.method, rt.path)
		}
		if ses := f.as(true, rt.method, rt.path, rt.body); ses.Code == http.StatusForbidden || ses.Code == http.StatusUnauthorized {
			t.Errorf("session %s %s = %d", rt.method, rt.path, ses.Code)
		}
	}
	if rec := f.as(false, http.MethodGet, "/backups/destinations", ""); rec.Code != http.StatusOK {
		t.Errorf("token listing = %d", rec.Code)
	}
	// Two requests are not routes of their own but carry a session-only choice.
	for name, tc := range map[string]struct{ method, path, body string }{
		"a schedule chosen at create":    {http.MethodPost, "/services", `{"name":"x","recipe":"postgres","size":"small","backup":` + nightlyBody("this-disk") + `}`},
		"backups deleted with a service": {http.MethodDelete, "/services/db", `{"delete_backups":true,"confirm":"db"}`},
	} {
		if rec := f.as(false, tc.method, tc.path, tc.body); rec.Code != http.StatusForbidden {
			t.Errorf("token with %s = %d, want 403", name, rec.Code)
		}
	}
}

// A rejected token must change nothing.
func TestBackupRoutes_ATokenChangesNothing(t *testing.T) {
	f := newBackupFixture(t, localDisk)
	if rec := f.as(false, http.MethodPost, "/backups/destinations", folderBody("mine", t.TempDir())); rec.Code != http.StatusForbidden {
		t.Fatalf("token add = %d", rec.Code)
	}
	if st, _ := f.store.Load(); len(st.Destinations) != 0 { //nolint:errcheck // the assertion fails on a bad load
		t.Fatalf("a token saved %+v", st.Destinations)
	}
}

type destList struct {
	Destinations []backup.DestinationView `json:"destinations"`
}

func TestDestinations_AddListTestEditRemove(t *testing.T) {
	f := newBackupFixture(t, localDisk)
	dir, other := t.TempDir(), t.TempDir()

	rec := f.as(true, http.MethodPost, "/backups/destinations", folderBody("nas", dir))
	if rec.Code != http.StatusCreated {
		t.Fatalf("add = %d %s", rec.Code, rec.Body)
	}
	var v backup.DestinationView
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil || v.Name != "nas" || v.Path != dir || v.LevelWord != "Same disk only" || !v.SpaceKnown {
		t.Fatalf("added view = %+v (%v)", v, err)
	}

	var l destList
	rec = f.as(false, http.MethodGet, "/backups/destinations", "")
	if err := json.Unmarshal(rec.Body.Bytes(), &l); err != nil || len(l.Destinations) != 2 || l.Destinations[0].Name != "this-disk" || l.Destinations[1].Name != "nas" {
		t.Fatalf("list = %s (%v)", rec.Body, err)
	}

	rec = f.as(true, http.MethodPost, "/backups/destinations/test", `{"name":"nas"}`)
	var res backup.TestResult
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil || rec.Code != http.StatusOK || !res.OK {
		t.Fatalf("test = %d %s", rec.Code, rec.Body)
	}
	rec = f.as(false, http.MethodGet, "/backups/destinations", "")
	if err := json.Unmarshal(rec.Body.Bytes(), &l); err != nil || l.Destinations[1].LastTest == nil || !l.Destinations[1].LastTest.OK {
		t.Fatalf("the list lost the last test: %s", rec.Body)
	}

	// A folder that is not saved can be tried, and stays unsaved.
	rec = f.as(true, http.MethodPost, "/backups/destinations/test", `{"path":"`+other+`"}`)
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil || !res.OK {
		t.Fatalf("draft test = %d %s", rec.Code, rec.Body)
	}
	if st, _ := f.store.Load(); len(st.Destinations) != 1 { //nolint:errcheck // the assertion fails on a bad load
		t.Fatalf("a draft test saved: %+v", st.Destinations)
	}

	if rec = f.as(true, http.MethodPatch, "/backups/destinations/nas", `{"path":"`+filepath.Join(other, "later")+`"}`); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), other) {
		t.Fatalf("edit = %d %s", rec.Code, rec.Body)
	}
	if rec = f.as(true, http.MethodDelete, "/backups/destinations/nas", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("remove = %d %s", rec.Code, rec.Body)
	}
	if rec = f.as(true, http.MethodDelete, "/backups/destinations/nas", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("second remove = %d", rec.Code)
	}
}

func TestDestinations_Refusals(t *testing.T) {
	f := newBackupFixture(t, localDisk)
	dir := t.TempDir()
	file := filepath.Join(t.TempDir(), "afile")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if rec := f.as(true, http.MethodPost, "/backups/destinations", folderBody("taken", dir)); rec.Code != http.StatusCreated {
		t.Fatal(rec.Body)
	}
	sub := filepath.Join(f.pool, "inside")
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		method, path, body string
		want               int
		text               string
	}{
		"relative path":    {http.MethodPost, "/backups/destinations", folderBody("a", "backups"), 400, "absolute"},
		"root":             {http.MethodPost, "/backups/destinations", folderBody("a", "/"), 400, "other than /"},
		"bad name":         {http.MethodPost, "/backups/destinations", folderBody("Bad Name", dir), 400, "lowercase"},
		"this disk's name": {http.MethodPost, "/backups/destinations", folderBody("this-disk", t.TempDir()), 409, ""},
		"unknown type":     {http.MethodPost, "/backups/destinations", `{"name":"a","type":"s3","path":"` + dir + `"}`, 400, "folder"},
		"duplicate name":   {http.MethodPost, "/backups/destinations", folderBody("taken", t.TempDir()), 409, ""},
		"duplicate folder": {http.MethodPost, "/backups/destinations", folderBody("again", dir), 409, "taken"},
		"inside a pool":    {http.MethodPost, "/backups/destinations", folderBody("a", sub), 422, "disk pool"},
		"unwritable":       {http.MethodPost, "/backups/destinations", folderBody("a", filepath.Join(file, "x")), 422, "cannot write"},
		"edit unknown":     {http.MethodPatch, "/backups/destinations/nope", `{"path":"` + t.TempDir() + `"}`, 404, ""},
		"edit this disk":   {http.MethodPatch, "/backups/destinations/this-disk", `{"path":"` + t.TempDir() + `"}`, 409, ""},
		"remove this disk": {http.MethodDelete, "/backups/destinations/this-disk", "", 409, ""},
		"test nothing":     {http.MethodPost, "/backups/destinations/test", `{}`, 400, ""},
		"test both":        {http.MethodPost, "/backups/destinations/test", `{"name":"taken","path":"` + dir + `"}`, 400, ""},
		"test unknown":     {http.MethodPost, "/backups/destinations/test", `{"name":"nope"}`, 404, ""},
		"not json":         {http.MethodPost, "/backups/destinations", `nope`, 400, ""},
	} {
		rec := f.as(true, tc.method, tc.path, tc.body)
		if rec.Code != tc.want || !strings.Contains(rec.Body.String(), tc.text) {
			t.Errorf("%s: %d %q, want %d containing %q", name, rec.Code, rec.Body.String(), tc.want, tc.text)
		}
	}
	// A path nobody can write to is a test result, not a server error.
	rec := f.as(true, http.MethodPost, "/backups/destinations/test", `{"path":"`+filepath.Join(file, "x")+`"}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ok":false`) {
		t.Errorf("draft test of an unwritable path = %d %s", rec.Code, rec.Body)
	}
}

// Until backups can be encrypted, a folder whose disk can leave the box is
// refused, in the words the design gives, and nothing about it is kept.
func TestDestinations_RefuseANonLocalFolder(t *testing.T) {
	f := newBackupFixture(t, sharedDisk)
	const sentence = "This disk can be carried away or is shared over the network, so its backups must be encrypted. Nano Cloud can't encrypt backups yet in this version.\n"
	rec := f.as(true, http.MethodPost, "/backups/destinations", folderBody("nas", t.TempDir()))
	if rec.Code != http.StatusUnprocessableEntity || rec.Body.String() != sentence {
		t.Fatalf("add = %d %q", rec.Code, rec.Body)
	}
	if st, _ := f.store.Load(); len(st.Destinations) != 0 { //nolint:errcheck // the assertion fails on a bad load
		t.Fatalf("saved %+v", st.Destinations)
	}
	rec = f.as(true, http.MethodPost, "/backups/destinations/test", `{"path":"`+t.TempDir()+`"}`)
	if !strings.Contains(rec.Body.String(), `"ok":false`) || !strings.Contains(rec.Body.String(), "must be encrypted") {
		t.Fatalf("draft test = %d %s", rec.Code, rec.Body)
	}
}

func TestDestinations_RemoveRefusedWhileAScheduleUsesIt(t *testing.T) {
	f := newBackupFixture(t, localDisk)
	dir := t.TempDir()
	if rec := f.as(true, http.MethodPost, "/backups/destinations", folderBody("nas", dir)); rec.Code != http.StatusCreated {
		t.Fatal(rec.Body)
	}
	if err := f.store.Update(func(st *backup.State) error {
		st.Policies = map[string]backup.Policy{"service/db": {Enabled: true, Destination: "nas"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	rec := f.as(true, http.MethodDelete, "/backups/destinations/nas", "")
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "Used by 1 schedules: db. Move them first.") {
		t.Fatalf("remove = %d %s", rec.Code, rec.Body)
	}
	rec = f.as(false, http.MethodGet, "/backups/destinations", "")
	var l destList
	if err := json.Unmarshal(rec.Body.Bytes(), &l); err != nil || len(l.Destinations) != 2 || strings.Join(l.Destinations[1].UsedBy, ",") != "db" {
		t.Fatalf("list = %s", rec.Body)
	}
}

func TestBackupRoutes_AnswerUnavailableWithoutBackups(t *testing.T) {
	srv, store := newAuthServer(t, testPassword)
	token, _, err := store.CreateToken("ci")
	if err != nil {
		t.Fatal(err)
	}
	if rec := do(srv, http.MethodGet, "/backups/destinations", "", "Authorization: Bearer "+token); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("GET = %d", rec.Code)
	}
	// Switched off is still behind the same classification.
	if rec := do(srv, http.MethodPost, "/backups/destinations", "{}", "Authorization: Bearer "+token); rec.Code != http.StatusForbidden {
		t.Fatalf("POST = %d", rec.Code)
	}
}

// The signing key is the one secret in backups.json. It, and a credential
// sent in a request, must appear on no response, no log line and no event.
func TestDestinations_SecretsAreWriteOnly(t *testing.T) {
	c := backuptest.New(t)
	prev := log.Writer()
	log.SetOutput(c.Writer("log"))
	t.Cleanup(func() { log.SetOutput(prev) })

	f := newBackupFixture(t, localDisk)
	if _, err := f.store.Sign([]byte("{}")); err != nil {
		t.Fatal(err)
	}
	st, err := f.store.Load()
	if err != nil || len(st.Keys) == 0 {
		t.Fatalf("no key to plant (%v)", err)
	}
	for name, k := range st.Keys {
		c.Watch("backups.json key "+name, []byte(k))
	}
	sent := c.Plant("secret sent in a request")

	capture := func(label string, rec *httptest.ResponseRecorder) {
		t.Helper()
		c.Capture(label, rec.Body.Bytes())
		c.CaptureString(label+" headers", rec.Header().Get("Location")+rec.Header().Get("Set-Cookie"))
	}
	dir := t.TempDir()
	// A credential has nowhere to go on a folder, so it is an error, and the
	// error does not repeat it.
	rec := f.as(true, http.MethodPost, "/backups/destinations", `{"name":"nas","type":"folder","path":"`+dir+`","secret_key":"`+sent+`"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("a credential was accepted: %d %s", rec.Code, rec.Body)
	}
	capture("add with secret", rec)
	capture("add", f.as(true, http.MethodPost, "/backups/destinations", folderBody("nas", dir)))
	capture("list", f.as(false, http.MethodGet, "/backups/destinations", ""))
	capture("test", f.as(true, http.MethodPost, "/backups/destinations/test", `{"name":"nas"}`))
	capture("draft test", f.as(true, http.MethodPost, "/backups/destinations/test", `{"path":"`+dir+`"}`))
	capture("edit", f.as(true, http.MethodPatch, "/backups/destinations/nas", `{"path":"`+dir+`","secret":"`+sent+`"}`))
	capture("remove", f.as(true, http.MethodDelete, "/backups/destinations/nas", ""))
	capture("token add", f.as(false, http.MethodPost, "/backups/destinations", folderBody("tok", dir)))

	// A store that cannot be read is a 500 whose text and log line must not
	// carry what the file holds.
	broken := `{"box_id":"b-111111","keys":{"s3":"` + sent + `"}}`
	if err = os.WriteFile(filepath.Join(f.dir, "backups.json"), []byte(broken), 0o600); err != nil {
		t.Fatal(err)
	}
	rec = f.as(false, http.MethodGet, "/backups/destinations", "")
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("an unreadable store answered %d", rec.Code)
	}
	capture("list of a broken store", rec)

	evs, _ := f.events.Since(0, 100)
	b, _ := json.Marshal(evs) //nolint:errcheck // plain structs marshal
	c.Capture("events", b)
	c.Check()
}

func nightlyBody(dest string) string {
	return `{"enabled":true,"when":{"every":"day","at":"04:00"},"destination":"` + dest + `","keep":{"daily":7,"weekly":4,"monthly":3},"paused":false}`
}

func mustZone(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Fatal(err)
	}
	return loc
}

type previewReply struct {
	Sentence         string `json:"sentence"`
	Timezone         string `json:"timezone"`
	UTCOffsetSeconds int    `json:"utc_offset_seconds"`
	Runs             []struct {
		At   string `json:"at"`
		Unix int64  `json:"unix"`
		Note string `json:"note"`
	} `json:"runs"`
}

// The expected instants are written out in UTC here, not derived with the
// scheduler's own function, so a preview that drifted from it cannot agree
// with itself. The clocks in Bucharest go forward on 2027-03-28.
func TestPolicyPreview_UsesSchedulerMath(t *testing.T) {
	buc := mustZone(t, "Europe/Bucharest")
	now := time.Date(2027, 3, 26, 10, 0, 0, 0, buc)
	f := newBackupFixtureAt(t, localDisk, func() time.Time { return now })
	utc := func(d, h, m int) int64 { return time.Date(2027, 3, d, h, m, 0, 0, time.UTC).Unix() }

	for name, tc := range map[string]struct {
		at   string
		want []int64
		note int // index of the run with a clock-change note
	}{
		// 04:00 exists every day, but the night of the 28th is 23 hours long.
		"04:00": {"04:00", []int64{utc(27, 2, 0), utc(28, 1, 0), utc(29, 1, 0), utc(30, 1, 0), utc(31, 1, 0)}, 1},
		// 03:30 does not exist on the 28th: it runs at the first instant after the gap.
		"03:30": {"03:30", []int64{utc(27, 1, 30), utc(28, 1, 0), utc(29, 0, 30), utc(30, 0, 30), utc(31, 0, 30)}, 1},
	} {
		rec := f.as(false, http.MethodPost, "/backups/policy-preview",
			`{"when":{"every":"day","at":"`+tc.at+`"},"keep":{"daily":7,"weekly":4,"monthly":3}}`)
		var got previewReply
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || rec.Code != http.StatusOK || len(got.Runs) != 5 {
			t.Fatalf("%s: %d %s", name, rec.Code, rec.Body)
		}
		for i, r := range got.Runs {
			if r.Unix != tc.want[i] {
				t.Errorf("%s: run %d = %s, want %s", name, i, time.Unix(r.Unix, 0).UTC(), time.Unix(tc.want[i], 0).UTC())
			}
			if hasNote := r.Note != ""; hasNote != (i == tc.note) {
				t.Errorf("%s: run %d note = %q", name, i, r.Note)
			}
		}
		if got.Runs[1].At != "2027-03-28T04:00:00+03:00" || !strings.Contains(got.Runs[1].Note, "clocks change that night") {
			t.Errorf("%s: the DST run reads %+v", name, got.Runs[1])
		}
		if got.Sentence != "Every night at "+tc.at+", keep 7 daily, 4 weekly, 3 monthly" || got.Timezone != "Europe/Bucharest" || got.UTCOffsetSeconds != 2*3600 {
			t.Errorf("%s: sentence/zone = %q %q %d", name, got.Sentence, got.Timezone, got.UTCOffsetSeconds)
		}
	}
	if st, _ := f.store.Load(); len(st.Policies) != 0 { //nolint:errcheck // the assertion fails on a bad load
		t.Fatalf("a preview saved %+v", st.Policies)
	}
}

func TestPolicyPreview_Refusals(t *testing.T) {
	f := newBackupFixture(t, localDisk)
	for name, tc := range map[string]struct{ body, text string }{
		"bad time":       {`{"when":{"every":"day","at":"4am"}}`, "HH:MM"},
		"bad every":      {`{"when":{"every":"hour","at":"04:00"}}`, "day"},
		"weekly, no day": {`{"when":{"every":"week","at":"04:00"}}`, "one day"},
		"keep nothing":   {`{"when":{"every":"day","at":"04:00"},"keep":{"daily":0,"weekly":0,"monthly":0}}`, "above zero"},
		"unknown field":  {`{"when":{"every":"day","at":"04:00"},"cron":"* * * * *"}`, "fields are"},
		"not json":       {`nope`, "fields are"},
	} {
		rec := f.as(false, http.MethodPost, "/backups/policy-preview", tc.body)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), tc.text) {
			t.Errorf("%s: %d %q, want 400 containing %q", name, rec.Code, rec.Body.String(), tc.text)
		}
	}
}

func TestSystem_ReportsTimezone(t *testing.T) {
	buc := mustZone(t, "Europe/Bucharest")
	for name, tc := range map[string]struct {
		now    time.Time
		offset int
	}{
		"winter": {time.Date(2027, 1, 10, 12, 0, 0, 0, buc), 2 * 3600},
		"summer": {time.Date(2027, 7, 10, 12, 0, 0, 0, buc), 3 * 3600},
	} {
		srv := api.New(api.Deps{WebFS: minimalWebFS(), Cfg: &config.Config{}, VMManager: disconnectedManager(),
			Now: func() time.Time { return tc.now }})
		rec := do(srv, http.MethodGet, "/system", "")
		var body struct {
			Timezone         string `json:"timezone"`
			UTCOffsetSeconds int    `json:"utc_offset_seconds"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || rec.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", name, rec.Code, rec.Body)
		}
		if body.Timezone != "Europe/Bucharest" || body.UTCOffsetSeconds != tc.offset {
			t.Errorf("%s: timezone = %q offset %d, want Europe/Bucharest %d", name, body.Timezone, body.UTCOffsetSeconds, tc.offset)
		}
	}
}

func TestPolicies_SetListPauseDelete(t *testing.T) {
	f := newBackupFixture(t, localDisk)

	rec := f.as(true, http.MethodPut, "/backups/service/db/policy", nightlyBody("this-disk"))
	if rec.Code != http.StatusOK {
		t.Fatalf("put = %d %s", rec.Code, rec.Body)
	}
	st, err := f.store.Load()
	want := backup.Policy{Enabled: true, When: backup.When{Every: "day", At: "04:00"}, Destination: "this-disk",
		Keep: backup.Rules{Daily: 7, Weekly: 4, Monthly: 3}}
	if got := st.Policies["service/db"]; err != nil || got.Keep != want.Keep || got.When.At != "04:00" || !got.Enabled || got.Destination != "this-disk" {
		t.Fatalf("stored %+v (%v)", st.Policies, err)
	}

	// The shape the UI reads, key for key.
	const shape = `{"policies":[{"subject":"service/db","enabled":true,"when":{"every":"day","at":"04:00"},"destination":"this-disk","keep":{"daily":7,"weekly":4,"monthly":3},"paused":false,"sentence":"Every night at 04:00, keep 7 daily, 4 weekly, 3 monthly"}]}` + "\n"
	if rec = f.as(false, http.MethodGet, "/backups/policies", ""); rec.Code != http.StatusOK || rec.Body.String() != shape {
		t.Fatalf("list = %d %q", rec.Code, rec.Body)
	}

	// Saving again replaces it, and weekly names its day.
	weekly := `{"enabled":true,"when":{"every":"week","at":"02:30","days":["sun"]},"destination":"this-disk","keep":{"daily":0,"weekly":4,"monthly":0},"paused":false}`
	if rec = f.as(true, http.MethodPut, "/backups/service/db/policy", weekly); rec.Code != http.StatusOK ||
		!strings.Contains(rec.Body.String(), "Every Sunday at 02:30, keep 4 weekly") {
		t.Fatalf("replace = %d %s", rec.Code, rec.Body)
	}

	for _, paused := range []bool{true, false} {
		body := map[bool]string{true: "", false: `{"paused":false}`}[paused]
		rec = f.as(true, http.MethodPost, "/backups/service/db/policy/pause", body)
		if st, _ = f.store.Load(); rec.Code != http.StatusOK || st.Policies["service/db"].Paused != paused {
			t.Fatalf("pause=%v: %d %s", paused, rec.Code, rec.Body)
		}
	}
	if st.Policies["service/db"].When.At != "02:30" {
		t.Fatalf("pausing changed the schedule: %+v", st.Policies["service/db"])
	}

	if rec = f.as(true, http.MethodDelete, "/backups/service/db/policy", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("delete = %d %s", rec.Code, rec.Body)
	}
	if rec = f.as(true, http.MethodDelete, "/backups/service/db/policy", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("second delete = %d", rec.Code)
	}
	if rec = f.as(true, http.MethodPost, "/backups/service/db/policy/pause", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("pause of nothing = %d", rec.Code)
	}
}

func TestPolicies_Refusals(t *testing.T) {
	f := newBackupFixture(t, localDisk)
	with := func(old, new string) string { return strings.Replace(nightlyBody("this-disk"), old, new, 1) }

	for name, tc := range map[string]struct {
		kind, subject, body string
		want                int
		text                string
	}{
		"bad time":         {"service", "db", with(`"04:00"`, `"4am"`), 400, "HH:MM"},
		"keep nothing":     {"service", "db", with(`{"daily":7,"weekly":4,"monthly":3}`, `{"daily":0,"weekly":0,"monthly":0}`), 400, "above zero"},
		"keep below zero":  {"service", "db", with(`"daily":7`, `"daily":-1`), 400, "negative"},
		"no keep at all":   {"service", "db", `{"enabled":true,"when":{"every":"day","at":"04:00"},"destination":"this-disk"}`, 400, "above zero"},
		"unknown field":    {"service", "db", with(`"paused":false`, `"paused":false,"secret_key":"x"`), 400, "fields are"},
		"not json":         {"service", "db", `nope`, 400, "fields are"},
		"bad subject name": {"service", "Bad_Name", nightlyBody("this-disk"), 400, "name"},
		"unknown dest":     {"service", "db", nightlyBody("nowhere"), 422, "no destination with that name"},
		"a vm":             {"vm", "web", nightlyBody("this-disk"), 422, "VM backups"},
	} {
		rec := f.as(true, http.MethodPut, "/backups/"+tc.kind+"/"+tc.subject+"/policy", tc.body)
		if rec.Code != tc.want || !strings.Contains(rec.Body.String(), tc.text) {
			t.Errorf("%s: %d %q, want %d containing %q", name, rec.Code, rec.Body.String(), tc.want, tc.text)
		}
	}
	if st, _ := f.store.Load(); len(st.Policies) != 0 { //nolint:errcheck // the assertion fails on a bad load
		t.Fatalf("a refused policy was stored: %+v", st.Policies)
	}
}

// A destination that was fine when chosen can stop being usable: the folder
// is on a disk that can now leave the box. A schedule must not be saved
// pointing at it.
func TestPolicies_RefuseADestinationThatIsNoLongerUsable(t *testing.T) {
	shared := false
	f := newBackupFixture(t, func(dir string) backup.Evidence {
		if shared {
			return sharedDisk(dir)
		}
		return localDisk(dir)
	})
	if rec := f.as(true, http.MethodPost, "/backups/destinations", folderBody("nas", t.TempDir())); rec.Code != http.StatusCreated {
		t.Fatal(rec.Body)
	}
	shared = true
	rec := f.as(true, http.MethodPut, "/backups/service/db/policy", nightlyBody("nas"))
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "must be encrypted") {
		t.Fatalf("put = %d %s", rec.Code, rec.Body)
	}
	if st, _ := f.store.Load(); len(st.Policies) != 0 { //nolint:errcheck // the assertion fails on a bad load
		t.Fatalf("stored %+v", st.Policies)
	}
}

func TestPolicies_ATokenChangesNothing(t *testing.T) {
	f := newBackupFixture(t, localDisk)
	if rec := f.as(true, http.MethodPut, "/backups/service/db/policy", nightlyBody("this-disk")); rec.Code != http.StatusOK {
		t.Fatal(rec.Body)
	}
	before, err := os.ReadFile(filepath.Join(f.dir, "backups.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, rt := range []destRoute{
		{http.MethodPut, "/backups/service/db/policy", strings.Replace(nightlyBody("this-disk"), "04:00", "05:00", 1), true},
		{http.MethodPut, "/backups/service/other/policy", nightlyBody("this-disk"), true},
		{http.MethodPost, "/backups/service/db/policy/pause", "", true},
		{http.MethodDelete, "/backups/service/db/policy", "", true},
	} {
		if rec := f.as(false, rt.method, rt.path, rt.body); rec.Code != http.StatusForbidden {
			t.Errorf("token %s %s = %d", rt.method, rt.path, rec.Code)
		}
	}
	after, err := os.ReadFile(filepath.Join(f.dir, "backups.json"))
	if err != nil || string(after) != string(before) {
		t.Fatalf("a token changed backups.json (%v)", err)
	}
}

// Removing a destination is refused for as long as a schedule saved through
// the API sends backups there, and allowed once it does not.
func TestPolicies_HoldTheirDestination(t *testing.T) {
	f := newBackupFixture(t, localDisk)
	if rec := f.as(true, http.MethodPost, "/backups/destinations", folderBody("nas", t.TempDir())); rec.Code != http.StatusCreated {
		t.Fatal(rec.Body)
	}
	if rec := f.as(true, http.MethodPut, "/backups/service/db/policy", nightlyBody("nas")); rec.Code != http.StatusOK {
		t.Fatal(rec.Body)
	}
	rec := f.as(true, http.MethodDelete, "/backups/destinations/nas", "")
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "Used by 1 schedules: db.") {
		t.Fatalf("remove while used = %d %s", rec.Code, rec.Body)
	}
	// Moving the schedule frees it.
	if rec = f.as(true, http.MethodPut, "/backups/service/db/policy", nightlyBody("this-disk")); rec.Code != http.StatusOK {
		t.Fatal(rec.Body)
	}
	if rec = f.as(true, http.MethodDelete, "/backups/destinations/nas", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("remove once moved = %d %s", rec.Code, rec.Body)
	}
}

// Nothing a request or the store holds may come back on a policy response, a
// log line or an event.
func TestPolicies_SecretsCanary(t *testing.T) {
	c := backuptest.New(t)
	prev := log.Writer()
	log.SetOutput(c.Writer("log"))
	t.Cleanup(func() { log.SetOutput(prev) })

	f := newBackupFixture(t, localDisk)
	if _, err := f.store.Sign([]byte("{}")); err != nil {
		t.Fatal(err)
	}
	st, err := f.store.Load()
	if err != nil || len(st.Keys) == 0 {
		t.Fatalf("no key to plant (%v)", err)
	}
	for name, k := range st.Keys {
		c.Watch("backups.json key "+name, []byte(k))
	}
	sent := c.Plant("secret sent in a request")
	capture := func(label string, rec *httptest.ResponseRecorder) {
		t.Helper()
		c.Capture(label, rec.Body.Bytes())
		c.CaptureString(label+" headers", rec.Header().Get("Location")+rec.Header().Get("Set-Cookie"))
	}

	capture("put with secret", f.as(true, http.MethodPut, "/backups/service/db/policy",
		strings.Replace(nightlyBody("this-disk"), `"paused":false`, `"paused":false,"secret_key":"`+sent+`"`, 1)))
	capture("put to a destination named like a secret", f.as(true, http.MethodPut, "/backups/service/db/policy", nightlyBody(sent)))
	capture("put", f.as(true, http.MethodPut, "/backups/service/db/policy", nightlyBody("this-disk")))
	capture("list", f.as(false, http.MethodGet, "/backups/policies", ""))
	capture("pause", f.as(true, http.MethodPost, "/backups/service/db/policy/pause", `{"paused":true,"secret":"`+sent+`"}`))
	capture("preview", f.as(false, http.MethodPost, "/backups/policy-preview", `{"when":{"every":"day","at":"`+sent+`"}}`))
	capture("preview ok", f.as(false, http.MethodPost, "/backups/policy-preview", `{"when":{"every":"day","at":"04:00"}}`))
	capture("token put", f.as(false, http.MethodPut, "/backups/service/db/policy", nightlyBody("this-disk")))
	capture("delete", f.as(true, http.MethodDelete, "/backups/service/db/policy", ""))

	broken := `{"box_id":"b-111111","keys":{"s3":"` + sent + `"},"policies":{"service/db":{"when":"` + sent + `"}}}`
	if err = os.WriteFile(filepath.Join(f.dir, "backups.json"), []byte(broken), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, rt := range []destRoute{
		{http.MethodGet, "/backups/policies", "", false},
		{http.MethodPut, "/backups/service/db/policy", nightlyBody("this-disk"), true},
		{http.MethodPost, "/backups/service/db/policy/pause", "", true},
		{http.MethodDelete, "/backups/service/db/policy", "", true},
	} {
		rec := f.as(rt.session, rt.method, rt.path, rt.body)
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("an unreadable store answered %s %s with %d", rt.method, rt.path, rec.Code)
		}
		capture("broken store "+rt.method, rec)
	}
	evs, _ := f.events.Since(0, 100)
	b, _ := json.Marshal(evs) //nolint:errcheck // plain structs marshal
	c.Capture("events", b)
	c.Check()
}
