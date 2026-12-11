package backup

import (
	"errors"
	"sort"
	"time"
)

// TriggerBeforeRestore marks the backup a restore takes of what it is about to
// replace. It is kept briefly and never competes with scheduled history.
const TriggerBeforeRestore = "before-restore"

const (
	freshFor         = 24 * time.Hour
	beforeRestoreFor = 7 * 24 * time.Hour
	// futureSlack is how far ahead of now an id may be dated and still count;
	// beyond it the id came from a wrong clock or was planted.
	futureSlack = 24 * time.Hour
)

// Subject names what a backup is of. Retention is decided per subject.
type Subject struct {
	Kind string
	Name string
}

// Rules is a policy's keep counts; zero turns a tier off.
type Rules struct {
	Daily   int `json:"daily"`
	Weekly  int `json:"weekly"`
	Monthly int `json:"monthly"`
}

// Validate refuses rules that keep nothing, or a negative count.
func (r Rules) Validate() error {
	if r.Daily < 0 || r.Weekly < 0 || r.Monthly < 0 {
		return errors.New("retain: keep counts cannot be negative")
	}
	if r.Daily == 0 && r.Weekly == 0 && r.Monthly == 0 {
		return errors.New("retain: at least one of daily, weekly or monthly must be above zero")
	}
	return nil
}

// Item is one backup as retention sees it. Good means it finished and, for a
// database, its restore drill did not fail; a backup still being checked is
// not good yet.
type Item struct {
	Subject Subject
	ID      string
	Trigger string
	Good    bool
}

// Retain splits items into those to keep and those to prune, each in input
// order. A subject missing from rules is kept whole: backups of a deleted VM
// or service have no policy and are only ever removed by hand. So is one whose
// rules fail Validate, since rules decoded without their keys are not a wish to
// keep one backup. Ids dated more than futureSlack ahead of now are ignored
// like unreadable ones.
//
// Per subject, good backups are walked newest first and the newest in each of
// the last Daily days, Weekly ISO weeks and Monthly months is kept, where a
// day is a day on loc's clock. Empty days do not use up a slot, so a box that
// was off for a week does not lose its history. The newest good backup and
// anything under 24 h old are kept whatever the rules say.
//
// Nothing is pruned while the newest scheduled-or-manual backup is not good:
// a failed run is no evidence that the older ones are redundant. Backups that
// are not good are never pruned, and never counted.
func Retain(items []Item, rules map[Subject]Rules, now time.Time, loc *time.Location) (keep, drop []Item) {
	if loc == nil {
		loc = time.UTC
	}
	groups := make(map[Subject][]int)
	for i, it := range items {
		groups[it.Subject] = append(groups[it.Subject], i)
	}
	dropped := make([]bool, len(items))
	for s, idx := range groups {
		if r, ok := rules[s]; ok && r.Validate() == nil {
			markDrops(items, idx, r, now, loc, dropped)
		}
	}
	for i, it := range items {
		if dropped[i] {
			drop = append(drop, it)
		} else {
			keep = append(keep, it)
		}
	}
	return keep, drop
}

func markDrops(items []Item, idx []int, r Rules, now time.Time, loc *time.Location, dropped []bool) {
	type counted struct {
		i int
		t time.Time
	}
	var normal []counted
	for _, i := range idx {
		// An id we cannot read a time from is not ours to judge.
		if !ValidID(items[i].ID) {
			continue
		}
		t, err := time.Parse(idLayout, items[i].ID[:len(idLayout)])
		if err != nil || t.Sub(now) > futureSlack {
			continue
		}
		if items[i].Trigger == TriggerBeforeRestore {
			dropped[i] = now.Sub(t) >= beforeRestoreFor
			continue
		}
		normal = append(normal, counted{i, t.In(loc)})
	}
	sort.Slice(normal, func(a, b int) bool { return items[normal[a].i].ID > items[normal[b].i].ID })
	if len(normal) == 0 || !items[normal[0].i].Good {
		// A failed newest run prunes nothing, not even stale before-restore
		// backups.
		for _, i := range idx {
			dropped[i] = false
		}
		return
	}

	tiers := []struct {
		n   int
		key func(time.Time) [3]int
	}{
		{r.Daily, func(t time.Time) [3]int { y, m, d := t.Date(); return [3]int{y, int(m), d} }},
		{r.Weekly, func(t time.Time) [3]int { y, w := t.ISOWeek(); return [3]int{y, w, 0} }},
		{r.Monthly, func(t time.Time) [3]int { return [3]int{t.Year(), int(t.Month()), 0} }},
	}
	seen := make([]map[[3]int]bool, len(tiers))
	for k := range seen {
		seen[k] = make(map[[3]int]bool)
	}
	for n, c := range normal {
		it := items[c.i]
		if !it.Good {
			continue
		}
		slot := n == 0 || now.Sub(c.t) < freshFor
		for k, tier := range tiers {
			key := tier.key(c.t)
			if !seen[k][key] && len(seen[k]) < tier.n {
				seen[k][key] = true
				slot = true
			}
		}
		dropped[c.i] = !slot
	}
}
