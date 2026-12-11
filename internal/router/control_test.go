package router

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/heyblueteam/cobalt/internal/routerproto"
)

func TestHTTPControlClientLongPollAndObservation(t *testing.T) {
	desired := testDesired(6, testTarget(6))
	observationReceived := make(chan routerproto.ObservationV1, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if request.Header.Get("Authorization") != "Bearer control-secret" {
			http.Error(w, "bad auth", http.StatusUnauthorized)
			return
		}
		switch request.URL.Path {
		case "/control/v1/router/projects/7/desired":
			if request.Method != http.MethodGet || request.URL.Query().Get("after") != "5" || request.URL.Query().Get("wait") != "2s" {
				http.Error(w, "bad poll", http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(desired)
		case "/control/v1/router/projects/7/observations":
			if request.Method != http.MethodPost || request.Header.Get("Content-Type") != "application/json" {
				http.Error(w, "bad observation", http.StatusBadRequest)
				return
			}
			var observation routerproto.ObservationV1
			if err := json.NewDecoder(request.Body).Decode(&observation); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			observationReceived <- observation
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, request)
		}
	}))
	defer server.Close()

	client, err := NewHTTPControlClient(HTTPControlClientConfig{
		BaseURL:   server.URL + "/control",
		ProjectID: 7,
		Token:     "control-secret",
		PollWait:  2 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := client.LongPoll(context.Background(), 5)
	if err != nil || got == nil || got.Revision != 6 {
		t.Fatalf("LongPoll = %+v, %v", got, err)
	}
	observation := routerproto.ObservationV1{
		Version:         routerproto.APIVersion,
		ProjectID:       7,
		BootID:          "boot-1",
		AppliedRevision: 6,
		Active:          testTarget(6),
		ObservedAt:      time.Now(),
	}
	if err := client.Observe(context.Background(), observation); err != nil {
		t.Fatal(err)
	}
	if got := <-observationReceived; got.BootID != "boot-1" || got.AppliedRevision != 6 {
		t.Fatalf("observation = %+v", got)
	}
}

func TestHTTPControlClientStatusesAndBodyLimit(t *testing.T) {
	for _, test := range []struct {
		name       string
		status     int
		body       string
		wantNil    bool
		wantErr    error
		wantAnyErr bool
	}{
		{name: "unchanged", status: http.StatusNoContent, wantNil: true},
		{name: "deleting", status: http.StatusGone, wantErr: ErrProjectDeleted},
		{name: "server error", status: http.StatusServiceUnavailable, wantAnyErr: true},
		{name: "malformed", status: http.StatusOK, body: `{`, wantAnyErr: true},
		{name: "oversized", status: http.StatusOK, body: strings.Repeat(" ", maxControlBodyBytes+1), wantAnyErr: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(test.status)
				_, _ = w.Write([]byte(test.body))
			}))
			defer server.Close()
			client, err := NewHTTPControlClient(HTTPControlClientConfig{BaseURL: server.URL, ProjectID: 7, Token: "secret"})
			if err != nil {
				t.Fatal(err)
			}
			got, err := client.LongPoll(context.Background(), 0)
			if test.wantNil && (got != nil || err != nil) {
				t.Fatalf("LongPoll = %+v, %v", got, err)
			}
			if test.wantErr != nil && !errors.Is(err, test.wantErr) {
				t.Fatalf("LongPoll error = %v, want %v", err, test.wantErr)
			}
			if test.wantAnyErr && err == nil {
				t.Fatal("LongPoll unexpectedly succeeded")
			}
		})
	}
}

func TestHTTPControlClientRefusesRedirects(t *testing.T) {
	redirected := make(chan struct{}, 1)
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		redirected <- struct{}{}
	}))
	defer target.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", target.URL)
		w.WriteHeader(http.StatusFound)
	}))
	defer server.Close()

	client, err := NewHTTPControlClient(HTTPControlClientConfig{
		BaseURL:   server.URL,
		ProjectID: 7,
		Token:     "secret",
		HTTPClient: &http.Client{
			CheckRedirect: func(*http.Request, []*http.Request) error { return nil },
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.LongPoll(context.Background(), 0); err == nil || !strings.Contains(err.Error(), "HTTP 302") {
		t.Fatalf("LongPoll redirect error = %v", err)
	}
	select {
	case <-redirected:
		t.Fatal("control client followed redirect")
	default:
	}
}

func TestControlLoopHTTPGoneFailsClosedAndStaysHealthy(t *testing.T) {
	pollStarted := make(chan struct{})
	deleteProject := make(chan struct{})
	var startOnce sync.Once
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if !strings.HasSuffix(request.URL.Path, "/desired") {
			http.NotFound(w, request)
			return
		}
		startOnce.Do(func() { close(pollStarted) })
		<-deleteProject
		w.WriteHeader(http.StatusGone)
	}))
	defer server.Close()

	control, err := NewHTTPControlClient(HTTPControlClientConfig{
		BaseURL:   server.URL,
		ProjectID: 7,
		Token:     "secret",
		PollWait:  time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	statePath := filepath.Join(t.TempDir(), "state.json")
	r, err := New(Config{
		ProjectID:            7,
		StatePath:            statePath,
		DataTokens:           []string{testDataToken},
		DesiredState:         control,
		TransportFactory:     func(routerproto.TargetV1) http.RoundTripper { return staticRoundTripper("old-app") },
		OrdinaryDrainTimeout: 10 * time.Millisecond,
		StreamDrainTimeout:   20 * time.Millisecond,
		ControlRetryMin:      time.Millisecond,
		ControlRetryMax:      2 * time.Millisecond,
		Log:                  slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if err := r.ApplyDesired(context.Background(), testDesired(1, testTarget(1))); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	loopDone := make(chan struct{})
	go func() {
		r.desiredLoop(ctx)
		close(loopDone)
	}()
	select {
	case <-pollStarted:
	case <-time.After(time.Second):
		t.Fatal("control poll did not start")
	}
	if response := httptestResponse(r); response.Code != http.StatusOK || response.Body.String() != "old-app" {
		t.Fatalf("pre-delete response = %d %q", response.Code, response.Body.String())
	}

	close(deleteProject)
	waitFor(t, time.Second, func() bool { return r.projectDeleted.Load() })
	select {
	case <-loopDone:
	case <-time.After(time.Second):
		t.Fatal("control loop did not stop after HTTP 410")
	}
	if r.active.Load() != nil {
		t.Fatal("deleted project retained an active target")
	}
	if _, err := os.Stat(statePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("deleted project cache still exists: %v", err)
	}

	started := time.Now()
	response := httptestResponse(r)
	if response.Code != http.StatusServiceUnavailable || response.Body.String() == "old-app" || time.Since(started) > 100*time.Millisecond {
		t.Fatalf("post-delete response = %d %q after %s", response.Code, response.Body.String(), time.Since(started))
	}
	ready := httptest.NewRecorder()
	r.HealthHandler().ServeHTTP(ready, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if ready.Code != http.StatusOK {
		t.Fatalf("post-delete readiness = %d", ready.Code)
	}
	if err := r.ApplyDesired(context.Background(), testDesired(2, testTarget(2))); !errors.Is(err, ErrProjectDeleted) {
		t.Fatalf("post-delete ApplyDesired = %v", err)
	}
}

func TestControlLoopAppliesDesiredAndCallsObservation(t *testing.T) {
	desired := testDesired(1, routerproto.TargetV1{Kind: routerproto.TargetNone})
	client := &oneDesiredClient{desired: desired, calls: make(chan uint64, 2)}
	observations := make(chan routerproto.ObservationV1, 4)
	r, err := New(Config{
		ProjectID:           7,
		StatePath:           filepath.Join(t.TempDir(), "state.json"),
		DataTokens:          []string{testDataToken},
		DesiredState:        client,
		ObservationInterval: time.Hour,
		Observe: func(_ context.Context, observation routerproto.ObservationV1) error {
			observations <- observation
			return nil
		},
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go r.desiredLoop(ctx)
	go r.observationLoop(ctx)

	select {
	case after := <-client.calls:
		if after != 0 {
			t.Fatalf("first after revision = %d", after)
		}
	case <-time.After(time.Second):
		t.Fatal("control client was not polled")
	}
	waitFor(t, time.Second, func() bool { return r.Observation().AppliedRevision == 1 })
	deadline := time.After(time.Second)
	for {
		select {
		case observation := <-observations:
			if observation.AppliedRevision == 1 {
				return
			}
		case <-deadline:
			t.Fatal("observation callback did not report applied revision")
		}
	}
}

func TestControlLoopBootPollRehydratesCachedRevision(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	cached := routerproto.CachedStateV1{
		Version:   routerproto.APIVersion,
		ProjectID: 7,
		Revision:  4,
		Active:    testTarget(4),
	}
	if err := (StateStore{Path: path}).Save(cached); err != nil {
		t.Fatal(err)
	}
	desired := testDesired(4, cached.Active)
	desired.Candidate = ptrRouterTarget(testTarget(5))
	desired.Drains = []routerproto.DrainV1{{ID: "prior-deployment", Target: testTarget(3)}}
	client := &oneDesiredClient{desired: desired, calls: make(chan uint64, 2)}
	r, err := New(Config{
		ProjectID:        7,
		StatePath:        path,
		DataTokens:       []string{testDataToken},
		DesiredState:     client,
		TransportFactory: func(routerproto.TargetV1) http.RoundTripper { return staticRoundTripper("cached") },
		WarmTarget:       func(context.Context, routerproto.TargetV1) error { return nil },
		Log:              slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	cachedRuntime := r.active.Load()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go r.desiredLoop(ctx)

	select {
	case after := <-client.calls:
		if after != 0 {
			t.Fatalf("boot poll after revision = %d, want full fetch", after)
		}
	case <-time.After(time.Second):
		t.Fatal("control client was not polled")
	}
	waitFor(t, time.Second, func() bool {
		observation := r.Observation()
		return observation.CandidateReady && len(observation.Drains) == 1
	})
	observation := r.Observation()
	if r.active.Load() != cachedRuntime || observation.Active != cached.Active || observation.AppliedRevision != cached.Revision {
		t.Fatalf("cached active was replaced during rehydration: %+v", observation)
	}
	if observation.Candidate == nil || *observation.Candidate != *desired.Candidate || observation.Drains[0].ID != "prior-deployment" {
		t.Fatalf("transient desired state was not rehydrated: %+v", observation)
	}
}

func TestHTTPControlClientRejectsCredentialedURL(t *testing.T) {
	for i, rawURL := range []string{"ftp://control", "http://token@control", "http://control?token=x", "http://control/#fragment"} {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			if _, err := NewHTTPControlClient(HTTPControlClientConfig{BaseURL: rawURL, ProjectID: 7, Token: "secret"}); err == nil {
				t.Fatalf("accepted control URL %q", rawURL)
			}
		})
	}
}

type oneDesiredClient struct {
	mu      sync.Mutex
	desired routerproto.DesiredStateV1
	sent    bool
	calls   chan uint64
}

func (c *oneDesiredClient) LongPoll(ctx context.Context, after uint64) (*routerproto.DesiredStateV1, error) {
	c.calls <- after
	c.mu.Lock()
	if !c.sent {
		c.sent = true
		desired := c.desired
		c.mu.Unlock()
		return &desired, nil
	}
	c.mu.Unlock()
	<-ctx.Done()
	return nil, ctx.Err()
}
