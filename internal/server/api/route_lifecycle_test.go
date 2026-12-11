package api

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/heyblueteam/cobalt/internal/routerproto"
	"github.com/heyblueteam/cobalt/internal/server/deploy"
	"github.com/heyblueteam/cobalt/internal/server/routing"
	"github.com/heyblueteam/cobalt/internal/server/store"
	"github.com/heyblueteam/cobalt/pkg/cobaltapi"
)

type fakeRoutingLifecycle struct {
	status         routing.RouteStatus
	statusErr      error
	migrate        func(context.Context, store.Project, []string) error
	reconcile      func(context.Context, store.Project) error
	delete         func(context.Context, store.Project) error
	migrateCalls   int
	reconcileCalls int
	deleteCalls    int
}

func (f *fakeRoutingLifecycle) RouteStatus(context.Context, int64) (routing.RouteStatus, error) {
	return f.status, f.statusErr
}

func (f *fakeRoutingLifecycle) MigrateProject(ctx context.Context, project store.Project, domains []string) error {
	f.migrateCalls++
	if f.migrate != nil {
		return f.migrate(ctx, project, domains)
	}
	return nil
}

func (f *fakeRoutingLifecycle) ReconcileProject(ctx context.Context, project store.Project) error {
	f.reconcileCalls++
	if f.reconcile != nil {
		return f.reconcile(ctx, project)
	}
	return nil
}

func (f *fakeRoutingLifecycle) DeleteProjectResources(ctx context.Context, project store.Project) error {
	f.deleteCalls++
	if f.delete != nil {
		return f.delete(ctx, project)
	}
	return nil
}

func newEnvWithRouting(t *testing.T, lifecycle RoutingLifecycle, dataDir string) *testEnv {
	t.Helper()
	db := openTestDB(t)
	queue := deploy.NewQueue(db)
	mux := http.NewServeMux()
	handler := &Handler{
		DB:      db,
		Queue:   queue,
		Log:     slog.New(slog.NewTextHandler(io.Discard, nil)),
		DataDir: dataDir,
		Routing: lifecycle,
	}
	handler.Register(mux)
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return &testEnv{t: t, srv: server, db: db, queue: queue, client: server.Client(), dataDir: dataDir}
}

func TestProjectRouteStatusSerializesNoSecrets(t *testing.T) {
	bootID := "router-boot"
	candidate := routerproto.TargetV1{
		Kind: routerproto.TargetStatic, ProjectID: 1, ProjectName: "api",
		DeploymentID: 12, DeploymentNumber: 2, StaticKey: routerproto.CanonicalStaticKey(1, 12),
	}
	lifecycle := &fakeRoutingLifecycle{status: routing.RouteStatus{
		ProjectID: 1, Mode: store.ProjectRouteModeRouter,
		DesiredRevision: 3, ObservedRevision: 2,
		ActiveTarget:    routerproto.TargetV1{Kind: routerproto.TargetNone},
		CandidateTarget: &candidate,
		ObservedBootID:  &bootID,
		RouterService:   routing.RouterServiceStatus{Exists: true, ID: "service-id", VIP: "10.0.0.2/24", Image: "cobalt:router"},
		Upstream:        "cobalt-router-1:8080",
		Drains: []routing.DrainStatus{{
			SwitchRevision: 2, Target: candidate, State: store.ProjectRouteDrainDraining,
			OrdinaryInflight: 1, StreamInflight: 2,
		}},
	}}
	e := newEnvWithRouting(t, lifecycle, "")
	setupProject(t, e, "api")

	resp := e.do(http.MethodGet, "/api/projects/api/route", nil)
	mustStatus(t, resp, http.StatusOK)
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	body := string(raw)
	for _, secretField := range []string{"controlToken", "dataToken", "control_token", "data_token"} {
		if strings.Contains(body, secretField) {
			t.Fatalf("route status serialized secret field %q: %s", secretField, body)
		}
	}
	if !strings.Contains(body, `"candidate"`) || !strings.Contains(body, `"drains"`) || !strings.Contains(body, `"routerService"`) {
		t.Fatalf("route status missing diagnostics: %s", body)
	}
}

func TestMigrateProjectRouteDelegatesWithoutCallerIdentity(t *testing.T) {
	lifecycle := &fakeRoutingLifecycle{}
	e := newEnvWithRouting(t, lifecycle, "")
	setupProject(t, e, "api")
	project, err := e.db.GetProjectByName(context.Background(), "api")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.db.AddDomain(context.Background(), project.ID, "api.example.com"); err != nil {
		t.Fatal(err)
	}
	lifecycle.migrate = func(_ context.Context, gotProject store.Project, domains []string) error {
		if gotProject.ID != project.ID || gotProject.Name != project.Name {
			t.Errorf("migration project = %+v, want %+v", gotProject, *project)
		}
		if len(domains) != 1 || domains[0] != "api.example.com" {
			t.Errorf("migration domains = %v", domains)
		}
		lifecycle.status = routing.RouteStatus{
			ProjectID: project.ID, Mode: store.ProjectRouteModeRouter,
			DesiredRevision: 2, ActiveTarget: routerproto.TargetV1{Kind: routerproto.TargetNone},
		}
		return nil
	}

	resp := e.do(http.MethodPost, "/api/projects/api/route/migrate", map[string]any{
		"target": map[string]any{"host": "attacker.internal", "projectId": 999},
	})
	mustStatus(t, resp, http.StatusOK)
	status := decode[cobaltapi.RouteStatus](t, resp)
	if lifecycle.migrateCalls != 1 || status.DesiredRevision != 2 {
		t.Fatalf("migration calls=%d status=%+v", lifecycle.migrateCalls, status)
	}
}

func TestDomainMutationsReconcileRoutingAfterDatabaseWrite(t *testing.T) {
	lifecycle := &fakeRoutingLifecycle{}
	e := newEnvWithRouting(t, lifecycle, "")
	setupProject(t, e, "api")
	project, err := e.db.GetProjectByName(context.Background(), "api")
	if err != nil {
		t.Fatal(err)
	}

	wantDomains := [][]string{{"api.example.com"}, {}}
	lifecycle.reconcile = func(ctx context.Context, got store.Project) error {
		domains, err := e.db.ListPrimaryDomainsForProject(ctx, got.ID)
		if err != nil {
			return err
		}
		want := wantDomains[lifecycle.reconcileCalls-1]
		if strings.Join(domains, ",") != strings.Join(want, ",") {
			t.Errorf("reconcile %d saw domains %v, want %v", lifecycle.reconcileCalls, domains, want)
		}
		return nil
	}

	resp := e.do(http.MethodPost, "/api/projects/api/domains", cobaltapi.DomainAddRequest{Name: "api.example.com"})
	mustStatus(t, resp, http.StatusCreated)
	resp.Body.Close()
	resp = e.do(http.MethodDelete, "/api/projects/api/domains/api.example.com", nil)
	mustStatus(t, resp, http.StatusNoContent)
	resp.Body.Close()
	if lifecycle.reconcileCalls != 2 || project.ID <= 0 {
		t.Fatalf("routing reconcile calls = %d", lifecycle.reconcileCalls)
	}
}

func TestDomainMutationReportsReconcileFailureWithoutRollback(t *testing.T) {
	lifecycle := &fakeRoutingLifecycle{reconcile: func(context.Context, store.Project) error {
		return errors.New("router unavailable")
	}}
	e := newEnvWithRouting(t, lifecycle, "")
	setupProject(t, e, "api")

	resp := e.do(http.MethodPost, "/api/projects/api/domains", cobaltapi.DomainAddRequest{Name: "api.example.com"})
	mustStatus(t, resp, http.StatusInternalServerError)
	resp.Body.Close()
	project, err := e.db.GetProjectByName(context.Background(), "api")
	if err != nil {
		t.Fatal(err)
	}
	domains, err := e.db.ListPrimaryDomainsForProject(context.Background(), project.ID)
	if err != nil || len(domains) != 1 || domains[0] != "api.example.com" {
		t.Fatalf("persisted domains = %v, err = %v", domains, err)
	}
}

func TestDeleteProjectRemovesRouteResourcesBeforeDatabaseRow(t *testing.T) {
	lifecycle := &fakeRoutingLifecycle{}
	e := newEnvWithRouting(t, lifecycle, "")
	setupProject(t, e, "api")
	project, err := e.db.GetProjectByName(context.Background(), "api")
	if err != nil {
		t.Fatal(err)
	}
	lifecycle.delete = func(ctx context.Context, got store.Project) error {
		if got.ID != project.ID {
			t.Errorf("delete project ID = %d, want %d", got.ID, project.ID)
		}
		if _, err := e.db.GetProjectByID(ctx, got.ID); err != nil {
			t.Errorf("project row deleted before route resources: %v", err)
		}
		return nil
	}

	resp := e.do(http.MethodDelete, "/api/projects/api", nil)
	mustStatus(t, resp, http.StatusNoContent)
	resp.Body.Close()
	if lifecycle.deleteCalls != 1 {
		t.Fatalf("DeleteProjectResources calls = %d", lifecycle.deleteCalls)
	}
	if _, err := e.db.GetProjectByID(context.Background(), project.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("project row still present: %v", err)
	}
}

func TestDeleteProjectKeepsDatabaseRowWhenResourceDeletionFails(t *testing.T) {
	lifecycle := &fakeRoutingLifecycle{delete: func(context.Context, store.Project) error {
		return errors.New("caddy unavailable")
	}}
	e := newEnvWithRouting(t, lifecycle, "")
	setupProject(t, e, "api")
	project, err := e.db.GetProjectByName(context.Background(), "api")
	if err != nil {
		t.Fatal(err)
	}

	resp := e.do(http.MethodDelete, "/api/projects/api", nil)
	mustStatus(t, resp, http.StatusInternalServerError)
	resp.Body.Close()
	if _, err := e.db.GetProjectByID(context.Background(), project.ID); err != nil {
		t.Fatalf("project row removed after failed resource deletion: %v", err)
	}
}

func TestRenameProjectBlocksCandidateTransition(t *testing.T) {
	candidate := routerproto.TargetV1{Kind: routerproto.TargetNone}
	lifecycle := &fakeRoutingLifecycle{status: routing.RouteStatus{CandidateTarget: &candidate}}
	e := newEnvWithRouting(t, lifecycle, "")
	setupProject(t, e, "api")

	resp := e.do(http.MethodPatch, "/api/projects/api", cobaltapi.ProjectRenameRequest{Name: "renamed"})
	mustStatus(t, resp, http.StatusConflict)
	resp.Body.Close()
	if _, err := e.db.GetProjectByName(context.Background(), "api"); err != nil {
		t.Fatalf("project renamed during transition: %v", err)
	}
}

func TestRenameProjectBlocksActiveDeploymentBeforeRoutePrepare(t *testing.T) {
	e := newEnvWithRouting(t, &fakeRoutingLifecycle{}, "")
	setupProject(t, e, "api")
	project, err := e.db.GetProjectByName(context.Background(), "api")
	if err != nil {
		t.Fatal(err)
	}
	deploymentID, err := e.db.CreateDeployment(context.Background(), store.Deployment{
		ProjectID: project.ID,
		Number:    1,
		Status:    cobaltapi.StateQueued,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.db.SetDeploymentStatus(context.Background(), deploymentID, cobaltapi.StateBuilding); err != nil {
		t.Fatal(err)
	}

	resp := e.do(http.MethodPatch, "/api/projects/api", cobaltapi.ProjectRenameRequest{Name: "renamed"})
	mustStatus(t, resp, http.StatusConflict)
	resp.Body.Close()
	if _, err := e.db.GetProjectByName(context.Background(), "api"); err != nil {
		t.Fatalf("project renamed during active deployment: %v", err)
	}
}

func TestRenameProjectMovesNameKeyedPathsAndPreservesRouteTarget(t *testing.T) {
	dataDir := t.TempDir()
	active := routerproto.TargetV1{
		Kind: routerproto.TargetHTTP, ProjectID: 1, ProjectName: "api",
		DeploymentID: 9, DeploymentNumber: 3, Host: "api-3-web", Port: 8080,
	}
	lifecycle := &fakeRoutingLifecycle{status: routing.RouteStatus{
		ProjectID: 1, Mode: store.ProjectRouteModeRouter, DesiredRevision: 4,
		ObservedRevision: 4, ActiveTarget: active,
	}}
	e := newEnvWithRouting(t, lifecycle, dataDir)
	setupProject(t, e, "api")
	project, err := e.db.GetProjectByName(context.Background(), "api")
	if err != nil {
		t.Fatal(err)
	}
	lifecycle.status.ProjectID = project.ID
	lifecycle.status.ActiveTarget.ProjectID = project.ID

	oldProjectDir := filepath.Join(dataDir, "projects", "api")
	oldLogDir := filepath.Join(dataDir, "logs", "deployments", "api")
	for _, path := range []string{oldProjectDir, oldLogDir} {
		if err := os.MkdirAll(path, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(path, "marker"), []byte("kept"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	resp := e.do(http.MethodPatch, "/api/projects/api", cobaltapi.ProjectRenameRequest{Name: "renamed"})
	mustStatus(t, resp, http.StatusOK)
	resp.Body.Close()
	for _, path := range []string{
		filepath.Join(dataDir, "projects", "renamed", "marker"),
		filepath.Join(dataDir, "logs", "deployments", "renamed", "marker"),
	} {
		if raw, err := os.ReadFile(path); err != nil || string(raw) != "kept" {
			t.Errorf("moved path %s: raw=%q err=%v", path, raw, err)
		}
	}
	for _, path := range []string{oldProjectDir, oldLogDir} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("old path still exists: %s", path)
		}
	}

	resp = e.do(http.MethodGet, "/api/projects/renamed/route", nil)
	mustStatus(t, resp, http.StatusOK)
	status := decode[cobaltapi.RouteStatus](t, resp)
	if status.Active.ProjectName != "api" || status.Active.Host != "api-3-web" {
		t.Fatalf("rename rewrote generation target: %+v", status.Active)
	}
}

func TestMigrateProjectRouteReportsLifecycleConflict(t *testing.T) {
	lifecycle := &fakeRoutingLifecycle{migrate: func(context.Context, store.Project, []string) error {
		return store.ErrRouteConflict
	}}
	e := newEnvWithRouting(t, lifecycle, "")
	setupProject(t, e, "api")

	resp := e.do(http.MethodPost, "/api/projects/api/route/migrate", nil)
	mustStatus(t, resp, http.StatusConflict)
	resp.Body.Close()
	if lifecycle.migrateCalls != 1 {
		t.Fatalf("migrateCalls=%d", lifecycle.migrateCalls)
	}
}
