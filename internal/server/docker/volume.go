package docker

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/heyblueteam/cobalt/internal/routerproto"
)

const (
	routerStaticStageMount = "/cobalt/router-static-stage"
	routerGeneratorOutput  = "/output"

	routerVolumeReleasePoll    = 250 * time.Millisecond
	routerVolumeReleaseTimeout = 2*time.Minute + 10*time.Second
)

const prepareRouterStaticScript = `
key=$1
staging="${key}.staging"
parent=${key%/*}
chown 0:0 .
chmod 0755 .
mkdir -p "$parent"
if [ -e "$key" ]; then
	echo "immutable static key already exists: $key" >&2
	exit 1
fi
rm -rf "$staging"
umask 000
mkdir "$staging"
`

const publishRouterStaticScript = `
key=$1
staging="${key}.staging"
if [ ! -d "$staging" ]; then
	echo "static staging directory does not exist: $staging" >&2
	exit 1
fi
if [ -e "$key" ]; then
	echo "immutable static key already exists: $key" >&2
	exit 1
fi
bad=$(find "$staging" -xdev ! -type d ! -type f -print -quit)
if [ -n "$bad" ]; then
	echo "static output contains a symlink or special file: $bad" >&2
	exit 1
fi
chown -R 0:0 "$staging"
chmod -R a=rX "$staging"
mv "$staging" "$key"
`

const importRouterStaticScript = prepareRouterStaticScript + `
cleanup() { rm -rf "$staging"; }
trap cleanup 0 1 2 15
tar -C "$staging" --no-same-owner --no-same-permissions -xf -
bad=$(find "$staging" -xdev ! -type d ! -type f -print -quit)
if [ -n "$bad" ]; then
	echo "static archive contains a symlink or special file: $bad" >&2
	exit 1
fi
chown -R 0:0 "$staging"
chmod -R a=rX "$staging"
mv "$staging" "$key"
trap - 0 1 2 15
`

const cloneRouterStaticScript = `
source=$1
key=$2
staging="${key}.staging"
parent=${key%/*}
chown 0:0 .
chmod 0755 .
if [ ! -d "$source" ]; then
	echo "source static key does not exist: $source" >&2
	exit 1
fi
mkdir -p "$parent"
if [ -e "$key" ]; then
	echo "immutable static key already exists: $key" >&2
	exit 1
fi
rm -rf "$staging"
mkdir "$staging"
cleanup() { rm -rf "$staging"; }
trap cleanup 0 1 2 15
cp -a "$source/." "$staging/"
bad=$(find "$staging" -xdev ! -type d ! -type f -print -quit)
if [ -n "$bad" ]; then
	echo "source static key contains a symlink or special file: $bad" >&2
	exit 1
fi
chown -R 0:0 "$staging"
chmod -R a=rX "$staging"
mv "$staging" "$key"
trap - 0 1 2 15
`

// VolumeName is the per-project naming convention for docker volumes,
// keyed by project id (per the identity/display rule). Volumes survive
// across deployments — they are user data — so they cannot be tied to a
// deployment number.
//
//	cobalt-volume-{projectID}-{name}
func VolumeName(projectID int64, name string) string {
	return fmt.Sprintf("cobalt-volume-%d-%s", projectID, name)
}

// CreateVolume creates a named docker volume tagged with cobalt's project
// labels. Idempotent: returns nil if the volume already exists.
func (c *Client) CreateVolume(ctx context.Context, projectID int64, projectName, volumeName string) error {
	name := VolumeName(projectID, volumeName)
	exists, err := c.VolumeExists(ctx, name)
	if err != nil {
		return err
	}
	if exists {
		return nil
	}
	args := []string{"volume", "create"}
	for _, l := range projectLabels(projectID, projectName) {
		args = append(args, "--label", l)
	}
	args = append(args, name)
	return c.run(ctx, args...)
}

// VolumeExists reports whether a volume with the given full name is
// already present.
func (c *Client) VolumeExists(ctx context.Context, name string) (bool, error) {
	out, err := c.output(
		ctx,
		"volume", "ls", "--filter", "name=^"+name+"$", "--format", "{{.Name}}",
	)
	if err != nil {
		return false, err
	}
	for _, line := range strings.Split(string(out), "\n") {
		if strings.TrimSpace(line) == name {
			return true, nil
		}
	}
	return false, nil
}

// VolumeInfo is the ownership metadata returned by docker volume inspect.
type VolumeInfo struct {
	Name   string
	Labels map[string]string
}

// InspectVolume reads a named volume without relying on a prefix match.
// exists=false is returned for a missing volume.
func (c *Client) InspectVolume(ctx context.Context, name string) (info VolumeInfo, exists bool, err error) {
	out, err := c.output(ctx, "volume", "inspect", "--format", "{{json .}}", name)
	if err != nil {
		if isNotFound(err) {
			return VolumeInfo{}, false, nil
		}
		return VolumeInfo{}, false, err
	}
	if len(out) == 0 {
		return VolumeInfo{}, false, nil
	}
	if err := json.Unmarshal(out, &info); err != nil {
		return VolumeInfo{}, false, fmt.Errorf("docker: decode volume %s inspect: %w", name, err)
	}
	if info.Name == "" {
		info.Name = name
	}
	return info, true, nil
}

// IsInternalRouterVolume reports whether name is one of this project's exact
// canonical internal router volumes. Existing volumes must also carry the
// expected ownership labels; reserved names remain internal when absent.
func (c *Client) IsInternalRouterVolume(ctx context.Context, projectID int64, name string) (bool, error) {
	var resource RouterResource
	switch name {
	case RouterStateVolumeName(projectID):
		resource = RouterResourceStateVolume
	case RouterStaticVolumeName(projectID):
		resource = RouterResourceStaticVolume
	default:
		return false, nil
	}

	info, exists, err := c.InspectVolume(ctx, name)
	if err != nil {
		return false, err
	}
	if !exists {
		return true, nil
	}
	if err := validateRouterResourceLabels(info.Labels, projectID, resource); err != nil {
		return false, err
	}
	return true, nil
}

// EnsureRouterStateVolume and EnsureRouterStaticVolume create the router's
// persistent mounts. Existing resources must carry the expected project-ID
// ownership label before they are accepted.
func (c *Client) EnsureRouterStateVolume(ctx context.Context, projectID int64) error {
	_, err := c.ensureRouterVolume(ctx, projectID, RouterResourceStateVolume, RouterStateVolumeName(projectID))
	return err
}

func (c *Client) EnsureRouterStaticVolume(ctx context.Context, projectID int64) error {
	_, err := c.ensureRouterVolume(ctx, projectID, RouterResourceStaticVolume, RouterStaticVolumeName(projectID))
	return err
}

func (c *Client) EnsureRouterVolumes(ctx context.Context, projectID int64) error {
	if err := c.EnsureRouterStateVolume(ctx, projectID); err != nil {
		return err
	}
	return c.EnsureRouterStaticVolume(ctx, projectID)
}

func (c *Client) InspectRouterStateVolume(ctx context.Context, projectID int64) (VolumeInfo, bool, error) {
	return c.inspectRouterVolume(ctx, projectID, RouterResourceStateVolume, RouterStateVolumeName(projectID))
}

func (c *Client) InspectRouterStaticVolume(ctx context.Context, projectID int64) (VolumeInfo, bool, error) {
	return c.inspectRouterVolume(ctx, projectID, RouterResourceStaticVolume, RouterStaticVolumeName(projectID))
}

func (c *Client) inspectRouterVolume(ctx context.Context, projectID int64, resource RouterResource, name string) (VolumeInfo, bool, error) {
	info, exists, err := c.InspectVolume(ctx, name)
	if err != nil || !exists {
		return info, exists, err
	}
	if err := validateRouterResourceLabels(info.Labels, projectID, resource); err != nil {
		return VolumeInfo{}, false, err
	}
	return info, true, nil
}

func (c *Client) ensureRouterVolume(ctx context.Context, projectID int64, resource RouterResource, name string) (bool, error) {
	info, exists, err := c.InspectVolume(ctx, name)
	if err != nil {
		return false, err
	}
	if exists {
		return false, validateRouterResourceLabels(info.Labels, projectID, resource)
	}

	args := []string{"volume", "create"}
	for _, label := range routerResourceLabels(projectID, resource) {
		args = append(args, "--label", label)
	}
	args = append(args, name)
	if err := c.run(ctx, args...); err != nil {
		// A concurrent ensure, or a lost successful create response, may leave
		// the correctly labeled volume present. Re-inspect before surfacing the
		// create error so replay converges.
		info, exists, inspectErr := c.InspectVolume(ctx, name)
		if inspectErr == nil && exists && validateRouterResourceLabels(info.Labels, projectID, resource) == nil {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// PrepareRouterVolumes ensures both labeled volumes exist. The state root is
// owned by the non-root router UID/GID; the static root remains root-owned so
// the router can read immutable keys but cannot mutate them. The helper mounts
// only one validated volume at a time, receives no environment or secrets, and
// exits before the service starts.
func (c *Client) PrepareRouterVolumes(ctx context.Context, projectID int64, image string) error {
	if image == "" {
		return fmt.Errorf("docker: router volume preparation image must not be empty")
	}
	volumes := []struct {
		name     string
		resource RouterResource
		owner    string
	}{
		{RouterStateVolumeName(projectID), RouterResourceStateVolume, RouterUser},
		{RouterStaticVolumeName(projectID), RouterResourceStaticVolume, "0:0"},
	}
	for _, volume := range volumes {
		if _, err := c.ensureRouterVolume(ctx, projectID, volume.resource, volume.name); err != nil {
			return err
		}
		if err := c.run(
			ctx,
			"run", "--rm",
			"--user", "0:0",
			"--entrypoint", "/bin/chown",
			"--mount", "type=volume,source="+volume.name+",destination=/volume",
			image,
			volume.owner, "/volume",
		); err != nil {
			return fmt.Errorf("docker: initialize router volume %s: %w", volume.name, err)
		}
	}
	return nil
}

// StageRouterStaticArchive extracts a trusted tar stream into a temporary
// directory in the project's router-static volume, then atomically publishes
// it at the deployment's canonical immutable key. The caller is responsible
// for admitting only regular files and directories into archive.
func (c *Client) StageRouterStaticArchive(ctx context.Context, projectID, deploymentID int64, image string, archive io.Reader) error {
	key, err := validateRouterStaticHelperInput(projectID, deploymentID, image)
	if err != nil {
		return err
	}
	if archive == nil {
		return fmt.Errorf("docker: router static archive must not be nil")
	}
	if err := c.EnsureRouterStaticVolume(ctx, projectID); err != nil {
		return err
	}
	if err := c.runRouterStaticHelper(ctx, projectID, image, archive, importRouterStaticScript, key); err != nil {
		return fmt.Errorf("docker: stage router static key %s: %w", key, err)
	}
	return nil
}

// PrepareRouterStaticStaging creates a clean writable staging subdirectory.
// Generator containers mount only this subpath, never the volume root or an
// active immutable deployment.
func (c *Client) PrepareRouterStaticStaging(ctx context.Context, projectID, deploymentID int64, image string) error {
	key, err := validateRouterStaticHelperInput(projectID, deploymentID, image)
	if err != nil {
		return err
	}
	if err := c.EnsureRouterStaticVolume(ctx, projectID); err != nil {
		return err
	}
	if err := c.runRouterStaticHelper(ctx, projectID, image, nil, prepareRouterStaticScript, key); err != nil {
		return fmt.Errorf("docker: prepare router static key %s: %w", key, err)
	}
	return nil
}

// RunRouterStaticGenerator runs opts with only the deployment staging subpath
// mounted at /output. It deliberately does not mount the router volume root.
func (c *Client) RunRouterStaticGenerator(ctx context.Context, projectID, deploymentID int64, opts RunOpts) error {
	if projectID <= 0 || deploymentID <= 0 {
		return fmt.Errorf("docker: router static project and deployment IDs must be positive")
	}
	if opts.ProjectID != projectID {
		return fmt.Errorf("docker: generator project ID %d does not match router project %d", opts.ProjectID, projectID)
	}
	if opts.ContainerName == "" || strings.TrimSpace(opts.Image) == "" {
		return fmt.Errorf("docker: router static generator container name and image are required")
	}

	args := []string{"run", "--rm", "--name", opts.ContainerName}
	for _, label := range serviceLabels(opts.ProjectID, opts.ProjectName, opts.ServiceName, opts.DeploymentNumber) {
		args = append(args, "--label", label)
	}
	for _, key := range sortedKeys(opts.EnvVars) {
		args = append(args, "--env", key+"="+opts.EnvVars[key])
	}
	for _, network := range opts.Networks {
		args = append(args, "--network", network)
	}
	for _, volume := range opts.Volumes {
		args = append(args, "--mount", fmt.Sprintf("type=volume,source=%s,destination=%s", volume.VolumeName, volume.DestinationPath))
	}
	args = append(args, opts.ExtraParams...)
	stagingKey := routerproto.CanonicalStaticKey(projectID, deploymentID) + ".staging"
	args = append(args,
		"--mount", fmt.Sprintf(
			"type=volume,source=%s,destination=%s,volume-subpath=%s",
			RouterStaticVolumeName(projectID), routerGeneratorOutput, stagingKey,
		),
		"--workdir", routerGeneratorOutput,
	)
	if opts.Stdin != nil {
		args = append(args, "-i")
	}
	if opts.TTY {
		args = append(args, "-t")
	}
	args = append(args, opts.Image)
	args = append(args, opts.Command...)
	return c.runner.Run(ctx, args, opts.Stdin, opts.Stdout, opts.Stderr)
}

// PublishRouterStaticStaging validates generator output, removes write bits,
// assigns root ownership, and atomically renames staging to the canonical key.
func (c *Client) PublishRouterStaticStaging(ctx context.Context, projectID, deploymentID int64, image string) error {
	key, err := validateRouterStaticHelperInput(projectID, deploymentID, image)
	if err != nil {
		return err
	}
	if err := c.EnsureRouterStaticVolume(ctx, projectID); err != nil {
		return err
	}
	if err := c.runRouterStaticHelper(ctx, projectID, image, nil, publishRouterStaticScript, key); err != nil {
		return fmt.Errorf("docker: publish router static key %s: %w", key, err)
	}
	return nil
}

// RemoveRouterStaticStaging is an idempotent best-effort failure cleanup. It
// never removes the immutable canonical key.
func (c *Client) RemoveRouterStaticStaging(ctx context.Context, projectID, deploymentID int64, image string) error {
	key, err := validateRouterStaticHelperInput(projectID, deploymentID, image)
	if err != nil {
		return err
	}
	if _, exists, err := c.InspectRouterStaticVolume(ctx, projectID); err != nil || !exists {
		return err
	}
	script := `key=$1; rm -rf "${key}.staging"`
	if err := c.runRouterStaticHelper(ctx, projectID, image, nil, script, key); err != nil {
		return fmt.Errorf("docker: remove router static staging key %s: %w", key, err)
	}
	return nil
}

// CloneRouterStaticKey copies a prior immutable deployment into a new key for
// rollback without rerunning historical generator code.
func (c *Client) CloneRouterStaticKey(ctx context.Context, projectID, sourceDeploymentID, deploymentID int64, image string) error {
	key, err := validateRouterStaticHelperInput(projectID, deploymentID, image)
	if err != nil {
		return err
	}
	if sourceDeploymentID <= 0 {
		return fmt.Errorf("docker: source router static deployment ID must be positive")
	}
	if err := c.EnsureRouterStaticVolume(ctx, projectID); err != nil {
		return err
	}
	source := routerproto.CanonicalStaticKey(projectID, sourceDeploymentID)
	if err := c.runRouterStaticHelper(ctx, projectID, image, nil, cloneRouterStaticScript, source, key); err != nil {
		return fmt.Errorf("docker: clone router static key %s to %s: %w", source, key, err)
	}
	return nil
}

// RemoveRouterStaticKey removes one exact immutable deployment tree after the
// route store has positively acknowledged that it is no longer referenced.
func (c *Client) RemoveRouterStaticKey(ctx context.Context, projectID, deploymentID int64, image string) error {
	key, err := validateRouterStaticHelperInput(projectID, deploymentID, image)
	if err != nil {
		return err
	}
	if _, exists, err := c.InspectRouterStaticVolume(ctx, projectID); err != nil || !exists {
		return err
	}
	if err := c.runRouterStaticHelper(ctx, projectID, image, nil, `key=$1; rm -rf -- "$key" "${key}.staging"`, key); err != nil {
		return fmt.Errorf("docker: remove router static key %s: %w", key, err)
	}
	return nil
}

func validateRouterStaticHelperInput(projectID, deploymentID int64, image string) (string, error) {
	if projectID <= 0 || deploymentID <= 0 {
		return "", fmt.Errorf("docker: router static project and deployment IDs must be positive")
	}
	if strings.TrimSpace(image) == "" {
		return "", fmt.Errorf("docker: router static helper image must not be empty")
	}
	return routerproto.CanonicalStaticKey(projectID, deploymentID), nil
}

func (c *Client) runRouterStaticHelper(
	ctx context.Context,
	projectID int64,
	image string,
	stdin io.Reader,
	script string,
	scriptArgs ...string,
) error {
	args := []string{"run", "--rm"}
	if stdin != nil {
		args = append(args, "-i")
	}
	args = append(args,
		"--user", "0:0",
		"--entrypoint", "/bin/sh",
		"--mount", "type=volume,source="+RouterStaticVolumeName(projectID)+",destination="+routerStaticStageMount,
		"--workdir", routerStaticStageMount,
		image,
		"-ceu", script,
		"sh",
	)
	args = append(args, scriptArgs...)
	return c.runner.Run(ctx, args, stdin, nil, nil)
}

// RemoveRouterStateVolume and RemoveRouterStaticVolume are idempotent and
// refuse to remove a same-named volume not owned by the expected project.
func (c *Client) RemoveRouterStateVolume(ctx context.Context, projectID int64) error {
	return c.removeRouterVolume(ctx, projectID, RouterResourceStateVolume, RouterStateVolumeName(projectID))
}

func (c *Client) RemoveRouterStaticVolume(ctx context.Context, projectID int64) error {
	return c.removeRouterVolume(ctx, projectID, RouterResourceStaticVolume, RouterStaticVolumeName(projectID))
}

func (c *Client) RemoveRouterVolumes(ctx context.Context, projectID int64) error {
	if err := c.removeRouterVolumeAfterRelease(ctx, projectID, RouterResourceStateVolume, RouterStateVolumeName(projectID)); err != nil {
		return err
	}
	return c.removeRouterVolumeAfterRelease(ctx, projectID, RouterResourceStaticVolume, RouterStaticVolumeName(projectID))
}

func (c *Client) removeRouterVolumeAfterRelease(ctx context.Context, projectID int64, resource RouterResource, name string) error {
	waitCtx, cancel := context.WithTimeout(ctx, routerVolumeReleaseTimeout)
	defer cancel()

	for {
		err := c.removeRouterVolume(waitCtx, projectID, resource, name)
		if err == nil || !isVolumeInUse(err) {
			return err
		}
		select {
		case <-waitCtx.Done():
			return fmt.Errorf("docker: wait for router volume %s mount release (%v): %w", name, err, waitCtx.Err())
		case <-time.After(routerVolumeReleasePoll):
		}
	}
}

func (c *Client) removeRouterVolume(ctx context.Context, projectID int64, resource RouterResource, name string) error {
	info, exists, err := c.InspectVolume(ctx, name)
	if err != nil || !exists {
		return err
	}
	if err := validateRouterResourceLabels(info.Labels, projectID, resource); err != nil {
		return err
	}
	if err := c.run(ctx, "volume", "rm", name); err != nil && !isNotFound(err) {
		return err
	}
	return nil
}

func isVolumeInUse(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "volume is in use")
}

// ListVolumesForProject returns every cobalt-managed volume for a project.
//
// We filter by name prefix (cobalt-volume-{id}-) rather than by the
// `cobalt.project.id` label because volumes created via the docker
// auto-create-on-mount path (pre-P0-#1) carry no labels but do carry
// the right name. The name format is canonical (see VolumeName) and
// the trailing dash + service name segment guarantees no collisions
// between project ids that share a numeric prefix
// (`cobalt-volume-1-` does not match `cobalt-volume-10-data`).
func (c *Client) ListVolumesForProject(ctx context.Context, projectID int64) ([]string, error) {
	prefix := VolumeName(projectID, "")
	args := []string{"volume", "ls", "--filter", "name=" + prefix, "--format", "{{.Name}}"}
	out, err := c.output(ctx, args...)
	if err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, nil
	}
	var vols []string
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		internal, err := c.IsInternalRouterVolume(ctx, projectID, line)
		if err != nil {
			return nil, err
		}
		if internal {
			continue
		}
		vols = append(vols, line)
	}
	return vols, nil
}

// ExportVolume runs `docker run --rm --volume <vol>:/data busybox tar -C /data -cf - .`
// piping the resulting tar stream to w.
func (c *Client) ExportVolume(ctx context.Context, volumeName string, w io.Writer) error {
	args := []string{
		"run", "--rm",
		"--mount", "type=volume,source=" + volumeName + ",destination=/data",
		"busybox",
		"tar", "-C", "/data", "-cf", "-", ".",
	}
	return c.runner.Run(ctx, args, nil, w, nil)
}

// ImportVolume reads a tar stream from r into the named docker volume.
// The volume must already exist.
func (c *Client) ImportVolume(ctx context.Context, volumeName string, r io.Reader) error {
	args := []string{
		"run", "--rm", "-i",
		"--mount", "type=volume,source=" + volumeName + ",destination=/data",
		"busybox",
		"tar", "-C", "/data", "-xf", "-",
	}
	return c.runner.Run(ctx, args, r, nil, nil)
}
