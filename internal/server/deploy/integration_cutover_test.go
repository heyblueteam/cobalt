//go:build integration

package deploy

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	dockerclient "github.com/heyblueteam/cobalt/internal/server/docker"
	"github.com/heyblueteam/cobalt/pkg/cobaltapi"
	"github.com/heyblueteam/cobalt/pkg/testutil/integration"
)

func TestStableRouter_FailedCandidateNeverBecomesActiveOrPublic(t *testing.T) {
	suite := integration.Current(t)
	projectName := suite.ProjectName("cutover")
	domain := projectName + ".test"
	project := suite.CreateProject(t, projectName, domain)
	if project.GithubRepo != "fixture/router-app" {
		t.Fatalf("project source = %q, want deterministic fixture", project.GithubRepo)
	}

	healthy := suite.Deploy(t, projectName, suite.Fixture.CommitA)
	healthy = suite.WaitDeploymentStatus(t, healthy.ID, cobaltapi.StateSuccess, 5*time.Minute)
	if healthy.Number != 1 || healthy.CommitSHA != suite.Fixture.CommitA {
		t.Fatalf("healthy deployment = %+v, want #1 at fixture commit A", healthy)
	}
	assertPublicIdentity(t, suite, domain, "A", "1")
	direct := suite.MustPublic(t, domain, "/identity", http.StatusOK)
	if revision := direct.Header.Get("X-Cobalt-Route-Revision"); revision != "" {
		t.Fatalf("direct A unexpectedly carried route revision %q", revision)
	}

	routeA := suite.MigrateRoute(t, projectName)
	if routeA.DesiredRevision != 2 {
		t.Fatalf("migrated A desired revision = %d, want exact direct-to-router revision 2", routeA.DesiredRevision)
	}
	routeA = suite.WaitRoute(t, projectName, 30*time.Second, func(status cobaltapi.RouteStatus) bool {
		return status.Mode == "router" && status.DesiredRevision == 2 && status.ObservedRevision == 2 &&
			status.Candidate == nil && status.Active.DeploymentID == healthy.ID
	})
	assertStableRoute(t, suite, project, healthy, routeA, 2)
	assertStablePublicIdentity(t, suite, domain, "A", healthy.Number, routeA.DesiredRevision)

	monitorCtx, stopMonitor := context.WithCancel(context.Background())
	monitorDone := monitorStableCandidateRoute(monitorCtx, suite, projectName, domain, healthy, routeA.DesiredRevision)
	monitorCollected := false
	defer func() {
		stopMonitor()
		if !monitorCollected {
			<-monitorDone
		}
	}()

	candidate := suite.Deploy(t, projectName, suite.Fixture.Unready)
	candidate = suite.WaitDeploymentStatus(t, candidate.ID, cobaltapi.StateSwapping, 3*time.Minute)
	if candidate.Number != 2 || candidate.CommitSHA != suite.Fixture.Unready {
		t.Fatalf("candidate deployment = %+v, want #2 at unready commit", candidate)
	}
	candidateService := dockerclient.ServiceName(projectName, candidate.Number, "web")

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	for {
		identity, err := suite.CandidateRequest(ctx, candidateService, "/identity")
		if err == nil && strings.TrimSpace(identity) == "unready" {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatalf("candidate process never became reachable: last body=%q err=%v", identity, err)
		case <-time.After(500 * time.Millisecond):
		}
	}
	readyBody, readyErr := suite.CandidateRequest(ctx, candidateService, "/ready")
	if readyErr == nil {
		t.Fatalf("candidate /ready unexpectedly succeeded: %q", readyBody)
	}
	if !strings.Contains(readyErr.Error(), "503") {
		t.Fatalf("candidate readiness = body %q, error %v; want live process returning 503", readyBody, readyErr)
	}
	assertStablePublicIdentity(t, suite, domain, "A", healthy.Number, routeA.DesiredRevision)
	assertRouteNeverPreparedCandidate(t, suite.MustRoute(t, projectName), healthy, routeA.DesiredRevision)

	// The scheduled reconciler runs every 30s. Let one full tick pass while the
	// candidate is swapping, then prove it did not route around the cutover.
	time.Sleep(35 * time.Second)
	if got := suite.Deployment(t, candidate.ID).Status; got != cobaltapi.StateSwapping {
		t.Fatalf("candidate state after reconciler tick = %q, want %q", got, cobaltapi.StateSwapping)
	}
	assertStablePublicIdentity(t, suite, domain, "A", healthy.Number, routeA.DesiredRevision)
	assertRouteNeverPreparedCandidate(t, suite.MustRoute(t, projectName), healthy, routeA.DesiredRevision)

	failed := suite.WaitDeploymentStatus(t, candidate.ID, cobaltapi.StateFailed, 6*time.Minute)
	if failed.Status != cobaltapi.StateFailed {
		t.Fatalf("candidate final state = %q, want exactly %q", failed.Status, cobaltapi.StateFailed)
	}
	reason := fmt.Sprintf(
		`deploy: wait healthy "web": waitHealthy %s: timeout after 5m0s (healthy=0 running=0)`,
		candidateService,
	)
	if output := suite.DeploymentOutput(t, candidate.ID); !strings.Contains(output, reason) {
		t.Fatalf("failed deployment output missing exact reason %q:\n%s", reason, output)
	}

	assertStablePublicIdentity(t, suite, domain, "A", healthy.Number, routeA.DesiredRevision)
	assertRouteNeverPreparedCandidate(t, suite.MustRoute(t, projectName), healthy, routeA.DesiredRevision)
	deadline := time.Now().Add(30 * time.Second)
	for {
		exists, err := suite.ServiceExists(context.Background(), candidateService)
		if err != nil {
			t.Fatalf("inspect candidate cleanup: %v", err)
		}
		if !exists {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("failed candidate service %s was not cleaned up", candidateService)
		}
		time.Sleep(250 * time.Millisecond)
	}
	stopMonitor()
	monitor := <-monitorDone
	monitorCollected = true
	if monitor.Err != nil {
		t.Fatalf("candidate became active/public during observation: %v", monitor.Err)
	}
	if monitor.Samples < 10 {
		t.Fatalf("candidate monitor collected only %d samples", monitor.Samples)
	}
}

func TestStableRouter_LongLivedHTTP2ConnectionSurvivesDeletedGeneration(t *testing.T) {
	suite := integration.Current(t)
	projectName := suite.ProjectName("http2")
	domain := projectName + ".test"
	project := suite.CreateProject(t, projectName, domain)

	routeBeforeMigration, err := suite.API(context.Background(), http.MethodGet, "/api/projects/"+projectName+"/route", nil)
	if err != nil {
		t.Fatalf("route status before migration: %v", err)
	}
	if routeBeforeMigration.Status != http.StatusNotFound {
		t.Fatalf("route status before migration = %d, want 404 direct/no route row; body=%s", routeBeforeMigration.Status, routeBeforeMigration.Body)
	}

	deploymentA := suite.Deploy(t, projectName, suite.Fixture.CommitA)
	deploymentA = suite.WaitDeploymentStatus(t, deploymentA.ID, cobaltapi.StateSuccess, 5*time.Minute)
	if deploymentA.Number != 1 || deploymentA.CommitSHA != suite.Fixture.CommitA {
		t.Fatalf("deployment A = %+v, want #1 at fixture commit A", deploymentA)
	}
	directA := suite.MustPublic(t, domain, "/identity", http.StatusOK)
	if string(directA.Body) != "A\n" || directA.Header.Get("X-Cobalt-Deployment") != "1" ||
		directA.Header.Get("X-Cobalt-Route-Revision") != "" {
		t.Fatalf("direct A response = status %d body %q deployment %q revision %q",
			directA.Status, directA.Body, directA.Header.Get("X-Cobalt-Deployment"), directA.Header.Get("X-Cobalt-Route-Revision"))
	}

	routeA := suite.MigrateRoute(t, projectName)
	if routeA.DesiredRevision != 2 {
		t.Fatalf("migrated A desired revision = %d, want exact direct-to-router revision 2", routeA.DesiredRevision)
	}
	routeA = suite.WaitRoute(t, projectName, 30*time.Second, func(status cobaltapi.RouteStatus) bool {
		return status.Mode == "router" && status.DesiredRevision == 2 && status.ObservedRevision == 2 &&
			status.Candidate == nil && status.Active.DeploymentID == deploymentA.ID
	})
	routerA := assertStableRoute(t, suite, project, deploymentA, routeA, 2)
	handlerA := assertStableCaddyHandler(t, suite, project.ID)

	client := integration.NewPinnedCaddyHTTP2Client(suite, domain)
	defer client.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	firstA, err := client.Get(ctx, "/identity")
	cancel()
	if err != nil {
		t.Fatalf("initial A request over pinned HTTP/2 client: %v", err)
	}
	assertStableHTTPResponse(t, firstA, "A\n", deploymentA.Number, routeA.DesiredRevision)

	serviceA := dockerclient.ServiceName(projectName, deploymentA.Number, "web")
	const holdBarrier = "deployment-a-drain"
	holdCtx, holdCancel := context.WithTimeout(context.Background(), 3*time.Minute)
	heldA, err := client.Open(holdCtx, "/hold?barrier="+holdBarrier)
	if err != nil {
		holdCancel()
		t.Fatalf("open A hold stream over original HTTP/2 connection: %v", err)
	}
	holdReleased := false
	defer func() {
		if !holdReleased {
			releaseCtx, releaseCancel := context.WithTimeout(context.Background(), 10*time.Second)
			_, _ = suite.DirectServiceRequest(releaseCtx, serviceA, "/release?barrier="+holdBarrier)
			releaseCancel()
		}
		_ = heldA.Body.Close()
		holdCancel()
	}()
	assertStableHTTPMetadata(t, heldA.Status, heldA.Proto, heldA.Header, deploymentA.Number, routeA.DesiredRevision)
	heldReader := bufio.NewReader(heldA.Body)
	heldPrefix, err := heldReader.ReadString('\n')
	if err != nil {
		t.Fatalf("positively read A hold prefix: %v", err)
	}
	if heldPrefix != "holding A\n" {
		t.Fatalf("held stream prefix = %q, want exact A tag", heldPrefix)
	}
	type heldReadResult struct {
		body []byte
		err  error
	}
	heldDone := make(chan heldReadResult, 1)
	go func() {
		body, err := io.ReadAll(heldReader)
		heldDone <- heldReadResult{body: body, err: err}
	}()
	select {
	case result := <-heldDone:
		t.Fatalf("named barrier completed before B deploy/direct release: body=%q error=%v", result.body, result.err)
	case <-time.After(500 * time.Millisecond):
	}
	suite.RecordTimeline("held stream opened barrier=%s deployment=%d revision=%d body=%q", holdBarrier, deploymentA.Number, routeA.DesiredRevision, heldPrefix)
	initialConnection := client.Snapshot()
	assertOneHTTP2Connection(t, initialConnection)

	deploymentB := suite.Deploy(t, projectName, suite.Fixture.CommitB)
	deploymentB = suite.WaitDeploymentStatus(t, deploymentB.ID, cobaltapi.StateSuccess, 5*time.Minute)
	if deploymentB.Number != 2 || deploymentB.CommitSHA != suite.Fixture.CommitB {
		t.Fatalf("deployment B = %+v, want #2 at fixture commit B", deploymentB)
	}
	wantBRevision := routeA.DesiredRevision + 2 // prepare and commit are distinct durable revisions.
	routeB := suite.WaitRoute(t, projectName, 30*time.Second, func(status cobaltapi.RouteStatus) bool {
		return status.Mode == "router" && status.DesiredRevision == wantBRevision &&
			status.ObservedRevision == wantBRevision && status.Candidate == nil &&
			status.Active.DeploymentID == deploymentB.ID
	})
	assertStableRoute(t, suite, project, deploymentB, routeB, wantBRevision)
	if exists, err := suite.ServiceExists(context.Background(), serviceA); err != nil || !exists {
		t.Fatalf("A service must remain while held stream drains: exists=%t error=%v", exists, err)
	}
	heldDrain := waitHeldDrain(t, suite, projectName, deploymentA, wantBRevision)
	if heldDrain.State != "draining" || heldDrain.OrdinaryInflight != 0 || heldDrain.StreamInflight != 1 ||
		heldDrain.ObservedBootID == nil || heldDrain.ObservedAt == nil || heldDrain.CompletedAt != nil || heldDrain.ForcedAt != nil {
		t.Fatalf("A drain became terminal or lost its held stream before release: %+v", heldDrain)
	}
	if exists, err := suite.ServiceExists(context.Background(), serviceA); err != nil || !exists {
		t.Fatalf("A service disappeared before held stream release: exists=%t error=%v", exists, err)
	}

	releaseCtx, releaseCancel := context.WithTimeout(context.Background(), 15*time.Second)
	releaseBody, err := suite.DirectServiceRequest(releaseCtx, serviceA, "/release?barrier="+holdBarrier)
	releaseCancel()
	if err != nil {
		t.Fatalf("release A barrier directly through old service: %v", err)
	}
	if got, want := strings.TrimSpace(releaseBody), "released barrier "+holdBarrier+" on A"; got != want {
		t.Fatalf("direct A release response = %q, want %q", got, want)
	}
	holdReleased = true
	var heldResult heldReadResult
	select {
	case heldResult = <-heldDone:
	case <-time.After(15 * time.Second):
		t.Fatal("held A response did not complete after direct release")
	}
	if heldResult.err != nil {
		t.Fatalf("read held A response after direct release: %v", heldResult.err)
	}
	heldSuffix := heldResult.body
	if complete := heldPrefix + string(heldSuffix); complete != "holding A\nreleased A\n" {
		t.Fatalf("held response crossed generations or truncated: %q", complete)
	}
	if err := heldA.Body.Close(); err != nil {
		t.Fatalf("close completed held A body: %v", err)
	}
	holdCancel()
	suite.RecordTimeline("held stream completed barrier=%s deployment=%d revision=%d body=%q", holdBarrier, deploymentA.Number, routeA.DesiredRevision, heldPrefix+string(heldSuffix))

	drain := waitCompletedDrain(t, suite, projectName, deploymentA, wantBRevision)
	if drain.State != "complete" || drain.OrdinaryInflight != 0 || drain.StreamInflight != 0 ||
		drain.ObservedBootID == nil || drain.ObservedAt == nil || drain.CompletedAt == nil || drain.ForcedAt != nil {
		t.Fatalf("A drain was not an acknowledged, unforced completion: %+v", drain)
	}

	networkA := dockerclient.NetworkName(projectName, deploymentA.Number)
	removeCtx, removeCancel := context.WithTimeout(context.Background(), 2*time.Minute)
	if err := suite.RemoveGenerationForTest(removeCtx, serviceA, networkA); err != nil {
		removeCancel()
		t.Fatalf("remove acknowledged A generation: %v", err)
	}
	removeCancel()
	if exists, err := suite.ServiceExists(context.Background(), serviceA); err != nil || exists {
		t.Fatalf("A service removal proof: exists=%t error=%v", exists, err)
	}
	if exists, err := suite.NetworkExists(context.Background(), networkA); err != nil || exists {
		t.Fatalf("A network removal proof: exists=%t error=%v", exists, err)
	}

	// A packet-level qname count is not portable in this topology: Docker's
	// embedded resolver is 127.0.0.11 inside each task namespace, the macOS
	// runner cannot observe that namespace, and the encrypted overlay obscures
	// it at the daemon boundary. Installing tcpdump into a privileged fixture
	// would change the data plane and capture unrelated tenant DNS. We therefore
	// do not claim a zero-query result. The fixture performs a real post-removal
	// net.DefaultResolver lookup from B on cobalt-main and reports DNSError's
	// IsNotFound bit, while the pinned client proves that lookup did not reconnect.
	t.Log("DNS qname capture unavailable: embedded task resolver is not portably observable without privileged packet capture; asserting real NXDOMAIN instead")
	waitForGenerationNXDOMAIN(t, client, serviceA, deploymentB.Number, wantBRevision)

	const sequentialRequests = 128
	for i := range sequentialRequests {
		path := fmt.Sprintf("/identity?phase=sequential&request=%03d", i)
		requestCtx, requestCancel := context.WithTimeout(context.Background(), 15*time.Second)
		result, err := client.Get(requestCtx, path)
		requestCancel()
		if err != nil {
			t.Fatalf("sequential B request %s: %v", path, err)
		}
		assertStableHTTPResponse(t, result, "B\n", deploymentB.Number, wantBRevision)
	}

	const concurrentRequests = 128
	results := make([]integration.HTTPResult, concurrentRequests)
	errs := make([]error, concurrentRequests)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range concurrentRequests {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			<-start
			requestCtx, requestCancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer requestCancel()
			results[index], errs[index] = client.Get(requestCtx, fmt.Sprintf("/identity?phase=concurrent&request=%03d", index))
		}(i)
	}
	close(start)
	wg.Wait()
	for i := range concurrentRequests {
		if errs[i] != nil {
			t.Fatalf("concurrent B request %d: %v", i, errs[i])
		}
		assertStableHTTPResponse(t, results[i], "B\n", deploymentB.Number, wantBRevision)
	}

	fresh := integration.NewPinnedCaddyHTTP2Client(suite, domain)
	defer fresh.Close()
	freshCtx, freshCancel := context.WithTimeout(context.Background(), 15*time.Second)
	freshB, err := fresh.Get(freshCtx, "/identity")
	freshCancel()
	if err != nil {
		t.Fatalf("fresh B request: %v", err)
	}
	assertStableHTTPResponse(t, freshB, "B\n", deploymentB.Number, wantBRevision)
	assertOneHTTP2Connection(t, fresh.Snapshot())

	finalConnection := client.Snapshot()
	assertOneHTTP2Connection(t, finalConnection)
	if !reflect.DeepEqual(finalConnection.Connections, initialConnection.Connections) {
		t.Fatalf("original HTTP/2 connection tuple changed: initial=%+v final=%+v", initialConnection.Connections, finalConnection.Connections)
	}
	for i, protocol := range finalConnection.Protocols {
		if protocol != "HTTP/2.0" {
			t.Fatalf("original client response %d protocol = %q, want HTTP/2.0", i, protocol)
		}
	}

	finalRoute := suite.MustRoute(t, projectName)
	routerB := assertStableRoute(t, suite, project, deploymentB, finalRoute, wantBRevision)
	handlerB := assertStableCaddyHandler(t, suite, project.ID)
	if routerB.ID != routerA.ID || !reflect.DeepEqual(routerB.VIPs, routerA.VIPs) ||
		finalRoute.RouterService.ID != routeA.RouterService.ID || finalRoute.RouterService.VIP != routeA.RouterService.VIP {
		t.Fatalf("stable router service identity changed: before=%+v/%+v after=%+v/%+v", routerA, routeA.RouterService, routerB, finalRoute.RouterService)
	}
	if handlerB.RedactedDocument != handlerA.RedactedDocument {
		t.Fatalf("stable Caddy handler document changed across deployment:\nbefore=%s\nafter=%s", handlerA.RedactedDocument, handlerB.RedactedDocument)
	}
}

func assertStableRoute(
	t testing.TB,
	suite *integration.Suite,
	project cobaltapi.Project,
	deployment cobaltapi.Deployment,
	status cobaltapi.RouteStatus,
	wantRevision int64,
) integration.SwarmService {
	t.Helper()
	if status.ProjectID != project.ID || status.Mode != "router" ||
		status.DesiredRevision != wantRevision || status.ObservedRevision != wantRevision {
		t.Fatalf("stable route identity/mode/revision = %+v, want project %d router revision %d/%d",
			status, project.ID, wantRevision, wantRevision)
	}
	if status.Candidate != nil || status.ObservedCandidateReady {
		t.Fatalf("stable route retained candidate state: candidate=%+v ready=%t", status.Candidate, status.ObservedCandidateReady)
	}
	wantHost := dockerclient.ServiceName(project.Name, deployment.Number, "web")
	wantTarget := cobaltapi.RouteTarget{
		Kind:             "http",
		ProjectID:        project.ID,
		ProjectName:      project.Name,
		DeploymentID:     deployment.ID,
		DeploymentNumber: deployment.Number,
		Host:             wantHost,
		Port:             8080,
	}
	if status.Active != wantTarget {
		t.Fatalf("active target = %+v, want exact %+v", status.Active, wantTarget)
	}
	if status.ObservedBootID == nil || *status.ObservedBootID == "" || status.ObservedAt == nil ||
		status.ObservedActiveDeploymentID == nil || *status.ObservedActiveDeploymentID != deployment.ID {
		t.Fatalf("route lacks exact live observation for deployment %d: %+v", deployment.ID, status)
	}
	routerName := dockerclient.RouterServiceName(project.ID)
	if !status.RouterService.Exists || status.RouterService.ID == "" || status.RouterService.VIP == "" ||
		!strings.HasPrefix(status.RouterService.Image, suite.CobaltImage) || status.Upstream != routerName {
		t.Fatalf("route router service/upstream = %+v upstream=%q, want image %q and upstream %q",
			status.RouterService, status.Upstream, suite.CobaltImage, routerName)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	service, err := suite.InspectSwarmService(ctx, routerName)
	cancel()
	if err != nil {
		t.Fatalf("inspect real router service %s: %v", routerName, err)
	}
	if !service.Exists || service.ID != status.RouterService.ID || service.Name != routerName ||
		!strings.HasPrefix(service.Image, suite.CobaltImage) ||
		service.Labels[dockerclient.LabelProjectID] != strconv.FormatInt(project.ID, 10) ||
		service.Labels[dockerclient.LabelRouterResource] != string(dockerclient.RouterResourceService) ||
		!containsString(service.VIPs, status.RouterService.VIP) {
		t.Fatalf("real router service does not match route status: service=%+v route=%+v", service, status.RouterService)
	}
	return service
}

func assertStableCaddyHandler(t testing.TB, suite *integration.Suite, projectID int64) integration.StableCaddyHandler {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	handler, err := suite.InspectStableCaddyHandler(ctx, projectID)
	cancel()
	if err != nil {
		t.Fatalf("inspect stable Caddy handler: %v", err)
	}
	wantDial := fmt.Sprintf("%s:8080", dockerclient.RouterServiceName(projectID))
	if handler.Handler != "reverse_proxy" || !reflect.DeepEqual(handler.Upstreams, []string{wantDial}) ||
		handler.RouterAuthValueCount != 1 || !handler.RouterAuthNonEmpty || !handler.DropsForwarded ||
		handler.DeploymentHeaderValues != 0 || handler.RedactedDocument == "" ||
		!strings.Contains(handler.RedactedDocument, "REDACTED_ROUTER_AUTH") {
		t.Fatalf("Caddy handler is not the exact redacted stable-router document: %+v", handler)
	}
	return handler
}

func assertStableHTTPResponse(t testing.TB, result integration.HTTPResult, body string, deployment int, revision int64) {
	t.Helper()
	assertStableHTTPMetadata(t, result.Status, result.Proto, result.Header, deployment, revision)
	if string(result.Body) != body {
		t.Fatalf("stable response = status %d proto %q body %q deployment %q revision %q; want 200 HTTP/2.0 body %q deployment %d revision %d",
			result.Status, result.Proto, result.Body, result.Header.Get("X-Cobalt-Deployment"),
			result.Header.Get("X-Cobalt-Route-Revision"), body, deployment, revision)
	}
}

func assertStableHTTPMetadata(t testing.TB, status int, protocol string, header http.Header, deployment int, revision int64) {
	t.Helper()
	if status != http.StatusOK || protocol != "HTTP/2.0" ||
		header.Get("X-Cobalt-Deployment") != strconv.Itoa(deployment) ||
		header.Get("X-Cobalt-Route-Revision") != strconv.FormatInt(revision, 10) {
		t.Fatalf("stable response metadata = status %d proto %q deployment %q revision %q; want 200 HTTP/2.0 deployment %d revision %d",
			status, protocol, header.Get("X-Cobalt-Deployment"), header.Get("X-Cobalt-Route-Revision"), deployment, revision)
	}
}

func assertOneHTTP2Connection(t testing.TB, snapshot integration.HTTP2Snapshot) {
	t.Helper()
	if snapshot.MaxConnsPerHost != 1 || snapshot.DialCount != 1 || len(snapshot.Connections) != 1 {
		t.Fatalf("HTTP/2 transport did not use exactly one connection: %+v", snapshot)
	}
	tuple := snapshot.Connections[0]
	if tuple.Network == "" || tuple.Local == "" || tuple.Remote == "" {
		t.Fatalf("HTTP/2 connection tuple is incomplete: %+v", tuple)
	}
	for i, protocol := range snapshot.Protocols {
		if protocol != "HTTP/2.0" {
			t.Fatalf("response %d protocol = %q, want HTTP/2.0", i, protocol)
		}
	}
}

func waitCompletedDrain(
	t testing.TB,
	suite *integration.Suite,
	project string,
	deployment cobaltapi.Deployment,
	switchRevision int64,
) cobaltapi.RouteDrain {
	t.Helper()
	status := suite.WaitRoute(t, project, 45*time.Second, func(status cobaltapi.RouteStatus) bool {
		for _, drain := range status.Drains {
			if exactDeploymentDrain(drain, project, deployment, switchRevision) &&
				drain.State == "complete" && drain.OrdinaryInflight == 0 && drain.StreamInflight == 0 &&
				drain.ObservedBootID != nil && drain.ObservedAt != nil && drain.CompletedAt != nil {
				return true
			}
		}
		return false
	})
	for _, drain := range status.Drains {
		if exactDeploymentDrain(drain, project, deployment, switchRevision) {
			return drain
		}
	}
	t.Fatalf("completed drain for deployment %d disappeared: %+v", deployment.ID, status.Drains)
	return cobaltapi.RouteDrain{}
}

func waitHeldDrain(
	t testing.TB,
	suite *integration.Suite,
	project string,
	deployment cobaltapi.Deployment,
	switchRevision int64,
) cobaltapi.RouteDrain {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	var last cobaltapi.RouteStatus
	for time.Now().Before(deadline) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		status, err := suite.GetRoute(ctx, project)
		cancel()
		if err != nil {
			t.Fatalf("read held drain route: %v", err)
		}
		last = status
		for _, drain := range status.Drains {
			if !exactDeploymentDrain(drain, project, deployment, switchRevision) {
				continue
			}
			if drain.State == "complete" || drain.State == "forced" || drain.CompletedAt != nil || drain.ForcedAt != nil {
				t.Fatalf("A drain became terminal while its pre-deploy HTTP/2 stream was still held: %+v", drain)
			}
			if drain.State == "draining" && drain.OrdinaryInflight == 0 && drain.StreamInflight == 1 &&
				drain.ObservedBootID != nil && drain.ObservedAt != nil {
				return drain
			}
		}
		time.Sleep(250 * time.Millisecond)
	}
	t.Fatalf("held drain for deployment %d did not report one stream within 30s: %+v", deployment.ID, last.Drains)
	return cobaltapi.RouteDrain{}
}

func exactDeploymentDrain(drain cobaltapi.RouteDrain, project string, deployment cobaltapi.Deployment, switchRevision int64) bool {
	return drain.SwitchRevision == switchRevision && drain.Target.Kind == "http" &&
		drain.Target.ProjectID == deployment.ProjectID && drain.Target.ProjectName == project &&
		drain.Target.DeploymentID == deployment.ID && drain.Target.DeploymentNumber == deployment.Number &&
		drain.Target.Host == dockerclient.ServiceName(project, deployment.Number, "web") && drain.Target.Port == 8080
}

type dnsLookupResult struct {
	Name      string   `json:"name"`
	Addresses []string `json:"addresses"`
	NXDOMAIN  bool     `json:"nxdomain"`
	Timeout   bool     `json:"timeout"`
	Temporary bool     `json:"temporary"`
}

func waitForGenerationNXDOMAIN(
	t testing.TB,
	client *integration.PinnedCaddyHTTP2Client,
	name string,
	deployment int,
	revision int64,
) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	var last dnsLookupResult
	var lastErr error
	for time.Now().Before(deadline) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		result, err := client.Get(ctx, "/dns?name="+url.QueryEscape(name))
		cancel()
		if err != nil {
			lastErr = err
			time.Sleep(250 * time.Millisecond)
			continue
		}
		if result.Status != http.StatusOK || result.Proto != "HTTP/2.0" ||
			result.Header.Get("X-Cobalt-Deployment") != strconv.Itoa(deployment) ||
			result.Header.Get("X-Cobalt-Route-Revision") != strconv.FormatInt(revision, 10) {
			t.Fatalf("DNS lookup did not traverse exact B route: status=%d proto=%q deployment=%q revision=%q body=%s",
				result.Status, result.Proto, result.Header.Get("X-Cobalt-Deployment"),
				result.Header.Get("X-Cobalt-Route-Revision"), result.Body)
		}
		if err := json.Unmarshal(result.Body, &last); err != nil {
			t.Fatalf("decode real DNS lookup result: %v; body=%s", err, result.Body)
		}
		if last.Name != name {
			t.Fatalf("DNS lookup qname = %q, want %q", last.Name, name)
		}
		if last.NXDOMAIN && len(last.Addresses) == 0 && !last.Timeout && !last.Temporary {
			return
		}
		time.Sleep(250 * time.Millisecond)
	}
	t.Fatalf("real data-plane DNS lookup for removed generation did not become NXDOMAIN: last=%+v error=%v", last, lastErr)
}

func assertStablePublicIdentity(
	t testing.TB,
	suite *integration.Suite,
	domain, identity string,
	deployment int,
	revision int64,
) {
	t.Helper()
	response := suite.MustPublic(t, domain, "/identity", http.StatusOK)
	if string(response.Body) != identity+"\n" || response.Header.Get("X-Cobalt-Deployment") != strconv.Itoa(deployment) ||
		response.Header.Get("X-Cobalt-Route-Revision") != strconv.FormatInt(revision, 10) {
		t.Fatalf("stable public identity = body %q deployment %q revision %q, want %q/%d/%d",
			response.Body, response.Header.Get("X-Cobalt-Deployment"), response.Header.Get("X-Cobalt-Route-Revision"),
			identity, deployment, revision)
	}
}

func assertRouteNeverPreparedCandidate(t testing.TB, status cobaltapi.RouteStatus, active cobaltapi.Deployment, revision int64) {
	t.Helper()
	if status.Mode != "router" || status.DesiredRevision != revision || status.ObservedRevision != revision ||
		status.Candidate != nil || status.ObservedCandidateReady || status.Active.DeploymentID != active.ID ||
		status.ObservedActiveDeploymentID == nil || *status.ObservedActiveDeploymentID != active.ID {
		t.Fatalf("failed candidate changed durable/observed active route: %+v", status)
	}
}

type candidateMonitorResult struct {
	Samples int
	Err     error
}

func monitorStableCandidateRoute(
	ctx context.Context,
	suite *integration.Suite,
	project, domain string,
	active cobaltapi.Deployment,
	revision int64,
) <-chan candidateMonitorResult {
	done := make(chan candidateMonitorResult, 1)
	go func() {
		result := candidateMonitorResult{}
		defer func() { done <- result }()
		for {
			requestCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			status, err := suite.GetRoute(requestCtx, project)
			cancel()
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				result.Err = fmt.Errorf("route sample: %w", err)
				return
			}
			if status.Mode != "router" || status.DesiredRevision != revision || status.ObservedRevision != revision ||
				status.Candidate != nil || status.Active.DeploymentID != active.ID ||
				status.ObservedActiveDeploymentID == nil || *status.ObservedActiveDeploymentID != active.ID {
				result.Err = fmt.Errorf("route sample changed: %+v", status)
				return
			}
			requestCtx, cancel = context.WithTimeout(ctx, 10*time.Second)
			public, err := suite.Public(requestCtx, domain, "/identity")
			cancel()
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				result.Err = fmt.Errorf("public sample: %w", err)
				return
			}
			if public.Status != http.StatusOK || string(public.Body) != "A\n" ||
				public.Header.Get("X-Cobalt-Deployment") != strconv.Itoa(active.Number) ||
				public.Header.Get("X-Cobalt-Route-Revision") != strconv.FormatInt(revision, 10) {
				result.Err = fmt.Errorf("public sample changed: status=%d body=%q deployment=%q revision=%q",
					public.Status, public.Body, public.Header.Get("X-Cobalt-Deployment"),
					public.Header.Get("X-Cobalt-Route-Revision"))
				return
			}
			result.Samples++
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Second):
			}
		}
	}()
	return done
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func assertPublicIdentity(t testing.TB, suite *integration.Suite, domain, identity, deployment string) {
	t.Helper()
	response := suite.MustPublic(t, domain, "/identity", http.StatusOK)
	if got := strings.TrimSpace(string(response.Body)); got != identity {
		t.Fatalf("public identity = %q, want %q", got, identity)
	}
	if got := response.Header.Get("X-Cobalt-Deployment"); got != deployment {
		t.Fatalf("public deployment header = %q, want %q", got, deployment)
	}
}
