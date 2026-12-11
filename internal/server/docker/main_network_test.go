package docker

import (
	"context"
	"strings"
	"testing"
)

func TestEnsureControlNetworkCreatesEncryptedOverlay(t *testing.T) {
	t.Parallel()
	r := newFakeRunner()
	c := NewWithRunner(r)

	if err := c.EnsureControlNetwork(context.Background()); err != nil {
		t.Fatalf("EnsureControlNetwork: %v", err)
	}
	args := r.lastCall().Args
	for _, want := range [][]string{
		{"network", "create"},
		{"--driver", "overlay"},
		{"--opt", "encrypted"},
		{"--label", "cobalt.network=control"},
	} {
		if !argSequence(args, want...) {
			t.Errorf("missing %v in %v", want, args)
		}
	}
	if !argHas(args, "--attachable") || args[len(args)-1] != ControlNetworkName {
		t.Errorf("control network args: %v", args)
	}
}

func TestEnsureControlNetworkExistingValidIsNoOp(t *testing.T) {
	t.Parallel()
	r := newFakeRunner()
	r.answerStdout("network inspect", `{"Name":"cobalt-control","Driver":"overlay","Scope":"swarm","Attachable":true,"Options":{"encrypted":""},"Labels":{"cobalt.network":"control"}}`)
	c := NewWithRunner(r)

	if err := c.EnsureControlNetwork(context.Background()); err != nil {
		t.Fatalf("EnsureControlNetwork: %v", err)
	}
	if r.callCount() != 1 {
		t.Fatalf("calls=%d, want inspect only", r.callCount())
	}
}

func TestEnsureControlNetworkRejectsUnencryptedCollision(t *testing.T) {
	t.Parallel()
	r := newFakeRunner()
	r.answerStdout("network inspect", `{"Name":"cobalt-control","Driver":"overlay","Scope":"swarm","Attachable":true,"Options":{},"Labels":{"cobalt.network":"control"}}`)
	c := NewWithRunner(r)

	err := c.EnsureControlNetwork(context.Background())
	if err == nil || !strings.Contains(err.Error(), "without overlay encryption") {
		t.Fatalf("got %v, want encryption error", err)
	}
	if r.callCount() != 1 {
		t.Fatalf("invalid existing network was mutated: %+v", r.calls)
	}
}

func TestEnsureSecureMainNetworkRejectsLegacyUnencryptedOverlay(t *testing.T) {
	t.Parallel()
	r := newFakeRunner()
	r.answerStdout("network inspect", `{"Name":"cobalt-main","Driver":"overlay","Scope":"swarm","Attachable":true,"Options":{},"Labels":{"cobalt.network":"main"}}`)
	c := NewWithRunner(r)

	err := c.EnsureSecureMainNetwork(context.Background())
	if err == nil || !strings.Contains(err.Error(), "without overlay encryption") {
		t.Fatalf("got %v, want encryption error", err)
	}
	if r.callCount() != 1 {
		t.Fatalf("legacy network was mutated: %+v", r.calls)
	}
}
