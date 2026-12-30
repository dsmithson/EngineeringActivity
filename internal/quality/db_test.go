package quality

import (
	"context"
	"fmt"
	"os"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/dsmithson/EngineeringActivity/internal/boardtime"
	"github.com/dsmithson/EngineeringActivity/internal/store"
	"github.com/jackc/pgx/v5"
)

// These tests need a disposable PostgreSQL database initialized by the real Liquibase changelog
// WITH the dev-seed context (the board fixtures in organization "fixture", project "FIXTURE"):
//
//	QUALITY_TEST_DATABASE_URL=postgres://activity:test@127.0.0.1:55432/activity?sslmode=disable
//
// This is not TEST_DATABASE_URL: the collector tests truncate the snapshot tables, so they must not
// share a database with these fixtures. CI sets this variable and fails the job if the tests skip.
//
// Every test works inside a transaction that it rolls back, so the database is left as it was.
// A database without the fixtures fails the tests on purpose: a skipped rule test proves nothing.
const (
	fixtureOrg  = "fixture"
	fixtureProj = "FIXTURE"
)

func testTx(t *testing.T) (context.Context, pgx.Tx) {
	t.Helper()
	url := os.Getenv("QUALITY_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("QUALITY_TEST_DATABASE_URL not set: the data quality rule tests did NOT run (they need a dev-seed database)")
	}
	ctx := context.Background()
	s, err := store.Open(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback(ctx) })
	// A rule that goes wrong must end in an error, not keep running in PostgreSQL and block
	// the next test run (this happened once with a dropped filter). Generous for 10,000 items.
	if _, err := tx.Exec(ctx, `SET LOCAL statement_timeout = '30s'`); err != nil {
		t.Fatal(err)
	}
	return ctx, tx
}

// runNow runs the rules on today's UTC date, which is what the fixtures are relative to.
func runNow(ctx context.Context, tx pgx.Tx, organization, project string) (Result, error) {
	return Run(ctx, tx, organization, project, boardtime.Date(time.Now(), time.UTC))
}

func seededTx(t *testing.T) (context.Context, pgx.Tx) {
	t.Helper()
	ctx, tx := testTx(t)
	var n int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM work_item_snapshot WHERE organization = $1 AND project = $2`, fixtureOrg, fixtureProj).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n == 0 {
		t.Fatal("the database has no board fixtures: apply the changelog with the dev-seed context")
	}
	// Start from no findings, so the seed's own stored list cannot make a test pass.
	if _, err := tx.Exec(ctx, `DELETE FROM work_item_findings WHERE organization = $1 AND project = $2`, fixtureOrg, fixtureProj); err != nil {
		t.Fatal(err)
	}
	return ctx, tx
}

func openFindings(t *testing.T, ctx context.Context, tx pgx.Tx, org, proj string) map[string][]int {
	t.Helper()
	rows, err := tx.Query(ctx, `SELECT rule_id, work_item_id FROM work_item_findings
		WHERE organization = $1 AND project = $2 AND resolved_at IS NULL ORDER BY rule_id, work_item_id`, org, proj)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string][]int{}
	for rows.Next() {
		var rule string
		var id int
		if err := rows.Scan(&rule, &id); err != nil {
			t.Fatal(err)
		}
		out[rule] = append(out[rule], id)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// The only fixture items that break each rule. Keep in step with the header of
// db/changelog/changes/006b-board-seed.sql.
var fixtureFindings = map[string][]int{
	"release-mismatch":              {509001, 509002},
	"open-child-closed-parent":      {509004},
	"multiple-releases":             {509005, 509006},
	"no-release-current-iteration":  {509007, 509008},
	"parent-without-release-single": {509009},
	"parent-without-release-mixed":  {509012},
	"task-without-parent":           {509015, 509016},
	"parent-out-of-scope":           {509019, 509020},
	"version-tag-not-release":       {509022},
	"hierarchy-skip":                {509024, 509025},
	"tag-variant":                   {509026, 509027, 509028},
}

func TestRulesAgainstTheFixtures(t *testing.T) {
	ctx, tx := seededTx(t)
	res, err := runNow(ctx, tx, fixtureOrg, fixtureProj)
	if err != nil {
		t.Fatal(err)
	}
	got := openFindings(t, ctx, tx, fixtureOrg, fixtureProj)
	// One check per rule, so a failure names the rule that stopped matching its fixture item.
	for rule, want := range fixtureFindings {
		if !reflect.DeepEqual(got[rule], want) {
			t.Errorf("%s: open findings %v, want %v", rule, got[rule], want)
		}
	}
	for rule := range got {
		if _, ok := fixtureFindings[rule]; !ok {
			t.Errorf("unexpected rule %s produced findings %v", rule, got[rule])
		}
	}
	total := 0
	for _, ids := range got {
		total += len(ids)
	}
	if total != 19 {
		t.Errorf("%d open findings, want 19", total)
	}
	if res.TotalOpen() != 19 {
		t.Errorf("Result.TotalOpen = %d, want 19", res.TotalOpen())
	}
	if len(res.Rules) != 11 {
		t.Errorf("counts for %d rules, want 11", len(res.Rules))
	}
	for _, c := range res.Rules {
		if c.Skipped || c.New != c.Open || c.Reopened != 0 || c.Resolved != 0 || c.Open != len(fixtureFindings[c.RuleID]) {
			t.Errorf("unexpected counts %+v", c)
		}
	}
}

// The seed lists the near misses that must not be reported. They are covered by the exact
// lists above; this names them so the intent survives edits to the fixtures.
func TestFixtureNearMissesAreNotReported(t *testing.T) {
	ctx, tx := seededTx(t)
	if _, err := runNow(ctx, tx, fixtureOrg, fixtureProj); err != nil {
		t.Fatal(err)
	}
	got := openFindings(t, ctx, tx, fixtureOrg, fixtureProj)
	has := func(rule string, id int) bool {
		for _, x := range got[rule] {
			if x == id {
				return true
			}
		}
		return false
	}
	if has("task-without-parent", 509017) {
		t.Error("a closed task without a parent was reported")
	}
	if has("version-tag-not-release", 509023) {
		t.Error("a version tag next to its release tag was reported")
	}
	for rule, ids := range got {
		for _, id := range ids {
			if id == 509003 || id == 509029 || id == 509030 || id == 509032 || id == 509021 || id == 509018 {
				t.Errorf("%s reported %d, which is closed, removed or gone", rule, id)
			}
		}
	}
}

func TestSkippedWithoutReleaseKey(t *testing.T) {
	ctx, tx := seededTx(t)
	if _, err := tx.Exec(ctx, `DELETE FROM work_item_tags WHERE organization = $1 AND project = $2 AND tag_key = 'release'`, fixtureOrg, fixtureProj); err != nil {
		t.Fatal(err)
	}
	res, err := runNow(ctx, tx, fixtureOrg, fixtureProj)
	if err != nil {
		t.Fatal(err)
	}
	rules, _ := Rules()
	need := map[string]bool{}
	for _, r := range rules {
		need[r.ID] = r.RequiresKey == "release"
	}
	for _, c := range res.Rules {
		if need[c.RuleID] != c.Skipped {
			t.Errorf("%s: skipped = %v, want %v", c.RuleID, c.Skipped, need[c.RuleID])
		}
		if c.Skipped && c.Open != 0 {
			t.Errorf("%s: skipped rule reported %d findings", c.RuleID, c.Open)
		}
	}
}

// Disposable project "lifecycle": two tasks without a parent, then edit and rerun.
func TestFindingsLifecycle(t *testing.T) {
	ctx, tx := testTx(t)
	const org, proj = "qtest", "LIFECYCLE"
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := tx.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO work_item_type_states (organization, project, work_item_type, state, category, sort_order)
		VALUES ($1, $2, 'Task', 'New', 'Proposed', 1), ($1, $2, 'Task', 'Closed', 'Completed', 2)`, org, proj)
	for _, id := range []int{1, 2} {
		exec(`INSERT INTO work_item_snapshot (organization, project, work_item_id, work_item_type, title, state, assignee_identity_id, tags_raw, created_at, changed_at, revision)
			VALUES ($1, $2, $3, 'Task', 'Invented task', 'New', 'unassigned', '', now(), now(), 1)`, org, proj, id)
	}
	type row struct {
		first, last time.Time
		resolved    *time.Time
	}
	read := func(id int) row {
		t.Helper()
		var r row
		if err := tx.QueryRow(ctx, `SELECT first_seen_at, last_seen_at, resolved_at FROM work_item_findings
			WHERE organization = $1 AND project = $2 AND rule_id = 'task-without-parent' AND work_item_id = $3`, org, proj, id).Scan(&r.first, &r.last, &r.resolved); err != nil {
			t.Fatalf("finding for %d: %v", id, err)
		}
		return r
	}
	counts := func(res Result) RuleCounts {
		for _, c := range res.Rules {
			if c.RuleID == "task-without-parent" {
				return c
			}
		}
		t.Fatal("no counts for task-without-parent")
		return RuleCounts{}
	}
	// Findings use the wall clock, so make time pass between runs.
	pause := func() { time.Sleep(20 * time.Millisecond) }

	// 1. New.
	res, err := runNow(ctx, tx, org, proj)
	if err != nil {
		t.Fatal(err)
	}
	if c := counts(res); c.Open != 2 || c.New != 2 || c.Reopened != 0 || c.Resolved != 0 {
		t.Fatalf("first run: %+v", c)
	}
	a1 := read(1)
	if a1.resolved != nil || !a1.first.Equal(a1.last) {
		t.Fatalf("new finding: %+v", a1)
	}

	// 2. Still present: last_seen moves, first_seen does not.
	pause()
	res, err = runNow(ctx, tx, org, proj)
	if err != nil {
		t.Fatal(err)
	}
	if c := counts(res); c.Open != 2 || c.New != 0 || c.Reopened != 0 || c.Resolved != 0 {
		t.Fatalf("second run: %+v", c)
	}
	a2 := read(1)
	if !a2.first.Equal(a1.first) || !a2.last.After(a1.last) || a2.resolved != nil {
		t.Fatalf("still present: %+v then %+v", a1, a2)
	}

	// 3. Resolved: item 1 is closed. Item 2 stays open and untouched in meaning.
	exec(`UPDATE work_item_snapshot SET state = 'Closed' WHERE organization = $1 AND project = $2 AND work_item_id = 1`, org, proj)
	pause()
	res, err = runNow(ctx, tx, org, proj)
	if err != nil {
		t.Fatal(err)
	}
	if c := counts(res); c.Open != 1 || c.New != 0 || c.Reopened != 0 || c.Resolved != 1 {
		t.Fatalf("third run: %+v", c)
	}
	a3 := read(1)
	if a3.resolved == nil || !a3.resolved.After(a2.last) || !a3.last.Equal(a2.last) {
		t.Fatalf("resolved: %+v", a3)
	}
	if got := openFindings(t, ctx, tx, org, proj)["task-without-parent"]; !reflect.DeepEqual(got, []int{2}) {
		t.Fatalf("open after resolve: %v", got)
	}

	// 4. A run that still does not produce it leaves resolved_at alone.
	pause()
	if _, err = runNow(ctx, tx, org, proj); err != nil {
		t.Fatal(err)
	}
	if a := read(1); a.resolved == nil || !a.resolved.Equal(*a3.resolved) {
		t.Fatalf("resolved finding was touched: %+v", a)
	}

	// 5. Reopened: the item comes back.
	exec(`UPDATE work_item_snapshot SET state = 'New' WHERE organization = $1 AND project = $2 AND work_item_id = 1`, org, proj)
	pause()
	res, err = runNow(ctx, tx, org, proj)
	if err != nil {
		t.Fatal(err)
	}
	if c := counts(res); c.Open != 2 || c.New != 0 || c.Reopened != 1 || c.Resolved != 0 {
		t.Fatalf("fifth run: %+v", c)
	}
	a5 := read(1)
	if a5.resolved != nil || !a5.first.Equal(a1.first) || !a5.last.After(a3.last) {
		t.Fatalf("reopened: %+v", a5)
	}

	// 6. A finding whose item left the snapshot (gone) resolves too.
	exec(`UPDATE work_item_snapshot SET gone_at = now(), gone_reason = 'deleted' WHERE organization = $1 AND project = $2 AND work_item_id = 2`, org, proj)
	if _, err = runNow(ctx, tx, org, proj); err != nil {
		t.Fatal(err)
	}
	if a := read(2); a.resolved == nil {
		t.Fatal("finding for a gone item stayed open")
	}

	// Another project's findings are never touched.
	if _, err = tx.Exec(ctx, `INSERT INTO work_item_findings (organization, project, rule_id, work_item_id) VALUES ($1, 'OTHER', 'task-without-parent', 77)`, org); err != nil {
		t.Fatal(err)
	}
	if _, err = runNow(ctx, tx, org, proj); err != nil {
		t.Fatal(err)
	}
	if got := openFindings(t, ctx, tx, org, "OTHER")["task-without-parent"]; !reflect.DeepEqual(got, []int{77}) {
		t.Fatalf("another project was changed: %v", got)
	}
}

// Edge cases the seed does not cover, each in its own disposable project.
func TestRuleEdgeCases(t *testing.T) {
	ctx, tx := testTx(t)
	const org, proj = "qtest", "EDGES"
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := tx.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO work_item_type_states (organization, project, work_item_type, state, category, sort_order)
		SELECT $1, $2, ty, st, cat, n FROM unnest(ARRAY['Epic', 'Feature', 'User Story', 'Bug', 'Task']) AS ty,
		(VALUES (1, 'New', 'Proposed'), (2, 'Closed', 'Completed')) AS s(n, st, cat)`, org, proj)
	item := func(id int, typ, state string, parent any, tags string) {
		t.Helper()
		exec(`INSERT INTO work_item_snapshot (organization, project, work_item_id, work_item_type, title, state, assignee_identity_id, parent_id, tags_raw, created_at, changed_at, revision)
			VALUES ($1, $2, $3, $4, 'Invented item', $5, 'unassigned', $6, $7, now(), now(), 1)`, org, proj, id, typ, state, parent, tags)
		exec(`INSERT INTO work_item_tags (organization, project, work_item_id, tag, tag_key, tag_value)
			SELECT $1, $2, $3, btrim(p), lower(m[1]), m[2]
			FROM unnest(string_to_array($4, ';')) AS p
			LEFT JOIN LATERAL regexp_match(btrim(p), '^([A-Za-z][A-Za-z0-9_-]*)\s*:\s*(\S.*)$') AS m ON true
			WHERE btrim(p) <> ''`, org, proj, id, tags)
	}
	// release-mismatch: overlap is not a mismatch; disjoint sets are.
	item(1, "Feature", "New", nil, "release:2.0.0; release:2.1.0")
	item(2, "User Story", "New", 1, "release:2.1.0; release:9.9.9") // shares 2.1.0
	item(3, "User Story", "New", 1, "release:9.9.9")                // shares nothing
	// multiple-releases compares distinct values: same value twice is one release.
	item(4, "Bug", "New", nil, "release:3.2.0; release: 3.2.0")
	item(5, "Bug", "New", nil, "release:3.2.0; release:3.3.0")
	// tag-variant tie: one item each, so the canonical-form spelling stays and the other is flagged.
	item(6, "Bug", "New", nil, "area:Net")
	item(7, "Bug", "New", nil, "area:net")
	// A closed parent with an open grandchild is not reported for the grandchild.
	item(8, "User Story", "Closed", nil, "release:4.0.0")
	item(9, "Task", "New", 8, "release:4.0.0")
	item(10, "Task", "New", 9, "release:4.0.0")

	if _, err := runNow(ctx, tx, org, proj); err != nil {
		t.Fatal(err)
	}
	got := openFindings(t, ctx, tx, org, proj)
	// Item 1 and 2 have two distinct releases each, item 5 too; item 4 repeats one value.
	// "area:net" is the canonical spelling, so only "area:Net" (item 6) is flagged, and item 4's
	// "release: 3.2.0" is a whitespace variant of "release:3.2.0".
	want := map[string][]int{
		"release-mismatch":         {3},
		"multiple-releases":        {1, 2, 5},
		"open-child-closed-parent": {9},
		"tag-variant":              {4, 6},
	}
	for rule, ids := range want {
		if !reflect.DeepEqual(got[rule], ids) {
			t.Errorf("%s: %v, want %v", rule, got[rule], ids)
		}
	}
	for rule, ids := range got {
		if _, ok := want[rule]; ok {
			continue
		}
		// Anything else must be from rules this data is not about.
		switch rule {
		case "parent-without-release-single", "parent-without-release-mixed", "no-release-current-iteration":
		default:
			t.Errorf("unexpected findings for %s: %v", rule, ids)
		}
	}
}

func TestTagVariantTieBreakIsStable(t *testing.T) {
	ctx, tx := testTx(t)
	const org, proj = "qtest", "TIES"
	if _, err := tx.Exec(ctx, `INSERT INTO work_item_type_states (organization, project, work_item_type, state, category, sort_order) VALUES ($1, $2, 'Bug', 'New', 'Proposed', 1)`, org, proj); err != nil {
		t.Fatal(err)
	}
	// Neither spelling is the canonical lower-case form and both appear once.
	for i, tag := range []string{"zone:Beta", "zone:BETA"} {
		id := i + 1
		if _, err := tx.Exec(ctx, `INSERT INTO work_item_snapshot (organization, project, work_item_id, work_item_type, title, state, assignee_identity_id, tags_raw, created_at, changed_at, revision)
			VALUES ($1, $2, $3, 'Bug', 'Invented item', 'New', 'unassigned', $4, now(), now(), 1)`, org, proj, id, tag); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO work_item_tags (organization, project, work_item_id, tag, tag_key, tag_value) VALUES ($1, $2, $3, $4, 'zone', $5)`, org, proj, id, tag, tag[5:]); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 3; i++ {
		if _, err := runNow(ctx, tx, org, proj); err != nil {
			t.Fatal(err)
		}
		// Byte order: "zone:BETA" < "zone:Beta", so BETA is kept and Beta (item 1) is flagged.
		if got := openFindings(t, ctx, tx, org, proj)["tag-variant"]; !reflect.DeepEqual(got, []int{1}) {
			t.Fatalf("run %d: %v, want [1]", i, got)
		}
	}
}

// generate fills a disposable project with n items shaped like a real one: epics, features,
// stories, bugs and tasks, release tags (some wrong, some doubled), plain tags and variants.
func generate(t *testing.T, ctx context.Context, tx pgx.Tx, org, proj string, n int) {
	t.Helper()
	stmts := []string{
		`INSERT INTO work_item_type_states (organization, project, work_item_type, state, category, sort_order)
		 SELECT $1, $2, ty, st, cat, k FROM unnest(ARRAY['Epic', 'Feature', 'User Story', 'Bug', 'Task']) AS ty,
		 (VALUES (1, 'New', 'Proposed'), (2, 'Active', 'InProgress'), (3, 'Closed', 'Completed'), (4, 'Removed', 'Removed')) AS s(k, st, cat)`,
		`INSERT INTO iterations (organization, project, path, name, depth, start_date, finish_date)
		 SELECT $1, $2, $2 || '\Release ' || r, 'Release ' || r, 1, current_date - 100 + r * 20, current_date - 80 + r * 20 FROM generate_series(1, 8) AS r`,
		`INSERT INTO iterations (organization, project, path, name, depth, start_date, finish_date)
		 SELECT $1, $2, $2 || '\Release ' || ((s + 3) / 4) || '\Sprint ' || s, 'Sprint ' || s, 2, current_date - 28 + s * 14 - 14 * 4, current_date - 15 + s * 14 - 14 * 4 FROM generate_series(1, 8) AS s`,
		// Ids: 1..n/100 epics-ish tree by integer division. Level by id: 1% epics, 4% features, 30% stories/bugs, 65% tasks.
		`INSERT INTO work_item_snapshot (organization, project, work_item_id, work_item_type, title, state, assignee_identity_id, parent_id,
			iteration_path, tags_raw, created_at, changed_at, revision)
		 SELECT $1, $2, i,
		   CASE WHEN i <= $3 / 100 THEN 'Epic' WHEN i <= $3 * 5 / 100 THEN 'Feature' WHEN i <= $3 * 35 / 100 THEN (CASE WHEN i % 5 = 0 THEN 'Bug' ELSE 'User Story' END) ELSE 'Task' END,
		   'Invented item ' || i,
		   (ARRAY['New', 'Active', 'Closed', 'Closed', 'Removed'])[1 + i % 5],
		   'unassigned',
		   CASE WHEN i <= $3 / 100 THEN NULL
		        WHEN i <= $3 * 5 / 100 THEN CASE WHEN i % 9 = 0 THEN $3 / 100 + 1 + (i + 1) % ($3 * 4 / 100) ELSE 1 + i % ($3 / 100) END
		        WHEN i <= $3 * 35 / 100 THEN CASE WHEN i % 40 = 0 THEN NULL ELSE $3 / 100 + 1 + i % ($3 * 4 / 100) END
		        ELSE CASE WHEN i % 50 = 0 THEN NULL WHEN i % 61 = 0 THEN $3 / 100 + 1 + i % ($3 * 4 / 100) WHEN i % 97 = 0 THEN 900000 + i ELSE $3 * 5 / 100 + 1 + i % ($3 * 30 / 100) END END,
		   $2 || '\Release ' || ((1 + i % 8 + 3) / 4) || '\Sprint ' || (1 + i % 8),
		   '', now(), now(), 1
		 FROM generate_series(1, $3) AS i`,
		// Release tags: most items one; every 11th has two; every 13th differs from the rest; some none.
		`INSERT INTO work_item_tags (organization, project, work_item_id, tag, tag_key, tag_value)
		 SELECT DISTINCT $1, $2, i, 'release:' || v, 'release', v
		 FROM generate_series(1, $3) AS i,
		 LATERAL unnest(CASE WHEN i % 7 = 0 THEN ARRAY[]::text[]
		                     WHEN i % 11 = 0 THEN ARRAY['6.' || (i % 5), '6.' || ((i + 1) % 5)]
		                     WHEN i % 13 = 0 THEN ARRAY['7.' || (i % 3)]
		                     ELSE ARRAY['6.' || ((i * 31 / 17) % 5)] END) AS v`,
		`INSERT INTO work_item_tags (organization, project, work_item_id, tag, tag_key, tag_value)
		 SELECT $1, $2, i, 'area:' || (ARRAY['ui', 'api', 'UI', 'db', 'api '])[1 + i % 5], 'area', btrim((ARRAY['ui', 'api', 'UI', 'db', 'api '])[1 + i % 5])
		 FROM generate_series(1, $3) AS i WHERE i % 3 = 0
		 ON CONFLICT DO NOTHING`,
		`INSERT INTO work_item_tags (organization, project, work_item_id, tag) SELECT $1, $2, i, '6.' || (i % 5) FROM generate_series(1, $3) AS i WHERE i % 17 = 0`,
		`ANALYZE work_item_snapshot, work_item_tags, work_item_type_states, iterations`,
	}
	for _, s := range stmts {
		s = strings.ReplaceAll(s, "$3", strconv.Itoa(n))
		args := []any{org, proj}
		if !strings.Contains(s, "$1") {
			args = nil
		}
		if _, err := tx.Exec(ctx, s, args...); err != nil {
			t.Fatalf("%v\n%s", err, s)
		}
	}
}

// Every rule on about 10,000 generated items, after ANALYZE. The planner chose a plan that
// took 25 s for one rule until its CTE was marked NOT MATERIALIZED, so a rule that gets slow
// again fails here. Set QUALITY_TIMING=1 to print the time per rule.
func TestRuleTimingAtScale(t *testing.T) {
	ctx, tx := testTx(t)
	const org, proj = "qtest", "SCALE"
	generate(t, ctx, tx, org, proj, 10000)
	rules, err := Rules()
	if err != nil {
		t.Fatal(err)
	}
	total := time.Duration(0)
	for _, r := range rules {
		start := time.Now()
		rows, err := tx.Query(ctx, r.SQL, r.args(org, proj, boardtime.Date(time.Now(), time.UTC))...)
		if err != nil {
			t.Fatalf("%s: %v", r.ID, err)
		}
		n := 0
		for rows.Next() {
			n++
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			t.Fatalf("%s: %v", r.ID, err)
		}
		d := time.Since(start)
		total += d
		if os.Getenv("QUALITY_TIMING") != "" {
			fmt.Printf("%-32s %6d rows %8.1f ms\n", r.ID, n, float64(d.Microseconds())/1000)
		}
		if d > 2*time.Second {
			t.Errorf("%s took %v on 10,000 items", r.ID, d)
		}
	}
	start := time.Now()
	res, err := runNow(ctx, tx, org, proj)
	if err != nil {
		t.Fatal(err)
	}
	if os.Getenv("QUALITY_TIMING") != "" {
		fmt.Printf("%-32s %6d open %8.1f ms (queries alone %.1f ms)\n", "Run (all rules, first)", res.TotalOpen(), float64(time.Since(start).Microseconds())/1000, float64(total.Microseconds())/1000)
		start = time.Now()
		if _, err := runNow(ctx, tx, org, proj); err != nil {
			t.Fatal(err)
		}
		fmt.Printf("%-32s %6s      %8.1f ms\n", "Run (all rules, repeat)", "", float64(time.Since(start).Microseconds())/1000)
	}
	if res.TotalOpen() == 0 {
		t.Error("the generated data produced no findings; the timing proves nothing")
	}
	for _, c := range res.Rules {
		if c.Open == 0 {
			t.Errorf("%s produced nothing on the generated data", c.RuleID)
		}
	}
}
