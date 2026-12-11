package deploy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/heyblueteam/cobalt/internal/server/cobaltfile"
	"github.com/heyblueteam/cobalt/internal/server/docker"
	"github.com/heyblueteam/cobalt/internal/server/store"
)

// GeneratorRunner is the docker subset runGenerators needs.
type GeneratorRunner interface {
	Run(ctx context.Context, opts docker.RunOpts) error
}

type RouterGeneratorRunner interface {
	PrepareRouterStaticStaging(ctx context.Context, projectID, deploymentID int64, image string) error
	RunRouterStaticGenerator(ctx context.Context, projectID, deploymentID int64, opts docker.RunOpts) error
	PublishRouterStaticStaging(ctx context.Context, projectID, deploymentID int64, image string) error
	RemoveRouterStaticStaging(ctx context.Context, projectID, deploymentID int64, image string) error
}

// runGenerators executes every cobaltfile service of type=generator. Each
// runs as a one-shot container with the deployment's static target dir
// bind-mounted at /output. The generator's command writes to /output;
// after the container exits, files are on the host ready for Caddy's
// file_server to serve via ServeStaticSite.
//
// Returns the static target dir (consumed by the swap step). If multiple
// generators exist, all output to the same /output dir — order isn't
// defined; cobalt.json should declare at most one generator.
func runGenerators(
	ctx context.Context,
	d GeneratorRunner,
	project store.Project,
	dep store.Deployment,
	built []BuiltService,
	envVars map[string]string,
	staticDir string,
	stdout, stderr io.Writer,
) (string, error) {
	createdDir := false

	for _, b := range built {
		if b.Service.Type != cobaltfile.TypeGenerator {
			continue
		}
		if b.Service.Command == "" {
			return "", fmt.Errorf("deploy.runGenerators: %q is type=generator but has no command", b.Name)
		}
		if !createdDir {
			if err := os.MkdirAll(staticDir, 0o755); err != nil {
				return "", fmt.Errorf("deploy.runGenerators: mkdir %s: %w", staticDir, err)
			}
			createdDir = true
		}
		opts := generatorRunOpts(project, dep, b, envVars, stdout, stderr)
		opts.Volumes = []docker.ServiceVolume{
			// Bind-mount the host output dir so generated files survive
			// container exit. We can't use ServiceVolume (named volumes)
			// here — Caddy needs to read directly from the host path.
			{VolumeName: staticDir, DestinationPath: "/output"},
		}
		opts.WorkDir = "/output"
		fmt.Fprintf(stdout, "🛠  running generator %q\n", b.Name)
		t0 := time.Now()
		if err := d.Run(ctx, opts); err != nil {
			return "", fmt.Errorf("deploy.runGenerators %q: %w", b.Name, err)
		}
		fmt.Fprintf(stdout, "✅ generator %q complete (%s)\n", b.Name, time.Since(t0).Round(time.Second))
	}

	if !createdDir {
		return "", nil // no generator declared
	}
	return staticDir, nil
}

// runRouterGenerators writes generator output into an isolated volume subpath,
// then publishes that directory only after every generator succeeds. Failure
// cleanup uses a fresh bounded context so cancellation cannot strand a writable
// staging directory.
func runRouterGenerators(
	ctx context.Context,
	d RouterGeneratorRunner,
	project store.Project,
	dep store.Deployment,
	built []BuiltService,
	envVars map[string]string,
	helperImage string,
	stdout, stderr io.Writer,
) (err error) {
	if err := d.PrepareRouterStaticStaging(ctx, project.ID, dep.ID, helperImage); err != nil {
		return fmt.Errorf("deploy.runRouterGenerators: prepare output: %w", err)
	}
	published := false
	defer func() {
		if published {
			return
		}
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if cleanupErr := d.RemoveRouterStaticStaging(cleanupCtx, project.ID, dep.ID, helperImage); cleanupErr != nil {
			err = errors.Join(err, fmt.Errorf("cleanup router generator output: %w", cleanupErr))
		}
	}()

	ran := false
	for _, b := range built {
		if b.Service.Type != cobaltfile.TypeGenerator {
			continue
		}
		ran = true
		if b.Service.Command == "" {
			return fmt.Errorf("deploy.runRouterGenerators: %q is type=generator but has no command", b.Name)
		}
		opts := generatorRunOpts(project, dep, b, envVars, stdout, stderr)
		fmt.Fprintf(stdout, "🛠  running generator %q\n", b.Name)
		t0 := time.Now()
		if err := d.RunRouterStaticGenerator(ctx, project.ID, dep.ID, opts); err != nil {
			return fmt.Errorf("deploy.runRouterGenerators %q: %w", b.Name, err)
		}
		fmt.Fprintf(stdout, "✅ generator %q complete (%s)\n", b.Name, time.Since(t0).Round(time.Second))
	}
	if !ran {
		return errors.New("deploy.runRouterGenerators: no generator declared")
	}
	if err := d.PublishRouterStaticStaging(ctx, project.ID, dep.ID, helperImage); err != nil {
		return fmt.Errorf("deploy.runRouterGenerators: publish output: %w", err)
	}
	published = true
	return nil
}

func generatorRunOpts(
	project store.Project,
	dep store.Deployment,
	b BuiltService,
	envVars map[string]string,
	stdout, stderr io.Writer,
) docker.RunOpts {
	return docker.RunOpts{
		ProjectID:        project.ID,
		ProjectName:      project.Name,
		ServiceName:      b.Name,
		DeploymentNumber: dep.Number,
		ContainerName:    docker.ServiceName(project.Name, dep.Number, b.Name) + "-gen",
		Image:            b.ImageTag,
		Command:          []string{"sh", "-c", b.Service.Command},
		EnvVars:          envVars,
		Networks:         []string{MainNetworkName},
		ExtraParams:      docker.SplitParams(b.Service.ExtraRunParams),
		Stdout:           stdout,
		Stderr:           stderr,
	}
}
