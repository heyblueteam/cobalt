package main

import (
	"context"
	"errors"
	"reflect"
	"testing"
)

const validControlNetworkInspect = `{"Id":"control-id","Name":"cobalt-control","Driver":"overlay","Scope":"swarm","Attachable":true,"Options":{"encrypted":""},"Labels":{"cobalt.network":"control"}}`

func TestUpgradeHelperBootstrapsControlNetworkAndDaemonAlias(t *testing.T) {
	t.Parallel()

	var captures [][]string
	var streams [][]string
	networkInspects := 0
	h := &upgradeHelper{serviceName: "cobalt_cobalt"}
	h.runDockerCaptureFn = func(_ context.Context, args ...string) (string, error) {
		captures = append(captures, append([]string(nil), args...))
		switch args[0] {
		case "network":
			networkInspects++
			if networkInspects == 1 {
				return "", errors.New("network not found")
			}
			return validControlNetworkInspect, nil
		case "service":
			return `[]`, nil
		default:
			t.Fatalf("unexpected capture command: %v", args)
			return "", nil
		}
	}
	h.runDockerStreamingFn = func(_ context.Context, args ...string) error {
		streams = append(streams, append([]string(nil), args...))
		return nil
	}

	if err := h.ensureStableRouterControlPlane(context.Background()); err != nil {
		t.Fatalf("ensureStableRouterControlPlane: %v", err)
	}

	wantCaptures := [][]string{
		{"network", "inspect", "--format", "{{json .}}", "cobalt-control"},
		{"network", "inspect", "--format", "{{json .}}", "cobalt-control"},
		{"service", "inspect", "cobalt_cobalt", "--format", "{{json .Spec.TaskTemplate.Networks}}"},
	}
	if !reflect.DeepEqual(captures, wantCaptures) {
		t.Errorf("capture commands:\n got: %v\nwant: %v", captures, wantCaptures)
	}
	wantStreams := [][]string{
		{
			"network", "create",
			"--driver", "overlay",
			"--attachable",
			"--opt", "encrypted",
			"--label", "cobalt.network=control",
			"cobalt-control",
		},
		{
			"service", "update",
			"--network-add", "name=cobalt-control,alias=cobalt",
			"cobalt_cobalt",
		},
	}
	if !reflect.DeepEqual(streams, wantStreams) {
		t.Errorf("streaming commands:\n got: %v\nwant: %v", streams, wantStreams)
	}
}

func TestUpgradeHelperControlPlaneEnsureIsIdempotent(t *testing.T) {
	t.Parallel()

	streamCalls := 0
	h := &upgradeHelper{serviceName: "cobalt_cobalt"}
	h.runDockerCaptureFn = func(_ context.Context, args ...string) (string, error) {
		switch args[0] {
		case "network":
			return validControlNetworkInspect, nil
		case "service":
			return `[{"Target":"control-id","Aliases":["cobalt","cobalt_cobalt"]}]`, nil
		default:
			t.Fatalf("unexpected capture command: %v", args)
			return "", nil
		}
	}
	h.runDockerStreamingFn = func(_ context.Context, _ ...string) error {
		streamCalls++
		return nil
	}

	for i := 0; i < 2; i++ {
		if err := h.ensureStableRouterControlPlane(context.Background()); err != nil {
			t.Fatalf("ensureStableRouterControlPlane call %d: %v", i+1, err)
		}
	}
	if streamCalls != 0 {
		t.Errorf("idempotent ensure ran %d mutating Docker commands, want 0", streamCalls)
	}
}

func TestUpgradeHelperReplacesAttachmentMissingDaemonAlias(t *testing.T) {
	t.Parallel()

	var got []string
	h := &upgradeHelper{serviceName: "custom_daemon"}
	h.runDockerCaptureFn = func(_ context.Context, args ...string) (string, error) {
		if args[0] == "network" {
			return validControlNetworkInspect, nil
		}
		return `[{"Target":"control-id","Aliases":["custom_daemon"]}]`, nil
	}
	h.runDockerStreamingFn = func(_ context.Context, args ...string) error {
		got = append([]string(nil), args...)
		return nil
	}

	if err := h.ensureStableRouterControlPlane(context.Background()); err != nil {
		t.Fatalf("ensureStableRouterControlPlane: %v", err)
	}
	want := []string{
		"service", "update",
		"--network-rm", "cobalt-control",
		"--network-add", "name=cobalt-control,alias=cobalt",
		"custom_daemon",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("service update: got %v, want %v", got, want)
	}
}

func TestUpgradeHelperRejectsUnencryptedControlNetwork(t *testing.T) {
	t.Parallel()

	h := &upgradeHelper{serviceName: "cobalt_cobalt"}
	h.runDockerCaptureFn = func(context.Context, ...string) (string, error) {
		return `{"Id":"control-id","Name":"cobalt-control","Driver":"overlay","Scope":"swarm","Attachable":true,"Options":{},"Labels":{"cobalt.network":"control"}}`, nil
	}
	h.runDockerStreamingFn = func(_ context.Context, args ...string) error {
		t.Fatalf("unexpected mutating Docker command: %v", args)
		return nil
	}

	if err := h.ensureStableRouterControlPlane(context.Background()); err == nil {
		t.Fatal("ensureStableRouterControlPlane accepted an unencrypted network")
	}
}
