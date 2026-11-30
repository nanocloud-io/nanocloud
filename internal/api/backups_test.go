package api_test

import (
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/nanocloud-io/nanocloud/internal/api"
	"github.com/nanocloud-io/nanocloud/internal/auth"
	"github.com/nanocloud-io/nanocloud/internal/backup"
	"github.com/nanocloud-io/nanocloud/internal/backup/backuptest"
	"github.com/nanocloud-io/nanocloud/internal/config"
	"github.com/nanocloud-io/nanocloud/internal/events"
	"github.com/nanocloud-io/nanocloud/internal/template"
)

type backupFixture struct {
	srv     http.Handler
	store   *backup.Store
	dir     string
	pool    string
	session string
	bearer  string
	events  *events.Ring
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
	dir, pool := t.TempDir(), t.TempDir()
	store, err := backup.Open(filepath.Join(dir, "backups.json"))
	if err != nil {
		t.Fatal(err)
	}
	cat, err := backup.NewCatalog(backup.CatalogConfig{Store: store,
		ThisDisk: backup.NewMemDestination(backup.Placement{Level: 1}), ThisDiskPath: "/var/lib/nano-cloud/backups",
		Pools: func() []string { return []string{pool} }, Probe: probe, Reserve: func(int64) int64 { return 0 }})
	if err != nil {
		t.Fatal(err)
	}
	authStore := auth.New(filepath.Join(t.TempDir(), "auth.json"))
	if err = authStore.SetPassword(testPassword); err != nil {
		t.Fatal(err)
	}
	ring := events.New(16)
	srv := api.New(api.Deps{WebFS: minimalWebFS(), Cfg: &config.Config{}, Auth: authStore, Backups: cat, Events: ring,
		Templates: template.New(filepath.Join(t.TempDir(), "templates.json"))})
	token, _, err := authStore.CreateToken("ci")
	if err != nil {
		t.Fatal(err)
	}
	return backupFixture{srv: srv, store: store, dir: dir, pool: pool, session: login(t, srv), bearer: "Authorization: Bearer " + token, events: ring}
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
		listed[rt.method+" "+strings.Replace(rt.path, "/x", "/{name}", 1)] = true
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
		st.Policies = map[string]json.RawMessage{"service/db": json.RawMessage(`{"enabled":true,"destination":"nas"}`)}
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
