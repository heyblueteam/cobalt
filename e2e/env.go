package e2e

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/heyblueteam/cobalt/internal/cliconfig"
	"github.com/heyblueteam/cobalt/internal/client"
)

// Env captures the resolved configuration for one test run. Tests
// receive this from RequireEnv; missing required vars produce a
// t.Skip rather than a failure so `go test ./...` is cheap.
type Env struct {
	Host        string
	APIKey      string
	FixtureRepo string
	DomainBase  string
	OriginAddr  string
	CommitA     string
	CommitB     string
	Keep        bool
	// InsecureTLS, when true, makes the e2e HTTP probe accept any
	// server cert. Set via COBALT_E2E_INSECURE_TLS=1 to run against
	// a daemon initialized with `cobalt init --insecure-tls` (dev /
	// throwaway VM with Caddy's self-signed `tls internal` chain).
	InsecureTLS bool
	// CACertPEM is a PEM-encoded CA cert the harness's API client
	// should trust in addition to the system pool. Sourced from
	// COBALT_E2E_CA_CERT_FILE — typically the same root.crt the
	// CLI's `~/.cobalt/config.json` stores for a `--insecure-tls`
	// daemon. Distinct from InsecureTLS: pinning preserves real
	// chain verification, whereas InsecureTLS only relaxes the
	// probe client (curl-equivalent).
	CACertPEM string
}

const (
	envHost        = "COBALT_E2E_HOST"
	envAPIKey      = "COBALT_E2E_API_KEY"
	envFixture     = "COBALT_E2E_FIXTURE_REPO"
	envDomainBase  = "COBALT_E2E_DOMAIN_BASE"
	envOriginAddr  = "COBALT_E2E_ORIGIN_ADDR"
	envCommitA     = "COBALT_E2E_FIXTURE_COMMIT_A"
	envCommitB     = "COBALT_E2E_FIXTURE_COMMIT_B"
	envKeep        = "COBALT_E2E_KEEP"
	envInsecureTLS = "COBALT_E2E_INSECURE_TLS"
	envCACertFile  = "COBALT_E2E_CA_CERT_FILE"
	defaultFixture = "heyblueteam/cobalt-fixture-app"
)

// RequireEnv loads the e2e config from environment variables. If
// COBALT_E2E_HOST is unset, the test is skipped — this is the
// Terraform `TF_ACC` idiom: contributors who haven't configured a
// target see a SKIP, not a failure. COBALT_E2E_API_KEY is also
// required (cannot deploy without auth); its absence is a hard
// failure rather than a skip because a partially-configured run
// suggests the operator forgot to source their env file.
func RequireEnv(t *testing.T) Env {
	t.Helper()
	host := os.Getenv(envHost)
	if host == "" {
		t.Skipf("set %s to run e2e tests (see e2e/README.md)", envHost)
	}
	key := os.Getenv(envAPIKey)
	if key == "" {
		t.Fatalf("%s is set but %s is not — both are required", envHost, envAPIKey)
	}
	fixture := os.Getenv(envFixture)
	if fixture == "" {
		fixture = defaultFixture
	}
	originAddr := ""
	if raw := os.Getenv(envOriginAddr); raw != "" {
		var err error
		originAddr, err = normalizeOriginAddr(raw)
		if err != nil {
			t.Fatalf("%s=%q: %v", envOriginAddr, raw, err)
		}
	}
	caPEM := ""
	if p := os.Getenv(envCACertFile); p != "" {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("%s=%q: %v", envCACertFile, p, err)
		}
		caPEM = string(b)
	}
	e := Env{
		Host:        host,
		APIKey:      key,
		FixtureRepo: fixture,
		DomainBase:  os.Getenv(envDomainBase),
		OriginAddr:  originAddr,
		CommitA:     os.Getenv(envCommitA),
		CommitB:     os.Getenv(envCommitB),
		Keep:        os.Getenv(envKeep) != "",
		InsecureTLS: os.Getenv(envInsecureTLS) != "",
		CACertPEM:   caPEM,
	}
	configureProbeTLS(e)
	return e
}

// configureProbeTLS swaps the shared HTTP probe client's transport at
// most once per process so it trusts what the harness was told to
// trust. Two modes; pinning wins when both are set:
//
//   - CACertPEM → real chain verification against a pinned CA pool
//     (system roots + the cert in CACertPEM). Same model the CLI uses
//     for `cobalt init --insecure-tls` daemons. Preferred.
//   - InsecureTLS → InsecureSkipVerify. Skipped when CACertPEM is set
//     since pinning is strictly better.
var probeTLSOnce sync.Once

func configureProbeTLS(e Env) {
	if e.CACertPEM == "" && !e.InsecureTLS {
		return
	}
	probeTLSOnce.Do(func() {
		tr := http.DefaultTransport.(*http.Transport).Clone()
		if e.CACertPEM != "" {
			pool, err := x509.SystemCertPool()
			if err != nil || pool == nil {
				pool = x509.NewCertPool()
			}
			if pool.AppendCertsFromPEM([]byte(e.CACertPEM)) {
				tr.TLSClientConfig = &tls.Config{RootCAs: pool}
			}
		} else {
			tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
		}
		httpClient.Transport = tr
	})
}

// requireDomainBase skips the test when COBALT_E2E_DOMAIN_BASE is
// unset. Used by scenarios that exercise public HTTPS — without a
// domain pointed at the daemon they can't assert serve-side
// behavior.
func (e Env) requireDomainBase(t *testing.T) string {
	t.Helper()
	if e.DomainBase == "" {
		t.Skipf("set %s to run scenarios that exercise public HTTPS", envDomainBase)
	}
	return e.DomainBase
}

// requireStableRouter skips the installed-host scenario unless all of its
// explicit, immutable inputs are present. Fixture commits must be full SHAs so
// the A/B contract cannot move between runs.
func (e Env) requireStableRouter(t *testing.T) {
	t.Helper()
	missing := e.missingStableRouterEnv()
	if len(missing) > 0 {
		t.Skipf("stable-router e2e not configured; set %s (see e2e/README.md)", strings.Join(missing, ", "))
	}
	if !isFullCommitSHA(e.CommitA) {
		t.Fatalf("%s must be a full 40-character lowercase commit SHA", envCommitA)
	}
	if !isFullCommitSHA(e.CommitB) {
		t.Fatalf("%s must be a full 40-character lowercase commit SHA", envCommitB)
	}
	if e.CommitA == e.CommitB {
		t.Fatalf("%s and %s must identify different fixture revisions", envCommitA, envCommitB)
	}
}

func (e Env) missingStableRouterEnv() []string {
	missing := make([]string, 0, 4)
	for _, item := range []struct {
		name  string
		value string
	}{
		{name: envDomainBase, value: e.DomainBase},
		{name: envOriginAddr, value: e.OriginAddr},
		{name: envCommitA, value: e.CommitA},
		{name: envCommitB, value: e.CommitB},
	} {
		if item.value == "" {
			missing = append(missing, item.name)
		}
	}
	return missing
}

func normalizeOriginAddr(raw string) (string, error) {
	value := strings.TrimSpace(raw)
	if value == "" {
		return "", fmt.Errorf("address is empty")
	}
	if strings.Contains(value, "://") {
		return "", fmt.Errorf("use host or host:port, not a URL")
	}

	bareIP := value
	if strings.HasPrefix(value, "[") && strings.HasSuffix(value, "]") {
		bareIP = strings.TrimSuffix(strings.TrimPrefix(value, "["), "]")
	}
	if ip := net.ParseIP(bareIP); ip != nil {
		return net.JoinHostPort(ip.String(), "443"), nil
	}

	host, port, err := net.SplitHostPort(value)
	if err != nil {
		if strings.Contains(value, ":") {
			return "", fmt.Errorf("invalid host:port: %w", err)
		}
		host, port = value, "443"
	}
	if host == "" || strings.ContainsAny(host, "/?# \t\r\n") {
		return "", fmt.Errorf("invalid host %q", host)
	}
	portNumber, err := strconv.Atoi(port)
	if err != nil || portNumber < 1 || portNumber > 65535 {
		return "", fmt.Errorf("invalid port %q", port)
	}
	return net.JoinHostPort(host, strconv.Itoa(portNumber)), nil
}

func isFullCommitSHA(value string) bool {
	if len(value) != 40 {
		return false
	}
	for _, char := range value {
		if (char < '0' || char > '9') && (char < 'a' || char > 'f') {
			return false
		}
	}
	return true
}

// Client returns a cobalt API client wired to the e2e target.
func (e Env) Client() *client.Client {
	return client.New(cliconfig.Server{
		Host:      e.Host,
		APIKey:    e.APIKey,
		CACertPEM: e.CACertPEM,
	})
}
