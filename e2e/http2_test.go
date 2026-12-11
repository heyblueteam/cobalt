package e2e

import (
	"context"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestPinnedHTTP2ClientPinsOriginSNIHostAndConnection(t *testing.T) {
	type requestIdentity struct {
		protocol string
		host     string
		sni      string
	}
	seen := make(chan requestIdentity, 3)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen <- requestIdentity{protocol: r.Proto, host: r.Host, sni: r.TLS.ServerName}
		fmt.Fprint(w, "fixture\n")
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()

	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	env := Env{OriginAddr: server.Listener.Addr().String(), CACertPEM: string(certPEM)}
	pinned, err := NewPinnedHTTP2Client(env, "example.com")
	if err != nil {
		t.Fatalf("NewPinnedHTTP2Client: %v", err)
	}
	defer pinned.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	first, err := pinned.Get(ctx, "/identity")
	cancel()
	if err != nil {
		t.Fatalf("first GET: %v", err)
	}
	assertHTTP2UnitResponse(t, first, false, server.Listener.Addr().String())
	if got := <-seen; got.protocol != "HTTP/2.0" || got.host != "example.com" || got.sni != "example.com" {
		t.Fatalf("server observed protocol=%q Host=%q SNI=%q", got.protocol, got.host, got.sni)
	}

	ctx, cancel = context.WithTimeout(context.Background(), 5*time.Second)
	second, err := pinned.Get(ctx, "/identity")
	cancel()
	if err != nil {
		t.Fatalf("second GET: %v", err)
	}
	assertHTTP2UnitResponse(t, second, true, server.Listener.Addr().String())
	if got := <-seen; got.protocol != "HTTP/2.0" || got.host != "example.com" || got.sni != "example.com" {
		t.Fatalf("server observed protocol=%q Host=%q SNI=%q", got.protocol, got.host, got.sni)
	}
	if got := pinned.DialAttempts(); got != 1 {
		t.Fatalf("dial attempts = %d, want 1 across reused requests", got)
	}

	pinned.Close()
	ctx, cancel = context.WithTimeout(context.Background(), 5*time.Second)
	_, err = pinned.Get(ctx, "/identity")
	cancel()
	if !errors.Is(err, errDirectOriginReconnect) {
		t.Fatalf("GET after closing pinned connection error = %v, want %v", err, errDirectOriginReconnect)
	}
	if got := pinned.DialAttempts(); got < 2 {
		t.Fatalf("dial attempts after refused reconnect = %d, want at least 2", got)
	}
}

func TestPinnedHTTP2ClientRejectsInvalidCA(t *testing.T) {
	_, err := NewPinnedHTTP2Client(Env{
		OriginAddr: "192.0.2.10:443",
		CACertPEM:  "not a certificate",
	}, "fixture.example.test")
	if err == nil || !strings.Contains(err.Error(), "no valid PEM") {
		t.Fatalf("invalid CA error = %v", err)
	}
}

func assertHTTP2UnitResponse(t *testing.T, response *DirectOriginResponse, reused bool, remote string) {
	t.Helper()
	if response.StatusCode != http.StatusOK || response.Body != "fixture\n" {
		t.Fatalf("response = status %d body %q", response.StatusCode, response.Body)
	}
	if response.Evidence.Protocol != "HTTP/2.0" || response.Evidence.DialAttempts != 1 {
		t.Fatalf("protocol/dial evidence = %+v", response.Evidence)
	}
	if response.Evidence.RemoteAddress != remote || response.Evidence.LocalAddress == "" {
		t.Fatalf("tuple evidence = local %q remote %q, want remote %q",
			response.Evidence.LocalAddress, response.Evidence.RemoteAddress, remote)
	}
	if response.Evidence.Reused != reused {
		t.Fatalf("reused = %t, want %t", response.Evidence.Reused, reused)
	}
}
