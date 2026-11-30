package deploy

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"time"

	"github.com/heyblueteam/cobalt/internal/server/caddy"
	"github.com/heyblueteam/cobalt/internal/server/cobaltfile"
	"github.com/heyblueteam/cobalt/internal/server/store"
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
	// Status is the HTTP status code observed (0 if no HTTP response was
	// parsed). A gateway error (502/503/504) means the router is dialing a
	// dead upstream — itself a divergence signal.
	Status int
}

// dataPlaneProbeTimeout bounds a single scheme's probe (plaintext or TLS).
const dataPlaneProbeTimeout = 5 * time.Second

// caddyHTTPAddress and caddyHTTPSAddress are Caddy's service addresses on the
// cobalt stack network. Dialing them directly keeps the probe off the public
// DNS/Cloudflare path while the request URL supplies the project domain for
// the HTTP Host (and TLS SNI). Variables so tests can point them at a local
// server.
var (
	caddyHTTPAddress  = "caddy:80"
	caddyHTTPSAddress = "caddy:443"
)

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
// It first issues a plaintext request on :80 with the project's domain as
// Host. If :80 is closed, or answers only with Caddy's own HTTPS redirect (the
// standalone case, recognised as a 3xx carrying no deployment header), it
// falls back to an HTTPS probe on :443. Both requests come from the daemon's
// own HTTP client, which keeps the connection open until the response arrives.
//
// Returns an error only when neither scheme yields an HTTP response (Caddy
// unreachable). Any HTTP answer — even a 502 — is a successful probe.
func probeDataPlane(ctx context.Context, _ ReadinessProber, domain string) (dataPlaneResult, error) {
	return probeDataPlaneAt(ctx, domain, caddyHTTPAddress, caddyHTTPSAddress)
}

func probeDataPlaneAt(ctx context.Context, domain, httpAddress, httpsAddress string) (dataPlaneResult, error) {
	if !isProbableHostname(domain) {
		return dataPlaneResult{}, fmt.Errorf("data-plane probe: refusing to probe implausible host %q", domain)
	}

	// 1) plaintext :80 — the tunnel topology.
	if res, ok := probePlaintext(ctx, domain, httpAddress); ok {
		return res, nil
	}
	// 2) https :443 — the standalone topology.
	if res, ok := probeHTTPS(ctx, domain, httpsAddress); ok {
		return res, nil
	}
	return dataPlaneResult{}, fmt.Errorf(
		"data-plane probe: caddy did not answer on :80 or :443 for host %q", domain)
}

// probePlaintext probes Caddy's :80 listener directly from the daemon. Returns
// ok=false when :80 is closed/unanswered, or when the only answer is Caddy's
// own HTTPS redirect (no deployment header) — both of which mean "ask :443
// instead".
//
// The request must stay open until Caddy answers. A client that half-closes
// after writing the request (as `printf ... | nc` does) makes Caddy cancel the
// proxied request, so a project route answers an empty 200 without the
// deployment header and the cutover can never be confirmed.
func probePlaintext(ctx context.Context, domain, address string) (dataPlaneResult, bool) {
	res, ok := probeHTTP(ctx, "http", domain, address, nil)
	if !ok {
		return dataPlaneResult{}, false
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
	return probeHTTP(ctx, "https", domain, address, &tls.Config{
		ServerName:         domain,
		InsecureSkipVerify: true, //nolint:gosec // Same trust model as the former wget --no-check-certificate probe.
	})
}

// probeHTTP sends one GET for domain to address over scheme, without
// following redirects, and reports the status and deployment header.
func probeHTTP(ctx context.Context, scheme, domain, address string, tlsConfig *tls.Config) (dataPlaneResult, bool) {
	probeCtx, cancel := context.WithTimeout(ctx, dataPlaneProbeTimeout)
	defer cancel()

	dialer := &net.Dialer{}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, network, address)
		},
		TLSClientConfig:   tlsConfig,
		DisableKeepAlives: true,
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{
		Transport: transport,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, scheme+"://"+domain+"/", nil)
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
		Served: resp.Header.Get(caddy.DeploymentHeader),
		Status: resp.StatusCode,
	}, true
}

func isRedirect(status int) bool { return status >= 300 && status < 400 }

func isGatewayError(status int) bool {
	return status == 502 || status == 503 || status == 504
}

// primaryDomainLister is the store subset waitDataPlaneServing needs.
type primaryDomainLister interface {
	ListPrimaryDomainsForProject(ctx context.Context, projectID int64) ([]string, error)
}

// Tunable so tests can shrink the wait; production leaves the defaults.
var (
	dataPlaneVerifyTimeout = 30 * time.Second
	dataPlaneVerifyPoll    = 2 * time.Second
)

// waitDataPlaneServing blocks until Caddy's running router actually serves the
// just-cut-over deployment on the data plane — confirming the cutover landed
// in the *compiled* router, not merely the admin config tree (which can lag
// under reload pressure; that lag, against a since-deleted upstream, is the
// post-cutover 502 incident this guards).
//
// Returns nil (nothing to probe) for non-container web types, internally
// exposed services, and projects with no primary domains.
//
// Timeout policy is deliberately asymmetric:
//   - Saw the router serving a DIFFERENT deployment, or a gateway error
//     (502/503/504 — dialing a dead upstream)? That's real divergence:
//     return an error so the caller reverts. This is the incident signature.
//   - Only ever got probe-infra failures (Caddy unreachable / no header)?
//     Log loudly but return nil — a broken probe must not fail every deploy,
//     and the convergence reconciler still catches real post-deploy drift.
func waitDataPlaneServing(
	ctx context.Context,
	p ReadinessProber,
	st primaryDomainLister,
	project store.Project,
	dep store.Deployment,
	cf *cobaltfile.Cobaltfile,
	log *slog.Logger,
	out io.Writer,
) error {
	web, ok := cf.Services["web"]
	if !ok || web.ExposedInternally || web.Type != cobaltfile.TypeContainer {
		return nil
	}
	domains, err := st.ListPrimaryDomainsForProject(ctx, project.ID)
	if err != nil {
		log.Warn("data-plane verify: list domains failed; skipping",
			"project_id", project.ID, "error", err)
		return nil
	}
	if len(domains) == 0 {
		return nil
	}
	want := strconv.Itoa(dep.Number)

	fmt.Fprintf(out, "🔎 confirming the live router serves deployment #%d\n", dep.Number)

	deadline := time.Now().Add(dataPlaneVerifyTimeout)
	var sawDivergence bool
	var lastDetail string
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		for _, domain := range domains {
			res, err := probeDataPlane(ctx, p, domain)
			switch {
			case err != nil:
				if !sawDivergence {
					lastDetail = fmt.Sprintf("%s: %s", domain, err)
				}
			case res.Served == want:
				fmt.Fprintf(out, "✅ live router serves deployment #%d\n", dep.Number)
				return nil
			case isGatewayError(res.Status):
				sawDivergence = true
				lastDetail = fmt.Sprintf("%s: router returned %d (dialing a dead upstream)", domain, res.Status)
			case res.Served != "" && res.Served != want:
				sawDivergence = true
				lastDetail = fmt.Sprintf("%s: router still serves deployment %s, want %s", domain, res.Served, want)
			default:
				if !sawDivergence {
					lastDetail = fmt.Sprintf("%s: no deployment header yet (status %d)", domain, res.Status)
				}
			}
		}
		if time.Now().After(deadline) {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(dataPlaneVerifyPoll):
		}
	}

	if sawDivergence {
		return fmt.Errorf(
			"live router never converged to deployment #%d within %s: %s",
			dep.Number, dataPlaneVerifyTimeout, lastDetail)
	}
	log.Warn("data-plane verify: no positive confirmation, proceeding (probe inconclusive)",
		"project_id", project.ID, "deployment", dep.Number, "detail", lastDetail)
	fmt.Fprintf(out, "⚠️  could not confirm live router (probe inconclusive); proceeding — reconciler will self-heal if needed\n")
	return nil
}

// isProbableHostname reports whether s is a plausible DNS hostname — letters,
// digits, dot, hyphen only. The domain becomes the probe's URL host, so
// anything outside this charset is refused rather than escaped.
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
// because the probe mechanics (HTTP requests to Caddy's :80 and :443) belong
// to deploy; the reconciler depends on it through a structural interface, so
// worker never imports deploy.
type CaddyDataPlaneProber struct {
	Prober ReadinessProber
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
