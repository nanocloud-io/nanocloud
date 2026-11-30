package api

import (
	"fmt"
	"net/http"
	"regexp"

	"github.com/nanocloud-io/nanocloud/internal/backup"
	"github.com/nanocloud-io/nanocloud/internal/metadata"
	"github.com/nanocloud-io/nanocloud/internal/services"
)

// jobIDPattern is what the runner makes job ids of.
var jobIDPattern = regexp.MustCompile(`^j-[0-9a-f]{8}$`)

// subjectJSON is one subject as GET /backups shows it: the backup state, and
// what this layer knows that the backup code does not.
type subjectJSON struct {
	backup.SubjectView
	Recipe string `json:"recipe,omitempty"`
	// Backupable says whether Back up now would be accepted; Reason says why
	// not. Deleted subjects are the ones nothing but a destination remembers.
	Backupable bool   `json:"backupable"`
	Reason     string `json:"reason,omitempty"`
	Deleted    bool   `json:"deleted"`
}

// backable lists the services whose recipe has a backup block, by name.
func (s *Server) backable(r *http.Request) (map[string]string, error) {
	out := map[string]string{}
	if s.services == nil {
		return out, nil
	}
	list, err := s.services.List(viewCtx(r))
	if err != nil {
		return nil, err
	}
	for _, v := range list {
		if rec, ok := services.RecipeByID(v.Recipe); ok && rec.Backup != nil {
			out[v.Name] = v.Recipe
		}
	}
	return out, nil
}

// plainVMs lists the VMs that are not a service's machines, which are backed
// up through their service. A host that cannot list them lists none.
func (s *Server) plainVMs() []string {
	if s.vmManager == nil {
		return nil
	}
	vms, err := s.vmManager.List()
	if err != nil {
		return nil
	}
	var entries map[string]metadata.VMEntry
	if s.metaStore != nil {
		entries, _ = s.metaStore.Read() //nolint:errcheck // without it every VM is listed, which is harmless
	}
	var out []string
	for _, v := range vms {
		if entries[v.Name].Service == "" {
			out = append(out, v.Name)
		}
	}
	return out
}

// handleBackupOverview handles GET /backups: every subject with its state,
// the destinations, the jobs and a count of subjects by health.
func (s *Server) handleBackupOverview(w http.ResponseWriter, r *http.Request) {
	svc, err := s.backable(r)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	var known []backup.SubjectRef
	for name := range svc {
		known = append(known, backup.SubjectRef{Kind: "service", Name: name})
	}
	vms := s.plainVMs()
	for _, name := range vms {
		known = append(known, backup.SubjectRef{Kind: "vm", Name: name})
	}
	subs, err := s.backups.Subjects(r.Context(), known)
	if err != nil {
		s.writeBackupError(w, err)
		return
	}
	dests, err := s.backups.List(r.Context())
	if err != nil {
		s.writeBackupError(w, err)
		return
	}
	isVM := map[string]bool{}
	for _, name := range vms {
		isVM[name] = true
	}
	counts := map[backup.Health]int{backup.HealthNone: 0, backup.HealthOK: 0, backup.HealthStale: 0, backup.HealthFailing: 0, backup.HealthAtRisk: 0}
	out := make([]subjectJSON, 0, len(subs))
	for _, v := range subs {
		j := subjectJSON{SubjectView: v}
		switch recipe, live := svc[v.Name]; {
		case v.Kind == "service" && live:
			j.Recipe, j.Backupable = recipe, true
		case v.Kind == "vm" && isVM[v.Name]:
			j.Reason = backup.VMUnavailable
		default:
			j.Deleted, j.Reason = true, "It no longer exists. Its backups are kept."
		}
		counts[v.Health]++
		out = append(out, j)
	}
	writeJSON(w, map[string]any{"subjects": out, "destinations": nonNil(dests), "jobs": nonNil(s.backups.Jobs()), "counts": counts,
		"deleted_use": deletedUsage(out, dests)})
}

func (s *Server) handleJobList(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, map[string]any{"jobs": nonNil(s.backups.Jobs())})
}

// handleJobCancel handles DELETE /backups/jobs/{id}: a queued job never runs,
// a running one is stopped and cleaned up. No backup that exists is touched.
func (s *Server) handleJobCancel(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !jobIDPattern.MatchString(id) {
		http.Error(w, "that is not a job id", http.StatusBadRequest)
		return
	}
	if err := s.backups.Cancel(id); err != nil {
		s.writeBackupError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleBackupsOf handles GET /backups/{kind}/{name}: what the destinations
// hold for a subject, which need not exist any more.
func (s *Server) handleBackupsOf(kind string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		if backup.CheckName(kind, name) != nil {
			http.Error(w, "that is not a valid "+kind+" name", http.StatusBadRequest)
			return
		}
		list, err := s.backups.BackupsOf(r.Context(), kind, name)
		if err != nil {
			s.writeBackupError(w, err)
			return
		}
		writeJSON(w, list)
	}
}

// refuseUnlessReady answers for a service that cannot be dumped or tested now,
// and says whether the request may go on. Without it a typo would queue a job
// that fails and counts as a failed night.
func (s *Server) refuseUnlessReady(w http.ResponseWriter, r *http.Request, name, what string) bool {
	if s.services == nil {
		return true
	}
	v, err := s.services.Get(viewCtx(r), name)
	if err != nil {
		writeServiceError(w, err)
		return false
	}
	if rec, ok := services.RecipeByID(v.Recipe); !ok || rec.Backup == nil {
		http.Error(w, fmt.Sprintf("%s is %s, which Nano Cloud cannot back up", v.Name, v.RecipeName), http.StatusUnprocessableEntity)
		return false
	}
	if v.State != services.StateReady {
		http.Error(w, fmt.Sprintf("%s isn't ready (it's %s), so it can't be %s.", v.Name, v.State, what), http.StatusConflict)
		return false
	}
	return true
}

// handleBackupNow handles POST /backups/{kind}/{name} with an optional
// {"destination"}: it answers 202 with the job it queued.
func (s *Server) handleBackupNow(kind string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		if backup.CheckName(kind, name) != nil {
			http.Error(w, "that is not a valid "+kind+" name", http.StatusBadRequest)
			return
		}
		var body struct {
			Destination string `json:"destination"`
		}
		if r.ContentLength != 0 && !decodeStrict(w, r, &body, "destination") {
			return
		}
		if kind == "service" && !s.refuseUnlessReady(w, r, name, "backed up") {
			return
		}
		id, err := s.backups.BackupNow(r.Context(), kind, name, body.Destination)
		if err != nil {
			s.writeBackupError(w, err)
			return
		}
		writeJSONStatus(w, http.StatusAccepted, map[string]string{"job": id})
	}
}

// handleVerify handles POST /backups/{kind}/{name}/{id}/verify: a new test
// restore of a backup, queued behind whatever is running.
func (s *Server) handleVerify(kind string) http.HandlerFunc {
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
		if kind == "service" && !s.refuseUnlessReady(w, r, name, "tested") {
			return
		}
		job, err := s.backups.Verify(r.Context(), kind, name, id)
		if err != nil {
			s.writeBackupError(w, err)
			return
		}
		writeJSONStatus(w, http.StatusAccepted, map[string]string{"job": job})
	}
}
