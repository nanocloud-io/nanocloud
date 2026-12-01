package backup

import (
	"errors"
	"sort"
	"strings"
	"unicode"
)

// ErrPolicyUnknown means the subject has no schedule.
var ErrPolicyUnknown = errors.New("backup: that subject has no schedule")

// PolicyRefused says why a schedule cannot be saved, in words for the person
// who wrote it.
type PolicyRefused struct{ Reason string }

func (e PolicyRefused) Error() string { return e.Reason }

// PolicyView is a schedule as the API reports it.
type PolicyView struct {
	// Subject is "<kind>/<name>".
	Subject string `json:"subject"`
	Policy
	Sentence string `json:"sentence"`
}

// Validate reports why p cannot be scheduled, as a sentence. Whether its
// destination can be used is the catalog's to say.
func (p Policy) Validate() error {
	for _, err := range []error{p.When.Validate(), p.Keep.Validate()} {
		if err != nil {
			_, msg, _ := strings.Cut(err.Error(), ": ")
			r := []rune(msg)
			if len(r) == 0 { // an error text with no "prefix: " part
				r = []rune("That schedule cannot be saved")
			}
			r[0] = unicode.ToUpper(r[0])
			return PolicyRefused{Reason: string(r) + "."}
		}
	}
	return nil
}

func policyView(key string, p Policy) PolicyView {
	return PolicyView{Subject: key, Policy: p, Sentence: Describe(p.When, p.Keep)}
}

// Policies lists every schedule, by subject.
func (c *Catalog) Policies() ([]PolicyView, error) {
	st, err := c.cfg.Store.Load()
	if err != nil {
		return nil, err
	}
	out := make([]PolicyView, 0, len(st.Policies))
	for k, p := range st.Policies {
		out = append(out, policyView(k, p))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Subject < out[j].Subject })
	return out, nil
}

// Proposed is the schedule a new database is offered: nightly at 04:00, which
// avoids the hour clocks change in most zones, keeping a week of nights and
// then thinning out. It saves nothing; whoever creates the service must send
// it back for it to take effect.
func Proposed() Policy {
	return Policy{Enabled: true, When: When{Every: "day", At: "04:00"}, Destination: ThisDisk,
		Keep: Rules{Daily: 7, Weekly: 4, Monthly: 3}}
}

// CheckPolicy reports why SetPolicy would refuse p, without saving it. A caller
// that must not start something it cannot then schedule asks first.
func (c *Catalog) CheckPolicy(kind, name string, p Policy) error {
	if err := checkPolicyShape(kind, name, p); err != nil {
		return err
	}
	st, err := c.cfg.Store.Load()
	if err != nil {
		return err
	}
	return c.usable(st, p.Destination)
}

func checkPolicyShape(kind, name string, p Policy) error {
	if err := CheckName(kind, name); err != nil {
		return PolicyRefused{Reason: "That is not a valid " + kind + " name."}
	}
	if kind == "vm" {
		return PolicyRefused{Reason: "VM backups are not available in this version yet."}
	}
	return p.Validate()
}

// SetPolicy saves p as the schedule for a subject, replacing any it had. The
// destination is looked up under the same lock that removing one takes, so a
// schedule cannot be saved onto a destination that is going away.
func (c *Catalog) SetPolicy(kind, name string, p Policy) (PolicyView, error) {
	if err := checkPolicyShape(kind, name, p); err != nil {
		return PolicyView{}, err
	}
	key := kind + "/" + name
	err := c.cfg.Store.Update(func(st *State) error {
		if err := c.usable(*st, p.Destination); err != nil {
			return err
		}
		if st.Policies == nil {
			st.Policies = map[string]Policy{}
		}
		st.Policies[key] = p
		return nil
	})
	if err != nil {
		return PolicyView{}, err
	}
	return policyView(key, p), nil
}

// usable reports whether dest names a destination that can be built now.
func (c *Catalog) usable(st State, dest string) error {
	rec, ok := st.Destinations[dest]
	switch {
	case dest == ThisDisk:
		return nil
	case !ok:
		return PolicyRefused{Reason: "There is no destination with that name."}
	}
	_, err := c.build(rec)
	return err
}

// RemovePolicy drops a subject's schedule. Its backups stay.
func (c *Catalog) RemovePolicy(kind, name string) error {
	key := kind + "/" + name
	return c.cfg.Store.Update(func(st *State) error {
		if _, ok := st.Policies[key]; !ok {
			return ErrPolicyUnknown
		}
		delete(st.Policies, key)
		return nil
	})
}

// Forget drops what the box holds about a subject that was deleted, other than
// its backups: the schedule, how its last runs went, and the restore to undo.
// A subject made later under the same name is a different machine and must not
// inherit them.
func (c *Catalog) Forget(kind, name string) error {
	key := kind + "/" + name
	return c.cfg.Store.Update(func(st *State) error {
		delete(st.Policies, key)
		delete(st.Status, key)
		delete(st.Undo, key)
		return nil
	})
}

// PausePolicy pauses or resumes a subject's schedule without touching the rest of it.
func (c *Catalog) PausePolicy(kind, name string, paused bool) (PolicyView, error) {
	key := kind + "/" + name
	var out PolicyView
	err := c.cfg.Store.Update(func(st *State) error {
		p, ok := st.Policies[key]
		if !ok {
			return ErrPolicyUnknown
		}
		p.Paused = paused
		st.Policies[key] = p
		out = policyView(key, p)
		return nil
	})
	return out, err
}
