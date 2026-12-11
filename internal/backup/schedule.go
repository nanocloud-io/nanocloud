package backup

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	// settleMin keeps catch-up off a box whose service VMs are still booting;
	// settleMax stops one VM that never recovers from holding backups forever.
	settleMin = 5 * time.Minute
	settleMax = 15 * time.Minute
)

// When is a policy's schedule, in the box's local time. Days is a subset of
// "mon".."sun"; for every=day an empty Days means every day, and for
// every=week it names the single day.
type When struct {
	Every string   `json:"every"`
	At    string   `json:"at"`
	Days  []string `json:"days,omitempty"`
}

// VMState is what the reconcile loop reports about one VM. It is defined here
// so this package imports nothing from reconcile: whoever wires the two copies
// the loop's States() into this shape.
type VMState struct {
	GaveUp   bool
	Degraded bool
	Attempts int
}

var weekdays = map[string]time.Weekday{
	"sun": time.Sunday, "mon": time.Monday, "tue": time.Tuesday, "wed": time.Wednesday,
	"thu": time.Thursday, "fri": time.Friday, "sat": time.Saturday,
}

// Validate reports whether w can be scheduled.
func (w When) Validate() error {
	_, _, _, err := w.parse()
	return err
}

func (w When) parse() (h, m int, days map[time.Weekday]bool, err error) {
	if w.Every != "day" && w.Every != "week" {
		return 0, 0, nil, errors.New(`schedule: every must be "day" or "week"`)
	}
	// Sscanf accepts trailing text, so the round trip is what rejects "04:00:30".
	if _, err := fmt.Sscanf(w.At, "%d:%d", &h, &m); err != nil || h < 0 || h > 23 || m < 0 || m > 59 ||
		fmt.Sprintf("%02d:%02d", h, m) != w.At {
		return 0, 0, nil, errors.New("schedule: at must be HH:MM, such as 04:00")
	}
	days = make(map[time.Weekday]bool)
	for _, name := range w.Days {
		d, ok := weekdays[strings.ToLower(name)]
		if !ok {
			return 0, 0, nil, errors.New("schedule: days are mon, tue, wed, thu, fri, sat or sun")
		}
		days[d] = true
	}
	switch {
	case w.Every == "week" && len(days) != 1:
		return 0, 0, nil, fmt.Errorf("schedule: a weekly schedule names exactly one day")
	case len(days) == 0:
		for _, d := range weekdays {
			days[d] = true
		}
	}
	return h, m, days, nil
}

// nextRun is the first scheduled instant strictly after lastRunStart, so
// whatever that run's actual start was (late, retried) cannot pull the next
// one in, and a run missed during an outage is still the one that is due. A
// policy that has never run is anchored at now: it waits for its first slot
// rather than backing up the moment it is saved. now is used for nothing else.
//
// A wall time that does not exist (spring forward) runs at the first instant
// after the gap; one that occurs twice (fall back) runs at its first
// occurrence only.
func nextRun(w When, lastRunStart, now time.Time, loc *time.Location) (time.Time, error) {
	h, m, days, err := w.parse()
	if err != nil {
		return time.Time{}, err
	}
	if loc == nil {
		loc = time.UTC
	}
	anchor := lastRunStart
	// A last run dated after now was recorded by a clock that was ahead; taking
	// it at its word would hold the schedule until then. The caller must store
	// the corrected time, or this slides forward with now and is never due.
	if anchor.IsZero() || anchor.After(now) {
		anchor = now
	}
	y, mo, d := anchor.In(loc).Date()
	// Eight days reach any weekday after today, with one to spare.
	for i := 0; i < 8; i++ {
		// Noon always exists, so it normalises the day count without a gap.
		day := time.Date(y, mo, d+i, 12, 0, 0, 0, loc)
		if !days[day.Weekday()] {
			continue
		}
		if t := wallInstant(day, h, m, loc); t.After(anchor) {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("schedule: no run found for %+v", w)
}

// wallInstant is the instant a clock on loc first reads h:m on day's date.
func wallInstant(day time.Time, h, m int, loc *time.Location) time.Time {
	y, mo, d := day.Date()
	t := time.Date(y, mo, d, h, m, 0, 0, loc)
	if ty, tmo, td := t.Date(); t.Hour() == h && t.Minute() == m && ty == y && tmo == mo && td == d {
		// time.Date may return either occurrence of a repeated time; look one
		// transition back for the earlier one.
		if start, _ := t.ZoneBounds(); !start.IsZero() {
			_, now := t.Zone()
			_, before := start.Add(-time.Second).Zone()
			if u := t.Add(time.Duration(now-before) * time.Second); u.Before(start) && u.Hour() == h && u.Minute() == m {
				return u
			}
		}
		return t
	}
	// In a gap time.Date picks one side of it; the transition is a boundary
	// of whichever zone that landed in, and reads later than h:m on the clock.
	start, end := t.ZoneBounds()
	for _, c := range []time.Time{start, end} {
		cy, cmo, cd := c.Date()
		if !c.IsZero() && cy == y && cmo == mo && cd == d && c.Hour()*60+c.Minute() >= h*60+m {
			return c
		}
	}
	return t
}

// due reports whether a run is owed: the next scheduled instant has passed and
// the box has settled (see settled). since is when the daemon started. It
// answers once per call, so a clock that jumps forward owes one run, not one
// per missed slot, and a clock that steps back owes none.
func due(w When, lastRunStart, now time.Time, loc *time.Location, states map[string]VMState, since time.Time) (bool, error) {
	next, err := nextRun(w, lastRunStart, now, loc)
	if err != nil {
		return false, err
	}
	return !next.After(now) && settled(states, since, now), nil
}

// settled is the gate on running anything after a start: not before settleMin,
// whatever the VMs say, and after that only once none is mid-restart, or at
// settleMax regardless. After a power cut the start is exactly when every
// guest is booting, and a backup then fights them for I/O and finds most VMs
// not steady.
//
// A VM that gave up or has no domain to restart is not coming back, so it does
// not hold the gate.
func settled(states map[string]VMState, since, now time.Time) bool {
	switch waited := now.Sub(since); {
	case waited < settleMin:
		return false
	case waited >= settleMax:
		return true
	}
	for _, s := range states {
		if s.Attempts > 0 && !s.GaveUp && !s.Degraded {
			return false
		}
	}
	return true
}

// Run is one upcoming scheduled instant. ClockChange is set when the box's
// clocks change on that run's day, so a time that looks off by an hour has an
// explanation.
type Run struct {
	At          time.Time
	ClockChange bool
}

// Upcoming returns the next n runs of w after now, each computed by nextRun
// from the one before, so it can only show what the scheduler will do.
func Upcoming(w When, now time.Time, loc *time.Location, n int) ([]Run, error) {
	if loc == nil {
		loc = time.UTC
	}
	runs := make([]Run, 0, n)
	for t := now; len(runs) < n; {
		next, err := nextRun(w, t, t, loc)
		if err != nil {
			return nil, err
		}
		y, m, d := next.In(loc).Date()
		_, before := time.Date(y, m, d, 0, 0, 0, 0, loc).Zone()
		_, after := time.Date(y, m, d+1, 0, 0, 0, 0, loc).Zone()
		runs = append(runs, Run{At: next, ClockChange: before != after})
		t = next
	}
	return runs, nil
}

// Describe says a schedule in a sentence: "Every night at 04:00, keep 7
// daily, 4 weekly, 3 monthly". Zero rules leave the keep clause out.
func Describe(w When, r Rules) string {
	_, _, days, err := w.parse()
	if err != nil {
		return ""
	}
	s := "Every night"
	if len(days) < len(weekdays) {
		var names []string
		for _, d := range []time.Weekday{time.Monday, time.Tuesday, time.Wednesday, time.Thursday, time.Friday, time.Saturday, time.Sunday} {
			if days[d] {
				names = append(names, d.String())
			}
		}
		s = "Every " + strings.Join(names, ", ")
		if i := strings.LastIndex(s, ", "); i >= 0 {
			s = s[:i] + " and" + s[i+1:]
		}
	}
	s += " at " + w.At
	var keep []string
	for _, t := range []struct {
		n    int
		word string
	}{{r.Daily, "daily"}, {r.Weekly, "weekly"}, {r.Monthly, "monthly"}} {
		if t.n > 0 {
			keep = append(keep, fmt.Sprintf("%d %s", t.n, t.word))
		}
	}
	if len(keep) > 0 {
		s += ", keep " + strings.Join(keep, ", ")
	}
	return s
}
