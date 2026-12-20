package backup

import (
	"sort"
	"strings"
	"testing"
	"time"
	_ "time/tzdata" // the Bucharest cases must run on a host with no zoneinfo, not skip
)

var testSubject = Subject{Kind: "service", Name: "db"}

// item builds a good scheduled backup of testSubject started at t.
func item(t time.Time) Item {
	return Item{Subject: testSubject, ID: t.UTC().Format(idLayout) + "-0000", Trigger: "schedule", Good: true}
}

func ids(items []Item) string {
	s := make([]string, len(items))
	for i, it := range items {
		s[i] = it.ID[:len("20261202T0200")]
	}
	sort.Strings(s)
	return strings.Join(s, " ")
}

func retainOne(t *testing.T, items []Item, r Rules, now time.Time, loc *time.Location) (keep, drop []Item) {
	t.Helper()
	return Retain(items, map[Subject]Rules{testSubject: r}, now, loc)
}

func mustLoc(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Skipf("no tzdata for %s: %v", name, err)
	}
	return loc
}

func TestRetention_GFS(t *testing.T) {
	bucharest := mustLoc(t, "Europe/Bucharest")
	d := func(loc *time.Location, month time.Month, day, h, m int) time.Time {
		return time.Date(2026, month, day, h, m, 0, 0, loc)
	}
	utc := time.UTC
	now := d(utc, 12, 10, 12, 0) // a Thursday

	var nightly []Item
	for day := 0; day < 20; day++ {
		nightly = append(nightly, item(d(utc, 12, 10-day, 4, 0)))
	}

	// Spring 2027 in Bucharest: clocks jump at 03:00 on Sunday 28 March, so
	// that Sunday has 23 hours and 00:30 on Monday is still Sunday in UTC.
	spring := func(day, h, m int) time.Time { return time.Date(2027, 3, day, h, m, 0, 0, bucharest) }

	tests := []struct {
		name  string
		items []Item
		rules Rules
		now   time.Time
		loc   *time.Location
		keep  string
	}{
		{"daily keeps one per day", nightly, Rules{Daily: 3}, now, utc,
			"20261208T0400 20261209T0400 20261210T0400"},
		{"daily keeps the newest of a day", []Item{
			item(d(utc, 12, 8, 4, 0)), item(d(utc, 12, 8, 23, 0)), item(d(utc, 12, 7, 4, 0)), item(d(utc, 12, 6, 4, 0)),
		}, Rules{Daily: 2}, now, utc, "20261207T0400 20261208T2300"},
		{"weekly keeps the newest of each ISO week", nightly, Rules{Weekly: 2}, now, utc,
			"20261206T0400 20261210T0400"},
		{"monthly across month ends", []Item{
			item(d(utc, 12, 10, 4, 0)), item(d(utc, 11, 30, 4, 0)), item(d(utc, 11, 2, 4, 0)),
			item(d(utc, 10, 31, 4, 0)), item(d(utc, 10, 1, 4, 0)),
		}, Rules{Monthly: 2}, now, utc, "20261130T0400 20261210T0400"},
		{"months are the box's, not UTC's", []Item{
			item(d(utc, 11, 30, 23, 30)), item(d(utc, 11, 15, 4, 0)), item(d(utc, 10, 15, 4, 0)),
		}, Rules{Monthly: 2}, now, bucharest, "20261115T0400 20261130T2330"},
		{"a day is the box's, across the spring change", []Item{
			item(spring(28, 23, 30)), item(spring(28, 0, 30)), item(spring(27, 12, 0)), item(spring(26, 12, 0)),
		}, Rules{Daily: 2}, spring(30, 12, 0), bucharest, "20270327T1000 20270328T2030"},
		{"a week is the box's, across the spring change", []Item{
			item(spring(29, 0, 30)), item(spring(28, 23, 30)), item(spring(21, 12, 0)),
		}, Rules{Weekly: 2}, spring(31, 12, 0), bucharest, "20270328T2030 20270328T2130"},
		{"a day with no backup does not use up a slot", []Item{
			item(d(utc, 12, 9, 4, 0)), item(d(utc, 12, 3, 4, 0)), item(d(utc, 12, 2, 4, 0)),
		}, Rules{Daily: 2}, now, utc, "20261203T0400 20261209T0400"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			keep, drop := retainOne(t, tc.items, tc.rules, tc.now, tc.loc)
			// The 24 h rule keeps the newest backup of a short fixture, so
			// compare the spelled-out kept set rather than a count.
			if got := ids(keep); got != tc.keep {
				t.Errorf("keep = %s\nwant   %s", got, tc.keep)
			}
			if len(keep)+len(drop) != len(tc.items) {
				t.Errorf("keep+drop = %d, want %d", len(keep)+len(drop), len(tc.items))
			}
		})
	}
}

func TestRetention_NeverDeletesNewestGoodOrAfterFailure(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	ago := func(h int) time.Time { return now.Add(-time.Duration(h) * time.Hour) }
	bad := func(h int) Item { it := item(ago(h)); it.Good = false; return it }
	// Rules{} keeps everything (see Validate), so the smallest valid rules stand in.
	least := Rules{Daily: 1}

	t.Run("newest good survives rules that keep nothing", func(t *testing.T) {
		keep, drop := retainOne(t, []Item{item(ago(100)), item(ago(300)), item(ago(500))}, least, now, time.UTC)
		if len(keep) != 1 || keep[0] != item(ago(100)) || len(drop) != 2 {
			t.Fatalf("keep=%v drop=%v", ids(keep), ids(drop))
		}
	})
	t.Run("anything under 24 h survives", func(t *testing.T) {
		keep, _ := retainOne(t, []Item{item(ago(2)), item(ago(23)), item(ago(25))}, least, now, time.UTC)
		if len(keep) != 2 {
			t.Fatalf("keep = %s, want the 2 h and 23 h backups", ids(keep))
		}
	})
	t.Run("a failed run prunes nothing", func(t *testing.T) {
		items := []Item{bad(1), item(ago(100)), item(ago(300)), item(ago(500))}
		keep, drop := retainOne(t, items, least, now, time.UTC)
		if len(drop) != 0 || len(keep) != len(items) {
			t.Fatalf("drop = %s", ids(drop))
		}
	})
	t.Run("an old failure neither counts nor is deleted", func(t *testing.T) {
		items := []Item{item(ago(30)), bad(60), item(ago(100)), item(ago(300))}
		keep, drop := retainOne(t, items, Rules{Daily: 2}, now, time.UTC)
		if ids(drop) != ids([]Item{item(ago(300))}) || len(keep) != 3 {
			t.Fatalf("keep=%s drop=%s", ids(keep), ids(drop))
		}
	})
}

func TestRetention_BeforeRestoreKeptAndUncounted(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	day := func(d, h int) time.Time { return time.Date(2026, 12, d, h, 0, 0, 0, time.UTC) }
	pre := func(d, h int) Item { it := item(day(d, h)); it.Trigger = TriggerBeforeRestore; return it }

	items := []Item{
		item(day(11, 4)), item(day(10, 4)), item(day(9, 4)), item(day(8, 4)),
		pre(11, 20), pre(9, 20), pre(4, 20),
	}
	keep, drop := retainOne(t, items, Rules{Daily: 2}, now, time.UTC)

	// The 11th's before-restore backup is the newest of its day; counting it
	// would push that night's real backup out of the two daily slots.
	want := ids([]Item{item(day(11, 4)), item(day(10, 4)), pre(11, 20), pre(9, 20)})
	if got := ids(keep); got != want {
		t.Errorf("keep = %s\nwant   %s", got, want)
	}
	if got, w := ids(drop), ids([]Item{item(day(9, 4)), item(day(8, 4)), pre(4, 20)}); got != w {
		t.Errorf("drop = %s\nwant   %s", got, w)
	}
}

func TestRetention_IgnoresSubjectsWithoutPolicy(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	other := Subject{Kind: "vm", Name: "gone"}
	var items []Item
	for h := 100; h < 2000; h += 100 {
		it := item(now.Add(-time.Duration(h) * time.Hour))
		it.Subject = other
		items = append(items, it)
		items = append(items, item(now.Add(-time.Duration(h)*time.Hour)))
	}
	keep, drop := Retain(items, map[Subject]Rules{testSubject: {Daily: 1}}, now, time.UTC)
	for _, it := range drop {
		if it.Subject == other {
			t.Fatalf("pruned %s of a subject with no policy", it.ID)
		}
	}
	var kept int
	for _, it := range keep {
		if it.Subject == other {
			kept++
		}
	}
	if kept != len(items)/2 {
		t.Fatalf("kept %d of %d backups of the unpoliced subject", kept, len(items)/2)
	}
}

func TestRules_Validate(t *testing.T) {
	for r, ok := range map[Rules]bool{
		{}:                                 false,
		{Daily: -1, Weekly: 3}:             false,
		{Daily: 1, Weekly: 0, Monthly: -2}: false,
		{Daily: 1}:                         true,
		{Monthly: 6}:                       true,
	} {
		if err := r.Validate(); (err == nil) != ok {
			t.Errorf("%+v.Validate() = %v, want ok=%v", r, err, ok)
		}
	}
}

// Rules that decoded without their keys say nothing about what to keep, so
// the subject's history must stand.
func TestRetain_InvalidRulesKeepEverything(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	var items []Item
	for day := 0; day < 10; day++ {
		items = append(items, item(time.Date(2026, 12, 10-day, 4, 0, 0, 0, time.UTC)))
	}
	for name, r := range map[string]Rules{"all zero": {}, "negative": {Daily: -3}} {
		keep, drop := retainOne(t, items, r, now, time.UTC)
		if len(drop) != 0 || len(keep) != len(items) {
			t.Errorf("%s: kept %d, dropped %d; want all kept", name, len(keep), len(drop))
		}
	}
}

// An id dated in the future is either a clock that ran ahead or a planted
// name; it must not take the newest slot from real backups.
func TestRetain_IgnoresIDsDatedInTheFuture(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	at := func(day int) Item { return item(time.Date(2026, 12, day, 4, 0, 0, 0, time.UTC)) }
	planted := Item{Subject: testSubject, ID: "99991231T235959Z-abcd", Trigger: "schedule", Good: true}
	items := []Item{planted, at(10), at(9), at(8)}

	keep, drop := retainOne(t, items, Rules{Daily: 2}, now, time.UTC)
	if got := ids(drop); got != "20261208T0400" {
		t.Errorf("dropped %q, want only the third night", got)
	}
	var seen bool
	for _, k := range keep {
		seen = seen || k.ID == planted.ID
	}
	if !seen {
		t.Error("the future-dated backup was pruned; it is not ours to judge")
	}
}
