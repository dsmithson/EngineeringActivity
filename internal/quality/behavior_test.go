package quality

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// scene builds a small disposable project (invented items only) inside the test transaction.
// Its vocabulary has New (Proposed), Active (InProgress), Closed (Completed) and Removed for
// every type; the state "Parked" is deliberately missing, so its category is Unknown.
type scene struct {
	t         *testing.T
	ctx       context.Context
	tx        pgx.Tx
	org, proj string
}

func newScene(t *testing.T, proj string) *scene {
	ctx, tx := testTx(t)
	s := &scene{t: t, ctx: ctx, tx: tx, org: "qtest", proj: proj}
	s.exec(`INSERT INTO work_item_type_states (organization, project, work_item_type, state, category, sort_order)
		SELECT $1, $2, ty, st, cat, n FROM unnest(ARRAY['Epic', 'Feature', 'User Story', 'Bug', 'Task']) AS ty,
		(VALUES (1, 'New', 'Proposed'), (2, 'Active', 'InProgress'), (3, 'Closed', 'Completed'), (4, 'Removed', 'Removed')) AS s(n, st, cat)`, s.org, s.proj)
	return s
}

func (s *scene) exec(sql string, args ...any) {
	s.t.Helper()
	if _, err := s.tx.Exec(s.ctx, sql, args...); err != nil {
		s.t.Fatal(err)
	}
}

// item adds a live item. iter is an iteration path below the project name ("" for none);
// tags is a "; "-separated list parsed like the collector does.
func (s *scene) item(id int, typ, state string, parent any, tags string, iter ...string) {
	s.t.Helper()
	var path any
	if len(iter) > 0 {
		path = s.proj + "\\" + iter[0]
	}
	s.exec(`INSERT INTO work_item_snapshot (organization, project, work_item_id, work_item_type, title, state, assignee_identity_id, parent_id, iteration_path, tags_raw, created_at, changed_at, revision)
		VALUES ($1, $2, $3, $4, 'Invented item', $5, 'unassigned', $6, $7, $8, now(), now(), 1)`, s.org, s.proj, id, typ, state, parent, path, tags)
	s.exec(`INSERT INTO work_item_tags (organization, project, work_item_id, tag, tag_key, tag_value)
		SELECT DISTINCT ON (btrim(p)) $1, $2, $3, btrim(p), lower(m[1]), m[2]
		FROM unnest(string_to_array($4, ';')) AS p
		LEFT JOIN LATERAL regexp_match(btrim(p), '^([A-Za-z][A-Za-z0-9_-]*)\s*:\s*(\S.*)$') AS m ON true
		WHERE btrim(p) <> ''`, s.org, s.proj, id, tags)
}

func (s *scene) run() Result {
	s.t.Helper()
	res, err := runNow(s.ctx, s.tx, s.org, s.proj)
	if err != nil {
		s.t.Fatal(err)
	}
	return res
}

func (s *scene) open(rule string) []int {
	s.t.Helper()
	return openFindings(s.t, s.ctx, s.tx, s.org, s.proj)[rule]
}

func (s *scene) expect(rule string, want ...int) {
	s.t.Helper()
	got := s.open(rule)
	if want == nil {
		want = []int(nil)
	}
	if !reflect.DeepEqual(got, want) {
		s.t.Errorf("%s: open findings %v, want %v", rule, got, want)
	}
}

func TestRemovedItemsAreIgnored(t *testing.T) {
	s := newScene(t, "REMOVED")
	today := "(now() AT TIME ZONE 'UTC')::date"
	s.exec(`INSERT INTO iterations (organization, project, path, name, depth) VALUES ($1, $2, $2 || '\Release 1', 'Release 1', 1)`, s.org, s.proj)
	s.exec(`INSERT INTO iterations (organization, project, path, name, depth, start_date, finish_date)
		VALUES ($1, $2, $2 || '\Release 1\Sprint 1', 'Sprint 1', 2, `+today+` - 3, `+today+` + 3)`, s.org, s.proj)
	const sprint = `Release 1\Sprint 1`

	// release-mismatch: a removed child, then a removed parent, each disjoint from the other side.
	s.item(1, "Feature", "Active", nil, "release:1.0")
	s.item(2, "User Story", "Removed", 1, "release:2.0")
	s.item(3, "Feature", "Removed", nil, "release:1.0")
	s.item(4, "User Story", "Active", 3, "release:2.0")
	// multiple-releases
	s.item(5, "Bug", "Removed", nil, "release:1.0; release:2.0")
	// open-child-closed-parent: removed child, and a child whose state is not in the vocabulary.
	s.item(6, "Feature", "Closed", nil, "release:1.0")
	s.item(7, "User Story", "Removed", 6, "release:1.0")
	s.item(8, "User Story", "Parked", 6, "release:1.0")
	s.item(9, "User Story", "Active", 6, "release:1.0") // the only one that counts
	// no-release-current-iteration
	s.item(10, "Bug", "Removed", nil, "", sprint)
	// task-without-parent: removed, unknown state, closed
	s.item(11, "Task", "Removed", nil, "release:1.0")
	s.item(12, "Task", "Parked", nil, "release:1.0")
	s.item(13, "Task", "Closed", nil, "release:1.0")
	// parent-without-release-single/mixed: a removed child must not add a second release, and a
	// removed parent is not reported.
	s.item(14, "Feature", "Active", nil, "")
	s.item(15, "User Story", "Active", 14, "release:1.0")
	s.item(16, "User Story", "Removed", 14, "release:2.0")
	s.item(17, "Feature", "Removed", nil, "")
	s.item(18, "User Story", "Active", 17, "release:1.0")
	s.item(27, "Feature", "Removed", nil, "")
	s.item(28, "User Story", "Active", 27, "release:1.0") // removed parent, one release
	s.item(29, "User Story", "Active", 17, "release:2.0") // removed parent 17: mixed
	s.item(19, "Feature", "Active", nil, "")
	s.item(20, "User Story", "Removed", 19, "release:1.0") // only a removed child: no finding at all
	// parent-out-of-scope
	s.item(21, "User Story", "Removed", 999, "release:1.0")
	// version-tag-not-release
	s.item(22, "Bug", "Removed", nil, "3.4.0")
	// hierarchy-skip: removed child, removed parent feature
	s.item(23, "Feature", "Active", nil, "release:1.0")
	s.item(24, "Task", "Removed", 23, "release:1.0")
	s.item(25, "Feature", "Removed", nil, "release:1.0")
	s.item(26, "Task", "Active", 25, "release:1.0")
	// tag-variant: removed items do not vote and are not flagged. Without the filter the five
	// removed "Ui" tags would win and the live "ui" would be flagged instead of "Ui".
	for i := 0; i < 5; i++ {
		s.item(30+i, "Bug", "Removed", nil, "area:Ui; release:1.0")
	}
	s.item(40, "Bug", "Active", nil, "area:ui; release:1.0")
	s.item(41, "Bug", "Active", nil, "area:Ui; release:1.0")
	s.item(42, "Bug", "Removed", nil, "area:UI; release:1.0")

	s.run()
	s.expect("release-mismatch")
	s.expect("multiple-releases")
	s.expect("open-child-closed-parent", 9)
	s.expect("no-release-current-iteration")
	s.expect("task-without-parent")
	s.expect("parent-without-release-single", 14)
	s.expect("parent-without-release-mixed")
	s.expect("parent-out-of-scope")
	s.expect("version-tag-not-release")
	s.expect("hierarchy-skip")
	s.expect("tag-variant", 41)
}

func TestParentLoopTerminates(t *testing.T) {
	s := newScene(t, "LOOP")
	s.exec(`INSERT INTO iterations (organization, project, path, name, depth, start_date, finish_date)
		VALUES ($1, $2, $2 || '\Sprint 1', 'Sprint 1', 1, (now() AT TIME ZONE 'UTC')::date - 3, (now() AT TIME ZONE 'UTC')::date + 3)`, s.org, s.proj)
	// 1 and 2 are each other's parent and neither has a release; 3 and 4 form a loop where 4 has one.
	s.item(1, "User Story", "Active", 2, "", `Sprint 1`)
	s.item(2, "User Story", "Active", 1, "", `Sprint 1`)
	s.item(3, "User Story", "Active", 4, "", `Sprint 1`)
	s.item(4, "User Story", "Active", 3, "release:1.0", `Sprint 1`)
	s.item(5, "User Story", "Active", 5, "", `Sprint 1`) // its own parent
	done := make(chan struct{})
	go func() { s.run(); close(done) }()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("the rules did not finish on a parent loop")
	}
	s.expect("no-release-current-iteration", 1, 2, 5)
}

func TestCurrentIterationBetweenSprints(t *testing.T) {
	s := newScene(t, "BETWEEN")
	mk := func(path string, from, to int) {
		s.exec(`INSERT INTO iterations (organization, project, path, name, depth, start_date, finish_date)
			VALUES ($1, $2, $2 || $3, 'node', 1, (now() AT TIME ZONE 'UTC')::date + $4::int, (now() AT TIME ZONE 'UTC')::date + $5::int)`, s.org, s.proj, `\`+path, from, to)
	}
	undated := func(path string) {
		s.exec(`INSERT INTO iterations (organization, project, path, name, depth) VALUES ($1, $2, $2 || $3, 'node', 2)`, s.org, s.proj, `\`+path)
	}
	// The release runs for 60 days around today; its sprints ended 10 days ago and start in 10 days.
	mk("Release", -30, 30)
	mk(`Release\Sprint 1`, -30, -10)
	mk(`Release\Sprint 2`, 10, 30)
	undated(`Release\Notes`)
	undated(`Release\Sprint 1\Old notes`)
	untagged := func(id int, path string) { s.item(id, "User Story", "Active", nil, "", path) }
	s.item(99, "Epic", "Active", nil, "release:1.0") // the project uses release tags at all
	untagged(1, `Release`)                           // on the current node: flagged
	untagged(2, `Release\Notes`)                     // undated child of the current node: flagged
	untagged(3, `Release\Sprint 1`)                  // finished sprint
	untagged(4, `Release\Sprint 2`)                  // planned sprint
	untagged(5, `Release\Sprint 1\Old notes`)        // below a finished sprint
	s.run()
	s.expect("no-release-current-iteration", 1, 2)
}

func TestCurrentIterationPrefersTheSprint(t *testing.T) {
	s := newScene(t, "SPRINTS")
	mk := func(path string, depth, from, to int) {
		s.exec(`INSERT INTO iterations (organization, project, path, name, depth, start_date, finish_date)
			VALUES ($1, $2, $2 || $3, 'node', $6, (now() AT TIME ZONE 'UTC')::date + $4::int, (now() AT TIME ZONE 'UTC')::date + $5::int)`, s.org, s.proj, `\`+path, from, to, depth)
	}
	mk("Release", 1, -30, 30)
	mk(`Release\Sprint 1`, 2, -30, -10)
	mk(`Release\Sprint 2`, 2, -3, 3)
	s.exec(`INSERT INTO iterations (organization, project, path, name, depth) VALUES ($1, $2, $2 || '\Release\Sprint 2\Team', 'Team', 3)`, s.org, s.proj)
	s.item(99, "Epic", "Active", nil, "release:1.0") // the project uses release tags at all
	for id, path := range map[int]string{1: `Release`, 2: `Release\Sprint 1`, 3: `Release\Sprint 2`, 4: `Release\Sprint 2\Team`} {
		s.item(id, "User Story", "Active", nil, "", path)
	}
	s.run()
	s.expect("no-release-current-iteration", 3, 4)
}

// The rule follows the date it is given, not the database clock or the session's time zone.
func TestCurrentIterationUsesTheGivenDate(t *testing.T) {
	s := newScene(t, "GIVENDATE")
	s.exec(`SET LOCAL timezone = 'Pacific/Kiritimati'`) // UTC+14
	s.exec(`INSERT INTO iterations (organization, project, path, name, depth, start_date, finish_date) VALUES
		($1, $2, $2 || '\Sprint 1', 'Sprint 1', 1, '2026-03-02', '2026-03-15'),
		($1, $2, $2 || '\Sprint 2', 'Sprint 2', 1, '2026-03-16', '2026-03-29')`, s.org, s.proj)
	s.item(99, "Epic", "Active", nil, "release:3.2.0")
	s.item(1, "User Story", "Active", nil, "", "Sprint 1")
	s.item(2, "User Story", "Active", nil, "", "Sprint 2")
	for _, c := range []struct {
		today string
		want  []int
	}{{"2026-03-01", nil}, {"2026-03-02", []int{1}}, {"2026-03-15", []int{1}}, {"2026-03-16", []int{2}}, {"2026-03-30", nil}} {
		if _, err := Run(s.ctx, s.tx, s.org, s.proj, c.today); err != nil {
			t.Fatal(err)
		}
		s.expect("no-release-current-iteration", c.want...)
	}
}

// Release tags are inherited as on the board (resolveTag in the pages' model): the nearest parent
// with a tag counts, and the chain ends at a Removed or gone parent, whatever is above it.
func TestReleaseInheritanceStopsAtRemovedAndGoneParents(t *testing.T) {
	s := newScene(t, "INHERIT")
	s.exec(`INSERT INTO iterations (organization, project, path, name, depth, start_date, finish_date)
		VALUES ($1, $2, $2 || '\Sprint 1', 'Sprint 1', 1, '2026-03-02', '2026-03-15')`, s.org, s.proj)
	const release = "release:3.2.0"
	// Each parent is outside the sprint, so only the stories and tasks can be flagged.
	s.item(1, "Epic", "Active", nil, release)
	s.item(10, "Feature", "Active", 1, "")
	s.item(11, "User Story", "Active", 10, "", "Sprint 1") // grandparent, through a live parent
	s.item(20, "Feature", "Closed", nil, release)
	s.item(21, "User Story", "Active", 20, "", "Sprint 1") // closed parents count
	s.item(30, "Feature", "Parked", nil, release)
	s.item(31, "User Story", "Active", 30, "", "Sprint 1") // so do parents in an unknown state

	s.item(40, "Feature", "Removed", nil, release)
	s.item(41, "User Story", "Active", 40, "", "Sprint 1") // only a Removed parent has the tag: flagged
	s.item(42, "Task", "Active", 41, "", "Sprint 1")       // the same one level down: flagged
	s.item(43, "User Story", "Active", 40, release, "Sprint 1")
	s.item(44, "Task", "Active", 43, "", "Sprint 1") // found before the Removed parent
	s.item(50, "Feature", "Removed", 1, "")
	s.item(51, "User Story", "Active", 50, "", "Sprint 1") // the grandparent above a Removed parent: flagged

	s.item(60, "Feature", "Active", nil, release)
	s.item(61, "User Story", "Active", 60, "", "Sprint 1") // only a gone parent has the tag: flagged
	s.item(70, "Feature", "Active", 1, "")
	s.item(71, "User Story", "Active", 70, "", "Sprint 1") // the grandparent above a gone parent: flagged
	s.exec(`UPDATE work_item_snapshot SET gone_at = now(), gone_reason = 'deleted'
		WHERE organization = $1 AND project = $2 AND work_item_id IN (60, 70)`, s.org, s.proj)

	if _, err := Run(s.ctx, s.tx, s.org, s.proj, "2026-03-04"); err != nil {
		t.Fatal(err)
	}
	s.expect("no-release-current-iteration", 41, 42, 51, 61, 71)
	// The rules that compare a parent with its children leave out Removed and gone ones as well.
	s.expect("release-mismatch")
	s.expect("parent-without-release-mixed")
	s.expect("parent-without-release-single")
}

func TestVersionTags(t *testing.T) {
	s := newScene(t, "VERSIONS")
	s.item(1, "Bug", "Active", nil, "v3.2.0; release:1.0")
	s.item(2, "Bug", "Active", nil, "3.2.0; release:3.2.0")
	s.item(3, "Bug", "Active", nil, "v3.2.0; release:3.2.0") // matching release, with the v dropped
	s.item(4, "Bug", "Active", nil, "3.2.0; release:v3.2.0") // matching release, as written
	s.item(5, "Bug", "Active", nil, "v2; release:1.0")       // not a version: one number
	s.item(6, "Bug", "Active", nil, "version:3.2.0; v1.2")   // key:value is not a plain tag
	s.run()
	s.expect("version-tag-not-release", 1, 6)
	var tag, suggest string
	if err := s.tx.QueryRow(s.ctx, `SELECT detail->>'tag', detail->>'suggest' FROM work_item_findings
		WHERE organization = $1 AND project = $2 AND rule_id = 'version-tag-not-release' AND work_item_id = 1`, s.org, s.proj).Scan(&tag, &suggest); err != nil {
		t.Fatal(err)
	}
	if tag != "v3.2.0" || suggest != "release:3.2.0" {
		t.Errorf("tag %q suggest %q, want v3.2.0 and release:3.2.0 (no second lane for the v)", tag, suggest)
	}
}

func TestSkippedRuleResolvesItsFindings(t *testing.T) {
	s := newScene(t, "SKIP")
	s.item(1, "Feature", "Active", nil, "release:1.0")
	s.item(2, "User Story", "Active", 1, "release:2.0")
	s.item(3, "Task", "Active", nil, "")
	res := s.run()
	s.expect("release-mismatch", 2)
	if !res.Changed {
		t.Error("first run should report a change")
	}
	s.exec(`DELETE FROM work_item_tags WHERE organization = $1 AND project = $2 AND tag_key = 'release'`, s.org, s.proj)
	res = s.run()
	s.expect("release-mismatch")
	s.expect("task-without-parent", 3)
	if !res.Changed {
		t.Error("resolving by skipping should report a change")
	}
	for _, c := range res.Rules {
		if c.RuleID == "release-mismatch" && (!c.Skipped || c.Resolved != 1) {
			t.Errorf("counts %+v", c)
		}
	}
}

func TestDetailChangeAndChangedFlag(t *testing.T) {
	s := newScene(t, "DETAIL")
	s.item(1, "Feature", "Active", nil, "release:1.0")
	s.item(2, "User Story", "Active", 1, "release:2.0")
	if !s.run().Changed {
		t.Error("first run: Changed = false")
	}
	time.Sleep(20 * time.Millisecond)
	if res := s.run(); res.Changed {
		t.Errorf("a repeat run reported a change: %+v", res)
	}
	// Same finding, new detail: the parent's release changes but is still disjoint.
	s.exec(`UPDATE work_item_tags SET tag = 'release:1.5', tag_value = '1.5' WHERE organization = $1 AND project = $2 AND work_item_id = 1`, s.org, s.proj)
	res := s.run()
	if !res.Changed {
		t.Error("detail change: Changed = false")
	}
	for _, c := range res.Rules {
		if c.RuleID == "release-mismatch" && (c.DetailChanged != 1 || c.New+c.Reopened+c.Resolved != 0) {
			t.Errorf("counts %+v", c)
		}
	}
	var parentRelease string
	if err := s.tx.QueryRow(s.ctx, `SELECT detail->'parentRelease'->>0 FROM work_item_findings
		WHERE organization = $1 AND project = $2 AND rule_id = 'release-mismatch'`, s.org, s.proj).Scan(&parentRelease); err != nil {
		t.Fatal(err)
	}
	if parentRelease != "1.5" {
		t.Errorf("stored detail was not updated: %q", parentRelease)
	}
	if res := s.run(); res.Changed {
		t.Errorf("run after the detail change reported a change again: %+v", res)
	}
}

func TestRetiredRulesAndOldFindings(t *testing.T) {
	s := newScene(t, "OLD")
	insert := func(rule string, id int, resolvedDaysAgo any) {
		s.exec(`INSERT INTO work_item_findings (organization, project, rule_id, work_item_id, resolved_at)
			VALUES ($1, $2, $3, $4, CASE WHEN $5::int IS NULL THEN NULL ELSE now() - make_interval(days => $5::int) END)`, s.org, s.proj, rule, id, resolvedDaysAgo)
	}
	insert("rule-from-the-past", 1, nil) // open, rule gone
	insert("rule-from-the-past", 2, 100) // old and resolved
	insert("task-without-parent", 3, 91) // old and resolved
	insert("task-without-parent", 4, 89) // recent and resolved: kept
	res := s.run()
	if res.Retired != 1 || res.Purged != 2 || !res.Changed {
		t.Errorf("result %+v", res)
	}
	var open int
	var ids []int
	rows, err := s.tx.Query(s.ctx, `SELECT work_item_id FROM work_item_findings WHERE organization = $1 AND project = $2 ORDER BY 1`, s.org, s.proj)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var id int
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	rows.Close()
	if !reflect.DeepEqual(ids, []int{1, 4}) {
		t.Errorf("remaining findings %v, want [1 4]", ids)
	}
	if err := s.tx.QueryRow(s.ctx, `SELECT count(*) FROM work_item_findings WHERE organization = $1 AND project = $2 AND resolved_at IS NULL`, s.org, s.proj).Scan(&open); err != nil || open != 0 {
		t.Errorf("open findings left: %d %v", open, err)
	}
	// Purging alone is not a change a reader sees.
	if res := s.run(); res.Changed || res.Retired != 0 {
		t.Errorf("second run %+v", res)
	}
}

// Findings of other projects must survive a run: the retired-rule update and the old-finding
// delete are both limited to the project being run.
func TestRunLeavesOtherProjectsAlone(t *testing.T) {
	s := newScene(t, "MINE")
	insert := func(proj, rule string, id int, resolvedDaysAgo any) {
		s.exec(`INSERT INTO work_item_findings (organization, project, rule_id, work_item_id, resolved_at)
			VALUES ($1, $2, $3, $4, CASE WHEN $5::int IS NULL THEN NULL ELSE now() - make_interval(days => $5::int) END)`, s.org, proj, rule, id, resolvedDaysAgo)
	}
	insert("YOURS", "rule-from-the-past", 1, nil)  // open, rule gone: must stay open
	insert("YOURS", "task-without-parent", 2, 200) // old and resolved: must stay
	insert("MINE", "rule-from-the-past", 3, nil)
	insert("MINE", "task-without-parent", 4, 200)
	res := s.run()
	if res.Retired != 1 || res.Purged != 1 {
		t.Errorf("result %+v, want one retired and one purged", res)
	}
	var open, kept int
	if err := s.tx.QueryRow(s.ctx, `SELECT count(*) FROM work_item_findings WHERE organization = $1 AND project = 'YOURS' AND resolved_at IS NULL`, s.org).Scan(&open); err != nil {
		t.Fatal(err)
	}
	if err := s.tx.QueryRow(s.ctx, `SELECT count(*) FROM work_item_findings WHERE organization = $1 AND project = 'YOURS'`, s.org).Scan(&kept); err != nil {
		t.Fatal(err)
	}
	if open != 1 || kept != 2 {
		t.Errorf("another project's findings: %d open and %d kept, want 1 and 2", open, kept)
	}
	// Same project name in another organization.
	if err := s.tx.QueryRow(s.ctx, `SELECT count(*) FROM work_item_findings WHERE organization = $1 AND project = 'MINE'`, s.org).Scan(&kept); err != nil {
		t.Fatal(err)
	}
	if kept != 1 {
		t.Errorf("this project has %d findings left, want only the recently resolved one", kept)
	}
}

// A reopened finding is the only change in this run, and it must still count as one.
func TestReopenAloneIsAChange(t *testing.T) {
	s := newScene(t, "REOPEN")
	s.item(1, "Task", "New", nil, "")
	s.run()
	s.exec(`UPDATE work_item_snapshot SET state = 'Closed' WHERE organization = $1 AND project = $2`, s.org, s.proj)
	s.run()
	s.exec(`UPDATE work_item_snapshot SET state = 'New' WHERE organization = $1 AND project = $2`, s.org, s.proj)
	res := s.run()
	for _, c := range res.Rules {
		if c.RuleID == "task-without-parent" && (c.Reopened != 1 || c.New+c.Resolved+c.DetailChanged != 0) {
			t.Fatalf("counts %+v: this test needs a run where only a reopen happens", c)
		}
	}
	if res.Retired != 0 || !res.Changed {
		t.Errorf("a reopen alone: Changed = %v, want true (%+v)", res.Changed, res)
	}
}
