--liquibase formatted sql

-- Development-only fixtures for the work item snapshot (006), using the same explicit-only
-- `@dev-seed` context as 004. Everything is invented: the product is "Brindlefin", an imaginary
-- aquarium controller. Dates are relative to the current UTC date.
--
-- Fixture ownership (nothing else is touched): rows in organization 'fixture', project
-- 'FIXTURE' of the 006 tables; identities fixture:faye and fixture:gus (004 owns the other
-- fixture people and deletes these two as well); app_metadata keys
-- work_item_snapshot_version and work_item_vocab_refreshed_at.
--
-- Shape: releases 3.1.0 (finished), 3.2.0 (current) and 3.3.0 (planned), each an epic with
-- eight features. 'Sprint 7' always contains today. Ids:
--   500001-500005  epics               501rff  features, release r
--   502rkk         stories and bugs    503001+ bugs without a parent
--   51rkkt         tasks of 502rkk     509001+ hand-made cases, listed below
--
-- Each data quality rule and the only items that break it. The same list is stored in
-- work_item_findings, because the collector never runs against fixture data:
--   release-mismatch               509001, 509002
--   open-child-closed-parent       509004
--   multiple-releases              509005, 509006
--   no-release-current-iteration   509007, 509008
--   parent-without-release-single  509009
--   parent-without-release-mixed   509012
--   task-without-parent            509015, 509016
--   parent-out-of-scope            509019 (parent gone), 509020 (parent never seen)
--   version-tag-not-release        509022
--   hierarchy-skip                 509024 (task under feature), 509025 (feature under feature)
--   tag-variant                    509026 (value case), 509027 (key case), 509028 (whitespace)
-- Near misses that must not be reported: 509017 (closed task without a parent) and 509023
-- (plain version tag next to the matching release tag).

--changeset dashboard:006b-board-seed-function context:@dev-seed runOnChange:true splitStatements:false
CREATE OR REPLACE FUNCTION board_seed_refresh() RETURNS void
LANGUAGE plpgsql AS $$
DECLARE
    org constant text := 'fixture';
    proj constant text := 'FIXTURE';
    h constant timestamptz := date_trunc('hour', now());
    today constant date := (now() AT TIME ZONE 'UTC')::date;
    people constant text[] := ARRAY['fixture:ada', 'fixture:ben', 'fixture:cleo', 'fixture:dev', 'fixture:faye', 'fixture:gus'];
    areas constant text[] := ARRAY['console', 'firmware', 'cloud', 'mobile', 'field kit'];
    features constant text[] := ARRAY[
        'Tank overview', 'Pump calibration', 'Lighting schedule', 'Temperature alarms', 'Sensor pairing', 'Feeding timer', 'Backup and restore', 'User accounts',
        'Reef mode', 'Dosing planner', 'Water change log', 'History charts', 'Leak detection', 'Remote access', 'Notification settings', 'Firmware updates',
        'Multi-tank dashboard', 'Wave patterns', 'Energy report', 'Maintenance calendar', 'Livestock journal', 'Voice control', 'Sharing links', 'Spare parts list'];
BEGIN
    -- 1. Remove previous fixture rows only (tags cascade).
    DELETE FROM work_item_findings WHERE organization = org AND project = proj;
    DELETE FROM work_item_snapshot WHERE organization = org AND project = proj;
    DELETE FROM work_item_type_states WHERE organization = org AND project = proj;
    DELETE FROM iterations WHERE organization = org AND project = proj;

    -- 2. Two more people, for six in total. They have no commits, pull requests or task
    --    events, so they never appear in the activity charts or their contributor list.
    INSERT INTO identities (identity_id, kind, display_name, unique_name) VALUES
        ('fixture:faye', 'fixture', 'Faye Fixture (Test)', 'faye@fixture.invalid'),
        ('fixture:gus', 'fixture', 'Gus Fixture (Docs)', 'gus@fixture.invalid')
        ON CONFLICT (identity_id) DO NOTHING;

    -- 3. State vocabulary.
    INSERT INTO work_item_type_states (organization, project, work_item_type, state, category, color, sort_order)
    SELECT org, proj, t.type, s.state, s.category, s.color, s.n
    FROM unnest(ARRAY['Epic', 'Feature', 'User Story', 'Bug']) AS t(type),
        (VALUES (1, 'New', 'Proposed', 'b2b2b2'), (2, 'Active', 'InProgress', '007acc'), (3, 'Resolved', 'Resolved', 'ff9d00'),
                (4, 'Closed', 'Completed', '339933'), (5, 'Removed', 'Removed', 'ffffff')) AS s(n, state, category, color)
    WHERE NOT (t.type = 'Bug' AND s.state = 'Removed')
    UNION ALL
    SELECT org, proj, 'Task', s.state, s.category, s.color, s.n
    FROM (VALUES (1, 'New', 'Proposed', 'b2b2b2'), (2, 'Active', 'InProgress', '007acc'), (3, 'On Hold', 'InProgress', 'cc293d'),
                 (4, 'In Review', 'InProgress', '5688e0'), (5, 'Ready for QA Test Build', 'InProgress', 'ff9d00'),
                 (6, 'Ready to Test', 'Resolved', 'f2cb1d'), (7, 'Closed', 'Completed', '339933'), (8, 'Removed', 'Removed', 'ffffff')) AS s(n, state, category, color);

    -- 4. Iterations: twelve contiguous two-week sprints, four per release. Sprint 7 runs from
    --    six days ago to seven days ahead, so it contains today in every time zone and stays
    --    current for a week without a reseed; Sprint 8 follows directly.
    INSERT INTO iterations (organization, project, path, name, depth, start_date, finish_date) VALUES
        (org, proj, proj, proj, 0, NULL, NULL),
        (org, proj, proj || '\Backlog', 'Backlog', 1, NULL, NULL);
    INSERT INTO iterations (organization, project, path, name, depth, start_date, finish_date)
    SELECT org, proj, proj || '\Release 3.' || r, 'Release 3.' || r, 1, today - 6 + (r - 2) * 56 - 28, today - 6 + (r - 2) * 56 + 27
    FROM generate_series(1, 3) AS r;
    INSERT INTO iterations (organization, project, path, name, depth, start_date, finish_date)
    SELECT org, proj, proj || '\Release 3.' || (n + 3) / 4 || '\Sprint ' || n, 'Sprint ' || n, 2, today - 6 + (n - 7) * 14, today + 7 + (n - 7) * 14
    FROM generate_series(1, 12) AS n;

    -- 5. Items. sprint NULL means the release node, or the backlog without a release (r).
    CREATE TEMP TABLE fx_item (
        id integer PRIMARY KEY, type text NOT NULL, title text NOT NULL, state text NOT NULL, who text,
        parent integer, r integer, sprint integer, tags text NOT NULL DEFAULT '', gone text
    ) ON COMMIT DROP;

    INSERT INTO fx_item (id, type, title, state, who, r, tags) VALUES
        (500001, 'Epic', 'Brindlefin 3.1: first setup', 'Closed', 'fixture:ada', 1, 'release:3.1.0'),
        (500002, 'Epic', 'Brindlefin 3.2: daily care', 'Active', 'fixture:cleo', 2, 'release:3.2.0'),
        (500003, 'Epic', 'Brindlefin 3.3: many tanks', 'New', 'fixture:cleo', 3, 'release:3.3.0'),
        (500004, 'Epic', 'Printed manual refresh', 'Resolved', 'fixture:gus', NULL, ''),
        (500005, 'Epic', 'Desktop widget', 'Removed', NULL, NULL, '');

    -- Features carry effort and value. Some have no area of their own: 3.2's fourth and
    -- seventh have it on their tasks only (roll-up), 3.1's eighth has none anywhere.
    INSERT INTO fx_item (id, type, title, state, who, parent, r, tags)
    SELECT 501000 + r * 100 + f, 'Feature', features[(r - 1) * 8 + f + 1],
        CASE WHEN r = 1 OR (r = 2 AND f = 0) THEN 'Closed' WHEN r = 2 AND f = 1 THEN 'Resolved' WHEN r = 2 THEN 'Active' ELSE 'New' END,
        people[1 + (r + f) % 6], 500000 + r, r,
        concat_ws('; ',
            CASE WHEN (r = 2 AND f IN (3, 6)) OR (r = 1 AND f = 7) THEN NULL
                 WHEN r = 2 AND f = 4 THEN 'area:cloud; area:mobile'
                 ELSE 'area:' || areas[1 + (r + f) % 5] END,
            'effort:' || (ARRAY['S', 'M', 'L'])[1 + (r + f) % 3], 'release:3.' || r || '.0', 'value:' || (ARRAY['high', 'medium', 'low'])[1 + f % 3])
    FROM generate_series(1, 3) AS r, generate_series(0, 7) AS f;

    -- Stories and bugs, spread over the features (f) in rounds (j). Release 3.3's last
    -- feature has no children.
    INSERT INTO fx_item (id, type, title, state, who, parent, r, sprint, tags)
    SELECT 502000 + r * 100 + k, CASE WHEN k % 4 = 3 THEN 'Bug' ELSE 'User Story' END,
        CASE WHEN k % 4 = 3
            THEN (ARRAY['Stale values shown in', 'Wrong units in', 'Layout breaks in', 'Slow response in'])[1 + j % 4]
            ELSE (ARRAY['Remember the last view in', 'Show validation errors in', 'Support undo in', 'Write help text for',
                        'Handle a lost connection in', 'Add export to', 'Add keyboard shortcuts to', 'Improve loading time of'])[1 + j]
        END || ' ' || lower(features[(r - 1) * 8 + f + 1]),
        CASE WHEN r = 1 OR (r = 2 AND (f < 2 OR j < 2)) THEN 'Closed'
             WHEN r = 2 AND j < 6 THEN (ARRAY['New', 'Active', 'Resolved', 'Closed'])[1 + (j + f) % 4]
             ELSE 'New' END,
        CASE WHEN r = 3 AND k % 3 <> 0 THEN NULL ELSE people[1 + (k + j) % 6] END,
        501000 + r * 100 + f, r,
        CASE WHEN r = 1 THEN 1 + j / 2
             WHEN r = 2 THEN CASE WHEN j = 0 THEN 5 WHEN j = 1 THEN 6 WHEN j < 6 OR f < 2 THEN 7 ELSE 8 END
             WHEN j < 4 THEN 9 + j END,
        concat_ws('; ', CASE WHEN k % 13 = 5 THEN 'hotfix' END, CASE WHEN k % 17 = 4 THEN 'needs-docs' END,
            -- One in ten takes its release from the feature.
            CASE WHEN k % 10 <> 9 THEN 'release:3.' || r || '.0' END)
    FROM (SELECT r, k, k % 8 AS f, k / 8 AS j FROM generate_series(1, 3) AS r, generate_series(0, 63) AS k) AS s
    WHERE r = 1 OR (r = 2 AND k < 56) OR (r = 3 AND k < 40 AND f < 7);

    INSERT INTO fx_item (id, type, title, state, who, r, sprint, tags)
    SELECT 503001 + n, 'Bug', (ARRAY['Clock drifts after power loss', 'Alarm repeats after it is cleared', 'Label cut off on small screens', 'Settings page opens twice',
                                     'Graph ignores the selected range', 'Wrong icon for salt water tanks', 'Pairing code expires too soon'])[1 + n % 7]
            || ' (' || (ARRAY['console', 'phone app'])[1 + n / 7] || ')',
        CASE WHEN n < 7 THEN 'Closed' ELSE (ARRAY['New', 'Active', 'Resolved', 'Closed'])[1 + n % 4] END,
        people[1 + n % 6], CASE WHEN n < 7 THEN 1 ELSE 2 END, CASE WHEN n < 7 THEN 1 + n % 4 ELSE 7 END,
        CASE WHEN n < 7 THEN 'release:3.1.0' ELSE 'area:' || areas[1 + n % 5] || '; release:3.2.0' END
    FROM generate_series(0, 13) AS n;

    -- Tasks follow their story's state. A task has its own release tag only when its story
    -- does, and one in six leaves it to the story.
    INSERT INTO fx_item (id, type, title, state, who, parent, r, sprint, tags)
    SELECT 510000 + (s.id - 502000) * 10 + t, 'Task', (ARRAY['Implement', 'Test', 'Design'])[1 + t] || ': ' || s.title,
        CASE WHEN (n * 3 + t) % 29 = 0 THEN 'Removed'
             WHEN s.state = 'Active' THEN (ARRAY['Active', 'On Hold', 'In Review', 'Ready for QA Test Build', 'Ready to Test', 'Closed', 'New'])[1 + (n + n / 8 * 2 + t * 3) % 7]
             WHEN s.state = 'Resolved' THEN (ARRAY['Closed', 'Ready to Test', 'Closed'])[1 + t]
             ELSE s.state END,
        CASE WHEN s.who IS NULL OR (n + t) % 9 = 0 THEN NULL ELSE people[1 + (n + t * 2) % 6] END,
        s.id, s.r, s.sprint,
        concat_ws('; ', CASE WHEN f.tags NOT LIKE '%area:%' AND s.r = 2 THEN 'area:' || areas[1 + (n + t) % 3] END,
            CASE WHEN s.tags LIKE '%release:%' AND (n + t) % 6 <> 5 THEN 'release:3.' || s.r || '.0' END)
    FROM (SELECT *, id % 100 AS n FROM fx_item WHERE id BETWEEN 502000 AND 502999) AS s
    JOIN fx_item f ON f.id = s.parent, generate_series(0, 2) AS t
    WHERE t < CASE WHEN s.r = 1 THEN 3 WHEN s.r = 3 THEN (n % 2) WHEN s.sprint = 7 THEN 2 + n % 2 ELSE 2 END;

    -- Hand-made cases (see the header).
    INSERT INTO fx_item (id, type, title, state, who, parent, r, sprint, tags, gone) VALUES
        (509001, 'Bug', 'Dosing planner rounds small amounts to zero', 'Active', 'fixture:ben', 501202, 2, 7, 'release:3.3.0', NULL),
        (509002, 'User Story', 'Show two tanks side by side', 'New', 'fixture:cleo', 501300, 3, 9, 'release:3.2.0', NULL),
        (509003, 'User Story', 'Compare two weeks of history', 'Closed', 'fixture:ada', 501203, 2, 6, 'release:3.2.0', NULL),
        (509004, 'Task', 'Update the history chart help page', 'Active', 'fixture:gus', 509003, 2, 6, 'release:3.2.0', NULL),
        (509005, 'Bug', 'Leak alarm sounds only once', 'Active', 'fixture:dev', 501204, 2, 7, 'release:3.2.0; release:3.3.0', NULL),
        (509006, 'Bug', 'Pump speed resets after an update', 'Closed', 'fixture:ben', NULL, 1, 4, 'release:3.1.0; release:3.2.0', NULL),
        (509007, 'Bug', 'Phone app shows yesterday''s temperature', 'Active', 'fixture:dev', NULL, 2, 7, 'area:mobile', NULL),
        (509008, 'Task', 'Reproduce with an old phone', 'Active', 'fixture:faye', 509007, 2, 7, '', NULL),
        (509009, 'Feature', 'Quick start guide', 'Active', 'fixture:gus', 500002, 2, NULL, 'effort:S; value:medium', NULL),
        (509010, 'User Story', 'Write the first-week checklist', 'Active', 'fixture:gus', 509009, 2, 7, 'release:3.2.0', NULL),
        (509011, 'User Story', 'Add photos to the setup steps', 'New', 'fixture:gus', 509009, 2, 8, 'release:3.2.0', NULL),
        (509012, 'Feature', 'Accessible colors', 'Active', 'fixture:cleo', 500002, 2, NULL, 'effort:M; value:high', NULL),
        (509013, 'User Story', 'High contrast theme for the console', 'Resolved', 'fixture:cleo', 509012, 2, 7, 'release:3.2.0', NULL),
        (509014, 'User Story', 'High contrast theme for the phone app', 'New', NULL, 509012, 3, 10, 'release:3.3.0', NULL),
        (509015, 'Task', 'Order replacement probes for the test tank', 'Active', 'fixture:faye', NULL, 2, 7, 'release:3.2.0', NULL),
        (509016, 'Task', 'Sort the cable drawer', 'New', NULL, NULL, NULL, NULL, '', NULL),
        (509017, 'Task', 'Clean the test tank', 'Closed', 'fixture:faye', NULL, 2, 6, 'release:3.2.0', NULL),
        (509018, 'User Story', 'Custom alarm sounds', 'Active', 'fixture:dev', 501206, 2, 7, 'release:3.2.0', 'deleted'),
        (509019, 'Task', 'Record sample alarm sounds', 'Active', 'fixture:dev', 509018, 2, 7, 'release:3.2.0', NULL),
        (509020, 'User Story', 'Shared sign-in page', 'New', 'fixture:cleo', 599999, 2, 8, 'release:3.2.0', NULL),
        (509021, 'Task', 'Moved to another project', 'New', NULL, NULL, 2, 5, 'release:3.2.0', 'not_listed'),
        (509022, 'Bug', 'Setup skips the language step', 'Closed', 'fixture:ada', NULL, 1, 4, '3.1.0', NULL),
        (509023, 'Bug', 'Setup asks for the time zone twice', 'Closed', 'fixture:ada', NULL, 1, 4, '3.1.0; release:3.1.0', NULL),
        (509024, 'Task', 'Check remote access from a slow network', 'Active', 'fixture:faye', 501205, 2, 7, 'release:3.2.0', NULL),
        (509025, 'Feature', 'Seasonal wave patterns', 'New', 'fixture:ben', 501301, 3, NULL, 'area:firmware; effort:M; release:3.3.0; value:low', NULL),
        (509026, 'User Story', 'Group notifications by tank', 'New', 'fixture:cleo', 501206, 2, 8, 'area:Cloud; release:3.2.0', NULL),
        (509027, 'User Story', 'Resume an interrupted firmware update', 'New', 'fixture:ben', 501207, 2, 8, 'Area:firmware; release:3.2.0', NULL),
        (509028, 'User Story', 'Update firmware from the field kit', 'New', 'fixture:ben', 501207, 2, 8, 'area:field  kit; release:3.2.0', NULL),
        (509029, 'User Story', 'Text message notifications', 'Removed', 'fixture:dev', 501206, 2, 7, 'release:3.2.0', NULL),
        (509030, 'Task', 'Compare text message providers', 'Removed', 'fixture:dev', 509029, 2, 7, 'release:3.2.0', NULL),
        -- A value containing a colon, then tags that look like key:value but are plain.
        (509031, 'User Story', 'Print a spare sensor bracket', 'New', 'fixture:gus', 501204, 2, 8, 'url:https://docs.fixture.invalid/bracket; 3d:print; :oops; hotfix; release:3.2.0', NULL),
        (509032, 'Feature', 'Fax reports', 'Removed', NULL, 500003, 3, NULL, 'release:3.3.0', NULL);

    INSERT INTO work_item_snapshot (organization, project, work_item_id, work_item_type, title, state, assignee_identity_id, parent_id,
        iteration_path, area_path, priority, tags_raw, created_at, changed_at, revision, gone_at, gone_reason, is_fixture, first_seen_at, updated_at)
    SELECT org, proj, d.id, d.type, d.title, d.state, coalesce(d.who, 'unassigned'), d.parent, d.path,
        proj || (ARRAY['\Console', '\Device', '\Services', ''])[1 + d.id % 4],
        CASE WHEN d.type <> 'Epic' THEN 1 + d.id % 4 END, d.tags, d.created, greatest(d.changed, d.created),
        CASE d.state WHEN 'New' THEN 1 ELSE 2 + d.id % 7 END,
        CASE WHEN d.gone IS NOT NULL THEN h - interval '2 days' END, d.gone, true, d.created, h
    FROM (
        SELECT f.*, i.path,
            -- Created before its sprint; last changed when the sprint ended, or within the
            -- past week. Never in the future.
            least(coalesce(i.start_date, today) - 10, today - 20) + make_interval(hours => 8 + f.id % 9) AS created,
            least(coalesce(i.finish_date, today)::timestamptz, h - make_interval(hours => 1 + f.id % 150)) AS changed
        FROM fx_item f
        JOIN iterations i ON i.organization = org AND i.project = proj AND i.path = proj
            || CASE WHEN f.r IS NULL THEN '\Backlog' WHEN f.sprint IS NULL THEN '\Release 3.' || f.r
                    ELSE '\Release 3.' || (f.sprint + 3) / 4 || '\Sprint ' || f.sprint END
    ) AS d;

    -- 6. Tags, parsed as the collector does: split on ';', drop case-insensitive repeats, then
    --    split at the first colon if what precedes it is a valid key.
    INSERT INTO work_item_tags (organization, project, work_item_id, tag, tag_key, tag_value)
    SELECT org, proj, t.id, t.tag, lower(m.kv[1]), m.kv[2]
    FROM (
        SELECT DISTINCT ON (f.id, lower(btrim(p.piece))) f.id, btrim(p.piece) AS tag
        FROM fx_item f, regexp_split_to_table(f.tags, ';') WITH ORDINALITY AS p(piece, n)
        WHERE btrim(p.piece) <> '' ORDER BY f.id, lower(btrim(p.piece)), p.n
    ) AS t
    LEFT JOIN LATERAL regexp_match(t.tag, '^([A-Za-z][A-Za-z0-9_-]*)\s*:\s*(\S.*)$') AS m(kv) ON true;

    -- 7. Open findings, plus two that were fixed recently.
    INSERT INTO work_item_findings (organization, project, rule_id, work_item_id, detail, first_seen_at, last_seen_at, resolved_at)
    SELECT org, proj, rule, id, detail::jsonb, h - make_interval(days => days), h - make_interval(days => coalesce(fixed, 0)), h - make_interval(days => fixed)
    FROM (VALUES
        ('release-mismatch', 509001, '{"own": ["3.3.0"], "parent": 501202, "parentRelease": ["3.2.0"]}', 9, NULL::integer),
        ('release-mismatch', 509002, '{"own": ["3.2.0"], "parent": 501300, "parentRelease": ["3.3.0"]}', 3, NULL),
        ('open-child-closed-parent', 509004, '{"parent": 509003}', 7, NULL),
        ('multiple-releases', 509005, '{"releases": ["3.2.0", "3.3.0"]}', 5, NULL),
        ('multiple-releases', 509006, '{"releases": ["3.1.0", "3.2.0"]}', 15, NULL),
        ('no-release-current-iteration', 509007, '{}', 2, NULL),
        ('no-release-current-iteration', 509008, '{}', 1, NULL),
        ('parent-without-release-single', 509009, '{"suggest": "release:3.2.0"}', 12, NULL),
        ('parent-without-release-mixed', 509012, '{"childReleases": ["3.2.0", "3.3.0"]}', 12, NULL),
        ('task-without-parent', 509015, '{}', 4, NULL),
        ('task-without-parent', 509016, '{}', 18, NULL),
        ('parent-out-of-scope', 509019, '{"parent": 509018}', 2, NULL),
        ('parent-out-of-scope', 509020, '{"parent": 599999}', 11, NULL),
        ('version-tag-not-release', 509022, '{"tag": "3.1.0", "suggest": "release:3.1.0"}', 18, NULL),
        ('hierarchy-skip', 509024, '{"parent": 501205, "parentType": "Feature"}', 6, NULL),
        ('hierarchy-skip', 509025, '{"parent": 501301, "parentType": "Feature"}', 14, NULL),
        ('tag-variant', 509026, '{"tag": "area:Cloud", "suggest": "area:cloud"}', 8, NULL),
        ('tag-variant', 509027, '{"tag": "Area:firmware", "suggest": "area:firmware"}', 8, NULL),
        ('tag-variant', 509028, '{"tag": "area:field  kit", "suggest": "area:field kit"}', 8, NULL),
        ('task-without-parent', 509017, '{}', 16, 6),
        ('version-tag-not-release', 509023, '{"tag": "3.1.0", "suggest": "release:3.1.0"}', 18, 3)
    ) AS v(rule, id, detail, days, fixed);

    -- 8. Every refresh moves the dates, so it counts as a new snapshot version.
    INSERT INTO app_metadata (key, value, updated_at) VALUES
        ('work_item_snapshot_version', '1', now()),
        ('work_item_vocab_refreshed_at', to_char(h AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"'), now())
        ON CONFLICT (key) DO UPDATE SET updated_at = excluded.updated_at,
            value = CASE app_metadata.key WHEN 'work_item_snapshot_version' THEN (app_metadata.value::bigint + 1)::text ELSE excluded.value END;
END
$$;

--changeset dashboard:006b-board-seed-refresh context:@dev-seed runAlways:true
-- Re-anchors the board fixtures to today on every `liquibase update` with dev-seed.
SELECT board_seed_refresh();
