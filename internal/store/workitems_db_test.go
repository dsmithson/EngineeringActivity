package store

import (
	"context"
	"encoding/json"
	"reflect"
	"sort"
	"testing"
	"time"
)

const (
	dbOrg  = "dbapi"
	dbProj = "DBAPI"
)

var dbToday = time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)

// seedWorkItemDB writes a small graph in its own organization. Ids:
//
//	1 feature, 2 story under 1, 3 bug without parent, 4 removed bug, 5 task without parent,
//	6 gone (deleted) task under 2, 7 removed task, 8 gone and removed task, 9 live task under gone 6, 10 live story without a parent.
//
// A second project in the same organization reuses ids 1 and 2 with other tags, so a tag
// query that ignores the project shows up. It has fewer items, so the main project is the scope.
func seedWorkItemDB(t *testing.T, s *Store) {
	t.Helper()
	ctx := context.Background()
	clean := func() {
		for _, q := range []string{
			`DELETE FROM work_item_findings WHERE organization = 'dbapi'`,
			`DELETE FROM work_item_snapshot WHERE organization = 'dbapi'`,
			`DELETE FROM work_item_type_states WHERE organization = 'dbapi'`,
			`DELETE FROM iterations WHERE organization = 'dbapi'`,
			`DELETE FROM identities WHERE identity_id LIKE 'dbapi:%'`,
		} {
			if _, err := s.Pool.Exec(ctx, q); err != nil {
				t.Fatal(err)
			}
		}
	}
	clean()
	t.Cleanup(clean)
	stmts := []string{
		`INSERT INTO identities (identity_id, kind, display_name, is_service) VALUES ('dbapi:a', 'fixture', 'Ann Api', false), ('dbapi:b', 'fixture', 'Bo Api', true), ('dbapi:c', 'fixture', 'Bo Api', true)`,
		`INSERT INTO work_item_type_states (organization, project, work_item_type, state, category, color, sort_order)
		 SELECT 'dbapi', 'DBAPI', t, st.s, st.c, 'aaaaaa', st.n FROM unnest(ARRAY['Feature', 'User Story', 'Bug', 'Task']) t,
		 (VALUES (1, 'New', 'Proposed'), (2, 'Active', 'InProgress'), (3, 'Closed', 'Completed'), (4, 'Removed', 'Removed'), (5, 'Review', 'InProgress')) AS st(n, s, c)`,
		`INSERT INTO iterations VALUES ('dbapi', 'DBAPI', 'DBAPI', 'DBAPI', 0, NULL, NULL),
			('dbapi', 'DBAPI', 'DBAPI\Release', 'Release', 1, '2026-12-01', '2027-01-31'),
			('dbapi', 'DBAPI', 'DBAPI\Release\Sprint 1', 'Sprint 1', 2, '2026-12-23', '2027-01-05')`,
		`INSERT INTO work_item_snapshot (organization, project, work_item_id, work_item_type, title, state, assignee_identity_id, parent_id,
				iteration_path, area_path, priority, tags_raw, created_at, changed_at, revision, gone_at, gone_reason)
		 VALUES
		 ('dbapi','DBAPI',1,'Feature','One','New','dbapi:a',NULL,'DBAPI\Release',NULL,1,'','2026-01-01','2026-01-01',3,NULL,NULL),
		 ('dbapi','DBAPI',2,'User Story','Two','Active','dbapi:b',1,'DBAPI\Release\Sprint 1','DBAPI\Core',2,'','2026-01-01','2026-01-01',3,NULL,NULL),
		 ('dbapi','DBAPI',3,'Bug','Three','Active','unassigned',NULL,NULL,NULL,NULL,'','2026-01-01','2026-01-01',3,NULL,NULL),
		 ('dbapi','DBAPI',4,'Bug','Four','Removed','dbapi:a',NULL,NULL,NULL,NULL,'','2026-01-01','2026-01-01',3,NULL,NULL),
		 ('dbapi','DBAPI',5,'Task','Five','New','dbapi:a',NULL,NULL,NULL,NULL,'','2026-01-01','2026-01-01',3,NULL,NULL),
		 ('dbapi','DBAPI',6,'Task','Six','Closed','dbapi:a',2,NULL,NULL,NULL,'','2026-01-01','2026-01-01',3,now(),'deleted'),
		 ('dbapi','DBAPI',7,'Task','Seven','Removed','dbapi:a',2,NULL,NULL,NULL,'','2026-01-01','2026-01-01',3,NULL,NULL),
		 ('dbapi','DBAPI',8,'Task','Eight','Removed','dbapi:a',2,NULL,NULL,NULL,'','2026-01-01','2026-01-01',3,now(),'not_listed'),
		 ('dbapi','DBAPI',9,'Task','Nine','Active','dbapi:a',6,NULL,NULL,NULL,'','2026-01-01','2026-01-01',3,NULL,NULL),
		 ('dbapi','DBAPI',10,'User Story','Ten','New','dbapi:a',NULL,NULL,NULL,NULL,'','2026-01-01','2026-01-01',3,NULL,NULL),
		 ('dbapi','OTHER',1,'Feature','Other one','New','unassigned',NULL,NULL,NULL,NULL,'','2026-01-01','2026-01-01',3,NULL,NULL),
		 ('dbapi','OTHER',2,'Feature','Other two','New','unassigned',NULL,NULL,NULL,NULL,'','2026-01-01','2026-01-01',3,NULL,NULL)`,
		`INSERT INTO work_item_tags (organization, project, work_item_id, tag, tag_key, tag_value) VALUES
		 ('dbapi','DBAPI',1,'release:1.0','release','1.0'),
		 ('dbapi','DBAPI',2,'release:1.0','release','1.0'),
		 ('dbapi','DBAPI',2,'release: 1.0','release','1.0'),
		 ('dbapi','DBAPI',2,'release:2.0','release','2.0'),
		 ('dbapi','DBAPI',2,'hotfix',NULL,NULL),
		 ('dbapi','DBAPI',4,'release:1.0','release','1.0'),
		 ('dbapi','DBAPI',6,'release:3.0','release','3.0'),
		 ('dbapi','OTHER',1,'release:9.9','release','9.9'),
		 ('dbapi','OTHER',2,'hotfix',NULL,NULL)`,
		`INSERT INTO work_item_findings (organization, project, rule_id, work_item_id, detail, first_seen_at, resolved_at) VALUES
		 ('dbapi','DBAPI','rule-a',1,'{"n": 1}','2026-12-01',NULL),
		 ('dbapi','DBAPI','rule-a',2,'{}','2026-12-02',NULL),
		 ('dbapi','DBAPI','rule-b',3,'{}','2026-12-03',NULL),
		 ('dbapi','DBAPI','rule-a',5,'{}','2026-12-01', now() - interval '1 day'),
		 ('dbapi','DBAPI','rule-a',4,'{}','2026-01-01', now() - interval '100 days'),
		 ('dbapi','OTHER','rule-z',1,'{}','2026-12-01',NULL)`,
	}
	for _, q := range stmts {
		if _, err := s.Pool.Exec(ctx, q); err != nil {
			t.Fatalf("%v\n%s", err, q)
		}
	}
}

func itemIDs(d WorkItemsData) []int {
	ids := []int{}
	for _, it := range d.Items {
		ids = append(ids, it.ID)
	}
	sort.Ints(ids)
	return ids
}

func TestWorkItemsOnDatabase(t *testing.T) {
	s := testDB(t)
	seedWorkItemDB(t, s)
	ctx := context.Background()
	base := WorkItemsOptions{Today: dbToday}
	type want struct {
		ids            []int
		removed, gone  int
		release1, uses int // count of items with release 1.0, and distinct items with the key
		releaseValues  int
	}
	cases := map[string]struct {
		removed, gone bool
		w             want
	}{
		"neither":       {false, false, want{[]int{1, 2, 3, 5, 9, 10}, 2, 2, 2, 2, 2}},
		"removed":       {true, false, want{[]int{1, 2, 3, 4, 5, 7, 9, 10}, 0, 2, 3, 3, 2}},
		"gone":          {false, true, want{[]int{1, 2, 3, 5, 6, 9, 10}, 3, 0, 2, 3, 3}},
		"removed, gone": {true, true, want{[]int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}, 0, 0, 3, 4, 3}},
	}
	for name, c := range cases {
		o := base
		o.Organization, o.Project, o.IncludeRemoved, o.IncludeGone = dbOrg, dbProj, c.removed, c.gone
		d, err := s.WorkItems(ctx, o)
		if err != nil {
			t.Fatal(name, err)
		}
		if got := itemIDs(d); !reflect.DeepEqual(got, c.w.ids) {
			t.Errorf("%s: ids %v want %v", name, got, c.w.ids)
		}
		if d.Omitted.Removed != c.w.removed || d.Omitted.Gone != c.w.gone {
			t.Errorf("%s: omitted %+v want removed %d gone %d", name, d.Omitted, c.w.removed, c.w.gone)
		}
		if d.Truncated || d.Project != dbProj {
			t.Errorf("%s: truncated %v project %q", name, d.Truncated, d.Project)
		}
		var rel *TagKeySummary
		for i := range d.TagKeys {
			if d.TagKeys[i].Key == "release" {
				rel = &d.TagKeys[i]
			}
		}
		if rel == nil || rel.Uses != c.w.uses || len(rel.Values) != c.w.releaseValues || rel.Values[0].Value != "1.0" || rel.Values[0].Count != c.w.release1 {
			t.Errorf("%s: release summary %+v", name, rel)
		}
		for _, k := range d.TagKeys {
			for _, v := range k.Values {
				if v.Value == "9.9" {
					t.Errorf("%s: a tag of the other project leaked in", name)
				}
			}
		}
		if len(d.PlainTags) != 1 || d.PlainTags[0].Tag != "hotfix" || d.PlainTags[0].Count != 1 {
			t.Errorf("%s: plain tags %+v (the other project's hotfix must not count)", name, d.PlainTags)
		}
	}

	o := base
	o.Organization, o.Project, o.IncludeRemoved, o.IncludeGone = dbOrg, dbProj, true, true
	d, _ := s.WorkItems(ctx, o)
	byID := map[int]WorkItem{}
	for _, it := range d.Items {
		byID[it.ID] = it
	}
	two := byID[2]
	if len(two.Tags) != 3 { // release 1.0 once, release 2.0, hotfix
		t.Errorf("item 2 tags %v", two.Tags)
	}
	if !two.ParentIn || two.Parent == nil || *two.Parent != 1 {
		t.Errorf("item 2 parent %+v", two)
	}
	if byID[9].ParentIn || byID[6].Gone != "deleted" || byID[8].Gone != "not_listed" || byID[1].Gone != "" {
		t.Errorf("pin/gone flags: 9 %+v 6 %+v", byID[9], byID[6])
	}
	if byID[3].Assignee != -1 || d.People[two.Assignee].ID != "dbapi:b" || !d.People[two.Assignee].IsService {
		t.Errorf("people: %+v item3 %+v", d.People, byID[3])
	}
	if d.Iterations.Current == nil || *d.Iterations.Current != `DBAPI\Release\Sprint 1` || len(d.Iterations.Nodes) != 3 {
		t.Errorf("iterations %+v", d.Iterations)
	}
	if d.Types[d.Items[0].Type].Name != "Feature" {
		t.Errorf("types %+v", d.Types)
	}

	// The cap keeps the newest and says so.
	o.Limit = 4
	if d, _ = s.WorkItems(ctx, o); !d.Truncated || len(d.Items) != 4 {
		t.Errorf("cap: truncated %v items %d", d.Truncated, len(d.Items))
	}
}

func TestQualityOnDatabase(t *testing.T) {
	s := testDB(t)
	seedWorkItemDB(t, s)
	o := WorkItemsOptions{Organization: dbOrg, Project: dbProj}
	q, err := s.Quality(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	type pair struct {
		Rule string
		ID   int
	}
	var open, resolved []pair
	for _, f := range q.Findings {
		open = append(open, pair{f.Rule, f.ID})
		if f.ResolvedAt != nil {
			t.Error("open finding with resolvedAt")
		}
	}
	for _, f := range q.Resolved {
		resolved = append(resolved, pair{f.Rule, f.ID})
		if f.ResolvedAt == nil {
			t.Error("resolved finding without resolvedAt")
		}
	}
	if !reflect.DeepEqual(open, []pair{{"rule-a", 1}, {"rule-a", 2}, {"rule-b", 3}}) {
		t.Errorf("open %v", open)
	}
	if !reflect.DeepEqual(resolved, []pair{{"rule-a", 5}}) { // the 100-day-old one is out, and so is the other project's
		t.Errorf("resolved %v", resolved)
	}
	var detail map[string]int
	_ = json.Unmarshal(q.Findings[0].Detail, &detail)
	if detail["n"] != 1 || q.Findings[0].FirstSeen.Format("2006-01-02") != "2026-12-01" {
		t.Errorf("detail %s first %v", q.Findings[0].Detail, q.Findings[0].FirstSeen)
	}
	// Live: 1,2,3,4,5,7,9,10; removed 4,7; gone 6,8; bugs without a parent that are not removed: 3 only.
	if q.Stats != (QualityStats{Items: 8, Removed: 2, Gone: 2, BugsWithoutParent: 1}) {
		t.Errorf("stats %+v", q.Stats)
	}
}

// Each of these changes what a page would show, so each must change the ETag, whether or not
// the collector raised the snapshot version. Restoring the data restores the tag.
func TestWorkItemsTagOnDatabase(t *testing.T) {
	s := testDB(t)
	seedWorkItemDB(t, s)
	ctx := context.Background()
	o := WorkItemsOptions{Organization: dbOrg, Project: dbProj, Today: dbToday}
	tag := func(o WorkItemsOptions) string {
		v, err := s.WorkItemsTag(ctx, o)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	base := tag(o)
	if tag(o) != base {
		t.Fatal("no change, same tag")
	}
	for _, c := range []struct{ name, change, revert string }{
		{"parent set", `UPDATE work_item_snapshot SET parent_id = 1 WHERE project = 'DBAPI' AND work_item_id = 3`, `UPDATE work_item_snapshot SET parent_id = NULL WHERE project = 'DBAPI' AND work_item_id = 3`},
		{"parent moved", `UPDATE work_item_snapshot SET parent_id = 5 WHERE project = 'DBAPI' AND work_item_id = 2`, `UPDATE work_item_snapshot SET parent_id = 1 WHERE project = 'DBAPI' AND work_item_id = 2`},
		{"parent removed", `UPDATE work_item_snapshot SET parent_id = NULL WHERE project = 'DBAPI' AND work_item_id = 2`, `UPDATE work_item_snapshot SET parent_id = 1 WHERE project = 'DBAPI' AND work_item_id = 2`},
		{"state, same category", `UPDATE work_item_snapshot SET state = 'Review' WHERE project = 'DBAPI' AND work_item_id = 3`, `UPDATE work_item_snapshot SET state = 'Active' WHERE project = 'DBAPI' AND work_item_id = 3`},
		{"state, other category", `UPDATE work_item_snapshot SET state = 'Closed' WHERE project = 'DBAPI' AND work_item_id = 3`, `UPDATE work_item_snapshot SET state = 'Active' WHERE project = 'DBAPI' AND work_item_id = 3`},
		{"assignee", `UPDATE work_item_snapshot SET assignee_identity_id = 'dbapi:b' WHERE project = 'DBAPI' AND work_item_id = 3`, `UPDATE work_item_snapshot SET assignee_identity_id = 'unassigned' WHERE project = 'DBAPI' AND work_item_id = 3`},
		{"assignee, same display name", `UPDATE work_item_snapshot SET assignee_identity_id = 'dbapi:c' WHERE project = 'DBAPI' AND work_item_id = 2`, `UPDATE work_item_snapshot SET assignee_identity_id = 'dbapi:b' WHERE project = 'DBAPI' AND work_item_id = 2`},
		{"changed date", `UPDATE work_item_snapshot SET changed_at = '2026-02-01' WHERE project = 'DBAPI' AND work_item_id = 3`, `UPDATE work_item_snapshot SET changed_at = '2026-01-01' WHERE project = 'DBAPI' AND work_item_id = 3`},
		{"title", `UPDATE work_item_snapshot SET title = 'Three!' WHERE project = 'DBAPI' AND work_item_id = 3`, `UPDATE work_item_snapshot SET title = 'Three' WHERE project = 'DBAPI' AND work_item_id = 3`},
		{"priority NULL to 0", `UPDATE work_item_snapshot SET priority = 0 WHERE project = 'DBAPI' AND work_item_id = 3`, `UPDATE work_item_snapshot SET priority = NULL WHERE project = 'DBAPI' AND work_item_id = 3`},
		{"iteration", `UPDATE work_item_snapshot SET iteration_path = 'DBAPI\Release' WHERE project = 'DBAPI' AND work_item_id = 3`, `UPDATE work_item_snapshot SET iteration_path = NULL WHERE project = 'DBAPI' AND work_item_id = 3`},
		{"area path", `UPDATE work_item_snapshot SET area_path = 'DBAPI\Core' WHERE project = 'DBAPI' AND work_item_id = 3`, `UPDATE work_item_snapshot SET area_path = NULL WHERE project = 'DBAPI' AND work_item_id = 3`},
		{"tag value", `UPDATE work_item_tags SET tag = 'release:1.1', tag_value = '1.1' WHERE project = 'DBAPI' AND work_item_id = 1`, `UPDATE work_item_tags SET tag = 'release:1.0', tag_value = '1.0' WHERE project = 'DBAPI' AND work_item_id = 1`},
		{"tag added", `INSERT INTO work_item_tags VALUES ('dbapi','DBAPI',3,'wip',NULL,NULL)`, `DELETE FROM work_item_tags WHERE project = 'DBAPI' AND work_item_id = 3`},
		{"gone", `UPDATE work_item_snapshot SET gone_at = now(), gone_reason = 'deleted' WHERE project = 'DBAPI' AND work_item_id = 3`, `UPDATE work_item_snapshot SET gone_at = NULL, gone_reason = NULL WHERE project = 'DBAPI' AND work_item_id = 3`},
		{"person name", `UPDATE identities SET display_name = 'Ann Renamed' WHERE identity_id = 'dbapi:a'`, `UPDATE identities SET display_name = 'Ann Api' WHERE identity_id = 'dbapi:a'`},
		{"state category", `UPDATE work_item_type_states SET category = 'Resolved' WHERE project = 'DBAPI' AND work_item_type = 'Bug' AND state = 'Active'`, `UPDATE work_item_type_states SET category = 'InProgress' WHERE project = 'DBAPI' AND work_item_type = 'Bug' AND state = 'Active'`},
		{"state color", `UPDATE work_item_type_states SET color = 'bbbbbb' WHERE project = 'DBAPI' AND work_item_type = 'Bug' AND state = 'Active'`, `UPDATE work_item_type_states SET color = 'aaaaaa' WHERE project = 'DBAPI' AND work_item_type = 'Bug' AND state = 'Active'`},
		{"iteration dates", `UPDATE iterations SET finish_date = '2027-01-06' WHERE project = 'DBAPI' AND name = 'Sprint 1'`, `UPDATE iterations SET finish_date = '2027-01-05' WHERE project = 'DBAPI' AND name = 'Sprint 1'`},
		{"snapshot version", `UPDATE app_metadata SET value = (value::bigint + 1)::text WHERE key = 'work_item_snapshot_version'`, `UPDATE app_metadata SET value = (value::bigint - 1)::text WHERE key = 'work_item_snapshot_version'`},
	} {
		if _, err := s.Pool.Exec(ctx, c.change); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if tag(o) == base {
			t.Errorf("%s did not change the tag", c.name)
		}
		if _, err := s.Pool.Exec(ctx, c.revert); err != nil {
			t.Fatalf("%s revert: %v", c.name, err)
		}
		if tag(o) != base {
			t.Errorf("%s: reverting did not restore the tag", c.name)
		}
	}
	// Request flags, the date and the cap are part of the payload, so of the tag.
	seen := map[string]string{base: "base"}
	for name, mod := range map[string]func(*WorkItemsOptions){
		"removed": func(x *WorkItemsOptions) { x.IncludeRemoved = true },
		"gone":    func(x *WorkItemsOptions) { x.IncludeGone = true },
		"today":   func(x *WorkItemsOptions) { x.Today = dbToday.AddDate(0, 0, 40) },
		"limit":   func(x *WorkItemsOptions) { x.Limit = 3 },
	} {
		x := o
		mod(&x)
		v := tag(x)
		if prev, dup := seen[v]; dup {
			t.Errorf("%s shares a tag with %s", name, prev)
		}
		seen[v] = name
	}
	// The local date and the zone setting count, but not the time of day.
	phoenix, err := time.LoadLocation("America/Phoenix")
	if err != nil {
		t.Fatal(err)
	}
	zoned := func(at string, loc *time.Location) string {
		x := o
		x.TimeZone = loc
		if x.Today, err = time.Parse(time.RFC3339, at); err != nil {
			t.Fatal(err)
		}
		return tag(x)
	}
	noon := zoned("2026-12-30T19:00:00Z", phoenix)
	if zoned("2026-12-31T06:59:00Z", phoenix) != noon {
		t.Error("the tag changed although the local date did not (it is already tomorrow in UTC)")
	}
	if zoned("2026-12-31T07:00:00Z", phoenix) == noon {
		t.Error("the tag must change at local midnight")
	}
	if zoned("2026-12-30T19:00:00Z", time.UTC) == noon {
		t.Error("the tag must change with the setting, also when the date is the same")
	}
	if zoned("2026-12-30T19:00:00Z", nil) != zoned("2026-12-30T19:00:00Z", time.UTC) {
		t.Error("no zone means UTC")
	}
	// The fallback flag can change while the current iteration stays the same, because the date
	// passes the sprint's end or the sprint's dates change. The tag must change each time.
	mustExec(t, s, `UPDATE iterations SET start_date = NULL, finish_date = NULL WHERE organization = 'dbapi' AND name = 'Release'`)
	view := func(at string) (bool, string) {
		x := o
		if x.Today, err = time.Parse(time.RFC3339, at); err != nil {
			t.Fatal(err)
		}
		d, err := s.WorkItems(ctx, x)
		if err != nil {
			t.Fatal(err)
		}
		if c := d.Iterations.Current; c == nil || *c != `DBAPI\Release\Sprint 1` {
			t.Fatalf("%s: current %v", at, c)
		}
		return d.Iterations.CurrentIsFallback, tag(x)
	}
	inside, insideTag := view("2027-01-05T12:00:00Z")
	after, afterTag := view("2027-01-06T12:00:00Z")
	mustExec(t, s, `UPDATE iterations SET finish_date = '2027-01-04' WHERE organization = 'dbapi' AND name = 'Sprint 1'`)
	shortened, shortenedTag := view("2027-01-05T12:00:00Z")
	mustExec(t, s, `UPDATE iterations SET finish_date = '2027-01-05' WHERE organization = 'dbapi' AND name = 'Sprint 1'`)
	mustExec(t, s, `UPDATE iterations SET start_date = '2026-12-01', finish_date = '2027-01-31' WHERE organization = 'dbapi' AND name = 'Release'`)
	if inside || !after || !shortened {
		t.Errorf("fallback: inside %v, after %v, shortened %v", inside, after, shortened)
	}
	if insideTag == afterTag || insideTag == shortenedTag {
		t.Error("the tag did not change with the fallback flag")
	}
	// NULL versus empty must not collide (concat_ws would have dropped the NULL).
	mustExec(t, s, `UPDATE work_item_snapshot SET area_path = '' WHERE project = 'DBAPI' AND work_item_id = 3`)
	if tag(o) == base {
		t.Error("NULL area path and empty area path share a tag")
	}
	mustExec(t, s, `UPDATE work_item_snapshot SET area_path = NULL WHERE project = 'DBAPI' AND work_item_id = 3`)

	// Quality validator.
	qo := WorkItemsOptions{Organization: dbOrg, Project: dbProj}
	qtag := func() string {
		v, err := s.QualityTag(ctx, qo)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	qbase := qtag()
	for _, c := range []struct{ name, change, revert string }{
		{"finding added", `INSERT INTO work_item_findings (organization, project, rule_id, work_item_id) VALUES ('dbapi','DBAPI','rule-c',9)`, `DELETE FROM work_item_findings WHERE rule_id = 'rule-c'`},
		{"finding resolved", `UPDATE work_item_findings SET resolved_at = now() WHERE project = 'DBAPI' AND rule_id = 'rule-b'`, `UPDATE work_item_findings SET resolved_at = NULL WHERE project = 'DBAPI' AND rule_id = 'rule-b'`},
		{"detail", `UPDATE work_item_findings SET detail = '{"n": 2}' WHERE project = 'DBAPI' AND rule_id = 'rule-a' AND work_item_id = 1`, `UPDATE work_item_findings SET detail = '{"n": 1}' WHERE project = 'DBAPI' AND rule_id = 'rule-a' AND work_item_id = 1`},
		{"stats", `UPDATE work_item_snapshot SET gone_at = now(), gone_reason = 'deleted' WHERE project = 'DBAPI' AND work_item_id = 3`, `UPDATE work_item_snapshot SET gone_at = NULL, gone_reason = NULL WHERE project = 'DBAPI' AND work_item_id = 3`},
	} {
		mustExec(t, s, c.change)
		if qtag() == qbase {
			t.Errorf("quality: %s did not change the tag", c.name)
		}
		mustExec(t, s, c.revert)
		if qtag() != qbase {
			t.Errorf("quality: %s: revert did not restore the tag", c.name)
		}
	}
}

func mustExec(t *testing.T, s *Store, q string) int64 {
	t.Helper()
	tag, err := s.Pool.Exec(context.Background(), q)
	if err != nil {
		t.Fatalf("%v\n%s", err, q)
	}
	return tag.RowsAffected()
}

// The cap is a safety valve that must drop the oldest items, never the newest.
func TestWorkItemsCapKeepsNewestOnDatabase(t *testing.T) {
	s := testDB(t)
	seedWorkItemDB(t, s)
	// Item 7 is the newest, then 2, then 9; the rest keep the seed date.
	mustExec(t, s, `UPDATE work_item_snapshot SET changed_at = '2026-12-20' WHERE project = 'DBAPI' AND work_item_id = 7`)
	mustExec(t, s, `UPDATE work_item_snapshot SET changed_at = '2026-12-10' WHERE project = 'DBAPI' AND work_item_id = 2`)
	mustExec(t, s, `UPDATE work_item_snapshot SET changed_at = '2026-12-05' WHERE project = 'DBAPI' AND work_item_id = 9`)
	o := WorkItemsOptions{Organization: dbOrg, Project: dbProj, Today: dbToday, IncludeRemoved: true, IncludeGone: true, Limit: 3}
	d, err := s.WorkItems(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	if !d.Truncated || !reflect.DeepEqual(itemIDs(d), []int{2, 7, 9}) {
		t.Errorf("truncated %v, kept %v; want the three newest 2, 7, 9", d.Truncated, itemIDs(d))
	}
	// Exactly at the cap is not truncated.
	o.Limit = 10
	if d, _ = s.WorkItems(context.Background(), o); d.Truncated || len(d.Items) != 10 {
		t.Errorf("at the cap: truncated %v items %d", d.Truncated, len(d.Items))
	}
}

// An identity merged into another shows as the canonical person: one entry in people, and
// items of both point at it.
func TestWorkItemsRespectMergedIdentitiesOnDatabase(t *testing.T) {
	s := testDB(t)
	seedWorkItemDB(t, s)
	ctx := context.Background()
	mustExec(t, s, `UPDATE work_item_snapshot SET assignee_identity_id = 'dbapi:c' WHERE project = 'DBAPI' AND work_item_id = 3`)
	o := WorkItemsOptions{Organization: dbOrg, Project: dbProj, Today: dbToday}
	before, err := s.WorkItemsTag(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, s, `INSERT INTO identity_merges (identity_id, canonical_identity_id) VALUES ('dbapi:c', 'dbapi:b')`)
	if after, _ := s.WorkItemsTag(ctx, o); after == before {
		t.Error("merging an identity must change the tag")
	}
	d, err := s.WorkItems(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	var three, two WorkItem
	for _, it := range d.Items {
		switch it.ID {
		case 3:
			three = it
		case 2:
			two = it
		}
	}
	for _, p := range d.People {
		if p.ID == "dbapi:c" {
			t.Errorf("the merged identity must not appear in people: %+v", d.People)
		}
	}
	if three.Assignee < 0 || d.People[three.Assignee].ID != "dbapi:b" || three.Assignee != two.Assignee {
		t.Errorf("items 2 and 3 should share the canonical person: %+v %+v in %+v", two, three, d.People)
	}
}
