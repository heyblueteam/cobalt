package router

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/heyblueteam/cobalt/internal/routerproto"
)

const testDataToken = "test-data-token"

func testTarget(number int) routerproto.TargetV1 {
	return routerproto.TargetV1{
		Kind:             routerproto.TargetHTTP,
		ProjectID:        7,
		ProjectName:      "my-app",
		DeploymentID:     int64(100 + number),
		DeploymentNumber: number,
		Host:             routerproto.CanonicalGenerationHost("my-app", number),
		Port:             3000,
	}
}

func testDesired(revision uint64, target routerproto.TargetV1) routerproto.DesiredStateV1 {
	return routerproto.DesiredStateV1{
		Version:   routerproto.APIVersion,
		ProjectID: 7,
		Revision:  revision,
		Active:    target,
	}
}

func newTestRouter(t *testing.T, factory TransportFactory) *Router {
	t.Helper()
	r, err := New(Config{
		ProjectID:            7,
		StatePath:            filepath.Join(t.TempDir(), "state.json"),
		DataTokens:           []string{testDataToken},
		TransportFactory:     factory,
		OrdinaryDrainTimeout: 50 * time.Millisecond,
		StreamDrainTimeout:   200 * time.Millisecond,
		Log:                  slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(r.Close)
	return r
}

func dialTransport(t *testing.T, rawURL string) *http.Transport {
	t.Helper()
	parsed, err := url.Parse(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	return &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", parsed.Host)
		},
	}
}

func authorizedRequest(method, target string, body io.Reader) *http.Request {
	request := httptest.NewRequest(method, target, body)
	request.Header.Set(routerproto.DataPlaneAuthHeader, testDataToken)
	return request
}

func TestProxyPreservesRequestAndOwnsResponseHeaders(t *testing.T) {
	type receivedRequest struct {
		method     string
		host       string
		requestURI string
		body       string
		forwarded  http.Header
		dataToken  string
		trailer    string
		cobaltTail string
	}
	received := make(chan receivedRequest, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		body, _ := io.ReadAll(request.Body)
		received <- receivedRequest{
			method:     request.Method,
			host:       request.Host,
			requestURI: request.URL.RequestURI(),
			body:       string(body),
			forwarded:  request.Header.Clone(),
			dataToken:  request.Header.Get(routerproto.DataPlaneAuthHeader),
			trailer:    request.Trailer.Get("X-Request-Checksum"),
			cobaltTail: request.Trailer.Get("X-Cobalt-Trailer"),
		}
		w.Header().Set(routerproto.DeploymentHeader, "spoofed")
		w.Header().Set(routerproto.RouteRevisionHeader, "spoofed")
		w.Header().Set("X-Cobalt-Private", "spoofed")
		w.Header().Add("Trailer", "X-Response-Checksum, X-Cobalt-Deployment")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte("upstream-body"))
		w.Header().Set("X-Response-Checksum", "response-done")
		w.Header().Set("X-Cobalt-Deployment", "trailer-spoof")
	}))
	defer upstream.Close()

	r := newTestRouter(t, func(routerproto.TargetV1) http.RoundTripper { return dialTransport(t, upstream.URL) })
	if err := r.ApplyDesired(context.Background(), testDesired(11, testTarget(4))); err != nil {
		t.Fatalf("ApplyDesired: %v", err)
	}

	request := authorizedRequest(http.MethodPost, "https://public.example/a/b?x=1&x=2", strings.NewReader("request-body"))
	request.Host = "public.example"
	request.Header.Set("Forwarded", "for=192.0.2.1;proto=https")
	request.Header["X-Forwarded-For"] = []string{"192.0.2.1", "198.51.100.2"}
	request.Header.Set("X-Forwarded-Host", "public.example")
	request.Header.Set("X-Forwarded-Proto", "https")
	request.Header.Set("X-Forwarded-Untrusted", "spoofed")
	request.Header.Set("X-Cobalt-Deployment", "spoofed")
	request.Header.Set("X-Cobalt-Private", "spoofed")
	request.Header["x-cobalt-lowercase"] = []string{"spoofed"}
	request.Trailer = http.Header{
		"X-Request-Checksum": []string{"request-done"},
		"X-Cobalt-Trailer":   []string{"spoofed"},
	}
	request.ContentLength = -1
	response := httptest.NewRecorder()
	r.ServeHTTP(response, request)

	got := <-received
	if got.method != http.MethodPost || got.host != "public.example" || got.requestURI != "/a/b?x=1&x=2" || got.body != "request-body" {
		t.Fatalf("request changed: %+v", got)
	}
	if got.dataToken != "" {
		t.Fatalf("private data token reached upstream: %q", got.dataToken)
	}
	if got.forwarded.Get("Forwarded") != "" || got.forwarded.Get("X-Forwarded-Host") != "public.example" ||
		got.forwarded.Get("X-Forwarded-Proto") != "https" || got.forwarded.Get("X-Forwarded-Untrusted") != "" {
		t.Fatalf("forwarded headers changed: %v", got.forwarded)
	}
	if values := got.forwarded.Values("X-Forwarded-For"); len(values) != 2 || values[0] != "192.0.2.1" || values[1] != "198.51.100.2" {
		t.Fatalf("X-Forwarded-For = %v", values)
	}
	if got.trailer != "request-done" {
		t.Fatalf("request trailer = %q", got.trailer)
	}
	for name := range got.forwarded {
		if strings.HasPrefix(strings.ToLower(name), "x-cobalt-") {
			t.Fatalf("private request header survived: %s", name)
		}
	}
	if got.cobaltTail != "" {
		t.Fatalf("private request trailer survived: %q", got.cobaltTail)
	}

	result := response.Result()
	defer result.Body.Close()
	body, _ := io.ReadAll(result.Body)
	if result.StatusCode != http.StatusCreated || string(body) != "upstream-body" {
		t.Fatalf("response = %d %q", result.StatusCode, body)
	}
	if got := result.Header.Get(routerproto.DeploymentHeader); got != "4" {
		t.Fatalf("deployment header = %q", got)
	}
	if got := result.Header.Get(routerproto.RouteRevisionHeader); got != "11" {
		t.Fatalf("revision header = %q", got)
	}
	if got := result.Header.Get("X-Cobalt-Private"); got != "" {
		t.Fatalf("private application header survived: %q", got)
	}
	if got := result.Trailer.Get("X-Response-Checksum"); got != "response-done" {
		t.Fatalf("response trailer = %q", got)
	}
	if got := result.Trailer.Get(routerproto.DeploymentHeader); got != "" {
		t.Fatalf("reserved response trailer survived: %q", got)
	}
}

func TestProxyDoesNotRetryAndStampsGeneratedError(t *testing.T) {
	var attempts atomic.Int64
	r := newTestRouter(t, func(routerproto.TargetV1) http.RoundTripper {
		return roundTripFunc(func(*http.Request) (*http.Response, error) {
			attempts.Add(1)
			return nil, errors.New("dial failed")
		})
	})
	if err := r.ApplyDesired(context.Background(), testDesired(8, testTarget(8))); err != nil {
		t.Fatal(err)
	}

	response := httptest.NewRecorder()
	r.ServeHTTP(response, authorizedRequest(http.MethodPost, "http://public.example/write", strings.NewReader("non-idempotent")))
	if attempts.Load() != 1 {
		t.Fatalf("upstream attempts = %d, want 1", attempts.Load())
	}
	if response.Code != http.StatusBadGateway || response.Header().Get(routerproto.DeploymentHeader) != "8" || response.Header().Get(routerproto.RouteRevisionHeader) != "8" {
		t.Fatalf("generated error = %d headers=%v", response.Code, response.Header())
	}
}

func TestProxyPropagatesCancellation(t *testing.T) {
	started := make(chan struct{})
	canceled := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, request *http.Request) {
		close(started)
		<-request.Context().Done()
		close(canceled)
	}))
	defer upstream.Close()
	r := newTestRouter(t, func(routerproto.TargetV1) http.RoundTripper { return dialTransport(t, upstream.URL) })
	if err := r.ApplyDesired(context.Background(), testDesired(1, testTarget(1))); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	request := authorizedRequest(http.MethodGet, "http://public.example/hold", nil).WithContext(ctx)
	done := make(chan struct{})
	go func() {
		r.ServeHTTP(httptest.NewRecorder(), request)
		close(done)
	}()
	<-started
	cancel()
	select {
	case <-canceled:
	case <-time.After(time.Second):
		t.Fatal("upstream context was not canceled")
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("proxy did not return after cancellation")
	}
}

func TestProxyBoundsUpstreamResponseHeaderWait(t *testing.T) {
	started := make(chan struct{})
	canceled := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, request *http.Request) {
		close(started)
		<-request.Context().Done()
		close(canceled)
	}))
	defer upstream.Close()
	base := dialTransport(t, upstream.URL)
	const headerTimeout = 20 * time.Millisecond
	transport := defaultTransportWithResponseHeaderTimeout(testTarget(1), headerTimeout).(*http.Transport)
	transport.DialContext = base.DialContext
	if transport.ResponseHeaderTimeout != headerTimeout {
		t.Fatalf("response header timeout = %s", transport.ResponseHeaderTimeout)
	}

	r := newTestRouter(t, func(routerproto.TargetV1) http.RoundTripper { return transport })
	if err := r.ApplyDesired(context.Background(), testDesired(1, testTarget(1))); err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	requestDone := make(chan struct{})
	startedAt := time.Now()
	go func() {
		r.ServeHTTP(response, authorizedRequest(http.MethodGet, "http://public.example/slow-headers", nil))
		close(requestDone)
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("upstream request did not start")
	}
	select {
	case <-requestDone:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("proxy did not bound response-header wait")
	}
	if response.Code != http.StatusBadGateway || time.Since(startedAt) > 500*time.Millisecond {
		t.Fatalf("response-header timeout result = %d after %s", response.Code, time.Since(startedAt))
	}
	select {
	case <-canceled:
	case <-time.After(time.Second):
		t.Fatal("response-header timeout did not cancel upstream request")
	}
}

func TestProxyWebSocket(t *testing.T) {
	privateHeader := make(chan string, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		privateHeader <- request.Header.Get(routerproto.DataPlaneAuthHeader)
		connection, err := websocket.Accept(w, request, nil)
		if err != nil {
			return
		}
		defer connection.CloseNow()
		messageType, message, err := connection.Read(request.Context())
		if err == nil {
			_ = connection.Write(request.Context(), messageType, message)
		}
	}))
	defer upstream.Close()

	r := newTestRouter(t, func(routerproto.TargetV1) http.RoundTripper { return dialTransport(t, upstream.URL) })
	if err := r.ApplyDesired(context.Background(), testDesired(5, testTarget(5))); err != nil {
		t.Fatal(err)
	}
	public := httptest.NewServer(r)
	defer public.Close()
	wsURL := "ws" + strings.TrimPrefix(public.URL, "http") + "/socket?room=blue"
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	connection, response, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{routerproto.DataPlaneAuthHeader: []string{testDataToken}},
	})
	if err != nil {
		t.Fatalf("websocket dial: %v", err)
	}
	defer connection.CloseNow()
	if response.Header.Get(routerproto.DeploymentHeader) != "5" || response.Header.Get(routerproto.RouteRevisionHeader) != "5" {
		t.Fatalf("websocket response headers = %v", response.Header)
	}
	waitFor(t, time.Second, func() bool { return r.Observation().ActiveCounts.WebSockets == 1 })
	if err := connection.Write(ctx, websocket.MessageText, []byte("hello")); err != nil {
		t.Fatal(err)
	}
	_, message, err := connection.Read(ctx)
	if err != nil || !bytes.Equal(message, []byte("hello")) {
		t.Fatalf("websocket echo = %q, %v", message, err)
	}
	if got := <-privateHeader; got != "" {
		t.Fatalf("private data token reached websocket upstream: %q", got)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) { return f(request) }
