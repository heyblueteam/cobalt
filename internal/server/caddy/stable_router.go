package caddy

import (
	"context"
	"crypto/subtle"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	dockerclient "github.com/heyblueteam/cobalt/internal/server/docker"
)

// RouterAuthHeader is injected by Caddy on the private hop to a stable
// project router. The router strips it before forwarding to application code.
const RouterAuthHeader = "X-Cobalt-Router-Auth"

// StableRouterUpstream is the permanent project-ID-keyed Docker DNS name.
func StableRouterUpstream(projectID int64) string {
	return dockerclient.RouterServiceName(projectID)
}

// StableRouterDialAddress is the complete address Caddy permanently dials.
func StableRouterDialAddress(projectID int64) string {
	return StableRouterUpstream(projectID) + ":" + strconv.Itoa(dockerclient.RouterPublicPort)
}

// StableRouterHandlerInfo contains only non-sensitive verification results.
// In particular, the configured data token is never returned to callers.
type StableRouterHandlerInfo struct {
	Upstream          string
	RouterAuthSet     bool
	RouterAuthMatches bool
	DropsForwarded    bool
	DropsRouterAuth   bool
	StampsDeployment  bool
}

// StableRouterHandlerVerifyError reports handler drift without embedding the
// expected or configured credential.
type StableRouterHandlerVerifyError struct {
	ProjectID         int64
	WantUpstream      string
	GotUpstream       string
	Found             bool
	RouterAuthSet     bool
	RouterAuthMatches bool
	DropsForwarded    bool
	DropsRouterAuth   bool
	StampsDeployment  bool
	Attempts          int
}

func (e *StableRouterHandlerVerifyError) Error() string {
	return fmt.Sprintf(
		"caddy: stable router verify drifted after %d attempts: project=%d found=%t want upstream=%q got=%q auth_set=%t auth_matches=%t drops_forwarded=%t drops_router_auth=%t stamps_deployment=%t",
		e.Attempts, e.ProjectID, e.Found, e.WantUpstream, e.GotUpstream,
		e.RouterAuthSet, e.RouterAuthMatches, e.DropsForwarded,
		e.DropsRouterAuth, e.StampsDeployment,
	)
}

// InstallStableRouterHandler replaces a direct/placeholder handler with the
// permanent router upstream and verifies the live @id entry. Unlike
// ServeService, this handler injects the data-plane credential and never
// stamps X-Cobalt-Deployment; the selected router target owns that header.
func (c *Client) InstallStableRouterHandler(ctx context.Context, projectID int64, dataToken string) error {
	if dataToken == "" {
		return fmt.Errorf("caddy: stable router data token must not be empty")
	}
	err := c.do(
		ctx,
		http.MethodPatch,
		"/id/"+ProjectHandlerID(projectID),
		stableRouterHandlerBody(projectID, dataToken),
		nil,
	)
	if err != nil {
		return redactErrorSecrets(err, dataToken)
	}
	return c.VerifyStableRouterHandler(ctx, projectID, dataToken)
}

// EnsureStableRouterHandler performs no Caddy mutation when the live handler
// already has the stable upstream, exact private credential, and no legacy
// deployment header. This makes it safe for a periodic reconciler to call.
func (c *Client) EnsureStableRouterHandler(ctx context.Context, projectID int64, dataToken string) error {
	if dataToken == "" {
		return fmt.Errorf("caddy: stable router data token must not be empty")
	}
	info, exists, err := c.InspectStableRouterHandler(ctx, projectID, dataToken)
	if err != nil {
		return redactErrorSecrets(err, dataToken)
	}
	if exists && stableRouterHandlerMatches(info, projectID) {
		return nil
	}
	return c.InstallStableRouterHandler(ctx, projectID, dataToken)
}

// InspectStableRouterHandler reads and checks a project handler without
// exposing its configured token. Missing handlers return exists=false.
func (c *Client) InspectStableRouterHandler(ctx context.Context, projectID int64, dataToken string) (info StableRouterHandlerInfo, exists bool, err error) {
	var handler struct {
		Handler string `json:"handler"`
		Headers struct {
			Request struct {
				Set    map[string][]string `json:"set"`
				Delete []string            `json:"delete"`
			} `json:"request"`
			Response struct {
				Set map[string][]string `json:"set"`
			} `json:"response"`
		} `json:"headers"`
		Upstreams []struct {
			Dial string `json:"dial"`
		} `json:"upstreams"`
	}
	err = c.do(ctx, http.MethodGet, "/id/"+ProjectHandlerID(projectID), nil, &handler)
	if err != nil {
		if IsNotFound(err) {
			return StableRouterHandlerInfo{}, false, nil
		}
		return StableRouterHandlerInfo{}, false, redactErrorSecrets(err, dataToken)
	}
	if handler.Handler != "reverse_proxy" {
		return StableRouterHandlerInfo{}, true, nil
	}
	if len(handler.Upstreams) == 1 {
		info.Upstream = handler.Upstreams[0].Dial
	}
	authValues := headerValues(handler.Headers.Request.Set, RouterAuthHeader)
	info.RouterAuthSet = len(authValues) > 0
	info.RouterAuthMatches = len(authValues) == 1 && secretStringsEqual(authValues[0], dataToken)
	info.DropsForwarded = deletesHeader(handler.Headers.Request.Delete, "Forwarded")
	info.DropsRouterAuth = deletesSetHeader(handler.Headers.Request.Delete, RouterAuthHeader)
	info.StampsDeployment = len(headerValues(handler.Headers.Response.Set, DeploymentHeader)) > 0
	return info, true, nil
}

// VerifyStableRouterHandler retries reads through the same bounded schedule as
// direct ServeService verification. Returned errors contain booleans and
// upstream names only, never either credential value.
func (c *Client) VerifyStableRouterHandler(ctx context.Context, projectID int64, dataToken string) error {
	if dataToken == "" {
		return fmt.Errorf("caddy: stable router data token must not be empty")
	}
	backoff := c.PatchVerifyBackoff
	if backoff == nil {
		backoff = defaultVerifyBackoff
	}
	var info StableRouterHandlerInfo
	var exists bool
	for _, wait := range backoff {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
		current, found, err := c.InspectStableRouterHandler(ctx, projectID, dataToken)
		if err != nil {
			continue
		}
		info, exists = current, found
		if found && stableRouterHandlerMatches(current, projectID) {
			return nil
		}
	}
	return &StableRouterHandlerVerifyError{
		ProjectID:         projectID,
		WantUpstream:      StableRouterDialAddress(projectID),
		GotUpstream:       info.Upstream,
		Found:             exists,
		RouterAuthSet:     info.RouterAuthSet,
		RouterAuthMatches: info.RouterAuthMatches,
		DropsForwarded:    info.DropsForwarded,
		DropsRouterAuth:   info.DropsRouterAuth,
		StampsDeployment:  info.StampsDeployment,
		Attempts:          len(backoff),
	}
}

// CurrentStableRouterUpstream reads the host portion of the live project
// handler. During migration it may still return a generation-scoped direct
// upstream; callers compare it with StableRouterUpstream(projectID).
func (c *Client) CurrentStableRouterUpstream(ctx context.Context, projectID int64) (string, error) {
	return c.CurrentUpstream(ctx, projectID)
}

func stableRouterHandlerBody(projectID int64, dataToken string) map[string]any {
	return map[string]any{
		"@id":     ProjectHandlerID(projectID),
		"handler": "reverse_proxy",
		"headers": map[string]any{
			"request": map[string]any{
				"delete": []any{"Forwarded"},
				"set": map[string]any{
					RouterAuthHeader: []any{dataToken},
				},
			},
		},
		"upstreams": []any{
			map[string]any{"dial": StableRouterDialAddress(projectID)},
		},
	}
}

func stableRouterHandlerMatches(info StableRouterHandlerInfo, projectID int64) bool {
	return info.Upstream == StableRouterDialAddress(projectID) &&
		info.RouterAuthSet && info.RouterAuthMatches && info.DropsForwarded &&
		!info.DropsRouterAuth && !info.StampsDeployment
}

func headerValues(headers map[string][]string, name string) []string {
	for key, values := range headers {
		if strings.EqualFold(key, name) {
			return values
		}
	}
	return nil
}

func deletesHeader(patterns []string, name string) bool {
	name = strings.ToLower(name)
	for _, pattern := range patterns {
		if deletePatternMatches(strings.ToLower(pattern), name) {
			return true
		}
	}
	return false
}

func deletesSetHeader(patterns []string, name string) bool {
	name = strings.ToLower(name)
	for _, pattern := range patterns {
		pattern = strings.ToLower(pattern)
		// Caddy clears "*" before applying set operations, while all other
		// delete patterns run afterward.
		if pattern != "*" && deletePatternMatches(pattern, name) {
			return true
		}
	}
	return false
}

func deletePatternMatches(pattern, name string) bool {
	switch {
	case pattern == "*":
		return true
	case strings.HasPrefix(pattern, "*") && strings.HasSuffix(pattern, "*"):
		return strings.Contains(name, pattern[1:len(pattern)-1])
	case strings.HasPrefix(pattern, "*"):
		return strings.HasSuffix(name, pattern[1:])
	case strings.HasSuffix(pattern, "*"):
		return strings.HasPrefix(name, pattern[:len(pattern)-1])
	default:
		return pattern == name
	}
}

func secretStringsEqual(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}
