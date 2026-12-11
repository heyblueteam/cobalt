package store

import (
	"context"
	"errors"
	"fmt"
	"sync"

	rqlitehttp "github.com/rqlite/rqlite-go-http"
)

type DB struct {
	*rqlitehttp.Client

	// cipher protects every encrypted-at-rest column. RWMutex-guarded
	// so admin rotate-key can swap it atomically while concurrent
	// reads finish on the old cipher. Definition + helpers live in
	// cipher.go.
	cipherMu sync.RWMutex
	cipher   EnvVarCipher
}

var ErrProjectNameTaken = errors.New("store: project name already in use")

var ErrDomainTaken = errors.New("store: domain already attached")

var ErrNotFound = errors.New("store: not found")

func Open(url string) (*DB, error) {
	if url == "" {
		return nil, errors.New("store.Open: url is required")
	}
	client, err := rqlitehttp.NewClient(url, nil)
	if err != nil {
		return nil, fmt.Errorf("store.Open: %w", err)
	}
	return &DB{Client: client}, nil
}

func (db *DB) Ping(ctx context.Context) error {
	_, err := db.Ready(ctx, nil)
	return err
}

func (db *DB) InitSchema(ctx context.Context) error {
	stmts := rqlitehttp.NewSQLStatementsFromStrings([]string{
		`CREATE TABLE IF NOT EXISTS projects (
			id                            INTEGER PRIMARY KEY AUTOINCREMENT,
			name                          TEXT NOT NULL UNIQUE,
			github_repo                   TEXT NOT NULL,
			branch                        TEXT NOT NULL,
			path                          TEXT NOT NULL DEFAULT '',
			github_app_installation_id    INTEGER,
			created_at                    INTEGER NOT NULL,
			updated_at                    INTEGER NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS deployments (
			id            INTEGER PRIMARY KEY AUTOINCREMENT,
			project_id    INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
			number        INTEGER NOT NULL,
			status        TEXT NOT NULL,
			commit_sha    TEXT,
			no_cache      INTEGER NOT NULL DEFAULT 0,
			cobaltfile_override TEXT,
			resolved_cobaltfile TEXT,
			rollback_of   INTEGER REFERENCES deployments(id),
			created_at    INTEGER NOT NULL,
			started_at    INTEGER,
			finished_at   INTEGER,
			UNIQUE (project_id, number)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_deployments_project_status ON deployments(project_id, status)`,
		`CREATE TABLE IF NOT EXISTS env_vars (
			id            INTEGER PRIMARY KEY AUTOINCREMENT,
			project_id    INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
			key           TEXT NOT NULL,
			value         BLOB NOT NULL,
			created_at    INTEGER NOT NULL,
			updated_at    INTEGER NOT NULL,
			UNIQUE (project_id, key)
		)`,
		`CREATE TABLE IF NOT EXISTS domains (
			id            INTEGER PRIMARY KEY AUTOINCREMENT,
			project_id    INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
			name          TEXT NOT NULL UNIQUE,
			redirect_to   TEXT,
			created_at    INTEGER NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_domains_project ON domains(project_id)`,
		`CREATE TABLE IF NOT EXISTS apikeys (
			id            INTEGER PRIMARY KEY AUTOINCREMENT,
			key_hash      TEXT NOT NULL UNIQUE,
			name          TEXT NOT NULL,
			created_at    INTEGER NOT NULL,
			last_used_at  INTEGER
		)`,
		`CREATE TABLE IF NOT EXISTS apikey_invites (
			id            INTEGER PRIMARY KEY AUTOINCREMENT,
			token         TEXT NOT NULL UNIQUE,
			name          TEXT NOT NULL,
			created_at    INTEGER NOT NULL,
			accepted_at   INTEGER,
			expires_at    INTEGER NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS github_apps (
			id              INTEGER PRIMARY KEY AUTOINCREMENT,
			app_id          INTEGER NOT NULL UNIQUE,
			slug            TEXT,
			owner           TEXT NOT NULL,
			private_key     TEXT NOT NULL,
			webhook_secret  TEXT NOT NULL,
			client_id       TEXT,
			client_secret   TEXT,
			name            TEXT,
			html_url        TEXT,
			created_at      INTEGER NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS github_app_installations (
			id                INTEGER PRIMARY KEY AUTOINCREMENT,
			app_id            INTEGER NOT NULL REFERENCES github_apps(id) ON DELETE CASCADE,
			installation_id   INTEGER NOT NULL UNIQUE,
			account_login     TEXT NOT NULL,
			access_token      TEXT,
			access_token_expires_at INTEGER,
			created_at        INTEGER NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS github_app_repos (
			id              INTEGER PRIMARY KEY AUTOINCREMENT,
			installation_id INTEGER NOT NULL REFERENCES github_app_installations(id) ON DELETE CASCADE,
			repo_id         INTEGER NOT NULL UNIQUE,
			full_name       TEXT NOT NULL,
			private         INTEGER NOT NULL DEFAULT 0,
			default_branch  TEXT,
			created_at      INTEGER NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_github_repos_installation ON github_app_repos(installation_id)`,
		`CREATE INDEX IF NOT EXISTS idx_github_repos_full_name ON github_app_repos(full_name)`,
		`CREATE TABLE IF NOT EXISTS pending_github_apps (
			id            INTEGER PRIMARY KEY AUTOINCREMENT,
			state         TEXT NOT NULL UNIQUE,
			organization  TEXT NOT NULL,
			created_at    INTEGER NOT NULL,
			expires_at    INTEGER NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS command_runs (
			id            INTEGER PRIMARY KEY AUTOINCREMENT,
			project_id    INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
			apikey_id     INTEGER REFERENCES apikeys(id),
			service       TEXT,
			command       TEXT NOT NULL,
			status        TEXT NOT NULL,
			exit_code     INTEGER,
			tty           INTEGER NOT NULL DEFAULT 0,
			created_at    INTEGER NOT NULL,
			finished_at   INTEGER
		)`,
		`CREATE INDEX IF NOT EXISTS idx_command_runs_project ON command_runs(project_id, created_at)`,
		`CREATE TABLE IF NOT EXISTS upgrades (
			id              TEXT PRIMARY KEY,
			target_image    TEXT NOT NULL,
			target_version  TEXT NOT NULL,
			from_version    TEXT NOT NULL,
			status          TEXT NOT NULL,
			error_message   TEXT,
			log_path        TEXT NOT NULL,
			started_at      INTEGER NOT NULL,
			ended_at        INTEGER
		)`,
		`CREATE INDEX IF NOT EXISTS idx_upgrades_status ON upgrades(status, started_at)`,
		`CREATE TABLE IF NOT EXISTS project_routes (
			project_id INTEGER PRIMARY KEY REFERENCES projects(id) ON DELETE CASCADE,
			mode TEXT NOT NULL CHECK (mode IN ('direct','router','deleting')),
			desired_revision INTEGER NOT NULL CHECK (desired_revision > 0),
			observed_revision INTEGER NOT NULL DEFAULT 0 CHECK (observed_revision >= 0 AND observed_revision <= desired_revision),
			active_target_json TEXT NOT NULL CHECK (json_valid(active_target_json)),
			active_target_identity TEXT NOT NULL,
			legacy_target_identity TEXT NOT NULL,
			candidate_target_json TEXT CHECK (candidate_target_json IS NULL OR json_valid(candidate_target_json)),
			candidate_target_identity TEXT,
			control_token TEXT NOT NULL,
			data_token TEXT NOT NULL,
			observed_boot_id TEXT,
			observed_candidate_ready INTEGER NOT NULL DEFAULT 0 CHECK (observed_candidate_ready IN (0,1)),
			observed_active_deployment_id INTEGER,
			created_at INTEGER NOT NULL,
			updated_at INTEGER NOT NULL,
			observed_at INTEGER,
			CHECK ((candidate_target_json IS NULL) = (candidate_target_identity IS NULL))
		)`,
		`CREATE INDEX IF NOT EXISTS idx_project_routes_mode ON project_routes(mode, project_id)`,
		`CREATE TABLE IF NOT EXISTS project_route_transitions (
			deployment_id INTEGER PRIMARY KEY REFERENCES deployments(id) ON DELETE CASCADE,
			project_id INTEGER NOT NULL REFERENCES project_routes(project_id) ON DELETE CASCADE,
			previous_target_json TEXT NOT NULL CHECK (json_valid(previous_target_json)),
			previous_target_identity TEXT NOT NULL,
			candidate_target_json TEXT NOT NULL CHECK (json_valid(candidate_target_json)),
			candidate_target_identity TEXT NOT NULL,
			prepare_revision INTEGER NOT NULL,
			commit_revision INTEGER,
			compensation_revision INTEGER,
			phase TEXT NOT NULL CHECK (phase IN ('prepared','committed','compensated')),
			prepared_at INTEGER NOT NULL,
			committed_at INTEGER,
			compensated_at INTEGER,
			updated_at INTEGER NOT NULL,
			UNIQUE (project_id, prepare_revision)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_project_route_transitions_project_phase
			ON project_route_transitions(project_id, phase, deployment_id)`,
		`CREATE TABLE IF NOT EXISTS project_route_drains (
			project_id INTEGER NOT NULL REFERENCES project_routes(project_id) ON DELETE CASCADE,
			switch_revision INTEGER NOT NULL,
			target_identity TEXT NOT NULL,
			target_json TEXT NOT NULL CHECK (json_valid(target_json)),
			state TEXT NOT NULL CHECK (state IN ('draining','complete','forced')),
			ordinary_inflight INTEGER NOT NULL DEFAULT 0 CHECK (ordinary_inflight >= 0),
			stream_inflight INTEGER NOT NULL DEFAULT 0 CHECK (stream_inflight >= 0),
			observed_boot_id TEXT,
			started_at INTEGER NOT NULL,
			force_at INTEGER NOT NULL,
			observed_at INTEGER,
			completed_at INTEGER,
			forced_at INTEGER,
			updated_at INTEGER NOT NULL,
			PRIMARY KEY (project_id, switch_revision)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_project_route_drains_state
			ON project_route_drains(project_id, state, switch_revision)`,
		`CREATE TRIGGER IF NOT EXISTS cleanup_project_routes_after_project_delete
			AFTER DELETE ON projects
			BEGIN
				DELETE FROM project_route_drains WHERE project_id = OLD.id;
				DELETE FROM project_route_transitions WHERE project_id = OLD.id;
				DELETE FROM project_routes WHERE project_id = OLD.id;
			END`,
	})
	resp, err := db.Execute(ctx, stmts, &rqlitehttp.ExecuteOptions{Transaction: true})
	if err != nil {
		return err
	}
	if hasError, _, errMsg := resp.HasError(); hasError {
		return fmt.Errorf("initialize schema: %s", errMsg)
	}
	// Idempotent column adds for boxes initialized before apikey_id /
	// tty existed. SQLite errors on duplicate ADD COLUMN; we ignore
	// those so the daemon can re-run InitSchema on every boot.
	for _, alter := range []string{
		`ALTER TABLE command_runs ADD COLUMN apikey_id INTEGER`,
		`ALTER TABLE command_runs ADD COLUMN tty INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE deployments ADD COLUMN rollback_of INTEGER REFERENCES deployments(id)`,
		`ALTER TABLE domains ADD COLUMN redirect_to TEXT`,
		`ALTER TABLE projects ADD COLUMN path TEXT NOT NULL DEFAULT ''`,
	} {
		_, _ = db.Execute(ctx, rqlitehttp.NewSQLStatementsFromStrings([]string{alter}), nil)
	}
	return nil
}
