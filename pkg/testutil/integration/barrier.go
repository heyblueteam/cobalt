//go:build integration

package integration

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

const (
	BarrierCandidateReady  = "candidate-ready"
	BarrierRouteCommitted  = "route-committed"
	BarrierRouteObserved   = "route-observed"
	BarrierCleanupEligible = "cleanup-eligible"
)

func (s *Suite) ArmBarrier(ctx context.Context, projectID, deploymentID int64, name string) (string, error) {
	if projectID <= 0 || deploymentID <= 0 {
		return "", fmt.Errorf("barrier project and deployment IDs must be positive")
	}
	switch name {
	case BarrierCandidateReady, BarrierRouteCommitted, BarrierRouteObserved, BarrierCleanupEligible:
	default:
		return "", fmt.Errorf("unknown integration barrier %q", name)
	}
	root := filepath.Join(s.DataDir, "integration-barriers")
	if err := os.MkdirAll(root, 0o700); err != nil {
		return "", err
	}
	base := barrierBase(projectID, deploymentID, name)
	for _, suffix := range []string{".arm", ".fired", ".reached"} {
		if err := os.Remove(filepath.Join(root, base+suffix)); err != nil && !os.IsNotExist(err) {
			return "", err
		}
	}
	oldTask, err := taskContainer(ctx, s.DaemonService)
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(root, base+".arm"), []byte("armed\n"), 0o600); err != nil {
		return "", err
	}
	s.RecordTimeline("barrier armed name=%s project=%d deployment=%d daemon_task=%s", name, projectID, deploymentID, oldTask)
	return oldTask, nil
}

func (s *Suite) WaitBarrierCrash(ctx context.Context, projectID, deploymentID int64, name, oldTask string) (string, error) {
	root := filepath.Join(s.DataDir, "integration-barriers")
	reached := filepath.Join(root, barrierBase(projectID, deploymentID, name)+".reached")
	for {
		if _, err := os.Stat(reached); err == nil {
			break
		} else if !os.IsNotExist(err) {
			return "", err
		}
		if err := sleepContext(ctx, 100*time.Millisecond); err != nil {
			return "", fmt.Errorf("wait for barrier %s reached marker: %w", name, err)
		}
	}
	s.RecordTimeline("barrier reached name=%s project=%d deployment=%d daemon_task=%s", name, projectID, deploymentID, oldTask)

	for {
		newTask, err := taskContainer(ctx, s.DaemonService)
		if err == nil && newTask != "" && newTask != oldTask {
			if healthErr := waitHTTPStatus(ctx, s.DaemonBaseURL+"/healthz", httpStatusOK, 2*time.Minute); healthErr != nil {
				return "", healthErr
			}
			s.RecordTimeline("daemon restarted barrier=%s old_task=%s new_task=%s", name, oldTask, newTask)
			return newTask, nil
		}
		if err := sleepContext(ctx, 250*time.Millisecond); err != nil {
			return "", fmt.Errorf("wait for daemon replacement after %s: %w", name, err)
		}
	}
}

func barrierBase(projectID, deploymentID int64, name string) string {
	return fmt.Sprintf("project-%d-deployment-%d-%s", projectID, deploymentID, name)
}

func (s *Suite) SetDrainTimeout(projectID int64, timeout time.Duration) error {
	if projectID <= 0 || timeout <= 0 {
		return fmt.Errorf("drain timeout project ID and duration must be positive")
	}
	root := filepath.Join(s.DataDir, "integration-barriers")
	if err := os.MkdirAll(root, 0o700); err != nil {
		return err
	}
	return os.WriteFile(
		filepath.Join(root, fmt.Sprintf("project-%d-drain-timeout", projectID)),
		[]byte(timeout.String()+"\n"),
		0o600,
	)
}
