package api

import (
	"os"
	"strings"
	"time"
)

// zoneOf names now's time zone and gives its offset from UTC at now. The name
// is the IANA one where the host says it: time.Local is only ever called
// "Local", so it is read from where the host keeps it.
func zoneOf(now time.Time) (name string, offsetSeconds int) {
	abbr, offset := now.Zone()
	if n := now.Location().String(); n != "Local" && n != "" {
		return n, offset
	}
	if tz := strings.TrimPrefix(os.Getenv("TZ"), ":"); tz != "" {
		return tz, offset
	}
	if link, err := os.Readlink("/etc/localtime"); err == nil {
		if _, name, ok := strings.Cut(link, "zoneinfo/"); ok {
			return name, offset
		}
	}
	if b, err := os.ReadFile("/etc/timezone"); err == nil && strings.TrimSpace(string(b)) != "" {
		return strings.TrimSpace(string(b)), offset
	}
	return abbr, offset
}
