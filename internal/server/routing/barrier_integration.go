//go:build integration

package routing

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const integrationBarrierDirEnv = "COBALT_INTEGRATION_BARRIER_DIR"

// integrationBarrier is deliberately file-controlled and integration-only.
// Renaming the arm file before exiting makes the crash one-shot across Swarm
// restarts; syncing the reached marker gives the harness durable evidence that
// the process crossed the intended state-machine boundary.
func integrationBarrier(name string, projectID, deploymentID int64) {
	root := os.Getenv(integrationBarrierDirEnv)
	if root == "" || projectID <= 0 || deploymentID <= 0 {
		return
	}
	base := fmt.Sprintf("project-%d-deployment-%d-%s", projectID, deploymentID, name)
	arm := filepath.Join(root, base+".arm")
	fired := filepath.Join(root, base+".fired")
	if err := os.Rename(arm, fired); err != nil {
		return
	}
	reached := filepath.Join(root, base+".reached")
	_ = os.WriteFile(reached, []byte(time.Now().UTC().Format(time.RFC3339Nano)+"\n"), 0o600)
	if dir, err := os.Open(root); err == nil {
		_ = dir.Sync()
		_ = dir.Close()
	}
	os.Exit(86)
}

func integrationDrainTimeout(projectID int64, fallback time.Duration) time.Duration {
	root := os.Getenv(integrationBarrierDirEnv)
	if root == "" || projectID <= 0 {
		return fallback
	}
	raw, err := os.ReadFile(filepath.Join(root, fmt.Sprintf("project-%d-drain-timeout", projectID)))
	if err != nil {
		return fallback
	}
	value, err := time.ParseDuration(strings.TrimSpace(string(raw)))
	if err != nil || value <= 0 {
		return fallback
	}
	return value
}
