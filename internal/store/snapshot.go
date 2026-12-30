package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/dsmithson/EngineeringActivity/internal/facts"
	"github.com/jackc/pgx/v5"
)

// The work item snapshot (db/changelog/changes/006-work-item-snapshot.sql). Every function
// here that writes must be called while holding LockSnapshot.

const (
	metaSnapshotVersion = "work_item_snapshot_version"
	metaVocabRefreshed  = "work_item_vocab_refreshed_at"
	// metaSnapshotPending exists while committed snapshot changes are not yet covered by a
	// version bump. It outlives a failed run, whose retry finds those rows unchanged.
	metaSnapshotPending = "work_item_snapshot_pending"
	// metaSnapshotPeople is a digest of the people shown on items; see peopleChanged.
	metaSnapshotPeople = "work_item_snapshot_people"
	// metaTagParser is the facts.TagParserVersion that stored tags were parsed with.
	metaTagParser = "work_item_tag_parser_version"
)

// Reasons an item is no longer live, as stored in gone_reason.
const (
	goneDeleted   = "deleted"
	goneNotListed = "not_listed"
)

// qualityTimeout limits each statement of the quality rules. Without table statistics a rule
// that normally takes milliseconds can run for minutes.
const qualityTimeout = "30s"

// goneRetention is how long items that are gone keep their row.
const goneRetention = 180 * 24 * time.Hour

// SnapshotBatch is the outcome of reading one batch of work items.
type SnapshotBatch struct {
	Items     []facts.SnapshotItem // live in the project
	Deleted   []int                // no longer returned by Azure DevOps
	NotListed []int                // now in another project, or of a type that is not collected
}

// ApplySnapshot stores one batch in a single transaction. All columns are compared:
// re-parenting can leave both revision and changed_at as they were. Deleted and NotListed
// ids without a live row are ignored; those with one count as updated.
func (s *Store) ApplySnapshot(ctx context.Context, organization, project string, b SnapshotBatch) (Counts, error) {
	var counts Counts
	err := inTx(ctx, s, func(tx pgx.Tx) error {
		counts = Counts{}
		ids := make([]int, len(b.Items))
		assignees := make([]facts.Identity, len(b.Items))
		for i, item := range b.Items {
			ids[i], assignees[i] = item.ID, item.Assignee
		}
		if err := saveIdentities(ctx, tx, assignees, false); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT work_item_id, tags_raw FROM work_item_snapshot
			WHERE organization = $1 AND project = $2 AND work_item_id = ANY($3)`, organization, project, ids)
		if err != nil {
			return err
		}
		storedTags := map[int]string{}
		var id int
		var raw string
		if _, err := pgx.ForEachRow(rows, []any{&id, &raw}, func() error { storedTags[id] = raw; return nil }); err != nil {
			return err
		}
		if err := upsertSnapshotItems(ctx, tx, organization, project, b.Items, &counts); err != nil {
			return err
		}
		if err := replaceTags(ctx, tx, organization, project, b.Items, storedTags); err != nil {
			return err
		}
		for reason, gone := range map[string][]int{goneDeleted: b.Deleted, goneNotListed: b.NotListed} {
			if len(gone) == 0 {
				continue
			}
			tag, err := tx.Exec(ctx, `UPDATE work_item_snapshot SET gone_at = CURRENT_TIMESTAMP, gone_reason = $4, updated_at = CURRENT_TIMESTAMP
				WHERE organization = $1 AND project = $2 AND work_item_id = ANY($3) AND gone_at IS NULL`, organization, project, gone, reason)
			if err != nil {
				return err
			}
			counts.Updated += int(tag.RowsAffected())
			counts.Gone += int(tag.RowsAffected())
		}
		if counts.Inserted+counts.Updated == 0 {
			return nil
		}
		return markPending(ctx, tx)
	})
	return counts, err
}

func upsertSnapshotItems(ctx context.Context, tx pgx.Tx, organization, project string, items []facts.SnapshotItem, counts *Counts) error {
	batch := &pgx.Batch{}
	for _, w := range items {
		batch.Queue(`INSERT INTO work_item_snapshot AS s (organization, project, work_item_id, work_item_type, title, state,
				assignee_identity_id, parent_id, iteration_path, area_path, priority, tags_raw, created_at, changed_at, revision)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, nullif($9, ''), nullif($10, ''), $11, $12, $13, $14, $15)
			ON CONFLICT (organization, project, work_item_id) DO UPDATE SET work_item_type = excluded.work_item_type,
				title = excluded.title, state = excluded.state, assignee_identity_id = excluded.assignee_identity_id,
				parent_id = excluded.parent_id, iteration_path = excluded.iteration_path, area_path = excluded.area_path,
				priority = excluded.priority, tags_raw = excluded.tags_raw, created_at = excluded.created_at,
				changed_at = excluded.changed_at, revision = excluded.revision, gone_at = NULL, gone_reason = NULL,
				updated_at = CURRENT_TIMESTAMP
			WHERE s.gone_at IS NOT NULL OR (s.work_item_type, s.title, s.state, s.assignee_identity_id, s.parent_id,
				s.iteration_path, s.area_path, s.priority, s.tags_raw, s.created_at, s.changed_at, s.revision)
				IS DISTINCT FROM (excluded.work_item_type, excluded.title, excluded.state, excluded.assignee_identity_id,
				excluded.parent_id, excluded.iteration_path, excluded.area_path, excluded.priority, excluded.tags_raw,
				excluded.created_at, excluded.changed_at, excluded.revision)
			RETURNING (xmax = 0)`,
			organization, project, w.ID, w.Type, w.Title, w.State, w.Assignee.ID, w.ParentID, w.IterationPath, w.AreaPath,
			w.Priority, w.TagsRaw, w.CreatedAt, w.ChangedAt, w.Revision).QueryRow(func(row pgx.Row) error {
			var inserted bool
			err := row.Scan(&inserted)
			switch {
			case errors.Is(err, pgx.ErrNoRows):
				counts.Unchanged++
			case err != nil:
				return fmt.Errorf("work item %d: %w", w.ID, err)
			case inserted:
				counts.Inserted++
			default:
				counts.Updated++
			}
			return nil
		})
	}
	return tx.SendBatch(ctx, batch).Close()
}

// replaceTags rewrites the tags of items that are new or whose raw tags differ from stored.
func replaceTags(ctx context.Context, tx pgx.Tx, organization, project string, items []facts.SnapshotItem, stored map[int]string) error {
	changed := []int{}
	rows := [][]any{}
	for _, w := range items {
		if raw, ok := stored[w.ID]; ok && raw == w.TagsRaw {
			continue
		}
		changed = append(changed, w.ID)
		for _, t := range facts.ParseTags(w.TagsRaw) {
			var key, value any
			if t.Key != "" {
				key, value = t.Key, t.Value
			}
			rows = append(rows, []any{organization, project, w.ID, t.Text, key, value})
		}
	}
	if len(changed) == 0 {
		return nil
	}
	if _, err := tx.Exec(ctx, `DELETE FROM work_item_tags WHERE organization = $1 AND project = $2 AND work_item_id = ANY($3)`,
		organization, project, changed); err != nil {
		return err
	}
	_, err := tx.CopyFrom(ctx, pgx.Identifier{"work_item_tags"},
		[]string{"organization", "project", "work_item_id", "tag", "tag_key", "tag_value"}, pgx.CopyFromRows(rows))
	return err
}

// ReparseTags parses all stored tags again if they were parsed with other rules than now.
func (s *Store) ReparseTags(ctx context.Context, organization, project string) error {
	return inTx(ctx, s, func(tx pgx.Tx) error {
		var current bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM app_metadata WHERE key = $1 AND value = $2::text)`,
			metaTagParser, strconv.Itoa(facts.TagParserVersion)).Scan(&current); err != nil || current {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT work_item_id, tags_raw FROM work_item_snapshot WHERE organization = $1 AND project = $2`, organization, project)
		if err != nil {
			return err
		}
		items, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (item facts.SnapshotItem, err error) {
			return item, row.Scan(&item.ID, &item.TagsRaw)
		})
		if err != nil {
			return err
		}
		if len(items) > 0 {
			if err := replaceTags(ctx, tx, organization, project, items, nil); err != nil {
				return err
			}
			if err := markPending(ctx, tx); err != nil {
				return err
			}
		}
		return setMetadata(ctx, tx, metaTagParser, strconv.Itoa(facts.TagParserVersion))
	})
}

func setMetadata(ctx context.Context, tx pgx.Tx, key, value string) error {
	_, err := tx.Exec(ctx, `INSERT INTO app_metadata (key, value) VALUES ($1, $2)
		ON CONFLICT (key) DO UPDATE SET value = excluded.value, updated_at = CURRENT_TIMESTAMP`, key, value)
	return err
}

func markPending(ctx context.Context, tx pgx.Tx) error {
	_, err := tx.Exec(ctx, `INSERT INTO app_metadata (key, value) VALUES ($1, 'true') ON CONFLICT (key) DO NOTHING`, metaSnapshotPending)
	return err
}

// LiveSnapshotIDs lists the items currently considered live in the project.
func (s *Store) LiveSnapshotIDs(ctx context.Context, organization, project string) ([]int, error) {
	rows, err := s.Pool.Query(ctx, `SELECT work_item_id FROM work_item_snapshot
		WHERE organization = $1 AND project = $2 AND gone_at IS NULL ORDER BY work_item_id`, organization, project)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[int])
}

// PurgeGoneItems deletes items that have been gone for longer than the retention period.
func (s *Store) PurgeGoneItems(ctx context.Context, organization, project string, now time.Time) error {
	return inTx(ctx, s, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `DELETE FROM work_item_snapshot WHERE organization = $1 AND project = $2 AND gone_at < $3`,
			organization, project, now.Add(-goneRetention))
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		return markPending(ctx, tx)
	})
}

// VocabularyRefreshedAt is when states and iterations were last read, or zero if never.
func (s *Store) VocabularyRefreshedAt(ctx context.Context) (time.Time, error) {
	var at time.Time
	err := s.Pool.QueryRow(ctx, `SELECT value::timestamptz FROM app_metadata WHERE key = $1`, metaVocabRefreshed).Scan(&at)
	if errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, nil
	}
	return at, err
}

// IterationPathsChanged reports whether the project's iteration paths differ from the stored
// ones. Renaming or moving an iteration gives its items a new path without changing them.
func (s *Store) IterationPathsChanged(ctx context.Context, organization, project string, iterations []facts.Iteration) (bool, error) {
	rows, err := s.Pool.Query(ctx, `SELECT path FROM iterations WHERE organization = $1 AND project = $2`, organization, project)
	if err != nil {
		return false, err
	}
	stored, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return false, err
	}
	current := make([]string, len(iterations))
	for i, it := range iterations {
		current[i] = it.Path
	}
	slices.Sort(stored)
	slices.Sort(current)
	return !slices.Equal(stored, current), nil
}

// ReplaceVocabulary stores the project's states by work item type and its iteration tree,
// removing entries that are no longer listed.
func (s *Store) ReplaceVocabulary(ctx context.Context, organization, project string, states map[string][]facts.WorkItemState, iterations []facts.Iteration, now time.Time) error {
	return inTx(ctx, s, func(tx pgx.Tx) error {
		var changed int64
		exec := func(sql string, args ...any) error {
			tag, err := tx.Exec(ctx, sql, append([]any{organization, project}, args...)...)
			changed += tag.RowsAffected()
			return err
		}
		types, names := []string{}, []string{}
		for workItemType, list := range states {
			for i, st := range list {
				types, names = append(types, workItemType), append(names, st.Name)
				if err := exec(`INSERT INTO work_item_type_states AS s (organization, project, work_item_type, state, category, color, sort_order)
					VALUES ($1, $2, $3, $4, $5, nullif($6, ''), $7)
					ON CONFLICT (organization, project, work_item_type, state) DO UPDATE SET category = excluded.category,
						color = excluded.color, sort_order = excluded.sort_order
					WHERE (s.category, s.color, s.sort_order) IS DISTINCT FROM (excluded.category, excluded.color, excluded.sort_order)`,
					workItemType, st.Name, st.Category, st.Color, i+1); err != nil {
					return err
				}
			}
		}
		if err := exec(`DELETE FROM work_item_type_states WHERE organization = $1 AND project = $2
			AND (work_item_type, state) NOT IN (SELECT * FROM unnest($3::text[], $4::text[]))`, types, names); err != nil {
			return err
		}
		paths := make([]string, len(iterations))
		for i, it := range iterations {
			paths[i] = it.Path
			if err := exec(`INSERT INTO iterations AS i (organization, project, path, name, depth, start_date, finish_date)
				VALUES ($1, $2, $3, $4, $5, $6, $7)
				ON CONFLICT (organization, project, path) DO UPDATE SET name = excluded.name, depth = excluded.depth,
					start_date = excluded.start_date, finish_date = excluded.finish_date
				WHERE (i.name, i.depth, i.start_date, i.finish_date)
					IS DISTINCT FROM (excluded.name, excluded.depth, excluded.start_date, excluded.finish_date)`,
				it.Path, it.Name, it.Depth, it.Start, it.Finish); err != nil {
				return err
			}
		}
		if err := exec(`DELETE FROM iterations WHERE organization = $1 AND project = $2 AND path <> ALL($3)`, paths); err != nil {
			return err
		}
		if changed > 0 {
			if err := markPending(ctx, tx); err != nil {
				return err
			}
		}
		return setMetadata(ctx, tx, metaVocabRefreshed, now.UTC().Format(time.RFC3339))
	})
}

// peopleChanged reports whether the name or service flag shown for any assignee differs from
// the last finished run, and remembers the current ones. It compares the result rather than
// watching writes, because the activity job and identity merges change them too.
func peopleChanged(ctx context.Context, tx pgx.Tx) (bool, error) {
	var digest string
	var same bool
	if err := tx.QueryRow(ctx, `WITH people AS (
			SELECT a.assignee_identity_id, i.identity_id, i.display_name, i.is_service
			FROM (SELECT DISTINCT assignee_identity_id FROM work_item_snapshot) a
			LEFT JOIN identity_merges m ON m.identity_id = a.assignee_identity_id
			JOIN identities i ON i.identity_id = coalesce(m.canonical_identity_id, a.assignee_identity_id)
		), digest AS (
			SELECT md5(coalesce(string_agg(people::text, ',' ORDER BY assignee_identity_id), '')) AS value FROM people
		)
		SELECT value, value IS NOT DISTINCT FROM (SELECT value FROM app_metadata WHERE key = $1) FROM digest`,
		metaSnapshotPeople).Scan(&digest, &same); err != nil || same {
		return false, err
	}
	return true, setMetadata(ctx, tx, metaSnapshotPeople, digest)
}

// QualityFunc evaluates the data-quality rules for one project and stores the findings,
// using tx for everything. changed reports whether anything the API serves is different, so
// that cached responses expire; a finding merely seen again is not a change.
type QualityFunc func(ctx context.Context, tx pgx.Tx, organization, project string) (changed bool, err error)

// SnapshotFinish is the outcome of FinishSnapshot.
type SnapshotFinish struct {
	// Analyzed is false when the database role may not ANALYZE the tables (it must own them or
	// have MAINTAIN) and they have no statistics; rules that join tags are then very slow.
	Analyzed bool
	// QualityErr is set when the quality rules failed. Everything else was still saved, and the
	// findings are as the last successful evaluation left them.
	QualityErr error
}

// FinishSnapshot completes a run after all of its items have committed. It refreshes table
// statistics, then in one transaction runs the quality rules and raises the snapshot
// version if the items, the people on them, the vocabulary or the findings changed.
//
// This is the only place quality rules run. They run on every successful run, changed items
// or not, because some depend on today's date. They run in a savepoint: a rule that fails,
// or a statement that exceeds qualityTimeout, undoes only the findings.
func (s *Store) FinishSnapshot(ctx context.Context, organization, project string, full bool, quality QualityFunc) (SnapshotFinish, error) {
	var out SnapshotFinish
	var pending bool
	if err := s.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM app_metadata WHERE key = $1)`, metaSnapshotPending).Scan(&pending); err != nil {
		return out, err
	}
	if pending || full {
		// Without the privilege this only raises a warning, hence the check below.
		if _, err := s.Pool.Exec(ctx, `ANALYZE work_item_snapshot, work_item_tags`); err != nil {
			return out, err
		}
	}
	if err := s.Pool.QueryRow(ctx, `SELECT bool_and(reltuples >= 0) FROM pg_class
		WHERE oid IN ('work_item_snapshot'::regclass, 'work_item_tags'::regclass)`).Scan(&out.Analyzed); err != nil {
		return out, err
	}
	return out, inTx(ctx, s, func(tx pgx.Tx) error {
		changed, err := peopleChanged(ctx, tx)
		if err != nil {
			return err
		}
		changed = changed || pending
		found, qualityErr, err := runQuality(ctx, tx, organization, project, quality)
		if err != nil {
			return err
		}
		out.QualityErr = qualityErr
		if !changed && !found {
			return nil
		}
		if _, err := tx.Exec(ctx, `DELETE FROM app_metadata WHERE key = $1`, metaSnapshotPending); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO app_metadata AS m (key, value) VALUES ($1, '1')
			ON CONFLICT (key) DO UPDATE SET value = (m.value::bigint + 1)::text, updated_at = CURRENT_TIMESTAMP`, metaSnapshotVersion)
		return err
	})
}

// runQuality evaluates the rules in a savepoint. qualityErr is a failure of the rules, after
// which tx is still usable; err means that tx is not.
func runQuality(ctx context.Context, tx pgx.Tx, organization, project string, quality QualityFunc) (changed bool, qualityErr, err error) {
	savepoint, err := tx.Begin(ctx)
	if err != nil {
		return false, nil, err
	}
	if _, err := savepoint.Exec(ctx, `SET LOCAL statement_timeout = '`+qualityTimeout+`'`); err != nil {
		return false, nil, err
	}
	changed, qualityErr = quality(ctx, savepoint, organization, project)
	if qualityErr != nil {
		// Also restores the timeout. Fails if the connection or ctx is gone.
		return false, qualityErr, savepoint.Rollback(ctx)
	}
	// Releasing a savepoint keeps its settings, so end the timeout explicitly.
	if _, err := savepoint.Exec(ctx, `SET LOCAL statement_timeout TO DEFAULT`); err != nil {
		return false, nil, err
	}
	return changed, nil, savepoint.Commit(ctx)
}
