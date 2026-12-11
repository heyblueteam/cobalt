package routing

import (
	"context"
	"errors"
	"testing"

	"github.com/heyblueteam/cobalt/internal/routerproto"
	"github.com/heyblueteam/cobalt/internal/server/caddy"
	"github.com/heyblueteam/cobalt/internal/server/store"
)

func TestRecoverPreparedTransitionCompensatesBeforeFailing(t *testing.T) {
	db, project, _, targetA := routerFixture(t, "project", "project")
	deploymentB, _ := prepareRecoveryTransition(t, db, project)
	db.domains[project.ID] = []string{"project.test"}
	manager := recoveryManager(t, db, func(_ context.Context, _ string) (ProbeResult, error) {
		return ProbeResult{Deployment: "1", RouteRevision: 3, StatusCode: 200}, nil
	})

	disposition, err := manager.RecoverDeployment(context.Background(), deploymentB)
	if err != nil || disposition != RecoveryFailed {
		t.Fatalf("RecoverDeployment = %q, %v", disposition, err)
	}
	if got := db.activeTarget(); got != targetA {
		t.Fatalf("active target = %+v, want A %+v", got, targetA)
	}
	if db.route.DesiredRevision != 3 || db.route.CandidateTarget != nil {
		t.Fatalf("compensated route = %+v", db.route)
	}
	if events := db.eventNames(); !ordered(events, "prepare", "compensate", "observe-compensation") {
		t.Fatalf("events = %v", events)
	}
}

func TestRecoverCommittedTransitionRollsForwardWhenExactlyVerified(t *testing.T) {
	db, project, _, _ := routerFixture(t, "project", "project")
	deploymentB, targetB := prepareRecoveryTransition(t, db, project)
	commitRecoveryTransition(t, db)
	db.domains[project.ID] = []string{"project.test"}
	manager := recoveryManager(t, db, func(_ context.Context, _ string) (ProbeResult, error) {
		return ProbeResult{Deployment: "2", RouteRevision: 3, StatusCode: 204}, nil
	})

	disposition, err := manager.RecoverDeployment(context.Background(), deploymentB)
	if err != nil || disposition != RecoverySucceeded {
		t.Fatalf("RecoverDeployment = %q, %v", disposition, err)
	}
	if got := db.activeTarget(); got != targetB {
		t.Fatalf("active target = %+v, want B %+v", got, targetB)
	}
	if count(db.eventNames(), "compensate") != 0 {
		t.Fatalf("verified commit was compensated: %v", db.eventNames())
	}
}

func TestRecoverCommittedTransitionCompensatesWhenNotVerifiable(t *testing.T) {
	db, project, _, targetA := routerFixture(t, "project", "project")
	deploymentB, _ := prepareRecoveryTransition(t, db, project)
	commitRecoveryTransition(t, db)
	db.domains[project.ID] = []string{"project.test"}
	manager := recoveryManager(t, db, func(_ context.Context, _ string) (ProbeResult, error) {
		if db.activeTarget() == targetA {
			return ProbeResult{Deployment: "1", RouteRevision: 4, StatusCode: 200}, nil
		}
		return ProbeResult{Deployment: "1", RouteRevision: 3, StatusCode: 200}, nil
	})

	disposition, err := manager.RecoverDeployment(context.Background(), deploymentB)
	if err != nil || disposition != RecoveryFailed {
		t.Fatalf("RecoverDeployment = %q, %v", disposition, err)
	}
	if got := db.activeTarget(); got != targetA {
		t.Fatalf("active target = %+v, want compensated A %+v", got, targetA)
	}
	if db.route.DesiredRevision != 4 || count(db.eventNames(), "compensate") != 1 {
		t.Fatalf("route/events = %+v / %v", db.route, db.eventNames())
	}
}

func TestRecoverCompensationIsIdempotentAfterLostWriteResponse(t *testing.T) {
	db, project, _, targetA := routerFixture(t, "project", "project")
	deploymentB, _ := prepareRecoveryTransition(t, db, project)
	db.domains[project.ID] = []string{"project.test"}
	db.compensateResponseErr = errors.New("response lost after commit")
	manager := recoveryManager(t, db, func(_ context.Context, _ string) (ProbeResult, error) {
		return ProbeResult{Deployment: "1", RouteRevision: 3, StatusCode: 200}, nil
	})

	for attempt := 1; attempt <= 2; attempt++ {
		disposition, err := manager.RecoverDeployment(context.Background(), deploymentB)
		if err != nil || disposition != RecoveryFailed {
			t.Fatalf("attempt %d: RecoverDeployment = %q, %v", attempt, disposition, err)
		}
	}
	if got := db.activeTarget(); got != targetA {
		t.Fatalf("active target = %+v, want A %+v", got, targetA)
	}
	if db.route.DesiredRevision != 3 || count(db.eventNames(), "compensate") != 1 {
		t.Fatalf("non-idempotent route/events = %+v / %v", db.route, db.eventNames())
	}
}

func TestRecoverUnknownPreparedStateDoesNotMutateEitherGeneration(t *testing.T) {
	db, project, _, targetA := routerFixture(t, "project", "project")
	deploymentB, targetB := prepareRecoveryTransition(t, db, project)
	db.route.DesiredRevision++
	db.domains[project.ID] = []string{"project.test"}
	manager := recoveryManager(t, db, func(context.Context, string) (ProbeResult, error) {
		return ProbeResult{}, errors.New("must not probe")
	})

	if disposition, err := manager.RecoverDeployment(context.Background(), deploymentB); err == nil || disposition != "" {
		t.Fatalf("RecoverDeployment = %q, %v", disposition, err)
	}
	if db.route.ActiveTarget.Target != targetA || db.route.CandidateTarget == nil || db.route.CandidateTarget.Target != targetB {
		t.Fatalf("unknown state changed viable targets: %+v", db.route)
	}
	if count(db.eventNames(), "compensate") != 0 {
		t.Fatalf("unknown state was mutated: %v", db.eventNames())
	}
}

func prepareRecoveryTransition(t *testing.T, db *fakeStore, project store.Project) (store.Deployment, routerproto.TargetV1) {
	t.Helper()
	deployment := store.Deployment{ID: 102, ProjectID: project.ID, Number: 2}
	target := httpTarget(project.ID, project.Name, deployment, 3000)
	stored := mustRouteTarget(t, target)
	if _, err := db.PrepareProjectRouteCandidate(context.Background(), project.ID, deployment.ID, db.route.DesiredRevision, stored); err != nil {
		t.Fatalf("PrepareProjectRouteCandidate: %v", err)
	}
	return deployment, target
}

func commitRecoveryTransition(t *testing.T, db *fakeStore) {
	t.Helper()
	if _, err := db.CommitProjectRoute(context.Background(), db.route.ProjectID, db.transition.DeploymentID, db.route.DesiredRevision, 2000); err != nil {
		t.Fatalf("CommitProjectRoute: %v", err)
	}
}

func recoveryManager(t *testing.T, db *fakeStore, probe ProberFunc) *Manager {
	t.Helper()
	return testManager(t, db, newFakeDocker(), &fakeCaddy{
		route: true, domains: []string{"project.test"}, upstream: caddy.StableRouterUpstream(db.route.ProjectID),
	}, probe)
}
