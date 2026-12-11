//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

func (s *Suite) CollectArtifacts(ctx context.Context) error {
	if s.ArtifactsDir == "" {
		base := os.Getenv("COBALT_INTEGRATION_ARTIFACTS")
		if base == "" {
			var err error
			base, err = os.MkdirTemp("", "cobalt-integration-artifacts-")
			if err != nil {
				return err
			}
		}
		s.ArtifactsDir = filepath.Join(base, s.RunID)
	}
	if err := os.MkdirAll(s.ArtifactsDir, 0o755); err != nil {
		return err
	}

	commands := map[string][]string{
		"docker-info.txt":     {"info"},
		"docker-version.txt":  {"version"},
		"nodes.txt":           {"node", "ls", "--no-trunc"},
		"services.txt":        {"service", "ls"},
		"containers.txt":      {"ps", "--all", "--no-trunc"},
		"networks.txt":        {"network", "ls", "--no-trunc"},
		"volumes.txt":         {"volume", "ls"},
		"images.txt":          {"image", "ls", "--no-trunc"},
		"buildx.txt":          {"buildx", "ls"},
		"swarm-services.json": {"service", "inspect", s.DaemonService, s.CaddyService, s.RqliteService},
	}
	var errs []error
	for filename, args := range commands {
		out, err := docker(ctx, nil, args...)
		if err != nil {
			out += "\nERROR: " + err.Error() + "\n"
		}
		if writeErr := os.WriteFile(filepath.Join(s.ArtifactsDir, filename), []byte(out+"\n"), 0o644); writeErr != nil {
			errs = append(errs, writeErr)
		}
	}

	// The suite refuses a pre-existing Swarm, so every service is suite-owned.
	// Project generations and routers do not carry the harness run label.
	services, _ := docker(ctx, nil, "service", "ls", "--format", "{{.Name}}")
	serviceNames := nonemptyLines(services)
	if len(serviceNames) > 0 {
		args := append([]string{"service", "inspect"}, serviceNames...)
		inspected, inspectErr := docker(ctx, nil, args...)
		if inspectErr != nil {
			inspected += "\nERROR: " + inspectErr.Error() + "\n"
		}
		if err := os.WriteFile(filepath.Join(s.ArtifactsDir, "all-services.json"), []byte(inspected+"\n"), 0o644); err != nil {
			errs = append(errs, err)
		}
	}
	for _, service := range serviceNames {
		logs, logErr := docker(ctx, nil, "service", "logs", "--raw", "--timestamps", service)
		if logErr != nil {
			logs += "\nERROR: " + logErr.Error() + "\n"
		}
		name := strings.ReplaceAll(service, "/", "-")
		if err := os.WriteFile(filepath.Join(s.ArtifactsDir, name+".log"), []byte(logs+"\n"), 0o644); err != nil {
			errs = append(errs, err)
		}
		ps, psErr := docker(ctx, nil, "service", "ps", "--no-trunc", service)
		if psErr != nil {
			ps += "\nERROR: " + psErr.Error() + "\n"
		}
		if err := os.WriteFile(filepath.Join(s.ArtifactsDir, name+"-tasks.txt"), []byte(ps+"\n"), 0o644); err != nil {
			errs = append(errs, err)
		}
	}

	// Never collect the full Caddy config: stable handlers contain the private
	// router data token. Targeted handler snapshots replace that value before
	// anything is serialized to disk.
	s.projectMu.Lock()
	projectNames := make(map[int64]string, len(s.projectNames))
	var projectIDs []int64
	for id, name := range s.projectNames {
		projectIDs = append(projectIDs, id)
		projectNames[id] = name
	}
	s.projectMu.Unlock()
	sort.Slice(projectIDs, func(i, j int) bool { return projectIDs[i] < projectIDs[j] })
	var routeSnapshots, caddySnapshots, routerSnapshots strings.Builder
	for _, projectID := range projectIDs {
		name := projectNames[projectID]
		result, err := s.API(ctx, http.MethodGet, "/api/projects/"+name+"/route", nil)
		if err != nil {
			fmt.Fprintf(&routeSnapshots, "%d\t%s\tERROR %v\n", projectID, name, err)
		} else {
			fmt.Fprintf(&routeSnapshots, "%d\t%s\tstatus=%d\t%s\n", projectID, name, result.Status, result.Body)
		}
		handler, err := s.InspectStableCaddyHandler(ctx, projectID)
		if err != nil {
			fmt.Fprintf(&caddySnapshots, "%d\t%s\tERROR %v\n", projectID, name, err)
		} else if raw, marshalErr := json.Marshal(handler); marshalErr != nil {
			fmt.Fprintf(&caddySnapshots, "%d\t%s\tERROR %v\n", projectID, name, marshalErr)
		} else {
			fmt.Fprintf(&caddySnapshots, "%d\t%s\t%s\n", projectID, name, raw)
		}
		service, err := s.InspectSwarmService(ctx, fmt.Sprintf("cobalt-router-%d", projectID))
		if err != nil {
			fmt.Fprintf(&routerSnapshots, "%d\t%s\tERROR %v\n", projectID, name, err)
		} else if raw, marshalErr := json.Marshal(service); marshalErr != nil {
			fmt.Fprintf(&routerSnapshots, "%d\t%s\tERROR %v\n", projectID, name, marshalErr)
		} else {
			fmt.Fprintf(&routerSnapshots, "%d\t%s\t%s\n", projectID, name, raw)
		}
	}
	for filename, contents := range map[string]string{
		"route-statuses.jsonl":          routeSnapshots.String(),
		"caddy-handlers-redacted.jsonl": caddySnapshots.String(),
		"router-services.jsonl":         routerSnapshots.String(),
		"http-route-timeline.log":       strings.Join(s.timelineSnapshot(), "\n") + "\n",
	} {
		if err := os.WriteFile(filepath.Join(s.ArtifactsDir, filename), []byte(contents), 0o644); err != nil {
			errs = append(errs, err)
		}
	}

	logs := filepath.Join(s.DataDir, "logs")
	if _, err := os.Stat(logs); err == nil {
		if err := copyTree(logs, filepath.Join(s.ArtifactsDir, "deployment-logs")); err != nil {
			errs = append(errs, fmt.Errorf("copy deployment logs: %w", err))
		}
	}
	barriers := filepath.Join(s.DataDir, "integration-barriers")
	if _, err := os.Stat(barriers); err == nil {
		if err := copyTree(barriers, filepath.Join(s.ArtifactsDir, "integration-barriers")); err != nil {
			errs = append(errs, fmt.Errorf("copy integration barriers: %w", err))
		}
	}
	return errors.Join(errs...)
}
