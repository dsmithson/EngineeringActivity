package quality

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// RuleCounts is what one rule did in a run.
type RuleCounts struct {
	RuleID string
	// Open is the number of findings the rule produced, which is the number now open.
	Open int
	// New had no finding before, Reopened had a resolved one, Resolved are no longer produced,
	// and DetailChanged were open before and still are, but their detail differs.
	New, Reopened, Resolved, DetailChanged int
	// Skipped is set when the rule needs a tag key that no item has. It produces nothing.
	Skipped bool
}

// Result lists the counts for every rule, in the order of Rules.
type Result struct {
	Rules []RuleCounts
	// Retired is the number of open findings resolved because their rule no longer exists.
	Retired int
	// Purged is the number of findings deleted because they were resolved long ago.
	Purged int
	// Changed is true when the findings a reader sees differ from before: one was added,
	// reopened, resolved (including by a retired rule) or had its detail changed. A finding that
	// is merely seen again (last_seen_at moves) and deleting old resolved findings do not count.
	Changed bool
}

// RuleError says which rule failed. Err can quote item content, so log only the rule and an
// error class.
type RuleError struct {
	RuleID string
	Err    error
}

func (e RuleError) Error() string { return fmt.Sprintf("quality rule %s: %v", e.RuleID, e.Err) }
func (e RuleError) Unwrap() error { return e.Err }

// resolvedRetention is how long a resolved finding is kept.
const resolvedRetention = 90 * 24 * time.Hour

// TotalOpen is the number of open findings across all rules after the run.
func (r Result) TotalOpen() int {
	n := 0
	for _, c := range r.Rules {
		n += c.Open
	}
	return n
}

// Run evaluates every rule for one project inside tx and brings work_item_findings in line:
//
//   - a finding that is produced for the first time is inserted with first_seen_at and
//     last_seen_at set to the transaction time;
//   - a finding that is produced again gets a new last_seen_at and detail;
//   - a resolved finding that is produced again is reopened: resolved_at is cleared and
//     last_seen_at moves on; first_seen_at keeps the time it was first seen;
//   - an open finding that is no longer produced gets resolved_at set, as does one whose rule
//     no longer exists;
//   - a finding resolved more than 90 days ago is deleted.
//
// today is the board's calendar date (YYYY-MM-DD, see package boardtime), for the rules about the
// current sprint. The read API must use the same zone, or the two disagree near midnight.
//
// Result.Changed says whether anything a reader would notice changed.
//
// Call from the collector, after the snapshot is written and ANALYZE has run:
//
//	tx, _ := pool.Begin(ctx)
//	defer tx.Rollback(ctx)
//	res, err := quality.Run(ctx, tx, organization, project, today)
//	if err == nil { err = tx.Commit(ctx) }
//
// and log res.Rules (one RuleCounts per rule).
//
// The caller owns the transaction: it should hold the collector lock, run this after the
// snapshot is written (and after ANALYZE on work_item_snapshot and work_item_tags), and commit.
// On an error the caller must roll back; the findings are then unchanged.
func Run(ctx context.Context, tx pgx.Tx, organization, project, today string) (Result, error) {
	rules, err := Rules()
	if err != nil {
		return Result{}, err
	}
	var res Result
	for _, rule := range rules {
		c, err := runRule(ctx, tx, rule, organization, project, today)
		if err != nil {
			return Result{}, RuleError{RuleID: rule.ID, Err: err}
		}
		res.Rules = append(res.Rules, c)
		if c.New+c.Reopened+c.Resolved+c.DetailChanged > 0 {
			res.Changed = true
		}
	}
	now := time.Now().UTC()
	ids := make([]string, len(rules))
	for i, r := range rules {
		ids[i] = r.ID
	}
	// Findings of a rule that was removed from the code would otherwise stay open for ever.
	tag, err := tx.Exec(ctx, `UPDATE work_item_findings SET resolved_at = $4
		WHERE organization = $1 AND project = $2 AND resolved_at IS NULL AND NOT (rule_id = ANY($3::text[]))`,
		organization, project, ids, now)
	if err != nil {
		return Result{}, fmt.Errorf("resolve findings of retired rules: %w", err)
	}
	res.Retired = int(tag.RowsAffected())
	if res.Retired > 0 {
		res.Changed = true
	}
	tag, err = tx.Exec(ctx, `DELETE FROM work_item_findings
		WHERE organization = $1 AND project = $2 AND resolved_at < $3`, organization, project, now.Add(-resolvedRetention))
	if err != nil {
		return Result{}, fmt.Errorf("delete old resolved findings: %w", err)
	}
	res.Purged = int(tag.RowsAffected())
	return res, nil
}

type produced struct {
	ids     []int32
	details []json.RawMessage
}

func runRule(ctx context.Context, tx pgx.Tx, rule Rule, organization, project, today string) (RuleCounts, error) {
	c := RuleCounts{RuleID: rule.ID}
	var p produced
	skip := false
	if rule.RequiresKey != "" {
		var present bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM work_item_tags WHERE organization = $1 AND project = $2 AND tag_key = $3)`,
			organization, project, rule.RequiresKey).Scan(&present); err != nil {
			return c, err
		}
		skip = !present
	}
	c.Skipped = skip
	if !skip {
		rows, err := tx.Query(ctx, rule.SQL, rule.args(organization, project, today)...)
		if err != nil {
			return c, err
		}
		for rows.Next() {
			var id int32
			var detail []byte
			if err := rows.Scan(&id, &detail); err != nil {
				rows.Close()
				return c, err
			}
			p.ids = append(p.ids, id)
			p.details = append(p.details, json.RawMessage(detail))
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return c, err
		}
	}
	// A rule must return one row per item; a duplicate would make the upsert fail.
	seen := make(map[int32]bool, len(p.ids))
	for _, id := range p.ids {
		if seen[id] {
			return c, fmt.Errorf("returned work item %d more than once", id)
		}
		seen[id] = true
	}
	c.Open = len(p.ids)

	// What is stored now: id -> open?
	prev := map[int32]bool{}
	prows, err := tx.Query(ctx, `SELECT work_item_id, resolved_at IS NULL FROM work_item_findings
		WHERE organization = $1 AND project = $2 AND rule_id = $3`, organization, project, rule.ID)
	if err != nil {
		return c, err
	}
	for prows.Next() {
		var id int32
		var open bool
		if err := prows.Scan(&id, &open); err != nil {
			prows.Close()
			return c, err
		}
		prev[id] = open
	}
	prows.Close()
	if err := prows.Err(); err != nil {
		return c, err
	}
	for _, id := range p.ids {
		open, existed := prev[id]
		switch {
		case !existed:
			c.New++
		case !open:
			c.Reopened++
		}
	}
	for id, open := range prev {
		if open && !seen[id] {
			c.Resolved++
		}
	}

	now := time.Now().UTC()
	if len(p.ids) > 0 {
		details := make([]string, len(p.details))
		for i, d := range p.details {
			details[i] = string(d)
		}
		// Open findings that stay open but whose detail differs (jsonb compares by value).
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM unnest($4::int[], $5::text[]) AS v(id, detail)
			JOIN work_item_findings f ON (f.organization, f.project, f.rule_id, f.work_item_id) = ($1, $2, $3, v.id)
			WHERE f.resolved_at IS NULL AND f.detail IS DISTINCT FROM v.detail::jsonb`,
			organization, project, rule.ID, p.ids, details).Scan(&c.DetailChanged); err != nil {
			return c, err
		}
		_, err = tx.Exec(ctx, `
			INSERT INTO work_item_findings (organization, project, rule_id, work_item_id, detail, first_seen_at, last_seen_at, resolved_at)
			SELECT $1, $2, $3, v.id, v.detail::jsonb, $6, $6, NULL
			FROM unnest($4::int[], $5::text[]) AS v(id, detail)
			ON CONFLICT (organization, project, rule_id, work_item_id) DO UPDATE SET
				detail = excluded.detail,
				last_seen_at = excluded.last_seen_at,
				resolved_at = NULL`,
			organization, project, rule.ID, p.ids, details, now)
		if err != nil {
			return c, err
		}
	}
	_, err = tx.Exec(ctx, `
		UPDATE work_item_findings SET resolved_at = $5
		WHERE organization = $1 AND project = $2 AND rule_id = $3 AND resolved_at IS NULL
		  AND NOT (work_item_id = ANY($4::int[]))`,
		organization, project, rule.ID, nonNil(p.ids), now)
	return c, err
}

func nonNil(ids []int32) []int32 {
	if ids == nil {
		return []int32{}
	}
	return ids
}
