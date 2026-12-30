package store

import (
	"context"
	"os"
	"testing"
	"time"
)

func sp(s string) *string { return &s }

func TestCurrentIteration(t *testing.T) {
	n := func(path string, depth int, start, finish string) IterationNode {
		x := IterationNode{Path: path, Name: path, Depth: depth}
		if start != "" {
			x.Start = sp(start)
		}
		if finish != "" {
			x.Finish = sp(finish)
		}
		return x
	}
	today := "2026-12-30"
	cases := map[string]struct {
		nodes []IterationNode
		want  string
	}{
		"leaf beats release": {[]IterationNode{n("P", 0, "", ""), n("P\\R", 1, "2026-12-01", "2027-01-31"), n("P\\R\\S1", 2, "2026-12-23", "2027-01-05"), n("P\\R\\S0", 2, "2026-12-09", "2026-12-22")}, "P\\R\\S1"},
		"boundary dates count": {[]IterationNode{n("P\\S", 1, "2026-12-30", "2026-12-30")}, "P\\S"},
		"none contains: latest start": {[]IterationNode{n("P\\A", 1, "2026-10-01", "2026-10-14"), n("P\\B", 1, "2026-11-01", "2026-11-14"), n("P\\Future", 1, "2027-02-01", "2027-02-14")}, "P\\B"},
		"undated ignored": {[]IterationNode{n("P", 0, "", ""), n("P\\Backlog", 1, "", "")}, ""},
		"start without finish only in fallback": {[]IterationNode{n("P\\Open", 1, "2026-12-01", "")}, "P\\Open"},
		"order does not matter": {[]IterationNode{n("P\\S2", 2, "2026-12-20", "2027-01-02"), n("P\\S1", 2, "2026-12-20", "2027-01-02")}, "P\\S1"},
	}
	for name, c := range cases {
		got := CurrentIteration(c.nodes, today)
		if (c.want == "") != (got == nil) || (got != nil && *got != c.want) {
			t.Errorf("%s: got %v want %q", name, got, c.want)
		}
	}
}

func raw(id int, typ, state string, parent *int, person string) rawWorkItem {
	return rawWorkItem{id: id, typ: typ, title: "t", state: state, person: person, parent: parent, changed: time.Date(2026, 12, 1, 0, 0, id, 0, time.UTC)}
}

func TestBuildWorkItemsDistinctCountsAndIndexes(t *testing.T) {
	p1 := 1
	missing := 999
	in := workItemInput{limit: 100, today: "2026-12-30", people: map[string]WorkItemPerson{"fixture:b": {ID: "fixture:b", Name: "B"}, "fixture:a": {ID: "fixture:a", Name: "A"}},
		rows: []rawWorkItem{raw(3, "Task", "Closed", &p1, "unassigned"), raw(2, "User Story", "Odd", &p1, "fixture:b"), raw(1, "Feature", "New", nil, "fixture:a"), raw(4, "Task", "New", &missing, "fixture:a")},
		tags: []rawTag{
			// Item 2 has two spellings of one value (stored as two tag rows) plus a second value.
			{2, sp("release"), sp("3.2.0"), "release:3.2.0"}, {2, sp("release"), sp("3.2.0"), "release: 3.2.0"}, {2, sp("release"), sp("3.3.0"), "release:3.3.0"},
			{1, sp("release"), sp("3.2.0"), "release:3.2.0"}, {1, nil, nil, "hotfix"}, {2, nil, nil, "hotfix"},
		},
		states: []rawStateRow{{"Feature", "New", "Proposed", "b2b2b2"}, {"Task", "New", "Proposed", ""}, {"Task", "Closed", "Completed", ""}, {"User Story", "New", "Proposed", ""}}}
	out := buildWorkItems(in)
	if len(out.Items) != 4 || out.Items[0].ID != 1 || out.Truncated {
		t.Fatalf("items %+v", out.Items)
	}
	// Types ordered Feature, User Story, Task; the unknown story state is added as Unknown.
	if out.Types[0].Name != "Feature" || out.Types[1].Name != "User Story" || out.Types[2].Name != "Task" {
		t.Fatalf("types %+v", out.Types)
	}
	last := out.Types[1].States[len(out.Types[1].States)-1]
	if last.Name != "Odd" || last.Category != "Unknown" {
		t.Fatalf("state %+v", last)
	}
	if len(out.People) != 2 || out.People[0].Name != "A" || out.Items[2].Assignee != -1 || out.Items[1].Assignee != 1 {
		t.Fatalf("people %+v / %+v", out.People, out.Items)
	}
	if !out.Items[1].ParentIn || out.Items[3].ParentIn || out.Items[0].Parent != nil {
		t.Fatalf("pin flags %+v", out.Items)
	}
	if len(out.Items[1].Tags) != 3 { // item 2: 3.2.0 once, 3.3.0, hotfix
		t.Fatalf("tags %v", out.Items[1].Tags)
	}
	k := out.TagKeys[0]
	if k.Key != "release" || k.Uses != 2 || k.Values[0].Value != "3.2.0" || k.Values[0].Count != 2 || k.Values[1].Count != 1 {
		t.Fatalf("tag keys %+v", out.TagKeys)
	}
	if len(out.PlainTags) != 1 || out.PlainTags[0].Count != 2 {
		t.Fatalf("plain %+v", out.PlainTags)
	}
}

func TestBuildWorkItemsCapKeepsNewestAndSaysSo(t *testing.T) {
	in := workItemInput{limit: 2, today: "2026-12-30", people: map[string]WorkItemPerson{},
		rows: []rawWorkItem{raw(30, "Task", "New", nil, "unassigned"), raw(20, "Task", "New", nil, "unassigned"), raw(10, "Task", "New", nil, "unassigned")}}
	out := buildWorkItems(in)
	if !out.Truncated || len(out.Items) != 2 || out.Items[0].ID != 20 || out.Items[1].ID != 30 {
		t.Fatalf("%+v", out.Items)
	}
}

func testDB(t *testing.T) *Store {
	t.Helper()
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping PostgreSQL integration test")
	}
	s, err := Open(context.Background(), url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

// A parent change that leaves revision, changed date and row count alone must still change
// the validator, because the collector bumps the snapshot version. A change that only the
// content shows (version not bumped) is covered by the fingerprint.
func TestWorkItemsTagTracksContent(t *testing.T) {
	s := testDB(t)
	ctx := context.Background()
	const org, proj = "apitest", "APITEST"
	clean := func() {
		_, _ = s.Pool.Exec(ctx, `DELETE FROM work_item_snapshot WHERE organization = $1`, org)
		_, _ = s.Pool.Exec(ctx, `DELETE FROM iterations WHERE organization = $1`, org)
	}
	clean()
	t.Cleanup(clean)
	for _, q := range []string{
		`INSERT INTO work_item_snapshot (organization, project, work_item_id, work_item_type, title, state, assignee_identity_id, parent_id, tags_raw, created_at, changed_at, revision)
		 SELECT 'apitest', 'APITEST', id, 'User Story', 'x', 'New', 'unassigned', NULL, '', '2026-01-01', '2026-01-01', 3 FROM generate_series(1, 3) id`,
		`INSERT INTO work_item_tags VALUES ('apitest', 'APITEST', 2, 'release:1.0', 'release', '1.0')`,
	} {
		if _, err := s.Pool.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	o := WorkItemsOptions{Organization: org, Project: proj, Today: time.Date(2026, 12, 30, 0, 0, 0, 0, time.UTC)}
	tag := func() string {
		v, err := s.WorkItemsTag(ctx, o)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	base := tag()
	if tag() != base {
		t.Fatal("no change, same tag")
	}
	mutations := []string{
		`UPDATE work_item_snapshot SET parent_id = 1 WHERE organization = 'apitest' AND work_item_id = 3`,
		`UPDATE work_item_snapshot SET parent_id = 2 WHERE organization = 'apitest' AND work_item_id = 3`,
		`UPDATE work_item_snapshot SET parent_id = NULL WHERE organization = 'apitest' AND work_item_id = 3`,
		`UPDATE work_item_tags SET tag_value = '2.0', tag = 'release:2.0' WHERE organization = 'apitest'`,
		`UPDATE work_item_snapshot SET area_path = 'APITEST\Core' WHERE organization = 'apitest' AND work_item_id = 1`,
		`UPDATE work_item_snapshot SET gone_at = now(), gone_reason = 'deleted' WHERE organization = 'apitest' AND work_item_id = 1`,
		`UPDATE work_item_snapshot SET gone_at = NULL, gone_reason = NULL WHERE organization = 'apitest' AND work_item_id = 1`,
	}
	seen := map[string]int{base: -1}
	for i, m := range mutations {
		if _, err := s.Pool.Exec(ctx, m); err != nil {
			t.Fatal(err)
		}
		cur := tag()
		if prev, dup := seen[cur]; dup && i != len(mutations)-1 && i != 2 {
			t.Errorf("mutation %d (%s) left the tag equal to state %d", i, m, prev)
		}
		seen[cur] = i
	}
	// The last two mutations undo each other's effect on the data: back to the base content
	// apart from the changed tag value, so just check the parent round trip explicitly.
	_, _ = s.Pool.Exec(ctx, `UPDATE work_item_tags SET tag_value = '1.0', tag = 'release:1.0' WHERE organization = 'apitest'`)
	_, _ = s.Pool.Exec(ctx, `UPDATE work_item_snapshot SET area_path = NULL WHERE organization = 'apitest'`)
	if tag() != base {
		t.Error("restoring the content restores the tag")
	}
}
