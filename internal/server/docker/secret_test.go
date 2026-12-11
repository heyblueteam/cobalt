package docker

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestEnsureRouterSecretCreatesVersionedLabeledSecretOverStdin(t *testing.T) {
	t.Parallel()
	r := newFakeRunner()
	c := NewWithRunner(r)
	token := []byte("data-token-that-must-never-be-an-argument")

	name, err := c.EnsureRouterDataSecret(context.Background(), 7, 3, token)
	if err != nil {
		t.Fatalf("EnsureRouterDataSecret: %v", err)
	}
	if name != "cobalt-router-7-data-v3" {
		t.Fatalf("name = %q", name)
	}
	args := r.lastCall().Args
	for _, want := range []string{
		"secret", "create", "cobalt-router-7-data-v3", "-",
		"cobalt.project.id=7", "cobalt.router.resource=data-secret",
		"cobalt.router.secret.version=3",
	} {
		if !argHas(args, want) {
			t.Errorf("missing %q in %v", want, args)
		}
	}
	joined := strings.Join(args, " ")
	if strings.Contains(joined, string(token)) {
		t.Fatalf("secret payload leaked into argv: %v", args)
	}
	for _, value := range r.lastCall().Env {
		if strings.Contains(value, string(token)) {
			t.Fatal("secret payload leaked into subprocess environment")
		}
	}
}

func TestEnsureRouterSecretExistingIsNoOp(t *testing.T) {
	t.Parallel()
	r := newFakeRunner()
	r.answerStdout("secret inspect", `{"ID":"secret-id","Spec":{"Name":"cobalt-router-7-control-v2","Labels":{"cobalt.project.id":"7","cobalt.router.resource":"control-secret","cobalt.router.secret.version":"2"}},"Version":{"Index":9}}`)
	c := NewWithRunner(r)

	name, err := c.EnsureRouterControlSecret(context.Background(), 7, 2, []byte("not-compared-by-design"))
	if err != nil {
		t.Fatalf("EnsureRouterControlSecret: %v", err)
	}
	if name != "cobalt-router-7-control-v2" || r.callCount() != 1 {
		t.Fatalf("name=%q calls=%d, want inspect-only", name, r.callCount())
	}
}

func TestEnsureRouterSecretRejectsWrongOwner(t *testing.T) {
	t.Parallel()
	r := newFakeRunner()
	r.answerStdout("secret inspect", `{"Spec":{"Name":"cobalt-router-7-data-v1","Labels":{"cobalt.project.id":"99","cobalt.router.resource":"data-secret"}}}`)
	c := NewWithRunner(r)

	_, err := c.EnsureRouterDataSecret(context.Background(), 7, 1, []byte("token"))
	if err == nil || !strings.Contains(err.Error(), "ownership mismatch") {
		t.Fatalf("got %v, want ownership mismatch", err)
	}
	if r.callCount() != 1 {
		t.Fatalf("wrong-owner ensure mutated docker: %+v", r.calls)
	}
}

func TestRemoveRouterSecretOwnedAndMissing(t *testing.T) {
	t.Parallel()
	t.Run("owned", func(t *testing.T) {
		r := newFakeRunner()
		r.answerStdout("secret inspect", `{"Spec":{"Name":"cobalt-router-7-control-v1","Labels":{"cobalt.project.id":"7","cobalt.router.resource":"control-secret"}}}`)
		c := NewWithRunner(r)
		if err := c.RemoveRouterSecret(context.Background(), 7, RouterControlSecret, 1); err != nil {
			t.Fatalf("RemoveRouterSecret: %v", err)
		}
		if !argSequence(r.lastCall().Args, "secret", "rm", "cobalt-router-7-control-v1") {
			t.Fatalf("remove args: %v", r.lastCall().Args)
		}
	})
	t.Run("missing", func(t *testing.T) {
		r := newFakeRunner()
		r.answerErr("secret inspect", errors.New("Error: no such secret"))
		c := NewWithRunner(r)
		if err := c.RemoveRouterSecret(context.Background(), 7, RouterControlSecret, 1); err != nil {
			t.Fatalf("missing remove: %v", err)
		}
		if r.callCount() != 1 {
			t.Fatalf("calls=%d, want inspect only", r.callCount())
		}
	})
}

func TestEnsureRouterSecretValidatesInputBeforeDocker(t *testing.T) {
	t.Parallel()
	r := newFakeRunner()
	c := NewWithRunner(r)
	for _, tc := range []struct {
		projectID int64
		kind      RouterSecretKind
		version   int64
		payload   []byte
	}{
		{0, RouterDataSecret, 1, []byte("x")},
		{1, RouterSecretKind("other"), 1, []byte("x")},
		{1, RouterDataSecret, 0, []byte("x")},
		{1, RouterDataSecret, 1, nil},
	} {
		if _, err := c.EnsureRouterSecret(context.Background(), tc.projectID, tc.kind, tc.version, tc.payload); err == nil {
			t.Errorf("EnsureRouterSecret(%d, %q, %d) unexpectedly succeeded", tc.projectID, tc.kind, tc.version)
		}
	}
	if r.callCount() != 0 {
		t.Fatalf("invalid input reached docker: %+v", r.calls)
	}
}
