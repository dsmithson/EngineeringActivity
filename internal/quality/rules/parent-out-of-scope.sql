-- id: parent-out-of-scope
-- severity: warning
-- title: Parent is missing from this project
-- description: The parent was deleted, moved to another project, or never collected. Link the item to a parent in this project.
SELECT c.work_item_id,
       jsonb_build_object('parent', c.parent_id) AS detail
FROM wi_current c
WHERE c.organization = $1 AND c.project = $2
  AND c.parent_id IS NOT NULL
  AND c.parent_in_scope = false
  AND c.state_category <> 'Removed'
