package deploy

import (
	"bytes"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/heyblueteam/cobalt/internal/routerproto"
	"github.com/heyblueteam/cobalt/internal/server/caddy"
	"github.com/heyblueteam/cobalt/internal/server/routing"
)

// dataPlaneResult is what a single probe through Caddy's own listener
// observed about the *running* (compiled) router — as opposed to the admin
// config tree, which can lag the router under reload pressure and so lies.
type dataPlaneResult struct {
	// Served is the X-Cobalt-Deployment header the running router stamped,
	// i.e. the deployment number it actually routes this host to. "" means
	// the response carried no such header — an old/pre-header handler or a
	// non-project response (e.g. Caddy's own redirect). Callers treat "" as
	// "unknown", never as drift.
	Served string
	// RouteRevision is the X-Cobalt-Route-Revision stamped by the stable
	// router. Zero means the response omitted it or carried an invalid value.
	RouteRevision int64
	// Status is the HTTP status code observed (0 if no HTTP response was
	// parsed). A gateway error (502/503/504) means the router is dialing a
	// dead upstream — itself a divergence signal.
	Status int
}

// dataPlaneProbeTimeout bounds a single scheme's probe (plaintext or TLS).
const dataPlaneProbeTimeout = 5 * time.Second

// caddyHTTPSAddress is Caddy's service address on the cobalt stack network.
// Dialing it directly keeps the probe off the public DNS/Cloudflare path while
// the request URL supplies the project domain for both HTTP Host and TLS SNI.
const caddyHTTPSAddress = "caddy:443"

// probeDataPlane issues a real HTTP request through Caddy's own listener, with
// Host set to the project's domain, and reports the X-Cobalt-Deployment header
// the running router emits plus the HTTP status. This is the only ground truth
// for "which deployment does the compiled router actually serve" — every
// admin-API read reflects the config tree, which can diverge from the running
// router.
//
// It auto-detects cobalt's two topologies so the daemon needn't know its own
// mode:
//   - Behind a TLS-terminating tunnel (Cloudflare Tunnel et al.), Caddy
//     listens on :80 plaintext.
//   - Standalone, Caddy listens on :443 and terminates TLS itself (and may
//     run an :80→:443 redirect vhost).
//
// It first issues a hand-built plaintext request on :80 (single, exact Host
// header so the project's host matcher matches — busybox tooling can't be
// trusted to set Host cleanly otherwise). If :80 is closed, or answers only
// with Caddy's own HTTPS redirect (the standalone case, recognised as a 3xx
// carrying no deployment header), it falls back to an HTTPS probe on :443.
//
// Returns an error only when neither scheme yields an HTTP response (Caddy
// unreachable). Any HTTP answer — even a 502 — is a successful probe.
func probeDataPlane(ctx context.Context, p ReadinessProber, domain string) (dataPlaneResult, error) {
	return probeDataPlaneAt(ctx, p, domain, caddyHTTPSAddress)
}

func probeDataPlaneAt(ctx context.Context, p ReadinessProber, domain, httpsAddress string) (dataPlaneResult, error) {
	if !isProbableHostname(domain) {
		return dataPlaneResult{}, fmt.Errorf("data-plane probe: refusing to probe implausible host %q", domain)
	}
	container := resolveCaddyContainer(ctx, p)

	// 1) plaintext :80 — the tunnel topology, and the one we can build a
	//    clean single-Host request for.
	if res, ok := probePlaintext(ctx, p, container, domain); ok {
		return res, nil
	}
	// 2) https :443 — the standalone topology.
	if res, ok := probeHTTPS(ctx, domain, httpsAddress); ok {
		return res, nil
	}
	return dataPlaneResult{}, fmt.Errorf(
		"data-plane probe: caddy did not answer on :80 or :443 for host %q", domain)
}

// probePlaintext sends a raw HTTP/1.1 request to Caddy's :80 listener via nc
// (the same busybox tool probeTCP relies on), giving us exact control over the
// Host header. Returns ok=false when :80 is closed/unanswered, or when the
// only answer is Caddy's own HTTPS redirect (no deployment header) — both of
// which mean "ask :443 instead".
func probePlaintext(ctx context.Context, p ReadinessProber, container, domain string) (dataPlaneResult, bool) {
	probeCtx, cancel := context.WithTimeout(ctx, dataPlaneProbeTimeout)
	defer cancel()
	// printf with the domain as an *argument* (not in the format string), so a
	// hostname can't smuggle format directives; isProbableHostname already
	// bounds it to a safe charset for the surrounding single-quotes.
	script := fmt.Sprintf(
		`printf 'GET / HTTP/1.1\r\nHost: %%s\r\nConnection: close\r\n\r\n' '%s' | nc -w 3 localhost 80`,
		domain,
	)
	var stdout bytes.Buffer
	// nc exits non-zero on connection refused; decide on parsed output rather
	// than its exit code.
	_ = p.Exec(probeCtx, container, []string{"sh", "-c", script}, &stdout, io.Discard)

	res, parsed := parseHTTPHead(stdout.String())
	if !parsed {
		return dataPlaneResult{}, false // :80 closed / nc failed → try TLS
	}
	if res.Served == "" && isRedirect(res.Status) {
		// Standalone's :80→:443 redirect vhost: a 3xx with no project header.
		// Project-level redirects come *through* the reverse_proxy and carry
		// the header, so they won't be misclassified here.
		return dataPlaneResult{}, false
	}
	return res, true
}

// probeHTTPS probes Caddy's :443 listener directly from the daemon. The
// transport dials Caddy's private service address while retaining the project
// domain as the request host and TLS SNI. Using https://localhost here would
// make Caddy reject the handshake before it could return an HTTP response.
func probeHTTPS(ctx context.Context, domain, address string) (dataPlaneResult, bool) {
	probeCtx, cancel := context.WithTimeout(ctx, dataPlaneProbeTimeout)
	defer cancel()

	dialer := &net.Dialer{}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, network, address)
		},
		TLSClientConfig: &tls.Config{
			ServerName:         domain,
			InsecureSkipVerify: true, //nolint:gosec // Same trust model as the former wget --no-check-certificate probe.
		},
		DisableKeepAlives: true,
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{
		Transport: transport,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, "https://"+domain+"/", nil)
	if err != nil {
		return dataPlaneResult{}, false
	}
	req.Host = domain
	req.Close = true
	resp, err := client.Do(req)
	if err != nil {
		return dataPlaneResult{}, false
	}
	defer resp.Body.Close()
	return dataPlaneResult{
		Served:        resp.Header.Get(caddy.DeploymentHeader),
		RouteRevision: parseRouteRevision(resp.Header.Get(routerproto.RouteRevisionHeader)),
		Status:        resp.StatusCode,
	}, true
}

// parseHTTPHead scans a raw plaintext response for the first HTTP status line
// and the X-Cobalt-Deployment header, stopping at the first blank line (end of
// headers). parsed is false when no HTTP status line is present.
func parseHTTPHead(raw string) (res dataPlaneResult, parsed bool) {
	for _, rawLine := range strings.Split(raw, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			if parsed {
				break // end of header block
			}
			continue
		}
		if !parsed && strings.HasPrefix(line, "HTTP/") {
			res.Status = parseStatusCode(line)
			parsed = true
			continue
		}
		if parsed {
			if name, val, ok := splitHeader(line); ok {
				switch {
				case strings.EqualFold(name, caddy.DeploymentHeader):
					res.Served = val
				case strings.EqualFold(name, routerproto.RouteRevisionHeader):
					res.RouteRevision = parseRouteRevision(val)
				}
			}
		}
	}
	return res, parsed
}

// parseStatusCode pulls the numeric code out of a status line like
// "HTTP/1.1 502 Bad Gateway". Returns 0 if it can't.
func parseStatusCode(statusLine string) int {
	fields := strings.Fields(statusLine)
	if len(fields) < 2 {
		return 0
	}
	n, _ := strconv.Atoi(fields[1])
	return n
}

// splitHeader splits "Name: value" into its parts.
func splitHeader(line string) (name, value string, ok bool) {
	i := strings.IndexByte(line, ':')
	if i < 0 {
		return "", "", false
	}
	return strings.TrimSpace(line[:i]), strings.TrimSpace(line[i+1:]), true
}

func parseRouteRevision(value string) int64 {
	revision, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
	if err != nil || revision < 0 {
		return 0
	}
	return revision
}

func isRedirect(status int) bool { return status >= 300 && status < 400 }

// isProbableHostname reports whether s is a plausible DNS hostname — letters,
// digits, dot, hyphen only. Used to keep the probe's shell command injection-
// free; anything outside this charset is refused rather than escaped.
func isProbableHostname(s string) bool {
	if s == "" || len(s) > 253 {
		return false
	}
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z',
			r >= 'A' && r <= 'Z',
			r >= '0' && r <= '9',
			r == '.' || r == '-':
		default:
			return false
		}
	}
	return true
}

// CaddyDataPlaneProber adapts a ReadinessProber into the deployment-identity
// probe the Caddy reconciler consumes (worker.DataPlaneProber). It lives here
// because the probe mechanics (exec-through-caddy) belong to deploy; the
// reconciler depends on it through a structural interface, so worker never
// imports deploy.
type CaddyDataPlaneProber struct {
	Prober ReadinessProber
}

// PublicDataPlaneProber adapts the shared probe mechanics to routing.Prober.
// The manager requires both deployment identity and its durable route revision.
type PublicDataPlaneProber struct {
	Prober ReadinessProber
}

var _ routing.Prober = PublicDataPlaneProber{}

func (p PublicDataPlaneProber) Probe(ctx context.Context, domain string) (routing.ProbeResult, error) {
	res, err := probeDataPlane(ctx, p.Prober, domain)
	if err != nil {
		return routing.ProbeResult{}, err
	}
	return routing.ProbeResult{
		Deployment:    res.Served,
		RouteRevision: res.RouteRevision,
		StatusCode:    res.Status,
	}, nil
}

// ServedDeployment reports the deployment number the running router serves for
// domain (via X-Cobalt-Deployment), plus the HTTP status. served == "" means
// no header (pre-header handler or non-project response). A non-nil error
// means the probe could not run; callers treat that as "unknown", not drift.
func (c CaddyDataPlaneProber) ServedDeployment(ctx context.Context, domain string) (served string, status int, err error) {
	res, err := probeDataPlane(ctx, c.Prober, domain)
	if err != nil {
		return "", 0, err
	}
	return res.Served, res.Status, nil
}
