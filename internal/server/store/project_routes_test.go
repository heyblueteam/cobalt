package store

import (
	"context"
	_ "embed"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/heyblueteam/cobalt/internal/routerproto"
	"github.com/heyblueteam/cobalt/internal/server/encryption"
	"github.com/heyblueteam/cobalt/pkg/cobaltapi"
	rqlitehttp "github.com/rqlite/rqlite-go-http"
)

//go:embed migrations/0007_project_routes.sql
var projectRoutesMigration string

func TestProjectRoutesDurableLifecycle(t *testing.T) {
	db := openTestDB(t)
	db.SetCipher(newTestCipher(t))
	ctx := context.Background()

	projectID, deployments := seedRouteProject(t, db, "route-lifecycle", 4)
	targetA := testHTTPRouteTarget(t, projectID, "route-lifecycle", deployments[0], 1)
	targetB := testHTTPRouteTarget(t, projectID, "route-lifecycle", deployments[1], 2)
	targetC := testHTTPRouteTarget(t, projectID, "route-lifecycle", deployments[2], 3)

	route, err := db.EnsureProjectRoute(ctx, EnsureProjectRouteParams{
		ProjectID: projectID, Mode: ProjectRouteModeRouter, ActiveTarget: targetA,
		ControlToken: "control-secret", DataToken: "data-secret",
	})
	if err != nil {
		t.Fatalf("EnsureProjectRoute: %v", err)
	}
	if route.DesiredRevision != 1 || route.ObservedRevision != 0 || !sameRouteTarget(route.ActiveTarget, targetA) ||
		route.LegacyTargetIdentity != targetA.Identity {
		t.Fatalf("initial route = %+v", route)
	}

	// An acknowledged response can be lost. Repeating ensure must return the
	// same authority without rotating credentials or advancing the revision.
	retry, err := db.EnsureProjectRoute(ctx, EnsureProjectRouteParams{
		ProjectID: projectID, Mode: ProjectRouteModeRouter, ActiveTarget: targetA,
		ControlToken: "control-secret", DataToken: "data-secret",
	})
	if err != nil || retry.DesiredRevision != 1 {
		t.Fatalf("idempotent EnsureProjectRoute: route=%+v err=%v", retry, err)
	}
	if err := db.RenameProject(ctx, projectID, "route-lifecycle-renamed"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.EnsureProjectRoute(ctx, EnsureProjectRouteParams{
		ProjectID: projectID, Mode: ProjectRouteModeRouter, ActiveTarget: targetA,
		ControlToken: "control-secret", DataToken: "data-secret",
	}); err != nil {
		t.Fatalf("idempotent ensure after project rename: %v", err)
	}
	if err := db.RenameProject(ctx, projectID, "route-lifecycle"); err != nil {
		t.Fatal(err)
	}
	assertEncryptedRouteTokens(t, db, projectID)

	transition, err := db.PrepareProjectRouteCandidate(ctx, projectID, deployments[1], 1, targetB)
	if err != nil {
		t.Fatalf("PrepareProjectRouteCandidate: %v", err)
	}
	if transition.PrepareRevision != 2 || transition.Phase != ProjectRouteTransitionPrepared {
		t.Fatalf("prepared transition = %+v", transition)
	}
	transitionRetry, err := db.PrepareProjectRouteCandidate(ctx, projectID, deployments[1], 1, targetB)
	if err != nil || transitionRetry.PrepareRevision != 2 {
		t.Fatalf("idempotent prepare: transition=%+v err=%v", transitionRetry, err)
	}

	forceAt := time.Now().Add(5 * time.Minute).Unix()
	route, err = db.CommitProjectRoute(ctx, projectID, deployments[1], 2, forceAt)
	if err != nil {
		t.Fatalf("CommitProjectRoute: %v", err)
	}
	if route.DesiredRevision != 3 || !sameRouteTarget(route.ActiveTarget, targetB) || route.CandidateTarget != nil ||
		route.LegacyTargetIdentity != targetA.Identity {
		t.Fatalf("committed route = %+v", route)
	}
	if _, err := db.CommitProjectRoute(ctx, projectID, deployments[1], 2, forceAt); err != nil {
		t.Fatalf("idempotent commit: %v", err)
	}
	drainA, err := db.GetProjectRouteDrain(ctx, projectID, 3)
	if err != nil {
		t.Fatalf("get A drain: %v", err)
	}
	if !sameRouteTarget(drainA.Target, targetA) || drainA.State != ProjectRouteDrainDraining || drainA.ForceAt != forceAt {
		t.Fatalf("A drain = %+v", drainA)
	}

	activeDeployment := deployments[1]
	if err := db.AcknowledgeProjectRouteObservation(ctx, projectID, ProjectRouteObservation{
		BootID: "router-boot-1", AppliedRevision: 3, ActiveDeploymentID: &activeDeployment,
		Drains: []ProjectRouteDrainObservation{{
			SwitchRevision: 3, TargetIdentity: targetA.Identity, OrdinaryInflight: 2, StreamInflight: 1,
		}},
	}); err != nil {
		t.Fatalf("acknowledge observation: %v", err)
	}
	if err := db.CompleteProjectRouteDrain(ctx, projectID, 3, targetA.Identity); !errors.Is(err, ErrRouteConflict) {
		t.Fatalf("complete drain with live references: got %v", err)
	}
	if err := db.AcknowledgeObservedRevision(ctx, projectID, 2); !errors.Is(err, ErrStaleRouteRevision) {
		t.Fatalf("stale observation: got %v", err)
	}
	completedObservation := ProjectRouteObservation{
		BootID: "router-boot-1", AppliedRevision: 3, ActiveDeploymentID: &activeDeployment,
		Drains: []ProjectRouteDrainObservation{{
			SwitchRevision: 3, TargetIdentity: targetA.Identity, Complete: true,
		}},
	}
	if err := db.AcknowledgeProjectRouteObservation(ctx, projectID, completedObservation); err != nil {
		t.Fatalf("complete drain observation: %v", err)
	}
	if err := db.AcknowledgeProjectRouteObservation(ctx, projectID, completedObservation); err != nil {
		t.Fatalf("idempotent complete drain observation: %v", err)
	}
	drainA, _ = db.GetProjectRouteDrain(ctx, projectID, 3)
	if drainA.State != ProjectRouteDrainComplete || drainA.CompletedAt == nil {
		t.Fatalf("completed A drain = %+v", drainA)
	}
	if err := db.CompleteProjectRouteDrain(ctx, projectID, 3, targetA.Identity); err != nil {
		t.Fatalf("idempotent CompleteProjectRouteDrain: %v", err)
	}

	if _, err := db.PrepareProjectRouteCandidate(ctx, projectID, deployments[2], 3, targetC); err != nil {
		t.Fatalf("prepare C: %v", err)
	}
	if _, err := db.CommitProjectRoute(ctx, projectID, deployments[2], 4, forceAt); err != nil {
		t.Fatalf("commit C: %v", err)
	}
	route, err = db.CompensateProjectRoute(ctx, projectID, deployments[2], 5, forceAt)
	if err != nil {
		t.Fatalf("compensate C: %v", err)
	}
	if route.DesiredRevision != 6 || !sameRouteTarget(route.ActiveTarget, targetB) {
		t.Fatalf("compensated route = %+v", route)
	}
	compensated, _ := db.GetProjectRouteTransition(ctx, deployments[2])
	if compensated.Phase != ProjectRouteTransitionCompensated || compensated.CompensationRevision == nil || *compensated.CompensationRevision != 6 {
		t.Fatalf("compensated transition = %+v", compensated)
	}
	if _, err := db.GetProjectRouteDrain(ctx, projectID, 5); !errors.Is(err, ErrNotFound) {
		t.Fatalf("reactivated B drain still exists: %v", err)
	}
	drainC, err := db.GetProjectRouteDrain(ctx, projectID, 6)
	if err != nil || !sameRouteTarget(drainC.Target, targetC) {
		t.Fatalf("C drain = %+v err=%v", drainC, err)
	}
	if _, err := db.CommitProjectRoute(ctx, projectID, deployments[2], 4, forceAt); !errors.Is(err, ErrStaleRouteRevision) {
		t.Fatalf("commit after compensation: got %v", err)
	}
	if err := db.ForceProjectRouteDrain(ctx, projectID, 6, targetC.Identity); err != nil {
		t.Fatalf("force C drain: %v", err)
	}
	if err := db.ForceProjectRouteDrain(ctx, projectID, 6, targetC.Identity); err != nil {
		t.Fatalf("idempotent force C drain: %v", err)
	}
	if err := db.CompleteProjectRouteDrain(ctx, projectID, 6, targetC.Identity); !errors.Is(err, ErrRouteConflict) {
		t.Fatalf("complete forced drain: got %v", err)
	}

	route, err = db.MarkProjectRouteDeleting(ctx, projectID, 6)
	if err != nil || route.Mode != ProjectRouteModeDeleting || route.DesiredRevision != 7 {
		t.Fatalf("mark deleting: route=%+v err=%v", route, err)
	}
	if _, err := db.MarkProjectRouteDeleting(ctx, projectID, 6); err != nil {
		t.Fatalf("idempotent mark deleting: %v", err)
	}
	targetD := testHTTPRouteTarget(t, projectID, "route-lifecycle", deployments[3], 4)
	if _, err := db.PrepareProjectRouteCandidate(ctx, projectID, deployments[3], 7, targetD); !errors.Is(err, ErrRouteDeleting) {
		t.Fatalf("prepare deleting route: got %v", err)
	}

	routes, err := db.ListProjectRoutes(ctx)
	if err != nil || len(routes) != 1 {
		t.Fatalf("ListProjectRoutes: len=%d err=%v", len(routes), err)
	}
	if err := db.DeleteProjectRoute(ctx, projectID); err != nil {
		t.Fatalf("DeleteProjectRoute: %v", err)
	}
	if _, err := db.GetProjectRoute(ctx, projectID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("route after delete: %v", err)
	}
}

func TestUpdateDirectProjectRouteTargetAdvancesShadowAuthority(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	projectID, deployments := seedRouteProject(t, db, "direct-shadow", 2)
	targetA := testHTTPRouteTarget(t, projectID, "direct-shadow", deployments[0], 1)
	targetB := testHTTPRouteTarget(t, projectID, "direct-shadow", deployments[1], 2)
	if _, err := db.EnsureProjectRoute(ctx, EnsureProjectRouteParams{
		ProjectID: projectID, Mode: ProjectRouteModeDirect, ActiveTarget: targetA,
		ControlToken: "control", DataToken: "data",
	}); err != nil {
		t.Fatal(err)
	}

	updated, err := db.UpdateDirectProjectRouteTarget(ctx, projectID, 1, targetB)
	if err != nil {
		t.Fatal(err)
	}
	if updated.DesiredRevision != 2 || !sameRouteTarget(updated.ActiveTarget, targetB) ||
		updated.LegacyTargetIdentity != targetB.Identity || updated.CandidateTarget != nil {
		t.Fatalf("updated direct route = %+v", updated)
	}
	if _, err := db.UpdateDirectProjectRouteTarget(ctx, projectID, 1, targetB); err != nil {
		t.Fatalf("lost-response retry: %v", err)
	}
}

func TestFinalizeProjectRouteDrainCleanupAdvancesDesiredRevision(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	projectID, deployments := seedRouteProject(t, db, "finalize-drain", 2)
	targetA := testHTTPRouteTarget(t, projectID, "finalize-drain", deployments[0], 1)
	targetB := testHTTPRouteTarget(t, projectID, "finalize-drain", deployments[1], 2)
	if _, err := db.EnsureProjectRoute(ctx, EnsureProjectRouteParams{
		ProjectID: projectID, Mode: ProjectRouteModeRouter, ActiveTarget: targetA,
		ControlToken: "control", DataToken: "data",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.PrepareProjectRouteCandidate(ctx, projectID, deployments[1], 1, targetB); err != nil {
		t.Fatal(err)
	}
	if _, err := db.CommitProjectRoute(ctx, projectID, deployments[1], 2, time.Now().Add(time.Minute).Unix()); err != nil {
		t.Fatal(err)
	}
	activeDeployment := deployments[1]
	if err := db.AcknowledgeProjectRouteObservation(ctx, projectID, ProjectRouteObservation{
		BootID: "boot", AppliedRevision: 3, ActiveDeploymentID: &activeDeployment,
		Drains: []ProjectRouteDrainObservation{{
			SwitchRevision: 3, TargetIdentity: targetA.Identity, Complete: true,
		}},
	}); err != nil {
		t.Fatal(err)
	}

	route, err := db.FinalizeProjectRouteDrainCleanup(ctx, projectID, 3, 3, targetA.Identity)
	if err != nil {
		t.Fatal(err)
	}
	if route.DesiredRevision != 3 || !sameRouteTarget(route.ActiveTarget, targetB) {
		t.Fatalf("finalized route = %+v", route)
	}
	if _, err := db.GetProjectRouteDrain(ctx, projectID, 3); !errors.Is(err, ErrNotFound) {
		t.Fatalf("finalized drain still exists: %v", err)
	}
}

func TestMigrateProjectRouteSecretsToEncrypted(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	projectID, deployments := seedRouteProject(t, db, "route-encryption-migration", 1)
	target := testHTTPRouteTarget(t, projectID, "route-encryption-migration", deployments[0], 1)
	if _, err := db.EnsureProjectRoute(ctx, EnsureProjectRouteParams{
		ProjectID: projectID, Mode: ProjectRouteModeDirect, ActiveTarget: target,
		ControlToken: "control-secret", DataToken: "data-secret",
	}); err != nil {
		t.Fatal(err)
	}
	db.SetCipher(newTestCipher(t))

	count, err := db.MigrateProjectRouteSecretsToEncrypted(ctx)
	if err != nil || count != 1 {
		t.Fatalf("MigrateProjectRouteSecretsToEncrypted = %d, %v", count, err)
	}
	assertEncryptedRouteTokens(t, db, projectID)
	if count, err := db.MigrateProjectRouteSecretsToEncrypted(ctx); err != nil || count != 0 {
		t.Fatalf("idempotent migration = %d, %v", count, err)
	}
}

func TestEnsureProjectRouteAcceptsHistoricalGenerationNameAfterRename(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	projectID, deployments := seedRouteProject(t, db, "old-name", 1)
	target := testHTTPRouteTarget(t, projectID, "old-name", deployments[0], 1)
	if err := db.RenameProject(ctx, projectID, "new-name"); err != nil {
		t.Fatal(err)
	}

	route, err := db.EnsureProjectRoute(ctx, EnsureProjectRouteParams{
		ProjectID: projectID, Mode: ProjectRouteModeDirect, ActiveTarget: target,
		ControlToken: "control", DataToken: "data",
	})
	if err != nil {
		t.Fatalf("EnsureProjectRoute after rename: %v", err)
	}
	if route.ActiveTarget.Target.ProjectName != "old-name" || route.LegacyTargetIdentity != target.Identity {
		t.Fatalf("route lost historical generation identity: %+v", route)
	}
}

func TestProjectRoutesConcurrentPrepareRejectsStaleWriter(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	projectID, deployments := seedRouteProject(t, db, "route-concurrent", 3)
	none, err := NewRouteTarget(routerproto.TargetV1{Kind: routerproto.TargetNone})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.EnsureProjectRoute(ctx, EnsureProjectRouteParams{
		ProjectID: projectID, Mode: ProjectRouteModeRouter, ActiveTarget: none,
		ControlToken: "control", DataToken: "data",
	}); err != nil {
		t.Fatal(err)
	}

	targetA := testHTTPRouteTarget(t, projectID, "route-concurrent", deployments[1], 2)
	targetB := testHTTPRouteTarget(t, projectID, "route-concurrent", deployments[2], 3)
	start := make(chan struct{})
	errs := make(chan error, 2)
	var wg sync.WaitGroup
	for i, candidate := range []RouteTarget{targetA, targetB} {
		deploymentID := deployments[i+1]
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, err := db.PrepareProjectRouteCandidate(ctx, projectID, deploymentID, 1, candidate)
			errs <- err
		}()
	}
	close(start)
	wg.Wait()
	close(errs)

	var succeeded, stale int
	for err := range errs {
		switch {
		case err == nil:
			succeeded++
		case errors.Is(err, ErrStaleRouteRevision):
			stale++
		default:
			t.Fatalf("unexpected concurrent error: %v", err)
		}
	}
	if succeeded != 1 || stale != 1 {
		t.Fatalf("concurrent results: success=%d stale=%d", succeeded, stale)
	}
	route, _ := db.GetProjectRoute(ctx, projectID)
	if route.DesiredRevision != 2 || route.CandidateTarget == nil {
		t.Fatalf("route after contention = %+v", route)
	}
	transitions, err := db.ListProjectRouteTransitions(ctx, projectID)
	if err != nil || len(transitions) != 1 {
		t.Fatalf("transitions after contention: %+v err=%v", transitions, err)
	}
	if _, err := db.SetProjectRouteMode(ctx, projectID, 2, ProjectRouteModeDirect); err != nil {
		t.Fatalf("advance route around prepared transition: %v", err)
	}
	if _, err := db.CommitProjectRoute(ctx, projectID, transitions[0].DeploymentID, 2, time.Now().Add(time.Minute).Unix()); !errors.Is(err, ErrStaleRouteRevision) {
		t.Fatalf("stale commit: got %v", err)
	}
	unchanged, err := db.GetProjectRouteTransition(ctx, transitions[0].DeploymentID)
	if err != nil || unchanged.Phase != ProjectRouteTransitionPrepared || unchanged.CommitRevision != nil {
		t.Fatalf("stale commit mutated transition: %+v err=%v", unchanged, err)
	}
	if _, err := db.CompensateProjectRoute(ctx, projectID, transitions[0].DeploymentID, 2, time.Now().Add(time.Minute).Unix()); !errors.Is(err, ErrStaleRouteRevision) {
		t.Fatalf("stale compensation: got %v", err)
	}
	unchanged, err = db.GetProjectRouteTransition(ctx, transitions[0].DeploymentID)
	if err != nil || unchanged.Phase != ProjectRouteTransitionPrepared || unchanged.CompensationRevision != nil {
		t.Fatalf("stale compensation mutated transition: %+v err=%v", unchanged, err)
	}
}

func TestProjectRouteStateCascadesWithProjectDeletion(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	projectID, deployments := seedRouteProject(t, db, "route-delete", 2)
	targetA := testHTTPRouteTarget(t, projectID, "route-delete", deployments[0], 1)
	targetB := testHTTPRouteTarget(t, projectID, "route-delete", deployments[1], 2)
	if _, err := db.EnsureProjectRoute(ctx, EnsureProjectRouteParams{
		ProjectID: projectID, ActiveTarget: targetA, ControlToken: "control", DataToken: "data",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.PrepareProjectRouteCandidate(ctx, projectID, deployments[1], 1, targetB); err != nil {
		t.Fatal(err)
	}
	if err := db.DeleteProject(ctx, projectID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.GetProjectRoute(ctx, projectID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("route survived project deletion: %v", err)
	}
	if _, err := db.GetProjectRouteTransition(ctx, deployments[1]); !errors.Is(err, ErrNotFound) {
		t.Fatalf("transition survived project deletion: %v", err)
	}
}

func TestProjectRoutesMigrationAppliesOverBaseSchema(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	drops := rqlitehttp.NewSQLStatementsFromStrings([]string{
		"DROP TRIGGER cleanup_project_routes_after_project_delete",
		"DROP TABLE project_route_drains",
		"DROP TABLE project_route_transitions",
		"DROP TABLE project_routes",
	})
	if resp, err := db.Execute(ctx, drops, &rqlitehttp.ExecuteOptions{Transaction: true}); err != nil {
		t.Fatalf("drop route tables: %v", err)
	} else if hasError, _, message := resp.HasError(); hasError {
		t.Fatalf("drop route tables: %s", message)
	}

	statements := splitRouteMigration(t, projectRoutesMigration)
	resp, err := db.Execute(ctx, rqlitehttp.NewSQLStatementsFromStrings(statements), &rqlitehttp.ExecuteOptions{Transaction: true})
	if err != nil {
		t.Fatalf("apply 0007: %v", err)
	}
	if hasError, _, message := resp.HasError(); hasError {
		t.Fatalf("apply 0007: %s", message)
	}
	for _, table := range []string{"project_routes", "project_route_transitions", "project_route_drains"} {
		query, err := db.QuerySingle(ctx, `SELECT name FROM sqlite_master WHERE type='table' AND name=?`, table)
		if err != nil || len(query.GetQueryResults()) == 0 || len(query.GetQueryResults()[0].Values) == 0 {
			t.Errorf("migration table %s missing: %v", table, err)
		}
	}
}

func splitRouteMigration(t *testing.T, migration string) []string {
	t.Helper()
	var cleaned strings.Builder
	for _, line := range strings.Split(migration, "\n") {
		if !strings.HasPrefix(strings.TrimSpace(line), "--") {
			cleaned.WriteString(line)
			cleaned.WriteByte('\n')
		}
	}

	sql := cleaned.String()
	triggerAt := strings.Index(sql, "CREATE TRIGGER")
	if triggerAt < 0 {
		t.Fatal("0007 migration is missing project cleanup trigger")
	}
	var statements []string
	for _, statement := range strings.Split(sql[:triggerAt], ";") {
		if statement = strings.TrimSpace(statement); statement != "" {
			statements = append(statements, statement)
		}
	}
	trigger := strings.TrimSpace(sql[triggerAt:])
	trigger = strings.TrimSuffix(trigger, ";")
	statements = append(statements, trigger)
	return statements
}

func TestNewRouteTargetValidatesAndCanonicalizes(t *testing.T) {
	target := routerproto.TargetV1{
		Kind: routerproto.TargetHTTP, ProjectID: 7, ProjectName: "api", DeploymentID: 11,
		DeploymentNumber: 4, Host: "api-4-web", Port: 8080,
	}
	first, err := NewRouteTarget(target)
	if err != nil {
		t.Fatal(err)
	}
	second, err := NewRouteTarget(target)
	if err != nil {
		t.Fatal(err)
	}
	if !sameRouteTarget(first, second) || !strings.Contains(string(first.JSON), `"version":"cobalt.router/v1"`) {
		t.Fatalf("target is not canonical/versioned: %s", first.JSON)
	}
	target.Host = "attacker.internal"
	if _, err := NewRouteTarget(target); !errors.Is(err, ErrInvalidRouteTarget) {
		t.Fatalf("invalid host: got %v", err)
	}
}

func seedRouteProject(t *testing.T, db *DB, name string, deploymentCount int) (int64, []int64) {
	t.Helper()
	ctx := context.Background()
	projectID, err := db.CreateProject(ctx, Project{Name: name, GithubRepo: "example/" + name, Branch: "main"})
	if err != nil {
		t.Fatal(err)
	}
	deployments := make([]int64, deploymentCount)
	for i := range deployments {
		deployments[i], err = db.CreateDeployment(ctx, Deployment{
			ProjectID: projectID, Number: i + 1, Status: cobaltapi.StateSuccess,
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return projectID, deployments
}

func testHTTPRouteTarget(t *testing.T, projectID int64, projectName string, deploymentID int64, deploymentNumber int) RouteTarget {
	t.Helper()
	target, err := NewRouteTarget(routerproto.TargetV1{
		Kind: routerproto.TargetHTTP, ProjectID: projectID, ProjectName: projectName,
		DeploymentID: deploymentID, DeploymentNumber: deploymentNumber,
		Host: routerproto.CanonicalGenerationHost(projectName, deploymentNumber), Port: 8080,
	})
	if err != nil {
		t.Fatal(err)
	}
	return target
}

func assertEncryptedRouteTokens(t *testing.T, db *DB, projectID int64) {
	t.Helper()
	resp, err := db.QuerySingle(context.Background(), `SELECT control_token, data_token FROM project_routes WHERE project_id = ?`, projectID)
	if err != nil {
		t.Fatal(err)
	}
	row := resp.GetQueryResults()[0].Values[0]
	control := blobToString(row[0])
	data := blobToString(row[1])
	if !encryption.IsCiphertext(control) || !encryption.IsCiphertext(data) || control == data ||
		strings.Contains(control, "control-secret") || strings.Contains(data, "data-secret") {
		t.Fatalf("tokens were not independently encrypted: control=%q data=%q", control, data)
	}
}
