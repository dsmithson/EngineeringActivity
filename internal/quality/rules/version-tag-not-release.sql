-- id: version-tag-not-release
-- severity: info
-- title: Version tag without a release tag
-- description: A tag such as 3.2.0 looks like a release, but the item has no matching release tag. Add release:3.2.0 and keep the old tag, which saved queries may still use.
-- requires-key: release
SELECT t.work_item_id,
       jsonb_build_object('tag', min(t.tag), 'suggest', 'release:' || regexp_replace(min(t.tag), '^v', '')) AS detail
FROM work_item_tags t
JOIN wi_current c ON (c.organization, c.project, c.work_item_id) = (t.organization, t.project, t.work_item_id)
WHERE t.organization = $1 AND t.project = $2
  AND t.tag_key IS NULL
  AND t.tag ~ '^v?[0-9]+\.[0-9]+(\.[0-9]+)*$'
  AND c.state_category <> 'Removed'
  AND NOT EXISTS (SELECT 1 FROM work_item_tags r
                  WHERE (r.organization, r.project, r.work_item_id) = (t.organization, t.project, t.work_item_id)
                    AND r.tag_key = 'release'
                    AND regexp_replace(r.tag_value, '^v', '') = regexp_replace(t.tag, '^v', ''))
GROUP BY t.work_item_id
