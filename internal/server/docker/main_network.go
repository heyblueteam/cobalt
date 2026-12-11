package docker

import (
	"context"
	"encoding/json"
	"fmt"
)

const (
	MainNetworkName    = "cobalt-main"
	ControlNetworkName = "cobalt-control"
)

// CreateMainNetwork creates a long-lived overlay network with no
// deployment number — used by cobalt-main, the shared network hooks
// attach to. Distinct from CreateNetwork (per-deployment) because there's
// no project / deployment number to label it with.
func (c *Client) CreateMainNetwork(ctx context.Context, name string) error {
	args := []string{
		"network", "create",
		"--driver", "overlay",
		"--attachable",
		"--opt", "encrypted",
		"--label", "cobalt.network=main",
		name,
	}
	return c.run(ctx, args...)
}

// EnsureSecureMainNetwork validates the shared router-to-workload data plane.
// Existing direct deployments may predate encrypted overlays, but stable
// routing must not place proxied traffic on such a network.
func (c *Client) EnsureSecureMainNetwork(ctx context.Context) error {
	info, exists, err := c.inspectSharedNetwork(ctx, MainNetworkName)
	if err != nil {
		return err
	}
	if !exists {
		return c.CreateMainNetwork(ctx, MainNetworkName)
	}
	if info.Name != MainNetworkName || info.Driver != "overlay" || info.Scope != "swarm" || !info.Attachable {
		return fmt.Errorf("docker: %s exists with incompatible topology", MainNetworkName)
	}
	if _, encrypted := info.Options["encrypted"]; !encrypted {
		return fmt.Errorf("docker: %s exists without overlay encryption", MainNetworkName)
	}
	if info.Labels["cobalt.network"] != "main" {
		return fmt.Errorf("docker: %s ownership label is missing", MainNetworkName)
	}
	return nil
}

// EnsureControlNetwork creates the private encrypted, attachable overlay used
// only by the daemon and per-project routers. It refuses to accept a
// same-named network with a different topology instead of silently attaching
// control traffic to an unencrypted or foreign network.
func (c *Client) EnsureControlNetwork(ctx context.Context) error {
	info, exists, err := c.inspectSharedNetwork(ctx, ControlNetworkName)
	if err != nil {
		return err
	}
	if exists {
		return validateControlNetwork(info)
	}

	args := []string{
		"network", "create",
		"--driver", "overlay",
		"--attachable",
		"--opt", "encrypted",
		"--label", "cobalt.network=control",
		ControlNetworkName,
	}
	if err := c.run(ctx, args...); err != nil {
		// A concurrent ensure may have won the create race. Accept that only
		// after inspecting and validating the network it created.
		info, exists, inspectErr := c.inspectSharedNetwork(ctx, ControlNetworkName)
		if inspectErr == nil && exists && validateControlNetwork(info) == nil {
			return nil
		}
		return err
	}
	return nil
}

type sharedNetworkInfo struct {
	Name       string            `json:"Name"`
	Driver     string            `json:"Driver"`
	Scope      string            `json:"Scope"`
	Attachable bool              `json:"Attachable"`
	Options    map[string]string `json:"Options"`
	Labels     map[string]string `json:"Labels"`
}

func (c *Client) inspectSharedNetwork(ctx context.Context, name string) (sharedNetworkInfo, bool, error) {
	out, err := c.output(ctx, "network", "inspect", "--format", "{{json .}}", name)
	if err != nil {
		if isNotFound(err) {
			return sharedNetworkInfo{}, false, nil
		}
		return sharedNetworkInfo{}, false, err
	}
	if len(out) == 0 {
		return sharedNetworkInfo{}, false, nil
	}
	var info sharedNetworkInfo
	if err := json.Unmarshal(out, &info); err != nil {
		return sharedNetworkInfo{}, false, fmt.Errorf("docker: decode network %s inspect: %w", name, err)
	}
	return info, true, nil
}

func validateControlNetwork(info sharedNetworkInfo) error {
	if info.Name != ControlNetworkName || info.Driver != "overlay" || info.Scope != "swarm" || !info.Attachable {
		return fmt.Errorf("docker: %s exists with incompatible topology", ControlNetworkName)
	}
	if _, encrypted := info.Options["encrypted"]; !encrypted {
		return fmt.Errorf("docker: %s exists without overlay encryption", ControlNetworkName)
	}
	if info.Labels["cobalt.network"] != "control" {
		return fmt.Errorf("docker: %s ownership label is missing", ControlNetworkName)
	}
	return nil
}
