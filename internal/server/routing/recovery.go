package routing

import (
	"context"
	"errors"
	"fmt"

	"github.com/heyblueteam/cobalt/internal/routerproto"
	"github.com/heyblueteam/cobalt/internal/server/store"
)

// RecoverDeployment resolves one deployment left in swapping state. It never
// guesses from live infrastructure: the durable transition phase determines
// whether recovery rolls forward to B or compensates to A.
func (m *Manager) RecoverDeployment(ctx context.Context, deployment store.Deployment) (RecoveryDisposition, error) {
	if deployment.ID <= 0 || deployment.ProjectID <= 0 {
		return "", errors.New("routing: recovery deployment identity is required")
	}

	unlock := m.lockProject(deployment.ProjectID)
	defer unlock()

	transition, err := m.db.GetProjectRouteTransition(ctx, deployment.ID)
	if errors.Is(err, store.ErrNotFound) {
		return RecoveryNoTransition, nil
	}
	if err != nil {
		return "", fmt.Errorf("routing: read recovery transition: %w", err)
	}
	if transition.ProjectID != deployment.ProjectID || transition.DeploymentID != deployment.ID ||
		(transition.CandidateTarget.Target.Kind != routerproto.TargetNone &&
			transition.CandidateTarget.Target.DeploymentID != deployment.ID) {
		return "", errors.New("routing: recovery transition identity mismatch")
	}

	project, err := m.db.GetProjectByID(ctx, deployment.ProjectID)
	if err != nil {
		return "", fmt.Errorf("routing: read recovery project: %w", err)
	}
	domains, err := m.db.ListPrimaryDomainsForProject(ctx, deployment.ProjectID)
	if err != nil {
		return "", fmt.Errorf("routing: read recovery domains: %w", err)
	}

	switch transition.Phase {
	case store.ProjectRouteTransitionPrepared:
		compensated, err := m.compensateRecovery(ctx, transition)
		if err != nil {
			return "", err
		}
		if err := m.verifyRecoveryTarget(ctx, *project, domains, compensated.DesiredRevision, transition.PreviousTarget.Target); err != nil {
			return "", fmt.Errorf("routing: verify prepared-transition compensation: %w", err)
		}
		m.log.Warn("routing: recovered prepared transition by compensation",
			"project_id", deployment.ProjectID, "deployment_id", deployment.ID,
			"revision", compensated.DesiredRevision)
		return RecoveryFailed, nil

	case store.ProjectRouteTransitionCommitted:
		if err := m.verifyCommittedRecovery(ctx, *project, domains, transition); err == nil {
			m.log.Info("routing: recovered committed transition",
				"project_id", deployment.ProjectID, "deployment_id", deployment.ID,
				"revision", *transition.CommitRevision)
			return RecoverySucceeded, nil
		} else {
			verificationErr := err
			compensated, compensateErr := m.compensateRecovery(ctx, transition)
			if compensateErr != nil {
				return "", errors.Join(
					fmt.Errorf("routing: committed transition not verifiable: %w", verificationErr),
					compensateErr,
				)
			}
			if compensateErr := m.verifyRecoveryTarget(ctx, *project, domains, compensated.DesiredRevision, transition.PreviousTarget.Target); compensateErr != nil {
				return "", errors.Join(
					fmt.Errorf("routing: committed transition not verifiable: %w", verificationErr),
					fmt.Errorf("routing: verify committed-transition compensation: %w", compensateErr),
				)
			}
			m.log.Warn("routing: recovered committed transition by compensation",
				"project_id", deployment.ProjectID, "deployment_id", deployment.ID,
				"revision", compensated.DesiredRevision, "cause", verificationErr)
			return RecoveryFailed, nil
		}

	case store.ProjectRouteTransitionCompensated:
		compensated, err := m.exactCompensatedRoute(ctx, transition)
		if err != nil {
			return "", err
		}
		if err := m.verifyRecoveryTarget(ctx, *project, domains, compensated.DesiredRevision, transition.PreviousTarget.Target); err != nil {
			return "", fmt.Errorf("routing: verify compensated transition: %w", err)
		}
		m.log.Warn("routing: recovered compensated transition",
			"project_id", deployment.ProjectID, "deployment_id", deployment.ID,
			"revision", compensated.DesiredRevision)
		return RecoveryFailed, nil

	default:
		return "", fmt.Errorf("routing: unknown recovery transition phase %q", transition.Phase)
	}
}

func (m *Manager) verifyCommittedRecovery(
	ctx context.Context,
	project store.Project,
	domains []string,
	transition *store.ProjectRouteTransition,
) error {
	if transition.CommitRevision == nil || transition.CompensationRevision != nil {
		return errors.New("routing: committed transition has invalid revisions")
	}
	route, err := m.db.GetProjectRoute(ctx, transition.ProjectID)
	if err != nil {
		return fmt.Errorf("routing: read committed route: %w", err)
	}
	if err := exactRecoveryRoute(route, *transition.CommitRevision, transition.CandidateTarget.Target); err != nil {
		return err
	}
	return m.verifyRecoveryTarget(ctx, project, domains, *transition.CommitRevision, transition.CandidateTarget.Target)
}

func (m *Manager) compensateRecovery(ctx context.Context, transition *store.ProjectRouteTransition) (*store.ProjectRoute, error) {
	currentTransition, err := m.db.GetProjectRouteTransition(ctx, transition.DeploymentID)
	if err != nil {
		return nil, fmt.Errorf("routing: reread transition for compensation: %w", err)
	}
	if currentTransition.ProjectID != transition.ProjectID ||
		!sameTarget(currentTransition.PreviousTarget.Target, transition.PreviousTarget.Target) ||
		!sameTarget(currentTransition.CandidateTarget.Target, transition.CandidateTarget.Target) {
		return nil, errors.New("routing: transition changed during recovery")
	}
	if currentTransition.Phase == store.ProjectRouteTransitionCompensated {
		return m.exactCompensatedRoute(ctx, currentTransition)
	}

	route, err := m.db.GetProjectRoute(ctx, transition.ProjectID)
	if err != nil {
		return nil, fmt.Errorf("routing: read route for recovery compensation: %w", err)
	}
	if route.Mode != store.ProjectRouteModeRouter {
		return nil, fmt.Errorf("routing: recovery route mode is %q", route.Mode)
	}
	switch currentTransition.Phase {
	case store.ProjectRouteTransitionPrepared:
		if currentTransition.CommitRevision != nil || currentTransition.CompensationRevision != nil ||
			route.DesiredRevision != currentTransition.PrepareRevision ||
			!sameTarget(route.ActiveTarget.Target, currentTransition.PreviousTarget.Target) ||
			route.CandidateTarget == nil || !sameTarget(route.CandidateTarget.Target, currentTransition.CandidateTarget.Target) {
			return nil, errors.New("routing: prepared recovery state is not exact")
		}
	case store.ProjectRouteTransitionCommitted:
		if currentTransition.CommitRevision == nil || currentTransition.CompensationRevision != nil ||
			route.DesiredRevision != *currentTransition.CommitRevision ||
			!sameTarget(route.ActiveTarget.Target, currentTransition.CandidateTarget.Target) || route.CandidateTarget != nil {
			return nil, errors.New("routing: committed recovery state is not exact")
		}
	default:
		return nil, fmt.Errorf("routing: cannot compensate transition phase %q", currentTransition.Phase)
	}

	_, compensateErr := m.db.CompensateProjectRoute(
		ctx, transition.ProjectID, transition.DeploymentID, route.DesiredRevision,
		m.now().Add(m.drainTimeout).Unix(),
	)
	if compensateErr == nil {
		persisted, err := m.db.GetProjectRouteTransition(ctx, transition.DeploymentID)
		if err != nil {
			return nil, fmt.Errorf("routing: verify durable recovery compensation: %w", err)
		}
		if persisted.ProjectID != transition.ProjectID ||
			!sameTarget(persisted.PreviousTarget.Target, transition.PreviousTarget.Target) ||
			!sameTarget(persisted.CandidateTarget.Target, transition.CandidateTarget.Target) {
			return nil, errors.New("routing: durable recovery compensation identity mismatch")
		}
		return m.exactCompensatedRoute(ctx, persisted)
	}

	// The transaction may have committed before its response was lost. Accept
	// only the exact compensated transition and route this call intended.
	persisted, readErr := m.db.GetProjectRouteTransition(ctx, transition.DeploymentID)
	if readErr == nil && persisted.ProjectID == transition.ProjectID &&
		sameTarget(persisted.PreviousTarget.Target, transition.PreviousTarget.Target) &&
		sameTarget(persisted.CandidateTarget.Target, transition.CandidateTarget.Target) {
		if exact, exactErr := m.exactCompensatedRoute(ctx, persisted); exactErr == nil {
			return exact, nil
		}
	}
	if readErr != nil {
		return nil, errors.Join(fmt.Errorf("routing: compensate recovery route: %w", compensateErr), readErr)
	}
	return nil, fmt.Errorf("routing: compensate recovery route: %w", compensateErr)
}

func (m *Manager) exactCompensatedRoute(ctx context.Context, transition *store.ProjectRouteTransition) (*store.ProjectRoute, error) {
	if transition.Phase != store.ProjectRouteTransitionCompensated || transition.CompensationRevision == nil {
		return nil, errors.New("routing: transition is not durably compensated")
	}
	route, err := m.db.GetProjectRoute(ctx, transition.ProjectID)
	if err != nil {
		return nil, fmt.Errorf("routing: read compensated route: %w", err)
	}
	if err := exactRecoveryRoute(route, *transition.CompensationRevision, transition.PreviousTarget.Target); err != nil {
		return nil, err
	}
	return route, nil
}

func exactRecoveryRoute(route *store.ProjectRoute, revision int64, target routerproto.TargetV1) error {
	if route.Mode != store.ProjectRouteModeRouter || route.DesiredRevision != revision ||
		route.CandidateTarget != nil || !sameTarget(route.ActiveTarget.Target, target) {
		return errors.New("routing: durable recovery route is not exact")
	}
	return nil
}

func (m *Manager) verifyRecoveryTarget(
	ctx context.Context,
	project store.Project,
	domains []string,
	revision int64,
	target routerproto.TargetV1,
) error {
	if target.Kind != routerproto.TargetNone && len(domains) == 0 {
		return errors.New("routing: public recovery target has no domains")
	}
	if err := m.ensureRouterResources(ctx, project.ID, false); err != nil {
		return err
	}
	if err := m.waitObservedActive(ctx, project.ID, revision, target); err != nil {
		return fmt.Errorf("routing: wait for exact recovery observation: %w", err)
	}
	if err := m.activatePublicTarget(ctx, project.ID, domains, target, revision); err != nil {
		return fmt.Errorf("routing: verify exact recovery public target: %w", err)
	}
	return nil
}
