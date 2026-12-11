package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/heyblueteam/cobalt/internal/routerproto"
	"github.com/heyblueteam/cobalt/internal/server/encryption"
	rqlitehttp "github.com/rqlite/rqlite-go-http"
)

const maxRouteTargetBytes = 16 << 10

var (
	ErrStaleRouteRevision  = errors.New("store: stale route revision")
	ErrFutureRouteRevision = errors.New("store: route revision is ahead of desired state")
	ErrRouteConflict       = errors.New("store: route state conflict")
	ErrRouteDeleting       = errors.New("store: project route is deleting")
	ErrInvalidRouteTarget  = errors.New("store: invalid route target")
)

type ProjectRouteMode string

const (
	ProjectRouteModeDirect   ProjectRouteMode = "direct"
	ProjectRouteModeRouter   ProjectRouteMode = "router"
	ProjectRouteModeDeleting ProjectRouteMode = "deleting"
)

type ProjectRouteTransitionPhase string

const (
	ProjectRouteTransitionPrepared    ProjectRouteTransitionPhase = "prepared"
	ProjectRouteTransitionCommitted   ProjectRouteTransitionPhase = "committed"
	ProjectRouteTransitionCompensated ProjectRouteTransitionPhase = "compensated"
)

type ProjectRouteDrainState string

const (
	ProjectRouteDrainDraining ProjectRouteDrainState = "draining"
	ProjectRouteDrainComplete ProjectRouteDrainState = "complete"
	ProjectRouteDrainForced   ProjectRouteDrainState = "forced"
)

// RouteTarget is the validated protocol target plus its canonical versioned
// storage document and stable, non-secret drain identity.
type RouteTarget struct {
	Identity string
	JSON     json.RawMessage
	Target   routerproto.TargetV1
}

// NewRouteTarget validates a protocol target and wraps it in a canonical,
// explicitly versioned document for durable storage.
func NewRouteTarget(target routerproto.TargetV1) (RouteTarget, error) {
	if err := routerproto.ValidateTarget(target); err != nil {
		return RouteTarget{}, fmt.Errorf("%w: %v", ErrInvalidRouteTarget, err)
	}
	document := storedRouteTarget{Version: routerproto.APIVersion, Target: target}
	canonical, err := json.Marshal(document)
	if err != nil {
		return RouteTarget{}, fmt.Errorf("%w: canonicalize: %v", ErrInvalidRouteTarget, err)
	}
	if len(canonical) > maxRouteTargetBytes {
		return RouteTarget{}, fmt.Errorf("%w: document exceeds %d bytes", ErrInvalidRouteTarget, maxRouteTargetBytes)
	}
	return RouteTarget{Identity: routeTargetIdentity(target), JSON: canonical, Target: target}, nil
}

type storedRouteTarget struct {
	Version string               `json:"version"`
	Target  routerproto.TargetV1 `json:"target"`
}

func parseRouteTarget(identity, raw string) (RouteTarget, error) {
	if len(raw) == 0 || len(raw) > maxRouteTargetBytes {
		return RouteTarget{}, fmt.Errorf("%w: invalid stored document length", ErrInvalidRouteTarget)
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	var document storedRouteTarget
	if err := dec.Decode(&document); err != nil {
		return RouteTarget{}, fmt.Errorf("%w: decode stored document: %v", ErrInvalidRouteTarget, err)
	}
	if document.Version != routerproto.APIVersion {
		return RouteTarget{}, fmt.Errorf("%w: unsupported version %q", ErrInvalidRouteTarget, document.Version)
	}
	canonical, err := NewRouteTarget(document.Target)
	if err != nil {
		return RouteTarget{}, err
	}
	if identity != canonical.Identity || raw != string(canonical.JSON) {
		return RouteTarget{}, fmt.Errorf("%w: non-canonical stored target", ErrInvalidRouteTarget)
	}
	return canonical, nil
}

func routeTargetIdentity(target routerproto.TargetV1) string {
	if target.Kind == routerproto.TargetNone {
		return "none"
	}
	return fmt.Sprintf("%s:%d:%d", target.Kind, target.ProjectID, target.DeploymentID)
}

type ProjectRoute struct {
	ProjectID                  int64
	Mode                       ProjectRouteMode
	DesiredRevision            int64
	ObservedRevision           int64
	ActiveTarget               RouteTarget
	LegacyTargetIdentity       string
	CandidateTarget            *RouteTarget
	ObservedBootID             *string
	ObservedCandidateReady     bool
	ObservedActiveDeploymentID *int64
	CreatedAt                  int64
	UpdatedAt                  int64
	ObservedAt                 *int64
}

// ProjectRouteSecrets is deliberately separate from ProjectRoute so route
// status and diagnostic code cannot accidentally serialize credentials.
type ProjectRouteSecrets struct {
	ControlToken string
	DataToken    string
}

type EnsureProjectRouteParams struct {
	ProjectID    int64
	Mode         ProjectRouteMode
	ActiveTarget RouteTarget
	ControlToken string
	DataToken    string
}

type ProjectRouteTransition struct {
	DeploymentID         int64
	ProjectID            int64
	PreviousTarget       RouteTarget
	CandidateTarget      RouteTarget
	PrepareRevision      int64
	CommitRevision       *int64
	CompensationRevision *int64
	Phase                ProjectRouteTransitionPhase
	PreparedAt           int64
	CommittedAt          *int64
	CompensatedAt        *int64
	UpdatedAt            int64
}

type ProjectRouteDrain struct {
	ProjectID        int64
	SwitchRevision   int64
	Target           RouteTarget
	State            ProjectRouteDrainState
	OrdinaryInflight int64
	StreamInflight   int64
	ObservedBootID   *string
	StartedAt        int64
	ForceAt          int64
	ObservedAt       *int64
	CompletedAt      *int64
	ForcedAt         *int64
	UpdatedAt        int64
}

type ProjectRouteControlState struct {
	Route   ProjectRoute
	Drains  []ProjectRouteDrain
	Secrets ProjectRouteSecrets
}

type ProjectRouteDrainObservation struct {
	SwitchRevision   int64
	TargetIdentity   string
	OrdinaryInflight int64
	StreamInflight   int64
	Complete         bool
	Forced           bool
}

type ProjectRouteObservation struct {
	BootID             string
	AppliedRevision    int64
	CandidateReady     bool
	ActiveDeploymentID *int64
	Drains             []ProjectRouteDrainObservation
}

const projectRouteSelectCols = `project_id, mode, desired_revision, observed_revision,
	active_target_json, active_target_identity, legacy_target_identity, candidate_target_json, candidate_target_identity,
	observed_boot_id, observed_candidate_ready, observed_active_deployment_id,
	created_at, updated_at, observed_at`

const projectRouteTransitionSelectCols = `deployment_id, project_id,
	previous_target_json, previous_target_identity, candidate_target_json, candidate_target_identity,
	prepare_revision, commit_revision, compensation_revision, phase,
	prepared_at, committed_at, compensated_at, updated_at`

const projectRouteDrainSelectCols = `project_id, switch_revision, target_json, target_identity, state,
	ordinary_inflight, stream_inflight, observed_boot_id, started_at, force_at,
	observed_at, completed_at, forced_at, updated_at`

func (db *DB) EnsureProjectRoute(ctx context.Context, params EnsureProjectRouteParams) (*ProjectRoute, error) {
	if params.ProjectID <= 0 {
		return nil, fmt.Errorf("%w: project id is required", ErrRouteConflict)
	}
	if params.Mode == "" {
		params.Mode = ProjectRouteModeDirect
	}
	if !validProjectRouteMode(params.Mode) {
		return nil, fmt.Errorf("%w: invalid mode %q", ErrRouteConflict, params.Mode)
	}
	active, err := NewRouteTarget(params.ActiveTarget.Target)
	if err != nil {
		return nil, err
	}
	if active.Target.Kind != routerproto.TargetNone && active.Target.ProjectID != params.ProjectID {
		return nil, fmt.Errorf("%w: active target belongs to project %d", ErrInvalidRouteTarget, active.Target.ProjectID)
	}
	if params.ControlToken == "" || params.DataToken == "" || params.ControlToken == params.DataToken {
		return nil, fmt.Errorf("%w: independent control and data tokens are required", ErrRouteConflict)
	}
	if existing, err := db.GetProjectRoute(ctx, params.ProjectID); err == nil {
		return db.matchEnsuredProjectRoute(ctx, existing, params, active)
	} else if !errors.Is(err, ErrNotFound) {
		return nil, err
	}
	if err := db.validateRouteTargetReferences(ctx, params.ProjectID, active.Target, true); err != nil {
		return nil, err
	}
	controlToken, err := db.encryptValue(params.ControlToken)
	if err != nil {
		return nil, fmt.Errorf("encrypt route control token: %w", err)
	}
	dataToken, err := db.encryptValue(params.DataToken)
	if err != nil {
		return nil, fmt.Errorf("encrypt route data token: %w", err)
	}

	resp, err := db.ExecuteSingle(ctx, `
		INSERT INTO project_routes (
			project_id, mode, desired_revision, observed_revision,
			active_target_json, active_target_identity, legacy_target_identity, control_token, data_token,
			created_at, updated_at
		)
		SELECT ?, ?, 1, 0, ?, ?, ?, ?, ?, strftime('%s','now'), strftime('%s','now')
		WHERE EXISTS (SELECT 1 FROM projects WHERE id = ?)
		ON CONFLICT(project_id) DO NOTHING
	`, params.ProjectID, string(params.Mode), string(active.JSON), active.Identity, active.Identity,
		controlToken, dataToken, params.ProjectID)
	if err != nil {
		return nil, err
	}
	if hasError, _, errMsg := resp.HasError(); hasError {
		return nil, errors.New(errMsg)
	}

	route, err := db.GetProjectRoute(ctx, params.ProjectID)
	if err != nil {
		return nil, err
	}
	return db.matchEnsuredProjectRoute(ctx, route, params, active)
}

func (db *DB) matchEnsuredProjectRoute(ctx context.Context, route *ProjectRoute, params EnsureProjectRouteParams, active RouteTarget) (*ProjectRoute, error) {
	secrets, err := db.GetProjectRouteSecrets(ctx, params.ProjectID)
	if err != nil {
		return nil, err
	}
	if route.Mode != params.Mode || !sameRouteTarget(route.ActiveTarget, active) || route.LegacyTargetIdentity != active.Identity ||
		secrets.ControlToken != params.ControlToken || secrets.DataToken != params.DataToken {
		return nil, ErrRouteConflict
	}
	return route, nil
}

func validProjectRouteMode(mode ProjectRouteMode) bool {
	return mode == ProjectRouteModeDirect || mode == ProjectRouteModeRouter || mode == ProjectRouteModeDeleting
}

func (db *DB) GetProjectRoute(ctx context.Context, projectID int64) (*ProjectRoute, error) {
	resp, err := db.QuerySingle(ctx, `SELECT `+projectRouteSelectCols+` FROM project_routes WHERE project_id = ?`, projectID)
	if err != nil {
		return nil, err
	}
	if hasError, _, errMsg := resp.HasError(); hasError {
		return nil, errors.New(errMsg)
	}
	results := resp.GetQueryResults()
	if len(results) == 0 || len(results[0].Values) == 0 {
		return nil, ErrNotFound
	}
	return scanProjectRoute(results[0].Values[0])
}

func (db *DB) ListProjectRoutes(ctx context.Context) ([]ProjectRoute, error) {
	stmt, err := rqlitehttp.NewSQLStatement(`SELECT ` + projectRouteSelectCols + ` FROM project_routes ORDER BY project_id`)
	if err != nil {
		return nil, err
	}
	resp, err := db.Query(ctx, rqlitehttp.SQLStatements{stmt}, nil)
	if err != nil {
		return nil, err
	}
	if hasError, _, errMsg := resp.HasError(); hasError {
		return nil, errors.New(errMsg)
	}
	results := resp.GetQueryResults()
	if len(results) == 0 {
		return nil, nil
	}
	routes := make([]ProjectRoute, 0, len(results[0].Values))
	for _, row := range results[0].Values {
		route, err := scanProjectRoute(row)
		if err != nil {
			return nil, err
		}
		routes = append(routes, *route)
	}
	return routes, nil
}

func (db *DB) GetProjectRouteSecrets(ctx context.Context, projectID int64) (ProjectRouteSecrets, error) {
	resp, err := db.QuerySingle(ctx, `SELECT control_token, data_token FROM project_routes WHERE project_id = ?`, projectID)
	if err != nil {
		return ProjectRouteSecrets{}, err
	}
	if hasError, _, errMsg := resp.HasError(); hasError {
		return ProjectRouteSecrets{}, errors.New(errMsg)
	}
	results := resp.GetQueryResults()
	if len(results) == 0 || len(results[0].Values) == 0 {
		return ProjectRouteSecrets{}, ErrNotFound
	}
	controlToken, err := db.decryptValue(blobToString(results[0].Values[0][0]))
	if err != nil {
		return ProjectRouteSecrets{}, fmt.Errorf("decrypt route control token: %w", err)
	}
	dataToken, err := db.decryptValue(blobToString(results[0].Values[0][1]))
	if err != nil {
		return ProjectRouteSecrets{}, fmt.Errorf("decrypt route data token: %w", err)
	}
	return ProjectRouteSecrets{ControlToken: controlToken, DataToken: dataToken}, nil
}

// MigrateProjectRouteSecretsToEncrypted rewrites router credentials created
// while Cobalt was running without an encryption key. It is idempotent and
// requires a configured cipher.
func (db *DB) MigrateProjectRouteSecretsToEncrypted(ctx context.Context) (int, error) {
	cipher := db.cipherSnapshot()
	if cipher == nil {
		return 0, nil
	}
	resp, err := db.QuerySingle(ctx, `SELECT project_id, control_token, data_token FROM project_routes`)
	if err != nil {
		return 0, fmt.Errorf("route secret migration: select: %w", err)
	}
	if hasError, _, errMsg := resp.HasError(); hasError {
		return 0, errors.New(errMsg)
	}
	results := resp.GetQueryResults()
	if len(results) == 0 {
		return 0, nil
	}
	var statements rqlitehttp.SQLStatements
	for _, row := range results[0].Values {
		control := blobToString(row[1])
		data := blobToString(row[2])
		if encryption.IsCiphertext(control) && encryption.IsCiphertext(data) {
			continue
		}
		if !encryption.IsCiphertext(control) {
			control, err = cipher.Encrypt([]byte(control))
			if err != nil {
				return 0, fmt.Errorf("route secret migration: encrypt control token: %w", err)
			}
		}
		if !encryption.IsCiphertext(data) {
			data, err = cipher.Encrypt([]byte(data))
			if err != nil {
				return 0, fmt.Errorf("route secret migration: encrypt data token: %w", err)
			}
		}
		statement, err := rqlitehttp.NewSQLStatement(
			`UPDATE project_routes SET control_token = ?, data_token = ?, updated_at = strftime('%s','now') WHERE project_id = ?`,
			control, data, toInt64(row[0]),
		)
		if err != nil {
			return 0, err
		}
		statements = append(statements, statement)
	}
	if len(statements) == 0 {
		return 0, nil
	}
	updateResp, err := db.Execute(ctx, statements, &rqlitehttp.ExecuteOptions{Transaction: true})
	if err != nil {
		return 0, fmt.Errorf("route secret migration: update: %w", err)
	}
	if hasError, _, errMsg := updateResp.HasError(); hasError {
		return 0, errors.New(errMsg)
	}
	return len(statements), nil
}

func (db *DB) GetProjectRouteControlState(ctx context.Context, projectID int64) (*ProjectRouteControlState, error) {
	routeStmt, err := rqlitehttp.NewSQLStatement(`SELECT `+projectRouteSelectCols+`, control_token, data_token
		FROM project_routes WHERE project_id = ?`, projectID)
	if err != nil {
		return nil, err
	}
	drainsStmt, err := rqlitehttp.NewSQLStatement(`SELECT `+projectRouteDrainSelectCols+`
		FROM project_route_drains WHERE project_id = ? ORDER BY switch_revision`, projectID)
	if err != nil {
		return nil, err
	}
	resp, err := db.Query(ctx, rqlitehttp.SQLStatements{routeStmt, drainsStmt}, nil)
	if err != nil {
		return nil, err
	}
	if hasError, _, errMsg := resp.HasError(); hasError {
		return nil, errors.New(errMsg)
	}
	results := resp.GetQueryResults()
	if len(results) < 2 || len(results[0].Values) == 0 {
		return nil, ErrNotFound
	}
	routeRow := results[0].Values[0]
	route, err := scanProjectRoute(routeRow)
	if err != nil {
		return nil, err
	}
	controlToken, err := db.decryptValue(blobToString(routeRow[15]))
	if err != nil {
		return nil, fmt.Errorf("decrypt route control token: %w", err)
	}
	dataToken, err := db.decryptValue(blobToString(routeRow[16]))
	if err != nil {
		return nil, fmt.Errorf("decrypt route data token: %w", err)
	}
	drains := make([]ProjectRouteDrain, 0, len(results[1].Values))
	for _, row := range results[1].Values {
		drain, err := scanProjectRouteDrain(row)
		if err != nil {
			return nil, err
		}
		drains = append(drains, *drain)
	}
	// Reads can straddle a concurrent commit. Never attach a drain from a
	// revision newer than the route snapshot returned to the router.
	filtered := drains[:0]
	for _, drain := range drains {
		if drain.SwitchRevision <= route.DesiredRevision {
			filtered = append(filtered, drain)
		}
	}
	return &ProjectRouteControlState{
		Route: *route, Drains: filtered,
		Secrets: ProjectRouteSecrets{ControlToken: controlToken, DataToken: dataToken},
	}, nil
}

func (db *DB) PrepareProjectRouteCandidate(ctx context.Context, projectID, deploymentID, expectedRevision int64, candidate RouteTarget) (*ProjectRouteTransition, error) {
	canonical, err := NewRouteTarget(candidate.Target)
	if err != nil {
		return nil, err
	}
	if canonical.Target.Kind != routerproto.TargetNone &&
		(canonical.Target.ProjectID != projectID || canonical.Target.DeploymentID != deploymentID) {
		return nil, fmt.Errorf("%w: candidate identity does not match project and deployment", ErrInvalidRouteTarget)
	}
	if existing, err := db.GetProjectRouteTransition(ctx, deploymentID); err == nil {
		if existing.ProjectID == projectID && sameRouteTarget(existing.CandidateTarget, canonical) {
			return existing, nil
		}
		return nil, ErrRouteConflict
	} else if !errors.Is(err, ErrNotFound) {
		return nil, err
	}
	if err := db.validateRouteTargetReferences(ctx, projectID, canonical.Target, false); err != nil {
		return nil, err
	}

	prepareRevision, err := nextRouteRevision(expectedRevision)
	if err != nil {
		return nil, err
	}
	insert, err := rqlitehttp.NewSQLStatement(`
		INSERT INTO project_route_transitions (
			deployment_id, project_id, previous_target_json, previous_target_identity,
			candidate_target_json, candidate_target_identity, prepare_revision, phase,
			prepared_at, updated_at
		)
		SELECT ?, r.project_id, r.active_target_json, r.active_target_identity,
			?, ?, ?, 'prepared', strftime('%s','now'), strftime('%s','now')
		FROM project_routes r
		WHERE r.project_id = ? AND r.desired_revision = ? AND r.mode <> 'deleting'
		  AND r.candidate_target_json IS NULL
		  AND EXISTS (SELECT 1 FROM deployments d WHERE d.id = ? AND d.project_id = r.project_id)
		ON CONFLICT(deployment_id) DO NOTHING
	`, deploymentID, string(canonical.JSON), canonical.Identity, prepareRevision,
		projectID, expectedRevision, deploymentID)
	if err != nil {
		return nil, err
	}
	update, err := rqlitehttp.NewSQLStatement(`
		UPDATE project_routes
		SET desired_revision = ?, candidate_target_json = ?, candidate_target_identity = ?,
			updated_at = strftime('%s','now')
		WHERE project_id = ? AND desired_revision = ? AND mode <> 'deleting'
		  AND candidate_target_json IS NULL
		  AND EXISTS (
			SELECT 1 FROM project_route_transitions t
			WHERE t.deployment_id = ? AND t.project_id = project_routes.project_id
			  AND t.phase = 'prepared' AND t.prepare_revision = ?
		  )
	`, prepareRevision, string(canonical.JSON), canonical.Identity, projectID,
		expectedRevision, deploymentID, prepareRevision)
	if err != nil {
		return nil, err
	}
	resp, err := db.executeRouteTransaction(ctx, rqlitehttp.SQLStatements{insert, update})
	if err != nil {
		return nil, err
	}
	if len(resp.Results) >= 2 && resp.Results[1].RowsAffected == 1 {
		return db.GetProjectRouteTransition(ctx, deploymentID)
	}
	if existing, getErr := db.GetProjectRouteTransition(ctx, deploymentID); getErr == nil &&
		existing.ProjectID == projectID && sameRouteTarget(existing.CandidateTarget, canonical) {
		return existing, nil
	}
	return nil, db.classifyRouteCASFailure(ctx, projectID, expectedRevision)
}

func (db *DB) CommitProjectRoute(ctx context.Context, projectID, deploymentID, expectedRevision, forceAt int64) (*ProjectRoute, error) {
	transition, err := db.GetProjectRouteTransition(ctx, deploymentID)
	if err != nil {
		return nil, err
	}
	if transition.ProjectID != projectID {
		return nil, ErrRouteConflict
	}
	if transition.CommitRevision != nil {
		route, getErr := db.GetProjectRoute(ctx, projectID)
		if getErr != nil {
			return nil, getErr
		}
		if transition.Phase == ProjectRouteTransitionCommitted && sameRouteTarget(route.ActiveTarget, transition.CandidateTarget) {
			return route, nil
		}
		return nil, ErrStaleRouteRevision
	}
	if transition.Phase != ProjectRouteTransitionPrepared || forceAt <= 0 {
		return nil, ErrRouteConflict
	}

	commitRevision, err := nextRouteRevision(expectedRevision)
	if err != nil {
		return nil, err
	}
	updateRoute, err := rqlitehttp.NewSQLStatement(`
		UPDATE project_routes
		SET desired_revision = ?, active_target_json = ?, active_target_identity = ?,
			candidate_target_json = NULL, candidate_target_identity = NULL,
			updated_at = strftime('%s','now')
		WHERE project_id = ? AND desired_revision = ? AND mode <> 'deleting'
		  AND candidate_target_json = ? AND candidate_target_identity = ?
		  AND EXISTS (
			SELECT 1 FROM project_route_transitions t
			WHERE t.deployment_id = ? AND t.project_id = project_routes.project_id AND t.phase = 'prepared'
		  )
	`, commitRevision, string(transition.CandidateTarget.JSON), transition.CandidateTarget.Identity,
		projectID, expectedRevision, string(transition.CandidateTarget.JSON), transition.CandidateTarget.Identity, deploymentID)
	if err != nil {
		return nil, err
	}
	updateTransition, err := rqlitehttp.NewSQLStatement(`
		UPDATE project_route_transitions
		SET commit_revision = ?, phase = 'committed', committed_at = strftime('%s','now'), updated_at = strftime('%s','now')
		WHERE deployment_id = ? AND project_id = ? AND phase = 'prepared' AND commit_revision IS NULL
		  AND EXISTS (
			SELECT 1 FROM project_routes r
			WHERE r.project_id = project_route_transitions.project_id AND r.desired_revision = ?
			  AND r.active_target_identity = project_route_transitions.candidate_target_identity
			  AND r.active_target_json = project_route_transitions.candidate_target_json
			  AND r.candidate_target_json IS NULL
		  )
	`, commitRevision, deploymentID, projectID, commitRevision)
	if err != nil {
		return nil, err
	}
	insertDrain, err := rqlitehttp.NewSQLStatement(`
		INSERT INTO project_route_drains (
			project_id, switch_revision, target_identity, target_json, state,
			started_at, force_at, updated_at
		)
		SELECT project_id, ?, previous_target_identity, previous_target_json, 'draining',
			strftime('%s','now'), ?, strftime('%s','now')
		FROM project_route_transitions
		WHERE deployment_id = ? AND project_id = ? AND phase = 'committed' AND commit_revision = ?
		  AND previous_target_identity <> candidate_target_identity
		  AND json_extract(previous_target_json, '$.target.kind') IN ('http','static')
		ON CONFLICT(project_id, switch_revision) DO NOTHING
	`, commitRevision, forceAt, deploymentID, projectID, commitRevision)
	if err != nil {
		return nil, err
	}
	resp, err := db.executeRouteTransaction(ctx, rqlitehttp.SQLStatements{updateRoute, updateTransition, insertDrain})
	if err != nil {
		return nil, err
	}
	if len(resp.Results) >= 2 && resp.Results[0].RowsAffected == 1 && resp.Results[1].RowsAffected == 1 {
		return db.GetProjectRoute(ctx, projectID)
	}
	if current, getErr := db.GetProjectRouteTransition(ctx, deploymentID); getErr == nil && current.CommitRevision != nil {
		route, routeErr := db.GetProjectRoute(ctx, projectID)
		if routeErr != nil {
			return nil, routeErr
		}
		if current.Phase == ProjectRouteTransitionCommitted && sameRouteTarget(route.ActiveTarget, current.CandidateTarget) {
			return route, nil
		}
		return nil, ErrStaleRouteRevision
	}
	return nil, db.classifyRouteCASFailure(ctx, projectID, expectedRevision)
}

func (db *DB) CompensateProjectRoute(ctx context.Context, projectID, deploymentID, expectedRevision, forceAt int64) (*ProjectRoute, error) {
	transition, err := db.GetProjectRouteTransition(ctx, deploymentID)
	if err != nil {
		return nil, err
	}
	if transition.ProjectID != projectID {
		return nil, ErrRouteConflict
	}
	if transition.CompensationRevision != nil {
		route, getErr := db.GetProjectRoute(ctx, projectID)
		if getErr != nil {
			return nil, getErr
		}
		if transition.Phase == ProjectRouteTransitionCompensated && sameRouteTarget(route.ActiveTarget, transition.PreviousTarget) {
			return route, nil
		}
		return nil, ErrStaleRouteRevision
	}
	if (transition.Phase != ProjectRouteTransitionPrepared && transition.Phase != ProjectRouteTransitionCommitted) || forceAt <= 0 {
		return nil, ErrRouteConflict
	}

	compensationRevision, err := nextRouteRevision(expectedRevision)
	if err != nil {
		return nil, err
	}
	updateRoute, err := rqlitehttp.NewSQLStatement(`
		UPDATE project_routes
		SET desired_revision = ?, active_target_json = ?, active_target_identity = ?,
			candidate_target_json = NULL, candidate_target_identity = NULL,
			updated_at = strftime('%s','now')
		WHERE project_id = ? AND desired_revision = ? AND mode <> 'deleting'
		  AND EXISTS (
			SELECT 1 FROM project_route_transitions t
			WHERE t.deployment_id = ? AND t.project_id = project_routes.project_id
			  AND t.phase IN ('prepared','committed')
			  AND ((t.phase = 'prepared' AND project_routes.candidate_target_identity = t.candidate_target_identity)
			    OR (t.phase = 'committed' AND project_routes.active_target_identity = t.candidate_target_identity))
		  )
	`, compensationRevision, string(transition.PreviousTarget.JSON), transition.PreviousTarget.Identity,
		projectID, expectedRevision, deploymentID)
	if err != nil {
		return nil, err
	}
	updateTransition, err := rqlitehttp.NewSQLStatement(`
		UPDATE project_route_transitions
		SET compensation_revision = ?, phase = 'compensated', compensated_at = strftime('%s','now'), updated_at = strftime('%s','now')
		WHERE deployment_id = ? AND project_id = ? AND phase IN ('prepared','committed')
		  AND compensation_revision IS NULL
		  AND EXISTS (
			SELECT 1 FROM project_routes r
			WHERE r.project_id = project_route_transitions.project_id AND r.desired_revision = ?
			  AND r.active_target_identity = project_route_transitions.previous_target_identity
			  AND r.active_target_json = project_route_transitions.previous_target_json
			  AND r.candidate_target_json IS NULL
		  )
	`, compensationRevision, deploymentID, projectID, compensationRevision)
	if err != nil {
		return nil, err
	}
	removeReactivatedDrain, err := rqlitehttp.NewSQLStatement(`
		DELETE FROM project_route_drains
		WHERE project_id = ? AND target_identity = ?
		  AND EXISTS (
			SELECT 1 FROM project_route_transitions
			WHERE deployment_id = ? AND phase = 'compensated' AND compensation_revision = ?
		  )
	`, projectID, transition.PreviousTarget.Identity, deploymentID, compensationRevision)
	if err != nil {
		return nil, err
	}
	insertDrain, err := rqlitehttp.NewSQLStatement(`
		INSERT INTO project_route_drains (
			project_id, switch_revision, target_identity, target_json, state,
			started_at, force_at, updated_at
		)
		SELECT project_id, ?, candidate_target_identity, candidate_target_json, 'draining',
			strftime('%s','now'), ?, strftime('%s','now')
		FROM project_route_transitions
		WHERE deployment_id = ? AND project_id = ? AND phase = 'compensated'
		  AND compensation_revision = ? AND previous_target_identity <> candidate_target_identity
		  AND json_extract(candidate_target_json, '$.target.kind') IN ('http','static')
		ON CONFLICT(project_id, switch_revision) DO NOTHING
	`, compensationRevision, forceAt, deploymentID, projectID, compensationRevision)
	if err != nil {
		return nil, err
	}
	resp, err := db.executeRouteTransaction(ctx, rqlitehttp.SQLStatements{
		updateRoute, updateTransition, removeReactivatedDrain, insertDrain,
	})
	if err != nil {
		return nil, err
	}
	if len(resp.Results) >= 2 && resp.Results[0].RowsAffected == 1 && resp.Results[1].RowsAffected == 1 {
		return db.GetProjectRoute(ctx, projectID)
	}
	if current, getErr := db.GetProjectRouteTransition(ctx, deploymentID); getErr == nil && current.CompensationRevision != nil {
		route, routeErr := db.GetProjectRoute(ctx, projectID)
		if routeErr != nil {
			return nil, routeErr
		}
		if current.Phase == ProjectRouteTransitionCompensated && sameRouteTarget(route.ActiveTarget, current.PreviousTarget) {
			return route, nil
		}
		return nil, ErrStaleRouteRevision
	}
	return nil, db.classifyRouteCASFailure(ctx, projectID, expectedRevision)
}

func (db *DB) SetProjectRouteMode(ctx context.Context, projectID, expectedRevision int64, mode ProjectRouteMode) (*ProjectRoute, error) {
	if !validProjectRouteMode(mode) {
		return nil, ErrRouteConflict
	}
	nextRevision, err := nextRouteRevision(expectedRevision)
	if err != nil {
		return nil, err
	}
	resp, err := db.ExecuteSingle(ctx, `
		UPDATE project_routes
		SET mode = ?, desired_revision = ?, updated_at = strftime('%s','now')
		WHERE project_id = ? AND desired_revision = ?
	`, string(mode), nextRevision, projectID, expectedRevision)
	if err != nil {
		return nil, err
	}
	if hasError, _, errMsg := resp.HasError(); hasError {
		return nil, errors.New(errMsg)
	}
	if len(resp.Results) == 0 || resp.Results[0].RowsAffected != 1 {
		current, getErr := db.GetProjectRoute(ctx, projectID)
		if getErr == nil && current.Mode == mode && current.DesiredRevision == nextRevision {
			return current, nil
		}
		return nil, db.classifyRouteCASFailure(ctx, projectID, expectedRevision)
	}
	return db.GetProjectRoute(ctx, projectID)
}

// FinalizeProjectRouteDrainCleanup removes a terminal drain only after its
// Docker/static resources are gone. The router drops terminal drains locally
// after their successful observation acknowledgement, so no route revision is
// needed for this resource bookkeeping transition.
func (db *DB) FinalizeProjectRouteDrainCleanup(ctx context.Context, projectID, expectedRevision, switchRevision int64, targetIdentity string) (*ProjectRoute, error) {
	resp, err := db.ExecuteSingle(ctx, `
		DELETE FROM project_route_drains
		WHERE project_id = ? AND switch_revision = ? AND target_identity = ?
		  AND state IN ('complete','forced')
		  AND EXISTS (
			SELECT 1 FROM project_routes r
			WHERE r.project_id = project_route_drains.project_id AND r.desired_revision = ? AND r.mode = 'router'
			  AND r.active_target_identity <> ?
			  AND (r.candidate_target_identity IS NULL OR r.candidate_target_identity <> ?)
		  )
	`, projectID, switchRevision, targetIdentity, expectedRevision, targetIdentity, targetIdentity)
	if err != nil {
		return nil, err
	}
	if len(resp.Results) > 0 && resp.Results[0].RowsAffected == 1 {
		return db.GetProjectRoute(ctx, projectID)
	}
	return nil, db.classifyRouteCASFailure(ctx, projectID, expectedRevision)
}

// UpdateDirectProjectRouteTarget keeps a failed-migration shadow route aligned
// with a later successful direct Caddy cutover. The router may still be
// running in shadow mode, so this advances the desired revision as well as the
// active and legacy-retention identities.
func (db *DB) UpdateDirectProjectRouteTarget(ctx context.Context, projectID, expectedRevision int64, target RouteTarget) (*ProjectRoute, error) {
	canonical, err := NewRouteTarget(target.Target)
	if err != nil {
		return nil, err
	}
	if canonical.Identity != target.Identity || !bytes.Equal(canonical.JSON, target.JSON) ||
		(canonical.Target.Kind != routerproto.TargetNone && canonical.Target.ProjectID != projectID) {
		return nil, ErrInvalidRouteTarget
	}
	nextRevision, err := nextRouteRevision(expectedRevision)
	if err != nil {
		return nil, err
	}
	resp, err := db.ExecuteSingle(ctx, `
		UPDATE project_routes
		SET desired_revision = ?, active_target_json = ?, active_target_identity = ?,
			legacy_target_identity = ?, candidate_target_json = NULL, candidate_target_identity = NULL,
			observed_candidate_ready = 0, updated_at = strftime('%s','now')
		WHERE project_id = ? AND desired_revision = ? AND mode = 'direct'
		  AND candidate_target_json IS NULL
	`, nextRevision, string(canonical.JSON), canonical.Identity, canonical.Identity, projectID, expectedRevision)
	if err != nil {
		return nil, err
	}
	if len(resp.Results) > 0 && resp.Results[0].RowsAffected == 1 {
		return db.GetProjectRoute(ctx, projectID)
	}
	current, getErr := db.GetProjectRoute(ctx, projectID)
	if getErr == nil && current.Mode == ProjectRouteModeDirect && current.DesiredRevision == nextRevision &&
		current.CandidateTarget == nil && sameRouteTarget(current.ActiveTarget, canonical) {
		return current, nil
	}
	return nil, db.classifyRouteCASFailure(ctx, projectID, expectedRevision)
}

func (db *DB) MarkProjectRouteDeleting(ctx context.Context, projectID, expectedRevision int64) (*ProjectRoute, error) {
	return db.SetProjectRouteMode(ctx, projectID, expectedRevision, ProjectRouteModeDeleting)
}

func (db *DB) GetProjectRouteTransition(ctx context.Context, deploymentID int64) (*ProjectRouteTransition, error) {
	resp, err := db.QuerySingle(ctx, `SELECT `+projectRouteTransitionSelectCols+`
		FROM project_route_transitions WHERE deployment_id = ?`, deploymentID)
	if err != nil {
		return nil, err
	}
	if hasError, _, errMsg := resp.HasError(); hasError {
		return nil, errors.New(errMsg)
	}
	results := resp.GetQueryResults()
	if len(results) == 0 || len(results[0].Values) == 0 {
		return nil, ErrNotFound
	}
	return scanProjectRouteTransition(results[0].Values[0])
}

func (db *DB) ListProjectRouteTransitions(ctx context.Context, projectID int64) ([]ProjectRouteTransition, error) {
	stmt, err := rqlitehttp.NewSQLStatement(`SELECT `+projectRouteTransitionSelectCols+`
		FROM project_route_transitions WHERE project_id = ? ORDER BY prepare_revision`, projectID)
	if err != nil {
		return nil, err
	}
	resp, err := db.Query(ctx, rqlitehttp.SQLStatements{stmt}, nil)
	if err != nil {
		return nil, err
	}
	if hasError, _, errMsg := resp.HasError(); hasError {
		return nil, errors.New(errMsg)
	}
	results := resp.GetQueryResults()
	if len(results) == 0 {
		return nil, nil
	}
	out := make([]ProjectRouteTransition, 0, len(results[0].Values))
	for _, row := range results[0].Values {
		transition, err := scanProjectRouteTransition(row)
		if err != nil {
			return nil, err
		}
		out = append(out, *transition)
	}
	return out, nil
}

func (db *DB) ListProjectRouteDrains(ctx context.Context, projectID int64) ([]ProjectRouteDrain, error) {
	stmt, err := rqlitehttp.NewSQLStatement(`SELECT `+projectRouteDrainSelectCols+`
		FROM project_route_drains WHERE project_id = ? ORDER BY switch_revision`, projectID)
	if err != nil {
		return nil, err
	}
	resp, err := db.Query(ctx, rqlitehttp.SQLStatements{stmt}, nil)
	if err != nil {
		return nil, err
	}
	if hasError, _, errMsg := resp.HasError(); hasError {
		return nil, errors.New(errMsg)
	}
	results := resp.GetQueryResults()
	if len(results) == 0 {
		return nil, nil
	}
	out := make([]ProjectRouteDrain, 0, len(results[0].Values))
	for _, row := range results[0].Values {
		drain, err := scanProjectRouteDrain(row)
		if err != nil {
			return nil, err
		}
		out = append(out, *drain)
	}
	return out, nil
}

func (db *DB) GetProjectRouteDrain(ctx context.Context, projectID, switchRevision int64) (*ProjectRouteDrain, error) {
	resp, err := db.QuerySingle(ctx, `SELECT `+projectRouteDrainSelectCols+`
		FROM project_route_drains WHERE project_id = ? AND switch_revision = ?`, projectID, switchRevision)
	if err != nil {
		return nil, err
	}
	if hasError, _, errMsg := resp.HasError(); hasError {
		return nil, errors.New(errMsg)
	}
	results := resp.GetQueryResults()
	if len(results) == 0 || len(results[0].Values) == 0 {
		return nil, ErrNotFound
	}
	return scanProjectRouteDrain(results[0].Values[0])
}

func (db *DB) AcknowledgeObservedRevision(ctx context.Context, projectID, revision int64) error {
	return db.AcknowledgeProjectRouteObservation(ctx, projectID, ProjectRouteObservation{AppliedRevision: revision})
}

func (db *DB) AcknowledgeProjectRouteObservation(ctx context.Context, projectID int64, observation ProjectRouteObservation) error {
	if observation.AppliedRevision <= 0 {
		return ErrRouteConflict
	}
	route, err := db.GetProjectRoute(ctx, projectID)
	if err != nil {
		return err
	}
	if observation.AppliedRevision < route.ObservedRevision {
		return ErrStaleRouteRevision
	}
	if observation.AppliedRevision > route.DesiredRevision {
		return ErrFutureRouteRevision
	}
	if observation.BootID == "" && (observation.CandidateReady || observation.ActiveDeploymentID != nil || len(observation.Drains) != 0) {
		return fmt.Errorf("%w: boot id is required for detailed observations", ErrRouteConflict)
	}

	drains, err := db.ListProjectRouteDrains(ctx, projectID)
	if err != nil {
		return err
	}
	byRevision := make(map[int64]ProjectRouteDrain, len(drains))
	for _, drain := range drains {
		byRevision[drain.SwitchRevision] = drain
	}

	var activeDeployment any
	if observation.ActiveDeploymentID != nil {
		activeDeployment = *observation.ActiveDeploymentID
	}
	bootID := any(nil)
	if observation.BootID != "" {
		bootID = observation.BootID
	}
	updateRoute, err := rqlitehttp.NewSQLStatement(`
		UPDATE project_routes
		SET observed_revision = MAX(observed_revision, ?), observed_boot_id = COALESCE(?, observed_boot_id),
			observed_candidate_ready = ?, observed_active_deployment_id = ?,
			observed_at = strftime('%s','now'), updated_at = strftime('%s','now')
		WHERE project_id = ? AND observed_revision <= ? AND desired_revision >= ?
	`, observation.AppliedRevision, bootID, boolToInt(observation.CandidateReady), activeDeployment,
		projectID, observation.AppliedRevision, observation.AppliedRevision)
	if err != nil {
		return err
	}
	stmts := rqlitehttp.SQLStatements{updateRoute}
	for _, reported := range observation.Drains {
		current, ok := byRevision[reported.SwitchRevision]
		if !ok || current.Target.Identity != reported.TargetIdentity {
			return fmt.Errorf("%w: unknown drain %d", ErrRouteConflict, reported.SwitchRevision)
		}
		if reported.SwitchRevision > observation.AppliedRevision || reported.OrdinaryInflight < 0 || reported.StreamInflight < 0 || (reported.Complete && reported.Forced) {
			return ErrRouteConflict
		}
		state := ProjectRouteDrainDraining
		if reported.Forced {
			state = ProjectRouteDrainForced
		} else if reported.Complete {
			if reported.OrdinaryInflight != 0 || reported.StreamInflight != 0 {
				return fmt.Errorf("%w: completed drain has live references", ErrRouteConflict)
			}
			state = ProjectRouteDrainComplete
		}
		if current.State != ProjectRouteDrainDraining && current.State != state {
			return ErrRouteConflict
		}
		stmt, err := rqlitehttp.NewSQLStatement(`
			UPDATE project_route_drains
			SET ordinary_inflight = ?, stream_inflight = ?, observed_boot_id = ?,
				state = CASE WHEN state = 'draining' THEN ? ELSE state END,
				completed_at = CASE WHEN state = 'draining' AND ? = 'complete' THEN strftime('%s','now') ELSE completed_at END,
				forced_at = CASE WHEN state = 'draining' AND ? = 'forced' THEN strftime('%s','now') ELSE forced_at END,
				observed_at = strftime('%s','now'), updated_at = strftime('%s','now')
			WHERE project_id = ? AND switch_revision = ? AND target_identity = ?
			  AND EXISTS (
				SELECT 1 FROM project_routes r WHERE r.project_id = project_route_drains.project_id
				  AND r.observed_revision <= ? AND r.desired_revision >= ?
			  )
		`, reported.OrdinaryInflight, reported.StreamInflight, observation.BootID,
			string(state), string(state), string(state), projectID, reported.SwitchRevision,
			reported.TargetIdentity, observation.AppliedRevision, observation.AppliedRevision)
		if err != nil {
			return err
		}
		stmts = append(stmts, stmt)
	}

	resp, err := db.executeRouteTransaction(ctx, stmts)
	if err != nil {
		return err
	}
	if len(resp.Results) == 0 || resp.Results[0].RowsAffected != 1 {
		current, getErr := db.GetProjectRoute(ctx, projectID)
		if getErr != nil {
			return getErr
		}
		if observation.AppliedRevision < current.ObservedRevision {
			return ErrStaleRouteRevision
		}
		if observation.AppliedRevision > current.DesiredRevision {
			return ErrFutureRouteRevision
		}
		return ErrRouteConflict
	}
	return nil
}

func (db *DB) CompleteProjectRouteDrain(ctx context.Context, projectID, switchRevision int64, targetIdentity string) error {
	resp, err := db.ExecuteSingle(ctx, `
		UPDATE project_route_drains
		SET state = 'complete', completed_at = COALESCE(completed_at, strftime('%s','now')),
			updated_at = strftime('%s','now')
		WHERE project_id = ? AND switch_revision = ? AND target_identity = ?
		  AND state = 'draining' AND ordinary_inflight = 0 AND stream_inflight = 0
	`, projectID, switchRevision, targetIdentity)
	if err != nil {
		return err
	}
	if hasError, _, errMsg := resp.HasError(); hasError {
		return errors.New(errMsg)
	}
	if len(resp.Results) != 0 && resp.Results[0].RowsAffected == 1 {
		return nil
	}
	drain, err := db.GetProjectRouteDrain(ctx, projectID, switchRevision)
	if err != nil {
		return err
	}
	if drain.Target.Identity != targetIdentity {
		return ErrRouteConflict
	}
	if drain.State == ProjectRouteDrainComplete {
		return nil
	}
	return ErrRouteConflict
}

func (db *DB) ForceProjectRouteDrain(ctx context.Context, projectID, switchRevision int64, targetIdentity string) error {
	resp, err := db.ExecuteSingle(ctx, `
		UPDATE project_route_drains
		SET state = 'forced', forced_at = COALESCE(forced_at, strftime('%s','now')),
			updated_at = strftime('%s','now')
		WHERE project_id = ? AND switch_revision = ? AND target_identity = ? AND state = 'draining'
	`, projectID, switchRevision, targetIdentity)
	if err != nil {
		return err
	}
	if hasError, _, errMsg := resp.HasError(); hasError {
		return errors.New(errMsg)
	}
	if len(resp.Results) != 0 && resp.Results[0].RowsAffected == 1 {
		return nil
	}
	drain, err := db.GetProjectRouteDrain(ctx, projectID, switchRevision)
	if err != nil {
		return err
	}
	if drain.Target.Identity != targetIdentity {
		return ErrRouteConflict
	}
	if drain.State == ProjectRouteDrainForced {
		return nil
	}
	return ErrRouteConflict
}

// DeleteProjectRoute removes all durable route state. Callers should first
// persist deleting mode and remove the stable router resources.
func (db *DB) DeleteProjectRoute(ctx context.Context, projectID int64) error {
	deleteDrains, err := rqlitehttp.NewSQLStatement(`DELETE FROM project_route_drains WHERE project_id = ?`, projectID)
	if err != nil {
		return err
	}
	deleteTransitions, err := rqlitehttp.NewSQLStatement(`DELETE FROM project_route_transitions WHERE project_id = ?`, projectID)
	if err != nil {
		return err
	}
	deleteRoute, err := rqlitehttp.NewSQLStatement(`DELETE FROM project_routes WHERE project_id = ?`, projectID)
	if err != nil {
		return err
	}
	resp, err := db.executeRouteTransaction(ctx, rqlitehttp.SQLStatements{deleteDrains, deleteTransitions, deleteRoute})
	if err != nil {
		return err
	}
	if len(resp.Results) < 3 || resp.Results[2].RowsAffected != 1 {
		return ErrNotFound
	}
	return nil
}

func (db *DB) executeRouteTransaction(ctx context.Context, stmts rqlitehttp.SQLStatements) (*rqlitehttp.ExecuteResponse, error) {
	resp, err := db.Execute(ctx, stmts, &rqlitehttp.ExecuteOptions{Transaction: true})
	if err != nil {
		return nil, err
	}
	if hasError, _, errMsg := resp.HasError(); hasError {
		return nil, errors.New(errMsg)
	}
	return resp, nil
}

func (db *DB) classifyRouteCASFailure(ctx context.Context, projectID, expectedRevision int64) error {
	route, err := db.GetProjectRoute(ctx, projectID)
	if err != nil {
		return err
	}
	if route.Mode == ProjectRouteModeDeleting {
		return ErrRouteDeleting
	}
	if route.DesiredRevision != expectedRevision {
		return ErrStaleRouteRevision
	}
	return ErrRouteConflict
}

func nextRouteRevision(current int64) (int64, error) {
	if current <= 0 || current == math.MaxInt64 {
		return 0, ErrRouteConflict
	}
	return current + 1, nil
}

func (db *DB) validateRouteTargetReferences(ctx context.Context, projectID int64, target routerproto.TargetV1, allowHistoricalProjectName bool) error {
	if target.Kind == routerproto.TargetNone {
		return nil
	}
	resp, err := db.QuerySingle(ctx, `
		SELECT p.name, d.number
		FROM projects p JOIN deployments d ON d.project_id = p.id
		WHERE p.id = ? AND d.id = ?
	`, projectID, target.DeploymentID)
	if err != nil {
		return err
	}
	if hasError, _, errMsg := resp.HasError(); hasError {
		return errors.New(errMsg)
	}
	results := resp.GetQueryResults()
	if len(results) == 0 || len(results[0].Values) == 0 {
		return fmt.Errorf("%w: deployment does not belong to project", ErrInvalidRouteTarget)
	}
	row := results[0].Values[0]
	if target.DeploymentNumber != int(toInt64(row[1])) {
		return fmt.Errorf("%w: target deployment number does not match durable row", ErrInvalidRouteTarget)
	}
	if !allowHistoricalProjectName && target.ProjectName != toString(row[0]) {
		return fmt.Errorf("%w: target project name does not match durable row", ErrInvalidRouteTarget)
	}
	return nil
}

func scanProjectRoute(row []any) (*ProjectRoute, error) {
	active, err := parseRouteTarget(toString(row[5]), toString(row[4]))
	if err != nil {
		return nil, err
	}
	route := &ProjectRoute{
		ProjectID:              toInt64(row[0]),
		Mode:                   ProjectRouteMode(toString(row[1])),
		DesiredRevision:        toInt64(row[2]),
		ObservedRevision:       toInt64(row[3]),
		ActiveTarget:           active,
		LegacyTargetIdentity:   toString(row[6]),
		ObservedCandidateReady: toInt64(row[10]) != 0,
		CreatedAt:              toInt64(row[12]),
		UpdatedAt:              toInt64(row[13]),
	}
	if route.LegacyTargetIdentity == "" {
		return nil, fmt.Errorf("%w: legacy target identity is empty", ErrInvalidRouteTarget)
	}
	if row[7] != nil {
		candidate, err := parseRouteTarget(toString(row[8]), toString(row[7]))
		if err != nil {
			return nil, err
		}
		route.CandidateTarget = &candidate
	}
	route.ObservedBootID = nullableString(row[9])
	route.ObservedActiveDeploymentID = nullableInt64(row[11])
	route.ObservedAt = nullableInt64(row[14])
	return route, nil
}

func scanProjectRouteTransition(row []any) (*ProjectRouteTransition, error) {
	previous, err := parseRouteTarget(toString(row[3]), toString(row[2]))
	if err != nil {
		return nil, err
	}
	candidate, err := parseRouteTarget(toString(row[5]), toString(row[4]))
	if err != nil {
		return nil, err
	}
	return &ProjectRouteTransition{
		DeploymentID:         toInt64(row[0]),
		ProjectID:            toInt64(row[1]),
		PreviousTarget:       previous,
		CandidateTarget:      candidate,
		PrepareRevision:      toInt64(row[6]),
		CommitRevision:       nullableInt64(row[7]),
		CompensationRevision: nullableInt64(row[8]),
		Phase:                ProjectRouteTransitionPhase(toString(row[9])),
		PreparedAt:           toInt64(row[10]),
		CommittedAt:          nullableInt64(row[11]),
		CompensatedAt:        nullableInt64(row[12]),
		UpdatedAt:            toInt64(row[13]),
	}, nil
}

func scanProjectRouteDrain(row []any) (*ProjectRouteDrain, error) {
	target, err := parseRouteTarget(toString(row[3]), toString(row[2]))
	if err != nil {
		return nil, err
	}
	return &ProjectRouteDrain{
		ProjectID:        toInt64(row[0]),
		SwitchRevision:   toInt64(row[1]),
		Target:           target,
		State:            ProjectRouteDrainState(toString(row[4])),
		OrdinaryInflight: toInt64(row[5]),
		StreamInflight:   toInt64(row[6]),
		ObservedBootID:   nullableString(row[7]),
		StartedAt:        toInt64(row[8]),
		ForceAt:          toInt64(row[9]),
		ObservedAt:       nullableInt64(row[10]),
		CompletedAt:      nullableInt64(row[11]),
		ForcedAt:         nullableInt64(row[12]),
		UpdatedAt:        toInt64(row[13]),
	}, nil
}

func nullableInt64(v any) *int64 {
	if v == nil {
		return nil
	}
	value := toInt64(v)
	return &value
}

func nullableString(v any) *string {
	if v == nil {
		return nil
	}
	value := toString(v)
	return &value
}

func sameRouteTarget(a, b RouteTarget) bool {
	return a.Identity == b.Identity && bytes.Equal(a.JSON, b.JSON)
}
