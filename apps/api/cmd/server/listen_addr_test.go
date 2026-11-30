package main

import "testing"

// TestResolveListenAddr pins the listen-address resolution that
// GuardDevNetworkBinding assumes: an unset SIGAP_API_HOST means loopback.
// main() previously bound ":port" (all interfaces) while the guard
// validated a variable nothing read, so the guard was vacuous. These cases
// assert the wiring the guard relies on, including the IPv6 loopback form
// (JoinHostPort brackets it) and whitespace trimming.
func TestResolveListenAddr(t *testing.T) {
	tests := []struct {
		name string
		host string
		port string
		want string
	}{
		{name: "defaults to loopback:8080", host: "", port: "", want: "127.0.0.1:8080"},
		{name: "explicit loopback host", host: "127.0.0.1", port: "", want: "127.0.0.1:8080"},
		{name: "localhost host", host: "localhost", port: "", want: "localhost:8080"},
		{name: "explicit port", host: "", port: "18080", want: "127.0.0.1:18080"},
		{name: "explicit host and port", host: "0.0.0.0", port: "8080", want: "0.0.0.0:8080"},
		{name: "IPv6 loopback is bracketed", host: "::1", port: "8080", want: "[::1]:8080"},
		{name: "whitespace is trimmed", host: "  127.0.0.1  ", port: "  8080 ", want: "127.0.0.1:8080"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("SIGAP_API_HOST", tt.host)
			t.Setenv("SIGAP_API_PORT", tt.port)
			if got := resolveListenAddr(); got != tt.want {
				t.Errorf("resolveListenAddr() = %q, want %q", got, tt.want)
			}
		})
	}
}
