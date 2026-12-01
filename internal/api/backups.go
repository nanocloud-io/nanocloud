package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"path/filepath"
	"time"

	"github.com/nanocloud-io/nanocloud/internal/backup"
)

// Backups is what the backup routes need from the backup system. It is an
// interface so the routes can be tested without a disk; *backup.Catalog is
// the real one.
type Backups interface {
	List(ctx context.Context) ([]backup.DestinationView, error)
	SaveFolder(ctx context.Context, name, path string, create bool) (backup.DestinationView, error)
	Remove(name string) error
	Test(ctx context.Context, name string) (backup.TestResult, error)
	TestFolder(ctx context.Context, path string) (backup.TestResult, error)
	Policies() ([]backup.PolicyView, error)
	SetPolicy(kind, name string, p backup.Policy) (backup.PolicyView, error)
	RemovePolicy(kind, name string) error
	Forget(kind, name string) error
	CheckPolicy(kind, name string, p backup.Policy) error
	PausePolicy(kind, name string, paused bool) (backup.PolicyView, error)
	Subjects(ctx context.Context, known []backup.SubjectRef) ([]backup.SubjectView, error)
	Summaries(subjects []backup.SubjectRef) (map[string]backup.Summary, error)
	BackupsOf(ctx context.Context, kind, name string) (backup.BackupList, error)
	BackupNow(ctx context.Context, kind, name, dest string) (string, error)
	Verify(ctx context.Context, kind, name, id string) (string, error)
	Restore(ctx context.Context, kind, name, id, mode string) (backup.RestoreStarted, error)
	UndoRestore(ctx context.Context, kind, name string) (string, error)
	DropCopy(ctx context.Context, kind, name, db string) error
	DeleteSubject(ctx context.Context, kind, name string) (backup.DeleteResult, error)
	Jobs() []backup.Job
	Cancel(id string) error
	// Redact returns s without any secret the box holds, for log lines that
	// quote an error from a destination.
	Redact(s string) string
}

// backupRoutes registers the destination routes. Every one that changes a
// destination is also listed in sessionOnly: a token that leaked must not be
// able to repoint where backups go.
func (s *Server) backupRoutes() {
	bk := func(h http.HandlerFunc) http.HandlerFunc {
		return requires(s.backups != nil, "backups are unavailable on this host", h)
	}
	s.mux.HandleFunc("GET /backups/destinations", bk(s.handleDestinationList))
	s.mux.HandleFunc("POST /backups/destinations", bk(s.handleDestinationAdd))
	s.mux.HandleFunc("PATCH /backups/destinations/{name}", bk(s.handleDestinationEdit))
	s.mux.HandleFunc("DELETE /backups/destinations/{name}", bk(s.handleDestinationRemove))
	s.mux.HandleFunc("POST /backups/destinations/test", bk(s.handleDestinationTest))

	// A schedule decides where backups go and for how long they are kept, so
	// changing one is as much a session's job as changing a destination. The
	// preview is pure and may be asked by anyone who can read.
	s.mux.HandleFunc("GET /backups/policies", bk(s.handlePolicyList))
	s.mux.HandleFunc("POST /backups/policy-preview", s.handlePolicyPreview)
	s.mux.HandleFunc("PUT /backups/service/{name}/policy", bk(s.handlePolicySet("service")))
	s.mux.HandleFunc("DELETE /backups/service/{name}/policy", bk(s.handlePolicyRemove("service")))
	s.mux.HandleFunc("POST /backups/service/{name}/policy/pause", bk(s.handlePolicyPause("service")))
	s.mux.HandleFunc("PUT /backups/vm/{name}/policy", bk(s.handlePolicySet("vm")))
	s.mux.HandleFunc("DELETE /backups/vm/{name}/policy", bk(s.handlePolicyRemove("vm")))
	s.mux.HandleFunc("POST /backups/vm/{name}/policy/pause", bk(s.handlePolicyPause("vm")))

	// What can be undone is open to a token: a backup it starts only adds a
	// copy, a check only reads one, and cancelling stops work in flight. None
	// of these removes a backup that exists.
	s.mux.HandleFunc("GET /backups", bk(s.handleBackupOverview))
	s.mux.HandleFunc("GET /backups/proposal", bk(s.handleBackupProposal))
	s.mux.HandleFunc("GET /backups/jobs", bk(s.handleJobList))
	s.mux.HandleFunc("DELETE /backups/jobs/{id}", bk(s.handleJobCancel))
	s.mux.HandleFunc("GET /backups/service/{name}", bk(s.handleBackupsOf("service")))
	s.mux.HandleFunc("GET /backups/vm/{name}", bk(s.handleBackupsOf("vm")))
	s.mux.HandleFunc("POST /backups/service/{name}", bk(s.handleBackupNow("service")))
	s.mux.HandleFunc("POST /backups/vm/{name}", bk(s.handleBackupNow("vm")))
	s.mux.HandleFunc("POST /backups/service/{name}/{id}/verify", bk(s.handleVerify("service")))
	s.mux.HandleFunc("POST /backups/vm/{name}/{id}/verify", bk(s.handleVerify("vm")))

	// A restore that replaces first backs up what it replaces, and can be
	// undone, so a token may ask for one. Removing a copy it made is a delete.
	s.mux.HandleFunc("POST /backups/service/{name}/{id}/restore", bk(s.handleRestore("service")))
	s.mux.HandleFunc("POST /backups/vm/{name}/{id}/restore", bk(s.handleRestore("vm")))
	s.mux.HandleFunc("POST /backups/service/{name}/undo-restore", bk(s.handleUndoRestore("service")))
	s.mux.HandleFunc("POST /backups/vm/{name}/undo-restore", bk(s.handleUndoRestore("vm")))
	s.mux.HandleFunc("DELETE /backups/service/{name}/copies/{db}", bk(s.handleDropCopy))
}

// destinationBody is every field a destination request may carry. Unknown
// fields are refused, so a credential sent to a destination that has no place
// for one is an error rather than silently dropped.
type destinationBody struct {
	Name string `json:"name"`
	Type string `json:"type"`
	Path string `json:"path"`
}

// readDestinationBody decodes r. Its error text is fixed: what a decoder says
// can quote the body, which may be holding a credential.
func readDestinationBody(w http.ResponseWriter, r *http.Request) (destinationBody, bool) {
	var b destinationBody
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&b); err != nil {
		http.Error(w, "invalid request: the fields are name, type and path", http.StatusBadRequest)
		return b, false
	}
	return b, true
}

// cleanFolder returns the folder path, absolute and clean, and says whether
// it may be used as a destination at all.
func cleanFolder(w http.ResponseWriter, path string) (string, bool) {
	if !filepath.IsAbs(path) || filepath.Clean(path) == "/" {
		http.Error(w, "path must be an absolute folder other than /", http.StatusBadRequest)
		return "", false
	}
	return filepath.Clean(path), true
}

// logBackup logs a line that may quote what a destination said, with every
// secret the box holds taken out of it first.
func (s *Server) logBackup(format string, args ...any) {
	line := fmt.Sprintf(format, args...)
	if s.backups != nil {
		line = s.backups.Redact(line)
	} else {
		line = backup.NewRedactor().String(line)
	}
	log.Print(line)
}

// writeBackupError maps what the backup system said to a status. Anything it
// does not recognise is logged and answered without its text.
func (s *Server) writeBackupError(w http.ResponseWriter, err error) {
	var refused backup.FolderRefused
	var inUse *backup.InUseError
	var refusedPolicy backup.PolicyRefused
	switch {
	case errors.Is(err, backup.ErrBusy):
		http.Error(w, "A backup or test restore of that is already queued or running.", http.StatusConflict)
	case errors.Is(err, backup.ErrBackupUnknown):
		http.Error(w, "there is no backup with that id", http.StatusNotFound)
	case errors.Is(err, backup.ErrNoUndo):
		http.Error(w, "there is no restore to undo", http.StatusNotFound)
	case errors.Is(err, backup.ErrNoJob):
		http.Error(w, "there is no such job, or it already finished", http.StatusNotFound)
	case errors.Is(err, context.DeadlineExceeded):
		http.Error(w, "a backup destination did not answer in time", http.StatusGatewayTimeout)
	case errors.As(err, &refusedPolicy):
		http.Error(w, refusedPolicy.Reason, http.StatusUnprocessableEntity)
	case errors.Is(err, backup.ErrPolicyUnknown):
		http.Error(w, "that subject has no schedule", http.StatusNotFound)
	case errors.Is(err, backup.ErrNonLocalFolder):
		http.Error(w, backup.NonLocalMessage, http.StatusUnprocessableEntity)
	case errors.As(err, &refused):
		http.Error(w, refused.Reason, http.StatusUnprocessableEntity)
	case errors.As(err, &inUse), errors.Is(err, backup.ErrDestExists), errors.Is(err, backup.ErrDestBuiltIn):
		http.Error(w, err.Error(), http.StatusConflict)
	case errors.Is(err, backup.ErrDestUnknown):
		http.Error(w, "there is no destination of that name", http.StatusNotFound)
	default:
		s.logBackup("backups: %v", err)
		http.Error(w, "the backup settings could not be read or saved; see the daemon's log", http.StatusInternalServerError)
	}
}

func (s *Server) handleDestinationList(w http.ResponseWriter, r *http.Request) {
	list, err := s.backups.List(r.Context())
	if err != nil {
		s.writeBackupError(w, err)
		return
	}
	writeJSON(w, map[string]any{"destinations": nonNil(list)})
}

// handleDestinationAdd handles POST /backups/destinations {name, type, path}.
func (s *Server) handleDestinationAdd(w http.ResponseWriter, r *http.Request) {
	b, ok := readDestinationBody(w, r)
	if !ok {
		return
	}
	if err := backup.CheckDestName(b.Name); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if b.Type != backup.TypeFolder {
		http.Error(w, `type must be "folder"`, http.StatusBadRequest)
		return
	}
	path, ok := cleanFolder(w, b.Path)
	if !ok {
		return
	}
	if err := checkWritable(path); err != nil {
		http.Error(w, err.Error(), http.StatusUnprocessableEntity)
		return
	}
	v, err := s.backups.SaveFolder(r.Context(), b.Name, path, true)
	if err != nil {
		s.writeBackupError(w, err)
		return
	}
	writeJSONStatus(w, http.StatusCreated, v)
}

// handleDestinationEdit handles PATCH /backups/destinations/{name} {path}:
// the folder moves, the backups already in the old one stay where they are.
func (s *Server) handleDestinationEdit(w http.ResponseWriter, r *http.Request) {
	b, ok := readDestinationBody(w, r)
	if !ok {
		return
	}
	path, ok := cleanFolder(w, b.Path)
	if !ok {
		return
	}
	if err := checkWritable(path); err != nil {
		http.Error(w, err.Error(), http.StatusUnprocessableEntity)
		return
	}
	v, err := s.backups.SaveFolder(r.Context(), r.PathValue("name"), path, false)
	if err != nil {
		s.writeBackupError(w, err)
		return
	}
	writeJSON(w, v)
}

// handleDestinationRemove handles DELETE /backups/destinations/{name}. The
// backups in it are never touched.
func (s *Server) handleDestinationRemove(w http.ResponseWriter, r *http.Request) {
	if err := s.backups.Remove(r.PathValue("name")); err != nil {
		s.writeBackupError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleDestinationTest handles POST /backups/destinations/test with either a
// saved {name} or a folder {path} that is not saved. A destination that fails
// the test still answers 200: the failure is the result.
func (s *Server) handleDestinationTest(w http.ResponseWriter, r *http.Request) {
	b, ok := readDestinationBody(w, r)
	if !ok {
		return
	}
	if (b.Name == "") == (b.Path == "") {
		http.Error(w, "give either the name of a destination or a folder path to test", http.StatusBadRequest)
		return
	}
	var res backup.TestResult
	var err error
	if b.Name != "" {
		res, err = s.backups.Test(r.Context(), b.Name)
	} else {
		var path string
		if path, ok = cleanFolder(w, b.Path); !ok {
			return
		}
		if werr := checkWritable(path); werr != nil {
			writeJSON(w, backup.TestResult{Message: werr.Error()})
			return
		}
		res, err = s.backups.TestFolder(r.Context(), path)
	}
	if err != nil {
		s.writeBackupError(w, err)
		return
	}
	writeJSON(w, res)
}

// previewRuns is how many upcoming runs the editor shows.
const previewRuns = 5

// decodeStrict reads one JSON object into v, refusing unknown fields. The
// error text is fixed, since a decoder's can quote the body.
func decodeStrict(w http.ResponseWriter, r *http.Request, v any, fields string) bool {
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		http.Error(w, "invalid request: the fields are "+fields, http.StatusBadRequest)
		return false
	}
	return true
}

func (s *Server) handlePolicyList(w http.ResponseWriter, _ *http.Request) {
	list, err := s.backups.Policies()
	if err != nil {
		s.writeBackupError(w, err)
		return
	}
	writeJSON(w, map[string]any{"policies": nonNil(list)})
}

// handlePolicySet handles PUT /backups/{kind}/{name}/policy: the body is the
// whole schedule and replaces any the subject had.
func (s *Server) handlePolicySet(kind string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		var p backup.Policy
		if !decodeStrict(w, r, &p, "enabled, when, destination, keep and paused") {
			return
		}
		if err := backup.CheckName(kind, name); err != nil {
			http.Error(w, "that is not a valid "+kind+" name", http.StatusBadRequest)
			return
		}
		if err := p.Validate(); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		v, err := s.backups.SetPolicy(kind, name, p)
		if err != nil {
			s.writeBackupError(w, err)
			return
		}
		writeJSON(w, v)
	}
}

func (s *Server) handlePolicyRemove(kind string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := s.backups.RemovePolicy(kind, r.PathValue("name")); err != nil {
			s.writeBackupError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// handlePolicyPause handles POST /backups/{kind}/{name}/policy/pause. No body
// pauses; {"paused": false} resumes.
func (s *Server) handlePolicyPause(kind string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		b := struct {
			Paused bool `json:"paused"`
		}{Paused: true}
		if r.ContentLength != 0 && !decodeStrict(w, r, &b, "paused") {
			return
		}
		v, err := s.backups.PausePolicy(kind, r.PathValue("name"), b.Paused)
		if err != nil {
			s.writeBackupError(w, err)
			return
		}
		writeJSON(w, v)
	}
}

// handlePolicyPreview handles POST /backups/policy-preview {when, keep?}: the
// sentence and the next five runs on the host's clock, from the scheduler's
// own arithmetic. Nothing is saved.
func (s *Server) handlePolicyPreview(w http.ResponseWriter, r *http.Request) {
	var b struct {
		When backup.When `json:"when"`
		// Keep is optional: without it the sentence has no keep clause.
		Keep *backup.Rules `json:"keep"`
	}
	if !decodeStrict(w, r, &b, "when and keep") {
		return
	}
	keep := backup.Rules{Daily: 1}
	if b.Keep != nil {
		keep = *b.Keep
	}
	if err := (backup.Policy{When: b.When, Keep: keep}).Validate(); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if b.Keep == nil {
		keep = backup.Rules{}
	}
	now := s.clock()
	runs, err := backup.Upcoming(b.When, now, now.Location(), previewRuns)
	if err != nil {
		s.writeBackupError(w, err)
		return
	}
	type run struct {
		At   string `json:"at"`
		Unix int64  `json:"unix"`
		Note string `json:"note,omitempty"`
	}
	out := make([]run, len(runs))
	for i, u := range runs {
		out[i] = run{At: u.At.In(now.Location()).Format(time.RFC3339), Unix: u.At.Unix()}
		if u.ClockChange {
			out[i].Note = "clocks change that night; it still runs once"
		}
	}
	name, offset := zoneOf(now)
	writeJSON(w, map[string]any{"sentence": backup.Describe(b.When, keep), "timezone": name,
		"utc_offset_seconds": offset, "runs": out})
}
