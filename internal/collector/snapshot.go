package collector

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/dsmithson/EngineeringActivity/internal/ado"
	"github.com/dsmithson/EngineeringActivity/internal/boardtime"
	"github.com/dsmithson/EngineeringActivity/internal/facts"
	"github.com/dsmithson/EngineeringActivity/internal/quality"
	"github.com/dsmithson/EngineeringActivity/internal/store"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"golang.org/x/sync/errgroup"
)

// vocabularyEvery is how often states and iterations are re-read between full reads.
const vocabularyEvery = time.Hour

// PlanSnapshotWindow computes the snapshot source's window. It ends now rather than at the
// start of the hour, because a snapshot is current as of the run. The first run, a due
// reconciliation and a backfill read the whole project (Reconciled, from the epoch).
func PlanSnapshotWindow(cfg Config, req Request, cp store.Checkpoint, now time.Time) (Window, error) {
	w := Window{From: time.Unix(0, 0).UTC(), To: now.UTC(), Reconciled: true, Advance: true}
	switch req.Mode {
	case ModeBackfill, ModeReconcile:
		return w, nil
	case ModeScheduled:
		if cp.Watermark != nil && cp.LastReconcileAt != nil && now.Sub(*cp.LastReconcileAt) < cfg.ReconcileEvery {
			w.From, w.Reconciled = cp.Watermark.UTC().Add(-cfg.Overlap), false
		}
		return w, nil
	default:
		return Window{}, configError{fmt.Sprintf("mode %q does not apply to %s", req.Mode, SourceWorkItems)}
	}
}

// runWorkItems runs the snapshot source under its lock, or records it as skipped when
// another collector is already refreshing the snapshot.
func (c *Collector) runWorkItems(ctx context.Context, log *slog.Logger, runID string, req Request) sourceResult {
	if req.Job() == JobActivity { // a snapshot-only run already holds the lock
		release, err := c.Store.LockSnapshot(ctx)
		if errors.Is(err, store.ErrLocked) {
			return c.skipWorkItems(ctx, log, runID)
		}
		if err != nil {
			return c.runSource(ctx, log, runID, req, SourceWorkItems, c.Config.Project, func(context.Context, Window, *store.RunSource) error { return err })
		}
		defer release()
	}
	return c.runSource(ctx, log, runID, req, SourceWorkItems, c.Config.Project, func(ctx context.Context, w Window, r *store.RunSource) error {
		return c.collectWorkItems(ctx, req, w, r)
	})
}

// skipWorkItems records the source as skipped and leaves its checkpoint alone.
func (c *Collector) skipWorkItems(ctx context.Context, log *slog.Logger, runID string) sourceResult {
	res := sourceResult{RunSource: store.RunSource{Source: SourceWorkItems, Scope: c.Config.Project, StartedAt: c.Now().UTC(), Outcome: "skipped"}}
	log = log.With("source", res.Source, "scope", res.Scope)
	if err := c.Store.RecordRunSource(ctx, runID, res.RunSource); err != nil {
		log.Error("recording source summary failed", "error_class", Classify(err))
	}
	log.Info("source skipped: another collector is refreshing the snapshot", "outcome", res.Outcome)
	return res
}

// massDeletionMinimum is how many items must go in one read before their share matters, so
// that ordinary clean-up in a small project never needs confirming.
const massDeletionMinimum = 20

// collectWorkItems refreshes the work item snapshot. The ids to read are the union of items
// changed since the window start and both ends of every parent-child link changed since then:
// re-parenting often leaves the child's revision and changed date as they were.
//
// A full read takes every item in the project plus every stored live item, which finds
// deletions and moves. It happens on the first run, daily, and when iteration paths changed,
// because a renamed iteration gives its items a new path without reporting them as changed.
// It writes nothing until everything has been read and checked.
func (c *Collector) collectWorkItems(ctx context.Context, req Request, w Window, r *store.RunSource) error {
	org, project := c.Config.Organization, c.Config.Project
	vocabulary, err := c.readVocabulary(ctx, w.Reconciled)
	if err != nil {
		return err
	}
	full, since := w.Reconciled, w.From
	if vocabulary != nil && !full {
		if full, err = c.Store.IterationPathsChanged(ctx, org, project, vocabulary.iterations); err != nil {
			return err
		}
		if full {
			c.Log.Info("iteration paths changed: reading every work item", "source", SourceWorkItems)
			since = time.Unix(0, 0).UTC()
		}
	}
	ids, err := c.ADO.ChangedWorkItemIDs(ctx, c.Config.BoardWorkItemTypes, since)
	if err != nil {
		return err
	}
	var more []int
	if full {
		more, err = c.Store.LiveSnapshotIDs(ctx, org, project)
	} else {
		more, err = c.ADO.ChangedHierarchyLinkIDs(ctx, since)
	}
	if err != nil {
		return err
	}
	listed := len(ids)
	ids = append(ids, more...)
	slices.Sort(ids)
	ids = slices.Compact(ids)
	r.Fetched = len(ids)

	var mu sync.Mutex
	apply := func(ctx context.Context, b store.SnapshotBatch) error {
		counts, err := c.Store.ApplySnapshot(ctx, org, project, b)
		if err != nil {
			return err
		}
		mu.Lock()
		defer mu.Unlock()
		r.Counts.Add(counts)
		return nil
	}
	held := []store.SnapshotBatch{} // a full read's batches, until they are checked
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(max(1, c.Config.Concurrency))
	for chunk := range slices.Chunk(ids, ado.WorkItemBatchSize) {
		g.Go(func() error {
			items, err := c.ADO.WorkItemsBatch(gctx, chunk, facts.SnapshotFields)
			if err != nil {
				return err
			}
			batch, unusable, err := c.sortBatch(chunk, items)
			if err != nil {
				return err
			}
			mu.Lock()
			r.UnknownStats += unusable
			if full {
				held = append(held, batch)
			}
			mu.Unlock()
			if full {
				return nil
			}
			return apply(gctx, batch)
		})
	}
	if err := g.Wait(); err != nil {
		return err
	}
	if full {
		if !req.ConfirmMassDeletion {
			if err := c.checkGone(listed, more, held); err != nil {
				return err
			}
		}
		if err := c.Store.ReparseTags(ctx, org, project); err != nil {
			return err
		}
		g, gctx := errgroup.WithContext(ctx)
		g.SetLimit(max(1, c.Config.Concurrency))
		for _, batch := range held {
			g.Go(func() error { return apply(gctx, batch) })
		}
		if err := g.Wait(); err != nil {
			return err
		}
		if err := c.Store.PurgeGoneItems(ctx, org, project, c.Now()); err != nil {
			return err
		}
	}
	// Only after the items: until this commits, a retry still sees that iterations changed.
	if vocabulary != nil {
		if err := c.Store.ReplaceVocabulary(ctx, org, project, vocabulary.states, vocabulary.iterations, c.Now()); err != nil {
			return err
		}
	}
	return c.finishSnapshot(ctx, full, r)
}

// classQuality marks a run that saved the snapshot but could not evaluate the quality rules.
const classQuality = "quality_rules"

func (c *Collector) finishSnapshot(ctx context.Context, full bool, r *store.RunSource) error {
	evaluate := c.Quality
	if evaluate == nil {
		evaluate = quality.Run
	}
	var res quality.Result
	done, err := c.Store.FinishSnapshot(ctx, c.Config.Organization, c.Config.Project, full, func(ctx context.Context, tx pgx.Tx, organization, project string) (bool, error) {
		var err error
		res, err = evaluate(ctx, tx, organization, project, boardtime.Date(c.Now(), c.Config.BoardTimeZone))
		return res.Changed, err
	})
	if err != nil {
		return err
	}
	log := c.Log.With("source", SourceWorkItems)
	if !done.Analyzed {
		log.Warn("snapshot tables have no statistics: the database role must own them or have MAINTAIN")
	}
	if done.QualityErr != nil {
		r.ErrorClass = classQuality
		// The error itself can quote item content, so log only where and what kind it was.
		attrs := []any{"error_class", classQuality, "cause", Classify(done.QualityErr)}
		var rule quality.RuleError
		if errors.As(done.QualityErr, &rule) {
			attrs = append(attrs, "rule", rule.RuleID)
		}
		var pgErr *pgconn.PgError
		if errors.As(done.QualityErr, &pgErr) {
			attrs = append(attrs, "sqlstate", pgErr.Code) // 57014 is a statement timeout
		}
		log.Error("data-quality rules failed: work items were saved, findings are from the last successful evaluation", attrs...)
		return nil
	}
	rules := []any{}
	for _, n := range res.Rules {
		if n.Skipped {
			rules = append(rules, slog.Group(n.RuleID, "skipped", true, "resolved", n.Resolved))
			continue
		}
		rules = append(rules, slog.Group(n.RuleID, "open", n.Open, "new", n.New, "reopened", n.Reopened, "resolved", n.Resolved, "detail_changed", n.DetailChanged))
	}
	log.Info("data-quality rules evaluated", "changed", res.Changed, "open", res.TotalOpen(), "retired", res.Retired, slog.Group("rules", rules...))
	return nil
}

// checkGone fails if a full read would mark too many live items gone. A credential that
// lost access gets missing items and empty lists from Azure DevOps, not errors.
func (c *Collector) checkGone(listed int, live []int, batches []store.SnapshotBatch) error {
	if listed == 0 && len(live) > 0 {
		return massDeletionError{gone: len(live), live: len(live)}
	}
	isLive := make(map[int]bool, len(live))
	for _, id := range live {
		isLive[id] = true
	}
	gone := 0
	for _, b := range batches {
		for _, id := range slices.Concat(b.Deleted, b.NotListed) {
			if isLive[id] {
				gone++
			}
		}
	}
	if gone >= massDeletionMinimum && gone*100 > len(live)*c.Config.MaxGonePercent {
		return massDeletionError{gone: gone, live: len(live)}
	}
	return nil
}

// sortBatch decides what each requested id's response means. Items that cannot be read are
// counted as unusable and their stored rows are left as they are.
func (c *Collector) sortBatch(ids []int, items map[int]facts.Revision) (batch store.SnapshotBatch, unusable int, err error) {
	for _, id := range ids {
		raw, ok := items[id]
		if !ok {
			batch.Deleted = append(batch.Deleted, id)
			continue
		}
		item, err := facts.NewSnapshotItem(id, raw.Rev, raw.Fields)
		if err != nil {
			c.Log.Warn("work item unusable", "source", SourceWorkItems, "work_item_id", id, "error_class", "invalid_data")
			unusable++
			continue
		}
		sameType := func(t string) bool { return strings.EqualFold(t, item.Type) }
		switch {
		case !strings.EqualFold(item.Project, c.Config.Project) || !slices.ContainsFunc(c.Config.BoardWorkItemTypes, sameType):
			batch.NotListed = append(batch.NotListed, id)
		case !slices.Contains(c.Config.BoardWorkItemTypes, item.Type):
			// Queries ignore case, but states are stored under the configured spelling.
			return batch, unusable, configError{fmt.Sprintf("board work item types must match Azure DevOps exactly: use %q", item.Type)}
		default:
			batch.Items = append(batch.Items, item)
		}
	}
	return batch, unusable, nil
}

type vocabulary struct {
	states     map[string][]facts.WorkItemState
	iterations []facts.Iteration
}

// readVocabulary reads states and iterations when they are due, and returns nil otherwise.
func (c *Collector) readVocabulary(ctx context.Context, force bool) (*vocabulary, error) {
	last, err := c.Store.VocabularyRefreshedAt(ctx)
	if err != nil {
		return nil, err
	}
	if !force && c.Now().Sub(last) < vocabularyEvery {
		return nil, nil
	}
	v := &vocabulary{states: map[string][]facts.WorkItemState{}}
	for _, t := range c.Config.BoardWorkItemTypes {
		list, err := c.ADO.WorkItemTypeStates(ctx, t)
		if err != nil {
			return nil, err
		}
		if len(list) == 0 {
			// Normal when the project's process lacks a default type, such as User Story.
			c.Log.Warn("work item type does not exist in this project", "source", SourceWorkItems, "work_item_type", t)
			continue
		}
		v.states[t] = list
	}
	if len(v.states) == 0 {
		return nil, configError{"none of the board work item types exist in this project"}
	}
	v.iterations, err = c.ADO.Iterations(ctx)
	return v, err
}
