package router

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"fmt"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/heyblueteam/cobalt/internal/routerproto"
)

type TransportFactory func(routerproto.TargetV1) http.RoundTripper

type runtimeTarget struct {
	identity  routerproto.TargetV1
	revision  atomic.Uint64
	handler   http.Handler
	transport http.RoundTripper

	ordinary   atomic.Int64
	streams    atomic.Int64
	webSockets atomic.Int64
	draining   atomic.Bool
	forced     atomic.Bool
	closed     atomic.Bool

	leasesMu sync.Mutex
	leases   map[*requestLease]struct{}

	timerMu       sync.Mutex
	ordinaryTimer *time.Timer
	hardTimer     *time.Timer

	onChange     func()
	upstreamErr  *atomic.Uint64
	forcedDrains *atomic.Uint64
}

type leaseContextKey struct{}

func newRuntimeTarget(
	target routerproto.TargetV1,
	revision uint64,
	staticRoot string,
	transportFactory TransportFactory,
	onChange func(),
	upstreamErrors, forcedDrains *atomic.Uint64,
) (*runtimeTarget, error) {
	if err := routerproto.ValidateTarget(target); err != nil {
		return nil, err
	}
	if target.Kind == routerproto.TargetNone {
		return nil, nil
	}
	runtime := &runtimeTarget{
		identity:     target,
		leases:       make(map[*requestLease]struct{}),
		onChange:     onChange,
		upstreamErr:  upstreamErrors,
		forcedDrains: forcedDrains,
	}
	runtime.revision.Store(revision)

	if target.Kind == routerproto.TargetStatic {
		root := filepath.Join(staticRoot, filepath.FromSlash(target.StaticKey))
		runtime.handler = http.FileServer(http.Dir(root))
		return runtime, nil
	}

	transport := transportFactory(target)
	if transport == nil {
		return nil, fmt.Errorf("transport factory returned nil for %s", target.Host)
	}
	runtime.transport = transport
	upstream := &url.URL{Scheme: "http", Host: net.JoinHostPort(target.Host, fmt.Sprintf("%d", target.Port))}
	proxy := &httputil.ReverseProxy{
		Transport:     transport,
		FlushInterval: -1,
		ErrorLog:      log.New(io.Discard, "", 0),
		Rewrite: func(proxyRequest *httputil.ProxyRequest) {
			proxyRequest.SetURL(upstream)
			proxyRequest.Out.Host = proxyRequest.In.Host
			proxyRequest.Out.Trailer = proxyRequest.In.Trailer
			preserveForwardedHeaders(proxyRequest.Out.Header, proxyRequest.In.Header)
			stripCobaltHeaders(proxyRequest.Out.Header)
			stripCobaltHeaders(proxyRequest.Out.Trailer)
		},
		ModifyResponse: func(response *http.Response) error {
			requestRevision := runtime.revision.Load()
			stripCobaltHeaders(response.Trailer)
			if response.StatusCode != http.StatusSwitchingProtocols {
				response.Body = &trailerScrubbingBody{ReadCloser: response.Body, trailer: response.Trailer}
			}
			if lease, ok := response.Request.Context().Value(leaseContextKey{}).(*requestLease); ok {
				requestRevision = lease.revision
				lease.classify(responseKind(response))
			}
			stampHeaders(response.Header, target, requestRevision)
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, request *http.Request, _ error) {
			upstreamErrors.Add(1)
			requestRevision := runtime.revision.Load()
			if lease, ok := request.Context().Value(leaseContextKey{}).(*requestLease); ok {
				requestRevision = lease.revision
			}
			stampHeaders(w.Header(), target, requestRevision)
			http.Error(w, "upstream unavailable", http.StatusBadGateway)
		},
	}
	runtime.handler = proxy
	return runtime, nil
}

func (t *runtimeTarget) serveHTTP(w http.ResponseWriter, request *http.Request, ctx context.Context, lease *requestLease) {
	defer lease.finish()
	request = request.Clone(context.WithValue(ctx, leaseContextKey{}, lease))
	stripCobaltHeaders(request.Header)
	stripCobaltHeaders(request.Trailer)

	if t.identity.Kind == routerproto.TargetStatic {
		writer := &stampingResponseWriter{ResponseWriter: w, target: t.identity, revision: lease.revision, lease: lease}
		t.handler.ServeHTTP(writer, request)
		return
	}
	t.handler.ServeHTTP(w, request)
}

func (t *runtimeTarget) closeIdleConnections() {
	if closer, ok := t.transport.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
}

func preserveForwardedHeaders(destination, source http.Header) {
	for name := range destination {
		lowerName := strings.ToLower(name)
		if lowerName == "forwarded" || strings.HasPrefix(lowerName, "x-forwarded-") {
			delete(destination, name)
		}
	}
	for name, values := range source {
		switch strings.ToLower(name) {
		case "x-forwarded-for", "x-forwarded-host", "x-forwarded-proto":
		default:
			continue
		}
		for _, value := range values {
			destination.Add(name, value)
		}
	}
}

func responseKind(response *http.Response) requestKind {
	if response.StatusCode == http.StatusSwitchingProtocols {
		return requestWebSocket
	}
	mediaType, _, _ := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if strings.EqualFold(mediaType, "text/event-stream") {
		return requestStream
	}
	if response.ContentLength < 0 && response.Request.Method != http.MethodHead &&
		response.StatusCode != http.StatusNoContent && response.StatusCode != http.StatusNotModified {
		return requestStream
	}
	return requestOrdinary
}

func stampHeaders(header http.Header, target routerproto.TargetV1, revision uint64) {
	stripCobaltHeaders(header)
	deployment := "none"
	if target.Kind != routerproto.TargetNone {
		deployment = fmt.Sprintf("%d", target.DeploymentNumber)
	}
	header.Set(routerproto.DeploymentHeader, deployment)
	header.Set(routerproto.RouteRevisionHeader, fmt.Sprintf("%d", revision))
}

func stripCobaltHeaders(header http.Header) {
	for name := range header {
		if strings.HasPrefix(strings.ToLower(name), "x-cobalt-") {
			delete(header, name)
		}
	}
}

type trailerScrubbingBody struct {
	io.ReadCloser
	trailer http.Header
}

func (b *trailerScrubbingBody) Read(buffer []byte) (int, error) {
	n, err := b.ReadCloser.Read(buffer)
	if err != nil {
		stripCobaltHeaders(b.trailer)
	}
	return n, err
}

type stampingResponseWriter struct {
	http.ResponseWriter
	target      routerproto.TargetV1
	revision    uint64
	lease       *requestLease
	wroteHeader bool
}

func (w *stampingResponseWriter) WriteHeader(status int) {
	if w.wroteHeader {
		return
	}
	w.wroteHeader = true
	mediaType, _, _ := mime.ParseMediaType(w.Header().Get("Content-Type"))
	if strings.EqualFold(mediaType, "text/event-stream") {
		w.lease.classify(requestStream)
	}
	stampHeaders(w.Header(), w.target, w.revision)
	w.ResponseWriter.WriteHeader(status)
}

func (w *stampingResponseWriter) Write(body []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(body)
}

func (w *stampingResponseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

type tokenSet struct {
	hashes [][sha256.Size]byte
}

func newTokenSet(tokens []string) (*tokenSet, error) {
	if len(tokens) == 0 || len(tokens) > 8 {
		return nil, fmt.Errorf("router requires 1..8 data tokens")
	}
	set := &tokenSet{hashes: make([][sha256.Size]byte, 0, len(tokens))}
	seen := make(map[[sha256.Size]byte]struct{}, len(tokens))
	for _, token := range tokens {
		if token == "" || len(token) > 4096 || strings.TrimSpace(token) != token || strings.ContainsAny(token, "\r\n\x00") {
			return nil, fmt.Errorf("invalid data token")
		}
		hash := sha256.Sum256([]byte(token))
		if _, exists := seen[hash]; exists {
			return nil, fmt.Errorf("duplicate data token")
		}
		seen[hash] = struct{}{}
		set.hashes = append(set.hashes, hash)
	}
	return set, nil
}

func (s *tokenSet) accepts(token string) bool {
	got := sha256.Sum256([]byte(token))
	accepted := 0
	for _, want := range s.hashes {
		accepted |= subtle.ConstantTimeCompare(got[:], want[:])
	}
	return accepted == 1 && token != ""
}
