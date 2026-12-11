//go:build integration

package integration

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

type GitFixture struct {
	BarePath        string
	CommitA         string
	CommitB         string
	CommitC         string
	Unready         string
	StaticA         string
	StaticBroken    string
	StaticB         string
	GeneratorA      string
	GeneratorBroken string
	GeneratorB      string
}

const (
	staticACobaltfile         = `{"version":"1.0","name":"router-app","services":{"web":{"type":"static","publicPath":"site"}}}`
	staticBrokenCobaltfile    = `{"version":"1.0","name":"router-app","services":{"web":{"type":"static","publicPath":"missing"}}}`
	staticBCobaltfile         = staticACobaltfile
	generatorACobaltfile      = `{"version":"1.0","name":"router-app","services":{"web":{"type":"generator","image":"alpine:3.22","command":"echo 'generator-A immutable body' > index.html && echo 'generator-A asset' > asset.txt"}}}`
	generatorBrokenCobaltfile = `{"version":"1.0","name":"router-app","services":{"web":{"type":"generator","image":"alpine:3.22","command":"echo 'partial generator output' > index.html; exit 17"}}}`
	generatorBCobaltfile      = `{"version":"1.0","name":"router-app","services":{"web":{"type":"generator","image":"alpine:3.22","command":"echo 'generator-B immutable body' > index.html && echo 'generator-B asset' > asset.txt"}}}`
)

func FixturePath(name string) (string, error) {
	root, err := repositoryRoot()
	if err != nil {
		return "", err
	}
	path := filepath.Join(root, "testdata", "fixtures", name)
	if _, err := os.Stat(path); err != nil {
		return "", fmt.Errorf("fixture %q: %w", name, err)
	}
	return path, nil
}

// CreateGitFixture materializes a deterministic repository and a temporary
// bare origin visible at the same /cobalt/data path inside the daemon.
func CreateGitFixture(ctx context.Context, dataDir string) (*GitFixture, error) {
	source, err := FixturePath("router-app")
	if err != nil {
		return nil, err
	}
	work := filepath.Join(dataDir, "fixture-work")
	if err := copyTree(source, work); err != nil {
		return nil, fmt.Errorf("copy router-app fixture: %w", err)
	}
	if err := git(ctx, work, nil, "init", "--initial-branch=main"); err != nil {
		return nil, err
	}
	if err := git(ctx, work, nil, "config", "user.name", "Cobalt Integration"); err != nil {
		return nil, err
	}
	if err := git(ctx, work, nil, "config", "user.email", "integration@cobalt.invalid"); err != nil {
		return nil, err
	}

	fixture := &GitFixture{}
	if fixture.CommitA, err = commitFixture(ctx, work, "A", "A", true, 0); err != nil {
		return nil, err
	}
	if fixture.CommitB, err = commitFixture(ctx, work, "B", "B", true, 1); err != nil {
		return nil, err
	}
	if fixture.CommitC, err = commitFixture(ctx, work, "C", "C", true, 2); err != nil {
		return nil, err
	}
	if fixture.Unready, err = commitFixture(ctx, work, "unready", "unready", false, 3); err != nil {
		return nil, err
	}
	if fixture.StaticA, err = commitFixtureFiles(ctx, work, "static-A", 4, map[string]string{
		"cobalt.json":     staticACobaltfile + "\n",
		"site/index.html": "static-A immutable body\n",
		"site/asset.txt":  "static-A asset\n",
	}); err != nil {
		return nil, err
	}
	if fixture.StaticBroken, err = commitFixtureFiles(ctx, work, "static-broken", 5, map[string]string{
		"cobalt.json": staticBrokenCobaltfile + "\n",
	}); err != nil {
		return nil, err
	}
	if fixture.StaticB, err = commitFixtureFiles(ctx, work, "static-B", 6, map[string]string{
		"cobalt.json":     staticBCobaltfile + "\n",
		"site/index.html": "static-B immutable body\n",
		"site/asset.txt":  "static-B asset\n",
	}); err != nil {
		return nil, err
	}
	if fixture.GeneratorA, err = commitFixtureFiles(ctx, work, "generator-A", 7, map[string]string{
		"cobalt.json": generatorACobaltfile + "\n",
	}); err != nil {
		return nil, err
	}
	if fixture.GeneratorBroken, err = commitFixtureFiles(ctx, work, "generator-broken", 8, map[string]string{
		"cobalt.json": generatorBrokenCobaltfile + "\n",
	}); err != nil {
		return nil, err
	}
	if fixture.GeneratorB, err = commitFixtureFiles(ctx, work, "generator-B", 9, map[string]string{
		"cobalt.json": generatorBCobaltfile + "\n",
	}); err != nil {
		return nil, err
	}

	bareDir := filepath.Join(dataDir, "git")
	if err := os.MkdirAll(bareDir, 0o755); err != nil {
		return nil, fmt.Errorf("create bare fixture parent: %w", err)
	}
	fixture.BarePath = filepath.Join(bareDir, "router-app.git")
	if err := git(ctx, "", nil, "clone", "--bare", work, fixture.BarePath); err != nil {
		return nil, err
	}
	if err := git(ctx, "", nil, "--git-dir", fixture.BarePath, "update-server-info"); err != nil {
		return nil, err
	}
	return fixture, nil
}

func commitFixture(ctx context.Context, dir, tag, identity string, ready bool, index int) (string, error) {
	if err := os.WriteFile(filepath.Join(dir, "identity.txt"), []byte(identity+"\n"), 0o644); err != nil {
		return "", err
	}
	readyValue := "false\n"
	if ready {
		readyValue = "true\n"
	}
	if err := os.WriteFile(filepath.Join(dir, "ready.txt"), []byte(readyValue), 0o644); err != nil {
		return "", err
	}
	return commitStagedFixture(ctx, dir, tag, index)
}

func commitFixtureFiles(ctx context.Context, dir, tag string, index int, files map[string]string) (string, error) {
	for name, contents := range files {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return "", err
		}
		if err := os.WriteFile(path, []byte(contents), 0o644); err != nil {
			return "", err
		}
	}
	return commitStagedFixture(ctx, dir, tag, index)
}

func commitStagedFixture(ctx context.Context, dir, tag string, index int) (string, error) {
	if err := git(ctx, dir, nil, "add", "."); err != nil {
		return "", err
	}
	stamp := time.Date(2020, time.January, 1, 0, index, 0, 0, time.UTC).Format(time.RFC3339)
	env := []string{
		"GIT_AUTHOR_DATE=" + stamp,
		"GIT_COMMITTER_DATE=" + stamp,
	}
	if err := git(ctx, dir, env, "commit", "--no-gpg-sign", "-m", "router fixture "+tag); err != nil {
		return "", err
	}
	sha, err := gitOutput(ctx, dir, nil, "rev-parse", "HEAD")
	if err != nil {
		return "", err
	}
	sha = strings.TrimSpace(sha)
	if err := git(ctx, dir, nil, "tag", tag, sha); err != nil {
		return "", err
	}
	return sha, nil
}

func git(ctx context.Context, dir string, extraEnv []string, args ...string) error {
	_, err := gitOutput(ctx, dir, extraEnv, args...)
	return err
}

func gitOutput(ctx context.Context, dir string, extraEnv []string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), extraEnv...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

func copyTree(source, destination string) error {
	return filepath.WalkDir(source, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(source, path)
		if err != nil {
			return err
		}
		target := filepath.Join(destination, rel)
		if entry.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		in, err := os.Open(path)
		if err != nil {
			return err
		}
		out, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, info.Mode().Perm())
		if err != nil {
			in.Close()
			return err
		}
		_, copyErr := io.Copy(out, in)
		inErr := in.Close()
		closeErr := out.Close()
		if copyErr != nil {
			return copyErr
		}
		if inErr != nil {
			return inErr
		}
		return closeErr
	})
}
