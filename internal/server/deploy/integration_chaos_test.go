//go:build integration

package deploy

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/heyblueteam/cobalt/pkg/cobaltapi"
	"github.com/heyblueteam/cobalt/pkg/testutil/integration"
)

// Compile-visible names for production controls that do not exist yet. Once
// implemented, focused 500-injection and synchronous-reconcile cases can use
// these contracts without reviving unconditional t.Skip placeholders.
func namedFutureChaosControls(_ integration.CaddyAdminFailureInjector, _ integration.ReconcileController) {
}

func TestChaos_HarnessUsesProductionTopologyAndAuthentication(t *testing.T) {
	suite := integration.Current(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	unauthenticated, err := suite.APIUnauthenticated(ctx, http.MethodGet, "/api/projects", nil)
	if err != nil {
		t.Fatalf("unauthenticated API request: %v", err)
	}
	if unauthenticated.Status != http.StatusUnauthorized {
		t.Fatalf("unauthenticated API status = %d, want %d", unauthenticated.Status, http.StatusUnauthorized)
	}
	authenticated, err := suite.API(ctx, http.MethodGet, "/api/projects", nil)
	if err != nil {
		t.Fatalf("authenticated API request: %v", err)
	}
	if authenticated.Status != http.StatusOK {
		t.Fatalf("authenticated API status = %d, want %d; body=%s", authenticated.Status, http.StatusOK, authenticated.Body)
	}

	if config, err := suite.CaddyAdminConfig(ctx); err != nil {
		t.Fatalf("Caddy admin through production Unix socket: %v", err)
	} else if !strings.Contains(config, `"cobalt"`) {
		t.Fatalf("Caddy config does not contain the production-named server: %s", config)
	}
	if _, err := suite.ExecInService(ctx, suite.RqliteService, "rqlite", "-H", "localhost", "-p", "4001", ".ready"); err != nil {
		t.Fatalf("real rqlite readiness: %v", err)
	}

	for service, image := range map[string]string{
		suite.CaddyService:  suite.CaddyImage,
		suite.RqliteService: suite.RqliteImage,
		suite.DaemonService: suite.CobaltImage,
	} {
		out, err := integration.DockerOutput(ctx, "service", "inspect", "--format",
			`{{.Spec.TaskTemplate.ContainerSpec.Image}}|{{index .Spec.Labels "cobalt.integration.run"}}`, service)
		if err != nil {
			t.Fatalf("inspect %s: %v", service, err)
		}
		parts := strings.SplitN(out, "|", 2)
		if len(parts) != 2 || !strings.HasPrefix(parts[0], image) || parts[1] != suite.RunID {
			t.Fatalf("service %s image/run label = %q, want image %q and run %q", service, out, image, suite.RunID)
		}
	}
}

func TestChaos_CaddyTaskRestartReopensSharedAdminSocket(t *testing.T) {
	suite := integration.Current(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	oldTask, newTask, err := suite.RestartCaddy(ctx)
	if err != nil {
		t.Fatalf("restart Caddy: %v", err)
	}
	if oldTask == newTask {
		t.Fatalf("Caddy task identity did not change: %s", oldTask)
	}
	if response, err := suite.API(ctx, http.MethodGet, "/api/projects", nil); err != nil {
		t.Fatalf("authenticated API after Caddy restart: %v", err)
	} else if response.Status != http.StatusOK {
		t.Fatalf("authenticated API after Caddy restart = %d: %s", response.Status, response.Body)
	}
}

func TestChaos_DeterministicFixtureControls(t *testing.T) {
	suite := integration.Current(t)
	commits := []string{suite.Fixture.CommitA, suite.Fixture.CommitB, suite.Fixture.CommitC, suite.Fixture.Unready}
	seen := make(map[string]struct{}, len(commits))
	for _, commit := range commits {
		if len(commit) != 40 {
			t.Fatalf("fixture commit %q is not a full SHA", commit)
		}
		if _, duplicate := seen[commit]; duplicate {
			t.Fatalf("fixture commit %q is duplicated", commit)
		}
		seen[commit] = struct{}{}
	}

	projectName := suite.ProjectName("controls")
	domain := projectName + ".test"
	suite.CreateProject(t, projectName, domain)
	deployment := suite.Deploy(t, projectName, suite.Fixture.CommitC)
	deployment = suite.WaitDeploymentStatus(t, deployment.ID, cobaltapi.StateSuccess, 5*time.Minute)
	assertPublicIdentity(t, suite, domain, "C", fmt.Sprint(deployment.Number))

	if response := suite.MustPublic(t, domain, "/ready", http.StatusOK); strings.TrimSpace(string(response.Body)) != "ready" {
		t.Fatalf("fixture /ready body = %q", response.Body)
	}
	if response := suite.MustPublic(t, domain, "/hold?ms=25", http.StatusOK); string(response.Body) != "holding C\nreleased C\n" {
		t.Fatalf("fixture /hold body = %q", response.Body)
	}
	if response := suite.MustPublic(t, domain, "/stream?count=3", http.StatusOK); string(response.Body) != "C:0\nC:1\nC:2\n" {
		t.Fatalf("fixture /stream body = %q", response.Body)
	}
	assertFixtureWebSocket(t, suite, domain)
}

func assertFixtureWebSocket(t testing.TB, suite *integration.Suite, domain string) {
	t.Helper()
	dialer := &net.Dialer{}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, network, fmt.Sprintf("127.0.0.1:%d", suite.CaddyHTTPSPort))
		},
		TLSClientConfig: &tls.Config{
			ServerName:         domain,
			InsecureSkipVerify: true, //nolint:gosec // The integration Caddyfile uses its production local-CA mode.
		},
	}
	defer transport.CloseIdleConnections()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	conn, response, err := websocket.Dial(ctx, "wss://"+domain+"/ws", &websocket.DialOptions{
		HTTPClient: &http.Client{Transport: transport},
	})
	if err != nil {
		status := 0
		if response != nil {
			status = response.StatusCode
		}
		t.Fatalf("fixture websocket dial (status %d): %v", status, err)
	}
	defer conn.CloseNow()
	if err := conn.Write(ctx, websocket.MessageText, []byte("ping")); err != nil {
		t.Fatalf("fixture websocket write: %v", err)
	}
	typ, payload, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("fixture websocket read: %v", err)
	}
	if typ != websocket.MessageText || string(payload) != "C:ping" {
		t.Fatalf("fixture websocket response = type %v body %q", typ, payload)
	}
}
