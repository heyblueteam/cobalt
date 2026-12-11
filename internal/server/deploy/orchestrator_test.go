package deploy

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/heyblueteam/cobalt/internal/routerproto"
	"github.com/heyblueteam/cobalt/internal/server/caddy"
	"github.com/heyblueteam/cobalt/internal/server/cobaltfile"
	"github.com/heyblueteam/cobalt/internal/server/docker"
	"github.com/heyblueteam/cobalt/internal/server/routing"
	"github.com/heyblueteam/cobalt/internal/server/store"
	"github.com/heyblueteam/cobalt/pkg/cobaltapi"
)

// fakeDockerRunner records every shell-out so the orchestrator can be
// tested end-to-end without a real docker daemon.
type orchestratorDocker struct {
	mu     sync.Mutex
	calls  []string
	stdout map[string]string
	errs   map[string]error
}

func newOrchDocker() *orchestratorDocker {
	return &orchestratorDocker{stdout: map[string]string{}, errs: map[string]error{}}
}

func (f *orchestratorDocker) Run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	return f.RunWithEnv(ctx, nil, args, stdin, stdout, stderr)
}

func (f *orchestratorDocker) RunWithEnv(_ context.Context, _ map[string]string, args []string, stdin io.Reader, stdout, _ io.Writer) error {
	joined := strings.Join(args, " ")
	f.mu.Lock()
	f.calls = append(f.calls, joined)
	f.mu.Unlock()

	for prefix, err := range f.errs {
		if strings.HasPrefix(joined, prefix) {
			return err
		}
	}
	for prefix, out := range f.stdout {
		if strings.HasPrefix(joined, prefix) && stdout != nil {
			_, _ = io.WriteString(stdout, out)
			break
		}
	}
	if stdin != nil {
		_, _ = io.Copy(io.Discard, stdin)
	}
	return nil
}

func (f *orchestratorDocker) hasCall(prefix string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.calls {
		if strings.HasPrefix(c, prefix) {
			return true
		}
	}
	return false
}

type fakeRouteManager struct {
	mu        sync.Mutex
	calls     []routing.CutoverRequest
	result    routing.CutoverResult
	err       error
	onCutover func()
}

func (f *fakeRouteManager) Cutover(_ context.Context, request routing.CutoverRequest) (routing.CutoverResult, error) {
	f.mu.Lock()
	f.calls = append(f.calls, request)
	onCutover := f.onCutover
	result, err := f.result, f.err
	f.mu.Unlock()
	if onCutover != nil {
		onCutover()
	}
	return result, err
}

func (f *fakeRouteManager) requests() []routing.CutoverRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]routing.CutoverRequest(nil), f.calls...)
}

// fakePreparer / fakeBuilder skip the git+docker work for unit tests.

type fakePrep struct {
	ws  *Workspace
	err error
}

func (f *fakePrep) Prepare(_ context.Context, _ store.Project, _ store.Deployment) (*Workspace, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.ws, nil
}

type fakeBuild struct {
	built []BuiltService
	err   error
}

func (f *fakeBuild) Build(_ context.Context, _ store.Project, _ store.Deployment, _ *Workspace, _ io.Writer) ([]BuiltService, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.built, nil
}

func quietLog() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func setupOrchestrator(t *testing.T) (*Orchestrator, *orchestratorDocker, *fakeRouteManager, *store.DB, store.Project) {
	t.Helper()
	db := openTestDB(t)

	pid, err := db.CreateProject(context.Background(), store.Project{
		Name: "api", GithubRepo: "h/api", Branch: "main",
	})
	if err != nil {
		t.Fatal(err)
	}
	// Default workspace has a `web` service, which the orchestrator
	// preflight requires at least one domain for.
	if err := db.AddDomain(context.Background(), pid, "api.example.com"); err != nil {
		t.Fatal(err)
	}
	project, _ := db.GetProjectByName(context.Background(), "api")

	fdocker := newOrchDocker()
	fdocker.stdout["service ps"] = `{"current_state":"Running","health":""}` + "\n"
	fdocker.stdout["service ls"] = "" // no existing services
	fdocker.stdout["network ls"] = "" // network missing → create

	dockerCli := docker.NewWithRunner(fdocker)

	routes := &fakeRouteManager{result: routing.CutoverResult{CandidateDisposition: routing.Active}}

	o := &Orchestrator{
		DB:          db,
		Docker:      dockerCli,
		Caddy:       &caddy.Client{},
		Preparer:    &fakePrep{ws: defaultWorkspace()},
		Builder:     &fakeBuild{built: defaultBuilt()},
		Routing:     routes,
		RouterImage: "cobalt:test",
		DataDir:     t.TempDir(),
		Log:         quietLog(),
		LogWriter:   io.Discard,
	}
	return o, fdocker, routes, db, *project
}

func enableRouterMode(t *testing.T, db *store.DB, projectID int64) {
	t.Helper()
	target, err := store.NewRouteTarget(routerproto.TargetV1{Kind: routerproto.TargetNone})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.EnsureProjectRoute(context.Background(), store.EnsureProjectRouteParams{
		ProjectID: projectID, Mode: store.ProjectRouteModeRouter, ActiveTarget: target,
		ControlToken: "control-token", DataToken: "data-token",
	}); err != nil {
		t.Fatalf("EnsureProjectRoute: %v", err)
	}
}

func defaultWorkspace() *Workspace {
	cf := &cobaltfile.Cobaltfile{
		Version: "1.0",
		Services: map[string]cobaltfile.Service{
			"web": {Type: cobaltfile.TypeContainer, Image: "default", Port: 3000},
		},
		Images: map[string]cobaltfile.Image{
			"default": {Dockerfile: "Dockerfile", Context: "."},
		},
	}
	return &Workspace{Path: "/tmp/repo", Cobaltfile: cf, Commit: "abc"}
}

func defaultBuilt() []BuiltService {
	return []BuiltService{{
		Name: "web",
		Service: cobaltfile.Service{
			Type: cobaltfile.TypeContainer, Image: "default", Port: 3000,
		},
		ImageTag: "cobalt/project-api-default:1",
	}}
}

func enqueueAndFetch(t *testing.T, db *store.DB, projectID int64) store.Deployment {
	t.Helper()
	q := NewQueue(db)
	id, _, err := q.Enqueue(context.Background(), EnqueueRequest{ProjectID: projectID})
	if err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	_ = db.SetDeploymentStatus(context.Background(), id, cobaltapi.StateFetching)
	dep, err := db.GetDeployment(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return *dep
}

// --- tests ---

func TestOrchestrator_HappyPath(t *testing.T) {
	t.Parallel()
	o, fdocker, routes, db, project := setupOrchestrator(t)
	routes.onCutover = func() {
		if !fdocker.hasCall("service create") || !fdocker.hasCall("service ps") || !fdocker.hasCall("exec") {
			t.Error("routing cutover ran before candidate health and readiness completed")
		}
	}
	dep := enqueueAndFetch(t, db, project.ID)

	if err := o.Run(context.Background(), dep); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !fdocker.hasCall("service create") {
		t.Error("expected service create call")
	}
	if !fdocker.hasCall("service ps") {
		t.Error("expected healthcheck poll call")
	}
	requests := routes.requests()
	if len(requests) != 1 {
		t.Fatalf("routing cutover calls = %d, want 1", len(requests))
	}
	request := requests[0]
	if request.Project.ID != project.ID || request.Deployment.ID != dep.ID {
		t.Errorf("routing identities = project %d deployment %d", request.Project.ID, request.Deployment.ID)
	}
	if request.Target.Kind != routerproto.TargetHTTP || request.Target.Host != "api-1-web" || request.Target.Port != 3000 {
		t.Errorf("routing target = %+v", request.Target)
	}
	if len(request.Domains) != 1 || request.Domains[0] != "api.example.com" {
		t.Errorf("routing domains = %v", request.Domains)
	}
}

func TestOrchestrator_PrepareErrorReturns(t *testing.T) {
	t.Parallel()
	o, _, _, db, project := setupOrchestrator(t)
	o.Preparer = &fakePrep{err: errors.New("clone failed")}
	dep := enqueueAndFetch(t, db, project.ID)

	err := o.Run(context.Background(), dep)
	if err == nil || !strings.Contains(err.Error(), "prepare") {
		t.Errorf("expected prepare error, got %v", err)
	}
}

// TestOrchestrator_RejectsWebDeployWithNoDomains asserts that a web
// project missing domains errors before the build runs (instead of
// failing after the candidate has already started).
func TestOrchestrator_RejectsWebDeployWithNoDomains(t *testing.T) {
	t.Parallel()
	o, fdocker, _, db, _ := setupOrchestrator(t)
	// Strip the domain seeded by setupOrchestrator.
	if err := db.RemoveDomain(context.Background(), 1, "api.example.com"); err != nil {
		t.Fatal(err)
	}
	dep := enqueueAndFetch(t, db, 1)

	err := o.Run(context.Background(), dep)
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "no domains attached") {
		t.Errorf("error %q does not mention domains", err)
	}
	if fdocker.hasCall("service create") {
		t.Error("preflight did not run before service create")
	}
}

// TestOrchestrator_ExposedInternallyWebDeploysWithoutDomain proves that
// a project whose `web` service is marked `exposedInternally: true` can
// deploy end-to-end WITHOUT any domain attached. Such services are
// deliberately internal-only — other projects reach them via the
// cobalt-main DNS alias `{project}-{service}`, never via a
// public domain.
//
// The deploy must:
//   - pass the preflight (the orchestrator carve-out)
//   - run service create (deploy proceeded past preflight)
//   - call Routing.Cutover with TargetNone so durable route state converges
//   - finish without error
//
// Asserting `err == nil` is the load-bearing check: a previous version
// of this test accepted "any deploy error is fine" which masked the
// cutover-side gap where internal-only projects skipped durable route state.
func TestOrchestrator_ExposedInternallyWebDeploysWithoutDomain(t *testing.T) {
	t.Parallel()
	o, fdocker, routes, db, project := setupOrchestrator(t)

	// Strip the domain seeded by setupOrchestrator so the preflight
	// would normally fail.
	if err := db.RemoveDomain(context.Background(), project.ID, "api.example.com"); err != nil {
		t.Fatal(err)
	}

	// Make the workspace's web service exposed-internally — same shape
	// as a geocoder / internal API project's cobaltfile.
	ws := o.Preparer.(*fakePrep).ws
	web := ws.Cobaltfile.Services["web"]
	web.ExposedInternally = true
	ws.Cobaltfile.Services["web"] = web

	dep := enqueueAndFetch(t, db, project.ID)
	if err := o.Run(context.Background(), dep); err != nil {
		t.Fatalf("expected clean deploy for exposedInternally web with no domain, got: %v", err)
	}

	// Service create must have happened — proves the deploy got past
	// the preflight and actually ran the build/start path.
	if !fdocker.hasCall("service create") {
		t.Error("expected service create call (deploy did not run past preflight)")
	}

	requests := routes.requests()
	if len(requests) != 1 || requests[0].Target != (routerproto.TargetV1{Kind: routerproto.TargetNone}) {
		t.Fatalf("routing requests = %+v, want one TargetNone", requests)
	}
	if len(requests[0].Domains) != 0 {
		t.Errorf("routing domains = %v, want none", requests[0].Domains)
	}
}

// TestOrchestrator_PublicWebStillRequiresDomain pins the inverse: an
// exposedInternally=false (the default) web service without any domain
// MUST still error at preflight. Sanity check that the carve-out above
// didn't accidentally loosen the public-web case.
func TestOrchestrator_PublicWebStillRequiresDomain(t *testing.T) {
	t.Parallel()
	o, _, _, db, project := setupOrchestrator(t)
	if err := db.RemoveDomain(context.Background(), project.ID, "api.example.com"); err != nil {
		t.Fatal(err)
	}
	// Workspace's web service is exposedInternally=false by default.

	dep := enqueueAndFetch(t, db, project.ID)
	err := o.Run(context.Background(), dep)
	if err == nil {
		t.Fatal("expected error for public web with no domain")
	}
	if !strings.Contains(err.Error(), "no domains attached") {
		t.Errorf("error %q does not mention domains", err)
	}
}

// TestOrchestrator_FailureWritesErrorToDeployLog asserts that when a
// deploy fails, the cause shows up in the deploy log so operators can
// see it via `cobalt deployments output` without shell access to the
// daemon host.
func TestOrchestrator_FailureWritesErrorToDeployLog(t *testing.T) {
	t.Parallel()
	o, _, _, db, project := setupOrchestrator(t)
	var buf bytes.Buffer
	o.LogWriter = &buf
	o.Preparer = &fakePrep{err: errors.New("clone: exit status 128: could not read Username")}
	dep := enqueueAndFetch(t, db, project.ID)

	if err := o.Run(context.Background(), dep); err == nil {
		t.Fatal("expected error")
	}
	logged := buf.String()
	if !strings.Contains(logged, "❌") {
		t.Errorf("deploy log missing ❌ failure marker: %q", logged)
	}
	if !strings.Contains(logged, "could not read Username") {
		t.Errorf("deploy log missing root-cause text: %q", logged)
	}
	if !strings.Contains(logged, "started") {
		t.Errorf("deploy log missing started marker: %q", logged)
	}
	if !strings.Contains(logged, "deploy failed") {
		t.Errorf("deploy log missing failure marker: %q", logged)
	}
}

func TestOrchestrator_BuildErrorStopsNoServices(t *testing.T) {
	t.Parallel()
	o, fdocker, _, db, project := setupOrchestrator(t)
	o.Builder = &fakeBuild{err: errors.New("build failed")}
	dep := enqueueAndFetch(t, db, project.ID)

	if err := o.Run(context.Background(), dep); err == nil {
		t.Error("expected error")
	}
	if fdocker.hasCall("service create") {
		t.Error("services started despite build failure")
	}
}

func TestOrchestrator_HealthcheckFailureStopsServices(t *testing.T) {
	t.Parallel()
	o, fdocker, routes, db, project := setupOrchestrator(t)
	// Force fail-fast: 3 shutdown states for 1 replica.
	fdocker.stdout["service ps"] = `{"current_state":"Shutdown 1m ago","health":""}` + "\n" +
		`{"current_state":"Failed 30s ago","health":""}` + "\n" +
		`{"current_state":"Rejected 10s ago","health":""}` + "\n"
	dep := enqueueAndFetch(t, db, project.ID)

	if err := o.Run(context.Background(), dep); err == nil {
		t.Error("expected healthcheck failure")
	}
	if !fdocker.hasCall("service create") {
		t.Error("expected at least one service create attempt")
	}
	if !fdocker.hasCall("service rm") {
		t.Error("expected services to be cleaned up")
	}
	if len(routes.requests()) != 0 {
		t.Error("routing cutover ran before candidate health succeeded")
	}
}

func TestOrchestrator_SafeToRemoveCutoverFailureStopsCandidate(t *testing.T) {
	t.Parallel()
	o, fdocker, routes, db, project := setupOrchestrator(t)
	routes.result = routing.CutoverResult{Revision: 4, CandidateDisposition: routing.SafeToRemove}
	routes.err = errors.New("candidate never became ready")

	dep := enqueueAndFetch(t, db, project.ID)
	err := o.Run(context.Background(), dep)
	if err == nil {
		t.Error("expected error")
	}
	if !fdocker.hasCall("service rm") {
		t.Error("safe candidate was not stopped after routing failure")
	}
	if len(routes.requests()) != 1 {
		t.Errorf("routing cutover calls = %d, want 1", len(routes.requests()))
	}
}

func TestOrchestrator_MustRetainCutoverFailureLeavesCandidate(t *testing.T) {
	t.Parallel()
	o, fdocker, routes, db, project := setupOrchestrator(t)
	routes.result = routing.CutoverResult{Revision: 5, CandidateDisposition: routing.MustRetain}
	routes.err = errors.New("compensation observation timed out")
	var output bytes.Buffer
	var logs bytes.Buffer
	o.LogWriter = &output
	o.Log = slog.New(slog.NewTextHandler(&logs, nil))
	ws := o.Preparer.(*fakePrep).ws
	ws.Cobaltfile.Services[cobaltfile.HookDeployStartAfter] = cobaltfile.Service{
		Type: cobaltfile.TypeCommand, Image: "default", Command: "echo after",
	}

	dep := enqueueAndFetch(t, db, project.ID)
	if err := o.Run(context.Background(), dep); err == nil {
		t.Error("expected error")
	}
	if fdocker.hasCall("service rm") {
		t.Error("must-retain candidate was stopped")
	}
	if fdocker.hasCall("network rm") {
		t.Error("must-retain candidate network was removed")
	}
	if fdocker.hasCall("run --rm --name api-hook-deploy-start-after.1") {
		t.Error("after-hook ran without an active routing result")
	}
	if !strings.Contains(output.String(), "retaining deployment #1") {
		t.Errorf("deploy output did not explain retained candidate: %q", output.String())
	}
	if !strings.Contains(logs.String(), "retaining candidate service and network") {
		t.Errorf("structured log did not record retained candidate: %q", logs.String())
	}
}

func TestOrchestrator_ActiveDispositionContinues(t *testing.T) {
	t.Parallel()
	o, fdocker, routes, db, project := setupOrchestrator(t)
	routes.result = routing.CutoverResult{Revision: 6, CandidateDisposition: routing.Active}
	routes.err = errors.New("late response error after activation")
	ws := o.Preparer.(*fakePrep).ws
	ws.Cobaltfile.Services[cobaltfile.HookDeployStartAfter] = cobaltfile.Service{
		Type: cobaltfile.TypeCommand, Image: "default", Command: "echo after",
	}

	dep := enqueueAndFetch(t, db, project.ID)
	if err := o.Run(context.Background(), dep); err != nil {
		t.Fatalf("active candidate should continue: %v", err)
	}
	if !fdocker.hasCall("run --rm --name api-hook-deploy-start-after.1") {
		t.Error("after-hook did not run for active candidate")
	}
}

func TestOrchestrator_AfterHookFailureDoesNotRollBack(t *testing.T) {
	t.Parallel()
	o, fdocker, routes, db, project := setupOrchestrator(t)

	// Add an after-hook that's wired to fail.
	ws := o.Preparer.(*fakePrep).ws
	ws.Cobaltfile.Services[cobaltfile.HookDeployStartAfter] = cobaltfile.Service{
		Type:    cobaltfile.TypeCommand,
		Image:   "default",
		Port:    cobaltfile.DefaultPort,
		Command: "exit 1",
	}
	// Fail any docker run that's the after-hook (simplest: fail any "run"
	// invocation that isn't the volume-export tar one).
	fdocker.errs["run --rm --name api-hook-deploy-start-after.1"] = errors.New("hook exit 1")

	dep := enqueueAndFetch(t, db, project.ID)
	if err := o.Run(context.Background(), dep); err != nil {
		t.Errorf("after-hook failure should NOT fail deploy, got: %v", err)
	}
	if len(routes.requests()) != 1 {
		t.Errorf("routing cutover calls = %d, want 1", len(routes.requests()))
	}
}

// TestOrchestrator_HooksHappyPath asserts both before- and after-hooks are
// actually invoked through the deploy flow, in the right order relative to
// service create / routing activation, with extraRunParams threaded into argv.
// The negative path is covered by TestOrchestrator_AfterHookFailureDoesNotRollBack.
func TestOrchestrator_HooksHappyPath(t *testing.T) {
	t.Parallel()
	o, fdocker, routes, db, project := setupOrchestrator(t)
	cutoverAfterDockerCalls := -1
	routes.onCutover = func() {
		fdocker.mu.Lock()
		cutoverAfterDockerCalls = len(fdocker.calls)
		fdocker.mu.Unlock()
	}

	ws := o.Preparer.(*fakePrep).ws
	ws.Cobaltfile.Services[cobaltfile.HookDeployStartBefore] = cobaltfile.Service{
		Type:           cobaltfile.TypeCommand,
		Image:          "default",
		Port:           cobaltfile.DefaultPort,
		Command:        "echo before",
		ExtraRunParams: "--add-host host.docker.internal:host-gateway",
	}
	ws.Cobaltfile.Services[cobaltfile.HookDeployStartAfter] = cobaltfile.Service{
		Type:    cobaltfile.TypeCommand,
		Image:   "default",
		Port:    cobaltfile.DefaultPort,
		Command: "echo after",
	}

	dep := enqueueAndFetch(t, db, project.ID)
	if err := o.Run(context.Background(), dep); err != nil {
		t.Fatalf("Run: %v", err)
	}

	fdocker.mu.Lock()
	defer fdocker.mu.Unlock()

	idxBefore := firstCallIndex(fdocker.calls, "run --rm --name api-hook-deploy-start-before.1")
	idxAfter := firstCallIndex(fdocker.calls, "run --rm --name api-hook-deploy-start-after.1")
	idxCreate := firstCallIndex(fdocker.calls, "service create")
	if idxBefore < 0 {
		t.Fatalf("before-hook never invoked; calls=%v", fdocker.calls)
	}
	if idxAfter < 0 {
		t.Fatalf("after-hook never invoked; calls=%v", fdocker.calls)
	}
	if idxCreate < 0 {
		t.Fatalf("no service create; calls=%v", fdocker.calls)
	}
	if idxBefore >= idxCreate {
		t.Errorf("before-hook should run before service create (before=%d, create=%d)", idxBefore, idxCreate)
	}
	if idxAfter <= idxCreate {
		t.Errorf("after-hook should run after service create (after=%d, create=%d)", idxAfter, idxCreate)
	}
	if cutoverAfterDockerCalls < 0 || idxAfter < cutoverAfterDockerCalls {
		t.Errorf("after-hook should run only after routing activation (after=%d, cutover after call=%d)", idxAfter, cutoverAfterDockerCalls)
	}

	// extraRunParams from the cobaltfile must reach the actual docker argv
	// for the before-hook. The after-hook didn't set them, so don't check.
	if !strings.Contains(fdocker.calls[idxBefore], "--add-host host.docker.internal:host-gateway") {
		t.Errorf("before-hook missing --add-host argv: %q", fdocker.calls[idxBefore])
	}
}

// firstCallIndex returns the index of the first recorded call with the
// given prefix, or -1 if none. Used to assert ordering of the docker
// shell-outs captured by orchestratorDocker.
func firstCallIndex(calls []string, prefix string) int {
	for i, c := range calls {
		if strings.HasPrefix(c, prefix) {
			return i
		}
	}
	return -1
}

func TestOrchestrator_NoWebServiceStillCallsRoutingManager(t *testing.T) {
	t.Parallel()
	o, _, routes, db, project := setupOrchestrator(t)
	// Replace web with a cron-only project.
	ws := o.Preparer.(*fakePrep).ws
	ws.Cobaltfile.Services = map[string]cobaltfile.Service{
		"nightly": {
			Type: cobaltfile.TypeCron, Image: "default", Port: cobaltfile.DefaultPort,
			Schedule: "0 0 * * *", Command: "node nightly.js",
		},
	}
	o.Builder = &fakeBuild{built: []BuiltService{
		{Name: "nightly", Service: ws.Cobaltfile.Services["nightly"], ImageTag: "img:1"},
	}}

	dep := enqueueAndFetch(t, db, project.ID)
	if err := o.Run(context.Background(), dep); err != nil {
		t.Errorf("no-web deploy: %v", err)
	}
	requests := routes.requests()
	if len(requests) != 1 || requests[0].Target.Kind != routerproto.TargetNone {
		t.Fatalf("routing requests = %+v, want one TargetNone", requests)
	}
}

func TestOrchestrator_GeneratorSwapsToStaticSite(t *testing.T) {
	t.Parallel()
	o, _, routes, db, project := setupOrchestrator(t)
	// Override the static-sites root so the generator's mkdir lands in a
	// writable temp dir.
	o.Caddy.StaticSitesDir = t.TempDir()

	ws := o.Preparer.(*fakePrep).ws
	ws.Cobaltfile.Services = map[string]cobaltfile.Service{
		"web": {Type: cobaltfile.TypeStatic, Image: "default", Port: 8000, PublicPath: "dist"},
		"gen": {Type: cobaltfile.TypeGenerator, Image: "default", Port: 8000, Command: "build"},
	}
	o.Builder = &fakeBuild{built: []BuiltService{
		{Name: "web", Service: ws.Cobaltfile.Services["web"]},
		{Name: "gen", Service: ws.Cobaltfile.Services["gen"], ImageTag: "img:1"},
	}}

	dep := enqueueAndFetch(t, db, project.ID)
	if err := o.Run(context.Background(), dep); err != nil {
		t.Errorf("Run: %v", err)
	}
	// The generator's bind-mount target dir should have been created.
	wantDir := filepath.Join(o.Caddy.StaticSitesDir, project.Name, "deployments", "1")
	if _, err := os.Stat(wantDir); err != nil {
		t.Errorf("static dir not created: %v", err)
	}
	requests := routes.requests()
	if len(requests) != 1 || requests[0].Target.Kind != routerproto.TargetStatic ||
		requests[0].Target.StaticKey != routerproto.CanonicalStaticKey(project.ID, dep.ID) {
		t.Fatalf("routing requests = %+v, want canonical static target", requests)
	}
}

func TestOrchestrator_DirectStaticDoesNotRequireRouterVolume(t *testing.T) {
	t.Parallel()
	o, fdocker, routes, db, project := setupOrchestrator(t)
	web := cobaltfile.Service{Type: cobaltfile.TypeStatic, PublicPath: "dist", Port: 8000}
	o.Preparer = &fakePrep{ws: &Workspace{
		Path: "/workspace-is-not-needed-by-direct-mode", Commit: "abc",
		Cobaltfile: &cobaltfile.Cobaltfile{Version: "1.0", Services: map[string]cobaltfile.Service{"web": web}},
	}}
	o.Builder = &fakeBuild{built: []BuiltService{{Name: "web", Service: web}}}
	o.RouterImage = ""

	dep := enqueueAndFetch(t, db, project.ID)
	if err := o.Run(context.Background(), dep); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if fdocker.hasCall("volume inspect") || fdocker.hasCall("volume create") {
		t.Fatalf("direct static deploy touched router volumes: %v", fdocker.calls)
	}
	requests := routes.requests()
	if len(requests) != 1 || requests[0].Target.Kind != routerproto.TargetStatic {
		t.Fatalf("routing requests = %+v", requests)
	}
}

func TestOrchestrator_RouterStaticStagesArchiveBeforeCandidate(t *testing.T) {
	t.Parallel()
	o, fdocker, routes, db, project := setupOrchestrator(t)
	enableRouterMode(t, db, project.ID)

	workspace := t.TempDir()
	if err := os.MkdirAll(filepath.Join(workspace, "dist", "assets"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspace, "dist", "index.html"), []byte("ready"), 0o644); err != nil {
		t.Fatal(err)
	}
	web := cobaltfile.Service{Type: cobaltfile.TypeStatic, PublicPath: "dist", Port: 8000}
	o.Preparer = &fakePrep{ws: &Workspace{
		Path: workspace, Commit: "abc",
		Cobaltfile: &cobaltfile.Cobaltfile{Version: "1.0", Services: map[string]cobaltfile.Service{"web": web}},
	}}
	o.Builder = &fakeBuild{built: []BuiltService{{Name: "web", Service: web}}}
	routes.onCutover = func() {
		fdocker.mu.Lock()
		defer fdocker.mu.Unlock()
		stage := firstCallIndex(fdocker.calls, "run --rm -i --user 0:0 --entrypoint /bin/sh")
		if stage < 0 || !strings.Contains(fdocker.calls[stage], "projects/1/deployments/") {
			t.Errorf("candidate selected before canonical static archive staging: %v", fdocker.calls)
		}
	}

	dep := enqueueAndFetch(t, db, project.ID)
	if err := o.Run(context.Background(), dep); err != nil {
		t.Fatalf("Run: %v", err)
	}
	requests := routes.requests()
	if len(requests) != 1 || requests[0].Target.Kind != routerproto.TargetStatic ||
		requests[0].Target.StaticKey != routerproto.CanonicalStaticKey(project.ID, dep.ID) {
		t.Fatalf("routing requests = %+v", requests)
	}
}

func TestOrchestrator_RouterStaticStageFailureNeverSelectsCandidate(t *testing.T) {
	t.Parallel()
	o, fdocker, routes, db, project := setupOrchestrator(t)
	enableRouterMode(t, db, project.ID)
	workspace := t.TempDir()
	if err := os.MkdirAll(filepath.Join(workspace, "dist"), 0o755); err != nil {
		t.Fatal(err)
	}
	web := cobaltfile.Service{Type: cobaltfile.TypeStatic, PublicPath: "dist", Port: 8000}
	o.Preparer = &fakePrep{ws: &Workspace{
		Path: workspace, Commit: "abc",
		Cobaltfile: &cobaltfile.Cobaltfile{Version: "1.0", Services: map[string]cobaltfile.Service{"web": web}},
	}}
	o.Builder = &fakeBuild{built: []BuiltService{{Name: "web", Service: web}}}
	fdocker.errs["run --rm -i --user 0:0 --entrypoint /bin/sh"] = errors.New("tar extraction failed")

	dep := enqueueAndFetch(t, db, project.ID)
	err := o.Run(context.Background(), dep)
	if err == nil || !strings.Contains(err.Error(), "static staging") {
		t.Fatalf("Run error = %v", err)
	}
	if len(routes.requests()) != 0 {
		t.Fatalf("routing selected an unstaged candidate: %+v", routes.requests())
	}
}

func TestOrchestrator_RouterGeneratorPublishesBeforeCandidate(t *testing.T) {
	t.Parallel()
	o, fdocker, routes, db, project := setupOrchestrator(t)
	enableRouterMode(t, db, project.ID)
	web := cobaltfile.Service{Type: cobaltfile.TypeGenerator, Image: "default", Command: "build-site", Port: 8000}
	o.Preparer = &fakePrep{ws: &Workspace{
		Path: t.TempDir(), Commit: "abc",
		Cobaltfile: &cobaltfile.Cobaltfile{Version: "1.0", Services: map[string]cobaltfile.Service{"web": web}},
	}}
	o.Builder = &fakeBuild{built: []BuiltService{{Name: "web", Service: web, ImageTag: "generator:v1"}}}
	routes.onCutover = func() {
		fdocker.mu.Lock()
		defer fdocker.mu.Unlock()
		generator := firstCallIndex(fdocker.calls, "run --rm --name api-1-web-gen")
		publish := -1
		for i, call := range fdocker.calls {
			if strings.Contains(call, `mv "$staging" "$key"`) {
				publish = i
			}
		}
		if generator < 0 || publish <= generator {
			t.Errorf("candidate selected before generator publish: %v", fdocker.calls)
		}
		if !strings.Contains(fdocker.calls[generator], "volume-subpath=projects/1/deployments/") ||
			!strings.Contains(fdocker.calls[generator], "--workdir /output") {
			t.Errorf("generator target = %q", fdocker.calls[generator])
		}
	}

	dep := enqueueAndFetch(t, db, project.ID)
	if err := o.Run(context.Background(), dep); err != nil {
		t.Fatalf("Run: %v", err)
	}
	requests := routes.requests()
	if len(requests) != 1 || requests[0].Target.StaticKey != routerproto.CanonicalStaticKey(project.ID, dep.ID) {
		t.Fatalf("routing requests = %+v", requests)
	}
}

func TestOrchestrator_RouterGeneratorFailureCleansStagingBeforeCandidate(t *testing.T) {
	t.Parallel()
	o, fdocker, routes, db, project := setupOrchestrator(t)
	enableRouterMode(t, db, project.ID)
	web := cobaltfile.Service{Type: cobaltfile.TypeGenerator, Image: "default", Command: "build-site", Port: 8000}
	o.Preparer = &fakePrep{ws: &Workspace{
		Path: t.TempDir(), Commit: "abc",
		Cobaltfile: &cobaltfile.Cobaltfile{Version: "1.0", Services: map[string]cobaltfile.Service{"web": web}},
	}}
	o.Builder = &fakeBuild{built: []BuiltService{{Name: "web", Service: web, ImageTag: "generator:v1"}}}
	fdocker.errs["run --rm --name api-1-web-gen"] = errors.New("generator failed")
	fdocker.stdout["volume inspect"] = `{"Name":"cobalt-volume-1-router-static","Labels":{"cobalt.project.id":"1","cobalt.router.resource":"static-volume"}}`

	dep := enqueueAndFetch(t, db, project.ID)
	if err := o.Run(context.Background(), dep); err == nil {
		t.Fatal("expected generator failure")
	}
	if len(routes.requests()) != 0 {
		t.Fatalf("routing selected a failed generator candidate: %+v", routes.requests())
	}
	fdocker.mu.Lock()
	defer fdocker.mu.Unlock()
	cleaned := false
	for _, call := range fdocker.calls {
		if strings.Contains(call, `rm -rf "${key}.staging"`) {
			cleaned = true
		}
	}
	if !cleaned {
		t.Fatalf("failed generator staging was not cleaned: %v", fdocker.calls)
	}
}

// Mid-flight context cancellation is exercised indirectly via the
// healthcheck-failure test (HealthcheckFailureStopsServices); the cleanup
// path is identical. Deterministically interrupting between specific
// orchestrator steps requires goroutine choreography that's flaky as a
// unit test — covered by the §12 cutover dogfood instead.
