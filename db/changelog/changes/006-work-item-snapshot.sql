--liquibase formatted sql

-- Current-state snapshot of work items for the tag board, release constellation and data
-- quality pages. Independent of work_items/task_events (002), which hold revision-derived
-- task history for the activity charts: nothing here feeds those charts. The two share the
-- key (organization, project, work_item_id), so reports can join them.
--
-- app_metadata keys used with these tables:
--   work_item_snapshot_version     integer, raised whenever any snapshot row changes
--   work_item_vocab_refreshed_at   RFC 3339 UTC time of the last state/iteration refresh;
--                                  absent until the first one

--changeset dashboard:006-work-item-snapshot
CREATE TABLE work_item_snapshot (
    organization text NOT NULL,
    project text NOT NULL,
    work_item_id integer NOT NULL CHECK (work_item_id > 0),
    work_item_type text NOT NULL,
    title text NOT NULL,
    state text NOT NULL,
    -- 'unassigned' when the item has no assignee.
    assignee_identity_id text NOT NULL REFERENCES identities (identity_id),
    -- As reported by Azure DevOps; the parent may be gone or in another project.
    parent_id integer,
    iteration_path text,
    area_path text,
    priority smallint,
    -- System.Tags as received, kept so tags can be parsed again if the rules change.
    tags_raw text NOT NULL DEFAULT '',
    created_at timestamptz NOT NULL,
    -- Informational only: re-parenting an item can leave both of these unchanged, so never
    -- use them to decide whether an item changed.
    changed_at timestamptz NOT NULL,
    revision integer NOT NULL,
    -- Set when the item is no longer live in the project.
    gone_at timestamptz,
    gone_reason text CHECK (gone_reason IN ('deleted', 'not_listed')),
    is_fixture boolean NOT NULL DEFAULT false,
    first_seen_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (organization, project, work_item_id),
    CHECK ((gone_at IS NULL) = (gone_reason IS NULL))
);
-- parent_id comes first on purpose. Until the table has statistics, an index that starts with
-- (organization, project) looks as good as the primary key for finding one item, and the
-- planner then reads the whole project for every tag's foreign key check.
CREATE INDEX work_item_snapshot_parent_idx ON work_item_snapshot (parent_id, organization, project);

-- One row per tag on an item. 'key:value' tags have a lowercased tag_key and a trimmed,
-- case-preserved tag_value; plain tags have neither.
CREATE TABLE work_item_tags (
    organization text NOT NULL,
    project text NOT NULL,
    work_item_id integer NOT NULL,
    tag text NOT NULL,
    tag_key text,
    tag_value text,
    PRIMARY KEY (organization, project, work_item_id, tag),
    CHECK ((tag_key IS NULL) = (tag_value IS NULL)),
    FOREIGN KEY (organization, project, work_item_id)
        REFERENCES work_item_snapshot (organization, project, work_item_id) ON DELETE CASCADE
);
CREATE INDEX work_item_tags_key_value_idx ON work_item_tags (tag_key, tag_value) WHERE tag_key IS NOT NULL;

-- Each type's states in workflow order, with their Azure DevOps category (Proposed,
-- InProgress, Resolved, Completed, Removed) and color (hex without '#', as the API sends it).
CREATE TABLE work_item_type_states (
    organization text NOT NULL,
    project text NOT NULL,
    work_item_type text NOT NULL,
    state text NOT NULL,
    category text NOT NULL,
    color text,
    sort_order smallint NOT NULL,
    PRIMARY KEY (organization, project, work_item_type, state)
);

-- The project's iteration tree. path has the same form as work_item_snapshot.iteration_path
-- ('Project\Release\Sprint'); the root node (the project itself) has depth 0.
CREATE TABLE iterations (
    organization text NOT NULL,
    project text NOT NULL,
    path text NOT NULL,
    name text NOT NULL,
    depth smallint NOT NULL,
    start_date date,
    finish_date date,
    PRIMARY KEY (organization, project, path)
);

-- Data-quality findings, one per rule and item. detail holds rule-specific ids and values.
-- resolved_at is set once a run no longer produces the finding.
CREATE TABLE work_item_findings (
    organization text NOT NULL,
    project text NOT NULL,
    rule_id text NOT NULL CHECK (rule_id ~ '^[a-z0-9][a-z0-9_-]{0,62}$'),
    work_item_id integer NOT NULL,
    detail jsonb NOT NULL DEFAULT '{}',
    first_seen_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    last_seen_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    resolved_at timestamptz,
    PRIMARY KEY (organization, project, rule_id, work_item_id)
);

INSERT INTO app_metadata (key, value) VALUES ('work_item_snapshot_version', '0')
ON CONFLICT (key) DO NOTHING;

--changeset dashboard:006-collection-monitoring
-- The work_items source has its own checkpoint. When another collector is already refreshing
-- the snapshot, a run records 'skipped' and leaves the checkpoint alone.
ALTER TABLE sync_checkpoints DROP CONSTRAINT sync_checkpoints_source_check;
ALTER TABLE sync_checkpoints ADD CONSTRAINT sync_checkpoints_source_check
    CHECK (source IN ('commits', 'pull_requests', 'tasks', 'work_items'));
ALTER TABLE collection_run_sources DROP CONSTRAINT collection_run_sources_outcome_check;
ALTER TABLE collection_run_sources ADD CONSTRAINT collection_run_sources_outcome_check
    CHECK (outcome IN ('running', 'success', 'failed', 'skipped'));
ALTER TABLE collection_runs DROP CONSTRAINT collection_runs_outcome_check;
ALTER TABLE collection_runs ADD CONSTRAINT collection_runs_outcome_check
    CHECK (outcome IN ('running', 'success', 'partial', 'failed', 'skipped'));
-- Which job a run belongs to. Snapshot-only runs overlap the activity run, so a starting run
-- may close leftover 'running' rows as interrupted only for its own job.
ALTER TABLE collection_runs ADD COLUMN job text NOT NULL DEFAULT 'activity'
    CONSTRAINT collection_runs_job_check CHECK (job IN ('activity', 'work_items'));

--changeset dashboard:006-wi-current runOnChange:true splitStatements:false
-- Live items with their state category ('Unknown' if the state is not in the vocabulary) and
-- whether the parent is live in this project (NULL without a parent). Quality rules and the
-- read API start here.
CREATE OR REPLACE VIEW wi_current AS
SELECT s.organization,
       s.project,
       s.work_item_id,
       s.work_item_type,
       s.title,
       s.state,
       s.assignee_identity_id,
       s.parent_id,
       s.iteration_path,
       s.area_path,
       s.priority,
       s.tags_raw,
       s.created_at,
       s.changed_at,
       s.revision,
       s.is_fixture,
       s.first_seen_at,
       s.updated_at,
       coalesce(st.category, 'Unknown') AS state_category,
       CASE WHEN s.parent_id IS NOT NULL THEN p.work_item_id IS NOT NULL END AS parent_in_scope
FROM work_item_snapshot s
LEFT JOIN work_item_type_states st
    ON st.organization = s.organization AND st.project = s.project AND st.work_item_type = s.work_item_type AND st.state = s.state
LEFT JOIN work_item_snapshot p
    ON p.organization = s.organization AND p.project = s.project AND p.work_item_id = s.parent_id AND p.gone_at IS NULL
WHERE s.gone_at IS NULL;

--changeset dashboard:006-rpt-work-item-snapshot runOnChange:true splitStatements:false
-- Every item in the snapshot, including ones that are gone: filter on gone_at IS NULL for
-- current work.
CREATE OR REPLACE VIEW rpt_work_item_snapshot AS
SELECT s.organization,
       s.project,
       s.work_item_id,
       s.work_item_type,
       s.title,
       s.state,
       coalesce(st.category, 'Unknown') AS state_category,
       coalesce(im.canonical_identity_id, s.assignee_identity_id) AS identity_id,
       i.display_name,
       s.parent_id,
       s.iteration_path,
       s.area_path,
       s.priority,
       coalesce((SELECT array_agg(t.tag ORDER BY t.tag)
                 FROM work_item_tags t
                 WHERE t.organization = s.organization AND t.project = s.project AND t.work_item_id = s.work_item_id), '{}'::text[]) AS tags,
       s.created_at,
       s.changed_at,
       s.gone_at,
       s.gone_reason,
       s.is_fixture,
       s.assignee_identity_id AS source_identity_id
FROM work_item_snapshot s
LEFT JOIN work_item_type_states st
    ON st.organization = s.organization AND st.project = s.project AND st.work_item_type = s.work_item_type AND st.state = s.state
LEFT JOIN identity_merges im ON im.identity_id = s.assignee_identity_id
JOIN identities i ON i.identity_id = coalesce(im.canonical_identity_id, s.assignee_identity_id);

--changeset dashboard:006-rpt-work-item-findings runOnChange:true splitStatements:false
-- Open and resolved findings. Item columns are NULL once the item has left the snapshot.
CREATE OR REPLACE VIEW rpt_work_item_findings AS
SELECT f.organization,
       f.project,
       f.rule_id,
       f.work_item_id,
       s.work_item_type,
       s.title,
       s.state,
       s.state_category,
       s.identity_id,
       s.display_name,
       s.iteration_path,
       s.area_path,
       f.detail,
       f.first_seen_at,
       f.last_seen_at,
       f.resolved_at,
       s.is_fixture
FROM work_item_findings f
LEFT JOIN rpt_work_item_snapshot s
    ON s.organization = f.organization AND s.project = f.project AND s.work_item_id = f.work_item_id;

--changeset dashboard:006-work-item-grants runOnChange:true
GRANT SELECT ON ALL TABLES IN SCHEMA public TO dashboard_read;
