package e2e

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"sync/atomic"
	"time"
)

var errDirectOriginReconnect = errors.New("direct-origin reconnect disabled")

// HTTP2Evidence records the externally observable connection properties for
// one direct-origin request. It makes failures distinguish a route miss from
// DNS, protocol, or connection-reuse mistakes.
type HTTP2Evidence struct {
	Protocol      string
	DialAddress   string
	DialAttempts  int64
	LocalAddress  string
	RemoteAddress string
	SNI           string
	Host          string
	Reused        bool
}

// DirectOriginResponse is the bounded response returned by PinnedHTTP2Client.
type DirectOriginResponse struct {
	StatusCode int
	Header     http.Header
	Body       string
	Evidence   HTTP2Evidence
}

// PinnedHTTP2Client sends HTTPS requests with the fixture domain as both SNI
// and Host while dialing only the configured origin tuple. Its transport
// refuses every TCP dial after the first, so a request that appears to survive
// a cutover cannot silently reconnect.
type PinnedHTTP2Client struct {
	domain     string
	originAddr string
	dialer     net.Dialer
	dials      atomic.Int64
	transport  *http.Transport
	http       *http.Client
}

// NewPinnedHTTP2Client constructs a one-connection client for an installed
// host. COBALT_E2E_CA_CERT_FILE and COBALT_E2E_INSECURE_TLS are honored in the
// same order as the regular E2E probes: a supplied CA wins over insecure mode.
func NewPinnedHTTP2Client(env Env, domain string) (*PinnedHTTP2Client, error) {
	originAddr, err := normalizeOriginAddr(env.OriginAddr)
	if err != nil {
		return nil, fmt.Errorf("direct origin: %w", err)
	}
	if domain == "" {
		return nil, errors.New("direct origin: domain is empty")
	}
	tlsConfig, err := directOriginTLSConfig(env, domain)
	if err != nil {
		return nil, err
	}

	c := &PinnedHTTP2Client{
		domain:     domain,
		originAddr: originAddr,
		dialer: net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
		},
	}
	c.transport = &http.Transport{
		Proxy:                 nil,
		DialContext:           c.dialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          1,
		MaxIdleConnsPerHost:   1,
		MaxConnsPerHost:       1,
		IdleConnTimeout:       30 * time.Minute,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 15 * time.Second,
		TLSClientConfig:       tlsConfig,
	}
	c.http = &http.Client{
		Timeout:   20 * time.Second,
		Transport: c.transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	return c, nil
}

func (c *PinnedHTTP2Client) dialContext(ctx context.Context, network, _ string) (net.Conn, error) {
	attempt := c.dials.Add(1)
	if attempt != 1 {
		return nil, fmt.Errorf("%w (attempt %d to %s)", errDirectOriginReconnect, attempt, c.originAddr)
	}
	conn, err := c.dialer.DialContext(ctx, network, c.originAddr)
	if err != nil {
		return nil, fmt.Errorf("dial pinned origin %s: %w", c.originAddr, err)
	}
	return conn, nil
}

// Get issues one bounded GET and requires negotiated HTTP/2. The request URL
// and explicit Host both carry the fixture domain; DialContext ignores DNS and
// connects to the configured origin address.
func (c *PinnedHTTP2Client) Get(ctx context.Context, path string) (*DirectOriginResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+c.domain+path, nil)
	if err != nil {
		return nil, fmt.Errorf("create direct-origin request: %w", err)
	}
	req.Host = c.domain

	var connInfo httptrace.GotConnInfo
	var gotConn bool
	req = req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) {
			connInfo = info
			gotConn = true
		},
	}))
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("direct-origin GET %s: %w", path, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("read direct-origin GET %s: %w", path, err)
	}
	if !gotConn {
		return nil, fmt.Errorf("direct-origin GET %s: connection trace missing", path)
	}
	evidence := HTTP2Evidence{
		Protocol:      resp.Proto,
		DialAddress:   c.originAddr,
		DialAttempts:  c.DialAttempts(),
		LocalAddress:  connInfo.Conn.LocalAddr().String(),
		RemoteAddress: connInfo.Conn.RemoteAddr().String(),
		SNI:           c.domain,
		Host:          req.Host,
		Reused:        connInfo.Reused,
	}
	result := &DirectOriginResponse{
		StatusCode: resp.StatusCode,
		Header:     resp.Header.Clone(),
		Body:       string(body),
		Evidence:   evidence,
	}
	if resp.ProtoMajor != 2 {
		return result, fmt.Errorf("direct-origin GET %s negotiated %s, want HTTP/2", path, resp.Proto)
	}
	return result, nil
}

func (c *PinnedHTTP2Client) DialAttempts() int64 { return c.dials.Load() }

func (c *PinnedHTTP2Client) Close() { c.transport.CloseIdleConnections() }

func directOriginTLSConfig(env Env, domain string) (*tls.Config, error) {
	config := &tls.Config{
		MinVersion: tls.VersionTLS12,
		ServerName: domain,
		NextProtos: []string{"h2"},
	}
	if env.CACertPEM != "" {
		pool, err := x509.SystemCertPool()
		if err != nil || pool == nil {
			pool = x509.NewCertPool()
		}
		if !pool.AppendCertsFromPEM([]byte(env.CACertPEM)) {
			return nil, errors.New("direct origin: CA file contains no valid PEM certificates")
		}
		config.RootCAs = pool
	} else if env.InsecureTLS {
		config.InsecureSkipVerify = true
	}
	return config, nil
}
