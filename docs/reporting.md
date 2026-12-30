# Reporting data contract

The collector stores typed facts in PostgreSQL; reports and the web API read them through the
`rpt_*` views and helper functions defined in `db/changelog/changes/003-reporting-views.sql` and
later changelog files.
Those views are the stable contract: columns may be added, but not renamed or removed without a
note here. Claude instances can use the `activity-dataviz` skill (`.claude/skills/`), which
encodes the rules below.

## Coverage

`rpt_collection_status` lists, per source (`commits`, `pull_requests`, `tasks`, `work_items`) and scope
(repository id or project):

- `coverage_start` — earliest instant a successful run (normally a backfill) has covered.
- `watermark` — facts are complete up to (exclusive) this instant.

Report only on `[coverage_start, watermark)`. Work items changed inside the covered period carry
their full history, so task events older than `coverage_start` exist but are incomplete.
`work_items` is the work item snapshot: current state only, as of its `watermark`.
Branches deleted or force-pushed before the first collection may be missing from history.

## Views

| View | Grain | Notes |
| --- | --- | --- |
| `rpt_identities` | identity | ADO identities (GUID ids), `unassigned`, `unknown`; `groups`, `emails`, `is_service` |
| `rpt_commits` | unique commit per repository | Deduplicated across branches. Attributed to Git author mapped by email alias; unmapped authors are `git:<email>` with a "(Git)" display name. `ai_tools` from the message. |
| `rpt_commit_files` | file-change occurrence | Non-merge commits only, diff against first parent (empty tree for roots), rename-aware. `category` from `file_category(path)`. |
| `rpt_pull_requests` | pull request | Creator attribution; completion snapshot statistics (merge base → source at completion); `cycle_hours`. |
| `rpt_task_events` | created/completed event | Completion = entering the configured completion states from outside them; assignee at that revision. |
| `rpt_daily_activity` | UTC day × identity | Convenience rollup of the above; commit metrics exclude merges. |
| `rpt_unmapped_git_authors` | Git email | Emails without an alias plus candidate identities by display-name match (suggestions only). |
| `rpt_collection_status` | source × scope | Coverage and freshness. |
| `rpt_work_item_snapshot` | work item | Current state of epics, features, stories, bugs and tasks: `state_category`, assignee (merged identity), `parent_id`, `tags` (text array). Includes items that are gone. |
| `rpt_work_item_findings` | quality rule × work item | Open and resolved data-quality findings; `detail` (jsonb) depends on the rule. |

### Work item snapshot

The snapshot holds what each work item looks like now. For history, such as when a task was
completed, use `rpt_task_events`; the two are collected separately and can be joined on
`(organization, project, work_item_id)`.

- Filter on `gone_at IS NULL` for current work. Items deleted from the project or moved out of it
  keep their row for a while, with a `gone_reason` of `deleted` or `not_listed`.
- `state_category` is the Azure DevOps category (`Proposed`, `InProgress`, `Resolved`,
  `Completed`, `Removed`), or `Unknown` when the state is not in the collected vocabulary. Leave
  `Removed` out of totals and percentages.
- `changed_at` is not a reliable change marker: moving an item to another parent can leave it
  untouched.
- An item can carry several values for one tag key, and the same value twice in different spellings
  (`release:3.2.0` and `release: 3.2.0`). Use `count(DISTINCT work_item_id)` when grouping by tag.
- An open finding has `resolved_at IS NULL`. Item columns are NULL once the item has left the snapshot.

`work_item_tags` has one row per tag, with `key:value` tags split into `tag_key` (lowercase) and
`tag_value`. For example, stories and bugs closed per release:

```sql
SELECT t.tag_value AS release,
       count(DISTINCT s.work_item_id) FILTER (WHERE s.state_category = 'Completed') AS closed,
       count(DISTINCT s.work_item_id) AS total
FROM rpt_work_item_snapshot s
JOIN work_item_tags t USING (organization, project, work_item_id)
WHERE t.tag_key = 'release' AND s.gone_at IS NULL AND s.state_category <> 'Removed'
  AND s.work_item_type IN ('User Story', 'Bug')
GROUP BY 1 ORDER BY 1;
```

## Work item API

Two read-only endpoints serve the tag board, constellation and quality pages. They sit behind
the same Basic authentication and Content-Security-Policy as the rest of the API. Both are
`GET`, return JSON, and in demo mode return an empty graph with `"dataset": "demo"`.

### `GET /api/v1/work-items`

Query: `removed=1` includes items whose state category is `Removed`; `gone=1` includes items
deleted from or no longer listed in the project (each such item has `"gone": "deleted"` or
`"not_listed"`). Any other value of either is a 400.

The browser computes percentages from the whole graph, so nothing else is ever left out:
without the flags only Removed and gone items are missing, and `omitted` says how many.
`truncated` is true only when the cap of 50,000 items cut the set (the newest by changed date
are kept). An item whose parent is missing from the payload has `pin: false`.

```jsonc
{
  "dataset": "fixture", "project": "FIXTURE",
  "itemUrlBase": "https://dev.azure.com/example-org/FIXTURE/_workitems/edit/",  // append the id; "" = no links configured
  "truncated": false, "omitted": {"removed": 16, "gone": 2},
  "types": [{"name": "Feature", "level": "feature", "states": [{"name": "New", "category": "Proposed", "color": "b2b2b2"}]}],
  "levels": {"feature": ["Feature"], "story": ["User Story", "Bug"], "task": ["Task"]},
  "people": [{"id": "fixture:ada", "name": "Ada Fixture (Dev)", "isService": false}],
  "iterations": {"current": "FIXTURE\\Release 3.2\\Sprint 7", "currentIsFallback": false,
                 "nodes": [{"path": "...", "name": "Sprint 7", "depth": 2, "start": "2026-12-24", "finish": "2027-01-06"}]},
  "areaPaths": ["FIXTURE\\Console"],
  "tagKeys": [{"key": "release", "uses": 446, "values": [{"value": "3.1.0", "count": 219}]}],
  "plainTags": [{"tag": "hotfix", "count": 12}],
  "items": [{"id": 502101, "t": 1, "title": "...", "st": "Active", "a": 0, "p": 501101, "pin": true,
             "it": 7, "ap": 0, "pri": 2, "ch": "2026-12-01T10:00:00Z", "tags": [["release", "3.2.0"], [null, "hotfix"]]}]
}
```

- `t`, `a`, `it`, `ap` index `types`, `people`, `iterations.nodes` and `areaPaths`; `-1` means none
  (unassigned, no iteration, no area path). `a` follows identity merges.
- A state the vocabulary does not list is added with category `Unknown`; an iteration path that is
  not in the tree gets a node without dates.
- `tags` are `[key, value]` pairs (key lowercase) or `[null, tag]` for plain tags, one entry per
  distinct pair, so `release:3.2.0` and `release: 3.2.0` on one item appear once. `uses` and `count`
  are numbers of distinct items, never tag rows. An item can have several values for one key.
- `iterations.current` is the deepest node with both dates that contains today in the zone
  `BOARD_TIME_ZONE` (default UTC); otherwise the dated node that started most recently; otherwise `null`.
  The collector's `no-release-current-iteration` rule uses the same setting, so give the web server
  and the collector the same value. Findings change on the first `work_items` run after local
  midnight, a little after the API does.
- `iterations.currentIsFallback` is `true` when no node contains today, for example on a weekend
  between sprints, and `current` is the one that started most recently. The rule flags nothing then.
  It is `false` when `current` contains today and when `current` is `null`.
- A dated release node that contains today between its sprints is a real match, not a fallback. The
  board then includes every sprint under that node, while the rule checks only items on the node
  itself and on undated nodes below it.
- `itemUrlBase` is built from `AZURE_DEVOPS_URL` (or `AZURE_DEVOPS_ORG`) and the snapshot's project;
  nothing else about the Azure DevOps environment is exposed.

### `GET /api/v1/work-items/quality`

Open findings, findings resolved in the last 90 days, headline counts and the rules. Findings carry
ids only; join titles from `/api/v1/work-items?gone=1`.

```jsonc
{ "dataset": "fixture",
  "rulesAvailable": true,
  "rules": [
    {"id": "open-child-closed-parent", "severity": "error", "title": "Open item under a closed parent",
     "description": "The parent is closed but this item is not. Reopen the parent, or close or remove this item.", "count": 1},
    {"id": "release-mismatch", "severity": "error", "title": "...", "description": "...", "count": 2}
    // ... 11 rules in all: errors first, then warnings, then info, each group by id
  ],
  "findings": [{"rule": "hierarchy-skip", "id": 509024, "detail": {"parent": 501205, "parentType": "Feature"}, "firstSeen": "2026-12-24T22:00:00Z"}],
  "recentlyResolved": [{"rule": "task-without-parent", "id": 509017, "detail": {}, "firstSeen": "2026-12-14T22:00:00Z", "resolvedAt": "2026-12-24T22:00:00Z"}],
  "stats": {"items": 564, "removed": 16, "gone": 2, "bugsWithoutParent": 18} }
```

`rules` lists every embedded data-quality rule (`internal/quality/rules/*.sql`) with its severity, title
and description (which says what to change) and the number of open findings, 0 included.

Pages must not assume that every rule id they meet is in `rules`:

- A finding whose rule this build does not know (for example one left by a newer release) is still
  listed in `findings`, and `rules` gets an extra entry for it after the known rules with only its `id`
  and `count`; `severity`, `title` and `description` are null.
- `recentlyResolved` can name a rule that is no longer in `rules`, for instance one that was removed or
  renamed in the last 90 days. Resolved findings are not counted in `rules`, and no extra entry is added
  for them, so look the rule up and fall back to its id.
- `rulesAvailable` is `false` only when no catalog is wired in, which the shipped server never does; every
  rule then looks like the unknown case above.

### Caching and compression

Responses carry `Cache-Control: private, no-cache` and a weak `ETag` of the form
`W/"<version>-<removed>-<gone>-<fingerprint>-<build>"`. The version is `work_item_snapshot_version`,
which the collector raises whenever a snapshot row changes. The fingerprint is a hash of everything the
payload shows (parent, tags, state, assignee, iteration, vocabularies, the flags, `BOARD_TIME_ZONE`
and the current date there), so a parent-only change, which leaves revision, changed date and row count
alone, still changes the tag. The last part hashes the app version and the Azure DevOps link
configuration, so an upgrade or turning links on invalidates cached copies. The quality tag also
covers the findings, the counts, the app version and the rule text. Send `If-None-Match` to get `304`
with no body when nothing changed.

The payloads carry no freshness time, because a cached body would show a stale one. For "data as of",
read `lastSuccess` of the `work_items` source in `/api/v1/status`, and show nothing when there is no such
checkpoint (as with the dev-seed data). Bodies are gzipped when `Accept-Encoding` allows it; the other
endpoints are not compressed.

```bash
curl -s -u "$USER:$PASS" -H 'Accept-Encoding: gzip' --compressed -D - http://localhost:8080/api/v1/work-items | head -20
curl -s -u "$USER:$PASS" -H 'If-None-Match: W/"12-16-2-0b3e7d9d4e0c316ab337"' -o /dev/null -w '%{http_code}\n' http://localhost:8080/api/v1/work-items
curl -s -u "$USER:$PASS" 'http://localhost:8080/api/v1/work-items?removed=1&gone=1' | jq '.items | length'
```

Sample responses from the dev-seed data are in `tests/fixtures/work-items.json` and
`tests/fixtures/work-items-quality.json`.

## Semantics

- Timestamps are `timestamptz` UTC instants. Commit time is the committer timestamp (author time is also stored).
- Statistics that could not be computed are NULL with a `stats_status` of `partial_binary`, `unavailable`, `pending`, or `merge` — never zero.
- Binary files count toward `files_changed`/`binary_files` but have no line counts.
- Merge commits carry no diff and are excluded from commit counts and churn.
- PR and commit metrics are overlapping views of the same work; never add them together.
- `ai_tools(message)` detects AI co-author trailers and tool banners (Claude, Copilot, Codex/OpenAI, Cursor, Gemini, Aider, Devin). It is a **lower bound**: many people strip trailers.
- `file_category(path)` buckets: `hdl`, `fpga_project`, `software`, `config_build_ui`, `docs`, `generated_vendor`, `binary_asset`, `other`. Exclude `generated_vendor` and `binary_asset` from line-based productivity measures.
- Service/build identities are kept but flagged `is_service`.

## Work areas

Each changed file is classified by `work_area(path)`: the first matching row of
`work_area_rules` (lowest `priority`, PostgreSQL regex on the lowercased path), otherwise
`other`. The starter areas (`work_areas`) are Frontend & UI, Backend & services, Tools &
scripts, Shared libraries (kind `software`); Firmware (`firmware`); FPGA & hardware (`fpga`);
Build & CI, Docs & plans (`support`); Vendored, generated & other (`other`: node_modules,
third_party/, vendor/, lock/minified/designer files, unmatched paths). They are a generic
example: edit the rows and rules to match your repositories' layout (below).

`commit_work_areas` stores one row per commit and area with `files`, `lines`, `is_primary`,
`source` (`rule`, later `llm`/`manual`), `rules_version`, and `tagged_at`. The primary area is the
one with the most changed files (ignoring `other` unless nothing else was touched), so
`count(*) WHERE is_primary` adds up to non-merge commits. `rpt_commit_work_areas` joins identity
and AI markers.

Changing rules is a data edit; the statement trigger bumps `app_metadata.work_area_rules_version`
and `SELECT refresh_work_area_tags()` (also run by every collector run and every migration)
re-tags stale commits:

```sql
INSERT INTO work_area_rules (priority, area, pattern, note) VALUES (45, 'tools', '(^|/)devtools/', 'internal dev tooling');
SELECT refresh_work_area_tags();
SELECT path, work_area(path) FROM (VALUES ('firmware/motor/main.c'), ('web/client/node_modules/x.js')) v(path);
```

## Administration (writes — run deliberately)

Contributor groups are maintained by people, never by the collector:

```sql
INSERT INTO contributor_groups (group_name, description) VALUES ('fpga', 'FPGA engineers');
INSERT INTO contributor_group_members (group_name, identity_id, valid_from)
SELECT 'fpga', identity_id, DATE '2024-10-01' FROM rpt_identities WHERE display_name = 'Jane Example';
```

Map a Git email to an Azure identity (re-credits all history immediately because attribution is
resolved at query time; `manual` aliases are never overwritten by the collector):

```sql
INSERT INTO identity_aliases (email, identity_id, source) VALUES ('jane@personal.example', '<ado-guid>', 'manual')
ON CONFLICT (email) DO UPDATE SET identity_id = excluded.identity_id, source = 'manual', updated_at = now();
```

One person may have several Azure identities (re-created accounts, guest accounts, UPN-reuse
"OIDCONFLICT" duplicates). Merge secondary identities into one canonical identity; all `rpt_*`
views, the dashboard filter, and the contributor list then treat them as one person. Merges are
one level deep (enforced by a trigger) and resolved at query time, so deleting a merge row
undoes it. Each view keeps the pre-merge id in `source_identity_id`.

```sql
INSERT INTO identity_merges (identity_id, canonical_identity_id, note)
VALUES ('<secondary-ado-guid>', '<canonical-ado-guid>', 'why, confirmed by whom, when');
```

Find candidates with `SELECT display_name, array_agg(identity_id) FROM identities WHERE kind = 'ado'
GROUP BY 1 HAVING count(*) > 1` and by comparing `unique_name` values; confirm with the person
before merging. Put group memberships on the canonical identity.

Run these with `docker compose ... exec postgres psql -U activity -d activity` (local) or a
privileged session in the cluster. `scripts/report-query.ps1` is read-only by design.

## Read-only access

Liquibase creates the `NOLOGIN` role `dashboard_read` with SELECT on all tables and views. Grant
it to a login role created outside Git, e.g. `CREATE ROLE reporting LOGIN PASSWORD '…' IN ROLE dashboard_read;`.
