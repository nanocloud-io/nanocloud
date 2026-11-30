package backup

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestSecretType_NeverPrints(t *testing.T) {
	const plain = "hunter2-canary"
	s := secret(plain)
	st := State{Keys: map[string]secret{"signing": s}}

	var out []string
	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%d"} {
		out = append(out, fmt.Sprintf(verb, s), fmt.Sprintf(verb, st))
	}
	out = append(out, fmt.Sprint(s), fmt.Sprintln(s))
	for _, v := range []any{s, struct{ K secret }{s}} {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, string(b))
	}
	// Loggers and templates that ask for a Stringer rather than going
	// through fmt must get the redaction too.
	var v any = s
	str, ok := v.(fmt.Stringer)
	if !ok {
		t.Fatal("secret is not a fmt.Stringer")
	}
	out = append(out, str.String())

	hex := fmt.Sprintf("%x", plain)
	for _, o := range out {
		if strings.Contains(o, plain) || strings.Contains(o, hex) || strings.Contains(o, "104 117") {
			t.Errorf("secret leaked: %s", o)
		}
		if !strings.Contains(o, redacted) {
			t.Errorf("output %q does not say %s", o, redacted)
		}
	}
}
