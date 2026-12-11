package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"

	"github.com/heyblueteam/cobalt/internal/server"
	"github.com/spf13/cobra"
)

func newServerCmd() *cobra.Command {
	var cfg server.Config

	cmd := &cobra.Command{
		Use:   "server",
		Short: "Run the cobalt daemon",
		Long: `Starts the cobalt HTTP API server.

This is the daemon side of cobalt. It is normally started by Docker (or systemd)
on a host where cobalt manages deployments. End users interact via other
subcommands of the same binary, not by running 'cobalt server' directly.`,
		RunE: func(c *cobra.Command, _ []string) error {
			ctx, stop := signal.NotifyContext(c.Context(), syscall.SIGINT, syscall.SIGTERM)
			defer stop()
			var err error
			cfg.RouterImage, err = resolveRouterImage(ctx, cfg.RouterImage, daemonSwarmServiceName(), execCommandOutput)
			if err != nil {
				return err
			}
			cfg.Version = version
			return server.Run(ctx, cfg)
		},
	}

	cmd.Flags().StringVar(&cfg.Addr, "addr", ":80", "HTTP listen address")
	cmd.Flags().StringVar(&cfg.RouterControlAddr, "router-control-addr", server.DefaultRouterControlAddr, "private router-control listen address")
	cmd.Flags().StringVar(&cfg.RouterControlURL, "router-control-url", server.DefaultRouterControlURL, "private router-control origin passed to router tasks")
	cmd.Flags().StringVar(&cfg.RouterImage, "router-image", "", "image reference for dynamically-created router services (empty = derive from daemon Swarm service)")
	cmd.Flags().StringVar(&cfg.RqliteURL, "rqlite-url", "http://localhost:4001", "rqlite node URL")
	cmd.Flags().StringVar(&cfg.RqlitedPath, "rqlited-path", "", "path to rqlited binary (empty = look in PATH; set to 'none' to disable sidecar)")
	cmd.Flags().StringVar(&cfg.DataDir, "data-dir", "/cobalt/data", "directory for project state (BuildKit cache, deploy logs, workspaces)")
	cmd.Flags().StringVar(&cfg.CaddySocket, "caddy-socket", "", "Caddy admin unix socket path (empty = default /cobalt/caddy-socket/caddy.sock)")
	cmd.Flags().StringVar(&cfg.PublicHost, "public-host", "", "daemon's public hostname for manifest URLs (empty = use request Host header)")
	cmd.Flags().StringVar(&cfg.EncryptionKeyPath, "encryption-key", "", "path to the 32-byte AES key for env-var encryption at rest (empty = /run/secrets/cobalt_encryption_key)")
	cmd.Flags().IntVar(&cfg.ImageRetention, "image-retention", 10, "keep the last N successful deployment images per project for rollback (0 = only active)")

	return cmd
}

type commandOutputFunc func(context.Context, string, ...string) ([]byte, error)

func resolveRouterImage(
	ctx context.Context,
	explicitImage string,
	serviceName string,
	output commandOutputFunc,
) (string, error) {
	if image := strings.TrimSpace(explicitImage); image != "" {
		return image, nil
	}
	if strings.TrimSpace(serviceName) == "" {
		return "", fmt.Errorf("derive router image: empty daemon Swarm service name")
	}

	out, err := output(
		ctx,
		"docker",
		"service", "inspect",
		"--format", "{{.Spec.TaskTemplate.ContainerSpec.Image}}",
		serviceName,
	)
	if err != nil {
		return "", fmt.Errorf("derive router image from Swarm service %s: %w", serviceName, err)
	}
	image := strings.TrimSpace(string(out))
	if image == "" || strings.ContainsAny(image, " \t\r\n") {
		return "", fmt.Errorf("derive router image from Swarm service %s: invalid image %q", serviceName, image)
	}
	return image, nil
}

func daemonSwarmServiceName() string {
	if name := strings.TrimSpace(os.Getenv("COBALT_SWARM_SERVICE_NAME")); name != "" {
		return name
	}
	return "cobalt_cobalt"
}

func execCommandOutput(ctx context.Context, name string, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, name, args...).Output()
}
