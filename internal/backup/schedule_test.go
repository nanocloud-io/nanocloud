package backup

import (
	"testing"
	"time"
	_ "time/tzdata" // the zone cases must run on a host with no zoneinfo, not skip
)

var nightly = When{Every: "day", At: "04:00"}

func utc(y int, mo time.Month, d, h, m int) time.Time {
	return time.Date(y, mo, d, h, m, 0, 0, time.UTC)
}

func TestNextRun(t *testing.T) {
	buc := mustLoc(t, "Europe/Bucharest")
	ny := mustLoc(t, "America/New_York")
	at := func(h, m int) When {
		return When{Every: "day", At: time.Date(0, 1, 1, h, m, 0, 0, time.UTC).Format("15:04")}
	}

	tests := []struct {
		name string
		when When
		last time.Time // zero = never ran
		now  time.Time
		loc  *time.Location
		want time.Time
	}{
		{"the next night", nightly, utc(2027, 3, 1, 4, 1), utc(2027, 3, 1, 8, 0), time.UTC, utc(2027, 3, 2, 4, 0)},
		{"strictly after the last start", nightly, utc(2027, 3, 1, 4, 0), utc(2027, 3, 1, 4, 0), time.UTC, utc(2027, 3, 2, 4, 0)},
		{"a late retry does not pull the next run in", nightly, utc(2027, 3, 1, 4, 32), utc(2027, 3, 1, 5, 0), time.UTC, utc(2027, 3, 2, 4, 0)},
		{"a three night outage still names the first missed run", nightly, utc(2027, 3, 1, 4, 0), utc(2027, 3, 4, 10, 0), time.UTC, utc(2027, 3, 2, 4, 0)},
		{"never ran: tonight if it is not yet 04:00", nightly, time.Time{}, utc(2027, 3, 1, 3, 0), time.UTC, utc(2027, 3, 1, 4, 0)},
		{"never ran: tomorrow once 04:00 has passed", nightly, time.Time{}, utc(2027, 3, 1, 10, 0), time.UTC, utc(2027, 3, 2, 4, 0)},
		{"the box's clock, not UTC's", nightly, utc(2027, 1, 10, 2, 0), utc(2027, 1, 10, 3, 0), buc, utc(2027, 1, 11, 2, 0)},

		{"spring: a time in the gap runs just after it", at(3, 30), utc(2027, 3, 27, 1, 30), utc(2027, 3, 27, 12, 0), buc, utc(2027, 3, 28, 1, 0)},
		{"spring: 03:00 does not exist either", at(3, 0), utc(2027, 3, 27, 1, 0), utc(2027, 3, 27, 12, 0), buc, utc(2027, 3, 28, 1, 0)},
		{"spring: and only once", at(3, 30), utc(2027, 3, 28, 1, 0), utc(2027, 3, 28, 1, 5), buc, utc(2027, 3, 29, 0, 30)},
		{"spring: 04:00 is the first instant after the gap", nightly, utc(2027, 3, 27, 2, 0), utc(2027, 3, 27, 12, 0), buc, utc(2027, 3, 28, 1, 0)},
		{"spring, New York", at(2, 30), utc(2027, 3, 13, 7, 30), utc(2027, 3, 13, 12, 0), ny, utc(2027, 3, 14, 7, 0)},

		{"fall: the repeated hour runs at its first occurrence", at(3, 30), utc(2027, 10, 30, 0, 30), utc(2027, 10, 30, 12, 0), buc, utc(2027, 10, 31, 0, 30)},
		{"fall: and not again at the second", at(3, 30), utc(2027, 10, 31, 0, 30), utc(2027, 10, 31, 1, 31), buc, utc(2027, 11, 1, 1, 30)},
		{"fall: a start in the second pass of the hour is still after it", at(3, 30), utc(2027, 10, 31, 1, 10), utc(2027, 10, 31, 1, 11), buc, utc(2027, 11, 1, 1, 30)},
		{"fall, New York", at(1, 30), utc(2027, 11, 6, 5, 30), utc(2027, 11, 6, 12, 0), ny, utc(2027, 11, 7, 5, 30)},
		{"fall, New York: once", at(1, 30), utc(2027, 11, 7, 5, 30), utc(2027, 11, 7, 6, 31), ny, utc(2027, 11, 8, 6, 30)},

		{"weekly keeps its weekday across the spring change", When{Every: "week", At: "04:00", Days: []string{"sun"}},
			utc(2027, 3, 21, 2, 0), utc(2027, 3, 21, 3, 0), buc, utc(2027, 3, 28, 1, 0)},
		{"weekly, same day later in the week", When{Every: "week", At: "04:00", Days: []string{"mon"}},
			utc(2027, 3, 1, 4, 0), utc(2027, 3, 1, 5, 0), time.UTC, utc(2027, 3, 8, 4, 0)},
		{"a day-list skips the days it leaves out", When{Every: "day", At: "04:00", Days: []string{"mon", "fri"}},
			utc(2027, 3, 1, 4, 0), utc(2027, 3, 1, 5, 0), time.UTC, utc(2027, 3, 5, 4, 0)},
		{"a nil location is UTC", nightly, utc(2027, 3, 1, 4, 0), utc(2027, 3, 1, 5, 0), nil, utc(2027, 3, 2, 4, 0)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := nextRun(tc.when, tc.last, tc.now, tc.loc)
			if err != nil {
				t.Fatal(err)
			}
			if !got.Equal(tc.want) {
				t.Errorf("nextRun = %s, want %s", got.UTC(), tc.want)
			}
		})
	}
}

func TestNextRun_RejectsABadWhen(t *testing.T) {
	for name, w := range map[string]When{
		"no cadence":            {At: "04:00"},
		"hourly is not offered": {Every: "hour", At: "04:00"},
		"no time":               {Every: "day"},
		"seconds":               {Every: "day", At: "04:00:30"},
		"hour out of range":     {Every: "day", At: "24:00"},
		"unknown day":           {Every: "day", At: "04:00", Days: []string{"someday"}},
		"week without a day":    {Every: "week", At: "04:00"},
		"week with two days":    {Every: "week", At: "04:00", Days: []string{"mon", "tue"}},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := nextRun(w, time.Time{}, utc(2027, 3, 1, 0, 0), time.UTC); err == nil {
				t.Error("want an error")
			}
		})
	}
}

// due is called with an untrusted clock, so these pin what a jump may and may
// not cause: one run, never a burst, never a run for a clock that went back.
func TestDue_ClockJumps(t *testing.T) {
	loc := mustLoc(t, "Europe/Bucharest")
	last := utc(2027, 3, 1, 2, 0)
	long := utc(2027, 1, 1, 0, 0) // started long ago: settled
	isDue := func(last, now time.Time) bool {
		t.Helper()
		got, err := due(nightly, last, now, loc, nil, long)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}

	if isDue(last, last.Add(-24*time.Hour)) {
		t.Error("due after the clock stepped back")
	}
	if isDue(last, utc(2027, 3, 2, 1, 59)) {
		t.Error("due a minute before 04:00")
	}
	if !isDue(last, utc(2027, 3, 2, 2, 0)) {
		t.Error("not due at 04:00")
	}

	jumped := utc(2027, 4, 15, 9, 0)
	if !isDue(last, jumped) {
		t.Fatal("a forward jump of six weeks is one overdue run")
	}
	if isDue(jumped, jumped.Add(time.Minute)) {
		t.Error("due again right after the one catch-up run: a burst")
	}
}

func TestDue_ThreeNightOutageIsOneRun(t *testing.T) {
	last := utc(2027, 3, 1, 2, 0)
	outageEnd := utc(2027, 3, 4, 8, 0)
	long := utc(2027, 3, 1, 0, 0)
	if d, _ := due(nightly, last, outageEnd, time.UTC, nil, long); !d {
		t.Fatal("not due after three missed nights")
	}
	ranAt := outageEnd.Add(10 * time.Minute)
	if d, _ := due(nightly, ranAt, ranAt.Add(time.Hour), time.UTC, nil, long); d {
		t.Error("the other two missed nights are still due")
	}
	if d, _ := due(nightly, ranAt, utc(2027, 3, 5, 4, 0), time.UTC, nil, long); !d {
		t.Error("tomorrow's run did not come back")
	}
}

func TestDue_WaitsForSettle(t *testing.T) {
	last := utc(2027, 3, 1, 2, 0)
	now := utc(2027, 3, 4, 8, 0)
	ago := func(m int) time.Time { return now.Add(-time.Duration(m) * time.Minute) }
	restarting := map[string]VMState{"web": {Attempts: 2}}

	tests := []struct {
		name   string
		states map[string]VMState
		since  time.Time
		want   bool
	}{
		{"a VM is still restarting", restarting, ago(10), false},
		{"nothing is restarting but 5 minutes have not passed", nil, ago(4), false},
		{"nothing is restarting and 5 minutes have passed", nil, ago(6), true},
		{"a VM is still restarting but 15 minutes have passed", restarting, ago(16), true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := due(nightly, last, now, time.UTC, tc.states, tc.since)
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Errorf("due = %v, want %v", got, tc.want)
			}
		})
	}

	if got, _ := due(nightly, utc(2027, 3, 4, 4, 0), now, time.UTC, nil, ago(60)); got {
		t.Error("settled, but not due: a settled box must not run early")
	}
}

func TestSettled(t *testing.T) {
	since := utc(2027, 3, 4, 8, 0)
	after := func(m int) time.Time { return since.Add(time.Duration(m) * time.Minute) }
	tests := []struct {
		name   string
		states map[string]VMState
		now    time.Time
		want   bool
	}{
		{"never before 5 minutes, even with nothing to wait for", nil, after(4), false},
		{"exactly 5 minutes", nil, after(5), true},
		{"a VM mid-restart holds it", map[string]VMState{"a": {Attempts: 1}}, after(14), false},
		{"until 15 minutes whatever the VMs say", map[string]VMState{"a": {Attempts: 1}}, after(15), true},
		{"a VM that gave up will not come back, so it does not hold it", map[string]VMState{"a": {Attempts: 6, GaveUp: true}}, after(5), true},
		{"nor a VM with no domain to restart", map[string]VMState{"a": {Attempts: 1, Degraded: true}}, after(5), true},
		{"one restarting VM among settled ones holds it", map[string]VMState{
			"a": {GaveUp: true}, "b": {Attempts: 2}, "c": {Degraded: true},
		}, after(10), false},
		{"a state with no attempts is a VM that has recovered", map[string]VMState{"a": {}}, after(5), true},
		{"the clock went back: not settled", nil, after(-1), false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := settled(tc.states, since, tc.now); got != tc.want {
				t.Errorf("settled = %v, want %v", got, tc.want)
			}
		})
	}
}

// A run recorded while the clock read 2035 must not hold the schedule for
// years once the clock is corrected.
func TestNextRun_LastRunInTheFuture(t *testing.T) {
	now := utc(2027, 3, 2, 5, 0)
	last := utc(2035, 1, 1, 0, 0)
	next, err := nextRun(nightly, last, now, time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	if want := utc(2027, 3, 3, 4, 0); !next.Equal(want) {
		t.Errorf("next = %v, want %v", next, want)
	}
	// The record is untrustworthy, so it is not due yet; once the caller
	// stores the corrected time in its place the next night's run is.
	long := utc(2027, 1, 1, 0, 0)
	if d, _ := due(nightly, last, now, time.UTC, nil, long); d {
		t.Error("due the moment a future-dated record was seen")
	}
	if d, _ := due(nightly, now, utc(2027, 3, 3, 4, 0), time.UTC, nil, long); !d {
		t.Error("not due on the first night after the record was corrected")
	}
}

func TestDescribe(t *testing.T) {
	for name, tc := range map[string]struct {
		w    When
		r    Rules
		want string
	}{
		"nightly":         {nightly, Rules{Daily: 7, Weekly: 4, Monthly: 3}, "Every night at 04:00, keep 7 daily, 4 weekly, 3 monthly"},
		"every day named": {When{Every: "day", At: "04:00", Days: []string{"mon", "tue", "wed", "thu", "fri", "sat", "sun"}}, Rules{}, "Every night at 04:00"},
		"weekly":          {When{Every: "week", At: "02:30", Days: []string{"sun"}}, Rules{Weekly: 4}, "Every Sunday at 02:30, keep 4 weekly"},
		"some days":       {When{Every: "day", At: "01:00", Days: []string{"fri", "mon", "wed"}}, Rules{Daily: 2}, "Every Monday, Wednesday and Friday at 01:00, keep 2 daily"},
		"two days":        {When{Every: "day", At: "01:00", Days: []string{"sat", "sun"}}, Rules{}, "Every Saturday and Sunday at 01:00"},
		"not a schedule":  {When{Every: "hour", At: "01:00"}, Rules{}, ""},
	} {
		if got := Describe(tc.w, tc.r); got != tc.want {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
}
