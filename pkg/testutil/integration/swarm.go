//go:build integration

package integration

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	pathpkg "path"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

var ErrPreexistingSwarm = errors.New("refusing to use a pre-existing Docker Swarm")

type SwarmService struct {
	Exists bool              `json:"exists"`
	ID     string            `json:"id,omitempty"`
	Name   string            `json:"name,omitempty"`
	Image  string            `json:"image,omitempty"`
	Labels map[string]string `json:"labels,omitempty"`
	VIPs   []string          `json:"vips,omitempty"`
}

func Start(ctx context.Context) (_ *Suite, retErr error) {
	runID, err := randomRunID()
	if err != nil {
		return nil, err
	}
	repoRoot, err := repositoryRoot()
	if err != nil {
		return nil, err
	}
	dataDir, err := integrationDataDir(runID)
	if err != nil {
		return nil, fmt.Errorf("create integration data dir: %w", err)
	}

	s := &Suite{
		RunID:            runID,
		RunLabel:         runLabelKey + "=" + runID,
		RepoRoot:         repoRoot,
		DataDir:          dataDir,
		ProjectPrefix:    "it-" + strings.TrimPrefix(runID, "cobalt-it-"),
		CobaltImage:      runID + ":current",
		DaemonService:    runID + "-daemon",
		CaddyService:     "cobalt_caddy", // Production code discovers this exact Swarm service label.
		RqliteService:    runID + "-rqlite",
		StackNetwork:     runID + "-stack",
		ControlNetwork:   "cobalt-control",
		projects:         make(map[string]struct{}),
		projectIDs:       make(map[int64]struct{}),
		projectNames:     make(map[int64]string),
		baselineBuilders: make(map[string]struct{}),
	}
	defer func() {
		if retErr == nil {
			return
		}
		artifactCtx, cancel := context.WithTimeout(context.Background(), time.Minute)
		_ = s.CollectArtifacts(artifactCtx)
		cancel()
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		_ = s.Close(cleanupCtx)
		cancel()
	}()

	s.CaddyImage, s.RqliteImage, err = productionImages(repoRoot)
	if err != nil {
		return s, err
	}
	if s.DaemonPort, err = allocatePort(); err != nil {
		return s, err
	}
	if s.CaddyHTTPPort, err = allocatePort(); err != nil {
		return s, err
	}
	if s.CaddyHTTPSPort, err = allocatePort(); err != nil {
		return s, err
	}
	s.DaemonBaseURL = fmt.Sprintf("http://127.0.0.1:%d", s.DaemonPort)

	if _, err := docker(ctx, nil, "version", "--format", "{{.Server.Version}}"); err != nil {
		return s, fmt.Errorf("Docker daemon unavailable: %w", err)
	}
	state, err := docker(ctx, nil, "info", "--format", "{{.Swarm.LocalNodeState}}")
	if err != nil {
		return s, fmt.Errorf("inspect Docker Swarm state: %w", err)
	}
	if strings.TrimSpace(state) != "inactive" {
		return s, fmt.Errorf("%w (state=%q); the integration suite will not leave or alter a developer-managed swarm", ErrPreexistingSwarm, strings.TrimSpace(state))
	}
	s.baselineBuilders = listBuilders(ctx)

	if _, err := docker(ctx, nil, "swarm", "init", "--advertise-addr", "127.0.0.1"); err != nil {
		return s, fmt.Errorf("initialize one-node Swarm: %w", err)
	}
	s.swarmOwned = true
	if err := s.assertOneNode(ctx); err != nil {
		return s, err
	}

	if _, err := docker(ctx, nil,
		"network", "create", "--driver", "overlay", "--attachable", "--opt", "encrypted",
		"--label", s.RunLabel, "--label", "cobalt.network=main", "cobalt-main"); err != nil {
		return s, fmt.Errorf("create production cobalt-main network: %w", err)
	}
	if _, err := docker(ctx, nil,
		"network", "create", "--driver", "overlay", "--attachable", "--opt", "encrypted",
		"--label", s.RunLabel, "--label", "cobalt.network=control", s.ControlNetwork); err != nil {
		return s, fmt.Errorf("create control network: %w", err)
	}
	if _, err := docker(ctx, nil,
		"network", "create", "--driver", "overlay", "--attachable", "--opt", "encrypted",
		"--label", s.RunLabel, s.StackNetwork); err != nil {
		return s, fmt.Errorf("create stack network: %w", err)
	}

	if s.Fixture, err = CreateGitFixture(ctx, dataDir); err != nil {
		return s, fmt.Errorf("create router fixture: %w", err)
	}
	if err := s.buildCobaltImage(ctx); err != nil {
		return s, err
	}
	if err := s.startRqlite(ctx); err != nil {
		return s, err
	}
	if err := s.startCaddy(ctx); err != nil {
		return s, err
	}
	if err := s.startDaemon(ctx); err != nil {
		return s, err
	}
	return s, nil
}

func (s *Suite) assertOneNode(ctx context.Context) error {
	out, err := docker(ctx, nil, "node", "ls", "--format", "{{.ID}}\t{{.ManagerStatus}}\t{{.Status}}")
	if err != nil {
		return fmt.Errorf("list Swarm nodes: %w", err)
	}
	lines := nonemptyLines(out)
	if len(lines) != 1 || !strings.Contains(lines[0], "Leader") || !strings.HasSuffix(lines[0], "\tReady") {
		return fmt.Errorf("expected one ready leader node, got %q", lines)
	}
	return nil
}

func (s *Suite) buildCobaltImage(ctx context.Context) error {
	_, err := dockerInDir(ctx, s.RepoRoot, nil,
		"build", "--build-arg", "GO_BUILD_TAGS=integration", "--label", s.RunLabel, "--tag", s.CobaltImage, ".")
	if err != nil {
		return fmt.Errorf("build native Cobalt test image: %w", err)
	}
	return nil
}

func (s *Suite) createVolume(ctx context.Context, suffix string) (string, error) {
	name := s.RunID + "-" + suffix
	if _, err := docker(ctx, nil, "volume", "create", "--label", s.RunLabel, name); err != nil {
		return "", fmt.Errorf("create volume %s: %w", name, err)
	}
	s.volumes = append(s.volumes, name)
	return name, nil
}

func (s *Suite) createSecret(ctx context.Context, suffix string) (string, error) {
	name := s.RunID + "-" + suffix
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return "", fmt.Errorf("generate secret %s: %w", name, err)
	}
	if _, err := docker(ctx, bytes.NewReader(key), "secret", "create", "--label", s.RunLabel, name, "-"); err != nil {
		return "", fmt.Errorf("create secret %s: %w", name, err)
	}
	s.secrets = append(s.secrets, name)
	return name, nil
}

func (s *Suite) startRqlite(ctx context.Context) error {
	volume, err := s.createVolume(ctx, "rqlite-data")
	if err != nil {
		return err
	}
	_, err = docker(ctx, nil,
		"service", "create", "--detach=true",
		"--name", s.RqliteService,
		"--hostname", "rqlite",
		"--label", s.RunLabel,
		"--container-label", s.RunLabel,
		"--constraint", "node.role==manager",
		"--network", "name="+s.StackNetwork+",alias=rqlite",
		"--mount", "type=volume,source="+volume+",destination=/rqlite/file",
		"--health-cmd", "rqlite -H localhost -p 4001 .ready",
		"--health-interval", "5s",
		"--health-timeout", "3s",
		"--health-retries", "10",
		"--health-start-period", "10s",
		s.RqliteImage, "-fk=true",
	)
	if err != nil {
		return fmt.Errorf("start rqlite service: %w", err)
	}
	if err := waitServiceRunning(ctx, s.RqliteService, 90*time.Second); err != nil {
		return err
	}
	return waitContainerCommand(ctx, s.RqliteService, 60*time.Second, "rqlite", "-H", "localhost", "-p", "4001", ".ready")
}

func (s *Suite) startCaddy(ctx context.Context) error {
	dataVolume, err := s.createVolume(ctx, "caddy-data")
	if err != nil {
		return err
	}
	configVolume, err := s.createVolume(ctx, "caddy-config")
	if err != nil {
		return err
	}
	socketVolume, err := s.createVolume(ctx, "caddy-socket")
	if err != nil {
		return err
	}
	caddyfile := filepath.Join(s.RepoRoot, "cmd", "cobalt", "assets", "init-Caddyfile-internal")
	publicHost := s.RunID + ".test"
	_, err = docker(ctx, nil,
		"service", "create", "--detach=true",
		"--name", s.CaddyService,
		"--label", s.RunLabel,
		"--container-label", s.RunLabel,
		"--constraint", "node.role==manager",
		"--update-order", "stop-first",
		"--restart-condition", "any",
		"--network", "name="+s.StackNetwork+",alias=caddy",
		"--network", "name=cobalt-main,alias=caddy",
		"--mount", "type=volume,source="+dataVolume+",destination=/data",
		"--mount", "type=volume,source="+configVolume+",destination=/config",
		"--mount", "type=volume,source="+socketVolume+",destination=/cobalt/caddy-socket",
		"--mount", "type=bind,source="+caddyfile+",destination=/etc/caddy/Caddyfile,readonly",
		"--env", "COBALT_PUBLIC_HOST="+publicHost,
		"--publish", fmt.Sprintf("published=%d,target=80,mode=host", s.CaddyHTTPPort),
		"--publish", fmt.Sprintf("published=%d,target=443,mode=host", s.CaddyHTTPSPort),
		s.CaddyImage,
		"caddy", "run", "--config", "/etc/caddy/Caddyfile", "--adapter", "caddyfile",
	)
	if err != nil {
		return fmt.Errorf("start Caddy service: %w", err)
	}
	return waitServiceRunning(ctx, s.CaddyService, 90*time.Second)
}

func (s *Suite) startDaemon(ctx context.Context) error {
	secret, err := s.createSecret(ctx, "encryption-key")
	if err != nil {
		return err
	}
	socketVolume := s.RunID + "-caddy-socket"
	fixturePrefix := "file:///cobalt/data/git/"
	_, err = docker(ctx, nil,
		"service", "create", "--detach=true",
		"--name", s.DaemonService,
		"--label", s.RunLabel,
		"--label", "cobalt.daemon=true",
		"--container-label", s.RunLabel,
		"--constraint", "node.role==manager",
		"--restart-condition", "any",
		"--network", "name="+s.StackNetwork+",alias=cobalt",
		"--network", "name="+s.ControlNetwork+",alias=cobalt",
		"--mount", "type=bind,source=/var/run/docker.sock,destination=/var/run/docker.sock",
		"--mount", "type=bind,source="+s.DataDir+",destination=/cobalt/data",
		"--mount", "type=volume,source="+socketVolume+",destination=/cobalt/caddy-socket",
		"--secret", "source="+secret+",target=cobalt_encryption_key",
		"--env", "COBALT_DATA_DIR=/cobalt/data",
		"--env", "COBALT_INTEGRATION_BARRIER_DIR=/cobalt/data/integration-barriers",
		"--env", "GIT_ALLOW_PROTOCOL=file:https",
		"--env", "GIT_CONFIG_COUNT=1",
		"--env", "GIT_CONFIG_KEY_0=url."+fixturePrefix+".insteadOf",
		"--env", "GIT_CONFIG_VALUE_0=https://github.com/fixture/",
		"--publish", fmt.Sprintf("published=%d,target=8080,mode=host", s.DaemonPort),
		s.CobaltImage,
		"--addr", "0.0.0.0:8080",
		"--rqlite-url", "http://rqlite:4001",
		"--rqlited-path", "none",
		"--data-dir", "/cobalt/data",
		"--caddy-socket", "/cobalt/caddy-socket/caddy.sock",
		"--public-host", s.RunID+".test",
		"--router-image", s.CobaltImage,
		"--image-retention", "2",
	)
	if err != nil {
		return fmt.Errorf("start Cobalt daemon service: %w", err)
	}
	if err := waitServiceRunning(ctx, s.DaemonService, 2*time.Minute); err != nil {
		return err
	}
	if err := waitHTTPStatus(ctx, s.DaemonBaseURL+"/healthz", httpStatusOK, 2*time.Minute); err != nil {
		return fmt.Errorf("wait for Cobalt daemon: %w", err)
	}
	keyPath := filepath.Join(s.DataDir, "bootstrap-api-key")
	if err := waitFile(ctx, keyPath, 30*time.Second); err != nil {
		return fmt.Errorf("wait for bootstrap API key: %w", err)
	}
	key, err := os.ReadFile(keyPath)
	if err != nil {
		return fmt.Errorf("read bootstrap API key: %w", err)
	}
	s.APIKey = strings.TrimSpace(string(key))
	if s.APIKey == "" {
		return errors.New("bootstrap API key is empty")
	}
	if err := s.WaitForCaddyAdmin(ctx, 30*time.Second); err != nil {
		return err
	}
	return nil
}

func (s *Suite) Close(ctx context.Context) error {
	var errs []error
	if s.swarmOwned {
		ids, _ := docker(ctx, nil, "service", "ls", "--format", "{{.ID}}")
		if serviceIDs := nonemptyLines(ids); len(serviceIDs) > 0 {
			args := append([]string{"service", "rm"}, serviceIDs...)
			if _, err := docker(ctx, nil, args...); err != nil {
				errs = append(errs, fmt.Errorf("remove integration services: %w", err))
			}
		}
		_ = waitNoServices(ctx, 45*time.Second)

		for name := range newBuilders(ctx, s.baselineBuilders) {
			if _, err := docker(ctx, nil, "buildx", "rm", "--force", name); err != nil {
				errs = append(errs, fmt.Errorf("remove buildx builder %s: %w", name, err))
			}
		}

		networks, _ := docker(ctx, nil, "network", "ls", "--filter", "label="+s.RunLabel, "--format", "{{.Name}}")
		for _, name := range nonemptyLines(networks) {
			if _, err := docker(ctx, nil, "network", "rm", name); err != nil {
				errs = append(errs, fmt.Errorf("remove network %s: %w", name, err))
			}
		}
		projectNetworks, _ := docker(ctx, nil, "network", "ls", "--format", "{{.Name}}")
		for _, name := range nonemptyLines(projectNetworks) {
			if strings.HasPrefix(name, "cobalt-project-"+s.ProjectPrefix) {
				_, _ = docker(ctx, nil, "network", "rm", name)
			}
		}

		for _, name := range s.volumes {
			if err := removeVolume(ctx, name, 60*time.Second); err != nil {
				errs = append(errs, fmt.Errorf("remove volume %s: %w", name, err))
			}
		}
		for projectID := range s.projectIDs {
			volumes, _ := docker(ctx, nil, "volume", "ls", "--filter", fmt.Sprintf("label=cobalt.project.id=%d", projectID), "--format", "{{.Name}}")
			for _, name := range nonemptyLines(volumes) {
				_ = removeVolume(ctx, name, 60*time.Second)
			}
			secrets, _ := docker(ctx, nil, "secret", "ls", "--filter", fmt.Sprintf("label=cobalt.project.id=%d", projectID), "--format", "{{.Name}}")
			for _, name := range nonemptyLines(secrets) {
				_, _ = docker(ctx, nil, "secret", "rm", name)
			}
		}
		for _, name := range s.secrets {
			if _, err := docker(ctx, nil, "secret", "rm", name); err != nil {
				errs = append(errs, fmt.Errorf("remove secret %s: %w", name, err))
			}
		}
		s.removeImages(ctx)

		if _, err := docker(ctx, nil, "swarm", "leave", "--force"); err != nil {
			errs = append(errs, fmt.Errorf("leave suite-owned Swarm: %w", err))
		} else {
			s.swarmOwned = false
		}
	}
	if err := os.RemoveAll(s.DataDir); err != nil {
		errs = append(errs, fmt.Errorf("remove integration data: %w", err))
	}
	return errors.Join(errs...)
}

func (s *Suite) removeImages(ctx context.Context) {
	images, _ := docker(ctx, nil, "image", "ls", "--filter", "label="+s.RunLabel, "--format", "{{.ID}}")
	for _, id := range nonemptyLines(images) {
		_, _ = docker(ctx, nil, "image", "rm", "--force", id)
	}
	for project := range s.projects {
		projectImages, _ := docker(ctx, nil, "image", "ls", "--filter", "label=cobalt.project.name="+project, "--format", "{{.ID}}")
		for _, id := range nonemptyLines(projectImages) {
			_, _ = docker(ctx, nil, "image", "rm", "--force", id)
		}
	}
}

func (s *Suite) ProjectName(suffix string) string {
	suffix = sanitizeName(suffix)
	name := s.ProjectPrefix + "-" + suffix
	s.projectMu.Lock()
	s.projects[name] = struct{}{}
	s.projectMu.Unlock()
	return name
}

func DockerOutput(ctx context.Context, args ...string) (string, error) {
	return docker(ctx, nil, args...)
}

func (s *Suite) InspectSwarmService(ctx context.Context, name string) (SwarmService, error) {
	out, err := docker(ctx, nil, "service", "inspect", "--format", "{{json .}}", name)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "no such service") {
			return SwarmService{}, nil
		}
		return SwarmService{}, err
	}
	var raw struct {
		ID   string `json:"ID"`
		Spec struct {
			Name         string            `json:"Name"`
			Labels       map[string]string `json:"Labels"`
			TaskTemplate struct {
				ContainerSpec struct {
					Image string `json:"Image"`
				} `json:"ContainerSpec"`
			} `json:"TaskTemplate"`
		} `json:"Spec"`
		Endpoint struct {
			VirtualIPs []struct {
				Addr string `json:"Addr"`
			} `json:"VirtualIPs"`
		} `json:"Endpoint"`
	}
	if err := json.Unmarshal([]byte(out), &raw); err != nil {
		return SwarmService{}, fmt.Errorf("decode service %s inspect: %w", name, err)
	}
	service := SwarmService{
		Exists: true,
		ID:     raw.ID,
		Name:   raw.Spec.Name,
		Image:  raw.Spec.TaskTemplate.ContainerSpec.Image,
		Labels: raw.Spec.Labels,
	}
	for _, vip := range raw.Endpoint.VirtualIPs {
		if vip.Addr != "" {
			service.VIPs = append(service.VIPs, vip.Addr)
		}
	}
	if safe, err := json.Marshal(service); err == nil {
		s.RecordTimeline("swarm service=%s inspect=%s", name, safe)
	}
	return service, nil
}

func (s *Suite) NetworkExists(ctx context.Context, name string) (bool, error) {
	out, err := docker(ctx, nil, "network", "ls", "--filter", "name=^"+name+"$", "--format", "{{.Name}}")
	if err != nil {
		return false, err
	}
	for _, line := range nonemptyLines(out) {
		if line == name {
			return true, nil
		}
	}
	return false, nil
}

func (s *Suite) ReadVolumeFile(ctx context.Context, volume, relativePath string) (string, error) {
	relativePath, err := cleanVolumePath(volume, relativePath)
	if err != nil {
		return "", err
	}
	return docker(ctx, nil,
		"run", "--rm",
		"--entrypoint", "/bin/cat",
		"--mount", "type=volume,source="+volume+",destination=/volume,readonly",
		s.CobaltImage,
		"/volume/"+relativePath,
	)
}

func (s *Suite) VolumePathExists(ctx context.Context, volume, relativePath string) (bool, error) {
	relativePath, err := cleanVolumePath(volume, relativePath)
	if err != nil {
		return false, err
	}
	out, err := docker(ctx, nil,
		"run", "--rm",
		"--entrypoint", "/bin/sh",
		"--mount", "type=volume,source="+volume+",destination=/volume,readonly",
		s.CobaltImage,
		"-ceu", `if [ -e "$1" ]; then printf true; else printf false; fi`,
		"sh", "/volume/"+relativePath,
	)
	if err != nil {
		return false, err
	}
	switch out {
	case "true":
		return true, nil
	case "false":
		return false, nil
	default:
		return false, fmt.Errorf("volume path probe returned %q", out)
	}
}

func cleanVolumePath(volume, relativePath string) (string, error) {
	if strings.TrimSpace(volume) == "" {
		return "", errors.New("volume name is required")
	}
	cleaned := pathpkg.Clean(relativePath)
	if cleaned == "." || cleaned == "" || strings.HasPrefix(cleaned, "/") || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", fmt.Errorf("invalid volume-relative path %q", relativePath)
	}
	return cleaned, nil
}

// RemoveGenerationForTest creates the post-drain condition exercised by the
// long-lived connection regression. Production intentionally retains the
// migration-source generation because pre-migration Caddy pools are outside
// router drain accounting, so the test performs this deletion explicitly only
// after it has asserted the production router's completed drain observation.
func (s *Suite) RemoveGenerationForTest(ctx context.Context, service, network string) error {
	s.RecordTimeline("test generation removal start service=%s network=%s", service, network)
	if _, err := docker(ctx, nil, "service", "rm", service); err != nil && !strings.Contains(strings.ToLower(err.Error()), "no such service") {
		return err
	}
	deadline := time.Now().Add(90 * time.Second)
	for {
		exists, err := s.ServiceExists(ctx, service)
		if err != nil {
			return err
		}
		if !exists {
			break
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("service %s still exists after removal", service)
		}
		if err := sleepContext(ctx, 250*time.Millisecond); err != nil {
			return err
		}
	}
	for {
		exists, err := s.NetworkExists(ctx, network)
		if err != nil {
			return err
		}
		if !exists {
			break
		}
		_, removeErr := docker(ctx, nil, "network", "rm", network)
		if removeErr != nil && !strings.Contains(strings.ToLower(removeErr.Error()), "no such network") && time.Now().After(deadline) {
			return fmt.Errorf("remove network %s after service teardown: %w", network, removeErr)
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("network %s still exists after removal", network)
		}
		if err := sleepContext(ctx, 500*time.Millisecond); err != nil {
			return err
		}
	}
	serviceExists, err := s.ServiceExists(ctx, service)
	if err != nil {
		return err
	}
	networkExists, err := s.NetworkExists(ctx, network)
	if err != nil {
		return err
	}
	if serviceExists || networkExists {
		return fmt.Errorf("generation removal incomplete: service_exists=%t network_exists=%t", serviceExists, networkExists)
	}
	s.RecordTimeline("test generation removal complete service=%s network=%s", service, network)
	return nil
}

func docker(ctx context.Context, stdin io.Reader, args ...string) (string, error) {
	return dockerInDir(ctx, "", stdin, args...)
}

func dockerInDir(ctx context.Context, dir string, stdin io.Reader, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Dir = dir
	cmd.Stdin = stdin
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return stdout.String(), fmt.Errorf("docker %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(stdout.String()), nil
}

func waitServiceRunning(ctx context.Context, service string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	var last string
	for time.Now().Before(deadline) {
		out, err := docker(ctx, nil, "service", "ps", service, "--no-trunc", "--format", "{{.CurrentState}}\t{{.Error}}")
		if err == nil {
			last = out
			for _, line := range nonemptyLines(out) {
				if strings.HasPrefix(line, "Running ") || line == "Running" || strings.HasPrefix(line, "Running\t") {
					return nil
				}
				if strings.HasPrefix(line, "Rejected ") || strings.HasPrefix(line, "Failed ") {
					return fmt.Errorf("service %s failed before becoming ready: %s", service, out)
				}
			}
		}
		if err := sleepContext(ctx, 500*time.Millisecond); err != nil {
			return err
		}
	}
	return fmt.Errorf("service %s did not become running within %s; last state: %s", service, timeout, last)
}

func waitContainerCommand(ctx context.Context, service string, timeout time.Duration, command ...string) error {
	deadline := time.Now().Add(timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		container, err := taskContainer(ctx, service)
		if err == nil {
			args := append([]string{"exec", container}, command...)
			_, lastErr = docker(ctx, nil, args...)
			if lastErr == nil {
				return nil
			}
		} else {
			lastErr = err
		}
		if err := sleepContext(ctx, 500*time.Millisecond); err != nil {
			return err
		}
	}
	return fmt.Errorf("container command for %s did not succeed within %s: %w", service, timeout, lastErr)
}

func waitNoServices(ctx context.Context, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		out, err := docker(ctx, nil, "service", "ls", "--format", "{{.ID}}")
		if err == nil && strings.TrimSpace(out) == "" {
			return nil
		}
		if err := sleepContext(ctx, 250*time.Millisecond); err != nil {
			return err
		}
	}
	return fmt.Errorf("Swarm services still exist after %s", timeout)
}

func removeVolume(ctx context.Context, name string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		if _, lastErr = docker(ctx, nil, "volume", "rm", "--force", name); lastErr == nil {
			return nil
		}
		if err := sleepContext(ctx, 500*time.Millisecond); err != nil {
			return err
		}
	}
	return lastErr
}

func taskContainer(ctx context.Context, service string) (string, error) {
	out, err := docker(ctx, nil, "ps", "--filter", "label=com.docker.swarm.service.name="+service, "--format", "{{.ID}}")
	if err != nil {
		return "", err
	}
	lines := nonemptyLines(out)
	if len(lines) == 0 {
		return "", fmt.Errorf("no running task container for service %s", service)
	}
	return lines[0], nil
}

func (s *Suite) PauseDaemon(ctx context.Context) (string, error) {
	container, err := taskContainer(ctx, s.DaemonService)
	if err != nil {
		return "", err
	}
	if _, err := docker(ctx, nil, "pause", container); err != nil {
		return "", err
	}
	s.RecordTimeline("daemon paused task=%s", container)
	return container, nil
}

func (s *Suite) UnpauseDaemon(ctx context.Context, container string) error {
	if _, err := docker(ctx, nil, "unpause", container); err != nil {
		return err
	}
	s.RecordTimeline("daemon unpaused task=%s", container)
	return waitHTTPStatus(ctx, s.DaemonBaseURL+"/healthz", httpStatusOK, 2*time.Minute)
}

func (s *Suite) RestartServiceTask(ctx context.Context, service string) (string, string, error) {
	oldTask, err := taskContainer(ctx, service)
	if err != nil {
		return "", "", err
	}
	if _, err := docker(ctx, nil, "service", "update", "--force", "--update-order", "stop-first", service); err != nil {
		return oldTask, "", err
	}
	for {
		newTask, taskErr := taskContainer(ctx, service)
		if taskErr == nil && newTask != oldTask {
			s.RecordTimeline("service task restarted service=%s old_task=%s new_task=%s", service, oldTask, newTask)
			return oldTask, newTask, nil
		}
		if err := sleepContext(ctx, 250*time.Millisecond); err != nil {
			return oldTask, "", err
		}
	}
}

func listBuilders(ctx context.Context) map[string]struct{} {
	out, err := docker(ctx, nil, "buildx", "ls", "--format", "{{.Name}}")
	if err != nil {
		return map[string]struct{}{}
	}
	result := make(map[string]struct{})
	for _, name := range nonemptyLines(out) {
		result[strings.TrimSuffix(strings.TrimSpace(name), "*")] = struct{}{}
	}
	return result
}

func newBuilders(ctx context.Context, baseline map[string]struct{}) map[string]struct{} {
	result := listBuilders(ctx)
	for name := range baseline {
		delete(result, name)
	}
	return result
}

func allocatePort() (int, error) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return 0, fmt.Errorf("allocate host port: %w", err)
	}
	defer listener.Close()
	return listener.Addr().(*net.TCPAddr).Port, nil
}

func integrationDataDir(runID string) (string, error) {
	root := os.TempDir()
	if runtime.GOOS == "darwin" {
		cache, err := os.UserCacheDir()
		if err != nil {
			return "", fmt.Errorf("resolve user cache directory: %w", err)
		}
		root = filepath.Join(cache, "cobalt-integration")
		if err := os.MkdirAll(root, 0o755); err != nil {
			return "", fmt.Errorf("create integration cache directory: %w", err)
		}
	}
	path, err := os.MkdirTemp(root, runID+"-data-")
	if err != nil {
		return "", fmt.Errorf("create integration data dir: %w", err)
	}
	return path, nil
}

func randomRunID() (string, error) {
	b := make([]byte, 5)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generate run id: %w", err)
	}
	return "cobalt-it-" + hex.EncodeToString(b), nil
}

func repositoryRoot() (string, error) {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		return "", errors.New("resolve integration package source path")
	}
	dir := filepath.Dir(file)
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("could not find repository root above %s", file)
		}
		dir = parent
	}
}

func sanitizeName(value string) string {
	value = strings.ToLower(value)
	var b strings.Builder
	for _, r := range value {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	return strings.Trim(b.String(), "-")
}

func nonemptyLines(value string) []string {
	var result []string
	for _, line := range strings.Split(value, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			result = append(result, line)
		}
	}
	return result
}

func sleepContext(ctx context.Context, delay time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(delay):
		return nil
	}
}

func waitFile(ctx context.Context, path string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return nil
		}
		if err := sleepContext(ctx, 100*time.Millisecond); err != nil {
			return err
		}
	}
	return fmt.Errorf("file %s did not appear within %s", path, timeout)
}
