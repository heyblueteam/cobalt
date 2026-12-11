package deploy

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/heyblueteam/cobalt/internal/server/routing"
	"github.com/heyblueteam/cobalt/internal/server/store"
	"github.com/heyblueteam/cobalt/pkg/cobaltapi"
)

// RecoveryStore is the durable deployment and route state used during boot.
type RecoveryStore interface {
	ActiveDeployments(context.Context) ([]store.Deployment, error)
	SetDeploymentStatus(context.Context, int64, cobaltapi.State) error
	GetDeployment(context.Context, int64) (*store.Deployment, error)
	ListProjectRoutes(context.Context) ([]store.ProjectRoute, error)
}

// BootRouteManager resolves durable stable-router transitions and resumes
// cleanup from acknowledged drain state.
type BootRouteManager interface {
	RecoverDeployment(context.Context, store.Deployment) (routing.RecoveryDisposition, error)
	CleanupDrains(context.Context, int64) error
}

var _ BootRouteManager = (*routing.Manager)(nil)

// RecoverOnBoot resolves deployments left mid-flight before the dispatcher or
// public API starts. Fetch/build and swapping deployments without a durable
// router transition fail directly. Durable transitions become terminal only
// after routing proves the exact safe outcome.
//
// Queued rows are left as-is; the dispatcher picks them up after recovery.
func RecoverOnBoot(ctx context.Context, db RecoveryStore, routes BootRouteManager, log *slog.Logger) error {
	if log == nil {
		log = slog.Default()
	}
	active, err := db.ActiveDeployments(ctx)
	if err != nil {
		return err
	}

	blockedProjects := make(map[int64]bool)
	recovered := 0
	var recoveryErrs []error
	for _, deployment := range active {
		terminal := cobaltapi.StateFailed
		if deployment.Status == cobaltapi.StateSwapping {
			if routes == nil {
				err := errors.New("route recovery manager is not configured")
				blockedProjects[deployment.ProjectID] = true
				recoveryErrs = append(recoveryErrs, fmt.Errorf("deployment %d: %w", deployment.ID, err))
				log.Error("recovery: routing state unresolved", "deployment_id", deployment.ID, "project_id", deployment.ProjectID, "error", err)
				continue
			}
			disposition, recoverErr := routes.RecoverDeployment(ctx, deployment)
			if recoverErr != nil {
				blockedProjects[deployment.ProjectID] = true
				recoveryErrs = append(recoveryErrs, fmt.Errorf("deployment %d: %w", deployment.ID, recoverErr))
				log.Error("recovery: routing state unresolved", "deployment_id", deployment.ID, "project_id", deployment.ProjectID, "error", recoverErr)
				continue
			}
			switch disposition {
			case routing.RecoveryNoTransition, routing.RecoveryFailed:
				terminal = cobaltapi.StateFailed
			case routing.RecoverySucceeded:
				terminal = cobaltapi.StateSuccess
			default:
				err := fmt.Errorf("unknown routing recovery disposition %q", disposition)
				blockedProjects[deployment.ProjectID] = true
				recoveryErrs = append(recoveryErrs, fmt.Errorf("deployment %d: %w", deployment.ID, err))
				log.Error("recovery: routing state unresolved", "deployment_id", deployment.ID, "project_id", deployment.ProjectID, "error", err)
				continue
			}
		}

		if err := setRecoveredStatus(ctx, db, deployment.ID, terminal); err != nil {
			blockedProjects[deployment.ProjectID] = true
			recoveryErrs = append(recoveryErrs, fmt.Errorf("deployment %d: mark %s: %w", deployment.ID, terminal, err))
			log.Error("recovery: mark terminal",
				"deployment_id", deployment.ID, "status", terminal,
				"previous_status", deployment.Status, "error", err)
			continue
		}
		recovered++
		log.Warn("recovery: marked terminal",
			"deployment_id", deployment.ID, "project_id", deployment.ProjectID,
			"previous_status", deployment.Status, "status", terminal)
	}

	// Completed/forced drains are durable. Resume their best-effort cleanup on
	// every boot, but never touch a project whose transition remains ambiguous.
	if routes != nil {
		projectRoutes, listErr := db.ListProjectRoutes(ctx)
		if listErr != nil {
			log.Warn("recovery: list routes for drain cleanup", "error", listErr)
		} else {
			for _, route := range projectRoutes {
				if route.Mode != store.ProjectRouteModeRouter || blockedProjects[route.ProjectID] {
					continue
				}
				if err := routes.CleanupDrains(ctx, route.ProjectID); err != nil {
					log.Warn("recovery: resume drain cleanup", "project_id", route.ProjectID, "error", err)
				}
			}
		}
	}

	if recovered > 0 {
		log.Info("recovery: in-flight deploys reconciled", "count", recovered)
	}
	return errors.Join(recoveryErrs...)
}

func setRecoveredStatus(ctx context.Context, db RecoveryStore, deploymentID int64, status cobaltapi.State) error {
	if err := db.SetDeploymentStatus(ctx, deploymentID, status); err != nil {
		// A write can commit even if the response is lost. Treat only an exact
		// terminal readback as success so a retry is idempotent and safe.
		persisted, readErr := db.GetDeployment(ctx, deploymentID)
		if readErr == nil && persisted.Status == status && persisted.FinishedAt != nil {
			return nil
		}
		return errors.Join(err, readErr)
	}
	return nil
}
