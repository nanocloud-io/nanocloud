package api

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"path/filepath"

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

// writeBackupError maps what the backup system said to a status. Anything it
// does not recognise is logged and answered without its text.
func writeBackupError(w http.ResponseWriter, err error) {
	var refused backup.FolderRefused
	var inUse *backup.InUseError
	switch {
	case errors.Is(err, backup.ErrNonLocalFolder):
		http.Error(w, backup.NonLocalMessage, http.StatusUnprocessableEntity)
	case errors.As(err, &refused):
		http.Error(w, refused.Reason, http.StatusUnprocessableEntity)
	case errors.As(err, &inUse), errors.Is(err, backup.ErrDestExists), errors.Is(err, backup.ErrDestBuiltIn):
		http.Error(w, err.Error(), http.StatusConflict)
	case errors.Is(err, backup.ErrDestUnknown):
		http.Error(w, "there is no destination of that name", http.StatusNotFound)
	default:
		log.Printf("backups: %v", err)
		http.Error(w, "the backup settings could not be read or saved; see the daemon's log", http.StatusInternalServerError)
	}
}

func (s *Server) handleDestinationList(w http.ResponseWriter, r *http.Request) {
	list, err := s.backups.List(r.Context())
	if err != nil {
		writeBackupError(w, err)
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
		writeBackupError(w, err)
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
		writeBackupError(w, err)
		return
	}
	writeJSON(w, v)
}

// handleDestinationRemove handles DELETE /backups/destinations/{name}. The
// backups in it are never touched.
func (s *Server) handleDestinationRemove(w http.ResponseWriter, r *http.Request) {
	if err := s.backups.Remove(r.PathValue("name")); err != nil {
		writeBackupError(w, err)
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
		writeBackupError(w, err)
		return
	}
	writeJSON(w, res)
}
