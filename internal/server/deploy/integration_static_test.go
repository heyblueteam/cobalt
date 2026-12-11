//go:build integration

package deploy

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/heyblueteam/cobalt/internal/routerproto"
	dockerclient "github.com/heyblueteam/cobalt/internal/server/docker"
	"github.com/heyblueteam/cobalt/pkg/cobaltapi"
	"github.com/heyblueteam/cobalt/pkg/testutil/integration"
)

func TestStableRouter_StaticAndGeneratorRollback(t *testing.T) {
	suite := integration.Current(t)
	projectName := suite.ProjectName("static")
	domain := projectName + ".test"
	project := suite.CreateProjectWithoutDomain(t, projectName)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	if exists, err := suite.CaddyProjectHandlerExists(ctx, project.ID); err != nil || exists {
		cancel()
		t.Fatalf("never-deployed project Caddy handler: exists=%t error=%v", exists, err)
	}
	cancel()

	none := suite.MigrateRoute(t, projectName)
	noneTarget := cobaltapi.RouteTarget{Kind: "none"}
	if none.DesiredRevision != 2 {
		t.Fatalf("none migration revision = %d, want 2", none.DesiredRevision)
	}
	none = waitExactStableTarget(t, suite, project, noneTarget, 2, "")
	routerIdentity := none.RouterService
	if none.ObservedActiveDeploymentID != nil {
		t.Fatalf("none migration observed deployment = %v, want nil", *none.ObservedActiveDeploymentID)
	}

	suite.AddDomain(t, projectName, domain)
	noneWithDomain := waitExactStableTarget(t, suite, project, noneTarget, 2, dockerclient.RouterServiceName(project.ID))
	assertSameRouterService(t, routerIdentity, noneWithDomain.RouterService)
	stableHandler := assertStableCaddyHandler(t, suite, project.ID)
	client := integration.NewPinnedCaddyHTTP2Client(suite, domain)
	defer client.Close()
	assertExactRoutedResponse(t, client, http.MethodGet, "/", nil, http.StatusServiceUnavailable,
		"no active target\n", "none", 2)

	volume := dockerclient.RouterStaticVolumeName(project.ID)
	assertRouterStaticVolume(t, suite, volume, project.ID)

	staticA := deployFixtureCommit(t, suite, projectName, suite.Fixture.StaticA, 1, cobaltapi.StateSuccess)
	staticATarget := staticRouteTarget(project, staticA)
	wantRevision := int64(4)
	staticARoute := waitExactStableTarget(t, suite, project, staticATarget, wantRevision, dockerclient.RouterServiceName(project.ID))
	assertSameRouterService(t, routerIdentity, staticARoute.RouterService)
	assertStableHandlerUnchanged(t, suite, project.ID, stableHandler)
	assertStaticHTTPContract(t, client, "static-A immutable body\n", "static-A asset\n", staticA.Number, wantRevision)
	assertRouterStaticKey(t, suite, volume, project.ID, staticA.ID, "static-A immutable body", "static-A asset")

	staticBroken := deployFixtureCommit(t, suite, projectName, suite.Fixture.StaticBroken, 2, cobaltapi.StateFailed)
	assertFailedStaticDidNotActivate(t, suite, client, project, volume, staticBroken, staticATarget, wantRevision,
		"static-A immutable body\n", `archive publicPath "missing"`)

	staticB := deployFixtureCommit(t, suite, projectName, suite.Fixture.StaticB, 3, cobaltapi.StateSuccess)
	staticBTarget := staticRouteTarget(project, staticB)
	wantRevision += 2
	staticBRoute := waitExactStableTarget(t, suite, project, staticBTarget, wantRevision, dockerclient.RouterServiceName(project.ID))
	assertSameRouterService(t, routerIdentity, staticBRoute.RouterService)
	assertStableHandlerUnchanged(t, suite, project.ID, stableHandler)
	assertStaticHTTPContract(t, client, "static-B immutable body\n", "static-B asset\n", staticB.Number, wantRevision)
	assertRouterStaticKey(t, suite, volume, project.ID, staticB.ID, "static-B immutable body", "static-B asset")
	assertVolumeFile(t, suite, volume, routerStaticFile(project.ID, staticA.ID, "index.html"), "static-A immutable body")

	rollbackStaticA := rollbackFixtureDeployment(t, suite, projectName, staticA, 4)
	rollbackStaticATarget := staticRouteTarget(project, rollbackStaticA)
	wantRevision += 2
	rollbackStaticARoute := waitExactStableTarget(t, suite, project, rollbackStaticATarget, wantRevision, dockerclient.RouterServiceName(project.ID))
	assertSameRouterService(t, routerIdentity, rollbackStaticARoute.RouterService)
	assertStableHandlerUnchanged(t, suite, project.ID, stableHandler)
	assertStaticHTTPContract(t, client, "static-A immutable body\n", "static-A asset\n", rollbackStaticA.Number, wantRevision)
	assertRouterStaticKey(t, suite, volume, project.ID, rollbackStaticA.ID, "static-A immutable body", "static-A asset")
	if rollbackStaticATarget.StaticKey == staticATarget.StaticKey {
		t.Fatalf("static rollback reused source key %q instead of deployment ID %d", staticATarget.StaticKey, rollbackStaticA.ID)
	}

	generatorA := deployFixtureCommit(t, suite, projectName, suite.Fixture.GeneratorA, 5, cobaltapi.StateSuccess)
	generatorATarget := staticRouteTarget(project, generatorA)
	wantRevision += 2
	generatorARoute := waitExactStableTarget(t, suite, project, generatorATarget, wantRevision, dockerclient.RouterServiceName(project.ID))
	assertSameRouterService(t, routerIdentity, generatorARoute.RouterService)
	assertStableHandlerUnchanged(t, suite, project.ID, stableHandler)
	assertStaticHTTPContract(t, client, "generator-A immutable body\n", "generator-A asset\n", generatorA.Number, wantRevision)
	assertRouterStaticKey(t, suite, volume, project.ID, generatorA.ID, "generator-A immutable body", "generator-A asset")
	assertVolumePathMissing(t, suite, volume, "index.html")

	generatorBroken := deployFixtureCommit(t, suite, projectName, suite.Fixture.GeneratorBroken, 6, cobaltapi.StateFailed)
	assertFailedStaticDidNotActivate(t, suite, client, project, volume, generatorBroken, generatorATarget, wantRevision,
		"generator-A immutable body\n", "exit status 17")

	generatorB := deployFixtureCommit(t, suite, projectName, suite.Fixture.GeneratorB, 7, cobaltapi.StateSuccess)
	generatorBTarget := staticRouteTarget(project, generatorB)
	wantRevision += 2
	generatorBRoute := waitExactStableTarget(t, suite, project, generatorBTarget, wantRevision, dockerclient.RouterServiceName(project.ID))
	assertSameRouterService(t, routerIdentity, generatorBRoute.RouterService)
	assertStableHandlerUnchanged(t, suite, project.ID, stableHandler)
	assertStaticHTTPContract(t, client, "generator-B immutable body\n", "generator-B asset\n", generatorB.Number, wantRevision)
	assertRouterStaticKey(t, suite, volume, project.ID, generatorB.ID, "generator-B immutable body", "generator-B asset")

	rollbackGeneratorA := rollbackFixtureDeployment(t, suite, projectName, generatorA, 8)
	rollbackGeneratorATarget := staticRouteTarget(project, rollbackGeneratorA)
	wantRevision += 2
	rollbackGeneratorARoute := waitExactStableTarget(t, suite, project, rollbackGeneratorATarget, wantRevision, dockerclient.RouterServiceName(project.ID))
	assertSameRouterService(t, routerIdentity, rollbackGeneratorARoute.RouterService)
	assertStableHandlerUnchanged(t, suite, project.ID, stableHandler)
	assertStaticHTTPContract(t, client, "generator-A immutable body\n", "generator-A asset\n", rollbackGeneratorA.Number, wantRevision)
	assertRouterStaticKey(t, suite, volume, project.ID, rollbackGeneratorA.ID, "generator-A immutable body", "generator-A asset")
	if rollbackGeneratorATarget.StaticKey == generatorATarget.StaticKey {
		t.Fatalf("generator rollback reused source key %q", generatorATarget.StaticKey)
	}

	rollbackAcrossTypes := rollbackFixtureDeployment(t, suite, projectName, staticB, 9)
	rollbackAcrossTypesTarget := staticRouteTarget(project, rollbackAcrossTypes)
	wantRevision += 2
	finalRoute := waitExactStableTarget(t, suite, project, rollbackAcrossTypesTarget, wantRevision, dockerclient.RouterServiceName(project.ID))
	assertSameRouterService(t, routerIdentity, finalRoute.RouterService)
	assertStableHandlerUnchanged(t, suite, project.ID, stableHandler)
	assertStaticHTTPContract(t, client, "static-B immutable body\n", "static-B asset\n", rollbackAcrossTypes.Number, wantRevision)
	assertRouterStaticKey(t, suite, volume, project.ID, rollbackAcrossTypes.ID, "static-B immutable body", "static-B asset")

	for deploymentID, body := range map[int64]string{
		staticA.ID:             "static-A immutable body",
		staticB.ID:             "static-B immutable body",
		rollbackStaticA.ID:     "static-A immutable body",
		generatorA.ID:          "generator-A immutable body",
		generatorB.ID:          "generator-B immutable body",
		rollbackGeneratorA.ID:  "generator-A immutable body",
		rollbackAcrossTypes.ID: "static-B immutable body",
	} {
		assertVolumeFile(t, suite, volume, routerStaticFile(project.ID, deploymentID, "index.html"), body)
	}
	assertOneHTTP2Connection(t, client.Snapshot())
}

func deployFixtureCommit(
	t testing.TB,
	suite *integration.Suite,
	project, commit string,
	wantNumber int,
	wantStatus cobaltapi.State,
) cobaltapi.Deployment {
	t.Helper()
	deployment := suite.Deploy(t, project, commit)
	deployment = suite.WaitDeploymentStatus(t, deployment.ID, wantStatus, 5*time.Minute)
	if deployment.Number != wantNumber || deployment.CommitSHA != commit || deployment.Status != wantStatus {
		t.Fatalf("deployment = %+v, want #%d commit %s status %s", deployment, wantNumber, commit, wantStatus)
	}
	return deployment
}

func rollbackFixtureDeployment(
	t testing.TB,
	suite *integration.Suite,
	project string,
	target cobaltapi.Deployment,
	wantNumber int,
) cobaltapi.Deployment {
	t.Helper()
	rollback := suite.Rollback(t, project, target.Number)
	if rollback.Number != wantNumber || rollback.RollbackOf != target.ID {
		t.Fatalf("rollback enqueue = %+v, want #%d rollbackOf=%d", rollback, wantNumber, target.ID)
	}
	rollback = suite.WaitDeploymentStatus(t, rollback.ID, cobaltapi.StateSuccess, 5*time.Minute)
	if rollback.Number != wantNumber || rollback.RollbackOf != target.ID {
		t.Fatalf("rollback result = %+v, want #%d rollbackOf=%d", rollback, wantNumber, target.ID)
	}
	return rollback
}

func staticRouteTarget(project cobaltapi.Project, deployment cobaltapi.Deployment) cobaltapi.RouteTarget {
	return cobaltapi.RouteTarget{
		Kind:             "static",
		ProjectID:        project.ID,
		ProjectName:      project.Name,
		DeploymentID:     deployment.ID,
		DeploymentNumber: deployment.Number,
		StaticKey:        routerproto.CanonicalStaticKey(project.ID, deployment.ID),
	}
}

func waitExactStableTarget(
	t testing.TB,
	suite *integration.Suite,
	project cobaltapi.Project,
	target cobaltapi.RouteTarget,
	revision int64,
	upstream string,
) cobaltapi.RouteStatus {
	t.Helper()
	status := suite.WaitRoute(t, project.Name, 30*time.Second, func(status cobaltapi.RouteStatus) bool {
		return status.Mode == "router" && status.DesiredRevision == revision && status.ObservedRevision == revision &&
			status.Active == target && status.Candidate == nil
	})
	if status.ProjectID != project.ID || status.ObservedBootID == nil || *status.ObservedBootID == "" ||
		status.ObservedAt == nil || status.ObservedCandidateReady || status.Upstream != upstream ||
		!status.RouterService.Exists || status.RouterService.ID == "" || status.RouterService.VIP == "" ||
		!strings.HasPrefix(status.RouterService.Image, suite.CobaltImage) {
		t.Fatalf("stable target status is incomplete: %+v; want upstream %q", status, upstream)
	}
	if target.Kind == "none" {
		if status.ObservedActiveDeploymentID != nil {
			t.Fatalf("none target observed deployment %d", *status.ObservedActiveDeploymentID)
		}
	} else if status.ObservedActiveDeploymentID == nil || *status.ObservedActiveDeploymentID != target.DeploymentID {
		t.Fatalf("target observation = %v, want deployment %d", status.ObservedActiveDeploymentID, target.DeploymentID)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	service, err := suite.InspectSwarmService(ctx, dockerclient.RouterServiceName(project.ID))
	cancel()
	if err != nil || !service.Exists || service.ID != status.RouterService.ID ||
		!containsString(service.VIPs, status.RouterService.VIP) {
		t.Fatalf("real stable router does not match route: service=%+v error=%v route=%+v", service, err, status.RouterService)
	}
	return status
}

func assertSameRouterService(t testing.TB, want, got cobaltapi.RouteRouterService) {
	t.Helper()
	if got.ID != want.ID || got.VIP != want.VIP || got.Exists != want.Exists {
		t.Fatalf("stable router identity changed: before=%+v after=%+v", want, got)
	}
}

func assertStableHandlerUnchanged(t testing.TB, suite *integration.Suite, projectID int64, want integration.StableCaddyHandler) {
	t.Helper()
	got := assertStableCaddyHandler(t, suite, projectID)
	if got.RedactedDocument != want.RedactedDocument {
		t.Fatalf("stable Caddy handler changed:\nbefore=%s\nafter=%s", want.RedactedDocument, got.RedactedDocument)
	}
}

func assertStaticHTTPContract(
	t testing.TB,
	client *integration.PinnedCaddyHTTP2Client,
	body, asset string,
	deployment int,
	revision int64,
) {
	t.Helper()
	get := assertExactRoutedResponse(t, client, http.MethodGet, "/", nil, http.StatusOK, body,
		strconv.Itoa(deployment), revision)
	lastModified := get.Header.Get("Last-Modified")
	if lastModified == "" {
		t.Fatal("static GET omitted Last-Modified")
	}
	if got := get.Header.Get("Content-Length"); got != strconv.Itoa(len(body)) {
		t.Fatalf("static Content-Length = %q, want %d", got, len(body))
	}
	head := assertExactRoutedResponse(t, client, http.MethodHead, "/", nil, http.StatusOK, "",
		strconv.Itoa(deployment), revision)
	if got := head.Header.Get("Content-Length"); got != strconv.Itoa(len(body)) {
		t.Fatalf("static HEAD Content-Length = %q, want %d", got, len(body))
	}
	rangeHeader := make(http.Header)
	rangeHeader.Set("Range", "bytes=0-7")
	ranged := assertExactRoutedResponse(t, client, http.MethodGet, "/", rangeHeader, http.StatusPartialContent,
		body[:8], strconv.Itoa(deployment), revision)
	if got, want := ranged.Header.Get("Content-Range"), fmt.Sprintf("bytes 0-7/%d", len(body)); got != want {
		t.Fatalf("Content-Range = %q, want %q", got, want)
	}
	conditionalHeader := make(http.Header)
	conditionalHeader.Set("If-Modified-Since", lastModified)
	assertExactRoutedResponse(t, client, http.MethodGet, "/", conditionalHeader, http.StatusNotModified, "",
		strconv.Itoa(deployment), revision)
	assertExactRoutedResponse(t, client, http.MethodGet, "/asset.txt", nil, http.StatusOK, asset,
		strconv.Itoa(deployment), revision)
}

func assertExactRoutedResponse(
	t testing.TB,
	client *integration.PinnedCaddyHTTP2Client,
	method, path string,
	header http.Header,
	wantStatus int,
	wantBody, deployment string,
	revision int64,
) integration.HTTPResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	result, err := client.Request(ctx, method, path, header)
	cancel()
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	if result.Status != wantStatus || result.Proto != "HTTP/2.0" || string(result.Body) != wantBody ||
		result.Header.Get(routerproto.DeploymentHeader) != deployment ||
		result.Header.Get(routerproto.RouteRevisionHeader) != strconv.FormatInt(revision, 10) {
		t.Fatalf("%s %s = status %d proto %q body %q deployment %q revision %q; want %d HTTP/2.0 %q %q %d",
			method, path, result.Status, result.Proto, result.Body,
			result.Header.Get(routerproto.DeploymentHeader), result.Header.Get(routerproto.RouteRevisionHeader),
			wantStatus, wantBody, deployment, revision)
	}
	return result
}

func assertFailedStaticDidNotActivate(
	t testing.TB,
	suite *integration.Suite,
	client *integration.PinnedCaddyHTTP2Client,
	project cobaltapi.Project,
	volume string,
	failed cobaltapi.Deployment,
	active cobaltapi.RouteTarget,
	revision int64,
	body, outputFragment string,
) {
	t.Helper()
	status := waitExactStableTarget(t, suite, project, active, revision, dockerclient.RouterServiceName(project.ID))
	assertExactRoutedResponse(t, client, http.MethodGet, "/", nil, http.StatusOK, body,
		strconv.Itoa(active.DeploymentNumber), revision)
	assertVolumePathMissing(t, suite, volume, routerproto.CanonicalStaticKey(project.ID, failed.ID))
	assertVolumePathMissing(t, suite, volume, routerproto.CanonicalStaticKey(project.ID, failed.ID)+".staging")
	if status.Active.DeploymentID == failed.ID {
		t.Fatalf("failed static/generator deployment %d became active", failed.ID)
	}
	if output := suite.DeploymentOutput(t, failed.ID); !strings.Contains(output, outputFragment) {
		t.Fatalf("failed deployment output missing %q:\n%s", outputFragment, output)
	}
}

func assertRouterStaticVolume(t testing.TB, suite *integration.Suite, volume string, projectID int64) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	out, err := integration.DockerOutput(ctx, "volume", "inspect", "--format",
		`{{.Name}}|{{index .Labels "cobalt.project.id"}}|{{index .Labels "cobalt.router.resource"}}`, volume)
	cancel()
	want := fmt.Sprintf("%s|%d|static-volume", volume, projectID)
	if err != nil || out != want {
		t.Fatalf("router-static volume inspect = %q error=%v, want %q", out, err, want)
	}
}

func assertRouterStaticKey(
	t testing.TB,
	suite *integration.Suite,
	volume string,
	projectID, deploymentID int64,
	index, asset string,
) {
	t.Helper()
	key := routerproto.CanonicalStaticKey(projectID, deploymentID)
	assertVolumeFile(t, suite, volume, key+"/index.html", index)
	assertVolumeFile(t, suite, volume, key+"/asset.txt", asset)
	assertVolumePathMissing(t, suite, volume, key+".staging")
}

func routerStaticFile(projectID, deploymentID int64, name string) string {
	return routerproto.CanonicalStaticKey(projectID, deploymentID) + "/" + name
}

func assertVolumeFile(t testing.TB, suite *integration.Suite, volume, path, want string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	got, err := suite.ReadVolumeFile(ctx, volume, path)
	cancel()
	if err != nil || got != want {
		t.Fatalf("volume %s file %s = %q error=%v, want %q", volume, path, got, err, want)
	}
}

func assertVolumePathMissing(t testing.TB, suite *integration.Suite, volume, path string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	exists, err := suite.VolumePathExists(ctx, volume, path)
	cancel()
	if err != nil || exists {
		t.Fatalf("volume %s path %s: exists=%t error=%v, want absent", volume, path, exists, err)
	}
}
