-- 0007_project_routes.sql
--
-- Durable authority for the per-project stable router. Route revisions are
-- monotonic; transitions and drains remain after a cutover so daemon restart
-- recovery never has to infer which generation was selected.

CREATE TABLE project_routes (
    project_id                      INTEGER PRIMARY KEY REFERENCES projects(id) ON DELETE CASCADE,
    mode                            TEXT NOT NULL CHECK (mode IN ('direct','router','deleting')),
    desired_revision                INTEGER NOT NULL CHECK (desired_revision > 0),
    observed_revision               INTEGER NOT NULL DEFAULT 0 CHECK (observed_revision >= 0 AND observed_revision <= desired_revision),
    active_target_json              TEXT NOT NULL CHECK (json_valid(active_target_json)),
    active_target_identity          TEXT NOT NULL,
    legacy_target_identity          TEXT NOT NULL,
    candidate_target_json           TEXT CHECK (candidate_target_json IS NULL OR json_valid(candidate_target_json)),
    candidate_target_identity       TEXT,
    control_token                   TEXT NOT NULL,
    data_token                      TEXT NOT NULL,
    observed_boot_id                TEXT,
    observed_candidate_ready        INTEGER NOT NULL DEFAULT 0 CHECK (observed_candidate_ready IN (0,1)),
    observed_active_deployment_id   INTEGER,
    created_at                      INTEGER NOT NULL,
    updated_at                      INTEGER NOT NULL,
    observed_at                     INTEGER,
    CHECK ((candidate_target_json IS NULL) = (candidate_target_identity IS NULL))
);

CREATE INDEX idx_project_routes_mode ON project_routes(mode, project_id);

CREATE TABLE project_route_transitions (
    deployment_id           INTEGER PRIMARY KEY REFERENCES deployments(id) ON DELETE CASCADE,
    project_id              INTEGER NOT NULL REFERENCES project_routes(project_id) ON DELETE CASCADE,
    previous_target_json    TEXT NOT NULL CHECK (json_valid(previous_target_json)),
    previous_target_identity TEXT NOT NULL,
    candidate_target_json   TEXT NOT NULL CHECK (json_valid(candidate_target_json)),
    candidate_target_identity TEXT NOT NULL,
    prepare_revision        INTEGER NOT NULL,
    commit_revision         INTEGER,
    compensation_revision   INTEGER,
    phase                   TEXT NOT NULL CHECK (phase IN ('prepared','committed','compensated')),
    prepared_at             INTEGER NOT NULL,
    committed_at            INTEGER,
    compensated_at          INTEGER,
    updated_at              INTEGER NOT NULL,
    UNIQUE (project_id, prepare_revision)
);

CREATE INDEX idx_project_route_transitions_project_phase
    ON project_route_transitions(project_id, phase, deployment_id);

CREATE TABLE project_route_drains (
    project_id              INTEGER NOT NULL REFERENCES project_routes(project_id) ON DELETE CASCADE,
    switch_revision         INTEGER NOT NULL,
    target_identity         TEXT NOT NULL,
    target_json             TEXT NOT NULL CHECK (json_valid(target_json)),
    state                   TEXT NOT NULL CHECK (state IN ('draining','complete','forced')),
    ordinary_inflight       INTEGER NOT NULL DEFAULT 0 CHECK (ordinary_inflight >= 0),
    stream_inflight         INTEGER NOT NULL DEFAULT 0 CHECK (stream_inflight >= 0),
    observed_boot_id        TEXT,
    started_at              INTEGER NOT NULL,
    force_at                INTEGER NOT NULL,
    observed_at             INTEGER,
    completed_at            INTEGER,
    forced_at               INTEGER,
    updated_at              INTEGER NOT NULL,
    PRIMARY KEY (project_id, switch_revision)
);

CREATE INDEX idx_project_route_drains_state
    ON project_route_drains(project_id, state, switch_revision);

-- rqlite does not enable SQLite foreign-key enforcement by default. Keep the
-- FK declarations for installations that do, and make project teardown
-- deterministic on every installation with an explicit trigger.
CREATE TRIGGER cleanup_project_routes_after_project_delete
AFTER DELETE ON projects
BEGIN
    DELETE FROM project_route_drains WHERE project_id = OLD.id;
    DELETE FROM project_route_transitions WHERE project_id = OLD.id;
    DELETE FROM project_routes WHERE project_id = OLD.id;
END;
