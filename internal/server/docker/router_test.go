package docker

import (
	"context"
	"strings"
	"testing"
)

func testRouterServiceOpts() RouterServiceOpts {
	return RouterServiceOpts{
		ProjectID:         7,
		Image:             "ghcr.io/heyblueteam/cobalt:v2",
		ControlSecretName: RouterControlSecretName(7, 2),
		DataSecretName:    RouterDataSecretName(7, 3),
		Args:              []string{"--control-url", "http://cobalt:8081"},
	}
}

func TestEnsureRouterServiceCreatesHardenedStableService(t *testing.T) {
	t.Parallel()
	r := newFakeRunner()
	c := NewWithRunner(r)

	if err := c.EnsureRouterService(context.Background(), testRouterServiceOpts()); err != nil {
		t.Fatalf("EnsureRouterService: %v", err)
	}
	if r.callCount() != 8 {
		t.Fatalf("calls=%d, want service inspect, volume prepare, and create: %+v", r.callCount(), r.calls)
	}
	args := r.lastCall().Args
	for _, sequence := range [][]string{
		{"service", "create"},
		{"--name", "cobalt-router-7"},
		{"--label", "cobalt.project.id=7"},
		{"--label", "cobalt.router.resource=service"},
		{"--container-label", "cobalt.project.id=7"},
		{"--replicas", "1"},
		{"--endpoint-mode", "vip"},
		{"--network", "name=cobalt-main,alias=cobalt-router-7"},
		{"--network", "name=cobalt-control,alias=cobalt-router-7"},
		{"--mount", "type=volume,source=cobalt-volume-7-router-state,destination=/cobalt/router/state"},
		{"--mount", "type=volume,source=cobalt-volume-7-router-static,destination=/cobalt/router/static"},
		{"--secret", "source=cobalt-router-7-control-v2,target=router-control-token,uid=65532,gid=65532,mode=0400"},
		{"--secret", "source=cobalt-router-7-data-v3,target=router-data-token,uid=65532,gid=65532,mode=0400"},
		{"--user", "65532:65532"},
		{"--cap-drop", "ALL"},
		{"--limit-memory", "128M"},
		{"--reserve-memory", "16M"},
		{"--restart-condition", "any"},
		{"--update-order", "start-first"},
		{"--rollback-order", "start-first"},
		{"--stop-grace-period", "2m"},
		{"--health-cmd", "curl --fail --silent http://127.0.0.1:8081/readyz"},
		{"--health-timeout", "2s"},
		{"--entrypoint", "/usr/bin/setpriv"},
	} {
		if !argSequence(args, sequence...) {
			t.Errorf("missing sequence %v\nargs: %v", sequence, args)
		}
	}
	for _, flag := range []string{"--read-only", "--init", "--with-registry-auth"} {
		if !argHas(args, flag) {
			t.Errorf("missing %s in %v", flag, args)
		}
	}
	wantTail := []string{
		"ghcr.io/heyblueteam/cobalt:v2",
		"--no-new-privs",
		"--",
		"/usr/local/bin/cobalt",
		"router",
		"--project-id", "7",
		"--addr", "0.0.0.0:8080",
		"--health-addr", "127.0.0.1:8081",
		"--state", "/cobalt/router/state/state.json",
		"--static-root", "/cobalt/router/static",
		"--control-token-file", "/run/secrets/router-control-token",
		"--data-token-file", "/run/secrets/router-data-token",
		"--control-url", "http://cobalt:8081",
		"--shutdown-timeout", "1m55s",
	}
	if !equalStrings(args[len(args)-len(wantTail):], wantTail) {
		t.Errorf("command tail=%v, want %v", args[len(args)-len(wantTail):], wantTail)
	}
	for _, forbidden := range []string{"--env", "/var/run/docker.sock"} {
		if argHas(args, forbidden) || strings.Contains(strings.Join(args, " "), forbidden) {
			t.Errorf("router service must not include %q: %v", forbidden, args)
		}
	}
	var chowns int
	for _, call := range r.calls {
		if argSequence(call.Args, "run", "--rm", "--user", "0:0", "--entrypoint", "/bin/chown") {
			chowns++
		}
	}
	if chowns != 2 {
		t.Errorf("volume ownership helper calls=%d, want 2", chowns)
	}
}

func TestEnsureRouterServiceExistingPreservesIdentity(t *testing.T) {
	t.Parallel()
	r := newFakeRunner()
	r.answerStdout("service inspect", routerInspectJSON("ghcr.io/heyblueteam/cobalt:v1", "cobalt-router-7-control-v1", "cobalt-router-7-data-v1"))
	c := NewWithRunner(r)

	if err := c.EnsureRouterService(context.Background(), testRouterServiceOpts()); err != nil {
		t.Fatalf("EnsureRouterService: %v", err)
	}
	if r.callCount() != 1 {
		t.Fatalf("ensure must not mutate existing service: %+v", r.calls)
	}
}

func TestInspectRouterServiceReturnsIDAndVIP(t *testing.T) {
	t.Parallel()
	r := newFakeRunner()
	r.answerStdout("service inspect", routerInspectJSON("image:v1", "cobalt-router-7-control-v1", "cobalt-router-7-data-v1"))
	c := NewWithRunner(r)

	info, exists, err := c.InspectRouterService(context.Background(), 7)
	if err != nil || !exists {
		t.Fatalf("InspectRouterService: exists=%v err=%v", exists, err)
	}
	if info.ID != "stable-service-id" || info.VIP != "10.0.9.12/24" {
		t.Fatalf("info=%+v", info)
	}
}

func TestUpdateRouterServiceIsInPlaceAndIdempotent(t *testing.T) {
	t.Parallel()
	t.Run("changed", func(t *testing.T) {
		r := newFakeRunner()
		r.answerStdout("service inspect", routerInspectJSON("ghcr.io/heyblueteam/cobalt:v1", "cobalt-router-7-control-v1", "cobalt-router-7-data-v1"))
		c := NewWithRunner(r)
		if err := c.UpdateRouterService(context.Background(), testRouterServiceOpts()); err != nil {
			t.Fatalf("UpdateRouterService: %v", err)
		}
		args := r.lastCall().Args
		for _, sequence := range [][]string{
			{"service", "update", "--detach=true"},
			{"--image", "ghcr.io/heyblueteam/cobalt:v2"},
			{"--secret-rm", "cobalt-router-7-control-v1"},
			{"--secret-add", "source=cobalt-router-7-control-v2,target=router-control-token,uid=65532,gid=65532,mode=0400"},
			{"--secret-rm", "cobalt-router-7-data-v1"},
			{"--secret-add", "source=cobalt-router-7-data-v3,target=router-data-token,uid=65532,gid=65532,mode=0400"},
			{"--update-order", "start-first"},
			{"--rollback-order", "start-first"},
			{"--stop-grace-period", "2m"},
			{"--health-cmd", "curl --fail --silent http://127.0.0.1:8081/readyz"},
		} {
			if !argSequence(args, sequence...) {
				t.Errorf("missing %v in %v", sequence, args)
			}
		}
		if args[len(args)-1] != "cobalt-router-7" {
			t.Errorf("service name is not final arg: %v", args)
		}
		for _, call := range r.calls {
			if argSequence(call.Args, "service", "rm") || argSequence(call.Args, "service", "create") {
				t.Fatalf("update replaced stable service: %v", call.Args)
			}
		}
	})

	t.Run("already current", func(t *testing.T) {
		r := newFakeRunner()
		r.answerStdout("service inspect", routerInspectJSON("ghcr.io/heyblueteam/cobalt:v2@sha256:resolved", "cobalt-router-7-control-v2", "cobalt-router-7-data-v3"))
		c := NewWithRunner(r)
		if err := c.UpdateRouterService(context.Background(), testRouterServiceOpts()); err != nil {
			t.Fatalf("UpdateRouterService: %v", err)
		}
		if r.callCount() != 1 {
			t.Fatalf("already-current update mutated service: %+v", r.calls)
		}
	})
}

func TestRemoveRouterServiceChecksOwnership(t *testing.T) {
	t.Parallel()
	t.Run("owned", func(t *testing.T) {
		r := newFakeRunner()
		r.answerStdout("service inspect", routerInspectJSON("image", "cobalt-router-7-control-v1", "cobalt-router-7-data-v1"))
		c := NewWithRunner(r)
		if err := c.RemoveRouterService(context.Background(), 7); err != nil {
			t.Fatalf("RemoveRouterService: %v", err)
		}
		if !argSequence(r.lastCall().Args, "service", "rm", "cobalt-router-7") {
			t.Fatalf("remove args: %v", r.lastCall().Args)
		}
	})

	t.Run("wrong owner", func(t *testing.T) {
		r := newFakeRunner()
		r.answerStdout("service inspect", strings.Replace(routerInspectJSON("image", "a", "b"), `"cobalt.project.id":"7"`, `"cobalt.project.id":"8"`, 1))
		c := NewWithRunner(r)
		if err := c.RemoveRouterService(context.Background(), 7); err == nil {
			t.Fatal("expected ownership error")
		}
		if r.callCount() != 1 {
			t.Fatalf("wrong-owner remove mutated service: %+v", r.calls)
		}
	})
}

func TestRouterServiceRejectsNonCanonicalSecretNames(t *testing.T) {
	t.Parallel()
	r := newFakeRunner()
	c := NewWithRunner(r)
	opts := testRouterServiceOpts()
	opts.DataSecretName = "some-other-project-token"
	if err := c.EnsureRouterService(context.Background(), opts); err == nil {
		t.Fatal("expected validation error")
	}
	if r.callCount() != 0 {
		t.Fatalf("invalid opts reached docker: %+v", r.calls)
	}
}

func routerInspectJSON(image, controlSecret, dataSecret string) string {
	return `{"ID":"stable-service-id","Spec":{"Name":"cobalt-router-7","Labels":{"cobalt.project.id":"7","cobalt.router.resource":"service"},"TaskTemplate":{"ContainerSpec":{"Image":"` + image + `","Command":["/usr/bin/setpriv"],"Args":["--no-new-privs","--","/usr/local/bin/cobalt","router","--project-id","7","--addr","0.0.0.0:8080","--health-addr","127.0.0.1:8081","--state","/cobalt/router/state/state.json","--static-root","/cobalt/router/static","--control-token-file","/run/secrets/router-control-token","--data-token-file","/run/secrets/router-data-token","--control-url","http://cobalt:8081","--shutdown-timeout","1m55s"],"User":"65532:65532","ReadOnly":true,"Init":true,"CapabilityDrop":["ALL"],"Secrets":[{"SecretName":"` + controlSecret + `","File":{"Name":"router-control-token"}},{"SecretName":"` + dataSecret + `","File":{"Name":"router-data-token"}}]}}},"Endpoint":{"VirtualIPs":[{"Addr":"10.0.9.12/24"}]}}`
}
