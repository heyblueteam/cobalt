//go:build integration

package integration

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/heyblueteam/cobalt/internal/server/caddy"
)

// These interfaces name the two production fault hooks the chaos suite still
// cannot drive directly. Tests use real lifecycle controls until the daemon
// exposes equivalent hooks; there are no skipped placeholder tests.
type CaddyAdminFailureInjector interface {
	InjectCaddyAdminStatus(ctx context.Context, status int) (restore func(), err error)
}

type ReconcileController interface {
	ReconcileNow(ctx context.Context) error
}

type StableCaddyHandler struct {
	Handler                string   `json:"handler"`
	Upstreams              []string `json:"upstreams"`
	RouterAuthValueCount   int      `json:"routerAuthValueCount"`
	RouterAuthNonEmpty     bool     `json:"routerAuthNonEmpty"`
	DropsForwarded         bool     `json:"dropsForwarded"`
	DeploymentHeaderValues int      `json:"deploymentHeaderValues"`
	RedactedDocument       string   `json:"redactedDocument"`
}

func productionImages(repoRoot string) (caddyImage, rqliteImage string, err error) {
	path := filepath.Join(repoRoot, "cmd", "cobalt", "assets", "init-docker-compose.yml")
	f, err := os.Open(path)
	if err != nil {
		return "", "", fmt.Errorf("open production compose asset: %w", err)
	}
	defer f.Close()

	service := ""
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "  ") && !strings.HasPrefix(line, "    ") && strings.HasSuffix(strings.TrimSpace(line), ":") {
			service = strings.TrimSuffix(strings.TrimSpace(line), ":")
			continue
		}
		if !strings.HasPrefix(line, "    image:") {
			continue
		}
		image := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "image:"))
		switch service {
		case "caddy":
			caddyImage = image
		case "rqlite":
			rqliteImage = image
		}
	}
	if err := scanner.Err(); err != nil {
		return "", "", fmt.Errorf("read production compose asset: %w", err)
	}
	if caddyImage == "" || rqliteImage == "" {
		return "", "", fmt.Errorf("production compose asset did not define pinned Caddy and rqlite images")
	}
	return caddyImage, rqliteImage, nil
}

func (s *Suite) WaitForCaddyAdmin(ctx context.Context, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		container, err := taskContainer(ctx, s.DaemonService)
		if err == nil {
			_, lastErr = docker(ctx, nil,
				"exec", container,
				"curl", "--fail", "--silent", "--show-error",
				"--unix-socket", "/cobalt/caddy-socket/caddy.sock",
				"http://cobalt-caddy/config/",
			)
			if lastErr == nil {
				return nil
			}
		} else {
			lastErr = err
		}
		if err := sleepContext(ctx, 250*time.Millisecond); err != nil {
			return err
		}
	}
	return fmt.Errorf("Caddy admin socket did not become ready within %s: %w", timeout, lastErr)
}

func (s *Suite) CaddyAdminConfig(ctx context.Context) (string, error) {
	container, err := taskContainer(ctx, s.DaemonService)
	if err != nil {
		return "", err
	}
	return docker(ctx, nil,
		"exec", container,
		"curl", "--fail", "--silent", "--show-error",
		"--unix-socket", "/cobalt/caddy-socket/caddy.sock",
		"http://cobalt-caddy/config/",
	)
}

func (s *Suite) InspectStableCaddyHandler(ctx context.Context, projectID int64) (StableCaddyHandler, error) {
	raw, err := s.caddyAdminPath(ctx, "/id/"+caddy.ProjectHandlerID(projectID))
	if err != nil {
		return StableCaddyHandler{}, err
	}
	var document struct {
		Handler string `json:"handler"`
		Headers struct {
			Request struct {
				Delete []string            `json:"delete"`
				Set    map[string][]string `json:"set"`
			} `json:"request"`
			Response struct {
				Set map[string][]string `json:"set"`
			} `json:"response"`
		} `json:"headers"`
		Upstreams []struct {
			Dial string `json:"dial"`
		} `json:"upstreams"`
	}
	if err := json.Unmarshal([]byte(raw), &document); err != nil {
		return StableCaddyHandler{}, fmt.Errorf("decode Caddy project handler: %w", err)
	}
	info := StableCaddyHandler{Handler: document.Handler}
	for _, upstream := range document.Upstreams {
		info.Upstreams = append(info.Upstreams, upstream.Dial)
	}
	auth := valuesForHeader(document.Headers.Request.Set, caddy.RouterAuthHeader)
	info.RouterAuthValueCount = len(auth)
	info.RouterAuthNonEmpty = len(auth) == 1 && auth[0] != ""
	for _, deleted := range document.Headers.Request.Delete {
		if strings.EqualFold(deleted, "Forwarded") {
			info.DropsForwarded = true
		}
	}
	info.DeploymentHeaderValues = len(valuesForHeader(document.Headers.Response.Set, caddy.DeploymentHeader))

	redacted := []byte(raw)
	for _, value := range auth {
		if value != "" {
			redacted = bytes.ReplaceAll(redacted, []byte(value), []byte("REDACTED_ROUTER_AUTH"))
		}
	}
	var canonical any
	if err := json.Unmarshal(redacted, &canonical); err != nil {
		return StableCaddyHandler{}, fmt.Errorf("decode redacted Caddy handler: %w", err)
	}
	redacted, err = json.Marshal(canonical)
	if err != nil {
		return StableCaddyHandler{}, fmt.Errorf("canonicalize redacted Caddy handler: %w", err)
	}
	for _, value := range auth {
		if value != "" && bytes.Contains(redacted, []byte(value)) {
			return StableCaddyHandler{}, fmt.Errorf("Caddy handler credential survived redaction")
		}
	}
	info.RedactedDocument = string(redacted)
	if safe, err := json.Marshal(info); err == nil {
		s.RecordTimeline("caddy project=%d handler=%s", projectID, safe)
	}
	return info, nil
}

func (s *Suite) CaddyProjectHandlerExists(ctx context.Context, projectID int64) (bool, error) {
	container, err := taskContainer(ctx, s.DaemonService)
	if err != nil {
		return false, err
	}
	out, err := docker(ctx, nil,
		"exec", container,
		"curl", "--silent", "--output", "/dev/null", "--write-out", "%{http_code}",
		"--unix-socket", "/cobalt/caddy-socket/caddy.sock",
		"http://cobalt-caddy/id/"+caddy.ProjectHandlerID(projectID),
	)
	if err != nil {
		return false, err
	}
	switch out {
	case "200":
		return true, nil
	case "404":
		return false, nil
	default:
		return false, fmt.Errorf("Caddy project handler status = %s", out)
	}
}

func (s *Suite) caddyAdminPath(ctx context.Context, path string) (string, error) {
	container, err := taskContainer(ctx, s.DaemonService)
	if err != nil {
		return "", err
	}
	return docker(ctx, nil,
		"exec", container,
		"curl", "--fail", "--silent", "--show-error",
		"--unix-socket", "/cobalt/caddy-socket/caddy.sock",
		"http://cobalt-caddy"+path,
	)
}

func valuesForHeader(headers map[string][]string, name string) []string {
	for key, values := range headers {
		if strings.EqualFold(key, name) {
			return values
		}
	}
	return nil
}

func (s *Suite) RestartCaddy(ctx context.Context) (oldContainer, newContainer string, err error) {
	oldContainer, err = taskContainer(ctx, s.CaddyService)
	if err != nil {
		return "", "", err
	}
	if _, err := docker(ctx, nil,
		"service", "update", "--force", "--update-order", "stop-first", s.CaddyService); err != nil {
		return oldContainer, "", fmt.Errorf("restart Caddy service: %w", err)
	}
	deadline := time.Now().Add(2 * time.Minute)
	for time.Now().Before(deadline) {
		candidate, taskErr := taskContainer(ctx, s.CaddyService)
		if taskErr == nil && candidate != oldContainer {
			newContainer = candidate
			break
		}
		if err := sleepContext(ctx, 500*time.Millisecond); err != nil {
			return oldContainer, "", err
		}
	}
	if newContainer == "" {
		return oldContainer, "", fmt.Errorf("Caddy task was not replaced within 2m")
	}
	if err := s.WaitForCaddyAdmin(ctx, 30*time.Second); err != nil {
		return oldContainer, newContainer, err
	}
	return oldContainer, newContainer, nil
}

func (s *Suite) ExecInService(ctx context.Context, service string, args ...string) (string, error) {
	container, err := taskContainer(ctx, service)
	if err != nil {
		return "", err
	}
	dockerArgs := append([]string{"exec", container}, args...)
	return docker(ctx, nil, dockerArgs...)
}

func (s *Suite) CandidateRequest(ctx context.Context, service, path string) (string, error) {
	// Swarm does not publish DNS endpoints for a 0/1 service whose only task
	// is still in its health start period. Execute inside that task to prove
	// the candidate process itself is alive without treating DNS readiness as
	// application readiness.
	return s.DirectServiceRequest(ctx, service, path)
}

func (s *Suite) DirectServiceRequest(ctx context.Context, service, path string) (string, error) {
	return s.ExecInService(ctx, service,
		"wget", "-S", "-O", "-", "http://127.0.0.1:8080"+path)
}

func (s *Suite) ServiceExists(ctx context.Context, name string) (bool, error) {
	service, err := s.InspectSwarmService(ctx, name)
	if err != nil {
		return false, err
	}
	return service.Exists, nil
}
