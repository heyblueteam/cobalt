package routing

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/heyblueteam/cobalt/internal/routerproto"
	"github.com/heyblueteam/cobalt/internal/server/caddy"
	"github.com/heyblueteam/cobalt/internal/server/docker"
	"github.com/heyblueteam/cobalt/internal/server/store"
)

func TestCutoverPreparesDarkCandidateBeforeCommit(t *testing.T) {
	db, project, deploymentA, targetA := routerFixture(t, "project", "project")
	deploymentB := store.Deployment{ID: 102, ProjectID: project.ID, Number: 2}
	targetB := httpTarget(project.ID, "project", deploymentB, 3000)
	dockerClient := newFakeDocker()
	caddyClient := &fakeCaddy{route: true, domains: []string{"project.test"}, upstream: caddy.StableRouterUpstream(project.ID)}
	prober := ProberFunc(func(_ context.Context, _ string) (ProbeResult, error) {
		if got := db.activeTarget(); got != targetB {
			t.Fatalf("public probe ran before commit: active=%+v", got)
		}
		return ProbeResult{Deployment: "2", RouteRevision: 3, StatusCode: 200}, nil
	})
	manager := testManager(t, db, dockerClient, caddyClient, prober)

	result, err := manager.Cutover(context.Background(), CutoverRequest{
		Project: project, Deployment: deploymentB, Target: targetB, Domains: []string{"project.test"},
	})
	if err != nil {
		t.Fatalf("Cutover: %v", err)
	}
	if result.Revision != 3 || result.CandidateDisposition != Active {
		t.Fatalf("result = %+v", result)
	}
	if got := db.eventNames(); !ordered(got, "prepare", "observe-prepare", "commit", "observe-commit") {
		t.Fatalf("events = %v", got)
	}
	if caddyClient.mutationCount() != 0 {
		t.Fatalf("router deploy changed Caddy %d time(s)", caddyClient.mutationCount())
	}
	if got := db.transition.PreviousTarget.Target; got != targetA {
		t.Fatalf("previous target = %+v, want exact %+v", got, targetA)
	}
	_ = deploymentA
}

func TestCutoverRejectsStalePrepareObservation(t *testing.T) {
	db, project, _, _ := routerFixture(t, "project", "project")
	deploymentB := store.Deployment{ID: 102, ProjectID: project.ID, Number: 2}
	targetB := httpTarget(project.ID, "project", deploymentB, 3000)
	db.prepareObservationDelay = 4
	manager := testManager(t, db, newFakeDocker(), &fakeCaddy{}, ProberFunc(func(context.Context, string) (ProbeResult, error) {
		return ProbeResult{Deployment: "2", RouteRevision: 3, StatusCode: 204}, nil
	}))

	result, err := manager.Cutover(context.Background(), CutoverRequest{
		Project: project, Deployment: deploymentB, Target: targetB, Domains: []string{"project.test"},
	})
	if err != nil || result.CandidateDisposition != Active {
		t.Fatalf("Cutover = %+v, %v", result, err)
	}
	events := db.eventNames()
	if count(events, "stale-prepare-read") < 3 {
		t.Fatalf("stale observation was not polled: %v", events)
	}
	if !ordered(events, "observe-prepare", "commit") {
		t.Fatalf("commit preceded exact prepare observation: %v", events)
	}
}

func TestCutoverCompensationDisposition(t *testing.T) {
	for _, test := range []struct {
		name                string
		observeCompensation bool
		want                CandidateDisposition
	}{
		{name: "proven safe", observeCompensation: true, want: SafeToRemove},
		{name: "unknown retains", observeCompensation: false, want: MustRetain},
	} {
		t.Run(test.name, func(t *testing.T) {
			db, project, _, targetA := routerFixture(t, "project", "project")
			deploymentB := store.Deployment{ID: 102, ProjectID: project.ID, Number: 2}
			targetB := httpTarget(project.ID, "project", deploymentB, 3000)
			db.observeCompensation = test.observeCompensation
			prober := ProberFunc(func(_ context.Context, _ string) (ProbeResult, error) {
				active := db.activeTarget()
				if active == targetA {
					return ProbeResult{Deployment: "1", RouteRevision: 4, StatusCode: 200}, nil
				}
				return ProbeResult{Deployment: "1", RouteRevision: 2, StatusCode: 502}, nil
			})
			manager := testManager(t, db, newFakeDocker(), &fakeCaddy{}, prober)

			result, err := manager.Cutover(context.Background(), CutoverRequest{
				Project: project, Deployment: deploymentB, Target: targetB, Domains: []string{"project.test"},
			})
			if err == nil {
				t.Fatal("Cutover unexpectedly succeeded")
			}
			if result.CandidateDisposition != test.want {
				t.Fatalf("disposition = %q, want %q (result=%+v error=%v)", result.CandidateDisposition, test.want, result, err)
			}
			if result.Revision != 4 {
				t.Fatalf("compensation revision = %d, want 4", result.Revision)
			}
			if got := db.eventNames(); !ordered(got, "commit", "compensate") {
				t.Fatalf("events = %v", got)
			}
		})
	}
}

func TestCutoverUnreadyCandidateCompensatesWithoutCommit(t *testing.T) {
	db, project, _, targetA := routerFixture(t, "project", "project")
	db.observePrepare = false
	deploymentB := store.Deployment{ID: 102, ProjectID: project.ID, Number: 2}
	targetB := httpTarget(project.ID, project.Name, deploymentB, 3000)
	manager := testManager(t, db, newFakeDocker(), &fakeCaddy{}, ProberFunc(func(context.Context, string) (ProbeResult, error) {
		return ProbeResult{Deployment: "1", RouteRevision: 3, StatusCode: 200}, nil
	}))

	result, err := manager.Cutover(context.Background(), CutoverRequest{
		Project: project, Deployment: deploymentB, Target: targetB, Domains: []string{"project.test"},
	})
	if err == nil || result.CandidateDisposition != SafeToRemove || result.Revision != 3 {
		t.Fatalf("Cutover = %+v, %v", result, err)
	}
	if events := db.eventNames(); count(events, "commit") != 0 || !ordered(events, "prepare", "compensate") {
		t.Fatalf("unready candidate was committed: %v", events)
	}
	if got := db.activeTarget(); got != targetA {
		t.Fatalf("active target = %+v, want previous %+v", got, targetA)
	}
}

func TestMigrateProjectIsIdempotentAndUsesIndependentTokens(t *testing.T) {
	project := store.Project{ID: 7, Name: "project"}
	resolved := `{"version":"1.0","services":{"web":{"type":"container","port":3000}}}`
	deployment := store.Deployment{ID: 101, ProjectID: project.ID, Number: 1, ResolvedCobaltfile: &resolved}
	target := httpTarget(project.ID, project.Name, deployment, 3000)
	db := newFakeStore()
	db.projects[project.ID] = project
	db.lastSuccessful = &deployment
	db.observeEnsure = true
	dockerClient := newFakeDocker()
	dockerClient.services = []docker.ServiceInfo{{
		Name: target.Host, ProjectID: project.ID, DeploymentNumber: deployment.Number, ServiceName: "web",
	}}
	caddyClient := &fakeCaddy{
		route: true, domains: []string{"project.test"}, upstream: target.Host,
		handler: "reverse_proxy", dial: target.Host + ":3000", deploymentMarker: "1",
	}
	tokens := []string{"control-token", "data-token"}
	var tokenCalls int
	manager := testManagerWithConfig(t, Config{
		DB: db, Docker: dockerClient, Caddy: caddyClient,
		Prober: ProberFunc(func(context.Context, string) (ProbeResult, error) {
			return ProbeResult{Deployment: "1", RouteRevision: 2, StatusCode: 200}, nil
		}),
		RouterImage: "cobalt:test", RouterControlURL: "http://cobalt:8090",
		PollInterval: 100 * time.Microsecond, CutoverTimeout: 10 * time.Millisecond,
		DrainTimeout: time.Minute, Clock: func() time.Time { return time.Unix(1000, 0) },
		TokenGenerator: func() (string, error) {
			value := tokens[tokenCalls]
			tokenCalls++
			return value, nil
		},
	})

	if err := manager.MigrateProject(context.Background(), project, []string{"project.test"}); err != nil {
		t.Fatalf("first MigrateProject: %v", err)
	}
	firstDockerMutations := dockerClient.mutationCount()
	firstCaddyMutations := caddyClient.mutationCount()
	if err := manager.MigrateProject(context.Background(), project, []string{"project.test"}); err != nil {
		t.Fatalf("second MigrateProject: %v", err)
	}
	if tokenCalls != 2 {
		t.Fatalf("token generator calls = %d, want 2", tokenCalls)
	}
	if db.secrets.ControlToken != "control-token" || db.secrets.DataToken != "data-token" || db.secrets.ControlToken == db.secrets.DataToken {
		t.Fatalf("stored tokens are not independent")
	}
	if dockerClient.mutationCount() != firstDockerMutations {
		t.Fatalf("idempotent migration changed Docker again: first=%d now=%d", firstDockerMutations, dockerClient.mutationCount())
	}
	if caddyClient.mutationCount() != firstCaddyMutations {
		t.Fatalf("idempotent migration changed Caddy again: first=%d now=%d", firstCaddyMutations, caddyClient.mutationCount())
	}
	if caddyClient.upstream != caddy.StableRouterUpstream(project.ID) {
		t.Fatalf("stable upstream = %q", caddyClient.upstream)
	}
}

func TestDirectCutoverDoesNotCreateRouterResourcesAndRevertsExactTarget(t *testing.T) {
	db, project, _, targetA := routerFixture(t, "renamed-project", "old-project")
	db.route.Mode = store.ProjectRouteModeDirect
	deploymentB := store.Deployment{ID: 102, ProjectID: project.ID, Number: 2}
	targetB := httpTarget(project.ID, project.Name, deploymentB, 3000)
	dockerClient := newFakeDocker()
	caddyClient := &fakeCaddy{
		route: true, domains: []string{"project.test"}, upstream: targetA.Host,
		verifyFailures: map[string]error{targetB.Host: errors.New("ambiguous verify failure")},
	}
	manager := testManager(t, db, dockerClient, caddyClient, nil)

	result, err := manager.Cutover(context.Background(), CutoverRequest{
		Project: project, Deployment: deploymentB, Target: targetB, Domains: []string{"project.test"},
	})
	if err == nil || result.CandidateDisposition != MustRetain {
		t.Fatalf("Cutover = %+v, %v", result, err)
	}
	if dockerClient.mutationCount() != 0 {
		t.Fatalf("direct cutover created router resources")
	}
	if caddyClient.upstream != targetA.Host {
		t.Fatalf("revert upstream = %q, want exact old-name target %q", caddyClient.upstream, targetA.Host)
	}
}

func TestDirectCutoverAdvancesExistingShadowRouteTarget(t *testing.T) {
	db, project, _, _ := routerFixture(t, "project", "project")
	db.route.Mode = store.ProjectRouteModeDirect
	deploymentB := store.Deployment{ID: 102, ProjectID: project.ID, Number: 2}
	targetB := httpTarget(project.ID, project.Name, deploymentB, 3000)
	manager := testManager(t, db, newFakeDocker(), &fakeCaddy{route: true, domains: []string{"project.test"}},
		ProberFunc(func(context.Context, string) (ProbeResult, error) {
			return ProbeResult{Deployment: "2", StatusCode: http.StatusOK}, nil
		}))

	result, err := manager.Cutover(context.Background(), CutoverRequest{
		Project: project, Deployment: deploymentB, Target: targetB, Domains: []string{"project.test"},
	})
	if err != nil || result.CandidateDisposition != Active || result.Revision != 2 {
		t.Fatalf("Cutover = %+v, %v", result, err)
	}
	if !sameTarget(db.route.ActiveTarget.Target, targetB) || db.route.LegacyTargetIdentity != db.route.ActiveTarget.Identity {
		t.Fatalf("direct shadow route remained stale: %+v", db.route)
	}
}

func TestDirectCompatibilityAdapterTargetKinds(t *testing.T) {
	project := store.Project{ID: 7, Name: "project"}
	for _, test := range []struct {
		name       string
		target     func(store.Deployment) routerproto.TargetV1
		startRoute bool
		wantRoute  bool
	}{
		{
			name: "http", startRoute: false, wantRoute: true,
			target: func(deployment store.Deployment) routerproto.TargetV1 {
				return httpTarget(project.ID, project.Name, deployment, 3000)
			},
		},
		{
			name: "static", startRoute: true, wantRoute: true,
			target: func(deployment store.Deployment) routerproto.TargetV1 {
				return routerproto.TargetV1{
					Kind: routerproto.TargetStatic, ProjectID: project.ID, ProjectName: project.Name,
					DeploymentID: deployment.ID, DeploymentNumber: deployment.Number,
					StaticKey: routerproto.CanonicalStaticKey(project.ID, deployment.ID),
				}
			},
		},
		{
			name: "none", startRoute: true, wantRoute: false,
			target: func(store.Deployment) routerproto.TargetV1 {
				return routerproto.TargetV1{Kind: routerproto.TargetNone}
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			db := newFakeStore()
			dockerClient := newFakeDocker()
			caddyClient := &fakeCaddy{route: test.startRoute, domains: []string{"project.test"}}
			manager := testManager(t, db, dockerClient, caddyClient, nil)
			deployment := store.Deployment{ID: 101, ProjectID: project.ID, Number: 1}

			result, err := manager.Cutover(context.Background(), CutoverRequest{
				Project: project, Deployment: deployment, Target: test.target(deployment), Domains: []string{"project.test"},
			})
			if err != nil || result.CandidateDisposition != Active {
				t.Fatalf("Cutover = %+v, %v", result, err)
			}
			if caddyClient.route != test.wantRoute {
				t.Fatalf("route exists = %v, want %v", caddyClient.route, test.wantRoute)
			}
			if dockerClient.mutationCount() != 0 {
				t.Fatalf("direct %s cutover created router resources", test.name)
			}
		})
	}
}

func TestDirectCutoverRecreatesMissingCaddyRouteAndRetriesOnce(t *testing.T) {
	project := store.Project{ID: 7, Name: "project"}
	deployment := store.Deployment{ID: 101, ProjectID: project.ID, Number: 1}
	target := httpTarget(project.ID, project.Name, deployment, 3000)
	db := newFakeStore()
	caddyClient := &fakeCaddy{dropRouteBeforeVerify: true}
	manager := testManager(t, db, newFakeDocker(), caddyClient, ProberFunc(func(context.Context, string) (ProbeResult, error) {
		return ProbeResult{Deployment: "1", StatusCode: 200}, nil
	}))

	result, err := manager.Cutover(context.Background(), CutoverRequest{
		Project: project, Deployment: deployment, Target: target, Domains: []string{"project.test"},
	})
	if err != nil || result.CandidateDisposition != Active {
		t.Fatalf("Cutover = %+v, %v", result, err)
	}
	if caddyClient.addRouteCalls != 1 || caddyClient.verifyCalls != 2 {
		t.Fatalf("route recovery calls: add=%d verify=%d, want 1 and 2", caddyClient.addRouteCalls, caddyClient.verifyCalls)
	}
	if caddyClient.upstream != target.Host {
		t.Fatalf("upstream = %q, want %q", caddyClient.upstream, target.Host)
	}
}

func TestDirectStaticCutoverRecreatesMissingCaddyRouteAndRetriesOnce(t *testing.T) {
	project := store.Project{ID: 7, Name: "project"}
	deployment := store.Deployment{ID: 101, ProjectID: project.ID, Number: 1}
	target := routerproto.TargetV1{
		Kind: routerproto.TargetStatic, ProjectID: project.ID, ProjectName: project.Name,
		DeploymentID: deployment.ID, DeploymentNumber: deployment.Number,
		StaticKey: routerproto.CanonicalStaticKey(project.ID, deployment.ID),
	}
	caddyClient := &fakeCaddy{dropRouteBeforeStatic: true}
	manager := testManager(t, newFakeStore(), newFakeDocker(), caddyClient, nil)

	result, err := manager.Cutover(context.Background(), CutoverRequest{
		Project: project, Deployment: deployment, Target: target, Domains: []string{"project.test"},
	})
	if err != nil || result.CandidateDisposition != Active {
		t.Fatalf("Cutover = %+v, %v", result, err)
	}
	if caddyClient.addRouteCalls != 1 || caddyClient.staticCalls != 2 {
		t.Fatalf("route recovery calls: add=%d static=%d, want 1 and 2", caddyClient.addRouteCalls, caddyClient.staticCalls)
	}
}

func TestDirectCutoverPublicDivergenceRestoresKnownPriorTarget(t *testing.T) {
	db, project, _, targetA := routerFixture(t, "project", "project")
	db.route.Mode = store.ProjectRouteModeDirect
	deploymentB := store.Deployment{ID: 102, ProjectID: project.ID, Number: 2}
	targetB := httpTarget(project.ID, project.Name, deploymentB, 3000)
	caddyClient := &fakeCaddy{route: true, domains: []string{"project.test"}, upstream: targetA.Host}
	var probes int
	manager := testManager(t, db, newFakeDocker(), caddyClient, ProberFunc(func(context.Context, string) (ProbeResult, error) {
		probes++
		caddyClient.mu.Lock()
		upstream := caddyClient.upstream
		caddyClient.mu.Unlock()
		if upstream == targetA.Host {
			return ProbeResult{Deployment: "1", StatusCode: 200}, nil
		}
		return ProbeResult{Deployment: "1", StatusCode: 200}, nil
	}))

	result, err := manager.Cutover(context.Background(), CutoverRequest{
		Project: project, Deployment: deploymentB, Target: targetB, Domains: []string{"project.test"},
	})
	if err == nil || result.CandidateDisposition != SafeToRemove {
		t.Fatalf("Cutover = %+v, %v", result, err)
	}
	if probes < 2 {
		t.Fatalf("public probes = %d, want candidate verification and revert verification", probes)
	}
	if caddyClient.upstream != targetA.Host {
		t.Fatalf("restored upstream = %q, want %q", caddyClient.upstream, targetA.Host)
	}
}

func TestNoRouteCutoverPublicDivergenceRestoresLastSuccessfulTarget(t *testing.T) {
	project := store.Project{ID: 7, Name: "project"}
	deploymentA := store.Deployment{ID: 101, ProjectID: project.ID, Number: 1}
	deploymentB := store.Deployment{ID: 102, ProjectID: project.ID, Number: 2}
	targetA := httpTarget(project.ID, project.Name, deploymentA, 3000)
	targetB := httpTarget(project.ID, project.Name, deploymentB, 3000)
	db := newFakeStore()
	db.lastSuccessful = &deploymentA
	caddyClient := &fakeCaddy{route: true, domains: []string{"project.test"}, upstream: targetA.Host}
	manager := testManager(t, db, newFakeDocker(), caddyClient, ProberFunc(func(context.Context, string) (ProbeResult, error) {
		caddyClient.mu.Lock()
		upstream := caddyClient.upstream
		caddyClient.mu.Unlock()
		if upstream == targetA.Host {
			return ProbeResult{Deployment: "1", StatusCode: 200}, nil
		}
		return ProbeResult{Deployment: "1", StatusCode: 200}, nil
	}))

	result, err := manager.Cutover(context.Background(), CutoverRequest{
		Project: project, Deployment: deploymentB, Target: targetB, Domains: []string{"project.test"},
	})
	if err == nil || result.CandidateDisposition != SafeToRemove {
		t.Fatalf("Cutover = %+v, %v", result, err)
	}
	if caddyClient.upstream != targetA.Host {
		t.Fatalf("restored upstream = %q, want %q", caddyClient.upstream, targetA.Host)
	}
}

func TestDirectCutoverInconclusivePublicProbePreservesLegacySoftPass(t *testing.T) {
	project := store.Project{ID: 7, Name: "project"}
	deployment := store.Deployment{ID: 101, ProjectID: project.ID, Number: 1}
	target := httpTarget(project.ID, project.Name, deployment, 3000)
	manager := testManager(t, newFakeStore(), newFakeDocker(), &fakeCaddy{}, ProberFunc(func(context.Context, string) (ProbeResult, error) {
		return ProbeResult{StatusCode: 200}, nil
	}))

	result, err := manager.Cutover(context.Background(), CutoverRequest{
		Project: project, Deployment: deployment, Target: target, Domains: []string{"project.test"},
	})
	if err != nil || result.CandidateDisposition != Active {
		t.Fatalf("Cutover = %+v, %v", result, err)
	}
}

func TestRouterCutoverRestoresStableRouteAfterTargetNone(t *testing.T) {
	db, project, _, _ := routerFixture(t, "project", "project")
	none := mustRouteTarget(t, routerproto.TargetV1{Kind: routerproto.TargetNone})
	db.route.ActiveTarget = none
	db.observeRouteLocked("none")
	deployment := store.Deployment{ID: 102, ProjectID: project.ID, Number: 2}
	target := httpTarget(project.ID, project.Name, deployment, 3000)
	caddyClient := &fakeCaddy{}
	manager := testManager(t, db, newFakeDocker(), caddyClient, ProberFunc(func(context.Context, string) (ProbeResult, error) {
		caddyClient.mu.Lock()
		route, upstream := caddyClient.route, caddyClient.upstream
		caddyClient.mu.Unlock()
		if !route || upstream != caddy.StableRouterUpstream(project.ID) {
			return ProbeResult{}, errors.New("stable Caddy route missing")
		}
		return ProbeResult{Deployment: "2", RouteRevision: 3, StatusCode: 200}, nil
	}))

	result, err := manager.Cutover(context.Background(), CutoverRequest{
		Project: project, Deployment: deployment, Target: target, Domains: []string{"project.test"},
	})
	if err != nil || result.CandidateDisposition != Active {
		t.Fatalf("Cutover = %+v, %v", result, err)
	}
	if caddyClient.addStableCalls != 1 {
		t.Fatalf("stable route additions = %d, want 1", caddyClient.addStableCalls)
	}
}

func TestRouterAlreadyActiveCutoverRepairsLostStableRouteBeforeProbe(t *testing.T) {
	db, project, deployment, target := routerFixture(t, "project", "project")
	caddyClient := &fakeCaddy{}
	manager := testManager(t, db, newFakeDocker(), caddyClient, ProberFunc(func(context.Context, string) (ProbeResult, error) {
		caddyClient.mu.Lock()
		route := caddyClient.route
		caddyClient.mu.Unlock()
		if !route {
			return ProbeResult{}, errors.New("stable Caddy route missing")
		}
		return ProbeResult{Deployment: "1", RouteRevision: 1, StatusCode: 200}, nil
	}))

	result, err := manager.Cutover(context.Background(), CutoverRequest{
		Project: project, Deployment: deployment, Target: target, Domains: []string{"project.test"},
	})
	if err != nil || result.CandidateDisposition != Active {
		t.Fatalf("Cutover = %+v, %v", result, err)
	}
	if caddyClient.addStableCalls != 1 {
		t.Fatalf("stable route additions = %d, want 1", caddyClient.addStableCalls)
	}
}

func TestRouterCutoverRecreatesStableRouteLostDuringEnsure(t *testing.T) {
	db, project, deployment, target := routerFixture(t, "project", "project")
	caddyClient := &fakeCaddy{
		route: true, domains: []string{"old.test"}, upstream: caddy.StableRouterUpstream(project.ID),
		dropRouteBeforeDomainUpdate: true,
	}
	manager := testManager(t, db, newFakeDocker(), caddyClient, ProberFunc(func(context.Context, string) (ProbeResult, error) {
		return ProbeResult{Deployment: "1", RouteRevision: 1, StatusCode: 200}, nil
	}))

	result, err := manager.Cutover(context.Background(), CutoverRequest{
		Project: project, Deployment: deployment, Target: target, Domains: []string{"project.test"},
	})
	if err != nil || result.CandidateDisposition != Active {
		t.Fatalf("Cutover = %+v, %v", result, err)
	}
	if caddyClient.addStableCalls != 1 {
		t.Fatalf("stable route additions = %d, want 1", caddyClient.addStableCalls)
	}
}

func TestReconcileDirectModeIsResourceFree(t *testing.T) {
	db, project, _, _ := routerFixture(t, "project", "project")
	db.route.Mode = store.ProjectRouteModeDirect
	dockerClient := newFakeDocker()
	caddyClient := &fakeCaddy{}
	manager := testManager(t, db, dockerClient, caddyClient, nil)

	if err := manager.ReconcileProject(context.Background(), project); err != nil {
		t.Fatal(err)
	}
	if dockerClient.mutationCount() != 0 || caddyClient.mutationCount() != 0 {
		t.Fatalf("direct reconcile mutated resources: docker=%d caddy=%d", dockerClient.mutationCount(), caddyClient.mutationCount())
	}
}

func TestReconcileTargetNoneRetriesUnstamped502UntilExactStamped503(t *testing.T) {
	db, project, _, _ := routerFixture(t, "project", "project")
	db.mu.Lock()
	db.route.ActiveTarget = mustRouteTarget(t, routerproto.TargetV1{Kind: routerproto.TargetNone})
	db.route.DesiredRevision = 2
	db.observeRouteLocked("none")
	db.domains[project.ID] = []string{"project.test"}
	db.mu.Unlock()
	caddyClient := &fakeCaddy{}
	observations := []ProbeResult{
		{StatusCode: 502},
		{Deployment: "none", RouteRevision: 2, StatusCode: 503},
	}
	var probes int
	manager := testManager(t, db, newFakeDocker(), caddyClient, ProberFunc(func(context.Context, string) (ProbeResult, error) {
		caddyClient.mu.Lock()
		routeInstalled := caddyClient.route && caddyClient.upstream == caddy.StableRouterUpstream(project.ID)
		caddyClient.mu.Unlock()
		if !routeInstalled {
			return ProbeResult{}, errors.New("stable Caddy route was not installed before public verification")
		}
		observation := observations[len(observations)-1]
		if probes < len(observations) {
			observation = observations[probes]
		}
		probes++
		return observation, nil
	}))

	if err := manager.ReconcileProject(context.Background(), project); err != nil {
		t.Fatalf("ReconcileProject: %v", err)
	}
	if probes != 2 {
		t.Fatalf("public probes = %d, want 2", probes)
	}
}

func TestReconcileTargetNoneRequiresExactPublicIdentity(t *testing.T) {
	for _, test := range []struct {
		name        string
		observation ProbeResult
	}{
		{name: "wrong deployment", observation: ProbeResult{Deployment: "1", RouteRevision: 2, StatusCode: 503}},
		{name: "wrong revision", observation: ProbeResult{Deployment: "none", RouteRevision: 1, StatusCode: 503}},
	} {
		t.Run(test.name, func(t *testing.T) {
			db, project, _, _ := routerFixture(t, "project", "project")
			db.mu.Lock()
			db.route.ActiveTarget = mustRouteTarget(t, routerproto.TargetV1{Kind: routerproto.TargetNone})
			db.route.DesiredRevision = 2
			db.observeRouteLocked("none")
			db.domains[project.ID] = []string{"project.test"}
			db.mu.Unlock()
			manager := testManager(t, db, newFakeDocker(), &fakeCaddy{}, ProberFunc(func(context.Context, string) (ProbeResult, error) {
				return test.observation, nil
			}))

			if err := manager.ReconcileProject(context.Background(), project); err == nil {
				t.Fatal("ReconcileProject unexpectedly accepted mismatched public identity")
			}
		})
	}
}

func TestReconcileHTTPStillRejectsExactStamped503(t *testing.T) {
	db, project, _, target := routerFixture(t, "project", "project")
	db.domains[project.ID] = []string{"project.test"}
	manager := testManager(t, db, newFakeDocker(), &fakeCaddy{}, ProberFunc(func(context.Context, string) (ProbeResult, error) {
		return ProbeResult{Deployment: "1", RouteRevision: 1, StatusCode: 503}, nil
	}))

	if err := manager.ReconcileProject(context.Background(), project); err == nil {
		t.Fatalf("ReconcileProject unexpectedly accepted 503 for target %+v", target)
	}
}

func TestReconcileWithNoDomainsSkipsPublicVerification(t *testing.T) {
	db, project, _, _ := routerFixture(t, "project", "project")
	var probes int
	manager := testManager(t, db, newFakeDocker(), &fakeCaddy{}, ProberFunc(func(context.Context, string) (ProbeResult, error) {
		probes++
		return ProbeResult{}, errors.New("unexpected probe")
	}))

	if err := manager.ReconcileProject(context.Background(), project); err != nil {
		t.Fatalf("ReconcileProject: %v", err)
	}
	if probes != 0 {
		t.Fatalf("public probes = %d, want 0", probes)
	}
}

func TestCleanupDrainsUnknownRetainsAndRenameUsesExactTarget(t *testing.T) {
	db, project, _, _ := routerFixture(t, "renamed-project", "renamed-project")
	oldDeployment := store.Deployment{ID: 99, ProjectID: project.ID, Number: 9}
	oldTarget := httpTarget(project.ID, "old-project-name", oldDeployment, 3000)
	oldStored := mustRouteTarget(t, oldTarget)
	observedAt := int64(100)
	oldBoot := "old-boot"
	db.drains = []store.ProjectRouteDrain{{
		ProjectID: project.ID, SwitchRevision: 2, Target: oldStored,
		State: store.ProjectRouteDrainComplete, ObservedBootID: &oldBoot, ObservedAt: &observedAt,
	}}
	db.route.DesiredRevision = 3
	db.route.ObservedRevision = 3
	currentBoot := "current-boot"
	db.route.ObservedBootID = &currentBoot
	dockerClient := newFakeDocker()
	manager := testManager(t, db, dockerClient, &fakeCaddy{}, nil)

	if err := manager.CleanupDrains(context.Background(), project.ID); err != nil {
		t.Fatal(err)
	}
	if len(dockerClient.removedServices) != 0 || len(dockerClient.removedNetworks) != 0 {
		t.Fatalf("unknown drain removed resources: services=%v networks=%v", dockerClient.removedServices, dockerClient.removedNetworks)
	}

	db.mu.Lock()
	db.drains[0].ObservedBootID = &currentBoot
	db.mu.Unlock()
	if err := manager.CleanupDrains(context.Background(), project.ID); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(dockerClient.removedServices, []string{oldTarget.Host}) {
		t.Fatalf("removed services = %v, want exact old target", dockerClient.removedServices)
	}
	wantNetwork := docker.NetworkName(oldTarget.ProjectName, oldTarget.DeploymentNumber)
	if !slices.Equal(dockerClient.removedNetworks, []string{wantNetwork}) {
		t.Fatalf("removed networks = %v, want %q", dockerClient.removedNetworks, wantNetwork)
	}
	if len(db.drains) != 0 || db.route.DesiredRevision != 3 {
		t.Fatalf("cleaned drain was not finalized: drains=%+v route=%+v", db.drains, db.route)
	}
}

func TestCleanupDrainsRemovesAndFinalizesStaticTarget(t *testing.T) {
	db, project, _, _ := routerFixture(t, "project", "project")
	staticTarget := routerproto.TargetV1{
		Kind: routerproto.TargetStatic, ProjectID: project.ID, ProjectName: project.Name,
		DeploymentID: 99, DeploymentNumber: 9, StaticKey: routerproto.CanonicalStaticKey(project.ID, 99),
	}
	boot := "boot"
	observedAt := int64(100)
	db.route.DesiredRevision = 2
	db.route.ObservedRevision = 2
	db.route.ObservedBootID = &boot
	db.drains = []store.ProjectRouteDrain{{
		ProjectID: project.ID, SwitchRevision: 2, Target: mustRouteTarget(t, staticTarget),
		State: store.ProjectRouteDrainComplete, ObservedBootID: &boot, ObservedAt: &observedAt,
	}}
	dockerClient := newFakeDocker()
	manager := testManager(t, db, dockerClient, &fakeCaddy{}, nil)

	if err := manager.CleanupDrains(context.Background(), project.ID); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(dockerClient.removedStatic, []int64{99}) || len(db.drains) != 0 || db.route.DesiredRevision != 2 {
		t.Fatalf("static cleanup: removed=%v drains=%+v route=%+v", dockerClient.removedStatic, db.drains, db.route)
	}
}

func TestDeleteProjectResourcesResumesWithoutDeletingStateEarly(t *testing.T) {
	db, project, _, _ := routerFixture(t, "project", "project")
	dockerClient := newFakeDocker()
	dockerClient.services = []docker.ServiceInfo{{Name: "project-1-web"}, {Name: docker.RouterServiceName(project.ID)}}
	dockerClient.networks = []docker.NetworkInfo{{Name: "cobalt-project-project-1", DeploymentNumber: 1}}
	caddyClient := &fakeCaddy{route: true, removeErr: errors.New("caddy unavailable")}
	manager := testManager(t, db, dockerClient, caddyClient, nil)

	if err := manager.DeleteProjectResources(context.Background(), project); err == nil {
		t.Fatal("first deletion unexpectedly succeeded")
	}
	if db.route == nil || db.route.Mode != store.ProjectRouteModeDeleting {
		t.Fatalf("route was not durably marked deleting: %+v", db.route)
	}
	if len(dockerClient.removedServices) != 0 {
		t.Fatalf("Docker resources removed before Caddy: %v", dockerClient.removedServices)
	}

	caddyClient.mu.Lock()
	caddyClient.removeErr = nil
	caddyClient.mu.Unlock()
	if err := manager.ReconcileAll(context.Background()); err != nil {
		t.Fatalf("reconcile resumed deletion: %v", err)
	}
	if db.route == nil || db.route.Mode != store.ProjectRouteModeDeleting {
		t.Fatalf("deleting marker was not retained for project-row cascade: %+v", db.route)
	}
	if !slices.Contains(dockerClient.removedServices, "project-1-web") || !dockerClient.routerRemoved {
		t.Fatalf("incomplete Docker deletion: services=%v router=%v", dockerClient.removedServices, dockerClient.routerRemoved)
	}
}

func TestRouteStatusContainsObservedAndDrainDataWithoutSecrets(t *testing.T) {
	db, project, _, target := routerFixture(t, "project", "project")
	boot := "boot"
	observedAt := int64(100)
	db.drains = []store.ProjectRouteDrain{{
		ProjectID: project.ID, SwitchRevision: 2, Target: mustRouteTarget(t, target),
		State: store.ProjectRouteDrainDraining, ObservedBootID: &boot, ObservedAt: &observedAt,
		OrdinaryInflight: 2, StreamInflight: 1,
	}}
	dockerClient := newFakeDocker()
	dockerClient.routerExists = true
	dockerClient.routerInfo = docker.RouterServiceInfo{ServiceDetails: docker.ServiceDetails{ID: "service-id", Image: "cobalt:test"}, VIP: "10.0.0.2/24"}
	caddyClient := &fakeCaddy{upstream: caddy.StableRouterUpstream(project.ID)}
	manager := testManager(t, db, dockerClient, caddyClient, nil)

	status, err := manager.RouteStatus(context.Background(), project.ID)
	if err != nil {
		t.Fatal(err)
	}
	if status.DesiredRevision != 1 || status.ObservedRevision != 1 || status.RouterService.ID != "service-id" || len(status.Drains) != 1 {
		t.Fatalf("status = %+v", status)
	}
}

type ProberFunc func(context.Context, string) (ProbeResult, error)

func (f ProberFunc) Probe(ctx context.Context, domain string) (ProbeResult, error) {
	return f(ctx, domain)
}

func testManager(t *testing.T, db *fakeStore, dockerClient *fakeDocker, caddyClient *fakeCaddy, prober Prober) *Manager {
	t.Helper()
	return testManagerWithConfig(t, Config{
		DB: db, Docker: dockerClient, Caddy: caddyClient, Prober: prober,
		RouterImage: "cobalt:test", RouterControlURL: "http://cobalt:8090",
		PollInterval: 100 * time.Microsecond, CutoverTimeout: 5 * time.Millisecond,
		DrainTimeout: time.Minute, Clock: func() time.Time { return time.Unix(1000, 0) },
	})
}

func testManagerWithConfig(t *testing.T, config Config) *Manager {
	t.Helper()
	manager, err := New(config)
	if err != nil {
		t.Fatal(err)
	}
	return manager
}

func routerFixture(t *testing.T, currentProjectName, targetProjectName string) (*fakeStore, store.Project, store.Deployment, routerproto.TargetV1) {
	t.Helper()
	project := store.Project{ID: 7, Name: currentProjectName}
	deployment := store.Deployment{ID: 101, ProjectID: project.ID, Number: 1}
	target := httpTarget(project.ID, targetProjectName, deployment, 3000)
	db := newFakeStore()
	db.projects[project.ID] = project
	db.route = &store.ProjectRoute{
		ProjectID: project.ID, Mode: store.ProjectRouteModeRouter,
		DesiredRevision: 1, ObservedRevision: 1, ActiveTarget: mustRouteTarget(t, target),
		LegacyTargetIdentity: mustRouteTarget(t, target).Identity,
	}
	db.secrets = store.ProjectRouteSecrets{ControlToken: "control", DataToken: "data"}
	db.observeRouteLocked("initial")
	return db, project, deployment, target
}

func httpTarget(projectID int64, projectName string, deployment store.Deployment, port uint16) routerproto.TargetV1 {
	return routerproto.TargetV1{
		Kind: routerproto.TargetHTTP, ProjectID: projectID, ProjectName: projectName,
		DeploymentID: deployment.ID, DeploymentNumber: deployment.Number,
		Host: routerproto.CanonicalGenerationHost(projectName, deployment.Number), Port: port,
	}
}

func mustRouteTarget(t *testing.T, target routerproto.TargetV1) store.RouteTarget {
	t.Helper()
	stored, err := store.NewRouteTarget(target)
	if err != nil {
		t.Fatal(err)
	}
	return stored
}

func ordered(events []string, wanted ...string) bool {
	position := 0
	for _, event := range events {
		if position < len(wanted) && event == wanted[position] {
			position++
		}
	}
	return position == len(wanted)
}

func count(values []string, want string) int {
	var total int
	for _, value := range values {
		if value == want {
			total++
		}
	}
	return total
}

type fakeStore struct {
	mu sync.Mutex

	route          *store.ProjectRoute
	secrets        store.ProjectRouteSecrets
	transition     *store.ProjectRouteTransition
	drains         []store.ProjectRouteDrain
	projects       map[int64]store.Project
	domains        map[int64][]string
	events         []string
	lastSuccessful *store.Deployment

	observeEnsure           bool
	observePrepare          bool
	observeCommit           bool
	observeCompensation     bool
	prepareObservationDelay int
	compensateResponseErr   error
}

func newFakeStore() *fakeStore {
	return &fakeStore{
		projects: make(map[int64]store.Project), domains: make(map[int64][]string),
		observePrepare: true, observeCommit: true, observeCompensation: true,
	}
}

func (f *fakeStore) EnsureProjectRoute(_ context.Context, params store.EnsureProjectRouteParams) (*store.ProjectRoute, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.route == nil {
		f.route = &store.ProjectRoute{
			ProjectID: params.ProjectID, Mode: params.Mode, DesiredRevision: 1,
			ActiveTarget: params.ActiveTarget, LegacyTargetIdentity: params.ActiveTarget.Identity,
		}
		f.secrets = store.ProjectRouteSecrets{ControlToken: params.ControlToken, DataToken: params.DataToken}
		f.events = append(f.events, "ensure-route")
		if f.observeEnsure {
			f.observeRouteLocked("ensure")
		}
	}
	if f.route.Mode != params.Mode || f.route.ActiveTarget.Target != params.ActiveTarget.Target ||
		f.route.LegacyTargetIdentity != params.ActiveTarget.Identity ||
		f.secrets.ControlToken != params.ControlToken || f.secrets.DataToken != params.DataToken {
		return nil, store.ErrRouteConflict
	}
	return cloneRoute(f.route), nil
}

func (f *fakeStore) GetProjectRoute(context.Context, int64) (*store.ProjectRoute, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.route == nil {
		return nil, store.ErrNotFound
	}
	if f.route.CandidateTarget != nil && f.route.ObservedRevision < f.route.DesiredRevision && f.prepareObservationDelay > 0 {
		f.prepareObservationDelay--
		f.events = append(f.events, "stale-prepare-read")
		if f.prepareObservationDelay == 0 {
			f.observeRouteLocked("prepare")
		}
	}
	return cloneRoute(f.route), nil
}

func (f *fakeStore) GetProjectRouteSecrets(context.Context, int64) (store.ProjectRouteSecrets, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.route == nil {
		return store.ProjectRouteSecrets{}, store.ErrNotFound
	}
	return f.secrets, nil
}

func (f *fakeStore) ListProjectRoutes(context.Context) ([]store.ProjectRoute, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.route == nil {
		return nil, nil
	}
	return []store.ProjectRoute{*cloneRoute(f.route)}, nil
}

func (f *fakeStore) PrepareProjectRouteCandidate(_ context.Context, projectID, deploymentID, expectedRevision int64, candidate store.RouteTarget) (*store.ProjectRouteTransition, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.route == nil || f.route.ProjectID != projectID || f.route.DesiredRevision != expectedRevision {
		return nil, store.ErrStaleRouteRevision
	}
	if f.transition != nil {
		copy := *f.transition
		return &copy, nil
	}
	f.transition = &store.ProjectRouteTransition{
		ProjectID: projectID, DeploymentID: deploymentID, PreviousTarget: f.route.ActiveTarget,
		CandidateTarget: candidate, PrepareRevision: expectedRevision + 1, Phase: store.ProjectRouteTransitionPrepared,
	}
	f.route.DesiredRevision++
	f.route.CandidateTarget = &candidate
	f.route.ObservedCandidateReady = false
	f.events = append(f.events, "prepare")
	if f.observePrepare && f.prepareObservationDelay == 0 {
		f.observeRouteLocked("prepare")
	}
	copy := *f.transition
	return &copy, nil
}

func (f *fakeStore) CommitProjectRoute(_ context.Context, _, _ int64, expectedRevision, _ int64) (*store.ProjectRoute, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.route == nil || f.transition == nil || f.route.DesiredRevision != expectedRevision {
		return nil, store.ErrStaleRouteRevision
	}
	f.route.DesiredRevision++
	f.route.ActiveTarget = f.transition.CandidateTarget
	f.route.CandidateTarget = nil
	revision := f.route.DesiredRevision
	f.transition.CommitRevision = &revision
	f.transition.Phase = store.ProjectRouteTransitionCommitted
	f.events = append(f.events, "commit")
	if f.observeCommit {
		f.observeRouteLocked("commit")
	}
	return cloneRoute(f.route), nil
}

func (f *fakeStore) CompensateProjectRoute(_ context.Context, _, _ int64, expectedRevision, _ int64) (*store.ProjectRoute, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.route == nil || f.transition == nil {
		return nil, store.ErrNotFound
	}
	if f.transition.Phase == store.ProjectRouteTransitionCompensated {
		return cloneRoute(f.route), nil
	}
	if f.route.DesiredRevision != expectedRevision {
		return nil, store.ErrStaleRouteRevision
	}
	f.route.DesiredRevision++
	f.route.ActiveTarget = f.transition.PreviousTarget
	f.route.CandidateTarget = nil
	revision := f.route.DesiredRevision
	f.transition.CompensationRevision = &revision
	f.transition.Phase = store.ProjectRouteTransitionCompensated
	f.events = append(f.events, "compensate")
	if f.observeCompensation {
		f.observeRouteLocked("compensation")
	}
	if f.compensateResponseErr != nil {
		err := f.compensateResponseErr
		f.compensateResponseErr = nil
		return nil, err
	}
	return cloneRoute(f.route), nil
}

func (f *fakeStore) GetProjectRouteTransition(context.Context, int64) (*store.ProjectRouteTransition, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.transition == nil {
		return nil, store.ErrNotFound
	}
	copy := *f.transition
	return &copy, nil
}

func (f *fakeStore) ListProjectRouteDrains(context.Context, int64) ([]store.ProjectRouteDrain, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.drains), nil
}

func (f *fakeStore) FinalizeProjectRouteDrainCleanup(_ context.Context, projectID, expectedRevision, switchRevision int64, targetIdentity string) (*store.ProjectRoute, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.route == nil || f.route.ProjectID != projectID || f.route.DesiredRevision != expectedRevision {
		return nil, store.ErrStaleRouteRevision
	}
	for i, drain := range f.drains {
		if drain.SwitchRevision != switchRevision || drain.Target.Identity != targetIdentity ||
			(drain.State != store.ProjectRouteDrainComplete && drain.State != store.ProjectRouteDrainForced) {
			continue
		}
		f.drains = append(f.drains[:i], f.drains[i+1:]...)
		return cloneRoute(f.route), nil
	}
	return nil, store.ErrRouteConflict
}

func (f *fakeStore) SetProjectRouteMode(_ context.Context, _ int64, expectedRevision int64, mode store.ProjectRouteMode) (*store.ProjectRoute, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.route == nil || f.route.DesiredRevision != expectedRevision {
		return nil, store.ErrStaleRouteRevision
	}
	f.route.DesiredRevision++
	f.route.Mode = mode
	if f.observeEnsure {
		f.observeRouteLocked("mode")
	}
	return cloneRoute(f.route), nil
}

func (f *fakeStore) UpdateDirectProjectRouteTarget(_ context.Context, projectID, expectedRevision int64, target store.RouteTarget) (*store.ProjectRoute, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.route == nil || f.route.ProjectID != projectID || f.route.Mode != store.ProjectRouteModeDirect ||
		f.route.DesiredRevision != expectedRevision || f.route.CandidateTarget != nil {
		return nil, store.ErrStaleRouteRevision
	}
	f.route.DesiredRevision++
	f.route.ActiveTarget = target
	f.route.LegacyTargetIdentity = target.Identity
	return cloneRoute(f.route), nil
}

func (f *fakeStore) MarkProjectRouteDeleting(ctx context.Context, projectID, expectedRevision int64) (*store.ProjectRoute, error) {
	return f.SetProjectRouteMode(ctx, projectID, expectedRevision, store.ProjectRouteModeDeleting)
}

func (f *fakeStore) DeleteProjectRoute(context.Context, int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.route == nil {
		return store.ErrNotFound
	}
	f.events = append(f.events, "delete-route")
	f.route = nil
	f.transition = nil
	f.drains = nil
	return nil
}

func (f *fakeStore) GetProjectByID(_ context.Context, projectID int64) (*store.Project, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	project, ok := f.projects[projectID]
	if !ok {
		return nil, store.ErrNotFound
	}
	return &project, nil
}

func (f *fakeStore) GetLastSuccessfulDeployment(context.Context, int64) (*store.Deployment, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.lastSuccessful == nil {
		return nil, store.ErrNotFound
	}
	deployment := *f.lastSuccessful
	return &deployment, nil
}

func (f *fakeStore) ListPrimaryDomainsForProject(_ context.Context, projectID int64) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.domains[projectID]), nil
}

func (f *fakeStore) observeRouteLocked(event string) {
	if f.route == nil {
		return
	}
	f.route.ObservedRevision = f.route.DesiredRevision
	boot := "router-boot"
	f.route.ObservedBootID = &boot
	f.route.ObservedCandidateReady = f.route.CandidateTarget != nil
	if f.route.ActiveTarget.Target.Kind == routerproto.TargetNone {
		f.route.ObservedActiveDeploymentID = nil
	} else {
		deploymentID := f.route.ActiveTarget.Target.DeploymentID
		f.route.ObservedActiveDeploymentID = &deploymentID
	}
	f.events = append(f.events, "observe-"+event)
}

func (f *fakeStore) activeTarget() routerproto.TargetV1 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.route.ActiveTarget.Target
}

func (f *fakeStore) eventNames() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.events)
}

func cloneRoute(route *store.ProjectRoute) *store.ProjectRoute {
	if route == nil {
		return nil
	}
	copy := *route
	if route.CandidateTarget != nil {
		candidate := *route.CandidateTarget
		copy.CandidateTarget = &candidate
	}
	if route.ObservedBootID != nil {
		boot := *route.ObservedBootID
		copy.ObservedBootID = &boot
	}
	if route.ObservedActiveDeploymentID != nil {
		deploymentID := *route.ObservedActiveDeploymentID
		copy.ObservedActiveDeploymentID = &deploymentID
	}
	return &copy
}

type fakeDocker struct {
	mu sync.Mutex

	resources       map[string]bool
	mutations       int
	services        []docker.ServiceInfo
	networks        []docker.NetworkInfo
	removedServices []string
	removedNetworks []string
	removedStatic   []int64
	routerInfo      docker.RouterServiceInfo
	routerExists    bool
	routerRemoved   bool
}

func newFakeDocker() *fakeDocker { return &fakeDocker{resources: make(map[string]bool)} }

func (f *fakeDocker) ensure(name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.resources[name] {
		f.resources[name] = true
		f.mutations++
	}
}

func (f *fakeDocker) EnsureControlNetwork(context.Context) error {
	f.ensure("control-network")
	return nil
}

func (f *fakeDocker) EnsureSecureMainNetwork(context.Context) error {
	f.ensure("main-network")
	return nil
}

func (f *fakeDocker) EnsureRouterControlSecret(_ context.Context, projectID, version int64, _ []byte) (string, error) {
	f.ensure(fmt.Sprintf("control-%d-%d", projectID, version))
	return docker.RouterControlSecretName(projectID, version), nil
}

func (f *fakeDocker) EnsureRouterDataSecret(_ context.Context, projectID, version int64, _ []byte) (string, error) {
	f.ensure(fmt.Sprintf("data-%d-%d", projectID, version))
	return docker.RouterDataSecretName(projectID, version), nil
}

func (f *fakeDocker) EnsureRouterVolumes(_ context.Context, projectID int64) error {
	f.ensure(fmt.Sprintf("volumes-%d", projectID))
	return nil
}

func (f *fakeDocker) EnsureRouterService(_ context.Context, opts docker.RouterServiceOpts) error {
	f.ensure(fmt.Sprintf("router-%d", opts.ProjectID))
	f.mu.Lock()
	f.routerExists = true
	f.routerInfo = docker.RouterServiceInfo{ServiceDetails: docker.ServiceDetails{ID: "router-id", Image: opts.Image}, VIP: "10.0.0.2/24"}
	f.mu.Unlock()
	return nil
}

func (f *fakeDocker) UpdateRouterService(context.Context, docker.RouterServiceOpts) error { return nil }

func (f *fakeDocker) InspectRouterService(context.Context, int64) (docker.RouterServiceInfo, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.routerInfo, f.routerExists, nil
}

func (f *fakeDocker) RemoveRouterService(context.Context, int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.routerExists = false
	f.routerRemoved = true
	return nil
}

func (f *fakeDocker) RemoveRouterSecret(_ context.Context, projectID int64, kind docker.RouterSecretKind, version int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.resources, fmt.Sprintf("%s-%d-%d", kind, projectID, version))
	return nil
}

func (f *fakeDocker) RemoveRouterVolumes(_ context.Context, projectID int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.resources, fmt.Sprintf("volumes-%d", projectID))
	return nil
}

func (f *fakeDocker) RemoveRouterStaticKey(_ context.Context, _ int64, deploymentID int64, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removedStatic = append(f.removedStatic, deploymentID)
	return nil
}

func (f *fakeDocker) ListServicesForProject(context.Context, int64) ([]docker.ServiceInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.services), nil
}

func (f *fakeDocker) RemoveService(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removedServices = append(f.removedServices, name)
	return nil
}

func (f *fakeDocker) ListNetworksForProject(context.Context, int64, string) ([]docker.NetworkInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.networks), nil
}

func (f *fakeDocker) RemoveNetwork(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removedNetworks = append(f.removedNetworks, name)
	return nil
}

func (f *fakeDocker) mutationCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.mutations
}

type fakeCaddy struct {
	mu sync.Mutex

	route                       bool
	domains                     []string
	upstream                    string
	handler                     string
	dial                        string
	deploymentMarker            string
	mutations                   int
	verifyFailures              map[string]error
	staticErr                   error
	removeErr                   error
	dropRouteBeforeVerify       bool
	dropRouteBeforeStatic       bool
	dropRouteBeforeDomainUpdate bool
	addRouteCalls               int
	addStableCalls              int
	verifyCalls                 int
	staticCalls                 int
	restoreCalls                int
	installStableErr            error
	verifyStableErr             error
}

func (f *fakeCaddy) SetDomainsForProject(_ context.Context, _ int64, domains []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.route = len(domains) != 0
	f.domains = slices.Clone(domains)
	f.mutations++
	return nil
}

func (f *fakeCaddy) VerifyServeService(_ context.Context, _ int64, container string, _, _ int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.verifyCalls++
	if f.dropRouteBeforeVerify {
		f.dropRouteBeforeVerify = false
		f.route = false
		return &caddy.HTTPError{Status: 404, Body: "unknown object ID"}
	}
	if !f.route {
		return &caddy.HTTPError{Status: 404, Body: "unknown object ID"}
	}
	f.upstream = container
	f.mutations++
	return f.verifyFailures[container]
}

func (f *fakeCaddy) ServeStaticSite(context.Context, int64, string, int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.staticCalls++
	if f.dropRouteBeforeStatic {
		f.dropRouteBeforeStatic = false
		f.route = false
		return &caddy.HTTPError{Status: 404, Body: "unknown object ID"}
	}
	if !f.route {
		return &caddy.HTTPError{Status: 404, Body: "unknown object ID"}
	}
	f.upstream = ""
	f.mutations++
	return f.staticErr
}

func (f *fakeCaddy) RemoveProjectRoute(context.Context, int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.removeErr != nil {
		return f.removeErr
	}
	f.route = false
	f.domains = nil
	f.upstream = ""
	f.mutations++
	return nil
}

func (f *fakeCaddy) ProjectRouteExists(context.Context, int64) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.route, nil
}

func (f *fakeCaddy) AddProjectRoute(_ context.Context, _ int64, domains []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.route = true
	f.domains = slices.Clone(domains)
	f.upstream = "placeholder"
	f.mutations++
	f.addRouteCalls++
	return nil
}

func (f *fakeCaddy) AddStableProjectRoute(_ context.Context, projectID int64, domains []string, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.route = true
	f.domains = slices.Clone(domains)
	f.upstream = caddy.StableRouterUpstream(projectID)
	f.mutations++
	f.addStableCalls++
	return nil
}

func (f *fakeCaddy) UpdateProjectDomains(_ context.Context, _ int64, domains []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.dropRouteBeforeDomainUpdate {
		f.dropRouteBeforeDomainUpdate = false
		f.route = false
		return &caddy.HTTPError{Status: 404, Body: "unknown object ID"}
	}
	f.domains = slices.Clone(domains)
	f.mutations++
	return nil
}

func (f *fakeCaddy) CurrentDomains(context.Context, int64) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.domains), nil
}

func (f *fakeCaddy) ReadProjectHandler(context.Context, int64) (caddy.ProjectHandlerSnapshot, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.route {
		return caddy.ProjectHandlerSnapshot{}, false, nil
	}
	handler := f.handler
	if handler == "" && f.upstream != "" {
		handler = "reverse_proxy"
	}
	dial := f.dial
	if dial == "" && f.upstream != "" {
		dial = f.upstream + ":3000"
	}
	upstreams := 0
	if dial != "" {
		upstreams = 1
	}
	markerCount := 0
	if f.deploymentMarker != "" {
		markerCount = 1
	}
	return caddy.ProjectHandlerSnapshot{
		Handler: handler, Dial: dial, UpstreamCount: upstreams,
		Deployment: f.deploymentMarker, DeploymentHeaderCount: markerCount,
	}, true, nil
}

func (f *fakeCaddy) RestoreProjectHandler(_ context.Context, _ int64, snapshot caddy.ProjectHandlerSnapshot) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.route = true
	f.handler = snapshot.Handler
	f.dial = snapshot.Dial
	f.deploymentMarker = snapshot.Deployment
	f.upstream = snapshot.Dial
	if at := strings.LastIndexByte(f.upstream, ':'); at >= 0 {
		f.upstream = f.upstream[:at]
	}
	f.restoreCalls++
	f.mutations++
	return nil
}

func (f *fakeCaddy) CurrentStableRouterUpstream(context.Context, int64) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.upstream, nil
}

func (f *fakeCaddy) InstallStableRouterHandler(_ context.Context, projectID int64, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.installStableErr != nil {
		return f.installStableErr
	}
	f.upstream = caddy.StableRouterUpstream(projectID)
	f.handler = "reverse_proxy"
	f.dial = caddy.StableRouterDialAddress(projectID)
	f.deploymentMarker = ""
	f.mutations++
	return nil
}

func (f *fakeCaddy) EnsureStableRouterHandler(_ context.Context, projectID int64, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.upstream != caddy.StableRouterUpstream(projectID) {
		f.upstream = caddy.StableRouterUpstream(projectID)
		f.mutations++
	}
	return nil
}

func (f *fakeCaddy) VerifyStableRouterHandler(_ context.Context, projectID int64, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.verifyStableErr != nil {
		return f.verifyStableErr
	}
	if f.upstream != caddy.StableRouterUpstream(projectID) {
		return errors.New("stable handler mismatch")
	}
	return nil
}

func (f *fakeCaddy) mutationCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.mutations
}
