package main

import (
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/heyblueteam/cobalt/internal/router"
	"github.com/spf13/cobra"
)

func newRouterCmd() *cobra.Command {
	var config router.Config
	var controlURL string
	var controlTokenFile string
	var dataTokenFiles []string
	var pollWait time.Duration

	cmd := &cobra.Command{
		Use:   "router",
		Short: "Run a standalone per-project data-plane router",
		RunE: func(cmd *cobra.Command, _ []string) error {
			controlToken, err := readRouterSecret(controlTokenFile)
			if err != nil {
				return fmt.Errorf("read control token: %w", err)
			}
			dataTokens := make([]string, 0, len(dataTokenFiles))
			for _, path := range dataTokenFiles {
				token, err := readRouterSecret(path)
				if err != nil {
					return fmt.Errorf("read data token %s: %w", path, err)
				}
				dataTokens = append(dataTokens, token)
			}

			control, err := router.NewHTTPControlClient(router.HTTPControlClientConfig{
				BaseURL:   controlURL,
				ProjectID: config.ProjectID,
				Token:     controlToken,
				PollWait:  pollWait,
			})
			if err != nil {
				return err
			}
			config.DataTokens = dataTokens
			config.DesiredState = control
			config.Observe = control.Observe
			config.Log = slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))

			ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGINT, syscall.SIGTERM)
			defer stop()
			return router.Run(ctx, config)
		},
	}

	cmd.Flags().Int64Var(&config.ProjectID, "project-id", 0, "immutable project ID")
	cmd.Flags().StringVar(&config.PublicAddr, "addr", ":8080", "public data-plane listen address")
	cmd.Flags().StringVar(&config.HealthAddr, "health-addr", "127.0.0.1:8081", "loopback health/readiness listen address")
	cmd.Flags().StringVar(&config.StatePath, "state", "/cobalt/router/state.json", "last-known-good state file")
	cmd.Flags().StringVar(&config.StaticRoot, "static-root", "/cobalt/router-static", "root of immutable static deployment keys")
	cmd.Flags().DurationVar(&config.OrdinaryDrainTimeout, "ordinary-drain-timeout", router.DefaultOrdinaryDrainTimeout, "deadline before canceling ordinary requests on an old target")
	cmd.Flags().DurationVar(&config.StreamDrainTimeout, "stream-drain-timeout", router.DefaultStreamDrainTimeout, "hard deadline before canceling streams and WebSockets on an old target")
	cmd.Flags().DurationVar(&config.ShutdownTimeout, "shutdown-timeout", 10*time.Second, "graceful HTTP shutdown deadline")
	cmd.Flags().StringVar(&controlURL, "control-url", "http://cobalt:8090", "private router-control origin")
	cmd.Flags().StringVar(&controlTokenFile, "control-token-file", "/run/secrets/cobalt_router_control_token", "file containing the private control token")
	cmd.Flags().StringSliceVar(&dataTokenFiles, "data-token-file", []string{"/run/secrets/cobalt_router_data_token"}, "file containing an accepted Caddy-to-router token; repeat during rotation")
	cmd.Flags().DurationVar(&pollWait, "control-poll-wait", 25*time.Second, "desired-state long-poll wait")
	_ = cmd.MarkFlagRequired("project-id")
	return cmd
}

func readRouterSecret(path string) (string, error) {
	value, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	secret := strings.TrimSpace(string(value))
	if secret == "" {
		return "", fmt.Errorf("secret file is empty")
	}
	return secret, nil
}
