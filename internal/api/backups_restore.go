package api

import (
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/nanocloud-io/nanocloud/internal/backup"
	"github.com/nanocloud-io/nanocloud/internal/services"
)

// copyBack is what a person needs to move a table from a restored copy into
// the live database: how to open the copy, and the command that copies. Both
// leave the password to be asked for, so nothing secret lands in a shell's
// history.
type copyBack struct {
	Connect  string `json:"connect,omitempty"`
	CopyBack string `json:"copy_back,omitempty"`
}

// shellSafe is what a host, port, user or database name must look like before
// it is put in a command someone will paste.
var shellSafe = regexp.MustCompile(`^[A-Za-z0-9_.:-]+$`)

// copyBackFor builds the commands for a copy named db from the service's
// connection URL, reading from it only the parts that are not secret. Anything
// it cannot be sure of gives no commands rather than wrong ones.
func copyBackFor(v services.View, db string) copyBack {
	var raw, shown string
	for _, o := range v.Outputs {
		switch o.ID {
		case "url":
			raw = o.Value
		case "host":
			shown = o.Value
		}
	}
	u, err := url.Parse(raw)
	if err != nil || u.User == nil || u.RawQuery != "" || u.Fragment != "" || (shown != "" && u.Host != shown) {
		return copyBack{}
	}
	host, port, user, live := u.Hostname(), u.Port(), u.User.Username(), strings.TrimPrefix(u.Path, "/")
	for _, p := range []string{host, port, user, live, db} {
		if !shellSafe.MatchString(p) {
			return copyBack{}
		}
	}
	switch u.Scheme {
	case "postgres":
		at := "-h " + host + " -p " + port + " -U " + user
		return copyBack{
			Connect:  "psql " + at + " " + db,
			CopyBack: "pg_dump " + at + " -t <table> " + db + " | psql " + at + " " + live,
		}
	case "mysql":
		return copyBack{
			Connect:  "mysql -h " + host + " -P " + port + " -u " + user + " -p " + live,
			CopyBack: "INSERT INTO <table> SELECT * FROM " + db + ".<table>;",
		}
	}
	return copyBack{}
}

// handleRestore handles POST /backups/{kind}/{name}/{id}/restore {mode}: mode
// "replace" puts the backup in place of the live database, after backing that
// up; "copy" restores it beside the live one. It answers 202 with the job.
func (s *Server) handleRestore(kind string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		name, id := r.PathValue("name"), r.PathValue("id")
		if backup.CheckName(kind, name) != nil {
			http.Error(w, "that is not a valid "+kind+" name", http.StatusBadRequest)
			return
		}
		if !backup.ValidID(id) {
			http.Error(w, "that is not a backup id", http.StatusBadRequest)
			return
		}
		var body struct {
			Mode string `json:"mode"`
		}
		if !decodeStrict(w, r, &body, "mode") {
			return
		}
		if body.Mode == "" {
			http.Error(w, "the mode is required: replace or copy", http.StatusBadRequest)
			return
		}
		if kind == "service" && !s.refuseUnlessReady(w, r, name, "restored") {
			return
		}
		started, err := s.backups.Restore(r.Context(), kind, name, id, body.Mode)
		if err != nil {
			s.writeBackupError(w, err)
			return
		}
		reply := struct {
			backup.RestoreStarted
			copyBack
		}{RestoreStarted: started}
		if started.Copy != "" && s.services != nil {
			if v, gerr := s.services.Get(viewCtx(r), name); gerr == nil {
				reply.copyBack = copyBackFor(v, started.Copy)
			}
		}
		writeJSONStatus(w, http.StatusAccepted, reply)
	}
}

// handleUndoRestore handles POST /backups/{kind}/{name}/undo-restore: it puts
// back the database as it was before the last restore, which is itself a
// restore that backs up first.
func (s *Server) handleUndoRestore(kind string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		if backup.CheckName(kind, name) != nil {
			http.Error(w, "that is not a valid "+kind+" name", http.StatusBadRequest)
			return
		}
		if kind == "service" && !s.refuseUnlessReady(w, r, name, "restored") {
			return
		}
		job, err := s.backups.UndoRestore(r.Context(), kind, name)
		if err != nil {
			s.writeBackupError(w, err)
			return
		}
		writeJSONStatus(w, http.StatusAccepted, map[string]string{"job": job})
	}
}

// handleDropCopy handles DELETE /backups/service/{name}/copies/{db}: it
// removes a database an earlier restore made. Only such a name is accepted.
func (s *Server) handleDropCopy(w http.ResponseWriter, r *http.Request) {
	name, db := r.PathValue("name"), r.PathValue("db")
	if backup.CheckName("service", name) != nil {
		http.Error(w, "that is not a valid service name", http.StatusBadRequest)
		return
	}
	if !backup.ValidCopyName(db) {
		http.Error(w, "that is not a copy a restore made", http.StatusBadRequest)
		return
	}
	if !s.refuseUnlessReady(w, r, name, "cleaned up") {
		return
	}
	if err := s.backups.DropCopy(r.Context(), "service", name, db); err != nil {
		s.writeBackupError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
