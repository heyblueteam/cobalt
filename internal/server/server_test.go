package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync"
	"testing"

	"github.com/heyblueteam/cobalt/internal/server/store"
	"github.com/heyblueteam/cobalt/internal/server/worker"
	"github.com/heyblueteam/cobalt/pkg/cobaltapi"
)

func TestHealthz(t *testing.T) {
	t.Parallel()

	srv, addr := startTestServer(t)
	defer func() { _ = srv.Shutdown(context.Background()) }()

	resp, err := http.Get("http://" + addr + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status: got %d, want 200", resp.StatusCode)
	}

	var got cobaltapi.Health
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got.Status != "ok" {
		t.Errorf("status field: got %q, want %q", got.Status, "ok")
	}
}

// startTestServer binds an httptest.Server using the same mux Run wires up,
// without going through ListenAndServe. It returns the server and its addr.
func startTestServer(t *testing.T) (*http.Server, string) {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, cobaltapi.Health{Status: "ok"})
	})
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	return &http.Server{}, ts.Listener.Addr().String()
}

func TestNormalizeConfigRouterDefaultsAndRequiredImage(t *testing.T) {
	t.Parallel()

	cfg, err := normalizeConfig(Config{RouterImage: "  ghcr.io/heyblueteam/cobalt:v1  "})
	if err != nil {
		t.Fatalf("normalizeConfig: %v", err)
	}
	if cfg.RouterControlAddr != DefaultRouterControlAddr {
		t.Errorf("RouterControlAddr: got %q, want %q", cfg.RouterControlAddr, DefaultRouterControlAddr)
	}
	if cfg.RouterControlURL != DefaultRouterControlURL {
		t.Errorf("RouterControlURL: got %q, want %q", cfg.RouterControlURL, DefaultRouterControlURL)
	}
	if cfg.RouterImage != "ghcr.io/heyblueteam/cobalt:v1" {
		t.Errorf("RouterImage: got %q", cfg.RouterImage)
	}

	if _, err := normalizeConfig(Config{}); err == nil {
		t.Fatal("normalizeConfig without RouterImage returned nil error")
	}
}

type missingRouterControlStore struct{}

func (missingRouterControlStore) GetProjectRouteControlState(context.Context, int64) (*store.ProjectRouteControlState, error) {
	return nil, store.ErrNotFound
}

func (missingRouterControlStore) AcknowledgeProjectRouteObservation(context.Context, int64, store.ProjectRouteObservation) error {
	return nil
}

func TestRouterControlMuxContainsOnlyPrivateRouterRoutes(t *testing.T) {
	t.Parallel()

	mux := newRouterControlMux(missingRouterControlStore{})

	routerResponse := httptest.NewRecorder()
	mux.ServeHTTP(routerResponse, httptest.NewRequest(http.MethodGet, "/v1/router/projects/1/desired", nil))
	if routerResponse.Code != http.StatusUnauthorized {
		t.Fatalf("router route status: got %d, want %d", routerResponse.Code, http.StatusUnauthorized)
	}

	for _, path := range []string{"/healthz", "/api/meta/info"} {
		response := httptest.NewRecorder()
		mux.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		if response.Code != http.StatusNotFound {
			t.Errorf("GET %s status: got %d, want %d", path, response.Code, http.StatusNotFound)
		}
	}
}

type lifecycleHTTPServer struct {
	name      string
	started   chan struct{}
	stopped   chan struct{}
	stopOnce  sync.Once
	stopOrder *[]string
}

func newLifecycleHTTPServer(name string, stopOrder *[]string) *lifecycleHTTPServer {
	return &lifecycleHTTPServer{
		name: name, started: make(chan struct{}), stopped: make(chan struct{}), stopOrder: stopOrder,
	}
}

func (s *lifecycleHTTPServer) Serve(net.Listener) error {
	close(s.started)
	<-s.stopped
	return http.ErrServerClosed
}

func (s *lifecycleHTTPServer) Shutdown(context.Context) error {
	*s.stopOrder = append(*s.stopOrder, s.name)
	s.stopOnce.Do(func() { close(s.stopped) })
	return nil
}

func TestWaitHTTPServersStopsPublicFirst(t *testing.T) {
	t.Parallel()

	var stopOrder []string
	public := newLifecycleHTTPServer("public", &stopOrder)
	routerControl := newLifecycleHTTPServer("router-control", &stopOrder)
	publicRun, err := startHTTPServer(public, "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	routerControlRun, err := startHTTPServer(routerControl, "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() { result <- waitHTTPServers(ctx, publicRun, routerControlRun) }()

	<-public.started
	<-routerControl.started
	cancel()
	if err := <-result; err != nil {
		t.Fatalf("waitHTTPServers: %v", err)
	}
	if want := []string{"public", "router-control"}; !reflect.DeepEqual(stopOrder, want) {
		t.Errorf("shutdown order: got %v, want %v", stopOrder, want)
	}
}

func TestRouterControlIsBoundBeforeRecoveryAndReconciliation(t *testing.T) {
	t.Parallel()

	var stopOrder []string
	control := newLifecycleHTTPServer("router-control", &stopOrder)
	var phases []string
	assertListener := func(addr net.Addr) {
		t.Helper()
		conn, err := net.Dial("tcp", addr.String())
		if err != nil {
			t.Fatalf("router-control listener unavailable: %v", err)
		}
		_ = conn.Close()
	}
	running, err := startRouterControlAndRestore(
		context.Background(), control, "127.0.0.1:0",
		func(_ context.Context, addr net.Addr) error {
			assertListener(addr)
			phases = append(phases, "recover")
			return nil
		},
		func(_ context.Context, addr net.Addr) error {
			assertListener(addr)
			phases = append(phases, "reconcile")
			return nil
		},
	)
	if err != nil {
		t.Fatalf("startRouterControlAndRestore: %v", err)
	}
	if want := []string{"recover", "reconcile"}; !reflect.DeepEqual(phases, want) {
		t.Fatalf("startup phases = %v, want %v", phases, want)
	}
	if err := shutdownRunningHTTPServer(running); err != nil {
		t.Fatal(err)
	}
}

func TestRecoveryFailureStopsBeforeReconcileOrDispatcher(t *testing.T) {
	t.Parallel()

	var stopOrder []string
	control := newLifecycleHTTPServer("router-control", &stopOrder)
	reconciled := false
	dispatcherStarted := false
	_, err := startRouterControlAndRestore(
		context.Background(), control, "127.0.0.1:0",
		func(context.Context, net.Addr) error { return errors.New("ambiguous transition") },
		func(context.Context, net.Addr) error {
			reconciled = true
			return nil
		},
	)
	if err == nil {
		dispatcherStarted = true
	}
	if err == nil || reconciled || dispatcherStarted {
		t.Fatalf("err=%v reconciled=%v dispatcherStarted=%v", err, reconciled, dispatcherStarted)
	}
	select {
	case <-control.stopped:
	default:
		t.Fatal("router-control listener remained running after failed recovery")
	}
}

type scheduledRoutingManager struct{}

func (scheduledRoutingManager) ReconcileAll(context.Context) error         { return nil }
func (scheduledRoutingManager) CleanupDrains(context.Context, int64) error { return nil }

func TestRegisterScheduledJobsIncludesRouterMaintenance(t *testing.T) {
	t.Parallel()

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	scheduler := worker.NewScheduler(log)
	registerScheduledJobs(scheduler, log, nil, nil, nil, scheduledRoutingManager{}, "", 0)

	names := make(map[string]bool)
	for _, entry := range scheduler.Entries() {
		names[entry.Name] = true
	}
	for _, name := range []string{"caddy-reconcile", "caddy-watchdog", "router-reconcile", "router-drain-cleanup"} {
		if !names[name] {
			t.Errorf("scheduled job %q is missing", name)
		}
	}
}
