package caddy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const testRouterDataToken = "router-data-token-secret-value"

func TestStableRouterAddressIsProjectIDKeyed(t *testing.T) {
	t.Parallel()
	if got := StableRouterUpstream(42); got != "cobalt-router-42" {
		t.Fatalf("StableRouterUpstream=%q", got)
	}
	if got := StableRouterDialAddress(42); got != "cobalt-router-42:8080" {
		t.Fatalf("StableRouterDialAddress=%q", got)
	}
}

func TestInstallStableRouterHandlerInjectsAuthWithoutDeploymentHeader(t *testing.T) {
	t.Parallel()
	f := newFakeCaddy(t)
	c := f.client()
	c.PatchVerifyBackoff = []time.Duration{0}

	if err := c.InstallStableRouterHandler(context.Background(), 7, testRouterDataToken); err != nil {
		t.Fatalf("InstallStableRouterHandler: %v", err)
	}
	call := findRecordedCall(t, f, http.MethodPatch, "/id/cobalt-project-handler-7")
	body := string(call.Body)
	for _, want := range []string{
		`"@id":"cobalt-project-handler-7"`,
		`"dial":"cobalt-router-7:8080"`,
		`"delete":["Forwarded"]`,
		`"X-Cobalt-Router-Auth":["` + testRouterDataToken + `"]`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("stable handler missing %q: %s", want, body)
		}
	}
	if strings.Contains(body, DeploymentHeader) {
		t.Fatalf("stable handler must not stamp %s: %s", DeploymentHeader, body)
	}
}

func TestEnsureStableRouterHandlerRepairsMissingForwardedDeletion(t *testing.T) {
	t.Parallel()
	f := newFakeCaddy(t)
	f.byID[ProjectHandlerID(7)] = json.RawMessage(`{"handler":"reverse_proxy","headers":{"request":{"set":{"X-Cobalt-Router-Auth":["` + testRouterDataToken + `"]}}},"upstreams":[{"dial":"cobalt-router-7:8080"}]}`)
	c := f.client()
	c.PatchVerifyBackoff = []time.Duration{0}

	if err := c.EnsureStableRouterHandler(context.Background(), 7, testRouterDataToken); err != nil {
		t.Fatalf("EnsureStableRouterHandler: %v", err)
	}
	call := findRecordedCall(t, f, http.MethodPatch, "/id/cobalt-project-handler-7")
	if !strings.Contains(string(call.Body), `"delete":["Forwarded"]`) {
		t.Fatalf("repair did not add Forwarded deletion: %s", call.Body)
	}
}

func TestVerifyStableRouterHandlerRejectsDeletionOfInjectedAuth(t *testing.T) {
	t.Parallel()
	f := newFakeCaddy(t)
	f.byID[ProjectHandlerID(7)] = json.RawMessage(`{"handler":"reverse_proxy","headers":{"request":{"delete":["Forwarded","X-Cobalt-*"],"set":{"X-Cobalt-Router-Auth":["` + testRouterDataToken + `"]}}},"upstreams":[{"dial":"cobalt-router-7:8080"}]}`)
	c := f.client()
	c.PatchVerifyBackoff = []time.Duration{0}

	err := c.VerifyStableRouterHandler(context.Background(), 7, testRouterDataToken)
	var verifyErr *StableRouterHandlerVerifyError
	if !errors.As(err, &verifyErr) {
		t.Fatalf("got %T %v, want StableRouterHandlerVerifyError", err, err)
	}
	if !verifyErr.DropsForwarded || !verifyErr.DropsRouterAuth {
		t.Fatalf("verify details=%+v", verifyErr)
	}
}

func TestEnsureStableRouterHandlerAlreadyCurrentDoesNotMutateCaddy(t *testing.T) {
	t.Parallel()
	f := newFakeCaddy(t)
	raw, err := json.Marshal(stableRouterHandlerBody(7, testRouterDataToken))
	if err != nil {
		t.Fatal(err)
	}
	f.byID[ProjectHandlerID(7)] = raw
	c := f.client()

	if err := c.EnsureStableRouterHandler(context.Background(), 7, testRouterDataToken); err != nil {
		t.Fatalf("EnsureStableRouterHandler: %v", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.calls) != 1 || f.calls[0].Method != http.MethodGet {
		t.Fatalf("already-current ensure mutated Caddy: %+v", f.calls)
	}
}

func TestEnsureStableRouterHandlerMigratesDirectHandler(t *testing.T) {
	t.Parallel()
	f := newFakeCaddy(t)
	f.byID[ProjectHandlerID(7)] = json.RawMessage(`{"@id":"cobalt-project-handler-7","handler":"reverse_proxy","headers":{"response":{"set":{"X-Cobalt-Deployment":["9"]}}},"upstreams":[{"dial":"api-9-web:3000"}]}`)
	c := f.client()
	c.PatchVerifyBackoff = []time.Duration{0}

	if err := c.EnsureStableRouterHandler(context.Background(), 7, testRouterDataToken); err != nil {
		t.Fatalf("EnsureStableRouterHandler: %v", err)
	}
	call := findRecordedCall(t, f, http.MethodPatch, "/id/cobalt-project-handler-7")
	if strings.Contains(string(call.Body), DeploymentHeader) {
		t.Fatalf("migration retained deployment header: %s", call.Body)
	}
}

func TestInspectStableRouterHandlerDoesNotExposeToken(t *testing.T) {
	t.Parallel()
	f := newFakeCaddy(t)
	raw, _ := json.Marshal(stableRouterHandlerBody(7, testRouterDataToken))
	f.byID[ProjectHandlerID(7)] = raw
	c := f.client()

	info, exists, err := c.InspectStableRouterHandler(context.Background(), 7, testRouterDataToken)
	if err != nil || !exists {
		t.Fatalf("InspectStableRouterHandler: exists=%v err=%v", exists, err)
	}
	if info.Upstream != "cobalt-router-7:8080" || !info.RouterAuthSet || !info.RouterAuthMatches ||
		!info.DropsForwarded || info.DropsRouterAuth || info.StampsDeployment {
		t.Fatalf("info=%+v", info)
	}
	if strings.Contains(fmt.Sprintf("%+v", info), testRouterDataToken) {
		t.Fatalf("info leaked data token: %+v", info)
	}
}

func TestVerifyStableRouterHandlerErrorContainsNoToken(t *testing.T) {
	t.Parallel()
	f := newFakeCaddy(t)
	f.byID[ProjectHandlerID(7)] = json.RawMessage(`{"handler":"reverse_proxy","headers":{"request":{"set":{"X-Cobalt-Router-Auth":["wrong-token"]}},"response":{"set":{"X-Cobalt-Deployment":["4"]}}},"upstreams":[{"dial":"old-4-web:80"}]}`)
	c := f.client()
	c.PatchVerifyBackoff = []time.Duration{0}

	err := c.VerifyStableRouterHandler(context.Background(), 7, testRouterDataToken)
	var verifyErr *StableRouterHandlerVerifyError
	if !errors.As(err, &verifyErr) {
		t.Fatalf("got %T %v, want StableRouterHandlerVerifyError", err, err)
	}
	if strings.Contains(err.Error(), testRouterDataToken) || strings.Contains(err.Error(), "wrong-token") {
		t.Fatalf("verify error leaked credential: %v", err)
	}
	if verifyErr.RouterAuthMatches || !verifyErr.StampsDeployment {
		t.Fatalf("verify details=%+v", verifyErr)
	}
}

func TestInstallStableRouterHandlerRedactsEchoedTokenError(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "invalid credential "+testRouterDataToken, http.StatusBadRequest)
	}))
	defer srv.Close()
	c := NewHTTPClient(srv.URL, srv.Client())

	err := c.InstallStableRouterHandler(context.Background(), 7, testRouterDataToken)
	if err == nil {
		t.Fatal("expected install error")
	}
	if strings.Contains(err.Error(), testRouterDataToken) || !strings.Contains(err.Error(), "[REDACTED]") {
		t.Fatalf("credential was not redacted: %v", err)
	}
}

func TestAddStableProjectRouteLoadsStableHandler(t *testing.T) {
	t.Parallel()
	f := newFakeCaddy(t)
	c := f.client()
	c.PatchVerifyBackoff = []time.Duration{0}

	if err := c.AddStableProjectRoute(context.Background(), 12, []string{"stable.example"}, testRouterDataToken); err != nil {
		t.Fatalf("AddStableProjectRoute: %v", err)
	}
	f.mu.Lock()
	config := string(f.config)
	f.mu.Unlock()
	for _, want := range []string{
		`"@id":"cobalt-project-12"`,
		`"stable.example"`,
		`"dial":"cobalt-router-12:8080"`,
		`"X-Cobalt-Router-Auth":["` + testRouterDataToken + `"]`,
	} {
		if !strings.Contains(config, want) {
			t.Errorf("loaded config missing %q: %s", want, config)
		}
	}
	if strings.Contains(config, DeploymentHeader) {
		t.Fatalf("stable route stamps deployment: %s", config)
	}
}

func TestCurrentStableRouterUpstreamReadsLiveHost(t *testing.T) {
	t.Parallel()
	f := newFakeCaddy(t)
	raw, _ := json.Marshal(stableRouterHandlerBody(7, testRouterDataToken))
	f.byID[ProjectHandlerID(7)] = raw
	c := f.client()

	got, err := c.CurrentStableRouterUpstream(context.Background(), 7)
	if err != nil {
		t.Fatalf("CurrentStableRouterUpstream: %v", err)
	}
	if got != "cobalt-router-7" {
		t.Fatalf("upstream=%q", got)
	}
}

func findRecordedCall(t *testing.T, f *fakeCaddy, method, path string) recordedCall {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, call := range f.calls {
		if call.Method == method && call.Path == path {
			return call
		}
	}
	t.Fatalf("no %s %s call in %+v", method, path, f.calls)
	return recordedCall{}
}
