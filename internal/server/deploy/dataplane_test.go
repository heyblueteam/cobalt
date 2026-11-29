package deploy

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/heyblueteam/cobalt/internal/server/caddy"
	"github.com/heyblueteam/cobalt/internal/server/cobaltfile"
	"github.com/heyblueteam/cobalt/internal/server/store"
)

func TestIsProbableHostname(t *testing.T) {
	t.Parallel()
	ok := []string{"blue.app", "wl.blue.app", "a-b.example.com", "localhost"}
	bad := []string{"", "has space.com", "semi;colon", "back`tick", "quote'd", "pipe|d", "$(x)"}
	for _, h := range ok {
		if !isProbableHostname(h) {
			t.Errorf("isProbableHostname(%q) = false, want true", h)
		}
	}
	for _, h := range bad {
		if isProbableHostname(h) {
			t.Errorf("isProbableHostname(%q) = true, want false", h)
		}
	}
}

// noExecProber satisfies ReadinessProber for waitDataPlaneServing. The
// data-plane probe runs from the daemon itself, so it must never exec.
type noExecProber struct{}

func (noExecProber) FindContainerByLabel(context.Context, string) (string, error) {
	return "cobalt-caddy", nil
}

func (noExecProber) Exec(context.Context, string, []string, io.Writer, io.Writer) error {
	return errors.New("unexpected exec: the data-plane probe runs from the daemon")
}

// answer is a canned router reply: a status plus the deployment header ("" = none).
type answer struct {
	status int
	served string
}

// fakeCaddy answers plaintext probes by Host and records which hosts it saw.
type fakeCaddy struct {
	mu       sync.Mutex
	byHost   map[string]answer
	fallback answer
	probed   []string
}

func (f *fakeCaddy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.probed = append(f.probed, r.Host)
	a, ok := f.byHost[r.Host]
	if !ok {
		a = f.fallback
	}
	f.mu.Unlock()
	if a.served != "" {
		w.Header().Set(caddy.DeploymentHeader, a.served)
	}
	w.WriteHeader(a.status)
}

func (f *fakeCaddy) probedHosts() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.probed...)
}

type fakeDomainLister struct {
	domains []string
	err     error
}

func (f fakeDomainLister) ListPrimaryDomainsForProject(context.Context, int64) ([]string, error) {
	return f.domains, f.err
}

// closedAddress returns a loopback address with nothing listening on it.
func closedAddress(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	return addr
}

// useFakeCaddy points the daemon's :80 probe at f and leaves :443 closed.
// Not safe for parallel tests: it swaps package-level addresses.
func useFakeCaddy(t *testing.T, f *fakeCaddy) {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	origHTTP, origHTTPS := caddyHTTPAddress, caddyHTTPSAddress
	caddyHTTPAddress = strings.TrimPrefix(srv.URL, "http://")
	caddyHTTPSAddress = closedAddress(t)
	t.Cleanup(func() { caddyHTTPAddress, caddyHTTPSAddress = origHTTP, origHTTPS })
}

func TestWaitDataPlaneServing(t *testing.T) {
	// Shrink the wait; these globals are only ever read by this function and
	// only when an Orchestrator has a non-nil DataPlaneProber (never in other
	// tests), so mutating them here is safe.
	origTimeout, origPoll := dataPlaneVerifyTimeout, dataPlaneVerifyPoll
	dataPlaneVerifyTimeout, dataPlaneVerifyPoll = 40*time.Millisecond, 5*time.Millisecond
	t.Cleanup(func() { dataPlaneVerifyTimeout, dataPlaneVerifyPoll = origTimeout, origPoll })

	container := &cobaltfile.Cobaltfile{Services: map[string]cobaltfile.Service{
		"web": {Type: cobaltfile.TypeContainer, Port: 3000},
	}}
	static := &cobaltfile.Cobaltfile{Services: map[string]cobaltfile.Service{
		"web": {Type: cobaltfile.TypeStatic},
	}}
	project := store.Project{ID: 1, Name: "api"}
	dep := store.Deployment{Number: 5}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	tests := []struct {
		name      string
		caddy     *fakeCaddy
		cf        *cobaltfile.Cobaltfile
		domains   []string
		wantErr   bool
		errSubstr string
	}{
		{
			name:  "router serves new deployment → pass",
			caddy: &fakeCaddy{fallback: answer{200, "5"}},
			cf:    container, domains: []string{"api.example.com"},
		},
		{
			name:  "router 502s on dead upstream → hard fail (the incident)",
			caddy: &fakeCaddy{fallback: answer{502, ""}},
			cf:    container, domains: []string{"api.example.com"},
			wantErr: true, errSubstr: "never converged",
		},
		{
			name:  "router still serves old deployment → hard fail",
			caddy: &fakeCaddy{fallback: answer{200, "3"}},
			cf:    container, domains: []string{"api.example.com"},
			wantErr: true, errSubstr: "never converged",
		},
		{
			name:  "probe inconclusive (no deployment header) → soft pass",
			caddy: &fakeCaddy{fallback: answer{200, ""}},
			cf:    container, domains: []string{"api.example.com"},
		},
		{
			name:  "static web type → skipped, no probe",
			caddy: &fakeCaddy{fallback: answer{502, ""}},
			cf:    static, domains: []string{"api.example.com"},
		},
		{
			name:  "no domains → skipped",
			caddy: &fakeCaddy{fallback: answer{502, ""}},
			cf:    container, domains: nil,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			useFakeCaddy(t, tc.caddy)
			st := fakeDomainLister{domains: tc.domains}
			err := waitDataPlaneServing(context.Background(), noExecProber{}, st, project, dep, tc.cf, log, io.Discard)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("want error, got nil")
				}
				if tc.errSubstr != "" && !strings.Contains(err.Error(), tc.errSubstr) {
					t.Errorf("error %q missing %q", err, tc.errSubstr)
				}
				return
			}
			if err != nil {
				t.Fatalf("want nil, got %v", err)
			}
		})
	}
}

func TestWaitDataPlaneServing_InconclusiveDomain_TriesNextDomain(t *testing.T) {
	container := &cobaltfile.Cobaltfile{Services: map[string]cobaltfile.Service{
		"web": {Type: cobaltfile.TypeContainer, Port: 3000},
	}}
	fc := &fakeCaddy{byHost: map[string]answer{
		"legacy.example.com": {200, ""},
		"api.example.com":    {200, "5"},
	}}
	useFakeCaddy(t, fc)
	st := fakeDomainLister{domains: []string{"legacy.example.com", "api.example.com"}}
	project := store.Project{ID: 1, Name: "api"}
	dep := store.Deployment{Number: 5}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	err := waitDataPlaneServing(context.Background(), noExecProber{}, st, project, dep, container, log, io.Discard)
	if err != nil {
		t.Fatalf("waitDataPlaneServing: %v", err)
	}
	got := fc.probedHosts()
	if len(got) != 2 || got[0] != "legacy.example.com" || got[1] != "api.example.com" {
		t.Fatalf("probed domains = %v, want both domains in order", got)
	}
}

func TestProbeDataPlaneHTTPSFallbackUsesProjectDomainForHostAndSNI(t *testing.T) {
	t.Parallel()
	type observation struct {
		host string
		sni  string
	}
	observed := make(chan observation, 1)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		observed <- observation{host: r.Host, sni: r.TLS.ServerName}
		w.Header().Set("X-Cobalt-Deployment", "403")
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	address := strings.TrimPrefix(server.URL, "https://")
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://"+r.Host+"/", http.StatusPermanentRedirect)
	}))
	defer redirect.Close()
	httpAddress := strings.TrimPrefix(redirect.URL, "http://")
	result, err := probeDataPlaneAt(context.Background(), "api.blue.app", httpAddress, address)
	if err != nil {
		t.Fatalf("probeDataPlaneAt: %v", err)
	}
	if result.Status != http.StatusNoContent || result.Served != "403" {
		t.Fatalf("result = %+v, want status 204 served 403", result)
	}
	got := <-observed
	if got.host != "api.blue.app" {
		t.Errorf("Host = %q, want api.blue.app", got.host)
	}
	if got.sni != "api.blue.app" {
		t.Errorf("SNI = %q, want api.blue.app", got.sni)
	}
}

func TestProbeDataPlaneFallsBackToHTTPSWhenPlaintextIsClosed(t *testing.T) {
	t.Parallel()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(caddy.DeploymentHeader, "12")
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	result, err := probeDataPlaneAt(context.Background(), "api.blue.app",
		closedAddress(t), strings.TrimPrefix(server.URL, "https://"))
	if err != nil {
		t.Fatalf("probeDataPlaneAt: %v", err)
	}
	if result.Status != http.StatusOK || result.Served != "12" {
		t.Fatalf("result = %+v, want status 200 served 12", result)
	}
}

func TestProbeDataPlaneErrorsWhenNeitherListenerAnswers(t *testing.T) {
	t.Parallel()
	if _, err := probeDataPlaneAt(context.Background(), "api.blue.app", closedAddress(t), closedAddress(t)); err == nil {
		t.Fatal("want error when :80 and :443 are both closed")
	}
}

// slowProxy behaves like Caddy's reverse_proxy in front of a slow upstream:
// the deployment header is only written if the request is still alive when
// the upstream answers. A client that half-closes its side cancels the
// request first, and the router then answers an empty 200 with no header.
func slowProxy(served string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
			return
		case <-time.After(100 * time.Millisecond):
		}
		w.Header().Set(caddy.DeploymentHeader, served)
		w.WriteHeader(http.StatusOK)
	}
}

// Regression: the plaintext probe used to pipe a request into `nc`, which
// half-closes after writing. Through a proxied route that cancelled the
// request, so every probe was inconclusive and old web generations were never
// confirmed for retirement.
func TestProbePlaintextWaitsForProxiedAnswer(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(slowProxy("41"))
	t.Cleanup(server.Close) // outlives the parallel subtests
	address := strings.TrimPrefix(server.URL, "http://")

	t.Run("half-closed request loses the header", func(t *testing.T) {
		t.Parallel()
		conn, err := net.Dial("tcp", address)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		if _, err := io.WriteString(conn, "GET / HTTP/1.1\r\nHost: api.blue.app\r\nConnection: close\r\n\r\n"); err != nil {
			t.Fatal(err)
		}
		if err := conn.(*net.TCPConn).CloseWrite(); err != nil {
			t.Fatal(err)
		}
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		raw, _ := io.ReadAll(conn)
		if strings.Contains(strings.ToLower(string(raw)), strings.ToLower(caddy.DeploymentHeader)) {
			t.Fatalf("half-closed request unexpectedly got the deployment header: %q", raw)
		}
	})

	t.Run("daemon probe gets the header", func(t *testing.T) {
		t.Parallel()
		res, ok := probePlaintext(context.Background(), "api.blue.app", address)
		if !ok {
			t.Fatal("probePlaintext: no answer")
		}
		if res.Status != http.StatusOK || res.Served != "41" {
			t.Fatalf("result = %+v, want status 200 served 41", res)
		}
	})
}
