-- id: task-without-parent
-- severity: warning
-- title: Open task without a parent
-- description: The task is not closed and has no parent. Link it to a story or bug.
SELECT c.work_item_id, '{}'::jsonb AS detail
FROM wi_current c
WHERE c.organization = $1 AND c.project = $2
  AND c.work_item_type = 'Task'
  AND c.parent_id IS NULL
  AND c.state_category NOT IN ('Completed', 'Removed', 'Unknown')
