package main

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/heyblueteam/cobalt/internal/server"
	"github.com/spf13/cobra"
)

func TestServerCommandRouterFlags(t *testing.T) {
	t.Parallel()

	cmd := newServerCmd()
	for _, tc := range []struct {
		name string
		want string
	}{
		{name: "router-control-addr", want: server.DefaultRouterControlAddr},
		{name: "router-control-url", want: server.DefaultRouterControlURL},
		{name: "router-image", want: ""},
	} {
		flag := cmd.Flags().Lookup(tc.name)
		if flag == nil {
			t.Errorf("flag --%s is missing", tc.name)
			continue
		}
		if flag.DefValue != tc.want {
			t.Errorf("--%s default: got %q, want %q", tc.name, flag.DefValue, tc.want)
		}
	}

	imageFlag := cmd.Flags().Lookup("router-image")
	if imageFlag == nil || len(imageFlag.Annotations[cobra.BashCompOneRequiredFlag]) != 0 {
		t.Error("--router-image must remain optional for upgrades from legacy service commands")
	}
}

func TestResolveRouterImageUsesExplicitImage(t *testing.T) {
	t.Parallel()

	called := false
	got, err := resolveRouterImage(
		context.Background(),
		"  ghcr.io/heyblueteam/cobalt:v2  ",
		"cobalt_cobalt",
		func(context.Context, string, ...string) ([]byte, error) {
			called = true
			return nil, errors.New("must not inspect")
		},
	)
	if err != nil {
		t.Fatalf("resolveRouterImage: %v", err)
	}
	if got != "ghcr.io/heyblueteam/cobalt:v2" {
		t.Errorf("image: got %q", got)
	}
	if called {
		t.Error("explicit image unexpectedly inspected the daemon service")
	}
}

func TestResolveRouterImageDerivesFromDaemonService(t *testing.T) {
	t.Parallel()

	var gotName string
	var gotArgs []string
	got, err := resolveRouterImage(
		context.Background(),
		"",
		"custom_daemon",
		func(_ context.Context, name string, args ...string) ([]byte, error) {
			gotName = name
			gotArgs = append([]string(nil), args...)
			return []byte("ghcr.io/heyblueteam/cobalt:v2@sha256:abc123\n"), nil
		},
	)
	if err != nil {
		t.Fatalf("resolveRouterImage: %v", err)
	}
	if got != "ghcr.io/heyblueteam/cobalt:v2@sha256:abc123" {
		t.Errorf("image: got %q", got)
	}
	if gotName != "docker" {
		t.Errorf("command: got %q, want docker", gotName)
	}
	wantArgs := []string{
		"service", "inspect",
		"--format", "{{.Spec.TaskTemplate.ContainerSpec.Image}}",
		"custom_daemon",
	}
	if !reflect.DeepEqual(gotArgs, wantArgs) {
		t.Errorf("args: got %v, want %v", gotArgs, wantArgs)
	}
}

func TestResolveRouterImageRejectsUnsafeInspectOutput(t *testing.T) {
	t.Parallel()

	for _, output := range []string{"", "image:tag\nanother:tag"} {
		output := output
		t.Run(output, func(t *testing.T) {
			t.Parallel()
			_, err := resolveRouterImage(
				context.Background(),
				"",
				"cobalt_cobalt",
				func(context.Context, string, ...string) ([]byte, error) {
					return []byte(output), nil
				},
			)
			if err == nil {
				t.Fatal("resolveRouterImage returned nil error")
			}
		})
	}
}
