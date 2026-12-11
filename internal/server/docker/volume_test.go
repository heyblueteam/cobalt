package docker

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestCreateVolume_IdempotentWhenExists(t *testing.T) {
	t.Parallel()
	r := newFakeRunner()
	r.answerStdout("volume ls", "cobalt-volume-7-data\n")
	c := NewWithRunner(r)
	if err := c.CreateVolume(context.Background(), 7, "api", "data"); err != nil {
		t.Fatalf("CreateVolume: %v", err)
	}
	// Should NOT have called `volume create` — only `volume ls`.
	for _, call := range r.calls {
		if argSequence(call.Args, "volume", "create") {
			t.Errorf("volume create called when volume exists: %v", call.Args)
		}
	}
}

func TestCreateVolume_CreatesIfMissing(t *testing.T) {
	t.Parallel()
	r := newFakeRunner()
	r.answerStdout("volume ls", "")
	c := NewWithRunner(r)
	if err := c.CreateVolume(context.Background(), 7, "api", "data"); err != nil {
		t.Fatalf("CreateVolume: %v", err)
	}
	last := r.lastCall().Args
	if !argSequence(last, "volume", "create") {
		t.Errorf("expected volume create call: %v", last)
	}
	if last[len(last)-1] != "cobalt-volume-7-data" {
		t.Errorf("name: %q", last[len(last)-1])
	}
	for _, want := range []string{"cobalt.project.id=7", "cobalt.project.name=api"} {
		if !argHas(last, want) {
			t.Errorf("missing label %q", want)
		}
	}
}

func TestListVolumesForProject(t *testing.T) {
	t.Parallel()
	r := newFakeRunner()
	r.answerStdout("volume ls", strings.Join([]string{
		"cobalt-volume-7-data",
		"cobalt-volume-7-router-state",
		"cobalt-volume-7-router-static",
		"cobalt-volume-7-router-state-backup",
		"",
	}, "\n"))
	r.answerStdout(
		"volume inspect --format {{json .}} cobalt-volume-7-router-state",
		`{"Name":"cobalt-volume-7-router-state","Labels":{"cobalt.project.id":"7","cobalt.router.resource":"state-volume"}}`,
	)
	r.answerStdout(
		"volume inspect --format {{json .}} cobalt-volume-7-router-static",
		`{"Name":"cobalt-volume-7-router-static","Labels":{"cobalt.project.id":"7","cobalt.router.resource":"static-volume"}}`,
	)
	c := NewWithRunner(r)
	vols, err := c.ListVolumesForProject(context.Background(), 7)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(vols) != 2 || vols[0] != "cobalt-volume-7-data" || vols[1] != "cobalt-volume-7-router-state-backup" {
		t.Errorf("got %v", vols)
	}
	args := r.calls[0].Args
	// Filter by name prefix (canonical) rather than label — see
	// ListVolumesForProject's docstring for why labels are
	// unreliable for this query.
	if !argSequence(args, "--filter", "name=cobalt-volume-7-") {
		t.Errorf("filter args: %v", args)
	}
}

func TestIsInternalRouterVolumeUsesExactCanonicalNameAndLabels(t *testing.T) {
	t.Parallel()

	t.Run("owned internal volume", func(t *testing.T) {
		r := newFakeRunner()
		r.answerStdout("volume inspect", `{"Name":"cobalt-volume-7-router-state","Labels":{"cobalt.project.id":"7","cobalt.router.resource":"state-volume"}}`)
		c := NewWithRunner(r)
		internal, err := c.IsInternalRouterVolume(context.Background(), 7, RouterStateVolumeName(7))
		if err != nil || !internal {
			t.Fatalf("IsInternalRouterVolume = %v, %v; want true, nil", internal, err)
		}
	})

	t.Run("similar user volume name", func(t *testing.T) {
		r := newFakeRunner()
		c := NewWithRunner(r)
		internal, err := c.IsInternalRouterVolume(context.Background(), 7, VolumeName(7, "router-state-backup"))
		if err != nil || internal {
			t.Fatalf("IsInternalRouterVolume = %v, %v; want false, nil", internal, err)
		}
		if r.callCount() != 0 {
			t.Fatalf("non-canonical name was inspected: %+v", r.calls)
		}
	})

	t.Run("wrong ownership", func(t *testing.T) {
		r := newFakeRunner()
		r.answerStdout("volume inspect", `{"Name":"cobalt-volume-7-router-static","Labels":{"cobalt.project.id":"8","cobalt.router.resource":"static-volume"}}`)
		c := NewWithRunner(r)
		internal, err := c.IsInternalRouterVolume(context.Background(), 7, RouterStaticVolumeName(7))
		if err == nil || internal {
			t.Fatalf("IsInternalRouterVolume = %v, %v; want false, ownership error", internal, err)
		}
	})
}

func TestExportVolume(t *testing.T) {
	t.Parallel()
	r := newFakeRunner()
	r.answerStdout("run --rm --mount type=volume,source=cobalt-volume-7-data,destination=/data",
		"<tar-bytes>\n")
	c := NewWithRunner(r)
	var buf bytes.Buffer
	if err := c.ExportVolume(context.Background(), "cobalt-volume-7-data", &buf); err != nil {
		t.Fatalf("ExportVolume: %v", err)
	}
	if !bytes.Contains(buf.Bytes(), []byte("<tar-bytes>")) {
		t.Errorf("output: %q", buf.String())
	}
	args := r.lastCall().Args
	for _, w := range []string{"run", "--rm", "tar", "-cf", "-"} {
		if !argHas(args, w) {
			t.Errorf("missing %q in %v", w, args)
		}
	}
}

func TestEnsureRouterVolumesCreatesIDKeyedLabeledVolumes(t *testing.T) {
	t.Parallel()
	r := newFakeRunner()
	c := NewWithRunner(r)

	if err := c.EnsureRouterVolumes(context.Background(), 7); err != nil {
		t.Fatalf("EnsureRouterVolumes: %v", err)
	}
	if len(r.calls) != 4 {
		t.Fatalf("calls = %d, want two inspect/create pairs: %+v", len(r.calls), r.calls)
	}
	for _, want := range []struct {
		name, resource string
	}{
		{"cobalt-volume-7-router-state", "state-volume"},
		{"cobalt-volume-7-router-static", "static-volume"},
	} {
		var create []string
		for _, call := range r.calls {
			if argSequence(call.Args, "volume", "create") && call.Args[len(call.Args)-1] == want.name {
				create = call.Args
			}
		}
		if create == nil {
			t.Errorf("no create call for %s", want.name)
			continue
		}
		if !argSequence(create, "--label", "cobalt.project.id=7") ||
			!argSequence(create, "--label", "cobalt.router.resource="+want.resource) {
			t.Errorf("labels for %s: %v", want.name, create)
		}
	}
}

func TestEnsureRouterVolumeExistingIsNoOp(t *testing.T) {
	t.Parallel()
	r := newFakeRunner()
	r.answerStdout("volume inspect", `{"Name":"cobalt-volume-7-router-state","Labels":{"cobalt.project.id":"7","cobalt.router.resource":"state-volume"}}`)
	c := NewWithRunner(r)

	if err := c.EnsureRouterStateVolume(context.Background(), 7); err != nil {
		t.Fatalf("EnsureRouterStateVolume: %v", err)
	}
	if r.callCount() != 1 {
		t.Fatalf("calls = %d, want inspect only", r.callCount())
	}
}

func TestEnsureRouterVolumeRejectsWrongOwner(t *testing.T) {
	t.Parallel()
	r := newFakeRunner()
	r.answerStdout("volume inspect", `{"Name":"cobalt-volume-7-router-state","Labels":{"cobalt.project.id":"8","cobalt.router.resource":"state-volume"}}`)
	c := NewWithRunner(r)

	err := c.EnsureRouterStateVolume(context.Background(), 7)
	if err == nil || !strings.Contains(err.Error(), "ownership mismatch") {
		t.Fatalf("got %v, want ownership mismatch", err)
	}
	if r.callCount() != 1 {
		t.Fatalf("wrong-owner ensure mutated docker: %+v", r.calls)
	}
}

func TestRemoveRouterVolumeIsOwnedAndIdempotent(t *testing.T) {
	t.Parallel()
	r := newFakeRunner()
	r.answerStdout("volume inspect", `{"Name":"cobalt-volume-7-router-static","Labels":{"cobalt.project.id":"7","cobalt.router.resource":"static-volume"}}`)
	c := NewWithRunner(r)

	if err := c.RemoveRouterStaticVolume(context.Background(), 7); err != nil {
		t.Fatalf("RemoveRouterStaticVolume: %v", err)
	}
	if !argSequence(r.lastCall().Args, "volume", "rm", "cobalt-volume-7-router-static") {
		t.Fatalf("remove args: %v", r.lastCall().Args)
	}
}

func TestRemoveRouterVolumesBoundsMountReleaseWait(t *testing.T) {
	t.Parallel()
	r := newFakeRunner()
	r.answerStdout("volume inspect", `{"Name":"cobalt-volume-7-router-state","Labels":{"cobalt.project.id":"7","cobalt.router.resource":"state-volume"}}`)
	r.answerErr("volume rm", staticErr("Error response from daemon: remove cobalt-volume-7-router-state: volume is in use - [task]"))
	c := NewWithRunner(r)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()

	err := c.RemoveRouterVolumes(ctx, 7)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("RemoveRouterVolumes error = %v, want context deadline", err)
	}
	if !strings.Contains(err.Error(), "mount release") {
		t.Fatalf("RemoveRouterVolumes error = %v, want mount release context", err)
	}
}

func TestRemoveRouterStaticKeyUsesValidatedCanonicalPath(t *testing.T) {
	t.Parallel()
	r := newFakeRunner()
	r.answerStdout("volume inspect", `{"Name":"cobalt-volume-7-router-static","Labels":{"cobalt.project.id":"7","cobalt.router.resource":"static-volume"}}`)
	c := NewWithRunner(r)

	if err := c.RemoveRouterStaticKey(context.Background(), 7, 101, "cobalt:v2"); err != nil {
		t.Fatalf("RemoveRouterStaticKey: %v", err)
	}
	args := r.lastCall().Args
	if args[len(args)-1] != "projects/7/deployments/101" || !argSequence(args, "--mount", "type=volume,source=cobalt-volume-7-router-static,destination=/cobalt/router-static-stage") {
		t.Fatalf("remove helper args: %v", args)
	}
}

func TestPrepareRouterVolumesInitializesNonRootOwnership(t *testing.T) {
	t.Parallel()
	r := newFakeRunner()
	c := NewWithRunner(r)

	if err := c.PrepareRouterVolumes(context.Background(), 7, "cobalt:v2"); err != nil {
		t.Fatalf("PrepareRouterVolumes: %v", err)
	}
	owners := map[string]int{}
	for _, call := range r.calls {
		if !argSequence(call.Args, "run", "--rm", "--user", "0:0", "--entrypoint", "/bin/chown") {
			continue
		}
		if !argHas(call.Args, "/volume", "cobalt:v2") {
			t.Errorf("chown helper args: %v", call.Args)
		}
		owners[call.Args[len(call.Args)-2]]++
		if argHas(call.Args, "--env") || strings.Contains(strings.Join(call.Args, " "), "/var/run/docker.sock") {
			t.Errorf("chown helper has forbidden access: %v", call.Args)
		}
	}
	if owners[RouterUser] != 1 || owners["0:0"] != 1 {
		t.Fatalf("chown owners=%v, want state=%s and static=0:0", owners, RouterUser)
	}
}

func TestStageRouterStaticArchiveUsesCanonicalKeyAndConfiguredImage(t *testing.T) {
	t.Parallel()
	r := newFakeRunner()
	c := NewWithRunner(r)

	if err := c.StageRouterStaticArchive(
		context.Background(), 7, 101, "cobalt:v2", strings.NewReader("tar-data"),
	); err != nil {
		t.Fatalf("StageRouterStaticArchive: %v", err)
	}
	args := r.lastCall().Args
	if !argSequence(args, "run", "--rm", "-i", "--user", "0:0", "--entrypoint", "/bin/sh") {
		t.Fatalf("helper argv prefix: %v", args)
	}
	if !argSequence(args,
		"--mount", "type=volume,source=cobalt-volume-7-router-static,destination=/cobalt/router-static-stage",
		"--workdir", "/cobalt/router-static-stage",
	) {
		t.Errorf("helper mount argv: %v", args)
	}
	if !argHas(args, "cobalt:v2", "projects/7/deployments/101") {
		t.Errorf("helper image/key argv: %v", args)
	}
	if strings.Contains(strings.Join(args, " "), "busybox") {
		t.Errorf("helper used a floating image: %v", args)
	}
	if !strings.Contains(strings.Join(args, " "), `trap cleanup 0 1 2 15`) {
		t.Errorf("helper lacks failed-staging cleanup: %v", args)
	}
}

func TestRunRouterStaticGeneratorMountsOnlyDeploymentSubpath(t *testing.T) {
	t.Parallel()
	r := newFakeRunner()
	c := NewWithRunner(r)

	opts := RunOpts{
		ProjectID: 7, ProjectName: "site", ServiceName: "web", DeploymentNumber: 4,
		ContainerName: "site-4-web-gen", Image: "site-generator:v4",
		Command:  []string{"sh", "-c", "build"},
		EnvVars:  map[string]string{"NODE_ENV": "production"},
		Networks: []string{MainNetworkName},
	}
	if err := c.RunRouterStaticGenerator(context.Background(), 7, 101, opts); err != nil {
		t.Fatalf("RunRouterStaticGenerator: %v", err)
	}
	args := r.lastCall().Args
	wantMount := "type=volume,source=cobalt-volume-7-router-static,destination=/output,volume-subpath=projects/7/deployments/101.staging"
	if !argSequence(args, "--mount", wantMount, "--workdir", "/output") {
		t.Fatalf("generator target argv: %v", args)
	}
	if !argSequence(args, "site-generator:v4", "sh", "-c", "build") {
		t.Errorf("generator command argv: %v", args)
	}
	if strings.Contains(strings.Join(args, " "), "destination=/cobalt/router-static-stage") {
		t.Errorf("generator received the router volume root: %v", args)
	}
}

func TestRouterStaticGeneratorPrepareAndPublishUseConfiguredHelperImage(t *testing.T) {
	t.Parallel()
	r := newFakeRunner()
	c := NewWithRunner(r)

	if err := c.PrepareRouterStaticStaging(context.Background(), 7, 101, "cobalt:v2"); err != nil {
		t.Fatalf("PrepareRouterStaticStaging: %v", err)
	}
	r.answerStdout("volume inspect", `{"Name":"cobalt-volume-7-router-static","Labels":{"cobalt.project.id":"7","cobalt.router.resource":"static-volume"}}`)
	if err := c.PublishRouterStaticStaging(context.Background(), 7, 101, "cobalt:v2"); err != nil {
		t.Fatalf("PublishRouterStaticStaging: %v", err)
	}

	var helpers int
	for _, call := range r.calls {
		joined := strings.Join(call.Args, " ")
		if !strings.Contains(joined, "--entrypoint /bin/sh") {
			continue
		}
		helpers++
		if !argHas(call.Args, "cobalt:v2", "projects/7/deployments/101") {
			t.Errorf("helper image/key argv: %v", call.Args)
		}
		if strings.Contains(joined, "busybox") {
			t.Errorf("helper used a floating image: %v", call.Args)
		}
	}
	if helpers != 2 {
		t.Fatalf("helper calls = %d, want prepare and publish: %+v", helpers, r.calls)
	}
	if !strings.Contains(strings.Join(r.lastCall().Args, " "), `find "$staging" -xdev ! -type d ! -type f`) {
		t.Errorf("publish helper does not reject links/special files: %v", r.lastCall().Args)
	}
}
