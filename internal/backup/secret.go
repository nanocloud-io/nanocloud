package backup

import (
	"fmt"
	"io"
)

const redacted = "[redacted]"

// secret is key or credential material. It prints and marshals as
// [redacted] so that no log line, event, error or API response can carry it
// by accident; only the store's file encoding reads the bytes.
//
// fmt skips Format on unexported struct fields and prints their raw bytes,
// so a secret must only ever sit in an exported field.
type secret []byte

func (secret) String() string { return redacted }

// Format covers every verb, including %d and %x, which a Stringer alone
// would leave printing the bytes.
func (secret) Format(f fmt.State, _ rune) {
	_, _ = io.WriteString(f, redacted)
}

// MarshalJSON keeps a secret out of any JSON response that embeds one.
func (secret) MarshalJSON() ([]byte, error) { return []byte(`"` + redacted + `"`), nil }
