-- id: multiple-releases
-- severity: warning
-- title: More than one release tag
-- description: The item has two or more different release tags. Keep one, unless it really ships in more than one release.
-- requires-key: release
-- Distinct values, so "release:3.2.0" and "release: 3.2.0" on one item count once.
SELECT c.work_item_id,
       jsonb_build_object('releases', to_jsonb(array_agg(DISTINCT t.tag_value ORDER BY t.tag_value))) AS detail
FROM work_item_tags t
JOIN wi_current c ON (c.organization, c.project, c.work_item_id) = (t.organization, t.project, t.work_item_id)
WHERE t.organization = $1 AND t.project = $2 AND t.tag_key = 'release'
  AND c.state_category <> 'Removed'
GROUP BY c.work_item_id
HAVING count(DISTINCT t.tag_value) >= 2
