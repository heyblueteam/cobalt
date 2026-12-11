package deploy

import (
	"context"
	"errors"
	"io"
	"slices"
	"sort"
	"testing"

	"github.com/heyblueteam/cobalt/internal/routerproto"
	"github.com/heyblueteam/cobalt/internal/server/docker"
	"github.com/heyblueteam/cobalt/internal/server/store"
)

type fakeCleanupDocker struct {
	services []docker.ServiceInfo
	removed  []string
	listErr  error
}

func (f *fakeCleanupDocker) ListServicesForProject(context.Context, int64) ([]docker.ServiceInfo, error) {
	return f.services, f.listErr
}

func (f *fakeCleanupDocker) RemoveService(_ context.Context, name string) error {
	f.removed = append(f.removed, name)
	return nil
}

func svcs(names ...string) []docker.ServiceInfo {
	out := make([]docker.ServiceInfo, len(names))
	for i, n := range names {
		out[i] = docker.ServiceInfo{Name: n}
	}
	return out
}

type fakeCleanupRouteStore struct {
	route  *store.ProjectRoute
	drains []store.ProjectRouteDrain
	err    error
}

func (f fakeCleanupRouteStore) GetProjectRoute(context.Context, int64) (*store.ProjectRoute, error) {
	if f.err != nil {
		return nil, f.err
	}
	if f.route == nil {
		return nil, store.ErrNotFound
	}
	return f.route, nil
}

func (f fakeCleanupRouteStore) ListProjectRouteDrains(context.Context, int64) ([]store.ProjectRouteDrain, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.drains, nil
}

func cleanupRoute(mode store.ProjectRouteMode) fakeCleanupRouteStore {
	route := &store.ProjectRoute{Mode: mode}
	if mode == store.ProjectRouteModeRouter {
		route.ActiveTarget.Target = routerproto.TargetV1{Kind: routerproto.TargetHTTP}
	}
	return fakeCleanupRouteStore{route: route}
}

func TestCleanupOldServices_RouterModeLeavesAllOldWebForDrainCleanup(t *testing.T) {
	t.Parallel()
	d := &fakeCleanupDocker{services: svcs(
		"api-7-web", "api-7-worker", // current deployment — keep
		"api-6-web",            // routing drain worker owns every old web
		"api-6-worker",         // prior non-web service — reap
		"api-5-web",            // routing drain worker owns every old web
		"api-8-worker",         // a newer generation is never stale
		"cobalt-router-1",      // permanent router — never reap
		"api-malformed-worker", // unknown generation — retain safely
	)}
	cleanupOldServices(context.Background(), quietLog(), d, cleanupRoute(store.ProjectRouteModeRouter),
		store.Project{ID: 1, Name: "api"}, store.Deployment{Number: 7}, io.Discard)

	got := append([]string(nil), d.removed...)
	sort.Strings(got)
	want := []string{"api-6-worker"}
	if len(got) != len(want) {
		t.Fatalf("removed %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("removed %v, want %v", got, want)
		}
	}
}

func TestCleanupOldServices_DirectAndNoRouteKeepOnlyLatestPriorWeb(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name   string
		routes fakeCleanupRouteStore
	}{
		{name: "direct", routes: cleanupRoute(store.ProjectRouteModeDirect)},
		{name: "no route", routes: fakeCleanupRouteStore{}},
	} {
		t.Run(test.name, func(t *testing.T) {
			d := &fakeCleanupDocker{services: svcs(
				"api-7-web", "api-7-worker",
				"api-6-web", "api-6-worker",
				"api-5-web",
			)}
			cleanupOldServices(context.Background(), quietLog(), d, test.routes,
				store.Project{ID: 1, Name: "api"}, store.Deployment{Number: 7}, io.Discard)

			got := append([]string(nil), d.removed...)
			sort.Strings(got)
			want := []string{"api-5-web", "api-6-worker"}
			if len(got) != len(want) {
				t.Fatalf("removed %v, want %v", got, want)
			}
			for i := range want {
				if got[i] != want[i] {
					t.Fatalf("removed %v, want %v", got, want)
				}
			}
		})
	}
}

func TestCleanupOldServices_RouterWithNoHTTPTargetOrDrainReapsInternalWebGenerations(t *testing.T) {
	t.Parallel()
	d := &fakeCleanupDocker{services: svcs("api-7-web", "api-6-web", "api-5-web")}
	routes := fakeCleanupRouteStore{route: &store.ProjectRoute{Mode: store.ProjectRouteModeRouter}}
	cleanupOldServices(context.Background(), quietLog(), d, routes,
		store.Project{ID: 1, Name: "api"}, store.Deployment{Number: 7}, io.Discard)

	got := append([]string(nil), d.removed...)
	sort.Strings(got)
	want := []string{"api-5-web", "api-6-web"}
	if !slices.Equal(got, want) {
		t.Fatalf("removed %v, want %v", got, want)
	}
}

func TestCleanupOldServices_FirstDeploy_NothingToReap(t *testing.T) {
	t.Parallel()
	d := &fakeCleanupDocker{services: svcs("api-1-web", "api-1-worker")}
	cleanupOldServices(context.Background(), quietLog(), d, fakeCleanupRouteStore{},
		store.Project{ID: 1, Name: "api"}, store.Deployment{Number: 1}, io.Discard)
	if len(d.removed) != 0 {
		t.Errorf("first deploy should reap nothing, removed %v", d.removed)
	}
}

func TestCleanupOldServices_HyphenatedProjectName(t *testing.T) {
	t.Parallel()
	d := &fakeCleanupDocker{services: svcs(
		"my-app-7-worker", "my-app-6-worker", "my-app-5-web",
	)}
	cleanupOldServices(context.Background(), quietLog(), d, fakeCleanupRouteStore{},
		store.Project{ID: 1, Name: "my-app"}, store.Deployment{Number: 7}, io.Discard)
	if len(d.removed) != 1 || d.removed[0] != "my-app-6-worker" {
		t.Errorf("removed %v, want [my-app-6-worker]", d.removed)
	}
}

func TestCleanupOldServices_UsesServiceInfoFieldsWhenAvailable(t *testing.T) {
	t.Parallel()
	d := &fakeCleanupDocker{services: []docker.ServiceInfo{
		{Name: "legacy-name", ProjectID: 1, DeploymentNumber: 6, ServiceName: "worker"},
		{Name: "legacy-web-name", ProjectID: 1, DeploymentNumber: 5, ServiceName: "web"},
		{Name: "other-project", ProjectID: 2, DeploymentNumber: 4, ServiceName: "worker"},
		{Name: "cobalt-router-1", ProjectID: 1, DeploymentNumber: 1, ServiceName: "worker"},
	}}
	cleanupOldServices(context.Background(), quietLog(), d, cleanupRoute(store.ProjectRouteModeRouter),
		store.Project{ID: 1, Name: "api"}, store.Deployment{Number: 7}, io.Discard)
	if len(d.removed) != 1 || d.removed[0] != "legacy-name" {
		t.Errorf("removed %v, want [legacy-name]", d.removed)
	}
}

func TestCleanupOldServices_RouteReadFailureRetainsWeb(t *testing.T) {
	t.Parallel()
	d := &fakeCleanupDocker{services: svcs("api-6-web", "api-5-web", "api-6-worker")}
	cleanupOldServices(context.Background(), quietLog(), d,
		fakeCleanupRouteStore{err: errors.New("route store unavailable")},
		store.Project{ID: 1, Name: "api"}, store.Deployment{Number: 7}, io.Discard)

	if len(d.removed) != 1 || d.removed[0] != "api-6-worker" {
		t.Errorf("removed %v, want [api-6-worker]", d.removed)
	}
}
