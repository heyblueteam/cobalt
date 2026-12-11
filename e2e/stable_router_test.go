package e2e

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/heyblueteam/cobalt/internal/client"
	"github.com/heyblueteam/cobalt/internal/routerproto"
	"github.com/heyblueteam/cobalt/pkg/cobaltapi"
)

// TestStableRouterInstalledHost proves that a migrated project's public
// HTTP/2 connection remains attached to Caddy while the project router moves
// between immutable deployment generations.
func TestStableRouterInstalledHost(t *testing.T) {
	env := RequireEnv(t)
	env.requireStableRouter(t)

	p := NewProject(t, env, "stable-router")
	domain := fmt.Sprintf("stable-router-%d.%s", time.Now().UnixNano(), env.DomainBase)
	if _, err := p.AddDomain(domain); err != nil {
		t.Fatalf("add stable-router domain: %v", err)
	}

	deploymentA := p.DeployAtCommit(t, env.CommitA)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	migrated, err := p.Client().MigrateProjectRouting(ctx, p.Name)
	cancel()
	if err != nil {
		t.Fatalf("migrate project routing: %v", err)
	}
	if migrated.DesiredRevision != 2 {
		t.Fatalf("migration desired revision = %d, want 2 for a new direct route", migrated.DesiredRevision)
	}
	routeA := getProjectRoute(t, p)
	assertActiveRoute(t, p, routeA, deploymentA, 0)
	if routeA.DesiredRevision != migrated.DesiredRevision || routeA.ObservedRevision != migrated.ObservedRevision {
		t.Fatalf("route after migration revisions = desired %d observed %d, migration returned desired %d observed %d",
			routeA.DesiredRevision, routeA.ObservedRevision, migrated.DesiredRevision, migrated.ObservedRevision)
	}

	original := newPinnedClient(t, env, domain)
	responseA := getIdentity(t, original, "original/A")
	assertIdentityResponse(t, responseA, env, domain, "A", deploymentA.Number, routeA.DesiredRevision, false)

	deploymentB := p.DeployAtCommit(t, env.CommitB)
	routeB := getProjectRoute(t, p)
	assertActiveRoute(t, p, routeB, deploymentB, routeA.DesiredRevision)

	responseBOriginal := getIdentity(t, original, "original/B")
	assertIdentityResponse(t, responseBOriginal, env, domain, "B", deploymentB.Number, routeB.DesiredRevision, true)
	assertSameTuple(t, responseA, responseBOriginal)
	if got := original.DialAttempts(); got != 1 {
		t.Fatalf("original client dial attempts after B = %d, want exactly 1", got)
	}

	freshAtB := newPinnedClient(t, env, domain)
	responseBFresh := getIdentity(t, freshAtB, "fresh/B")
	assertIdentityResponse(t, responseBFresh, env, domain, "B", deploymentB.Number, routeB.DesiredRevision, false)

	rollback, supported := rollbackTo(t, p, deploymentA)
	if !supported {
		t.Log("rollback API is not supported by this installed host; A -> B stable-router coverage passed")
		return
	}
	routeRollback := getProjectRoute(t, p)
	assertActiveRoute(t, p, routeRollback, rollback, routeB.DesiredRevision)

	responseRollbackOriginal := getIdentity(t, original, "original/rollback")
	assertIdentityResponse(t, responseRollbackOriginal, env, domain, "A", rollback.Number, routeRollback.DesiredRevision, true)
	assertSameTuple(t, responseA, responseRollbackOriginal)
	responseRollbackRetained := getIdentity(t, freshAtB, "retained-fresh/rollback")
	assertIdentityResponse(t, responseRollbackRetained, env, domain, "A", rollback.Number, routeRollback.DesiredRevision, true)
	assertSameTuple(t, responseBFresh, responseRollbackRetained)

	freshAtRollback := newPinnedClient(t, env, domain)
	responseRollbackFresh := getIdentity(t, freshAtRollback, "fresh/rollback")
	assertIdentityResponse(t, responseRollbackFresh, env, domain, "A", rollback.Number, routeRollback.DesiredRevision, false)
	if got := original.DialAttempts(); got != 1 {
		t.Fatalf("original client dial attempts after rollback = %d, want exactly 1", got)
	}
}

func newPinnedClient(t *testing.T, env Env, domain string) *PinnedHTTP2Client {
	t.Helper()
	c, err := NewPinnedHTTP2Client(env, domain)
	if err != nil {
		t.Fatalf("create pinned HTTP/2 client: %v", err)
	}
	t.Cleanup(c.Close)
	return c
}

func getIdentity(t *testing.T, c *PinnedHTTP2Client, label string) *DirectOriginResponse {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	response, err := c.Get(ctx, "/identity")
	if err != nil {
		t.Fatalf("%s direct-origin request: %v", label, err)
	}
	t.Logf("%s: protocol=%s dial=%s attempts=%d tuple=%s -> %s SNI=%s Host=%s reused=%t deployment=%s revision=%s",
		label,
		response.Evidence.Protocol,
		response.Evidence.DialAddress,
		response.Evidence.DialAttempts,
		response.Evidence.LocalAddress,
		response.Evidence.RemoteAddress,
		response.Evidence.SNI,
		response.Evidence.Host,
		response.Evidence.Reused,
		response.Header.Get(routerproto.DeploymentHeader),
		response.Header.Get(routerproto.RouteRevisionHeader),
	)
	return response
}

func assertIdentityResponse(
	t *testing.T,
	response *DirectOriginResponse,
	env Env,
	domain, identity string,
	deploymentNumber int,
	routeRevision int64,
	wantReused bool,
) {
	t.Helper()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("identity status = %d, want 200; body=%q", response.StatusCode, snippet(response.Body))
	}
	if got := strings.TrimSpace(response.Body); got != identity {
		t.Fatalf("identity body = %q, want %q", got, identity)
	}
	if got, want := response.Header.Get(routerproto.DeploymentHeader), strconv.Itoa(deploymentNumber); got != want {
		t.Fatalf("%s = %q, want exact deployment %q", routerproto.DeploymentHeader, got, want)
	}
	if got, want := response.Header.Get(routerproto.RouteRevisionHeader), strconv.FormatInt(routeRevision, 10); got != want {
		t.Fatalf("%s = %q, want exact revision %q", routerproto.RouteRevisionHeader, got, want)
	}
	if response.Evidence.Protocol != "HTTP/2.0" {
		t.Fatalf("protocol = %q, want HTTP/2.0", response.Evidence.Protocol)
	}
	if response.Evidence.DialAddress != env.OriginAddr {
		t.Fatalf("dial address = %q, want pinned origin %q", response.Evidence.DialAddress, env.OriginAddr)
	}
	if response.Evidence.SNI != domain || response.Evidence.Host != domain {
		t.Fatalf("request identity = SNI %q Host %q, want %q", response.Evidence.SNI, response.Evidence.Host, domain)
	}
	if response.Evidence.LocalAddress == "" || response.Evidence.RemoteAddress == "" {
		t.Fatalf("connection tuple is incomplete: local=%q remote=%q", response.Evidence.LocalAddress, response.Evidence.RemoteAddress)
	}
	if response.Evidence.Reused != wantReused {
		t.Fatalf("connection reused = %t, want %t", response.Evidence.Reused, wantReused)
	}
}

func assertSameTuple(t *testing.T, first, later *DirectOriginResponse) {
	t.Helper()
	if later.Evidence.LocalAddress != first.Evidence.LocalAddress || later.Evidence.RemoteAddress != first.Evidence.RemoteAddress {
		t.Fatalf("connection tuple changed from %s -> %s to %s -> %s",
			first.Evidence.LocalAddress, first.Evidence.RemoteAddress,
			later.Evidence.LocalAddress, later.Evidence.RemoteAddress)
	}
}

func getProjectRoute(t *testing.T, p *Project) *cobaltapi.RouteStatus {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	status, err := p.Client().GetProjectRoute(ctx, p.Name)
	if err != nil {
		t.Fatalf("get project route: %v", err)
	}
	return status
}

func assertActiveRoute(t *testing.T, p *Project, route *cobaltapi.RouteStatus, deployment *cobaltapi.Deployment, newerThan int64) {
	t.Helper()
	if route.Mode != "router" {
		t.Fatalf("route mode = %q, want router", route.Mode)
	}
	if route.ProjectID == 0 || route.ProjectID != deployment.ProjectID {
		t.Fatalf("route project ID = %d, deployment project ID = %d", route.ProjectID, deployment.ProjectID)
	}
	if got, want := route.Upstream, fmt.Sprintf("cobalt-router-%d", route.ProjectID); got != want {
		t.Fatalf("route upstream = %q, want %q", got, want)
	}
	if !route.RouterService.Exists || route.RouterService.ID == "" || route.RouterService.VIP == "" {
		t.Fatalf("router service is not fully installed: %+v", route.RouterService)
	}
	if route.DesiredRevision <= newerThan || route.ObservedRevision != route.DesiredRevision {
		t.Fatalf("route revisions = desired %d observed %d, want converged and newer than %d",
			route.DesiredRevision, route.ObservedRevision, newerThan)
	}
	if route.Candidate != nil {
		t.Fatalf("route still has candidate after successful cutover: %+v", route.Candidate)
	}
	if route.Active.Kind != string(routerproto.TargetHTTP) ||
		route.Active.ProjectID != route.ProjectID ||
		route.Active.ProjectName != p.Name ||
		route.Active.DeploymentID != deployment.ID ||
		route.Active.DeploymentNumber != deployment.Number {
		t.Fatalf("active route = %+v, want deployment #%d (id=%d) for %s",
			route.Active, deployment.Number, deployment.ID, p.Name)
	}
	if route.ObservedActiveDeploymentID == nil || *route.ObservedActiveDeploymentID != deployment.ID {
		t.Fatalf("observed active deployment = %v, want %d", route.ObservedActiveDeploymentID, deployment.ID)
	}
}

func rollbackTo(t *testing.T, p *Project, target *cobaltapi.Deployment) (*cobaltapi.Deployment, bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	queued, err := p.Client().CreateRollback(ctx, p.Name, cobaltapi.RollbackRequest{To: target.Number})
	cancel()
	if err != nil {
		if rollbackUnsupported(err) {
			t.Logf("rollback API unavailable: %v", err)
			return nil, false
		}
		t.Fatalf("create rollback to deployment #%d: %v", target.Number, err)
	}
	final, err := p.WaitForDeploy(queued.ID, 10*time.Minute)
	if err != nil {
		t.Fatalf("wait for rollback %d: %v", queued.ID, err)
	}
	if final.Status != cobaltapi.StateSuccess {
		t.Fatalf("rollback %d ended in %s (expected success)", final.ID, final.Status)
	}
	if final.RollbackOf != target.ID || final.CommitSHA != target.CommitSHA {
		t.Fatalf("rollback target = id %d commit %q, want id %d commit %q",
			final.RollbackOf, final.CommitSHA, target.ID, target.CommitSHA)
	}
	return final, true
}

func rollbackUnsupported(err error) bool {
	var apiErr *client.APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	if apiErr.StatusCode == http.StatusMethodNotAllowed || apiErr.StatusCode == http.StatusNotImplemented {
		return true
	}
	return apiErr.StatusCode == http.StatusNotFound && strings.Contains(strings.ToLower(apiErr.Message), "404 page not found")
}
