package routing

import (
	"context"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/heyblueteam/cobalt/internal/routerproto"
	"github.com/heyblueteam/cobalt/internal/server/caddy"
	"github.com/heyblueteam/cobalt/internal/server/docker"
	"github.com/heyblueteam/cobalt/internal/server/store"
	"github.com/heyblueteam/cobalt/internal/storetest"
	"github.com/heyblueteam/cobalt/pkg/cobaltapi"
)

func TestMigrationAgainstRealStoreAndFakeInfrastructure(t *testing.T) {
	db := storetest.OpenDB(t)

	t.Run("renamed HTTP project and legacy retention", func(t *testing.T) {
		project, deployment := seedMigrationProject(t, db, "legacy-name", containerCobaltfile(3000), "renamed.example")
		if err := db.RenameProject(context.Background(), project.ID, "renamed-project"); err != nil {
			t.Fatal(err)
		}
		renamed, err := db.GetProjectByID(context.Background(), project.ID)
		if err != nil {
			t.Fatal(err)
		}
		project = *renamed
		host := routerproto.CanonicalGenerationHost("legacy-name", deployment.Number)
		dockerClient := newFakeDocker()
		dockerClient.services = []docker.ServiceInfo{{
			Name: host, ProjectID: project.ID, DeploymentNumber: deployment.Number, ServiceName: "web",
		}}
		caddyClient := directMigrationCaddy(host, deployment.Number, 3000, "renamed.example")
		stopObserver := startRealRouteObserver(db, project.ID)
		defer stopObserver()
		manager := realStoreMigrationManager(t, db, dockerClient, caddyClient, realStoreProber(db, caddyClient, project.ID))

		if err := manager.MigrateProject(context.Background(), project, []string{"renamed.example"}); err != nil {
			t.Fatalf("MigrateProject: %v", err)
		}
		route, err := db.GetProjectRoute(context.Background(), project.ID)
		if err != nil {
			t.Fatal(err)
		}
		if route.Mode != store.ProjectRouteModeRouter || route.DesiredRevision != 2 || route.ObservedRevision != 2 ||
			route.ActiveTarget.Target.ProjectName != "legacy-name" || route.ActiveTarget.Target.Host != host ||
			route.LegacyTargetIdentity != route.ActiveTarget.Identity {
			t.Fatalf("migrated route=%+v", route)
		}

		deployment2ID, err := db.CreateDeployment(context.Background(), store.Deployment{
			ProjectID: project.ID, Number: 2, Status: cobaltapi.StateSuccess,
		})
		if err != nil {
			t.Fatal(err)
		}
		target2, err := store.NewRouteTarget(routerproto.TargetV1{
			Kind: routerproto.TargetHTTP, ProjectID: project.ID, ProjectName: project.Name,
			DeploymentID: deployment2ID, DeploymentNumber: 2,
			Host: routerproto.CanonicalGenerationHost(project.Name, 2), Port: 3000,
		})
		if err != nil {
			t.Fatal(err)
		}
		transition, err := db.PrepareProjectRouteCandidate(context.Background(), project.ID, deployment2ID, 2, target2)
		if err != nil {
			t.Fatal(err)
		}
		waitRealRoute(t, db, project.ID, func(route *store.ProjectRoute) bool {
			return route.ObservedRevision == transition.PrepareRevision && route.ObservedCandidateReady
		})
		committed, err := db.CommitProjectRoute(context.Background(), project.ID, deployment2ID, transition.PrepareRevision, time.Now().Add(time.Minute).Unix())
		if err != nil {
			t.Fatal(err)
		}
		waitRealRoute(t, db, project.ID, func(route *store.ProjectRoute) bool {
			return route.ObservedRevision == committed.DesiredRevision && route.ObservedActiveDeploymentID != nil &&
				*route.ObservedActiveDeploymentID == deployment2ID
		})
		if err := manager.CleanupDrains(context.Background(), project.ID); err != nil {
			t.Fatal(err)
		}
		if len(dockerClient.removedServices) != 0 || len(dockerClient.removedNetworks) != 0 {
			t.Fatalf("legacy generation was cleaned: services=%v networks=%v", dockerClient.removedServices, dockerClient.removedNetworks)
		}
	})

	t.Run("Caddy Docker and store mismatches refuse before mutation", func(t *testing.T) {
		for _, test := range []struct {
			name       string
			project    string
			caddyPort  int
			servicePID int64
		}{
			{name: "Caddy port disagrees with store", project: "mismatch-port", caddyPort: 4000},
			{name: "Docker service is not project owned", project: "mismatch-owner", caddyPort: 3000, servicePID: 999},
		} {
			t.Run(test.name, func(t *testing.T) {
				name := test.project
				project, deployment := seedMigrationProject(t, db, name, containerCobaltfile(3000), name+".example")
				host := routerproto.CanonicalGenerationHost(name, deployment.Number)
				servicePID := test.servicePID
				if servicePID == 0 {
					servicePID = project.ID
				}
				dockerClient := newFakeDocker()
				dockerClient.services = []docker.ServiceInfo{{
					Name: host, ProjectID: servicePID, DeploymentNumber: deployment.Number, ServiceName: "web",
				}}
				caddyClient := directMigrationCaddy(host, deployment.Number, test.caddyPort, name+".example")
				manager := realStoreMigrationManager(t, db, dockerClient, caddyClient, nil)

				err := manager.MigrateProject(context.Background(), project, []string{name + ".example"})
				if !errors.Is(err, store.ErrRouteConflict) {
					t.Fatalf("MigrateProject error=%v, want route conflict", err)
				}
				if _, err := db.GetProjectRoute(context.Background(), project.ID); !errors.Is(err, store.ErrNotFound) {
					t.Fatalf("mismatch persisted route state: %v", err)
				}
				if dockerClient.mutationCount() != 0 || caddyClient.mutationCount() != 0 {
					t.Fatalf("mismatch mutated infrastructure: docker=%d caddy=%d", dockerClient.mutationCount(), caddyClient.mutationCount())
				}
			})
		}
	})

	t.Run("post-install failure restores exact direct identity and mode", func(t *testing.T) {
		project, deployment := seedMigrationProject(t, db, "restore-source", containerCobaltfile(3000), "restore.example")
		host := routerproto.CanonicalGenerationHost(project.Name, deployment.Number)
		dockerClient := newFakeDocker()
		dockerClient.services = []docker.ServiceInfo{{
			Name: host, ProjectID: project.ID, DeploymentNumber: deployment.Number, ServiceName: "web",
		}}
		caddyClient := directMigrationCaddy(host, deployment.Number, 3000, "restore.example")
		caddyClient.verifyStableErr = errors.New("stable handler did not compile")
		stopObserver := startRealRouteObserver(db, project.ID)
		defer stopObserver()
		manager := realStoreMigrationManager(t, db, dockerClient, caddyClient, realStoreProber(db, caddyClient, project.ID))

		if err := manager.MigrateProject(context.Background(), project, []string{"restore.example"}); err == nil {
			t.Fatal("MigrateProject unexpectedly succeeded")
		}
		route, err := db.GetProjectRoute(context.Background(), project.ID)
		if err != nil {
			t.Fatal(err)
		}
		if route.Mode != store.ProjectRouteModeDirect || route.DesiredRevision != 3 ||
			route.ActiveTarget.Target.Host != host || route.LegacyTargetIdentity != route.ActiveTarget.Identity {
			t.Fatalf("rollback route=%+v", route)
		}
		if caddyClient.handler != "reverse_proxy" || caddyClient.dial != host+":3000" ||
			caddyClient.deploymentMarker != strconv.Itoa(deployment.Number) || caddyClient.restoreCalls != 1 {
			t.Fatalf("direct handler was not exactly restored: %+v", caddyClient)
		}
	})

	t.Run("static direct route refuses without mutation", func(t *testing.T) {
		project, _ := seedMigrationProject(t, db, "static-source", `{"version":"1.0","services":{"web":{"type":"static"}}}`, "static.example")
		dockerClient := newFakeDocker()
		caddyClient := &fakeCaddy{route: true, domains: []string{"static.example"}, handler: "file_server"}
		manager := realStoreMigrationManager(t, db, dockerClient, caddyClient, nil)

		err := manager.MigrateProject(context.Background(), project, []string{"static.example"})
		if !errors.Is(err, store.ErrRouteConflict) {
			t.Fatalf("MigrateProject error=%v, want route conflict", err)
		}
		if _, err := db.GetProjectRoute(context.Background(), project.ID); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("static refusal persisted route state: %v", err)
		}
		if dockerClient.mutationCount() != 0 || caddyClient.mutationCount() != 0 {
			t.Fatalf("static refusal mutated infrastructure: docker=%d caddy=%d", dockerClient.mutationCount(), caddyClient.mutationCount())
		}
	})

	t.Run("none target migrates without public domain", func(t *testing.T) {
		project, _ := seedMigrationProject(t, db, "worker-only", `{"version":"1.0","services":{"worker":{"type":"container","port":9000}}}`, "")
		dockerClient := newFakeDocker()
		caddyClient := &fakeCaddy{}
		stopObserver := startRealRouteObserver(db, project.ID)
		defer stopObserver()
		manager := realStoreMigrationManager(t, db, dockerClient, caddyClient, nil)

		if err := manager.MigrateProject(context.Background(), project, nil); err != nil {
			t.Fatalf("MigrateProject: %v", err)
		}
		route, err := db.GetProjectRoute(context.Background(), project.ID)
		if err != nil || route.Mode != store.ProjectRouteModeRouter || route.ActiveTarget.Target.Kind != routerproto.TargetNone ||
			route.DesiredRevision != 2 || route.ObservedRevision != 2 || caddyClient.route {
			t.Fatalf("none route=%+v caddy_route=%v err=%v", route, caddyClient.route, err)
		}
	})
}

func seedMigrationProject(t *testing.T, db *store.DB, name, resolved, domain string) (store.Project, store.Deployment) {
	t.Helper()
	ctx := context.Background()
	projectID, err := db.CreateProject(ctx, store.Project{Name: name, GithubRepo: "example/" + name, Branch: "main"})
	if err != nil {
		t.Fatal(err)
	}
	deploymentID, err := db.CreateDeployment(ctx, store.Deployment{
		ProjectID: projectID, Number: 1, Status: cobaltapi.StateSuccess,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SetResolvedCobaltfile(ctx, deploymentID, resolved); err != nil {
		t.Fatal(err)
	}
	if domain != "" {
		if err := db.AddDomain(ctx, projectID, domain); err != nil {
			t.Fatal(err)
		}
	}
	project, err := db.GetProjectByID(ctx, projectID)
	if err != nil {
		t.Fatal(err)
	}
	deployment, err := db.GetDeployment(ctx, deploymentID)
	if err != nil {
		t.Fatal(err)
	}
	return *project, *deployment
}

func containerCobaltfile(port int) string {
	return `{"version":"1.0","services":{"web":{"type":"container","port":` + strconv.Itoa(port) + `}}}`
}

func directMigrationCaddy(host string, deploymentNumber, port int, domain string) *fakeCaddy {
	return &fakeCaddy{
		route: true, domains: []string{domain}, upstream: host,
		handler: "reverse_proxy", dial: host + ":" + strconv.Itoa(port),
		deploymentMarker: strconv.Itoa(deploymentNumber),
	}
}

func realStoreMigrationManager(t *testing.T, db *store.DB, dockerClient *fakeDocker, caddyClient *fakeCaddy, prober Prober) *Manager {
	t.Helper()
	tokens := []string{"real-store-control-token", "real-store-data-token"}
	var token int
	return testManagerWithConfig(t, Config{
		DB: db, Docker: dockerClient, Caddy: caddyClient, Prober: prober,
		RouterImage: "cobalt:test", RouterControlURL: "http://cobalt:8090",
		PollInterval: 5 * time.Millisecond, CutoverTimeout: 3 * time.Second,
		DrainTimeout: time.Minute, TokenGenerator: func() (string, error) {
			value := tokens[token]
			token++
			return value, nil
		},
	})
}

func startRealRouteObserver(db *store.DB, projectID int64) func() {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(5 * time.Millisecond)
		defer ticker.Stop()
		for {
			route, err := db.GetProjectRoute(ctx, projectID)
			if err == nil && route.ObservedRevision < route.DesiredRevision {
				observation := store.ProjectRouteObservation{
					BootID: "fake-router-boot", AppliedRevision: route.DesiredRevision,
					CandidateReady: route.CandidateTarget != nil,
				}
				if route.ActiveTarget.Target.Kind != routerproto.TargetNone {
					deploymentID := route.ActiveTarget.Target.DeploymentID
					observation.ActiveDeploymentID = &deploymentID
				}
				drains, _ := db.ListProjectRouteDrains(ctx, projectID)
				for _, drain := range drains {
					observation.Drains = append(observation.Drains, store.ProjectRouteDrainObservation{
						SwitchRevision: drain.SwitchRevision, TargetIdentity: drain.Target.Identity, Complete: true,
					})
				}
				_ = db.AcknowledgeProjectRouteObservation(ctx, projectID, observation)
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}

func realStoreProber(db *store.DB, caddyClient *fakeCaddy, projectID int64) Prober {
	return ProberFunc(func(ctx context.Context, _ string) (ProbeResult, error) {
		caddyClient.mu.Lock()
		stable := caddyClient.upstream
		caddyClient.mu.Unlock()
		if stable != caddy.StableRouterUpstream(projectID) {
			return ProbeResult{StatusCode: 502}, nil
		}
		route, err := db.GetProjectRoute(ctx, projectID)
		if err != nil {
			return ProbeResult{}, err
		}
		deployment := "none"
		if route.ActiveTarget.Target.Kind != routerproto.TargetNone {
			deployment = strconv.Itoa(route.ActiveTarget.Target.DeploymentNumber)
		}
		return ProbeResult{Deployment: deployment, RouteRevision: route.DesiredRevision, StatusCode: 200}, nil
	})
}

func waitRealRoute(t *testing.T, db *store.DB, projectID int64, ready func(*store.ProjectRoute) bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		route, err := db.GetProjectRoute(context.Background(), projectID)
		if err == nil && ready(route) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	route, err := db.GetProjectRoute(context.Background(), projectID)
	t.Fatalf("route did not become ready: route=%+v err=%v", route, err)
}
