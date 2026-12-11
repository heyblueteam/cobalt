//go:build integration

package deploy

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	dockerclient "github.com/heyblueteam/cobalt/internal/server/docker"
	"github.com/heyblueteam/cobalt/pkg/cobaltapi"
	"github.com/heyblueteam/cobalt/pkg/testutil/integration"
)

func TestStableRouter_ProjectRenameAndDelete(t *testing.T) {
	suite := integration.Current(t)
	originalName := suite.ProjectName("lifecycle")
	renamedName := originalName + "-renamed"
	domain := originalName + ".test"
	project := suite.CreateProject(t, originalName, domain)

	deploymentA := suite.Deploy(t, originalName, suite.Fixture.CommitA)
	deploymentA = suite.WaitDeploymentStatus(t, deploymentA.ID, cobaltapi.StateSuccess, 5*time.Minute)
	routeA := suite.MigrateRoute(t, originalName)
	routeA = suite.WaitRoute(t, originalName, 30*time.Second, func(status cobaltapi.RouteStatus) bool {
		return status.Mode == "router" && status.DesiredRevision == 2 && status.ObservedRevision == 2 &&
			status.Active.DeploymentID == deploymentA.ID
	})
	routerBefore := assertStableRoute(t, suite, project, deploymentA, routeA, 2)
	handlerBefore := assertStableCaddyHandler(t, suite, project.ID)

	renamed := suite.RenameProject(t, originalName, renamedName, project.ID)
	routeRenamed := suite.MustRoute(t, renamedName)
	if routeRenamed.Active.ProjectName != originalName || routeRenamed.Active.Host != dockerclient.ServiceName(originalName, 1, "web") {
		t.Fatalf("rename rewrote active immutable target: %+v", routeRenamed.Active)
	}
	assertStableInfrastructureUnchanged(t, suite, project.ID, routerBefore, handlerBefore)
	assertStablePublicIdentity(t, suite, domain, "A", deploymentA.Number, 2)

	deploymentB := suite.Deploy(t, renamedName, suite.Fixture.CommitB)
	deploymentB = suite.WaitDeploymentStatus(t, deploymentB.ID, cobaltapi.StateSuccess, 5*time.Minute)
	routeB := suite.WaitRoute(t, renamedName, 30*time.Second, func(status cobaltapi.RouteStatus) bool {
		return status.DesiredRevision == 4 && status.ObservedRevision == 4 && status.Active.DeploymentID == deploymentB.ID
	})
	assertStableRoute(t, suite, renamed, deploymentB, routeB, 4)
	assertStablePublicIdentity(t, suite, domain, "B", deploymentB.Number, 4)

	suite.RemoveDomain(t, renamedName, domain)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	handlerExists, err := suite.CaddyProjectHandlerExists(ctx, project.ID)
	cancel()
	if err != nil || handlerExists {
		t.Fatalf("Caddy handler after last-domain removal: exists=%t error=%v", handlerExists, err)
	}
	if service, err := suite.InspectSwarmService(context.Background(), dockerclient.RouterServiceName(project.ID)); err != nil || !service.Exists || service.ID != routerBefore.ID {
		t.Fatalf("router was not retained without domains: service=%+v error=%v", service, err)
	}

	suite.AddDomain(t, renamedName, domain)
	assertStablePublicIdentity(t, suite, domain, "B", deploymentB.Number, 4)
	handlerAfter := assertStableCaddyHandler(t, suite, project.ID)
	if handlerAfter.RedactedDocument != handlerBefore.RedactedDocument {
		t.Fatalf("re-added domain changed stable handler:\nbefore=%s\nafter=%s", handlerBefore.RedactedDocument, handlerAfter.RedactedDocument)
	}

	suite.DeleteProject(t, renamedName, project.ID)
	assertDeletedProjectResources(t, suite, project.ID, originalName, renamedName, deploymentA.Number, deploymentB.Number)

	recreated := suite.CreateProjectWithoutDomain(t, renamedName)
	if recreated.ID == project.ID {
		t.Fatalf("same-name recreation reused deleted project ID %d", project.ID)
	}
	status, err := suite.API(context.Background(), http.MethodGet, "/api/projects/"+renamedName+"/route", nil)
	if err != nil {
		t.Fatalf("route status for recreated project: %v", err)
	}
	if status.Status != http.StatusNotFound {
		t.Fatalf("recreated project inherited route state: status=%d body=%s", status.Status, status.Body)
	}
}

func assertDeletedProjectResources(
	t testing.TB,
	suite *integration.Suite,
	projectID int64,
	originalName, renamedName string,
	deploymentNumbers ...int,
) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	handlerExists, err := suite.CaddyProjectHandlerExists(ctx, projectID)
	if err != nil || handlerExists {
		t.Fatalf("deleted Caddy handler: exists=%t error=%v", handlerExists, err)
	}
	if exists, err := suite.ServiceExists(ctx, dockerclient.RouterServiceName(projectID)); err != nil || exists {
		t.Fatalf("deleted router service: exists=%t error=%v", exists, err)
	}
	for _, number := range deploymentNumbers {
		for _, name := range []string{originalName, renamedName} {
			if exists, err := suite.ServiceExists(ctx, dockerclient.ServiceName(name, number, "web")); err != nil || exists {
				t.Fatalf("deleted generation service %s #%d: exists=%t error=%v", name, number, exists, err)
			}
			if exists, err := suite.NetworkExists(ctx, dockerclient.NetworkName(name, number)); err != nil || exists {
				t.Fatalf("deleted generation network %s #%d: exists=%t error=%v", name, number, exists, err)
			}
		}
	}
	for _, name := range []string{dockerclient.RouterStateVolumeName(projectID), dockerclient.RouterStaticVolumeName(projectID)} {
		out, err := integration.DockerOutput(ctx, "volume", "ls", "--filter", "name=^"+name+"$", "--format", "{{.Name}}")
		if err != nil || strings.TrimSpace(out) != "" {
			t.Fatalf("deleted router volume %s: output=%q error=%v", name, out, err)
		}
	}
	for _, name := range []string{
		dockerclient.RouterControlSecretName(projectID, 1),
		dockerclient.RouterDataSecretName(projectID, 1),
	} {
		out, err := integration.DockerOutput(ctx, "secret", "ls", "--filter", "name=^"+name+"$", "--format", "{{.Name}}")
		if err != nil || strings.TrimSpace(out) != "" {
			t.Fatalf("deleted router secret %s: output=%q error=%v", name, out, err)
		}
	}
}
