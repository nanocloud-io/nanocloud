package install

import "testing"

// A daemon pinned to one address answers nowhere else, so the probe install
// and update make after a restart has to dial that address, not loopback.
func TestEndpointFollowsListenAddress(t *testing.T) {
	cases := map[string]struct {
		host        string
		health, web string
	}{
		"every interface":  {"", "https://127.0.0.1:8080/health", ""},
		"unspecified":      {"0.0.0.0", "https://127.0.0.1:8080/health", ""},
		"loopback":         {"127.0.0.1", "https://127.0.0.1:8080/health", "https://localhost:8080"},
		"ipv6 loopback":    {"::1", "https://[::1]:8080/health", "https://localhost:8080"},
		"one lan address":  {"192.168.1.20", "https://192.168.1.20:8080/health", "https://192.168.1.20:8080"},
		"one ipv6 address": {"fd00::5", "https://[fd00::5]:8080/health", "https://[fd00::5]:8080"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			e := endpoint{scheme: "https", port: 8080, host: tc.host}
			if got := e.healthURL(); got != tc.health {
				t.Errorf("healthURL = %q, want %q", got, tc.health)
			}
			got := e.browserURL()
			if tc.web != "" && got != tc.web {
				t.Errorf("browserURL = %q, want %q", got, tc.web)
			}
			// Every interface has no one address to name, so it names the machine.
			if tc.web == "" && !e.anyInterface() || tc.web != "" && e.anyInterface() {
				t.Errorf("anyInterface = %v for host %q", e.anyInterface(), tc.host)
			}
		})
	}
}
