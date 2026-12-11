package router

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/heyblueteam/cobalt/internal/routerproto"
)

func TestRouterAuthNoTargetAndTokenRotation(t *testing.T) {
	r := newTestRouter(t, func(routerproto.TargetV1) http.RoundTripper {
		t.Fatal("transport should not be created for a none target")
		return nil
	})

	for _, token := range []string{"", "wrong"} {
		request := httptest.NewRequest(http.MethodGet, "http://router/private", nil)
		if token != "" {
			request.Header.Set(routerproto.DataPlaneAuthHeader, token)
		}
		response := httptest.NewRecorder()
		r.ServeHTTP(response, request)
		if response.Code != http.StatusNotFound {
			t.Fatalf("token %q status = %d, want 404", token, response.Code)
		}
		if response.Header().Get(routerproto.DeploymentHeader) != "" {
			t.Fatal("unauthenticated response leaked target identity")
		}
	}

	response := httptest.NewRecorder()
	r.ServeHTTP(response, authorizedRequest(http.MethodGet, "http://router/", nil))
	if response.Code != http.StatusServiceUnavailable || response.Header().Get("Retry-After") != "1" {
		t.Fatalf("no-target response = %d %v", response.Code, response.Header())
	}
	if response.Header().Get(routerproto.DeploymentHeader) != "none" || response.Header().Get(routerproto.RouteRevisionHeader) != "0" {
		t.Fatalf("no-target identity headers = %v", response.Header())
	}

	desired := testDesired(1, routerproto.TargetV1{Kind: routerproto.TargetNone})
	desired.DataTokens = []string{testDataToken, "rotated-token"}
	if err := r.ApplyDesired(context.Background(), desired); err != nil {
		t.Fatal(err)
	}
	for _, token := range []string{testDataToken, "rotated-token"} {
		request := httptest.NewRequest(http.MethodGet, "http://router/", nil)
		request.Header.Set(routerproto.DataPlaneAuthHeader, token)
		response := httptest.NewRecorder()
		r.ServeHTTP(response, request)
		if response.Code != http.StatusServiceUnavailable {
			t.Fatalf("rotated token %q status = %d", token, response.Code)
		}
	}

	desired.Revision = 2
	desired.DataTokens = []string{"rotated-token"}
	if err := r.ApplyDesired(context.Background(), desired); err != nil {
		t.Fatal(err)
	}
	oldResponse := httptest.NewRecorder()
	r.ServeHTTP(oldResponse, authorizedRequest(http.MethodGet, "http://router/", nil))
	if oldResponse.Code != http.StatusNotFound {
		t.Fatalf("removed token status = %d", oldResponse.Code)
	}
}

func TestRouterRequestUsesOneTargetAcrossSwitchAndDrainsOld(t *testing.T) {
	startedA := make(chan struct{})
	releaseA := make(chan struct{})
	upstreamA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(startedA)
		<-releaseA
		_, _ = w.Write([]byte("A"))
	}))
	defer upstreamA.Close()
	upstreamB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("B"))
	}))
	defer upstreamB.Close()

	transports := map[int]*closeCountingTransport{}
	var transportsMu sync.Mutex
	r := newTestRouter(t, func(target routerproto.TargetV1) http.RoundTripper {
		address := upstreamA.URL
		if target.DeploymentNumber == 2 {
			address = upstreamB.URL
		}
		transport := &closeCountingTransport{Transport: dialTransport(t, address)}
		transportsMu.Lock()
		transports[target.DeploymentNumber] = transport
		transportsMu.Unlock()
		return transport
	})
	if err := r.ApplyDesired(context.Background(), testDesired(1, testTarget(1))); err != nil {
		t.Fatal(err)
	}

	firstResponse := httptest.NewRecorder()
	firstDone := make(chan struct{})
	go func() {
		r.ServeHTTP(firstResponse, authorizedRequest(http.MethodGet, "http://public/hold", nil))
		close(firstDone)
	}()
	<-startedA

	desiredB := testDesired(2, testTarget(2))
	desiredB.Drains = []routerproto.DrainV1{{ID: "deployment-1", Target: testTarget(1)}}
	if err := r.ApplyDesired(context.Background(), desiredB); err != nil {
		t.Fatal(err)
	}
	observation := r.Observation()
	if len(observation.Drains) != 1 || observation.Drains[0].Counts.Ordinary != 1 {
		t.Fatalf("drain observation = %+v", observation.Drains)
	}
	transportsMu.Lock()
	closedIdle := transports[1].closeCalls.Load()
	transportsMu.Unlock()
	if closedIdle == 0 {
		t.Fatal("old target idle connections were not closed at cutover")
	}

	secondResponse := httptest.NewRecorder()
	r.ServeHTTP(secondResponse, authorizedRequest(http.MethodGet, "http://public/new", nil))
	if body := secondResponse.Body.String(); body != "B" {
		t.Fatalf("post-switch response body = %q", body)
	}
	close(releaseA)
	select {
	case <-firstDone:
	case <-time.After(time.Second):
		t.Fatal("old request did not finish")
	}
	if body := firstResponse.Body.String(); body != "A" {
		t.Fatalf("pre-switch response body = %q", body)
	}
	if firstResponse.Header().Get(routerproto.DeploymentHeader) != "1" || secondResponse.Header().Get(routerproto.DeploymentHeader) != "2" {
		t.Fatalf("responses crossed targets: A=%v B=%v", firstResponse.Header(), secondResponse.Header())
	}
	if counts := r.Observation().Drains[0].Counts; counts != (routerproto.CountsV1{}) {
		t.Fatalf("completed drain counts = %+v", counts)
	}
}

func TestProjectDeletionDrainsExistingLeaseAndRejectsStaleTarget(t *testing.T) {
	started := make(chan struct{})
	canceled := make(chan struct{})
	r := newTestRouter(t, func(routerproto.TargetV1) http.RoundTripper {
		return roundTripFunc(func(request *http.Request) (*http.Response, error) {
			close(started)
			<-request.Context().Done()
			close(canceled)
			return nil, request.Context().Err()
		})
	})
	r.config.OrdinaryDrainTimeout = 10 * time.Millisecond
	r.config.StreamDrainTimeout = 30 * time.Millisecond
	if err := r.ApplyDesired(context.Background(), testDesired(1, testTarget(1))); err != nil {
		t.Fatal(err)
	}
	staleTarget := r.active.Load()
	requestDone := make(chan struct{})
	go func() {
		r.ServeHTTP(httptest.NewRecorder(), authorizedRequest(http.MethodGet, "http://public/hold", nil))
		close(requestDone)
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("existing request did not start")
	}

	r.handleProjectDeleted(context.Background())
	response := httptestResponse(r)
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("new request after deletion = %d", response.Code)
	}
	if _, lease := staleTarget.startRequest(context.Background()); lease != nil {
		lease.finish()
		t.Fatal("stale active pointer accepted a request after deletion")
	}
	select {
	case <-canceled:
	case <-time.After(time.Second):
		t.Fatal("existing lease was not canceled on its drain deadline")
	}
	select {
	case <-requestDone:
	case <-time.After(time.Second):
		t.Fatal("existing request did not finish after cancellation")
	}
}

func TestProjectDeletionRetriesCacheRemovalFailClosed(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "state.json")
	r, err := New(Config{
		ProjectID:        7,
		StatePath:        statePath,
		DataTokens:       []string{testDataToken},
		TransportFactory: func(routerproto.TargetV1) http.RoundTripper { return staticRoundTripper("old-app") },
		ControlRetryMin:  time.Millisecond,
		ControlRetryMax:  2 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if err := r.ApplyDesired(context.Background(), testDesired(1, testTarget(1))); err != nil {
		t.Fatal(err)
	}
	store := &controlledRemoveStore{
		StateStore:   StateStore{Path: statePath},
		retryStarted: make(chan struct{}),
		allowRemove:  make(chan struct{}),
	}
	r.store = store
	deletionDone := make(chan struct{})
	go func() {
		r.handleProjectDeleted(context.Background())
		close(deletionDone)
	}()
	select {
	case <-store.retryStarted:
	case <-time.After(time.Second):
		t.Fatal("cache removal was not retried")
	}

	if response := httptestResponse(r); response.Code != http.StatusServiceUnavailable || response.Body.String() == "old-app" {
		t.Fatalf("removal failure reopened traffic: %d %q", response.Code, response.Body.String())
	}
	if !r.ready.Load() {
		t.Fatal("removal failure made router unhealthy")
	}
	tombstone, err := (StateStore{Path: statePath}).Load()
	if err != nil {
		t.Fatalf("load deletion tombstone: %v", err)
	}
	if tombstone.Active.Kind != routerproto.TargetNone {
		t.Fatalf("removal failure retained cached target: %+v", tombstone.Active)
	}
	restarted, err := New(Config{
		ProjectID:        7,
		StatePath:        statePath,
		DataTokens:       []string{testDataToken},
		TransportFactory: func(routerproto.TargetV1) http.RoundTripper { return staticRoundTripper("old-app") },
	})
	if err != nil {
		t.Fatal(err)
	}
	if response := httptestResponse(restarted); response.Code != http.StatusServiceUnavailable || response.Body.String() == "old-app" {
		restarted.Close()
		t.Fatalf("restart from deletion tombstone = %d %q", response.Code, response.Body.String())
	}
	restarted.Close()

	close(store.allowRemove)
	select {
	case <-deletionDone:
	case <-time.After(time.Second):
		t.Fatal("cache removal retry did not finish")
	}
	if _, err := os.Stat(statePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cache survived successful retry: %v", err)
	}
}

func TestProjectDeletionRacesWithRequestsAndApplies(t *testing.T) {
	r := newTestRouter(t, func(routerproto.TargetV1) http.RoundTripper { return staticRoundTripper("old-app") })
	if err := r.ApplyDesired(context.Background(), testDesired(1, testTarget(1))); err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	errorsCh := make(chan error, 32)
	var wait sync.WaitGroup
	for range 8 {
		wait.Add(1)
		go func() {
			defer wait.Done()
			<-start
			for range 100 {
				response := httptestResponse(r)
				if response.Code != http.StatusOK && response.Code != http.StatusServiceUnavailable {
					errorsCh <- fmt.Errorf("concurrent request status %d", response.Code)
					return
				}
			}
		}()
	}
	for revision := uint64(2); revision <= 20; revision++ {
		wait.Add(1)
		go func() {
			defer wait.Done()
			<-start
			err := r.ApplyDesired(context.Background(), testDesired(revision, testTarget(1)))
			if err != nil && !errors.Is(err, ErrStaleRevision) && !errors.Is(err, ErrProjectDeleted) {
				errorsCh <- fmt.Errorf("concurrent ApplyDesired(%d): %w", revision, err)
			}
		}()
	}
	deletionDone := make(chan struct{})
	go func() {
		<-start
		r.handleProjectDeleted(context.Background())
		close(deletionDone)
	}()
	close(start)
	wait.Wait()
	select {
	case <-deletionDone:
	case <-time.After(time.Second):
		t.Fatal("concurrent deletion did not finish")
	}
	close(errorsCh)
	for err := range errorsCh {
		t.Error(err)
	}
	for range 100 {
		response := httptestResponse(r)
		if response.Code != http.StatusServiceUnavailable || response.Body.String() == "old-app" {
			t.Fatalf("request after raced deletion = %d %q", response.Code, response.Body.String())
		}
	}
}

func TestRouterHardDeadlineCancelsSSE(t *testing.T) {
	streamStarted := make(chan struct{})
	streamCanceled := make(chan struct{})
	upstreamA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: A\n\n"))
		w.(http.Flusher).Flush()
		close(streamStarted)
		<-request.Context().Done()
		close(streamCanceled)
	}))
	defer upstreamA.Close()
	upstreamB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("B")) }))
	defer upstreamB.Close()

	r := newTestRouter(t, func(target routerproto.TargetV1) http.RoundTripper {
		if target.DeploymentNumber == 1 {
			return dialTransport(t, upstreamA.URL)
		}
		return dialTransport(t, upstreamB.URL)
	})
	r.config.OrdinaryDrainTimeout = 20 * time.Millisecond
	r.config.StreamDrainTimeout = 80 * time.Millisecond
	if err := r.ApplyDesired(context.Background(), testDesired(1, testTarget(1))); err != nil {
		t.Fatal(err)
	}

	requestDone := make(chan struct{})
	go func() {
		r.ServeHTTP(httptest.NewRecorder(), authorizedRequest(http.MethodGet, "http://public/events", nil))
		close(requestDone)
	}()
	<-streamStarted
	waitFor(t, time.Second, func() bool { return r.Observation().ActiveCounts.Streams == 1 })
	deadline := time.Now().Add(80 * time.Millisecond)
	desiredB := testDesired(2, testTarget(2))
	desiredB.Drains = []routerproto.DrainV1{{ID: "stream-a", Target: testTarget(1), HardDeadline: &deadline}}
	if err := r.ApplyDesired(context.Background(), desiredB); err != nil {
		t.Fatal(err)
	}

	select {
	case <-streamCanceled:
	case <-time.After(time.Second):
		t.Fatal("SSE upstream was not canceled at hard deadline")
	}
	select {
	case <-requestDone:
	case <-time.After(time.Second):
		t.Fatal("SSE proxy did not finish after hard deadline")
	}
	observation := r.Observation()
	if len(observation.Drains) != 1 || !observation.Drains[0].Forced || observation.Counters.ForcedDrains != 1 {
		t.Fatalf("forced drain observation = %+v", observation)
	}
}

func TestRouterOrdinaryDeadlineDoesNotForceDrain(t *testing.T) {
	started := make(chan struct{})
	canceled := make(chan struct{})
	upstreamA := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, request *http.Request) {
		close(started)
		<-request.Context().Done()
		close(canceled)
	}))
	defer upstreamA.Close()
	upstreamB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("B")) }))
	defer upstreamB.Close()
	r := newTestRouter(t, func(target routerproto.TargetV1) http.RoundTripper {
		if target.DeploymentNumber == 1 {
			return dialTransport(t, upstreamA.URL)
		}
		return dialTransport(t, upstreamB.URL)
	})
	r.config.OrdinaryDrainTimeout = 20 * time.Millisecond
	r.config.StreamDrainTimeout = 200 * time.Millisecond
	if err := r.ApplyDesired(context.Background(), testDesired(1, testTarget(1))); err != nil {
		t.Fatal(err)
	}

	done := make(chan struct{})
	go func() {
		r.ServeHTTP(httptest.NewRecorder(), authorizedRequest(http.MethodGet, "http://public/ordinary", nil))
		close(done)
	}()
	<-started
	desired := testDesired(2, testTarget(2))
	desired.Drains = []routerproto.DrainV1{{ID: "ordinary", Target: testTarget(1)}}
	if err := r.ApplyDesired(context.Background(), desired); err != nil {
		t.Fatal(err)
	}
	select {
	case <-canceled:
	case <-time.After(time.Second):
		t.Fatal("ordinary request was not canceled at its deadline")
	}
	<-done
	observation := r.Observation()
	if observation.Drains[0].Forced || observation.Counters.ForcedDrains != 0 {
		t.Fatalf("ordinary deadline marked target forced: %+v", observation)
	}
}

func TestCandidateWarmingRetriesUntilReady(t *testing.T) {
	var attempts atomic.Int64
	r := newTestRouter(t, defaultTransport)
	r.config.ControlRetryMin = time.Millisecond
	r.config.ControlRetryMax = 2 * time.Millisecond
	r.config.WarmTarget = func(context.Context, routerproto.TargetV1) error {
		if attempts.Add(1) < 3 {
			return errors.New("not ready")
		}
		return nil
	}
	desired := testDesired(1, routerproto.TargetV1{Kind: routerproto.TargetNone})
	desired.Candidate = ptrRouterTarget(testTarget(2))
	if err := r.ApplyDesired(context.Background(), desired); err != nil {
		t.Fatal(err)
	}
	waitFor(t, time.Second, func() bool { return r.Observation().CandidateReady })
	if got := attempts.Load(); got != 3 {
		t.Fatalf("warm attempts = %d, want 3", got)
	}
}

func TestCandidateWarmingStopsWhenCandidateIsReplaced(t *testing.T) {
	firstStarted := make(chan struct{})
	firstCanceled := make(chan struct{})
	r := newTestRouter(t, defaultTransport)
	r.config.WarmTarget = func(ctx context.Context, target routerproto.TargetV1) error {
		if target.DeploymentNumber == 2 {
			close(firstStarted)
			<-ctx.Done()
			close(firstCanceled)
			return ctx.Err()
		}
		return nil
	}
	first := testDesired(1, routerproto.TargetV1{Kind: routerproto.TargetNone})
	first.Candidate = ptrRouterTarget(testTarget(2))
	if err := r.ApplyDesired(context.Background(), first); err != nil {
		t.Fatal(err)
	}
	<-firstStarted
	second := testDesired(2, routerproto.TargetV1{Kind: routerproto.TargetNone})
	second.Candidate = ptrRouterTarget(testTarget(3))
	if err := r.ApplyDesired(context.Background(), second); err != nil {
		t.Fatal(err)
	}
	select {
	case <-firstCanceled:
	case <-time.After(time.Second):
		t.Fatal("replaced candidate warming was not canceled")
	}
	waitFor(t, time.Second, func() bool {
		observation := r.Observation()
		return observation.CandidateReady && observation.Candidate != nil && *observation.Candidate == testTarget(3)
	})
}

func TestRouterCloseCancelsWarmingAndRejectsConcurrentApplies(t *testing.T) {
	warming := make(chan struct{})
	warmCanceled := make(chan struct{})
	var warmOnce sync.Once
	r := newTestRouter(t, defaultTransport)
	r.config.WarmTarget = func(ctx context.Context, _ routerproto.TargetV1) error {
		warmOnce.Do(func() { close(warming) })
		<-ctx.Done()
		close(warmCanceled)
		return ctx.Err()
	}
	desired := testDesired(1, routerproto.TargetV1{Kind: routerproto.TargetNone})
	desired.Candidate = ptrRouterTarget(testTarget(2))
	if err := r.ApplyDesired(context.Background(), desired); err != nil {
		t.Fatal(err)
	}
	<-warming

	start := make(chan struct{})
	var wait sync.WaitGroup
	for revision := uint64(2); revision < 18; revision++ {
		wait.Add(1)
		go func() {
			defer wait.Done()
			<-start
			desired := testDesired(revision, routerproto.TargetV1{Kind: routerproto.TargetNone})
			desired.Candidate = ptrRouterTarget(testTarget(2))
			err := r.ApplyDesired(context.Background(), desired)
			if err != nil && !errors.Is(err, ErrStaleRevision) && !errors.Is(err, ErrRouterClosed) {
				t.Errorf("concurrent ApplyDesired(%d): %v", revision, err)
			}
		}()
	}
	close(start)
	r.Close()
	wait.Wait()
	select {
	case <-warmCanceled:
	case <-time.After(time.Second):
		t.Fatal("Close did not cancel and wait for candidate warming")
	}
	if err := r.ApplyDesired(context.Background(), testDesired(20, routerproto.TargetV1{Kind: routerproto.TargetNone})); !errors.Is(err, ErrRouterClosed) {
		t.Fatalf("ApplyDesired after Close = %v, want ErrRouterClosed", err)
	}
}

func TestGracefulShutdownPreservesLongLivedLeasesUntilHardDeadline(t *testing.T) {
	for _, test := range []struct {
		name string
		kind requestKind
	}{
		{name: "SSE", kind: requestStream},
		{name: "WebSocket", kind: requestWebSocket},
	} {
		t.Run(test.name, func(t *testing.T) {
			r := newTestRouter(t, defaultTransport)
			r.config.OrdinaryDrainTimeout = 10 * time.Millisecond
			r.config.StreamDrainTimeout = 60 * time.Millisecond
			r.config.ShutdownTimeout = 150 * time.Millisecond
			if err := r.ApplyDesired(context.Background(), testDesired(1, testTarget(1))); err != nil {
				t.Fatal(err)
			}
			leaseCtx, lease := r.active.Load().startRequest(context.Background())
			lease.classify(test.kind)
			leaseFinished := make(chan struct{})
			go func() {
				<-leaseCtx.Done()
				lease.finish()
				close(leaseFinished)
			}()
			shutdownDone := make(chan error, 1)
			go func() { shutdownDone <- r.shutdownServers() }()

			time.Sleep(25 * time.Millisecond)
			select {
			case <-leaseCtx.Done():
				t.Fatalf("%s lease was canceled at the ordinary deadline", test.name)
			default:
			}
			select {
			case <-leaseFinished:
			case <-time.After(time.Second):
				t.Fatalf("%s lease was not canceled at the hard deadline", test.name)
			}
			if !errors.Is(context.Cause(leaseCtx), ErrDrainDeadline) {
				t.Fatalf("%s cancellation cause = %v", test.name, context.Cause(leaseCtx))
			}
			select {
			case err := <-shutdownDone:
				if err != nil {
					t.Fatalf("shutdown: %v", err)
				}
			case <-time.After(time.Second):
				t.Fatal("shutdown did not finish after leases drained")
			}
		})
	}
}

func TestRouterConcurrentCutoversNeverMixTargets(t *testing.T) {
	upstreamA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("A")) }))
	defer upstreamA.Close()
	upstreamB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("B")) }))
	defer upstreamB.Close()
	r := newTestRouter(t, func(target routerproto.TargetV1) http.RoundTripper {
		if target.DeploymentNumber == 1 {
			return dialTransport(t, upstreamA.URL)
		}
		return dialTransport(t, upstreamB.URL)
	})
	r.config.OrdinaryDrainTimeout = time.Second
	r.config.StreamDrainTimeout = time.Second
	if err := r.ApplyDesired(context.Background(), testDesired(1, testTarget(1))); err != nil {
		t.Fatal(err)
	}

	const requesters = 8
	stop := make(chan struct{})
	errors := make(chan string, requesters)
	var wait sync.WaitGroup
	for range requesters {
		wait.Add(1)
		go func() {
			defer wait.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				response := httptest.NewRecorder()
				r.ServeHTTP(response, authorizedRequest(http.MethodGet, "http://public/identity", nil))
				if response.Code == http.StatusServiceUnavailable {
					continue // Selected just before that immutable target began draining.
				}
				deployment := response.Header().Get(routerproto.DeploymentHeader)
				body := response.Body.String()
				if (deployment == "1" && body != "A") || (deployment == "2" && body != "B") || (deployment != "1" && deployment != "2") {
					select {
					case errors <- "deployment=" + deployment + " body=" + body:
					default:
					}
					return
				}
			}
		}()
	}
	for revision := uint64(2); revision <= 30; revision++ {
		number := 1
		oldNumber := 2
		if revision%2 == 0 {
			number = 2
			oldNumber = 1
		}
		desired := testDesired(revision, testTarget(number))
		desired.Drains = []routerproto.DrainV1{{ID: fmt.Sprintf("switch-%d", revision), Target: testTarget(oldNumber)}}
		if err := r.ApplyDesired(context.Background(), desired); err != nil {
			t.Fatal(err)
		}
	}
	close(stop)
	wait.Wait()
	select {
	case err := <-errors:
		t.Fatal(err)
	default:
	}
}

func TestRouterSameTargetRevisionDoesNotForceExistingRequests(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			close(started)
			<-release
		}
		_, _ = w.Write([]byte("A"))
	}))
	defer upstream.Close()
	r := newTestRouter(t, func(routerproto.TargetV1) http.RoundTripper { return dialTransport(t, upstream.URL) })
	r.config.OrdinaryDrainTimeout = 10 * time.Millisecond
	r.config.StreamDrainTimeout = 20 * time.Millisecond
	r.config.WarmTarget = func(context.Context, routerproto.TargetV1) error { return nil }
	if err := r.ApplyDesired(context.Background(), testDesired(1, testTarget(1))); err != nil {
		t.Fatal(err)
	}
	activeBeforePrepare := r.active.Load()

	done := make(chan struct{})
	response := httptest.NewRecorder()
	go func() {
		r.ServeHTTP(response, authorizedRequest(http.MethodGet, "http://public/hold", nil))
		close(done)
	}()
	<-started
	desired := testDesired(2, testTarget(1))
	desired.Candidate = ptrRouterTarget(testTarget(2))
	if err := r.ApplyDesired(context.Background(), desired); err != nil {
		t.Fatal(err)
	}
	if r.active.Load() != activeBeforePrepare {
		t.Fatal("same-target revision replaced the active runtime")
	}
	waitFor(t, time.Second, func() bool { return r.Observation().CandidateReady })
	time.Sleep(30 * time.Millisecond)
	select {
	case <-done:
		t.Fatal("same-target revision canceled an existing request")
	default:
	}
	observation := r.Observation()
	if len(observation.Drains) != 0 || !observation.CandidateReady || observation.AppliedRevision != 2 {
		t.Fatalf("same-target observation = %+v", observation)
	}
	close(release)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("existing request did not finish")
	}
	if response.Body.String() != "A" || response.Header().Get(routerproto.RouteRevisionHeader) != "1" {
		t.Fatalf("existing response = %q headers=%v", response.Body.String(), response.Header())
	}
	newResponse := httptest.NewRecorder()
	r.ServeHTTP(newResponse, authorizedRequest(http.MethodGet, "http://public/new", nil))
	if newResponse.Header().Get(routerproto.RouteRevisionHeader) != "2" {
		t.Fatalf("new response revision = %q", newResponse.Header().Get(routerproto.RouteRevisionHeader))
	}
}

func TestSameTargetPreparePreservesStreamingLeaseForCommitDrain(t *testing.T) {
	r := newTestRouter(t, defaultTransport)
	r.config.WarmTarget = func(context.Context, routerproto.TargetV1) error { return nil }
	if err := r.ApplyDesired(context.Background(), testDesired(2, testTarget(1))); err != nil {
		t.Fatal(err)
	}
	activeA := r.active.Load()
	_, streamLease := activeA.startRequest(context.Background())
	streamLease.classify(requestStream)

	prepare := testDesired(3, testTarget(1))
	prepare.Candidate = ptrRouterTarget(testTarget(2))
	if err := r.ApplyDesired(context.Background(), prepare); err != nil {
		t.Fatal(err)
	}
	if r.active.Load() != activeA {
		t.Fatal("same-A prepare replaced the runtime holding the stream")
	}
	if streamLease.revision != 2 || activeA.revision.Load() != 3 {
		t.Fatalf("captured revision = %d, active revision = %d", streamLease.revision, activeA.revision.Load())
	}

	commit := testDesired(4, testTarget(2))
	commit.Drains = []routerproto.DrainV1{{ID: "deployment-a", Target: testTarget(1)}}
	if err := r.ApplyDesired(context.Background(), commit); err != nil {
		t.Fatal(err)
	}
	observation := r.Observation()
	if len(observation.Drains) != 1 || observation.Drains[0].Counts.Streams != 1 {
		t.Fatalf("commit reported A drain complete with live stream: %+v", observation.Drains)
	}
	streamLease.finish()
	waitFor(t, time.Second, func() bool {
		observation := r.Observation()
		return len(observation.Drains) == 1 && observation.Drains[0].Counts == (routerproto.CountsV1{})
	})
}

func TestCompensationRetiresLiveReactivatedRuntimeWithoutReportingUnknownDrain(t *testing.T) {
	r := newTestRouter(t, defaultTransport)
	if err := r.ApplyDesired(context.Background(), testDesired(1, testTarget(1))); err != nil {
		t.Fatal(err)
	}
	oldA := r.active.Load()
	_, streamLease := oldA.startRequest(context.Background())
	streamLease.classify(requestStream)

	commit := testDesired(2, testTarget(2))
	commit.Drains = []routerproto.DrainV1{{ID: "a", Target: testTarget(1)}}
	if err := r.ApplyDesired(context.Background(), commit); err != nil {
		t.Fatal(err)
	}
	compensate := testDesired(3, testTarget(1))
	compensate.Drains = []routerproto.DrainV1{{ID: "b", Target: testTarget(2)}}
	if err := r.ApplyDesired(context.Background(), compensate); err != nil {
		t.Fatal(err)
	}

	observation := r.Observation()
	if len(observation.Drains) != 1 || observation.Drains[0].ID != "b" {
		t.Fatalf("compensation observation retained removed A drain: %+v", observation.Drains)
	}
	r.retiredMu.Lock()
	_, retained := r.retired[oldA]
	r.retiredMu.Unlock()
	if !retained {
		t.Fatal("live pre-compensation A runtime was not retained")
	}
	streamLease.finish()
	waitFor(t, time.Second, func() bool {
		r.retiredMu.Lock()
		defer r.retiredMu.Unlock()
		_, exists := r.retired[oldA]
		return !exists
	})
}

func TestSuccessfulTerminalObservationDropsDrainLocally(t *testing.T) {
	r := newTestRouter(t, defaultTransport)
	if err := r.ApplyDesired(context.Background(), testDesired(1, testTarget(1))); err != nil {
		t.Fatal(err)
	}
	commit := testDesired(2, testTarget(2))
	commit.Drains = []routerproto.DrainV1{{ID: "a", Target: testTarget(1)}}
	if err := r.ApplyDesired(context.Background(), commit); err != nil {
		t.Fatal(err)
	}
	observation := r.Observation()
	if len(observation.Drains) != 1 || observation.Drains[0].Counts != (routerproto.CountsV1{}) {
		t.Fatalf("terminal observation = %+v", observation.Drains)
	}
	r.acknowledgeObservation(observation)
	if drains := r.Observation().Drains; len(drains) != 0 {
		t.Fatalf("acknowledged terminal drain retained: %+v", drains)
	}
}

func TestRouterRejectsTargetChangeWithoutDrain(t *testing.T) {
	r := newTestRouter(t, func(routerproto.TargetV1) http.RoundTripper { return staticRoundTripper("ok") })
	if err := r.ApplyDesired(context.Background(), testDesired(1, testTarget(1))); err != nil {
		t.Fatal(err)
	}
	if err := r.ApplyDesired(context.Background(), testDesired(2, testTarget(2))); !errors.Is(err, ErrMissingDrain) {
		t.Fatalf("ApplyDesired error = %v, want ErrMissingDrain", err)
	}
	if observation := r.Observation(); observation.AppliedRevision != 1 || observation.Active != testTarget(1) {
		t.Fatalf("missing-drain apply changed active state: %+v", observation)
	}
}

func TestRouterServesImmutableStaticTarget(t *testing.T) {
	staticRoot := t.TempDir()
	target := routerproto.TargetV1{
		Kind:             routerproto.TargetStatic,
		ProjectID:        7,
		ProjectName:      "my-app",
		DeploymentID:     109,
		DeploymentNumber: 9,
		StaticKey:        routerproto.CanonicalStaticKey(7, 109),
	}
	directory := filepath.Join(staticRoot, filepath.FromSlash(target.StaticKey))
	if err := os.MkdirAll(directory, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "asset.txt"), []byte("immutable"), 0o644); err != nil {
		t.Fatal(err)
	}
	r := newTestRouter(t, defaultTransport)
	r.config.StaticRoot = staticRoot
	if err := r.ApplyDesired(context.Background(), testDesired(9, target)); err != nil {
		t.Fatal(err)
	}

	request := authorizedRequest(http.MethodGet, "http://public/asset.txt", nil)
	request.Header.Set("Range", "bytes=0-3")
	response := httptest.NewRecorder()
	r.ServeHTTP(response, request)
	if response.Code != http.StatusPartialContent || response.Body.String() != "immu" {
		t.Fatalf("range response = %d %q", response.Code, response.Body.String())
	}
	if response.Header().Get(routerproto.DeploymentHeader) != "9" || response.Header().Get(routerproto.RouteRevisionHeader) != "9" {
		t.Fatalf("static headers = %v", response.Header())
	}
}

func TestRouterRevisionAndReadiness(t *testing.T) {
	r := newTestRouter(t, defaultTransport)
	health := r.HealthHandler()
	ready := httptest.NewRecorder()
	health.ServeHTTP(ready, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if ready.Code != http.StatusServiceUnavailable {
		t.Fatalf("initial readiness = %d", ready.Code)
	}
	if err := r.ApplyDesired(context.Background(), testDesired(2, routerproto.TargetV1{Kind: routerproto.TargetNone})); err != nil {
		t.Fatal(err)
	}
	ready = httptest.NewRecorder()
	health.ServeHTTP(ready, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if ready.Code != http.StatusOK {
		t.Fatalf("readiness after authoritative none = %d", ready.Code)
	}
	if err := r.ApplyDesired(context.Background(), testDesired(1, routerproto.TargetV1{Kind: routerproto.TargetNone})); !errors.Is(err, ErrStaleRevision) {
		t.Fatalf("stale ApplyDesired error = %v", err)
	}
	conflict := testDesired(2, testTarget(2))
	if err := r.ApplyDesired(context.Background(), conflict); !errors.Is(err, ErrRevisionConflict) {
		t.Fatalf("conflicting ApplyDesired error = %v", err)
	}
	observation := r.Observation()
	if observation.AppliedRevision != 2 || observation.Active.Kind != routerproto.TargetNone || observation.BootID == "" {
		t.Fatalf("observation = %+v", observation)
	}
}

func TestRouterRequiresLoopbackHealthAddressAndShutsDown(t *testing.T) {
	_, err := New(Config{
		ProjectID:  7,
		StatePath:  filepath.Join(t.TempDir(), "state.json"),
		DataTokens: []string{testDataToken},
		HealthAddr: "0.0.0.0:8081",
	})
	if err == nil {
		t.Fatal("New accepted a non-loopback health listener")
	}
	r, err := New(Config{
		ProjectID:       7,
		StatePath:       filepath.Join(t.TempDir(), "state.json"),
		DataTokens:      []string{testDataToken},
		PublicAddr:      "127.0.0.1:0",
		HealthAddr:      "127.0.0.1:0",
		ShutdownTimeout: time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- r.Run(ctx) }()
	time.Sleep(10 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run shutdown: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Run did not shut down after context cancellation")
	}
}

type closeCountingTransport struct {
	*http.Transport
	closeCalls atomic.Int64
}

type controlledRemoveStore struct {
	StateStore
	attempts     atomic.Int64
	retryStarted chan struct{}
	allowRemove  chan struct{}
}

func (s *controlledRemoveStore) Remove() error {
	switch s.attempts.Add(1) {
	case 1:
		return errors.New("injected remove failure")
	case 2:
		close(s.retryStarted)
		<-s.allowRemove
	}
	return s.StateStore.Remove()
}

func (t *closeCountingTransport) CloseIdleConnections() {
	t.closeCalls.Add(1)
	t.Transport.CloseIdleConnections()
}

func waitFor(t *testing.T, timeout time.Duration, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("condition was not met before timeout")
}

func ptrRouterTarget(target routerproto.TargetV1) *routerproto.TargetV1 { return &target }
