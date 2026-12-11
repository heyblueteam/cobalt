package routing

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/heyblueteam/cobalt/internal/routerproto"
	"github.com/heyblueteam/cobalt/internal/server/caddy"
	"github.com/heyblueteam/cobalt/internal/server/store"
)

func (m *Manager) Cutover(ctx context.Context, request CutoverRequest) (CutoverResult, error) {
	if err := validateProjectTarget(request.Project, request.Deployment, request.Target); err != nil {
		return CutoverResult{CandidateDisposition: SafeToRemove}, err
	}
	unlock := m.lockProject(request.Project.ID)
	defer unlock()

	route, err := m.db.GetProjectRoute(ctx, request.Project.ID)
	if errors.Is(err, store.ErrNotFound) {
		return m.cutoverDirect(ctx, request, nil)
	}
	if err != nil {
		return CutoverResult{CandidateDisposition: MustRetain}, fmt.Errorf("routing: read route: %w", err)
	}
	if route.Mode == store.ProjectRouteModeDirect {
		return m.cutoverDirect(ctx, request, route)
	}
	if route.Mode != store.ProjectRouteModeRouter {
		return CutoverResult{Revision: route.DesiredRevision, CandidateDisposition: MustRetain}, store.ErrRouteDeleting
	}
	return m.cutoverRouter(ctx, request, route)
}

func (m *Manager) cutoverRouter(ctx context.Context, request CutoverRequest, route *store.ProjectRoute) (CutoverResult, error) {
	alreadyActive := sameTarget(route.ActiveTarget.Target, request.Target)
	if err := m.ensureRouterResources(ctx, request.Project.ID, false); err != nil {
		if alreadyActive {
			return CutoverResult{Revision: route.DesiredRevision, CandidateDisposition: MustRetain}, err
		}
		return CutoverResult{Revision: route.DesiredRevision, CandidateDisposition: SafeToRemove}, err
	}
	// TargetNone intentionally removes the public route. Recreate and verify
	// the stable handler before a later public target enters the transition so
	// traffic never depends on the periodic reconciler winning the race.
	if err := m.ensureRouterPublicTarget(ctx, request.Project.ID, request.Domains, request.Target); err != nil {
		if alreadyActive {
			return CutoverResult{Revision: route.DesiredRevision, CandidateDisposition: MustRetain}, err
		}
		return CutoverResult{Revision: route.DesiredRevision, CandidateDisposition: SafeToRemove}, err
	}
	if alreadyActive {
		if err := m.waitObservedActive(ctx, request.Project.ID, route.DesiredRevision, request.Target); err != nil {
			return CutoverResult{Revision: route.DesiredRevision, CandidateDisposition: MustRetain}, err
		}
		if err := m.activatePublicTarget(ctx, request.Project.ID, request.Domains, request.Target, route.DesiredRevision); err != nil {
			return CutoverResult{Revision: route.DesiredRevision, CandidateDisposition: MustRetain}, err
		}
		return CutoverResult{Revision: route.DesiredRevision, CandidateDisposition: Active}, nil
	}

	candidate, err := store.NewRouteTarget(request.Target)
	if err != nil {
		return CutoverResult{Revision: route.DesiredRevision, CandidateDisposition: SafeToRemove}, err
	}
	transition, err := m.db.PrepareProjectRouteCandidate(
		ctx, request.Project.ID, request.Deployment.ID, route.DesiredRevision, candidate,
	)
	if err != nil {
		if persisted, getErr := m.db.GetProjectRouteTransition(ctx, request.Deployment.ID); getErr == nil &&
			persisted.ProjectID == request.Project.ID && sameTarget(persisted.CandidateTarget.Target, request.Target) {
			return m.failWithCompensation(ctx, request, persisted, fmt.Errorf("prepare candidate: %w", err))
		}
		return CutoverResult{Revision: route.DesiredRevision, CandidateDisposition: MustRetain}, fmt.Errorf("routing: prepare candidate: %w", err)
	}
	if err := m.waitPrepared(ctx, request.Project.ID, transition); err != nil {
		return m.failWithCompensation(ctx, request, transition, fmt.Errorf("candidate not ready: %w", err))
	}
	integrationBarrier("candidate-ready", request.Project.ID, request.Deployment.ID)

	forceAt := m.now().Add(integrationDrainTimeout(request.Project.ID, m.drainTimeout)).Unix()
	committed, err := m.db.CommitProjectRoute(
		ctx, request.Project.ID, request.Deployment.ID, transition.PrepareRevision, forceAt,
	)
	if err != nil {
		current, getErr := m.db.GetProjectRouteTransition(ctx, request.Deployment.ID)
		if getErr != nil {
			return CutoverResult{Revision: transition.PrepareRevision, CandidateDisposition: MustRetain}, fmt.Errorf("routing: commit candidate: %w", err)
		}
		return m.failWithCompensation(ctx, request, current, fmt.Errorf("commit candidate: %w", err))
	}
	commitRevision := committed.DesiredRevision
	integrationBarrier("route-committed", request.Project.ID, request.Deployment.ID)
	if err := m.waitObservedActive(ctx, request.Project.ID, commitRevision, request.Target); err != nil {
		return m.failWithCompensation(ctx, request, transition, fmt.Errorf("commit not observed: %w", err))
	}
	integrationBarrier("route-observed", request.Project.ID, request.Deployment.ID)
	if err := m.activatePublicTarget(ctx, request.Project.ID, request.Domains, request.Target, commitRevision); err != nil {
		return m.failWithCompensation(ctx, request, transition, fmt.Errorf("public verification failed: %w", err))
	}
	m.log.Info("routing: project route committed", "project_id", request.Project.ID, "deployment_id", request.Deployment.ID, "revision", commitRevision)
	return CutoverResult{Revision: commitRevision, CandidateDisposition: Active}, nil
}

func (m *Manager) failWithCompensation(ctx context.Context, request CutoverRequest, transition *store.ProjectRouteTransition, cause error) (CutoverResult, error) {
	current, err := m.db.GetProjectRoute(ctx, request.Project.ID)
	if err != nil {
		return CutoverResult{CandidateDisposition: MustRetain}, errors.Join(cause, fmt.Errorf("routing: read route for compensation: %w", err))
	}
	compensated, err := m.db.CompensateProjectRoute(
		ctx, request.Project.ID, request.Deployment.ID, current.DesiredRevision,
		m.now().Add(m.drainTimeout).Unix(),
	)
	if err != nil {
		return CutoverResult{Revision: current.DesiredRevision, CandidateDisposition: MustRetain}, errors.Join(cause, fmt.Errorf("routing: compensate route: %w", err))
	}
	revision := compensated.DesiredRevision
	previous := transition.PreviousTarget.Target
	if err := m.waitObservedActive(ctx, request.Project.ID, revision, previous); err != nil {
		return CutoverResult{Revision: revision, CandidateDisposition: MustRetain}, errors.Join(cause, fmt.Errorf("routing: compensation not observed: %w", err))
	}
	if err := m.activatePublicTarget(ctx, request.Project.ID, request.Domains, previous, revision); err != nil {
		return CutoverResult{Revision: revision, CandidateDisposition: MustRetain}, errors.Join(cause, fmt.Errorf("routing: compensation not public: %w", err))
	}
	m.log.Warn("routing: project route compensated", "project_id", request.Project.ID, "deployment_id", request.Deployment.ID, "revision", revision, "cause", cause)
	return CutoverResult{Revision: revision, CandidateDisposition: SafeToRemove}, cause
}

func (m *Manager) cutoverDirect(ctx context.Context, request CutoverRequest, route *store.ProjectRoute) (CutoverResult, error) {
	var previous *routerproto.TargetV1
	if route != nil {
		target := route.ActiveTarget.Target
		previous = &target
	} else if deployment, lookupErr := m.db.GetLastSuccessfulDeployment(ctx, request.Project.ID); lookupErr == nil {
		previous = previousDirectTarget(request.Target, *deployment)
	}
	previousDomains := append([]string(nil), request.Domains...)
	if currentDomains, domainErr := m.caddy.CurrentDomains(ctx, request.Project.ID); domainErr == nil {
		previousDomains = currentDomains
	}

	committed, _, err := m.applyDirect(ctx, request.Project.ID, request.Target, request.Domains)
	if err == nil {
		if route != nil && !sameTarget(route.ActiveTarget.Target, request.Target) {
			target, targetErr := store.NewRouteTarget(request.Target)
			if targetErr != nil {
				return CutoverResult{CandidateDisposition: MustRetain}, targetErr
			}
			updated, updateErr := m.db.UpdateDirectProjectRouteTarget(ctx, request.Project.ID, route.DesiredRevision, target)
			if updateErr != nil {
				return CutoverResult{Revision: route.DesiredRevision, CandidateDisposition: MustRetain},
					fmt.Errorf("routing: persist direct cutover target: %w", updateErr)
			}
			return CutoverResult{Revision: updated.DesiredRevision, CandidateDisposition: Active}, nil
		}
		return CutoverResult{CandidateDisposition: Active}, nil
	}
	if !committed {
		return CutoverResult{CandidateDisposition: SafeToRemove}, fmt.Errorf("routing: direct cutover: %w", err)
	}
	if previous != nil {
		// A request cancellation must not prevent restoring a target we know was
		// previously active. Keep the compensation bounded independently.
		revertCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), m.cutoverTimeout)
		defer cancel()
		restored, revertErr := m.applyDirectTarget(revertCtx, request.Project.ID, *previous, previousDomains)
		if revertErr != nil {
			err = errors.Join(err, fmt.Errorf("routing: direct revert: %w", revertErr))
		} else if restored {
			return CutoverResult{CandidateDisposition: SafeToRemove}, fmt.Errorf("routing: direct cutover: %w", err)
		}
	}
	// A successful Caddy admin reply does not prove its compiled data plane no
	// longer references the candidate, so every ambiguous post-PATCH failure
	// retains that generation.
	return CutoverResult{CandidateDisposition: MustRetain}, fmt.Errorf("routing: direct cutover: %w", err)
}

func previousDirectTarget(current routerproto.TargetV1, deployment store.Deployment) *routerproto.TargetV1 {
	if deployment.ID <= 0 || deployment.ProjectID != current.ProjectID || deployment.Number <= 0 {
		return nil
	}
	previous := current
	previous.DeploymentID = deployment.ID
	previous.DeploymentNumber = deployment.Number
	switch current.Kind {
	case routerproto.TargetHTTP:
		previous.Host = routerproto.CanonicalGenerationHost(current.ProjectName, deployment.Number)
	case routerproto.TargetStatic:
		previous.StaticKey = routerproto.CanonicalStaticKey(current.ProjectID, deployment.ID)
	default:
		return nil
	}
	return &previous
}

func (m *Manager) applyDirect(ctx context.Context, projectID int64, target routerproto.TargetV1, domains []string) (committed, publicConfirmed bool, err error) {
	if target.Kind == routerproto.TargetNone {
		if err := m.removeProjectRouteIfPresent(ctx, projectID); err != nil {
			return true, false, err
		}
		return true, false, nil
	}
	if err := m.caddy.SetDomainsForProject(ctx, projectID, domains); err != nil {
		return false, false, err
	}
	switch target.Kind {
	case routerproto.TargetHTTP:
		err := m.caddy.VerifyServeService(ctx, projectID, target.Host, int(target.Port), target.DeploymentNumber)
		if caddy.IsNotFound(err) {
			err = m.recreateDirectRouteThenRetry(ctx, projectID, domains, func() error {
				return m.caddy.VerifyServeService(ctx, projectID, target.Host, int(target.Port), target.DeploymentNumber)
			})
		}
		if err != nil {
			return true, false, err
		}
		confirmed, err := m.waitDirectPublic(ctx, domains, target)
		return true, confirmed, err
	case routerproto.TargetStatic:
		err := m.caddy.ServeStaticSite(ctx, projectID, target.ProjectName, target.DeploymentNumber)
		if caddy.IsNotFound(err) {
			err = m.recreateDirectRouteThenRetry(ctx, projectID, domains, func() error {
				return m.caddy.ServeStaticSite(ctx, projectID, target.ProjectName, target.DeploymentNumber)
			})
		}
		return true, false, err
	default:
		return false, false, fmt.Errorf("unsupported direct target kind %q", target.Kind)
	}
}

func (m *Manager) applyDirectTarget(ctx context.Context, projectID int64, target routerproto.TargetV1, domains []string) (bool, error) {
	_, confirmed, err := m.applyDirect(ctx, projectID, target, domains)
	return confirmed, err
}

func (m *Manager) recreateDirectRouteThenRetry(ctx context.Context, projectID int64, domains []string, retry func() error) error {
	if err := m.caddy.AddProjectRoute(ctx, projectID, domains); err != nil {
		return fmt.Errorf("recreate route after missing handler: %w", err)
	}
	return retry()
}

func (m *Manager) waitPrepared(ctx context.Context, projectID int64, transition *store.ProjectRouteTransition) error {
	return m.waitRoute(ctx, projectID, func(route *store.ProjectRoute) bool {
		return route.DesiredRevision == transition.PrepareRevision &&
			route.ObservedRevision == transition.PrepareRevision &&
			route.ObservedBootID != nil && route.ObservedCandidateReady &&
			route.CandidateTarget != nil &&
			sameTarget(route.ActiveTarget.Target, transition.PreviousTarget.Target) &&
			sameTarget(route.CandidateTarget.Target, transition.CandidateTarget.Target) &&
			observedDeploymentMatches(route, transition.PreviousTarget.Target)
	})
}

func (m *Manager) waitObservedActive(ctx context.Context, projectID, revision int64, target routerproto.TargetV1) error {
	return m.waitRoute(ctx, projectID, func(route *store.ProjectRoute) bool {
		return route.DesiredRevision == revision && route.ObservedRevision == revision &&
			route.ObservedBootID != nil && route.CandidateTarget == nil && !route.ObservedCandidateReady &&
			sameTarget(route.ActiveTarget.Target, target) && observedDeploymentMatches(route, target)
	})
}

func observedDeploymentMatches(route *store.ProjectRoute, target routerproto.TargetV1) bool {
	if target.Kind == routerproto.TargetNone {
		return route.ObservedActiveDeploymentID == nil
	}
	return route.ObservedActiveDeploymentID != nil && *route.ObservedActiveDeploymentID == target.DeploymentID
}

func (m *Manager) waitRoute(ctx context.Context, projectID int64, ready func(*store.ProjectRoute) bool) error {
	waitCtx, cancel := context.WithTimeout(ctx, m.cutoverTimeout)
	defer cancel()
	ticker := time.NewTicker(m.pollInterval)
	defer ticker.Stop()
	var lastErr error
	for {
		route, err := m.db.GetProjectRoute(waitCtx, projectID)
		if err == nil && ready(route) {
			return nil
		}
		if err != nil {
			lastErr = err
		}
		select {
		case <-waitCtx.Done():
			if lastErr != nil {
				return errors.Join(waitCtx.Err(), lastErr)
			}
			return waitCtx.Err()
		case <-ticker.C:
		}
	}
}

func (m *Manager) waitPublic(ctx context.Context, domains []string, target routerproto.TargetV1, revision int64) error {
	if len(domains) == 0 {
		return nil
	}
	if m.prober == nil {
		return errors.New("public data-plane prober is not configured")
	}
	waitCtx, cancel := context.WithTimeout(ctx, m.cutoverTimeout)
	defer cancel()
	ticker := time.NewTicker(m.pollInterval)
	defer ticker.Stop()
	wantDeployment := "none"
	if target.Kind != routerproto.TargetNone {
		wantDeployment = strconv.Itoa(target.DeploymentNumber)
	}
	var last string
	for {
		allMatch := true
		for _, domain := range domains {
			observed, err := m.prober.Probe(waitCtx, domain)
			if err != nil {
				allMatch = false
				last = fmt.Sprintf("%s: %v", domain, err)
				break
			}
			allowNoneUnavailable := target.Kind == routerproto.TargetNone && observed.StatusCode == 503
			if observed.Deployment != wantDeployment || observed.RouteRevision != revision ||
				observed.StatusCode < 100 || (isGatewayStatus(observed.StatusCode) && !allowNoneUnavailable) {
				allMatch = false
				last = fmt.Sprintf("%s: deployment=%q revision=%d status=%d", domain, observed.Deployment, observed.RouteRevision, observed.StatusCode)
				break
			}
		}
		if allMatch {
			return nil
		}
		select {
		case <-waitCtx.Done():
			return fmt.Errorf("%w: last observation %s", waitCtx.Err(), last)
		case <-ticker.C:
		}
	}
}

// waitDirectPublic preserves the legacy direct-Caddy verification policy:
// positive identity succeeds, observed drift/gateway failures fail after the
// bounded retry window, and an unavailable or header-less probe is
// inconclusive rather than a reason to fail every deployment.
func (m *Manager) waitDirectPublic(ctx context.Context, domains []string, target routerproto.TargetV1) (bool, error) {
	if target.Kind != routerproto.TargetHTTP || len(domains) == 0 || m.prober == nil {
		return false, nil
	}
	waitCtx, cancel := context.WithTimeout(ctx, m.cutoverTimeout)
	defer cancel()
	ticker := time.NewTicker(m.pollInterval)
	defer ticker.Stop()
	wantDeployment := strconv.Itoa(target.DeploymentNumber)
	var sawDivergence bool
	var last string
	for {
		observed, err := m.prober.Probe(waitCtx, domains[0])
		switch {
		case err != nil:
			last = err.Error()
		case observed.Deployment == wantDeployment:
			return true, nil
		case isGatewayStatus(observed.StatusCode):
			sawDivergence = true
			last = fmt.Sprintf("router returned %d", observed.StatusCode)
		case observed.Deployment != "":
			sawDivergence = true
			last = fmt.Sprintf("router serves deployment %s, want %s", observed.Deployment, wantDeployment)
		default:
			last = fmt.Sprintf("no deployment header (status %d)", observed.StatusCode)
		}
		select {
		case <-waitCtx.Done():
			if err := ctx.Err(); err != nil {
				return false, err
			}
			if sawDivergence {
				return false, fmt.Errorf("%w: direct public route did not converge: %s", waitCtx.Err(), last)
			}
			m.log.Warn("routing: direct public verification inconclusive; proceeding",
				"domain", domains[0], "deployment", target.DeploymentNumber, "detail", last)
			return false, nil
		case <-ticker.C:
		}
	}
}

func (m *Manager) ensureRouterPublicTarget(ctx context.Context, projectID int64, domains []string, target routerproto.TargetV1) error {
	if target.Kind == routerproto.TargetNone {
		return nil
	}
	secrets, err := m.db.GetProjectRouteSecrets(ctx, projectID)
	if err != nil {
		return err
	}
	return m.ensureStableCaddy(ctx, projectID, domains, secrets.DataToken)
}

func (m *Manager) activatePublicTarget(ctx context.Context, projectID int64, domains []string, target routerproto.TargetV1, revision int64) error {
	if target.Kind == routerproto.TargetNone {
		if err := m.removeProjectRouteIfPresent(ctx, projectID); err != nil {
			return err
		}
		exists, err := m.caddy.ProjectRouteExists(ctx, projectID)
		if err != nil {
			return err
		}
		if exists {
			return errors.New("public route still exists for none target")
		}
		return nil
	}
	if err := m.ensureRouterPublicTarget(ctx, projectID, domains, target); err != nil {
		return err
	}
	return m.waitPublic(ctx, domains, target, revision)
}

func isGatewayStatus(status int) bool {
	return status == 502 || status == 503 || status == 504
}
