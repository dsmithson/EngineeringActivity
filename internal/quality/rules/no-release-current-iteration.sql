-- id: no-release-current-iteration
-- severity: warning
-- title: No release in the current sprint
-- description: The item is in the current sprint, and neither it nor any of its parents has a release tag. Removed parents and those above them do not count. Add a release tag.
-- requires-key: release
-- The current iteration is the deepest dated node that contains today ($3). Between sprints
-- that is the release node, so an item counts as being in it only when it is on exactly that
-- node, or on a node below it that has no dates of its own and no dated node in between.
-- Items in other sprints, finished or planned, are never flagged.
WITH RECURSIVE
dated AS (
    SELECT i.path, i.depth
    FROM iterations i
    WHERE i.organization = $1 AND i.project = $2
      AND i.start_date <= $3::date
      AND i.finish_date >= $3::date
),
cur AS (
    SELECT path FROM dated WHERE depth = (SELECT max(depth) FROM dated)
),
in_cur AS (
    SELECT cur.path AS path FROM cur
    UNION
    SELECT n.path
    FROM cur
    JOIN iterations n ON n.organization = $1 AND n.project = $2
     AND left(n.path, length(cur.path) + 1) = cur.path || '\'
    WHERE n.start_date IS NULL AND n.finish_date IS NULL
      AND NOT EXISTS (SELECT 1 FROM iterations a
                      WHERE a.organization = $1 AND a.project = $2
                        AND left(n.path, length(a.path) + 1) = a.path || '\'
                        AND left(a.path, length(cur.path) + 1) = cur.path || '\'
                        AND (a.start_date IS NOT NULL OR a.finish_date IS NOT NULL))
),
rel AS NOT MATERIALIZED (
    SELECT DISTINCT work_item_id
    FROM work_item_tags
    WHERE organization = $1 AND project = $2 AND tag_key = 'release'
),
cand AS (
    SELECT c.work_item_id, c.parent_id
    FROM wi_current c
    WHERE c.organization = $1 AND c.project = $2
      AND c.state_category <> 'Removed'
      AND c.iteration_path IN (SELECT path FROM in_cur)
      AND NOT EXISTS (SELECT 1 FROM rel r WHERE r.work_item_id = c.work_item_id)
),
-- Walk up from each candidate. As on the board, the chain ends at a Removed parent, and at a
-- gone one, which wi_current leaves out. The depth limit stops a parent loop.
walk (root, id, parent_id, depth) AS (
    SELECT work_item_id, work_item_id, parent_id, 0 FROM cand
    UNION ALL
    SELECT w.root, p.work_item_id, p.parent_id, w.depth + 1
    FROM walk w
    JOIN wi_current p ON (p.organization, p.project, p.work_item_id) = ($1::text, $2::text, w.parent_id)
    WHERE w.depth < 25 AND p.state_category <> 'Removed'
)
SELECT cand.work_item_id, '{}'::jsonb AS detail
FROM cand
WHERE NOT EXISTS (SELECT 1 FROM walk w JOIN rel r ON r.work_item_id = w.id WHERE w.root = cand.work_item_id)
