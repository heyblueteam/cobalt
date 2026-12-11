package e2e

import (
	"slices"
	"testing"
)

func TestNormalizeOriginAddr(t *testing.T) {
	for _, test := range []struct {
		name string
		raw  string
		want string
	}{
		{name: "IPv4 default port", raw: "192.0.2.10", want: "192.0.2.10:443"},
		{name: "IPv4 explicit port", raw: "192.0.2.10:8443", want: "192.0.2.10:8443"},
		{name: "hostname default port", raw: "origin.example.test", want: "origin.example.test:443"},
		{name: "IPv6 default port", raw: "2001:db8::10", want: "[2001:db8::10]:443"},
		{name: "bracketed IPv6 default port", raw: "[2001:db8::10]", want: "[2001:db8::10]:443"},
		{name: "IPv6 explicit port", raw: "[2001:db8::10]:8443", want: "[2001:db8::10]:8443"},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := normalizeOriginAddr(test.raw)
			if err != nil || got != test.want {
				t.Fatalf("normalizeOriginAddr(%q) = %q, %v; want %q", test.raw, got, err, test.want)
			}
		})
	}
}

func TestNormalizeOriginAddrRejectsInvalidInput(t *testing.T) {
	for _, raw := range []string{
		"",
		"https://192.0.2.10",
		"origin.example.test:",
		"origin.example.test:70000",
		"origin.example.test:https",
		"origin.example.test/path",
	} {
		t.Run(raw, func(t *testing.T) {
			if got, err := normalizeOriginAddr(raw); err == nil {
				t.Fatalf("normalizeOriginAddr(%q) = %q, want error", raw, got)
			}
		})
	}
}

func TestStableRouterEnvRequirements(t *testing.T) {
	env := Env{DomainBase: "e2e.example.test", CommitA: "a"}
	wantMissing := []string{envOriginAddr, envCommitB}
	if got := env.missingStableRouterEnv(); !slices.Equal(got, wantMissing) {
		t.Fatalf("missing stable-router env = %v, want %v", got, wantMissing)
	}

	valid := "0123456789abcdef0123456789abcdef01234567"
	for _, test := range []struct {
		value string
		want  bool
	}{
		{value: valid, want: true},
		{value: valid[:39], want: false},
		{value: "0123456789abcdef0123456789abcdef0123456G", want: false},
	} {
		if got := isFullCommitSHA(test.value); got != test.want {
			t.Errorf("isFullCommitSHA(%q) = %t, want %t", test.value, got, test.want)
		}
	}
}
