package api

import (
	"errors"
	"log"
	"net/http"
	"sort"
	"time"

	"github.com/nanocloud-io/nanocloud/internal/auth"
	"github.com/nanocloud-io/nanocloud/internal/backup"
	"github.com/nanocloud-io/nanocloud/internal/services"
)

// A destination is worth nagging about when it is mostly full and the backups
// of things that no longer exist are a tenth of all of it.
const (
	nagUsedFraction  = 0.8
	nagShareFraction = 0.1
)

// isSession reports whether r carries a browser session rather than a token.
// Without a login there is no one to tell apart, and every request may.
func (s *Server) isSession(r *http.Request) bool {
	if s.auth == nil {
		return true
	}
	secret, _ := requestSecret(r)
	kind, err := s.auth.Authenticate(secret)
	return err == nil && kind == auth.KindSession
}

// dropPolicy removes the schedule of a subject that was just deleted. The
// delete is done by now, so this only logs when it cannot finish.
func (s *Server) dropPolicy(kind, name string) {
	if s.backups == nil {
		return
	}
	if err := s.backups.RemovePolicy(kind, name); err != nil && !errors.Is(err, backup.ErrPolicyUnknown) {
		log.Printf("backups: the schedule of deleted %s %q was not removed: %v", kind, name, err)
	}
}

// proposal is the schedule a new service is offered, worded for the create form.
type proposal struct {
	Enabled          bool         `json:"enabled"`
	When             backup.When  `json:"when"`
	Keep             backup.Rules `json:"keep"`
	Destination      string       `json:"destination"`
	DestinationLabel string       `json:"destination_label"`
	Level            int          `json:"level"`
	LevelWord        string       `json:"level_word"`
	Usable           bool         `json:"usable"`
	Problem          string       `json:"problem,omitempty"`
	Sentence         string       `json:"sentence"`
	Timezone         string       `json:"timezone"`
	UTCOffsetSeconds int          `json:"utc_offset_seconds"`
	FirstRun         string       `json:"first_run"`
	FirstRunUnix     int64        `json:"first_run_unix"`
}

// handleBackupProposal handles GET /backups/proposal?recipe=…: what the create
// form shows for a service. It saves nothing; the schedule exists only if the
// form sends it back with the create. When the destination cannot take backups
// the proposal says so and is not switched on.
func (s *Server) handleBackupProposal(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("recipe")
	if id == "" {
		http.Error(w, "say which service: /backups/proposal?recipe=postgres", http.StatusBadRequest)
		return
	}
	rec, ok := services.RecipeByID(id)
	if !ok {
		http.Error(w, "there is no such service recipe", http.StatusNotFound)
		return
	}
	out := struct {
		Recipe  string `json:"recipe"`
		Offered bool   `json:"offered"`
		*proposal
	}{Recipe: id, Offered: rec.Backup != nil}
	if !out.Offered {
		writeJSON(w, out)
		return
	}
	dests, err := s.backups.List(r.Context())
	if err != nil {
		writeBackupError(w, err)
		return
	}
	p := backup.Proposed()
	pr := &proposal{When: p.When, Keep: p.Keep, Destination: p.Destination, DestinationLabel: "This disk",
		Sentence: backup.Describe(p.When, p.Keep)}
	for _, d := range dests {
		if d.Name == p.Destination {
			pr.Level, pr.LevelWord, pr.Problem = d.Level, d.LevelWord, d.Problem
		}
	}
	pr.Usable = pr.Problem == ""
	pr.Enabled = pr.Usable
	now := s.clock()
	pr.Timezone, pr.UTCOffsetSeconds = zoneOf(now)
	runs, err := backup.Upcoming(p.When, now, now.Location(), 1)
	if err != nil || len(runs) == 0 {
		writeBackupError(w, err)
		return
	}
	pr.FirstRun, pr.FirstRunUnix = runs[0].At.In(now.Location()).Format(time.RFC3339), runs[0].At.Unix()
	out.proposal = pr
	writeJSON(w, out)
}

// deletedUse is what the backups of deleted subjects take up in one destination.
type deletedUse struct {
	Destination string `json:"destination"`
	Subjects    int    `json:"subjects"`
	Backups     int    `json:"backups"`
	Bytes       int64  `json:"bytes"`
	OldestUnix  int64  `json:"oldest_unix"`
	// Nag says the destination is crowded by them: it asks the person to review.
	Nag bool `json:"nag"`
}

// deletedUsage totals, per destination, what deleted subjects hold.
func deletedUsage(subs []subjectJSON, dests []backup.DestinationView) []deletedUse {
	by := map[string]*deletedUse{}
	for _, sub := range subs {
		if !sub.Deleted {
			continue
		}
		for dest, h := range sub.Held {
			u := by[dest]
			if u == nil {
				u = &deletedUse{Destination: dest}
				by[dest] = u
			}
			u.Subjects++
			u.Backups += h.Backups
			u.Bytes += h.Bytes
			if h.OldestUnix != 0 && (u.OldestUnix == 0 || h.OldestUnix < u.OldestUnix) {
				u.OldestUnix = h.OldestUnix
			}
		}
	}
	out := make([]deletedUse, 0, len(by))
	for _, u := range by {
		for _, d := range dests {
			if d.Name == u.Destination && d.SpaceKnown && d.TotalBytes > 0 {
				used := float64(d.TotalBytes-d.FreeBytes) / float64(d.TotalBytes)
				share := float64(u.Bytes) / float64(d.TotalBytes)
				u.Nag = used > nagUsedFraction && share > nagShareFraction
			}
		}
		out = append(out, *u)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Destination < out[j].Destination })
	return out
}
