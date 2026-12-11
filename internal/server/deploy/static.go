package deploy

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/heyblueteam/cobalt/internal/routerproto"
	"github.com/heyblueteam/cobalt/internal/server/cobaltfile"
	"github.com/heyblueteam/cobalt/internal/server/store"
)

func (o *Orchestrator) stageStaticTarget(
	ctx context.Context,
	project store.Project,
	dep store.Deployment,
	target routerproto.TargetV1,
	cf *cobaltfile.Cobaltfile,
	workspacePath string,
	built []BuiltService,
	envVars map[string]string,
	stdout, stderr io.Writer,
) error {
	if target.Kind != routerproto.TargetStatic {
		staticDir := o.Caddy.StaticSiteDeploymentPath(project.Name, dep.Number)
		_, err := runGenerators(ctx, o.Docker, project, dep, built, envVars, staticDir, stdout, stderr)
		return err
	}

	routerMode, err := o.projectUsesRouter(ctx, project.ID)
	if err != nil {
		return err
	}
	if !routerMode {
		staticDir := o.Caddy.StaticSiteDeploymentPath(project.Name, dep.Number)
		_, err := runGenerators(ctx, o.Docker, project, dep, built, envVars, staticDir, stdout, stderr)
		return err
	}
	if strings.TrimSpace(o.RouterImage) == "" {
		return errors.New("router static staging requires the configured router image")
	}

	if dep.RollbackOf != nil {
		if err := o.Docker.CloneRouterStaticKey(ctx, project.ID, *dep.RollbackOf, dep.ID, o.RouterImage); err != nil {
			return fmt.Errorf("clone rollback static target: %w", err)
		}
		return nil
	}
	if hasGenerator(built) {
		if err := runRouterGenerators(ctx, o.Docker, project, dep, built, envVars, o.RouterImage, stdout, stderr); err != nil {
			return err
		}
		return nil
	}

	web, ok := cf.Services["web"]
	if !ok || web.Type != cobaltfile.TypeStatic {
		return fmt.Errorf("router static target has no static or generator web service")
	}
	if workspacePath == "" {
		return errors.New("router static staging requires a prepared workspace")
	}
	if err := o.stageRouterStaticArchive(ctx, project.ID, dep.ID, workspacePath, web.PublicPath); err != nil {
		return fmt.Errorf("archive publicPath %q: %w", web.PublicPath, err)
	}
	return nil
}

func (o *Orchestrator) projectUsesRouter(ctx context.Context, projectID int64) (bool, error) {
	route, err := o.DB.GetProjectRoute(ctx, projectID)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read project route mode: %w", err)
	}
	return route.Mode == store.ProjectRouteModeRouter, nil
}

func (o *Orchestrator) stageRouterStaticArchive(
	ctx context.Context,
	projectID, deploymentID int64,
	workspacePath, publicPath string,
) error {
	reader, writer := io.Pipe()
	archiveErr := make(chan error, 1)
	go func() {
		err := writeStaticArchive(workspacePath, publicPath, writer)
		_ = writer.CloseWithError(err)
		archiveErr <- err
	}()

	stageErr := o.Docker.StageRouterStaticArchive(ctx, projectID, deploymentID, o.RouterImage, reader)
	_ = reader.CloseWithError(stageErr)
	writeErr := <-archiveErr
	if stageErr != nil {
		return errors.Join(stageErr, writeErr)
	}
	if writeErr != nil {
		return writeErr
	}
	return nil
}

func hasGenerator(built []BuiltService) bool {
	for _, service := range built {
		if service.Service.Type == cobaltfile.TypeGenerator {
			return true
		}
	}
	return false
}

// writeStaticArchive walks publicPath through os.Root so symlink races cannot
// escape the prepared workspace. Only directories and regular files enter the
// stream; ownership and modes are normalized for read-only static serving.
func writeStaticArchive(workspacePath, publicPath string, output io.Writer) error {
	workspace, err := os.OpenRoot(workspacePath)
	if err != nil {
		return fmt.Errorf("open workspace: %w", err)
	}
	defer workspace.Close()

	current := ""
	for _, component := range strings.Split(publicPath, "/") {
		current = filepath.Join(current, component)
		info, err := workspace.Lstat(current)
		if err != nil {
			return fmt.Errorf("inspect publicPath component %q: %w", current, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("publicPath component %q is a symlink", current)
		}
		if !info.IsDir() {
			return fmt.Errorf("publicPath component %q is not a directory", current)
		}
	}

	publicRoot, err := workspace.OpenRoot(filepath.FromSlash(publicPath))
	if err != nil {
		return fmt.Errorf("open publicPath: %w", err)
	}
	defer publicRoot.Close()

	tw := tar.NewWriter(output)
	err = fs.WalkDir(publicRoot.FS(), ".", func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if name == "." {
			return nil
		}
		info, err := publicRoot.Lstat(name)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("static entry %q is a symlink", name)
		}
		if info.IsDir() {
			return tw.WriteHeader(&tar.Header{
				Name: name + "/", Mode: 0o555, Typeflag: tar.TypeDir, ModTime: info.ModTime(),
			})
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("static entry %q is a special file (%s)", name, info.Mode().Type())
		}

		file, err := publicRoot.Open(name)
		if err != nil {
			return err
		}
		openedInfo, statErr := file.Stat()
		currentInfo, lstatErr := publicRoot.Lstat(name)
		if statErr != nil || lstatErr != nil || !openedInfo.Mode().IsRegular() ||
			!currentInfo.Mode().IsRegular() || !os.SameFile(openedInfo, currentInfo) {
			_ = file.Close()
			return fmt.Errorf("static entry %q changed while it was archived", name)
		}
		if err := tw.WriteHeader(&tar.Header{
			Name: name, Mode: 0o444, Size: openedInfo.Size(), Typeflag: tar.TypeReg, ModTime: openedInfo.ModTime(),
		}); err != nil {
			_ = file.Close()
			return err
		}
		_, copyErr := io.CopyN(tw, file, openedInfo.Size())
		closeErr := file.Close()
		return errors.Join(copyErr, closeErr)
	})
	if err != nil {
		// Do not write tar EOF blocks after a rejected entry. The extracting
		// helper must fail and remove its staging directory, not publish a
		// syntactically complete partial archive.
		return err
	}
	return tw.Close()
}
