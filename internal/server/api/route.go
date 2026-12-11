package api

import (
	"context"
	"errors"
	"net/http"

	"github.com/heyblueteam/cobalt/internal/routerproto"
	"github.com/heyblueteam/cobalt/internal/server/routing"
	"github.com/heyblueteam/cobalt/internal/server/store"
	"github.com/heyblueteam/cobalt/pkg/cobaltapi"
)

// RoutingLifecycle is the stable-routing surface used by the operator API.
// *routing.Manager satisfies it directly, while API tests can use small fakes.
type RoutingLifecycle interface {
	RouteStatus(context.Context, int64) (routing.RouteStatus, error)
	MigrateProject(context.Context, store.Project, []string) error
	ReconcileProject(context.Context, store.Project) error
	DeleteProjectResources(context.Context, store.Project) error
}

var _ RoutingLifecycle = (*routing.Manager)(nil)

// GetProjectRoute implements GET /api/projects/{name}/route.
func (h *Handler) GetProjectRoute(w http.ResponseWriter, r *http.Request) {
	project, ok := h.projectFromPath(w, r)
	if !ok {
		return
	}
	if h.Routing == nil {
		writeError(w, http.StatusServiceUnavailable, "routing lifecycle unavailable")
		return
	}
	status, err := h.Routing.RouteStatus(r.Context(), project.ID)
	if err != nil {
		h.writeRoutingError(w, "route status", project.ID, err)
		return
	}
	writeJSON(w, routeStatusToAPI(status))
}

// MigrateProjectRoute implements POST /api/projects/{name}/route/migrate.
// The routing manager derives identity from live Caddy, Docker, and store
// state; callers cannot supply or alter it.
func (h *Handler) MigrateProjectRoute(w http.ResponseWriter, r *http.Request) {
	project, ok := h.projectFromPath(w, r)
	if !ok {
		return
	}
	if h.Routing == nil {
		writeError(w, http.StatusServiceUnavailable, "routing lifecycle unavailable")
		return
	}

	domains, err := h.DB.ListPrimaryDomainsForProject(r.Context(), project.ID)
	if err != nil {
		h.Log.Error("api: list migration domains", "project_id", project.ID, "error", err)
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	if err := h.Routing.MigrateProject(r.Context(), *project, domains); err != nil {
		h.writeRoutingError(w, "migrate route", project.ID, err)
		return
	}
	status, err := h.Routing.RouteStatus(r.Context(), project.ID)
	if err != nil {
		h.Log.Error("api: migrated route status", "project_id", project.ID, "error", err)
		writeError(w, http.StatusInternalServerError, "routing migrated but status unavailable")
		return
	}
	writeJSON(w, routeStatusToAPI(status))
}

func (h *Handler) writeRoutingError(w http.ResponseWriter, operation string, projectID int64, err error) {
	status := http.StatusInternalServerError
	message := "routing operation failed"
	switch {
	case errors.Is(err, store.ErrNotFound):
		status = http.StatusNotFound
		message = "project routing not configured"
	case errors.Is(err, store.ErrRouteConflict), errors.Is(err, store.ErrRouteDeleting), errors.Is(err, store.ErrStaleRouteRevision):
		status = http.StatusConflict
		message = "project routing state changed; retry the operation"
	}
	h.Log.Error("api: "+operation, "project_id", projectID, "error", err)
	writeError(w, status, message)
}

func routeStatusToAPI(status routing.RouteStatus) cobaltapi.RouteStatus {
	out := cobaltapi.RouteStatus{
		ProjectID:                  status.ProjectID,
		Mode:                       string(status.Mode),
		DesiredRevision:            status.DesiredRevision,
		ObservedRevision:           status.ObservedRevision,
		Active:                     routeTargetToAPI(status.ActiveTarget),
		ObservedBootID:             status.ObservedBootID,
		ObservedCandidateReady:     status.ObservedCandidateReady,
		ObservedActiveDeploymentID: status.ObservedActiveDeploymentID,
		ObservedAt:                 status.ObservedAt,
		RouterService: cobaltapi.RouteRouterService{
			Exists: status.RouterService.Exists,
			ID:     status.RouterService.ID,
			VIP:    status.RouterService.VIP,
			Image:  status.RouterService.Image,
		},
		Upstream: status.Upstream,
		Drains:   make([]cobaltapi.RouteDrain, 0, len(status.Drains)),
	}
	if status.CandidateTarget != nil {
		candidate := routeTargetToAPI(*status.CandidateTarget)
		out.Candidate = &candidate
	}
	for _, drain := range status.Drains {
		out.Drains = append(out.Drains, cobaltapi.RouteDrain{
			SwitchRevision:   drain.SwitchRevision,
			Target:           routeTargetToAPI(drain.Target),
			State:            string(drain.State),
			OrdinaryInflight: drain.OrdinaryInflight,
			StreamInflight:   drain.StreamInflight,
			ObservedBootID:   drain.ObservedBootID,
			StartedAt:        drain.StartedAt,
			ForceAt:          drain.ForceAt,
			ObservedAt:       drain.ObservedAt,
			CompletedAt:      drain.CompletedAt,
			ForcedAt:         drain.ForcedAt,
		})
	}
	return out
}

func routeTargetToAPI(target routerproto.TargetV1) cobaltapi.RouteTarget {
	return cobaltapi.RouteTarget{
		Kind:             string(target.Kind),
		ProjectID:        target.ProjectID,
		ProjectName:      target.ProjectName,
		DeploymentID:     target.DeploymentID,
		DeploymentNumber: target.DeploymentNumber,
		Host:             target.Host,
		Port:             target.Port,
		StaticKey:        target.StaticKey,
	}
}
