package routing

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/heyblueteam/cobalt/internal/routerproto"
	"github.com/heyblueteam/cobalt/internal/server/caddy"
	"github.com/heyblueteam/cobalt/internal/server/cobaltfile"
	"github.com/heyblueteam/cobalt/internal/server/docker"
	"github.com/heyblueteam/cobalt/internal/server/store"
)

type RouterServiceStatus struct {
	Exists bool
	ID     string
	VIP    string
	Image  string
}

type DrainStatus struct {
	SwitchRevision   int64
	Target           routerproto.TargetV1
	State            store.ProjectRouteDrainState
	OrdinaryInflight int64
	StreamInflight   int64
	ObservedBootID   *string
	StartedAt        int64
	ForceAt          int64
	ObservedAt       *int64
	CompletedAt      *int64
	ForcedAt         *int64
}

// RouteStatus contains no control/data credential values or secret payloads.
type RouteStatus struct {
	ProjectID                  int64
	Mode                       store.ProjectRouteMode
	DesiredRevision            int64
	ObservedRevision           int64
	ActiveTarget               routerproto.TargetV1
	CandidateTarget            *routerproto.TargetV1
	ObservedBootID             *string
	ObservedCandidateReady     bool
	ObservedActiveDeploymentID *int64
	ObservedAt                 *int64
	RouterService              RouterServiceStatus
	Upstream                   string
	Drains                     []DrainStatus
}

func (m *Manager) MigrateProject(ctx context.Context, project store.Project, domains []string) error {
	if project.ID <= 0 {
		return errors.New("routing: project ID is required")
	}
	unlock := m.lockProject(project.ID)
	defer unlock()

	route, routeErr := m.db.GetProjectRoute(ctx, project.ID)
	if routeErr == nil && route.Mode == store.ProjectRouteModeRouter {
		return m.verifyMigratedProject(ctx, route, domains)
	}
	if routeErr == nil && route.Mode == store.ProjectRouteModeDeleting {
		return store.ErrRouteDeleting
	}
	if routeErr != nil && !errors.Is(routeErr, store.ErrNotFound) {
		return fmt.Errorf("routing: read migration route: %w", routeErr)
	}
	routeMissing := errors.Is(routeErr, store.ErrNotFound)

	source, err := m.deriveMigrationSource(ctx, project, domains)
	if err != nil {
		return err
	}
	initialTarget := source.target
	active, err := store.NewRouteTarget(initialTarget)
	if err != nil {
		return err
	}

	if routeMissing {
		controlToken, tokenErr := m.generateToken()
		if tokenErr != nil {
			return tokenErr
		}
		dataToken, tokenErr := m.generateToken()
		if tokenErr != nil {
			return tokenErr
		}
		if !validToken(controlToken) || !validToken(dataToken) || controlToken == dataToken {
			return errors.New("routing: token generator must return independent valid tokens")
		}
		route, err = m.db.EnsureProjectRoute(ctx, store.EnsureProjectRouteParams{
			ProjectID: project.ID, Mode: store.ProjectRouteModeDirect, ActiveTarget: active,
			ControlToken: controlToken, DataToken: dataToken,
		})
		if err != nil {
			// The write may have committed before its response was lost. Accept
			// only the exact row and credentials this call attempted to create.
			persisted, getErr := m.db.GetProjectRoute(ctx, project.ID)
			persistedSecrets, secretErr := m.db.GetProjectRouteSecrets(ctx, project.ID)
			if getErr != nil || secretErr != nil || persisted.Mode != store.ProjectRouteModeDirect ||
				!sameTarget(persisted.ActiveTarget.Target, initialTarget) || persisted.CandidateTarget != nil ||
				persisted.LegacyTargetIdentity != active.Identity ||
				persistedSecrets.ControlToken != controlToken || persistedSecrets.DataToken != dataToken {
				return fmt.Errorf("routing: ensure migration route: %w", err)
			}
			route = persisted
		}
	} else {
		if route.Mode != store.ProjectRouteModeDirect || !sameTarget(route.ActiveTarget.Target, initialTarget) ||
			route.LegacyTargetIdentity != active.Identity || route.CandidateTarget != nil {
			return store.ErrRouteConflict
		}
	}

	if err := m.ensureRouterResources(ctx, project.ID, false); err != nil {
		return m.rollbackMigration(ctx, project.ID, source.directHandler, err)
	}
	if err := m.waitObservedActive(ctx, project.ID, route.DesiredRevision, initialTarget); err != nil {
		return m.rollbackMigration(ctx, project.ID, source.directHandler, fmt.Errorf("routing: observe shadow route: %w", err))
	}
	route, err = m.db.SetProjectRouteMode(ctx, project.ID, route.DesiredRevision, store.ProjectRouteModeRouter)
	if err != nil {
		return m.rollbackMigration(ctx, project.ID, source.directHandler, fmt.Errorf("routing: set router mode: %w", err))
	}
	if err := m.waitObservedActive(ctx, project.ID, route.DesiredRevision, initialTarget); err != nil {
		return m.rollbackMigration(ctx, project.ID, source.directHandler, fmt.Errorf("routing: observe router mode: %w", err))
	}

	if initialTarget.Kind == routerproto.TargetHTTP {
		secrets, secretErr := m.db.GetProjectRouteSecrets(ctx, project.ID)
		if secretErr != nil {
			return m.rollbackMigration(ctx, project.ID, source.directHandler, secretErr)
		}
		err = m.caddy.InstallStableRouterHandler(ctx, project.ID, secrets.DataToken)
	} else {
		err = m.verifyNoPublicRoute(ctx, project.ID)
	}
	if err != nil {
		return m.rollbackMigration(ctx, project.ID, source.directHandler, fmt.Errorf("routing: install stable Caddy route: %w", err))
	}
	if err := m.verifyMigratedProject(ctx, route, domains); err != nil {
		return m.rollbackMigration(ctx, project.ID, source.directHandler, fmt.Errorf("routing: verify migration: %w", err))
	}
	return nil
}

type migrationSource struct {
	target        routerproto.TargetV1
	directHandler *caddy.ProjectHandlerSnapshot
}

func (m *Manager) deriveMigrationSource(ctx context.Context, project store.Project, domains []string) (migrationSource, error) {
	deployment, err := m.db.GetLastSuccessfulDeployment(ctx, project.ID)
	if errors.Is(err, store.ErrNotFound) {
		if err := m.verifyNoPublicRoute(ctx, project.ID); err != nil {
			return migrationSource{}, migrationConflict("a project without a successful deployment has a live Caddy route: %v", err)
		}
		return migrationSource{target: routerproto.TargetV1{Kind: routerproto.TargetNone}}, nil
	}
	if err != nil {
		return migrationSource{}, fmt.Errorf("routing: read last successful deployment: %w", err)
	}
	if deployment.ProjectID != project.ID || deployment.ID <= 0 || deployment.Number <= 0 {
		return migrationSource{}, migrationConflict("last successful deployment identity does not match project")
	}
	if deployment.ResolvedCobaltfile == nil {
		return migrationSource{}, migrationConflict("last successful deployment has no resolved cobaltfile")
	}
	cf, err := cobaltfile.Parse([]byte(*deployment.ResolvedCobaltfile))
	if err != nil {
		return migrationSource{}, migrationConflict("parse last successful resolved cobaltfile: %v", err)
	}
	web, hasWeb := cf.Services["web"]
	if !hasWeb || web.ExposedInternally {
		if err := m.verifyNoPublicRoute(ctx, project.ID); err != nil {
			return migrationSource{}, migrationConflict("non-public deployment disagrees with live Caddy route: %v", err)
		}
		return migrationSource{target: routerproto.TargetV1{Kind: routerproto.TargetNone}}, nil
	}
	if web.Type == cobaltfile.TypeStatic || web.Type == cobaltfile.TypeGenerator {
		return migrationSource{}, migrationConflict("static/generator direct routes require an authoritative staged source and cannot be migrated")
	}
	if web.Type != cobaltfile.TypeContainer || web.Port < 1 || web.Port > 65535 {
		return migrationSource{}, migrationConflict("unsupported public web service type or port")
	}
	if len(domains) == 0 {
		return migrationSource{}, migrationConflict("HTTP migration has no public domain for exact data-plane verification")
	}
	currentDomains, err := m.caddy.CurrentDomains(ctx, project.ID)
	if err != nil {
		return migrationSource{}, fmt.Errorf("routing: read live Caddy domains: %w", err)
	}
	if !sameDomains(currentDomains, domains) {
		return migrationSource{}, migrationConflict("stored domains %v disagree with live Caddy domains %v", domains, currentDomains)
	}
	snapshot, exists, err := m.caddy.ReadProjectHandler(ctx, project.ID)
	if err != nil {
		return migrationSource{}, err
	}
	if !exists || snapshot.Handler != "reverse_proxy" || snapshot.UpstreamCount != 1 || snapshot.Dial == "" {
		return migrationSource{}, migrationConflict("live Caddy handler is not an exact single-upstream reverse proxy")
	}
	host, port, err := splitMigrationDial(snapshot.Dial)
	if err != nil || port != web.Port {
		return migrationSource{}, migrationConflict("live Caddy upstream %q disagrees with stored web port %d", snapshot.Dial, web.Port)
	}
	if snapshot.DeploymentHeaderCount != 1 || snapshot.Deployment != strconv.Itoa(deployment.Number) {
		return migrationSource{}, migrationConflict("live Caddy deployment marker %q disagrees with deployment %d", snapshot.Deployment, deployment.Number)
	}
	projectName, ok := strings.CutSuffix(host, "-"+strconv.Itoa(deployment.Number)+"-web")
	if !ok || projectName == "" || routerproto.CanonicalGenerationHost(projectName, deployment.Number) != host {
		return migrationSource{}, migrationConflict("live Caddy upstream host %q is not canonical for deployment %d", host, deployment.Number)
	}
	services, err := m.docker.ListServicesForProject(ctx, project.ID)
	if err != nil {
		return migrationSource{}, fmt.Errorf("routing: list project services for migration: %w", err)
	}
	var matches int
	for _, service := range services {
		if service.Name == host && service.ProjectID == project.ID && service.ServiceName == "web" &&
			service.DeploymentNumber == deployment.Number {
			matches++
		}
	}
	if matches != 1 {
		return migrationSource{}, migrationConflict("live Caddy upstream %q has %d exact project-owned Docker web services", host, matches)
	}
	target := routerproto.TargetV1{
		Kind: routerproto.TargetHTTP, ProjectID: project.ID, ProjectName: projectName,
		DeploymentID: deployment.ID, DeploymentNumber: deployment.Number,
		Host: host, Port: uint16(port),
	}
	if err := routerproto.ValidateTarget(target); err != nil {
		return migrationSource{}, migrationConflict("derived live target is invalid: %v", err)
	}
	return migrationSource{target: target, directHandler: &snapshot}, nil
}

func (m *Manager) verifyMigratedProject(ctx context.Context, route *store.ProjectRoute, domains []string) error {
	if route.Mode != store.ProjectRouteModeRouter || route.CandidateTarget != nil || route.LegacyTargetIdentity == "" {
		return store.ErrRouteConflict
	}
	target := route.ActiveTarget.Target
	if err := m.waitObservedActive(ctx, route.ProjectID, route.DesiredRevision, target); err != nil {
		return fmt.Errorf("exact desired route is not observed: %w", err)
	}
	if _, exists, err := m.docker.InspectRouterService(ctx, route.ProjectID); err != nil {
		return err
	} else if !exists {
		return errors.New("routing: stable router service is missing")
	}
	if target.Kind == routerproto.TargetNone {
		return m.verifyNoPublicRoute(ctx, route.ProjectID)
	}
	if len(domains) == 0 {
		return errors.New("routing: public target has no domain for exact verification")
	}
	currentDomains, err := m.caddy.CurrentDomains(ctx, route.ProjectID)
	if err != nil {
		return err
	}
	if !sameDomains(currentDomains, domains) {
		return fmt.Errorf("routing: live Caddy domains %v do not match desired domains %v", currentDomains, domains)
	}
	secrets, err := m.db.GetProjectRouteSecrets(ctx, route.ProjectID)
	if err != nil {
		return err
	}
	if err := m.caddy.VerifyStableRouterHandler(ctx, route.ProjectID, secrets.DataToken); err != nil {
		return err
	}
	if err := m.waitPublic(ctx, domains, target, route.DesiredRevision); err != nil {
		return err
	}
	final, err := m.db.GetProjectRoute(ctx, route.ProjectID)
	if err != nil {
		return err
	}
	if final.Mode != store.ProjectRouteModeRouter || final.DesiredRevision != route.DesiredRevision ||
		final.ObservedRevision != route.DesiredRevision || final.CandidateTarget != nil ||
		!sameTarget(final.ActiveTarget.Target, target) || !observedDeploymentMatches(final, target) {
		return store.ErrRouteConflict
	}
	return nil
}

func (m *Manager) rollbackMigration(ctx context.Context, projectID int64, direct *caddy.ProjectHandlerSnapshot, cause error) error {
	rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), m.cutoverTimeout)
	defer cancel()
	var rollbackErrs []error
	if direct != nil {
		if err := m.caddy.RestoreProjectHandler(rollbackCtx, projectID, *direct); err != nil {
			rollbackErrs = append(rollbackErrs, fmt.Errorf("restore exact direct handler: %w", err))
		}
	} else if err := m.removeProjectRouteIfPresent(rollbackCtx, projectID); err != nil {
		rollbackErrs = append(rollbackErrs, fmt.Errorf("restore absent direct route: %w", err))
	}
	route, err := m.db.GetProjectRoute(rollbackCtx, projectID)
	if err != nil {
		rollbackErrs = append(rollbackErrs, fmt.Errorf("read route during migration rollback: %w", err))
	} else if route.Mode != store.ProjectRouteModeDirect {
		if _, err := m.db.SetProjectRouteMode(rollbackCtx, projectID, route.DesiredRevision, store.ProjectRouteModeDirect); err != nil {
			rollbackErrs = append(rollbackErrs, fmt.Errorf("restore direct mode: %w", err))
		}
	}
	return errors.Join(append([]error{cause}, rollbackErrs...)...)
}

func (m *Manager) verifyNoPublicRoute(ctx context.Context, projectID int64) error {
	exists, err := m.caddy.ProjectRouteExists(ctx, projectID)
	if err != nil {
		return err
	}
	if exists {
		return errors.New("public Caddy route exists")
	}
	return nil
}

func splitMigrationDial(dial string) (string, int, error) {
	at := strings.LastIndexByte(dial, ':')
	if at <= 0 || at == len(dial)-1 {
		return "", 0, errors.New("missing host or port")
	}
	port, err := strconv.Atoi(dial[at+1:])
	if err != nil || port < 1 || port > 65535 {
		return "", 0, errors.New("invalid port")
	}
	return dial[:at], port, nil
}

func migrationConflict(format string, args ...any) error {
	return fmt.Errorf("%w: migration source: %s", store.ErrRouteConflict, fmt.Sprintf(format, args...))
}

func (m *Manager) ReconcileProject(ctx context.Context, project store.Project) error {
	unlock := m.lockProject(project.ID)
	defer unlock()
	return m.reconcileProject(ctx, project)
}

func (m *Manager) reconcileProject(ctx context.Context, project store.Project) error {
	route, err := m.db.GetProjectRoute(ctx, project.ID)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if route.Mode != store.ProjectRouteModeRouter {
		return nil
	}
	if err := m.ensureRouterResources(ctx, project.ID, true); err != nil {
		return err
	}
	domains, err := m.db.ListPrimaryDomainsForProject(ctx, project.ID)
	if err != nil {
		return err
	}
	secrets, err := m.db.GetProjectRouteSecrets(ctx, project.ID)
	if err != nil {
		return err
	}
	if err := m.ensureStableCaddy(ctx, project.ID, domains, secrets.DataToken); err != nil {
		return err
	}
	if len(domains) == 0 {
		return nil
	}
	if err := m.waitPublic(ctx, domains, route.ActiveTarget.Target, route.DesiredRevision); err != nil {
		return fmt.Errorf("routing: verify reconciled public route: %w", err)
	}
	return nil
}

func (m *Manager) ReconcileAll(ctx context.Context) error {
	routes, err := m.db.ListProjectRoutes(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, route := range routes {
		if route.Mode != store.ProjectRouteModeRouter && route.Mode != store.ProjectRouteModeDeleting {
			continue
		}
		project, err := m.db.GetProjectByID(ctx, route.ProjectID)
		if err != nil {
			errs = append(errs, fmt.Errorf("project %d: %w", route.ProjectID, err))
			continue
		}
		if route.Mode == store.ProjectRouteModeDeleting {
			err = m.DeleteProjectResources(ctx, *project)
		} else {
			err = m.ReconcileProject(ctx, *project)
		}
		if err != nil {
			m.log.Error("routing: project reconcile failed", "project_id", route.ProjectID, "error", err)
			errs = append(errs, fmt.Errorf("project %d: %w", route.ProjectID, err))
		}
	}
	return errors.Join(errs...)
}

func (m *Manager) ensureStableCaddy(ctx context.Context, projectID int64, domains []string, dataToken string) error {
	err := m.ensureStableCaddyOnce(ctx, projectID, domains, dataToken)
	if err == nil {
		return nil
	}
	if !caddy.IsNotFound(err) && len(domains) > 0 {
		exists, existsErr := m.caddy.ProjectRouteExists(ctx, projectID)
		if existsErr == nil && !exists {
			return m.caddy.AddStableProjectRoute(ctx, projectID, domains, dataToken)
		}
	}
	if !caddy.IsNotFound(err) {
		return err
	}
	if len(domains) == 0 {
		return nil
	}
	// Caddy can restart after the existence check but before a targeted
	// handler/domain PATCH. Recreate the complete stable route once rather than
	// waiting for the periodic reconciler.
	return m.caddy.AddStableProjectRoute(ctx, projectID, domains, dataToken)
}

func (m *Manager) ensureStableCaddyOnce(ctx context.Context, projectID int64, domains []string, dataToken string) error {
	exists, err := m.caddy.ProjectRouteExists(ctx, projectID)
	if err != nil {
		return err
	}
	if len(domains) == 0 {
		if exists {
			return m.caddy.RemoveProjectRoute(ctx, projectID)
		}
		return nil
	}
	if !exists {
		return m.caddy.AddStableProjectRoute(ctx, projectID, domains, dataToken)
	} else {
		current, err := m.caddy.CurrentDomains(ctx, projectID)
		if err != nil {
			return err
		}
		if !sameDomains(current, domains) {
			if err := m.caddy.UpdateProjectDomains(ctx, projectID, domains); err != nil {
				return err
			}
		}
	}
	upstream, err := m.caddy.CurrentStableRouterUpstream(ctx, projectID)
	if err != nil {
		return err
	}
	if upstream != caddy.StableRouterUpstream(projectID) {
		if err := m.caddy.InstallStableRouterHandler(ctx, projectID, dataToken); err != nil {
			return err
		}
	} else if err := m.caddy.EnsureStableRouterHandler(ctx, projectID, dataToken); err != nil {
		return err
	}
	return m.caddy.VerifyStableRouterHandler(ctx, projectID, dataToken)
}

func sameDomains(a, b []string) bool {
	a = slices.Clone(a)
	b = slices.Clone(b)
	sort.Strings(a)
	sort.Strings(b)
	return slices.Equal(a, b)
}

func (m *Manager) RouteStatus(ctx context.Context, projectID int64) (RouteStatus, error) {
	route, err := m.db.GetProjectRoute(ctx, projectID)
	if err != nil {
		return RouteStatus{}, err
	}
	drains, err := m.db.ListProjectRouteDrains(ctx, projectID)
	if err != nil {
		return RouteStatus{}, err
	}
	service, exists, err := m.docker.InspectRouterService(ctx, projectID)
	if err != nil {
		return RouteStatus{}, err
	}
	upstream, err := m.caddy.CurrentStableRouterUpstream(ctx, projectID)
	if err != nil {
		return RouteStatus{}, err
	}
	status := RouteStatus{
		ProjectID: projectID, Mode: route.Mode,
		DesiredRevision: route.DesiredRevision, ObservedRevision: route.ObservedRevision,
		ActiveTarget: route.ActiveTarget.Target, ObservedBootID: route.ObservedBootID,
		ObservedCandidateReady:     route.ObservedCandidateReady,
		ObservedActiveDeploymentID: route.ObservedActiveDeploymentID, ObservedAt: route.ObservedAt,
		RouterService: RouterServiceStatus{Exists: exists, ID: service.ID, VIP: service.VIP, Image: service.Image},
		Upstream:      upstream,
	}
	if route.CandidateTarget != nil {
		candidate := route.CandidateTarget.Target
		status.CandidateTarget = &candidate
	}
	for _, drain := range drains {
		status.Drains = append(status.Drains, DrainStatus{
			SwitchRevision: drain.SwitchRevision, Target: drain.Target.Target, State: drain.State,
			OrdinaryInflight: drain.OrdinaryInflight, StreamInflight: drain.StreamInflight,
			ObservedBootID: drain.ObservedBootID, StartedAt: drain.StartedAt, ForceAt: drain.ForceAt,
			ObservedAt: drain.ObservedAt, CompletedAt: drain.CompletedAt, ForcedAt: drain.ForcedAt,
		})
	}
	return status, nil
}

// CleanupDrains removes only HTTP generations with a complete or forced drain
// positively reported by the route's current router boot. Unknown or stale
// observations retain every resource.
func (m *Manager) CleanupDrains(ctx context.Context, projectID int64) error {
	unlock := m.lockProject(projectID)
	defer unlock()
	route, err := m.db.GetProjectRoute(ctx, projectID)
	if err != nil {
		return err
	}
	drains, err := m.db.ListProjectRouteDrains(ctx, projectID)
	if err != nil {
		return err
	}
	var errs []error
	for _, drain := range drains {
		// The pre-migration generation may still be referenced by a direct
		// handler's old Caddy connection pool. Router drain observations cannot
		// see those references, so only a future controlled-restart cleanup may
		// remove this explicitly retained target.
		if !cleanupEligible(route, drain) || drain.Target.Identity == route.LegacyTargetIdentity {
			continue
		}
		target := drain.Target.Target
		integrationBarrier("cleanup-eligible", projectID, target.DeploymentID)
		switch target.Kind {
		case routerproto.TargetHTTP:
			if err := m.docker.RemoveService(ctx, target.Host); err != nil {
				errs = append(errs, fmt.Errorf("remove drained service %s: %w", target.Host, err))
				continue
			}
			network := docker.NetworkName(target.ProjectName, target.DeploymentNumber)
			if err := m.docker.RemoveNetwork(ctx, network); err != nil {
				errs = append(errs, fmt.Errorf("remove drained network %s: %w", network, err))
				continue
			}
		case routerproto.TargetStatic:
			if err := m.docker.RemoveRouterStaticKey(ctx, projectID, target.DeploymentID, m.routerImage); err != nil {
				errs = append(errs, fmt.Errorf("remove drained static target %d: %w", target.DeploymentID, err))
				continue
			}
		default:
			continue
		}
		updated, err := m.db.FinalizeProjectRouteDrainCleanup(
			ctx, projectID, route.DesiredRevision, drain.SwitchRevision, drain.Target.Identity,
		)
		if err != nil {
			errs = append(errs, fmt.Errorf("finalize cleaned drain %d: %w", drain.SwitchRevision, err))
			continue
		}
		route = updated
	}
	return errors.Join(errs...)
}

func cleanupEligible(route *store.ProjectRoute, drain store.ProjectRouteDrain) bool {
	if route.Mode != store.ProjectRouteModeRouter || route.ObservedBootID == nil || drain.ObservedBootID == nil || drain.ObservedAt == nil {
		return false
	}
	if *route.ObservedBootID != *drain.ObservedBootID || route.ObservedRevision < drain.SwitchRevision {
		return false
	}
	if drain.State != store.ProjectRouteDrainComplete && drain.State != store.ProjectRouteDrainForced {
		return false
	}
	if sameTarget(route.ActiveTarget.Target, drain.Target.Target) {
		return false
	}
	return route.CandidateTarget == nil || !sameTarget(route.CandidateTarget.Target, drain.Target.Target)
}

// DeleteProjectResources is a resumable deletion saga. It persists deleting
// mode first and leaves that durable marker in place until the authoritative
// project-row deletion cascades it. A failed final project delete can therefore
// resume cleanup instead of leaving a visible project with no saga state.
func (m *Manager) DeleteProjectResources(ctx context.Context, project store.Project) error {
	unlock := m.lockProject(project.ID)
	defer unlock()

	var route *store.ProjectRoute
	route, err := m.db.GetProjectRoute(ctx, project.ID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	if err == nil && route.Mode != store.ProjectRouteModeDeleting {
		route, err = m.db.MarkProjectRouteDeleting(ctx, project.ID, route.DesiredRevision)
		if err != nil {
			return fmt.Errorf("routing: mark project deleting: %w", err)
		}
	}
	if err := m.removeProjectRouteIfPresent(ctx, project.ID); err != nil {
		return fmt.Errorf("routing: remove project Caddy route: %w", err)
	}

	services, err := m.docker.ListServicesForProject(ctx, project.ID)
	if err != nil {
		return err
	}
	for _, service := range services {
		if service.Name == docker.RouterServiceName(project.ID) {
			continue
		}
		if err := m.docker.RemoveService(ctx, service.Name); err != nil {
			return fmt.Errorf("routing: remove project service %s: %w", service.Name, err)
		}
	}

	networkNames := make(map[string]struct{})
	networks, err := m.docker.ListNetworksForProject(ctx, project.ID, project.Name)
	if err != nil {
		return err
	}
	for _, network := range networks {
		networkNames[network.Name] = struct{}{}
	}
	if route != nil {
		if target := route.ActiveTarget.Target; target.Kind == routerproto.TargetHTTP {
			networkNames[docker.NetworkName(target.ProjectName, target.DeploymentNumber)] = struct{}{}
		}
		drains, err := m.db.ListProjectRouteDrains(ctx, project.ID)
		if err != nil {
			return err
		}
		for _, drain := range drains {
			target := drain.Target.Target
			if target.Kind == routerproto.TargetHTTP {
				networkNames[docker.NetworkName(target.ProjectName, target.DeploymentNumber)] = struct{}{}
			}
		}
	}
	for network := range networkNames {
		if err := m.docker.RemoveNetwork(ctx, network); err != nil {
			return fmt.Errorf("routing: remove project network %s: %w", network, err)
		}
	}
	if err := m.docker.RemoveRouterService(ctx, project.ID); err != nil {
		return err
	}
	if err := m.docker.RemoveRouterSecret(ctx, project.ID, docker.RouterControlSecret, routerSecretVersion); err != nil {
		return err
	}
	if err := m.docker.RemoveRouterSecret(ctx, project.ID, docker.RouterDataSecret, routerSecretVersion); err != nil {
		return err
	}
	if err := m.docker.RemoveRouterVolumes(ctx, project.ID); err != nil {
		return err
	}
	return nil
}

func (m *Manager) removeProjectRouteIfPresent(ctx context.Context, projectID int64) error {
	exists, err := m.caddy.ProjectRouteExists(ctx, projectID)
	if err != nil || !exists {
		return err
	}
	return m.caddy.RemoveProjectRoute(ctx, projectID)
}
