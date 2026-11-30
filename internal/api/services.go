package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"strconv"
	"strings"

	"github.com/nanocloud-io/nanocloud/internal/backup"
	"github.com/nanocloud-io/nanocloud/internal/services"
)

// The services endpoints are a thin layer over services.Manager. A service is
// built in the background: POST /services answers 202 and the client polls.

// writeServiceError maps a services error to its status. The message is the
// manager's own, written to be read by the person who asked.
func writeServiceError(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	switch {
	case errors.Is(err, services.ErrInvalid):
		status = http.StatusBadRequest
	case errors.Is(err, services.ErrNotFound):
		status = http.StatusNotFound
	case errors.Is(err, services.ErrExists), errors.Is(err, services.ErrNotReady):
		status = http.StatusConflict
	case errors.Is(err, services.ErrUnavailable):
		status = http.StatusServiceUnavailable
	}
	http.Error(w, err.Error(), status)
}

// handleServiceCatalog handles GET /services/catalog: what can be launched.
func (s *Server) handleServiceCatalog(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, services.Catalog())
}

// viewCtx is the request's context, marked with the host it reached this
// server at: a shared service's addresses are given with it.
func viewCtx(r *http.Request) context.Context {
	return services.ViewedFrom(r.Context(), r.Host)
}

// handleServiceList handles GET /services.
func (s *Server) handleServiceList(w http.ResponseWriter, r *http.Request) {
	list, err := s.services.List(viewCtx(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, s.withBackupSummaries(list))
}

// serviceJSON is a service with what its backups look like, added here so the
// services package never learns of backups. Services whose recipe has no
// backup block carry none.
type serviceJSON struct {
	services.View
	Backup *backup.Summary `json:"backup,omitempty"`
}

func (s *Server) withBackupSummaries(list []services.View) []serviceJSON {
	out := make([]serviceJSON, len(list))
	var refs []backup.SubjectRef
	for i, v := range list {
		out[i].View = v
		if rec, ok := services.RecipeByID(v.Recipe); ok && rec.Backup != nil {
			refs = append(refs, backup.SubjectRef{Kind: "service", Name: v.Name})
		}
	}
	if s.backups == nil || len(refs) == 0 {
		return out
	}
	sums, err := s.backups.Summaries(refs)
	if err != nil {
		return out // the list is worth more than the summary
	}
	for i, v := range list {
		if sum, ok := sums["service/"+v.Name]; ok {
			out[i].Backup = &sum
		}
	}
	return out
}

// handleServiceCreate handles POST /services. A "backup" object is the
// schedule the person saw and kept in the create form; it is checked before
// anything is created and saved only once the service is accepted.
func (s *Server) handleServiceCreate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		services.CreateRequest
		Backup *backup.Policy `json:"backup"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	pol, ok := s.checkCreateBackup(w, r, req.CreateRequest, req.Backup)
	if !ok {
		return
	}
	v, err := s.services.Create(viewCtx(r), req.CreateRequest)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	out := struct {
		services.View
		BackupPolicy *backup.PolicyView `json:"backup_policy,omitempty"`
		BackupError  string             `json:"backup_error,omitempty"`
	}{View: v}
	if pol != nil {
		pv, perr := s.backups.SetPolicy("service", v.Name, *pol)
		if perr != nil {
			log.Printf("backups: the schedule of new service %q was not saved: %v", v.Name, perr)
			out.BackupError = "The service was created, but its backup schedule could not be saved. Set it up in Backups."
		} else {
			out.BackupPolicy = &pv
		}
	}
	writeJSONStatus(w, http.StatusAccepted, out)
}

// checkCreateBackup judges the schedule sent with a create. It returns the
// one to save, or nil when none was asked for; a schedule is saved only when
// the client sent one switched on. When it answers false the response is sent.
func (s *Server) checkCreateBackup(w http.ResponseWriter, r *http.Request, req services.CreateRequest, p *backup.Policy) (*backup.Policy, bool) {
	if p == nil || !p.Enabled {
		return nil, true
	}
	if !s.isSession(r) {
		http.Error(w, sessionOnlyMessage, http.StatusForbidden)
		return nil, false
	}
	if s.backups == nil {
		http.Error(w, "backups are unavailable on this host", http.StatusServiceUnavailable)
		return nil, false
	}
	name := strings.TrimSpace(req.Name)
	rec, known := services.RecipeByID(req.Recipe)
	if !known || backup.CheckName("service", name) != nil {
		return nil, true // the create says what is wrong with the request
	}
	if rec.Backup == nil {
		http.Error(w, "That service cannot be backed up.", http.StatusUnprocessableEntity)
		return nil, false
	}
	pol := *p
	pol.Paused = false
	if err := pol.Validate(); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return nil, false
	}
	if err := s.backups.CheckPolicy("service", name, pol); err != nil {
		writeBackupError(w, err)
		return nil, false
	}
	return &pol, true
}

// handleServiceGet handles GET /services/{name}.
func (s *Server) handleServiceGet(w http.ResponseWriter, r *http.Request) {
	v, err := s.services.Get(viewCtx(r), r.PathValue("name"))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, v)
}

// handleServiceDelete handles DELETE /services/{name}: the service and every
// VM it made, disks included. Its schedule goes with it and its backups stay,
// unless the body asks, as the delete form's tick does, for them to go too.
func (s *Server) handleServiceDelete(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	var body struct {
		DeleteBackups bool   `json:"delete_backups"`
		Confirm       string `json:"confirm"`
	}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil && !errors.Is(err, io.EOF) {
		http.Error(w, "invalid request: the fields are delete_backups and confirm", http.StatusBadRequest)
		return
	}
	if body.DeleteBackups {
		switch {
		case !s.isSession(r):
			http.Error(w, sessionOnlyMessage, http.StatusForbidden)
			return
		case s.backups == nil:
			http.Error(w, "backups are unavailable on this host", http.StatusServiceUnavailable)
			return
		case body.Confirm != name:
			http.Error(w, "to delete its backups too, type the service's name", http.StatusBadRequest)
			return
		}
	}
	if err := s.services.Delete(r.Context(), name); err != nil {
		writeServiceError(w, err)
		return
	}
	s.dropPolicy("service", name)
	if !body.DeleteBackups {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	// The service is gone either way; a browser that hangs up must not leave half of it.
	res, err := s.backups.DeleteSubject(context.WithoutCancel(r.Context()), "service", name)
	out := map[string]any{"deleted_backups": res.Deleted}
	switch {
	case errors.Is(err, backup.ErrBusy):
		out["backups_problem"] = "A backup of it is still running, so its backups were kept."
	case err != nil:
		log.Printf("backups: deleting the backups of deleted service %q: %v", name, err)
		out["backups_problem"] = "Its backups could not all be deleted; see the daemon's log."
	case len(res.Left) > 0:
		out["backups_problem"] = "Its backups on " + strings.Join(res.Left, ", ") + " could not be reached or deleted, and were kept."
	}
	writeJSON(w, out)
}

// handleServiceStart handles POST /services/{name}/start.
func (s *Server) handleServiceStart(w http.ResponseWriter, r *http.Request) {
	if err := s.services.Start(r.Context(), r.PathValue("name")); err != nil {
		writeServiceError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleServiceStop handles POST /services/{name}/stop.
func (s *Server) handleServiceStop(w http.ResponseWriter, r *http.Request) {
	if err := s.services.Stop(r.Context(), r.PathValue("name")); err != nil {
		writeServiceError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleServiceShare handles POST /services/{name}/share: {"shared": true}
// lets other machines reach the service, false limits it to this host.
func (s *Server) handleServiceShare(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Shared *bool `json:"shared"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Shared == nil {
		http.Error(w, `the body must be {"shared": true} or {"shared": false}`, http.StatusBadRequest)
		return
	}
	v, err := s.services.SetShared(viewCtx(r), r.PathValue("name"), *body.Shared)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, v)
}

// handleServiceRetry handles POST /services/{name}/retry: a failed service
// picks up again at the step it failed in.
func (s *Server) handleServiceRetry(w http.ResponseWriter, r *http.Request) {
	v, err := s.services.Retry(viewCtx(r), r.PathValue("name"))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, v)
}

// handleServiceLog handles GET /services/{name}/logs/{vm}?lines=N: the end
// of one of the service's VMs' install log.
func (s *Server) handleServiceLog(w http.ResponseWriter, r *http.Request) {
	lines := 0
	if q := r.URL.Query().Get("lines"); q != "" {
		n, err := strconv.Atoi(q)
		if err != nil || n < 1 {
			http.Error(w, "lines must be a positive number", http.StatusBadRequest)
			return
		}
		lines = n
	}
	lv, err := s.services.Log(r.Context(), r.PathValue("name"), r.PathValue("vm"), lines)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	// Install logs can name what a service was set up with.
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, lv)
}

// handleServiceMonitoring handles GET /services/{name}/monitoring: what a
// monitoring service watches, its alert rules and its dashboards.
func (s *Server) handleServiceMonitoring(w http.ResponseWriter, r *http.Request) {
	v, err := s.services.Monitoring(r.Context(), r.PathValue("name"))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, v)
}

// handleServiceCluster handles GET /services/{name}/cluster: a Kubernetes
// service's nodes and workloads, read a few seconds ago at most.
func (s *Server) handleServiceCluster(w http.ResponseWriter, r *http.Request) {
	c, err := s.services.Cluster(r.Context(), r.PathValue("name"))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, c)
}

// handleServiceAddWorkers handles POST /services/{name}/workers {"add": n}.
// The service builds the new machines in the background, as on create.
func (s *Server) handleServiceAddWorkers(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Add int `json:"add"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	v, err := s.services.AddWorkers(viewCtx(r), r.PathValue("name"), body.Add)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSONStatus(w, http.StatusAccepted, v)
}

// handleServiceRemoveWorker handles DELETE /services/{name}/workers/{vm}. The
// worker is drained, removed and deleted in the background.
func (s *Server) handleServiceRemoveWorker(w http.ResponseWriter, r *http.Request) {
	v, err := s.services.RemoveWorker(viewCtx(r), r.PathValue("name"), r.PathValue("vm"))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSONStatus(w, http.StatusAccepted, v)
}

// handleServiceApply handles POST /services/{name}/apply {"manifest": "…"}:
// kubectl apply on the control plane. kubectl refusing the manifest is a
// 200 with ok false and its output.
func (s *Server) handleServiceApply(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Manifest string `json:"manifest"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 256<<10)
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	res, err := s.services.Apply(r.Context(), r.PathValue("name"), body.Manifest)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, res)
}

// handleServicePublish handles POST /services/{name}/published
// {"node_port": 30080, "label": "default/web", "scheme": "http"}.
func (s *Server) handleServicePublish(w http.ResponseWriter, r *http.Request) {
	var p services.Published
	if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	v, err := s.services.Publish(viewCtx(r), r.PathValue("name"), p)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, v)
}

// handleServiceUnpublish handles DELETE /services/{name}/published/{port}.
func (s *Server) handleServiceUnpublish(w http.ResponseWriter, r *http.Request) {
	port, err := strconv.Atoi(r.PathValue("port"))
	if err != nil {
		http.Error(w, "the port is a number", http.StatusBadRequest)
		return
	}
	v, err := s.services.Unpublish(viewCtx(r), r.PathValue("name"), port)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, v)
}

// handleServiceFile handles GET /services/{name}/files/{file}: a file read
// from the service's VM, such as a kubeconfig, sent as a download.
func (s *Server) handleServiceFile(w http.ResponseWriter, r *http.Request) {
	filename, data, err := s.services.File(viewCtx(r), r.PathValue("name"), r.PathValue("file"))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": filename}))
	// Credentials: never kept by a browser or proxy cache.
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Length", fmt.Sprint(len(data)))
	w.Write(data) //nolint:errcheck // headers are sent; a failed write is the client's disconnect
}
