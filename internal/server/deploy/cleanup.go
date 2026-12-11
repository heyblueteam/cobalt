package deploy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strconv"
	"strings"

	"github.com/heyblueteam/cobalt/internal/routerproto"
	"github.com/heyblueteam/cobalt/internal/server/docker"
	"github.com/heyblueteam/cobalt/internal/server/store"
)

// CleanupDocker is the docker subset cleanupOldServices needs.
type CleanupDocker interface {
	ListServicesForProject(ctx context.Context, projectID int64) ([]docker.ServiceInfo, error)
	RemoveService(ctx context.Context, name string) error
}

type CleanupRouteStore interface {
	GetProjectRoute(ctx context.Context, projectID int64) (*store.ProjectRoute, error)
	ListProjectRouteDrains(ctx context.Context, projectID int64) ([]store.ProjectRouteDrain, error)
}

// cleanupOldServices stops services from previous generations. Router-mode
// web services belong exclusively to acknowledged drain cleanup. Direct-mode
// and legacy projects without route state preserve the bounded Caddy grace
// behavior: retain only the newest prior web generation.
//
// Best-effort: per-service failures are logged and skipped. Never returns an
// error; the deploy is already marked successful and traffic is on the new
// container.
func cleanupOldServices(
	ctx context.Context,
	log *slog.Logger,
	d CleanupDocker,
	routes CleanupRouteStore,
	project store.Project,
	dep store.Deployment,
	out io.Writer,
) {
	routerOwnsWeb := false
	routerMode := false
	route, routeErr := routes.GetProjectRoute(ctx, project.ID)
	switch {
	case errors.Is(routeErr, store.ErrNotFound):
	case routeErr != nil:
		routerOwnsWeb = true
		log.Warn("cleanup: read project route; retaining old web services",
			"project_id", project.ID, "error", routeErr)
	case route != nil && route.Mode == store.ProjectRouteModeRouter:
		routerMode = true
		routerOwnsWeb = route.ActiveTarget.Target.Kind == routerproto.TargetHTTP
		if !routerOwnsWeb {
			drains, err := routes.ListProjectRouteDrains(ctx, project.ID)
			if err != nil {
				routerOwnsWeb = true
				log.Warn("cleanup: read project drains; retaining old web services",
					"project_id", project.ID, "error", err)
			} else {
				for _, drain := range drains {
					if drain.State == store.ProjectRouteDrainDraining && drain.Target.Target.Kind == routerproto.TargetHTTP {
						routerOwnsWeb = true
						break
					}
				}
			}
		}
	}

	services, err := d.ListServicesForProject(ctx, project.ID)
	if err != nil {
		log.Warn("cleanup: list services", "project_id", project.ID, "error", err)
		return
	}
	grace := ""
	if !routerOwnsWeb && !routerMode {
		grace = graceWebService(services, project, dep.Number)
	}
	var stale []string
	for _, s := range services {
		if strings.HasPrefix(s.Name, "cobalt-router-") {
			continue
		}
		if s.ProjectID != 0 && s.ProjectID != project.ID {
			continue
		}
		generation, serviceName, ok := serviceGeneration(s, project.Name)
		if !ok || generation >= dep.Number {
			continue
		}
		if serviceName == "web" && (routerOwnsWeb || s.Name == grace) {
			continue
		}
		stale = append(stale, s.Name)
	}
	if grace != "" {
		fmt.Fprintf(out, "🛟 keeping %s one cutover for grace (reaped once #%d is confirmed live)\n",
			grace, dep.Number)
	}
	if len(stale) == 0 {
		return
	}
	fmt.Fprintf(out, "🧹 stopping %d service(s) from previous deployments\n", len(stale))
	for _, name := range stale {
		if err := d.RemoveService(ctx, name); err != nil {
			log.Warn("cleanup: remove service",
				"name", name, "project_id", project.ID, "error", err)
			fmt.Fprintf(out, "❌ stop %s: %s\n", name, err)
			continue
		}
		log.Info("cleanup: removed old service",
			"name", name, "project_id", project.ID, "current_deployment", dep.Number)
		fmt.Fprintf(out, "✅ stopped %s\n", name)
	}
}

func graceWebService(services []docker.ServiceInfo, project store.Project, currentNumber int) string {
	best := -1
	var name string
	for _, service := range services {
		if service.ProjectID != 0 && service.ProjectID != project.ID {
			continue
		}
		generation, serviceName, ok := serviceGeneration(service, project.Name)
		if !ok || serviceName != "web" || generation >= currentNumber {
			continue
		}
		if generation > best {
			best = generation
			name = service.Name
		}
	}
	return name
}

func serviceGeneration(service docker.ServiceInfo, projectName string) (int, string, bool) {
	if service.DeploymentNumber > 0 && service.ServiceName != "" {
		return service.DeploymentNumber, service.ServiceName, true
	}
	rest, ok := strings.CutPrefix(service.Name, projectName+"-")
	if !ok {
		return 0, "", false
	}
	number, name, ok := strings.Cut(rest, "-")
	if !ok || name == "" {
		return 0, "", false
	}
	generation, err := strconv.Atoi(number)
	if err != nil || generation <= 0 {
		return 0, "", false
	}
	if service.DeploymentNumber > 0 {
		generation = service.DeploymentNumber
	}
	if service.ServiceName != "" {
		name = service.ServiceName
	}
	return generation, name, true
}
