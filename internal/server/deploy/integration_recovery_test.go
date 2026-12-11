//go:build integration

package deploy

import (
	"context"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	dockerclient "github.com/heyblueteam/cobalt/internal/server/docker"
	"github.com/heyblueteam/cobalt/pkg/cobaltapi"
	"github.com/heyblueteam/cobalt/pkg/testutil/integration"
)

func TestStableRouter_DaemonCrashBeforeCommit(t *testing.T) {
	suite := integration.Current(t)
	projectName := suite.ProjectName("crash-before-commit")
	domain := projectName + ".test"
	project := suite.CreateProject(t, projectName, domain)

	deploymentA := suite.Deploy(t, projectName, suite.Fixture.CommitA)
	deploymentA = suite.WaitDeploymentStatus(t, deploymentA.ID, cobaltapi.StateSuccess, 5*time.Minute)
	routeA := suite.MigrateRoute(t, projectName)
	routeA = suite.WaitRoute(t, projectName, 30*time.Second, func(status cobaltapi.RouteStatus) bool {
		return status.Mode == "router" && status.DesiredRevision == 2 && status.ObservedRevision == 2 &&
			status.Active.DeploymentID == deploymentA.ID && status.Candidate == nil
	})
	routerBefore := assertStableRoute(t, suite, project, deploymentA, routeA, 2)
	handlerBefore := assertStableCaddyHandler(t, suite, project.ID)

	deploymentB := suite.Deploy(t, projectName, suite.Fixture.CommitB)
	barrierCtx, barrierCancel := context.WithTimeout(context.Background(), 5*time.Minute)
	oldDaemonTask, err := suite.ArmBarrier(barrierCtx, project.ID, deploymentB.ID, integration.BarrierCandidateReady)
	if err != nil {
		barrierCancel()
		t.Fatalf("arm candidate-ready barrier: %v", err)
	}
	monitorCtx, stopMonitor := context.WithCancel(context.Background())
	monitorDone := monitorPublicIdentity(monitorCtx, suite, domain, "A")
	newDaemonTask, err := suite.WaitBarrierCrash(
		barrierCtx, project.ID, deploymentB.ID, integration.BarrierCandidateReady, oldDaemonTask,
	)
	barrierCancel()
	if err != nil {
		stopMonitor()
		<-monitorDone
		t.Fatalf("candidate-ready daemon crash: %v", err)
	}
	if newDaemonTask == oldDaemonTask {
		t.Fatalf("daemon task did not change after candidate-ready crash: %s", oldDaemonTask)
	}

	failedB := suite.WaitDeploymentStatus(t, deploymentB.ID, cobaltapi.StateFailed, 3*time.Minute)
	if failedB.Status != cobaltapi.StateFailed {
		t.Fatalf("recovered pre-commit deployment status = %q, want failed", failedB.Status)
	}
	routeRecovered := suite.WaitRoute(t, projectName, 45*time.Second, func(status cobaltapi.RouteStatus) bool {
		return status.Mode == "router" && status.DesiredRevision == 4 && status.ObservedRevision == 4 &&
			status.Active.DeploymentID == deploymentA.ID && status.Candidate == nil
	})
	assertStableRoute(t, suite, project, deploymentA, routeRecovered, 4)
	assertStablePublicIdentity(t, suite, domain, "A", deploymentA.Number, 4)
	stopMonitor()
	if monitorErr := <-monitorDone; monitorErr != nil {
		t.Fatalf("pre-commit crash exposed B or interrupted A: %v", monitorErr)
	}

	candidateService := dockerclient.ServiceName(projectName, deploymentB.Number, "web")
	candidateNetwork := dockerclient.NetworkName(projectName, deploymentB.Number)
	waitGenerationAbsent(t, suite, candidateService, candidateNetwork, 90*time.Second)
	if exists, err := suite.ServiceExists(context.Background(), dockerclient.ServiceName(projectName, deploymentA.Number, "web")); err != nil || !exists {
		t.Fatalf("active A service after pre-commit recovery: exists=%t error=%v", exists, err)
	}
	assertStableInfrastructureUnchanged(t, suite, project.ID, routerBefore, handlerBefore)
}

func TestStableRouter_DaemonCrashAfterCommit(t *testing.T) {
	suite := integration.Current(t)
	projectName := suite.ProjectName("crash-after-commit")
	domain := projectName + ".test"
	project := suite.CreateProject(t, projectName, domain)

	deploymentA := suite.Deploy(t, projectName, suite.Fixture.CommitA)
	deploymentA = suite.WaitDeploymentStatus(t, deploymentA.ID, cobaltapi.StateSuccess, 5*time.Minute)
	routeA := suite.MigrateRoute(t, projectName)
	routeA = suite.WaitRoute(t, projectName, 30*time.Second, func(status cobaltapi.RouteStatus) bool {
		return status.Mode == "router" && status.DesiredRevision == 2 && status.ObservedRevision == 2 &&
			status.Active.DeploymentID == deploymentA.ID && status.Candidate == nil
	})
	routerBefore := assertStableRoute(t, suite, project, deploymentA, routeA, 2)
	handlerBefore := assertStableCaddyHandler(t, suite, project.ID)

	deploymentB := suite.Deploy(t, projectName, suite.Fixture.CommitB)
	barrierCtx, barrierCancel := context.WithTimeout(context.Background(), 5*time.Minute)
	oldDaemonTask, err := suite.ArmBarrier(barrierCtx, project.ID, deploymentB.ID, integration.BarrierRouteCommitted)
	if err != nil {
		barrierCancel()
		t.Fatalf("arm route-committed barrier: %v", err)
	}
	newDaemonTask, err := suite.WaitBarrierCrash(
		barrierCtx, project.ID, deploymentB.ID, integration.BarrierRouteCommitted, oldDaemonTask,
	)
	barrierCancel()
	if err != nil {
		t.Fatalf("route-committed daemon crash: %v", err)
	}
	if newDaemonTask == oldDaemonTask {
		t.Fatalf("daemon task did not change after route-committed crash: %s", oldDaemonTask)
	}

	succeededB := suite.WaitDeploymentStatus(t, deploymentB.ID, cobaltapi.StateSuccess, 3*time.Minute)
	if succeededB.Status != cobaltapi.StateSuccess {
		t.Fatalf("recovered committed deployment status = %q, want success", succeededB.Status)
	}
	routeB := suite.WaitRoute(t, projectName, 45*time.Second, func(status cobaltapi.RouteStatus) bool {
		return status.Mode == "router" && status.DesiredRevision == 4 && status.ObservedRevision == 4 &&
			status.Active.DeploymentID == deploymentB.ID && status.Candidate == nil
	})
	assertStableRoute(t, suite, project, deploymentB, routeB, 4)
	assertStablePublicIdentity(t, suite, domain, "B", deploymentB.Number, 4)
	drainA := waitCompletedDrain(t, suite, projectName, deploymentA, 4)
	if drainA.State != "complete" || drainA.ForcedAt != nil {
		t.Fatalf("A drain after committed recovery = %+v, want unforced complete", drainA)
	}
	if exists, err := suite.ServiceExists(context.Background(), dockerclient.ServiceName(projectName, deploymentA.Number, "web")); err != nil || !exists {
		t.Fatalf("legacy A was prematurely removed after committed recovery: exists=%t error=%v", exists, err)
	}
	assertStableInfrastructureUnchanged(t, suite, project.ID, routerBefore, handlerBefore)
}

func monitorPublicIdentity(ctx context.Context, suite *integration.Suite, domain, want string) <-chan error {
	done := make(chan error, 1)
	go func() {
		defer close(done)
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				done <- nil
				return
			case <-ticker.C:
				requestCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
				response, err := suite.Public(requestCtx, domain, "/identity")
				cancel()
				if err != nil {
					done <- err
					return
				}
				identity := strings.TrimSpace(string(response.Body))
				if response.Status != http.StatusOK || identity != want {
					done <- fmt.Errorf("status=%d identity=%q deployment=%q revision=%q", response.Status, identity,
						response.Header.Get("X-Cobalt-Deployment"), response.Header.Get("X-Cobalt-Route-Revision"))
					return
				}
			}
		}
	}()
	return done
}

func waitGenerationAbsent(t testing.TB, suite *integration.Suite, service, network string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		serviceExists, serviceErr := suite.ServiceExists(context.Background(), service)
		networkExists, networkErr := suite.NetworkExists(context.Background(), network)
		if serviceErr != nil || networkErr != nil {
			t.Fatalf("inspect recovered candidate resources: service_error=%v network_error=%v", serviceErr, networkErr)
		}
		if !serviceExists && !networkExists {
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
	t.Fatalf("candidate generation still exists after %s: service=%s network=%s", timeout, service, network)
}

func assertStableInfrastructureUnchanged(
	t testing.TB,
	suite *integration.Suite,
	projectID int64,
	wantRouter integration.SwarmService,
	wantHandler integration.StableCaddyHandler,
) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	router, err := suite.InspectSwarmService(ctx, dockerclient.RouterServiceName(projectID))
	if err != nil {
		t.Fatalf("inspect stable router after recovery: %v", err)
	}
	handler, err := suite.InspectStableCaddyHandler(ctx, projectID)
	if err != nil {
		t.Fatalf("inspect stable Caddy handler after recovery: %v", err)
	}
	if router.ID != wantRouter.ID || !reflect.DeepEqual(router.VIPs, wantRouter.VIPs) {
		t.Fatalf("router identity changed across daemon crash: before=%+v after=%+v", wantRouter, router)
	}
	if handler.RedactedDocument != wantHandler.RedactedDocument {
		t.Fatalf("Caddy handler changed across daemon crash:\nbefore=%s\nafter=%s", wantHandler.RedactedDocument, handler.RedactedDocument)
	}
}
