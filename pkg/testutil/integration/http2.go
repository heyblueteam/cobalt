//go:build integration

package integration

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
)

type ConnectionTuple struct {
	Network string `json:"network"`
	Local   string `json:"local"`
	Remote  string `json:"remote"`
}

type HTTP2Snapshot struct {
	DialCount       int               `json:"dialCount"`
	MaxConnsPerHost int               `json:"maxConnsPerHost"`
	Connections     []ConnectionTuple `json:"connections"`
	Protocols       []string          `json:"protocols"`
}

type HTTPStream struct {
	Status int
	Header http.Header
	Proto  string
	Body   io.ReadCloser
}

// PinnedCaddyHTTP2Client dials the suite's published Caddy TLS listener while
// preserving the project domain for URL authority, Host, and SNI. The one-host
// transport is deliberately limited to one connection so any reconnect is
// visible as a second DialContext call rather than hidden by a connection pool.
type PinnedCaddyHTTP2Client struct {
	suite     *Suite
	domain    string
	transport *http.Transport
	client    *http.Client

	mu          sync.Mutex
	dialCount   int
	connections []ConnectionTuple
	protocols   []string
}

func NewPinnedCaddyHTTP2Client(suite *Suite, domain string) *PinnedCaddyHTTP2Client {
	pinned := &PinnedCaddyHTTP2Client{suite: suite, domain: domain}
	target := fmt.Sprintf("127.0.0.1:%d", suite.CaddyHTTPSPort)
	dialer := &net.Dialer{}
	pinned.transport = &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			pinned.mu.Lock()
			pinned.dialCount++
			dialNumber := pinned.dialCount
			pinned.mu.Unlock()

			conn, err := dialer.DialContext(ctx, network, target)
			if err != nil {
				suite.RecordTimeline("http2 dial=%d target=%s error=%v", dialNumber, target, err)
				return nil, err
			}
			tuple := ConnectionTuple{
				Network: conn.LocalAddr().Network(),
				Local:   conn.LocalAddr().String(),
				Remote:  conn.RemoteAddr().String(),
			}
			pinned.mu.Lock()
			pinned.connections = append(pinned.connections, tuple)
			pinned.mu.Unlock()
			suite.RecordTimeline("http2 dial=%d network=%s local=%s remote=%s", dialNumber, tuple.Network, tuple.Local, tuple.Remote)
			return conn, nil
		},
		TLSClientConfig: &tls.Config{
			ServerName:         domain,
			InsecureSkipVerify: true, //nolint:gosec // The integration Caddyfile intentionally uses its local CA.
		},
		ForceAttemptHTTP2:   true,
		MaxConnsPerHost:     1,
		MaxIdleConns:        1,
		MaxIdleConnsPerHost: 1,
		DisableKeepAlives:   false,
		DisableCompression:  true,
	}
	pinned.client = &http.Client{
		Transport: pinned.transport,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	return pinned
}

func (c *PinnedCaddyHTTP2Client) Get(ctx context.Context, path string) (HTTPResult, error) {
	return c.Request(ctx, http.MethodGet, path, nil)
}

func (c *PinnedCaddyHTTP2Client) Request(ctx context.Context, method, path string, header http.Header) (HTTPResult, error) {
	stream, err := c.open(ctx, method, path, header)
	if err != nil {
		return HTTPResult{}, err
	}
	defer stream.Body.Close()
	body, err := io.ReadAll(stream.Body)
	if err != nil {
		c.suite.RecordTimeline("http2 host=%s path=%s read_error=%v", c.domain, path, err)
		return HTTPResult{}, err
	}
	c.mu.Lock()
	dials := c.dialCount
	c.mu.Unlock()
	c.suite.RecordTimeline(
		"http2 complete host=%s path=%s proto=%s status=%d deployment=%s revision=%s dials=%d",
		c.domain, path, stream.Proto, stream.Status,
		stream.Header.Get("X-Cobalt-Deployment"), stream.Header.Get("X-Cobalt-Route-Revision"), dials,
	)
	return HTTPResult{Status: stream.Status, Header: stream.Header, Body: body, Proto: stream.Proto}, nil
}

// Open returns as soon as response headers are available. It deliberately
// leaves the response body and request context owned by the caller so a test
// can hold an HTTP/2 stream open across a route revision.
func (c *PinnedCaddyHTTP2Client) Open(ctx context.Context, path string) (HTTPStream, error) {
	return c.open(ctx, http.MethodGet, path, nil)
}

func (c *PinnedCaddyHTTP2Client) open(ctx context.Context, method, path string, header http.Header) (HTTPStream, error) {
	req, err := http.NewRequestWithContext(ctx, method, "https://"+c.domain+path, nil)
	if err != nil {
		return HTTPStream{}, err
	}
	req.Host = c.domain
	if header != nil {
		req.Header = header.Clone()
	}
	resp, err := c.client.Do(req)
	if err != nil {
		c.suite.RecordTimeline("http2 host=%s path=%s error=%v", c.domain, path, err)
		return HTTPStream{}, err
	}
	c.mu.Lock()
	c.protocols = append(c.protocols, resp.Proto)
	dials := c.dialCount
	c.mu.Unlock()
	c.suite.RecordTimeline(
		"http2 open host=%s path=%s proto=%s status=%d deployment=%s revision=%s dials=%d",
		c.domain, path, resp.Proto, resp.StatusCode,
		resp.Header.Get("X-Cobalt-Deployment"), resp.Header.Get("X-Cobalt-Route-Revision"), dials,
	)
	return HTTPStream{
		Status: resp.StatusCode,
		Header: resp.Header.Clone(),
		Proto:  resp.Proto,
		Body:   resp.Body,
	}, nil
}

func (c *PinnedCaddyHTTP2Client) Snapshot() HTTP2Snapshot {
	c.mu.Lock()
	defer c.mu.Unlock()
	return HTTP2Snapshot{
		DialCount:       c.dialCount,
		MaxConnsPerHost: c.transport.MaxConnsPerHost,
		Connections:     append([]ConnectionTuple(nil), c.connections...),
		Protocols:       append([]string(nil), c.protocols...),
	}
}

func (c *PinnedCaddyHTTP2Client) Close() {
	c.transport.CloseIdleConnections()
}
