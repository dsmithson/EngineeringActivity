-- id: release-mismatch
-- severity: error
-- title: Release differs from the parent's
-- description: This item and its parent both have release tags, but no release in common. Change one of them so they agree.
-- requires-key: release
WITH rel AS NOT MATERIALIZED (
    SELECT organization, project, work_item_id, array_agg(DISTINCT tag_value ORDER BY tag_value) AS releases
    FROM work_item_tags
    WHERE organization = $1 AND project = $2 AND tag_key = 'release'
    GROUP BY 1, 2, 3
)
SELECT c.work_item_id,
       jsonb_build_object('own', to_jsonb(cr.releases), 'parent', c.parent_id, 'parentRelease', to_jsonb(pr.releases)) AS detail
FROM wi_current c
JOIN wi_current p ON (p.organization, p.project, p.work_item_id) = (c.organization, c.project, c.parent_id)
JOIN rel cr ON (cr.organization, cr.project, cr.work_item_id) = (c.organization, c.project, c.work_item_id)
JOIN rel pr ON (pr.organization, pr.project, pr.work_item_id) = (p.organization, p.project, p.work_item_id)
WHERE c.organization = $1 AND c.project = $2
  AND c.state_category <> 'Removed' AND p.state_category <> 'Removed'
  -- Flag only when the two sets share no value.
  AND NOT (cr.releases && pr.releases)
