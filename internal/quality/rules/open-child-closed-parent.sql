-- id: open-child-closed-parent
-- severity: error
-- title: Open item under a closed parent
-- description: The parent is closed but this item is not. Reopen the parent, or close or remove this item.
SELECT c.work_item_id,
       jsonb_build_object('parent', c.parent_id) AS detail
FROM wi_current c
JOIN wi_current p ON (p.organization, p.project, p.work_item_id) = (c.organization, c.project, c.parent_id)
WHERE c.organization = $1 AND c.project = $2
  AND p.state_category = 'Completed'
  AND c.state_category NOT IN ('Completed', 'Removed', 'Unknown')
