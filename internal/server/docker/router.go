package docker

import (
	"context"
	"fmt"
	"strconv"
	"strings"
)

const (
	RouterPublicPort = 8080
	RouterHealthPort = 8081

	RouterUser = "65532:65532"

	RouterStatePath  = "/cobalt/router/state"
	RouterStaticPath = "/cobalt/router/static"
	RouterStateFile  = RouterStatePath + "/state.json"

	RouterControlSecretTarget = "router-control-token"
	RouterDataSecretTarget    = "router-data-token"
	RouterControlSecretPath   = "/run/secrets/" + RouterControlSecretTarget
	RouterDataSecretPath      = "/run/secrets/" + RouterDataSecretTarget

	DefaultRouterLimitCPU      = "0.50"
	DefaultRouterLimitMemory   = "128M"
	DefaultRouterReserveCPU    = "0.05"
	DefaultRouterReserveMemory = "16M"
	RouterStopGracePeriod      = "2m"
	RouterShutdownTimeout      = "1m55s"
)

// RouterServiceOpts is the complete desired task input for one project's
// permanent router service. Credentials are referenced only by versioned
// Swarm secret names; plaintext values have no place in this API.
type RouterServiceOpts struct {
	ProjectID         int64
	Image             string
	ControlSecretName string
	DataSecretName    string
	// Args are appended after the `cobalt router` subcommand. They must not
	// contain credential values; use the fixed secret file paths above.
	Args []string
}

// RouterServiceInfo captures the service-level identity that must remain
// stable across application deployments and in-place router task updates.
type RouterServiceInfo struct {
	ServiceDetails
	VIP string
}

// EnsureRouterService creates the permanent service if absent. An existing,
// correctly-owned service is never removed, recreated, or implicitly updated;
// callers use UpdateRouterService at a serialized router-software/credential
// transition point.
func (c *Client) EnsureRouterService(ctx context.Context, opts RouterServiceOpts) error {
	if err := validateRouterServiceOpts(opts); err != nil {
		return err
	}
	_, exists, err := c.InspectRouterService(ctx, opts.ProjectID)
	if err != nil || exists {
		return err
	}
	if err := c.PrepareRouterVolumes(ctx, opts.ProjectID, opts.Image); err != nil {
		return err
	}
	if err := c.run(ctx, routerServiceCreateArgs(opts)...); err != nil {
		// Service creation may have reached the manager before the CLI lost its
		// response, or another ensure may have won the race. Accept only the
		// correctly project-labeled canonical service.
		if _, exists, inspectErr := c.InspectRouterService(ctx, opts.ProjectID); inspectErr == nil && exists {
			return nil
		}
		return err
	}
	return nil
}

// InspectRouterService verifies project ownership and returns the stable
// Swarm service ID/VIP alongside its mutable task image and secret mounts.
func (c *Client) InspectRouterService(ctx context.Context, projectID int64) (RouterServiceInfo, bool, error) {
	name := RouterServiceName(projectID)
	details, exists, err := c.InspectService(ctx, name)
	if err != nil || !exists {
		return RouterServiceInfo{}, exists, err
	}
	if err := validateRouterResourceLabels(details.Labels, projectID, RouterResourceService); err != nil {
		return RouterServiceInfo{}, false, err
	}
	if details.Name != "" && details.Name != name {
		return RouterServiceInfo{}, false, fmt.Errorf("docker: router service inspect returned name %q, want %q", details.Name, name)
	}
	info := RouterServiceInfo{ServiceDetails: details}
	if len(details.VirtualIPs) > 0 {
		info.VIP = details.VirtualIPs[0]
	}
	return info, true, nil
}

// UpdateRouterService updates the existing service in place, preserving its
// service ID, DNS name, and VIP. Repeating an already-applied update is a
// no-op: only image, command args, or secret-source differences produce a
// Docker mutation.
func (c *Client) UpdateRouterService(ctx context.Context, opts RouterServiceOpts) error {
	if err := validateRouterServiceOpts(opts); err != nil {
		return err
	}
	info, exists, err := c.InspectRouterService(ctx, opts.ProjectID)
	if err != nil {
		return err
	}
	if !exists {
		return fmt.Errorf("docker: router service %s does not exist", RouterServiceName(opts.ProjectID))
	}

	var params []string
	if !serviceImageMatches(info.Image, opts.Image) {
		params = append(params, "--with-registry-auth", "--image", opts.Image)
	}
	if !equalStringSlices(info.Command, []string{"/usr/bin/setpriv"}) {
		params = append(params, "--entrypoint", "/usr/bin/setpriv")
	}
	desiredArgs := routerCommandArgs(opts)
	if !equalStringSlices(info.Args, desiredArgs) {
		params = append(params, "--args", joinCommandArgs(desiredArgs))
	}
	params = appendSecretUpdate(params, info.Secrets, RouterControlSecretTarget, opts.ControlSecretName)
	params = appendSecretUpdate(params, info.Secrets, RouterDataSecretTarget, opts.DataSecretName)
	if info.User != RouterUser {
		params = append(params, "--user", RouterUser)
	}
	if !info.ReadOnly {
		params = append(params, "--read-only")
	}
	if !info.Init {
		params = append(params, "--init")
	}
	if !containsFold(info.CapDrop, "ALL") {
		params = append(params, "--cap-drop", "ALL")
	}
	if len(params) == 0 {
		return nil
	}

	// Both tasks receive the same durable desired revision during start-first
	// replacement. Cache publication uses atomic rename, so brief overlap is
	// safe and keeps the stable endpoint available throughout router upgrades.
	params = append(params,
		"--update-order", "start-first",
		"--update-parallelism", "1",
		"--update-failure-action", "rollback",
		"--rollback-order", "start-first",
		"--stop-grace-period", RouterStopGracePeriod,
		"--health-cmd", fmt.Sprintf("curl --fail --silent http://127.0.0.1:%d/readyz", RouterHealthPort),
	)
	return c.UpdateService(ctx, RouterServiceName(opts.ProjectID), params...)
}

// RemoveRouterService is idempotent and refuses to remove a same-named
// service unless its project-ID and router-resource labels match.
func (c *Client) RemoveRouterService(ctx context.Context, projectID int64) error {
	_, exists, err := c.InspectRouterService(ctx, projectID)
	if err != nil || !exists {
		return err
	}
	return c.RemoveService(ctx, RouterServiceName(projectID))
}

func routerServiceCreateArgs(opts RouterServiceOpts) []string {
	name := RouterServiceName(opts.ProjectID)
	args := []string{
		"service", "create",
		"--detach=true",
		"--name", name,
		"--with-registry-auth",
	}
	for _, label := range routerResourceLabels(opts.ProjectID, RouterResourceService) {
		args = append(args, "--label", label)
	}
	for _, label := range routerResourceLabels(opts.ProjectID, RouterResourceService) {
		args = append(args, "--container-label", label)
	}
	args = append(args,
		"--replicas", "1",
		"--endpoint-mode", "vip",
		"--network", "name="+MainNetworkName+",alias="+name,
		"--network", "name="+ControlNetworkName+",alias="+name,
		"--mount", "type=volume,source="+RouterStateVolumeName(opts.ProjectID)+",destination="+RouterStatePath,
		"--mount", "type=volume,source="+RouterStaticVolumeName(opts.ProjectID)+",destination="+RouterStaticPath,
		"--secret", routerSecretMount(opts.ControlSecretName, RouterControlSecretTarget),
		"--secret", routerSecretMount(opts.DataSecretName, RouterDataSecretTarget),
		"--user", RouterUser,
		"--read-only",
		"--cap-drop", "ALL",
		"--init",
		"--limit-cpu", DefaultRouterLimitCPU,
		"--limit-memory", DefaultRouterLimitMemory,
		"--limit-pids", "256",
		"--reserve-cpu", DefaultRouterReserveCPU,
		"--reserve-memory", DefaultRouterReserveMemory,
		"--restart-condition", "any",
		"--restart-delay", "2s",
		"--restart-window", "1m",
		"--update-order", "start-first",
		"--update-parallelism", "1",
		"--update-failure-action", "rollback",
		"--rollback-order", "start-first",
		"--stop-grace-period", RouterStopGracePeriod,
		"--health-cmd", fmt.Sprintf("curl --fail --silent http://127.0.0.1:%d/readyz", RouterHealthPort),
		"--health-interval", "5s",
		"--health-timeout", "2s",
		"--health-retries", "3",
		"--health-start-period", "10s",
		"--health-start-interval", "1s",
		// Swarm's service CLI has no --security-opt. setpriv is present in the
		// Debian runtime image and sets PR_SET_NO_NEW_PRIVS before execing the
		// router as the non-root --user above.
		"--entrypoint", "/usr/bin/setpriv",
		opts.Image,
	)
	return append(args, routerCommandArgs(opts)...)
}

func routerCommandArgs(opts RouterServiceOpts) []string {
	args := []string{
		"--no-new-privs",
		"--",
		"/usr/local/bin/cobalt",
		"router",
		"--project-id", strconv.FormatInt(opts.ProjectID, 10),
		"--addr", fmt.Sprintf("0.0.0.0:%d", RouterPublicPort),
		"--health-addr", fmt.Sprintf("127.0.0.1:%d", RouterHealthPort),
		"--state", RouterStateFile,
		"--static-root", RouterStaticPath,
		"--control-token-file", RouterControlSecretPath,
		"--data-token-file", RouterDataSecretPath,
	}
	args = append(args, opts.Args...)
	return append(args, "--shutdown-timeout", RouterShutdownTimeout)
}

func validateRouterServiceOpts(opts RouterServiceOpts) error {
	if opts.ProjectID <= 0 {
		return fmt.Errorf("docker: router service project ID must be positive")
	}
	if strings.TrimSpace(opts.Image) == "" {
		return fmt.Errorf("docker: router service image must not be empty")
	}
	if !isCanonicalRouterSecretName(opts.ProjectID, RouterControlSecret, opts.ControlSecretName) {
		return fmt.Errorf("docker: invalid control secret name for project %d", opts.ProjectID)
	}
	if !isCanonicalRouterSecretName(opts.ProjectID, RouterDataSecret, opts.DataSecretName) {
		return fmt.Errorf("docker: invalid data secret name for project %d", opts.ProjectID)
	}
	return nil
}

func isCanonicalRouterSecretName(projectID int64, kind RouterSecretKind, name string) bool {
	prefix := RouterServiceName(projectID) + "-" + string(kind) + "-v"
	version, ok := strings.CutPrefix(name, prefix)
	if !ok || version == "" {
		return false
	}
	n, err := strconv.ParseInt(version, 10, 64)
	return err == nil && n > 0 && strconv.FormatInt(n, 10) == version
}

func routerSecretMount(source, target string) string {
	return "source=" + source + ",target=" + target + ",uid=65532,gid=65532,mode=0400"
}

func appendSecretUpdate(params []string, current []MountedSecret, target, desiredSource string) []string {
	for _, mounted := range current {
		if mounted.Target != target {
			continue
		}
		if mounted.Source == desiredSource {
			return params
		}
		params = append(params, "--secret-rm", mounted.Source)
		break
	}
	return append(params, "--secret-add", routerSecretMount(desiredSource, target))
}

func serviceImageMatches(actual, desired string) bool {
	return actual == desired || strings.HasPrefix(actual, desired+"@")
}

func equalStringSlices(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func containsFold(values []string, want string) bool {
	for _, value := range values {
		if strings.EqualFold(value, want) {
			return true
		}
	}
	return false
}

func joinCommandArgs(args []string) string {
	quoted := make([]string, len(args))
	for i, arg := range args {
		if arg != "" && !strings.ContainsAny(arg, " \t\r\n'\"") {
			quoted[i] = arg
			continue
		}
		quoted[i] = "'" + strings.ReplaceAll(arg, "'", "'\\''") + "'"
	}
	return strings.Join(quoted, " ")
}
