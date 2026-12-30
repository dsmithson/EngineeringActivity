-- id: tag-variant
-- severity: info
-- title: Tag spelled differently elsewhere
-- description: This tag differs only in capitals or spacing from a more common tag. Change it to the common spelling.
-- Tags that differ only in case or whitespace share a canonical form. The most common spelling
-- of each form is kept; on a tie, the spelling that is already in canonical form wins, then
-- the lowest by byte order. Items with any other spelling are flagged.
WITH t AS (
    SELECT t.work_item_id, t.tag,
           CASE WHEN t.tag_key IS NULL THEN lower(regexp_replace(t.tag, '\s+', ' ', 'g'))
                ELSE t.tag_key || ':' || lower(regexp_replace(t.tag_value, '\s+', ' ', 'g')) END AS canon
    FROM work_item_tags t
    JOIN wi_current c ON (c.organization, c.project, c.work_item_id) = (t.organization, t.project, t.work_item_id)
    WHERE t.organization = $1 AND t.project = $2 AND c.state_category <> 'Removed'
),
spelling AS (
    SELECT canon, tag, count(*) AS n FROM t GROUP BY canon, tag
),
best AS (
    SELECT DISTINCT ON (canon) canon, tag
    FROM spelling
    ORDER BY canon, n DESC, (tag = canon) DESC, tag COLLATE "C"
)
SELECT DISTINCT ON (t.work_item_id) t.work_item_id,
       jsonb_build_object('tag', t.tag, 'suggest', b.tag) AS detail
FROM t
JOIN best b ON b.canon = t.canon AND b.tag <> t.tag
ORDER BY t.work_item_id, t.tag COLLATE "C"
