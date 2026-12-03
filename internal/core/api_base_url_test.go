package core

import "testing"

// Links in case notifications fall back to this when the external_url
// setting is empty; it must agree with the host the signed media links use.
func TestAPIBaseURL(t *testing.T) {
	for addr, want := range map[string]string{
		":9997":               "https://localhost:9997",
		"192.168.1.220:9997":  "https://192.168.1.220:9997",
		"nvr.example.net:443": "https://nvr.example.net:443",
		"[::1]:9997":          "https://[::1]:9997",
		"not-an-address":      "https://localhost:9997",
	} {
		if got := apiBaseURL(addr); got != want {
			t.Errorf("apiBaseURL(%q) = %q, want %q", addr, got, want)
		}
	}
}
