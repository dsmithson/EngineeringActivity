-- id: parent-without-release-single
-- severity: info
-- title: Parent has no release, children agree
-- description: The parent has no release tag, and all its tagged children have the same one. Add that release tag to the parent.
-- requires-key: release
WITH rel AS NOT MATERIALIZED (
    SELECT work_item_id, tag_value
    FROM work_item_tags
    WHERE organization = $1 AND project = $2 AND tag_key = 'release'
)
SELECT p.work_item_id,
       jsonb_build_object('suggest', 'release:' || min(k.tag_value)) AS detail
FROM wi_current p
JOIN wi_current c ON (c.organization, c.project, c.parent_id) = (p.organization, p.project, p.work_item_id)
JOIN rel k ON k.work_item_id = c.work_item_id
WHERE p.organization = $1 AND p.project = $2
  AND p.state_category <> 'Removed' AND c.state_category <> 'Removed'
  AND NOT EXISTS (SELECT 1 FROM rel r WHERE r.work_item_id = p.work_item_id)
GROUP BY p.work_item_id
HAVING count(DISTINCT k.tag_value) = 1
