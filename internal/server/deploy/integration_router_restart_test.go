//go:build integration

package deploy

import (
	"context"
	"reflect"
	"testing"
	"time"

	dockerclient "github.com/heyblueteam/cobalt/internal/server/docker"
	"github.com/heyblueteam/cobalt/pkg/cobaltapi"
	"github.com/heyblueteam/cobalt/pkg/testutil/integration"
)

func TestStableRouter_RouterRestartUsesCachedRevision(t *testing.T) {
	suite := integration.Current(t)
	projectName := suite.ProjectName("router-cache")
	domain := projectName + ".test"
	project := suite.CreateProject(t, projectName, domain)

	deployment := suite.Deploy(t, projectName, suite.Fixture.CommitA)
	deployment = suite.WaitDeploymentStatus(t, deployment.ID, cobaltapi.StateSuccess, 5*time.Minute)
	route := suite.MigrateRoute(t, projectName)
	route = suite.WaitRoute(t, projectName, 30*time.Second, func(status cobaltapi.RouteStatus) bool {
		return status.Mode == "router" && status.DesiredRevision == 2 && status.ObservedRevision == 2 &&
			status.Active.DeploymentID == deployment.ID && status.ObservedBootID != nil
	})
	routerBefore := assertStableRoute(t, suite, project, deployment, route, 2)
	oldBootID := *route.ObservedBootID

	client := integration.NewPinnedCaddyHTTP2Client(suite, domain)
	defer client.Close()
	requestCtx, requestCancel := context.WithTimeout(context.Background(), 15*time.Second)
	responseA, err := client.Get(requestCtx, "/identity")
	requestCancel()
	if err != nil {
		t.Fatalf("initial cached-route request: %v", err)
	}
	assertStableHTTPResponse(t, responseA, "A\n", deployment.Number, 2)
	connectionBefore := client.Snapshot()
	assertOneHTTP2Connection(t, connectionBefore)

	controlCtx, controlCancel := context.WithTimeout(context.Background(), 3*time.Minute)
	pausedTask, err := suite.PauseDaemon(controlCtx)
	if err != nil {
		controlCancel()
		t.Fatalf("pause daemon control plane: %v", err)
	}
	paused := true
	defer func() {
		if paused {
			cleanupCtx, cancel := context.WithTimeout(context.Background(), time.Minute)
			_ = suite.UnpauseDaemon(cleanupCtx, pausedTask)
			cancel()
		}
	}()

	routerName := dockerclient.RouterServiceName(project.ID)
	oldTask, newTask, err := suite.RestartServiceTask(controlCtx, routerName)
	if err != nil {
		controlCancel()
		t.Fatalf("restart router while control unavailable: %v", err)
	}
	if oldTask == newTask {
		controlCancel()
		t.Fatalf("router task did not change: %s", oldTask)
	}

	requestCtx, requestCancel = context.WithTimeout(context.Background(), 15*time.Second)
	responseCached, err := client.Get(requestCtx, "/identity")
	requestCancel()
	if err != nil {
		controlCancel()
		t.Fatalf("cached route after router restart: %v", err)
	}
	assertStableHTTPResponse(t, responseCached, "A\n", deployment.Number, 2)
	connectionAfter := client.Snapshot()
	assertOneHTTP2Connection(t, connectionAfter)
	if !reflect.DeepEqual(connectionAfter.Connections, connectionBefore.Connections) {
		controlCancel()
		t.Fatalf("Caddy HTTP/2 connection changed across router restart: before=%+v after=%+v", connectionBefore, connectionAfter)
	}

	if err := suite.UnpauseDaemon(controlCtx, pausedTask); err != nil {
		controlCancel()
		t.Fatalf("restore daemon control plane: %v", err)
	}
	paused = false
	controlCancel()

	converged := suite.WaitRoute(t, projectName, 45*time.Second, func(status cobaltapi.RouteStatus) bool {
		return status.DesiredRevision == 2 && status.ObservedRevision == 2 &&
			status.Active.DeploymentID == deployment.ID && status.ObservedBootID != nil &&
			*status.ObservedBootID != oldBootID
	})
	routerAfter := assertStableRoute(t, suite, project, deployment, converged, 2)
	if routerAfter.ID != routerBefore.ID || !reflect.DeepEqual(routerAfter.VIPs, routerBefore.VIPs) {
		t.Fatalf("router service identity changed across task restart: before=%+v after=%+v", routerBefore, routerAfter)
	}
}
