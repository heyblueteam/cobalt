//go:build integration

package deploy

import (
	"bufio"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	dockerclient "github.com/heyblueteam/cobalt/internal/server/docker"
	"github.com/heyblueteam/cobalt/pkg/cobaltapi"
	"github.com/heyblueteam/cobalt/pkg/testutil/integration"
)

func TestStableRouter_DrainsHTTPWebSocketAndSSE(t *testing.T) {
	suite := integration.Current(t)
	projectName := suite.ProjectName("drain-protocols")
	domain := projectName + ".test"
	project := suite.CreateProject(t, projectName, domain)

	deploymentA := suite.Deploy(t, projectName, suite.Fixture.CommitA)
	deploymentA = suite.WaitDeploymentStatus(t, deploymentA.ID, cobaltapi.StateSuccess, 5*time.Minute)
	suite.MigrateRoute(t, projectName)
	deploymentB := suite.Deploy(t, projectName, suite.Fixture.CommitB)
	deploymentB = suite.WaitDeploymentStatus(t, deploymentB.ID, cobaltapi.StateSuccess, 5*time.Minute)
	routeB := suite.WaitRoute(t, projectName, 30*time.Second, func(status cobaltapi.RouteStatus) bool {
		return status.Mode == "router" && status.DesiredRevision == 4 && status.ObservedRevision == 4 &&
			status.Active.DeploymentID == deploymentB.ID
	})
	assertStableRoute(t, suite, project, deploymentB, routeB, 4)

	http2Client := integration.NewPinnedCaddyHTTP2Client(suite, domain)
	defer http2Client.Close()
	leaseCtx, cancelLeases := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancelLeases()
	type openResult struct {
		stream integration.HTTPStream
		err    error
	}
	ordinaryResult := make(chan openResult, 1)
	go func() {
		stream, err := http2Client.Open(leaseCtx, "/ordinary?barrier=ordinary")
		ordinaryResult <- openResult{stream: stream, err: err}
	}()
	serviceB := dockerclient.ServiceName(projectName, deploymentB.Number, "web")
	waitBarrierEntered(t, suite, serviceB, "ordinary", 15*time.Second)
	sse, err := http2Client.Open(leaseCtx, "/sse?barrier=sse")
	if err != nil {
		t.Fatalf("open SSE B lease: %v", err)
	}
	defer sse.Body.Close()
	assertOpenLease(t, sse, deploymentB.Number, 4)
	sseReader := bufio.NewReader(sse.Body)
	if first, err := sseReader.ReadString('\n'); err != nil || first != "data: holding B\n" {
		t.Fatalf("SSE first line = %q error=%v", first, err)
	}
	if blank, err := sseReader.ReadString('\n'); err != nil || blank != "\n" {
		t.Fatalf("SSE separator = %q error=%v", blank, err)
	}

	ws, wsTransport := openPinnedWebSocket(t, suite, domain)
	defer wsTransport.CloseIdleConnections()
	defer ws.CloseNow()

	deploymentC := suite.Deploy(t, projectName, suite.Fixture.CommitC)
	deploymentC = suite.WaitDeploymentStatus(t, deploymentC.ID, cobaltapi.StateSuccess, 5*time.Minute)
	routeC := suite.WaitRoute(t, projectName, 45*time.Second, func(status cobaltapi.RouteStatus) bool {
		if status.DesiredRevision != 6 || status.ObservedRevision != 6 || status.Active.DeploymentID != deploymentC.ID {
			return false
		}
		for _, drain := range status.Drains {
			if drain.SwitchRevision == 6 && drain.Target.DeploymentID == deploymentB.ID &&
				drain.State == "draining" && drain.OrdinaryInflight >= 1 && drain.StreamInflight >= 2 {
				return true
			}
		}
		return false
	})
	assertStableRoute(t, suite, project, deploymentC, routeC, 6)
	assertStablePublicIdentity(t, suite, domain, "C", deploymentC.Number, 6)

	networkB := dockerclient.NetworkName(projectName, deploymentB.Number)
	if exists, err := suite.ServiceExists(context.Background(), serviceB); err != nil || !exists {
		t.Fatalf("B service removed with live leases: exists=%t error=%v", exists, err)
	}
	if exists, err := suite.NetworkExists(context.Background(), networkB); err != nil || !exists {
		t.Fatalf("B network removed with live leases: exists=%t error=%v", exists, err)
	}

	releaseCtx, releaseCancel := context.WithTimeout(context.Background(), 30*time.Second)
	if _, err := suite.DirectServiceRequest(releaseCtx, serviceB, "/release?barrier=ordinary"); err != nil {
		releaseCancel()
		t.Fatalf("release ordinary B lease: %v", err)
	}
	if _, err := suite.DirectServiceRequest(releaseCtx, serviceB, "/release?barrier=sse"); err != nil {
		releaseCancel()
		t.Fatalf("release SSE B lease: %v", err)
	}
	if err := ws.Write(releaseCtx, websocket.MessageText, []byte("finish")); err != nil {
		releaseCancel()
		t.Fatalf("release WebSocket B lease: %v", err)
	}
	messageType, payload, err := ws.Read(releaseCtx)
	releaseCancel()
	if err != nil || messageType != websocket.MessageText || string(payload) != "B:finish" {
		t.Fatalf("WebSocket B completion = type %v body %q error=%v", messageType, payload, err)
	}
	ordinary := <-ordinaryResult
	if ordinary.err != nil {
		t.Fatalf("ordinary B completion: %v", ordinary.err)
	}
	defer ordinary.stream.Body.Close()
	assertOpenLease(t, ordinary.stream, deploymentB.Number, 4)
	if body, err := io.ReadAll(ordinary.stream.Body); err != nil || string(body) != "holding ordinary B\nreleased ordinary B\n" {
		t.Fatalf("ordinary B completion = %q error=%v", body, err)
	}
	if body, err := io.ReadAll(sseReader); err != nil || string(body) != "data: released B\n\n" {
		t.Fatalf("SSE B completion = %q error=%v", body, err)
	}

	drainB := waitCompletedDrain(t, suite, projectName, deploymentB, 6)
	if drainB.ForcedAt != nil {
		t.Fatalf("B drain was forced instead of completing: %+v", drainB)
	}
	waitGenerationAbsent(t, suite, serviceB, networkB, 90*time.Second)
	assertStablePublicIdentity(t, suite, domain, "C", deploymentC.Number, 6)
}

func TestStableRouter_BackToBackDeploysTrackIndependentDrains(t *testing.T) {
	suite := integration.Current(t)
	projectName := suite.ProjectName("independent-drains")
	domain := projectName + ".test"
	project := suite.CreateProject(t, projectName, domain)

	deploymentA := suite.Deploy(t, projectName, suite.Fixture.CommitA)
	deploymentA = suite.WaitDeploymentStatus(t, deploymentA.ID, cobaltapi.StateSuccess, 5*time.Minute)
	suite.MigrateRoute(t, projectName)
	deploymentB := suite.Deploy(t, projectName, suite.Fixture.CommitB)
	deploymentB = suite.WaitDeploymentStatus(t, deploymentB.ID, cobaltapi.StateSuccess, 5*time.Minute)

	client := integration.NewPinnedCaddyHTTP2Client(suite, domain)
	defer client.Close()
	leaseCtx, cancelLeases := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancelLeases()
	holdB, err := client.Open(leaseCtx, "/hold?barrier=hold-b")
	if err != nil {
		t.Fatalf("open B hold: %v", err)
	}
	defer holdB.Body.Close()
	readerB := bufio.NewReader(holdB.Body)
	if line, err := readerB.ReadString('\n'); err != nil || line != "holding B\n" {
		t.Fatalf("B hold prefix = %q error=%v", line, err)
	}

	deploymentC := suite.Deploy(t, projectName, suite.Fixture.CommitC)
	deploymentC = suite.WaitDeploymentStatus(t, deploymentC.ID, cobaltapi.StateSuccess, 5*time.Minute)
	holdC, err := client.Open(leaseCtx, "/hold?barrier=hold-c")
	if err != nil {
		t.Fatalf("open C hold: %v", err)
	}
	defer holdC.Body.Close()
	readerC := bufio.NewReader(holdC.Body)
	if line, err := readerC.ReadString('\n'); err != nil || line != "holding C\n" {
		t.Fatalf("C hold prefix = %q error=%v", line, err)
	}

	deploymentD := suite.Deploy(t, projectName, suite.Fixture.CommitA)
	deploymentD = suite.WaitDeploymentStatus(t, deploymentD.ID, cobaltapi.StateSuccess, 5*time.Minute)
	routeD := suite.WaitRoute(t, projectName, 45*time.Second, func(status cobaltapi.RouteStatus) bool {
		if status.DesiredRevision != 8 || status.ObservedRevision != 8 || status.Active.DeploymentID != deploymentD.ID {
			return false
		}
		var drainingB, drainingC bool
		for _, drain := range status.Drains {
			if drain.Target.DeploymentID == deploymentB.ID && drain.State == "draining" && drain.StreamInflight > 0 {
				drainingB = true
			}
			if drain.Target.DeploymentID == deploymentC.ID && drain.State == "draining" && drain.StreamInflight > 0 {
				drainingC = true
			}
		}
		return drainingB && drainingC
	})
	assertStableRoute(t, suite, project, deploymentD, routeD, 8)
	assertStablePublicIdentity(t, suite, domain, "A", deploymentD.Number, 8)

	serviceB := dockerclient.ServiceName(projectName, deploymentB.Number, "web")
	networkB := dockerclient.NetworkName(projectName, deploymentB.Number)
	serviceC := dockerclient.ServiceName(projectName, deploymentC.Number, "web")
	networkC := dockerclient.NetworkName(projectName, deploymentC.Number)
	for _, service := range []string{serviceB, serviceC} {
		if exists, err := suite.ServiceExists(context.Background(), service); err != nil || !exists {
			t.Fatalf("draining service %s missing: exists=%t error=%v", service, exists, err)
		}
	}

	releaseCtx, releaseCancel := context.WithTimeout(context.Background(), 30*time.Second)
	if _, err := suite.DirectServiceRequest(releaseCtx, serviceB, "/release?barrier=hold-b"); err != nil {
		releaseCancel()
		t.Fatalf("release B hold: %v", err)
	}
	releaseCancel()
	if rest, err := io.ReadAll(readerB); err != nil || string(rest) != "released B\n" {
		t.Fatalf("B hold completion = %q error=%v", rest, err)
	}
	waitCompletedDrain(t, suite, projectName, deploymentB, 6)
	waitGenerationAbsent(t, suite, serviceB, networkB, 90*time.Second)
	if exists, err := suite.ServiceExists(context.Background(), serviceC); err != nil || !exists {
		t.Fatalf("C was removed when only B completed: exists=%t error=%v", exists, err)
	}

	releaseCtx, releaseCancel = context.WithTimeout(context.Background(), 30*time.Second)
	if _, err := suite.DirectServiceRequest(releaseCtx, serviceC, "/release?barrier=hold-c"); err != nil {
		releaseCancel()
		t.Fatalf("release C hold: %v", err)
	}
	releaseCancel()
	if rest, err := io.ReadAll(readerC); err != nil || string(rest) != "released C\n" {
		t.Fatalf("C hold completion = %q error=%v", rest, err)
	}
	waitCompletedDrain(t, suite, projectName, deploymentC, 8)
	waitGenerationAbsent(t, suite, serviceC, networkC, 90*time.Second)
	assertStablePublicIdentity(t, suite, domain, "A", deploymentD.Number, 8)
}

func TestStableRouter_ForcedDrainIsExplicit(t *testing.T) {
	suite := integration.Current(t)
	projectName := suite.ProjectName("forced-drain")
	domain := projectName + ".test"
	project := suite.CreateProject(t, projectName, domain)

	deploymentA := suite.Deploy(t, projectName, suite.Fixture.CommitA)
	deploymentA = suite.WaitDeploymentStatus(t, deploymentA.ID, cobaltapi.StateSuccess, 5*time.Minute)
	suite.MigrateRoute(t, projectName)
	deploymentB := suite.Deploy(t, projectName, suite.Fixture.CommitB)
	deploymentB = suite.WaitDeploymentStatus(t, deploymentB.ID, cobaltapi.StateSuccess, 5*time.Minute)
	if err := suite.SetDrainTimeout(project.ID, 3*time.Second); err != nil {
		t.Fatalf("set integration drain timeout: %v", err)
	}

	client := integration.NewPinnedCaddyHTTP2Client(suite, domain)
	defer client.Close()
	streamCtx, cancelStream := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancelStream()
	sse, err := client.Open(streamCtx, "/sse?barrier=never-release")
	if err != nil {
		t.Fatalf("open stuck SSE on B: %v", err)
	}
	defer sse.Body.Close()
	reader := bufio.NewReader(sse.Body)
	if line, err := reader.ReadString('\n'); err != nil || line != "data: holding B\n" {
		t.Fatalf("stuck SSE prefix = %q error=%v", line, err)
	}
	if blank, err := reader.ReadString('\n'); err != nil || blank != "\n" {
		t.Fatalf("stuck SSE separator = %q error=%v", blank, err)
	}

	deploymentC := suite.Deploy(t, projectName, suite.Fixture.CommitC)
	deploymentC = suite.WaitDeploymentStatus(t, deploymentC.ID, cobaltapi.StateSuccess, 5*time.Minute)
	routeC := suite.WaitRoute(t, projectName, 30*time.Second, func(status cobaltapi.RouteStatus) bool {
		for _, drain := range status.Drains {
			if drain.SwitchRevision == 6 && drain.Target.DeploymentID == deploymentB.ID &&
				drain.State == "forced" && drain.ForcedAt != nil {
				return true
			}
		}
		return false
	})
	assertStableRoute(t, suite, project, deploymentC, routeC, 6)
	if rest, err := io.ReadAll(reader); strings.Contains(string(rest), "released B") {
		t.Fatalf("forced SSE reached its unreleased completion marker: body=%q error=%v", rest, err)
	}

	serviceB := dockerclient.ServiceName(projectName, deploymentB.Number, "web")
	networkB := dockerclient.NetworkName(projectName, deploymentB.Number)
	waitGenerationAbsent(t, suite, serviceB, networkB, 90*time.Second)
	assertStablePublicIdentity(t, suite, domain, "C", deploymentC.Number, 6)
}

func assertOpenLease(t testing.TB, stream integration.HTTPStream, deployment int, revision int64) {
	t.Helper()
	if stream.Status != http.StatusOK || stream.Proto != "HTTP/2.0" ||
		stream.Header.Get("X-Cobalt-Deployment") != fmt.Sprint(deployment) ||
		stream.Header.Get("X-Cobalt-Route-Revision") != fmt.Sprint(revision) {
		t.Fatalf("open lease = status %d proto %q deployment %q revision %q",
			stream.Status, stream.Proto, stream.Header.Get("X-Cobalt-Deployment"), stream.Header.Get("X-Cobalt-Route-Revision"))
	}
}

func waitBarrierEntered(t testing.TB, suite *integration.Suite, service, barrier string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		_, lastErr = suite.DirectServiceRequest(ctx, service, "/barrier?barrier="+barrier)
		cancel()
		if lastErr == nil {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("barrier %s on %s was not entered within %s: %v", barrier, service, timeout, lastErr)
}

func openPinnedWebSocket(t testing.TB, suite *integration.Suite, domain string) (*websocket.Conn, *http.Transport) {
	t.Helper()
	target := fmt.Sprintf("127.0.0.1:%d", suite.CaddyHTTPSPort)
	dialer := &net.Dialer{}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, network, target)
		},
		TLSClientConfig: &tls.Config{
			ServerName:         domain,
			InsecureSkipVerify: true, //nolint:gosec // Integration Caddy uses its local CA.
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	connection, response, err := websocket.Dial(ctx, "wss://"+domain+"/ws", &websocket.DialOptions{
		HTTPClient: &http.Client{Transport: transport},
	})
	if err != nil {
		status := 0
		if response != nil {
			status = response.StatusCode
		}
		transport.CloseIdleConnections()
		t.Fatalf("open pinned WebSocket (status %d): %v", status, err)
	}
	return connection, transport
}
