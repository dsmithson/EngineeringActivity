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
	"github.com/dsmithson/EngineeringActivity/internal/facts"
	"github.com/dsmithson/EngineeringActivity/internal/store"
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
	return c.runSource(ctx, log, runID, req, SourceWorkItems, c.Config.Project, c.collectWorkItems)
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

// collectWorkItems refreshes the work item snapshot. The ids to read are the union of items
// changed since the window start and both ends of every parent-child link changed since then:
// re-parenting often leaves the child's revision and changed date as they were. A full read
// takes every item in the project plus every stored live item, which finds deletions and moves.
func (c *Collector) collectWorkItems(ctx context.Context, w Window, r *store.RunSource) error {
	org, project := c.Config.Organization, c.Config.Project
	if err := c.refreshVocabulary(ctx, w.Reconciled); err != nil {
		return err
	}
	ids, err := c.ADO.ChangedWorkItemIDs(ctx, c.Config.BoardWorkItemTypes, w.From)
	if err != nil {
		return err
	}
	var more []int
	if w.Reconciled {
		more, err = c.Store.LiveSnapshotIDs(ctx, org, project)
	} else {
		more, err = c.ADO.ChangedHierarchyLinkIDs(ctx, w.From)
	}
	if err != nil {
		return err
	}
	if w.Reconciled && len(ids) == 0 && len(more) > 0 {
		// A credential that lost access to work items gets empty answers, not errors.
		return errors.New("Azure DevOps lists no work items, but the snapshot has some; check the credential's access")
	}
	ids = append(ids, more...)
	slices.Sort(ids)
	ids = slices.Compact(ids)
	r.Fetched = len(ids)

	var mu sync.Mutex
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
			counts, err := c.Store.ApplySnapshot(gctx, org, project, batch)
			if err != nil {
				return err
			}
			mu.Lock()
			defer mu.Unlock()
			r.Counts.Add(counts)
			r.UnknownStats += unusable
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return err
	}
	if w.Reconciled {
		if err := c.Store.PurgeGoneItems(ctx, org, project, c.Now()); err != nil {
			return err
		}
	}
	analyzed, err := c.Store.FinishSnapshot(ctx, org, project, w.Reconciled, c.Quality)
	if err == nil && !analyzed {
		c.Log.Warn("snapshot tables have no statistics: the database role must own them or have MAINTAIN", "source", SourceWorkItems)
	}
	return err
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

func (c *Collector) refreshVocabulary(ctx context.Context, force bool) error {
	now := c.Now()
	last, err := c.Store.VocabularyRefreshedAt(ctx)
	if err != nil {
		return err
	}
	if !force && now.Sub(last) < vocabularyEvery {
		return nil
	}
	states := map[string][]facts.WorkItemState{}
	for _, t := range c.Config.BoardWorkItemTypes {
		list, err := c.ADO.WorkItemTypeStates(ctx, t)
		if err != nil {
			return err
		}
		if len(list) == 0 {
			// Normal when the project's process lacks a default type, such as User Story.
			c.Log.Warn("work item type does not exist in this project", "source", SourceWorkItems, "work_item_type", t)
			continue
		}
		states[t] = list
	}
	if len(states) == 0 {
		return configError{"none of the board work item types exist in this project"}
	}
	iterations, err := c.ADO.Iterations(ctx)
	if err != nil {
		return err
	}
	return c.Store.ReplaceVocabulary(ctx, c.Config.Organization, c.Config.Project, states, iterations, now)
}
