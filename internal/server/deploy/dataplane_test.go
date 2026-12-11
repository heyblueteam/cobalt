package deploy

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/heyblueteam/cobalt/internal/routerproto"
)

func TestParseHTTPHead(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		raw        string
		wantParsed bool
		wantStatus int
		wantServed string
		wantRev    int64
	}{
		{
			name:       "nc plaintext 200 with header",
			raw:        "HTTP/1.1 200 OK\r\nServer: Caddy\r\nX-Cobalt-Deployment: 114\r\nX-Cobalt-Route-Revision: 23\r\nContent-Length: 0\r\n\r\n",
			wantParsed: true, wantStatus: 200, wantServed: "114", wantRev: 23,
		},
		{
			name:       "gateway 502 carries no header (dead upstream)",
			raw:        "HTTP/1.1 502 Bad Gateway\r\nServer: Caddy\r\n\r\n",
			wantParsed: true, wantStatus: 502, wantServed: "",
		},
		{
			name:       "indented response lines",
			raw:        "Connecting to localhost:443\n  HTTP/1.1 200 OK\n  Server: Caddy\n  X-Cobalt-Deployment: 207\n\n",
			wantParsed: true, wantStatus: 200, wantServed: "207",
		},
		{
			name:       "header name is case-insensitive",
			raw:        "HTTP/1.1 200 OK\r\nx-cobalt-deployment: 9\r\nx-cobalt-route-revision: 7\r\n\r\n",
			wantParsed: true, wantStatus: 200, wantServed: "9", wantRev: 7,
		},
		{
			name:       "invalid revision is unknown",
			raw:        "HTTP/1.1 200 OK\r\nX-Cobalt-Deployment: 9\r\nX-Cobalt-Route-Revision: invalid\r\n\r\n",
			wantParsed: true, wantStatus: 200, wantServed: "9",
		},
		{
			name:       "standalone redirect: 3xx, no header",
			raw:        "HTTP/1.1 308 Permanent Redirect\r\nLocation: https://app.example.com/\r\n\r\n",
			wantParsed: true, wantStatus: 308, wantServed: "",
		},
		{
			name:       "header after blank line is ignored (body, not head)",
			raw:        "HTTP/1.1 200 OK\r\n\r\nX-Cobalt-Deployment: 5\r\n",
			wantParsed: true, wantStatus: 200, wantServed: "",
		},
		{
			name:       "no HTTP response (connection refused)",
			raw:        "nc: bad address 'localhost'\n",
			wantParsed: false,
		},
		{
			name:       "empty",
			raw:        "",
			wantParsed: false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			res, parsed := parseHTTPHead(tc.raw)
			if parsed != tc.wantParsed {
				t.Fatalf("parsed: got %v, want %v", parsed, tc.wantParsed)
			}
			if !parsed {
				return
			}
			if res.Status != tc.wantStatus {
				t.Errorf("status: got %d, want %d", res.Status, tc.wantStatus)
			}
			if res.Served != tc.wantServed {
				t.Errorf("served: got %q, want %q", res.Served, tc.wantServed)
			}
			if res.RouteRevision != tc.wantRev {
				t.Errorf("revision: got %d, want %d", res.RouteRevision, tc.wantRev)
			}
		})
	}
}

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

// fakeDataPlaneProber stands in for *docker.Client and answers the :80
// plaintext path with a canned HTTP response.
type fakeDataPlaneProber struct {
	plaintextResp string // written to stdout for the nc path; "" + err => :80 closed
	plaintextErr  error
}

func (f *fakeDataPlaneProber) FindContainerByLabel(context.Context, string) (string, error) {
	return "cobalt-caddy", nil
}

func (f *fakeDataPlaneProber) Exec(_ context.Context, _ string, cmd []string, stdout, _ io.Writer) error {
	if len(cmd) > 0 && cmd[0] == "sh" { // plaintext :80 path
		if f.plaintextResp != "" {
			_, _ = io.WriteString(stdout, f.plaintextResp)
		}
		return f.plaintextErr
	}
	return errors.New("unexpected exec command")
}

func resp(status, served string) string {
	head := "HTTP/1.1 " + status + "\r\nServer: Caddy\r\n"
	if served != "" {
		head += "X-Cobalt-Deployment: " + served + "\r\n"
	}
	return head + "\r\n"
}

func TestPublicDataPlaneProber(t *testing.T) {
	t.Parallel()
	prober := PublicDataPlaneProber{Prober: &fakeDataPlaneProber{plaintextResp: "HTTP/1.1 204 No Content\r\n" +
		"X-Cobalt-Deployment: 42\r\n" +
		"X-Cobalt-Route-Revision: 17\r\n\r\n"}}
	result, err := prober.Probe(context.Background(), "api.example.com")
	if err != nil {
		t.Fatalf("Probe: %v", err)
	}
	if result.Deployment != "42" || result.RouteRevision != 17 || result.StatusCode != 204 {
		t.Fatalf("Probe = %+v", result)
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
		w.Header().Set(routerproto.RouteRevisionHeader, "19")
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	address := strings.TrimPrefix(server.URL, "https://")
	prober := &fakeDataPlaneProber{
		plaintextResp: resp("308 Permanent Redirect", ""),
	}
	result, err := probeDataPlaneAt(context.Background(), prober, "api.blue.app", address)
	if err != nil {
		t.Fatalf("probeDataPlaneAt: %v", err)
	}
	if result.Status != http.StatusNoContent || result.Served != "403" || result.RouteRevision != 19 {
		t.Fatalf("result = %+v, want status 204 served 403 revision 19", result)
	}
	got := <-observed
	if got.host != "api.blue.app" {
		t.Errorf("Host = %q, want api.blue.app", got.host)
	}
	if got.sni != "api.blue.app" {
		t.Errorf("SNI = %q, want api.blue.app", got.sni)
	}
}
