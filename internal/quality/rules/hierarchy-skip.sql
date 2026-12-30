-- id: hierarchy-skip
-- severity: info
-- title: Level skipped in the hierarchy
-- description: A task sits directly under a feature, or a feature under a feature. Put the task under a story, or the feature under an epic.
SELECT c.work_item_id,
       jsonb_build_object('parent', c.parent_id, 'parentType', p.work_item_type) AS detail
FROM wi_current c
JOIN wi_current p ON (p.organization, p.project, p.work_item_id) = (c.organization, c.project, c.parent_id)
WHERE c.organization = $1 AND c.project = $2
  AND c.state_category <> 'Removed' AND p.state_category <> 'Removed'
  AND p.work_item_type = 'Feature'
  AND c.work_item_type IN ('Task', 'Feature')
