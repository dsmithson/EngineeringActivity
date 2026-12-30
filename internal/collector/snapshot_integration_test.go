package collector

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dsmithson/EngineeringActivity/internal/ado"
	"github.com/dsmithson/EngineeringActivity/internal/facts"
	"github.com/dsmithson/EngineeringActivity/internal/quality"
	"github.com/dsmithson/EngineeringActivity/internal/store"
	"github.com/jackc/pgx/v5"
)

var boardTypes = []string{"Epic", "Feature", "User Story", "Bug", "Task"}

// fakeBoard answers the snapshot source's reads. items is everything Azure DevOps would
// return by id, in any project; changed and links are what the two changed-since feeds report.
type fakeBoard struct {
	mu                sync.Mutex
	items             map[int]facts.Revision
	changed           []int
	links             []int
	iterations        []facts.Iteration
	typeWithoutStates string
	failBatch         func(ids []int) error
	onBatch           func()

	batches       []int // size of each batch read
	changedSince  []time.Time
	linksSince    []time.Time
	iterationGets int
}

func (f *fakeBoard) changedBoardIDs(since time.Time) ([]int, error) {
	f.changedSince = append(f.changedSince, since)
	if since.Unix() > 0 {
		return slices.Clone(f.changed), nil
	}
	ids := []int{}
	for id, r := range f.items {
		if r.Fields["System.TeamProject"] == "proj" && slices.Contains(boardTypes, r.Fields["System.WorkItemType"].(string)) {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

func (f *fakeBoard) ChangedHierarchyLinkIDs(_ context.Context, since time.Time) ([]int, error) {
	f.linksSince = append(f.linksSince, since)
	return slices.Clone(f.links), nil
}

func (f *fakeBoard) WorkItemsBatch(_ context.Context, ids []int, _ []string) (map[int]facts.Revision, error) {
	if f.onBatch != nil {
		f.onBatch()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.batches = append(f.batches, len(ids))
	if f.failBatch != nil {
		if err := f.failBatch(ids); err != nil {
			return nil, err
		}
	}
	out := map[int]facts.Revision{}
	for _, id := range ids {
		if r, ok := f.items[id]; ok {
			out[id] = r
		}
	}
	return out, nil
}

func (f *fakeBoard) Iterations(context.Context) ([]facts.Iteration, error) {
	f.iterationGets++
	return f.iterations, nil
}

// boardItem builds an item; extra fields override the defaults and nil removes one.
func boardItem(rev int, workItemType string, extra map[string]any) facts.Revision {
	f := map[string]any{"System.TeamProject": "proj", "System.WorkItemType": workItemType, "System.Title": "An item", "System.State": "Active",
		"System.CreatedDate": "2026-01-01T00:00:00Z", "System.ChangedDate": "2026-01-01T00:00:00Z"}
	maps.Copy(f, extra)
	maps.DeleteFunc(f, func(_ string, v any) bool { return v == nil })
	return facts.Revision{Rev: rev, Fields: f}
}

func person(n int, name string) map[string]any {
	return map[string]any{"id": fmt.Sprintf("%08d-0000-0000-0000-000000000000", n), "displayName": name, "uniqueName": fmt.Sprintf("person%d@example.test", n)}
}

type boardTest struct {
	*testing.T
	db   *store.Store
	fake *fakeADO
	c    *Collector
	now  time.Time
	logs bytes.Buffer // of c
}

func newBoardTest(t *testing.T) *boardTest {
	b := &boardTest{T: t, db: testStore(t), now: time.Now().UTC().Truncate(time.Second)}
	b.fake = &fakeADO{states: []string{"New", "Active", "Closed"}}
	b.fake.items = map[int]facts.Revision{}
	b.fake.iterations = []facts.Iteration{{Path: "proj", Name: "proj"}}
	b.c = b.collector()
	b.c.Log = slog.New(slog.NewJSONHandler(&b.logs, nil))
	return b
}

func (b *boardTest) collector() *Collector {
	return &Collector{
		Config: Config{Organization: "org", Project: "proj", WorkItemTypes: []string{"Task"}, BoardWorkItemTypes: boardTypes,
			CompletionStates: facts.ParseCompletionStates("closed"), Overlap: 2 * time.Hour, Bootstrap: 7 * 24 * time.Hour,
			ReconcileEvery: 24 * time.Hour, ReconcileWindow: 7 * 24 * time.Hour, Concurrency: 4, MaxGonePercent: 20},
		ADO: b.fake, Store: b.db, Counters: &ado.Counters{}, Log: slog.New(slog.NewJSONHandler(io.Discard, nil)),
		Now: func() time.Time { return b.now },
	}
}

var snapshotOnly = Request{Mode: ModeScheduled, Sources: map[string]bool{SourceWorkItems: true}}

func (b *boardTest) run(req Request) {
	b.Helper()
	if err := b.c.Run(context.Background(), req); err != nil {
		b.Fatal(err)
	}
}

func (b *boardTest) version() int {
	b.Helper()
	return count(b.T, b.db, `SELECT value::int FROM app_metadata WHERE key = 'work_item_snapshot_version'`)
}

// text runs a query returning one text value; NULL is "NULL".
func (b *boardTest) text(sql string, args ...any) string {
	b.Helper()
	var v *string
	if err := b.db.Pool.QueryRow(context.Background(), sql, args...).Scan(&v); err != nil {
		b.Fatalf("%s: %v", sql, err)
	}
	if v == nil {
		return "NULL"
	}
	return *v
}

func (b *boardTest) want(what, got, want string) {
	b.Helper()
	if got != want {
		b.Fatalf("%s = %q, want %q", what, got, want)
	}
}

// lastRun is "outcome fetched/inserted/updated/unchanged" of the latest work_items run.
func (b *boardTest) lastRun() string {
	b.Helper()
	return b.text(`SELECT outcome || ' ' || concat_ws('/', fetched, inserted, updated, unchanged)
		FROM collection_run_sources WHERE source = 'work_items' ORDER BY finished_at DESC LIMIT 1`)
}

func (b *boardTest) gone(id int) string {
	b.Helper()
	return b.text(`SELECT CASE WHEN gone_at IS NULL THEN 'live' ELSE gone_reason END FROM work_item_snapshot WHERE work_item_id = $1`, id)
}

func TestSnapshotFirstReadAndIncremental(t *testing.T) {
	b := newBoardTest(t)
	start := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	b.fake.iterations = []facts.Iteration{{Path: "proj", Name: "proj"}, {Path: `proj\Sprint 1`, Name: "Sprint 1", Depth: 1, Start: &start, Finish: &start}}
	b.fake.items[10] = boardItem(1, "Feature", nil)
	b.fake.items[50] = boardItem(3, "User Story", map[string]any{"System.Parent": float64(10), "System.Tags": "Release: 3.2.0; hotfix",
		"System.AssignedTo": person(1, "Ann"), "Microsoft.VSTS.Common.Priority": float64(2), "System.IterationPath": `proj\Sprint 1`})
	b.fake.items[60] = boardItem(1, "Test Case", nil)
	b.run(snapshotOnly)
	b.want("first run", b.lastRun(), "success 2/2/0/0")
	b.want("item", b.text(`SELECT concat_ws('|', work_item_type, assignee_identity_id, parent_id, priority, iteration_path, revision) FROM work_item_snapshot WHERE work_item_id = 50`),
		`User Story|00000001-0000-0000-0000-000000000000|10|2|proj\Sprint 1|3`)
	b.want("tags", b.text(`SELECT string_agg(concat_ws('|', tag, tag_key, tag_value), ',' ORDER BY tag DESC) FROM work_item_tags`), "Release: 3.2.0|release|3.2.0,hotfix")
	b.want("states", b.text(`SELECT string_agg(state, ',' ORDER BY sort_order) FROM work_item_type_states WHERE work_item_type = 'Bug'`), "New,Active,Closed")
	b.want("iteration", b.text(`SELECT concat_ws('|', name, depth, start_date) FROM iterations WHERE path = 'proj\Sprint 1'`), "Sprint 1|1|2026-03-01")
	b.want("checkpoint", b.text(`SELECT (watermark = $1 AND coverage_start = 'epoch' AND last_reconcile_at IS NOT NULL)::text FROM sync_checkpoints WHERE source = 'work_items'`, b.now), "true")
	b.want("job", b.text(`SELECT job FROM collection_runs`), "work_items")
	if b.version() != 1 || len(b.fake.linksSince) != 0 {
		t.Fatalf("version %d, links reads %d", b.version(), len(b.fake.linksSince))
	}

	// Five minutes later: both feeds start at the watermark minus the overlap. Re-reading an
	// unchanged item changes nothing, and the vocabulary is not due yet.
	first := b.now
	b.now = b.now.Add(5 * time.Minute)
	b.fake.changed = []int{50}
	b.run(snapshotOnly)
	b.want("unchanged run", b.lastRun(), "success 1/0/0/1")
	since := first.Add(-2 * time.Hour)
	if !b.fake.changedSince[1].Equal(since) || !b.fake.linksSince[0].Equal(since) {
		t.Fatalf("feeds read since %v and %v, want %v", b.fake.changedSince[1], b.fake.linksSince[0], since)
	}
	if b.version() != 1 || b.fake.iterationGets != 1 {
		t.Fatalf("version %d, vocabulary reads %d", b.version(), b.fake.iterationGets)
	}

	// Only the tags change.
	b.fake.items[50].Fields["System.Tags"] = "release:3.3.0"
	b.run(snapshotOnly)
	b.want("tag run", b.lastRun(), "success 1/0/1/0")
	b.want("replaced tags", b.text(`SELECT string_agg(tag, ',') FROM work_item_tags`), "release:3.3.0")
	if b.version() != 2 {
		t.Fatalf("version %d after a tags-only change", b.version())
	}

	// An hour on, the vocabulary is read again; a removed state and iteration disappear, which
	// is a visible change even though no item changed.
	b.now = b.now.Add(time.Hour)
	b.fake.changed, b.fake.states, b.fake.iterations = nil, []string{"Active", "Closed"}, b.fake.iterations[:1]
	b.run(snapshotOnly)
	b.want("states", b.text(`SELECT string_agg(state, ',' ORDER BY sort_order) FROM work_item_type_states WHERE work_item_type = 'Bug'`), "Active,Closed")
	if b.version() != 3 || count(t, b.db, `SELECT count(*) FROM iterations`) != 1 {
		t.Fatalf("version %d after a vocabulary change", b.version())
	}
}

// Azure DevOps often leaves a child's revision and changed date alone when its parent link
// changes, and then only the links feed reports it.
func TestSnapshotReparentWithoutRevision(t *testing.T) {
	b := newBoardTest(t)
	for _, id := range []int{10, 11} {
		b.fake.items[id] = boardItem(1, "Feature", nil)
	}
	b.fake.items[50] = boardItem(3, "User Story", map[string]any{"System.Parent": float64(10)})
	b.run(snapshotOnly)
	b.fake.links = []int{10, 50}
	for i, step := range []struct {
		parent any
		want   string
	}{{float64(11), "11"}, {nil, "NULL"}} {
		b.now = b.now.Add(5 * time.Minute)
		b.fake.items[50] = boardItem(3, "User Story", map[string]any{"System.Parent": step.parent})
		b.run(snapshotOnly)
		b.want("parent", b.text(`SELECT parent_id::text FROM work_item_snapshot WHERE work_item_id = 50`), step.want)
		b.want("run", b.lastRun(), "success 2/0/1/1")
		if b.version() != i+2 {
			t.Fatalf("version %d after re-parenting", b.version())
		}
	}
}

func TestSnapshotDeletionMoveAndRestore(t *testing.T) {
	b := newBoardTest(t)
	for id := 1; id <= 5; id++ {
		b.fake.items[id] = boardItem(1, "Bug", nil)
	}
	b.run(snapshotOnly)

	// Incremental: 1 is deleted, 2 moves to another project, 3 becomes an uncollected type.
	// 900 and 901 come from links to a foreign item and to one that no longer exists.
	b.now = b.now.Add(5 * time.Minute)
	delete(b.fake.items, 1)
	b.fake.items[2] = boardItem(2, "Bug", map[string]any{"System.TeamProject": "elsewhere"})
	b.fake.items[3] = boardItem(2, "Test Case", nil)
	b.fake.items[900] = boardItem(1, "Bug", map[string]any{"System.TeamProject": "elsewhere"})
	b.fake.links = []int{1, 2, 3, 900, 901}
	b.run(snapshotOnly)
	b.want("run", b.lastRun(), "success 5/0/3/0")
	b.want("reasons", b.gone(1)+" "+b.gone(2)+" "+b.gone(3), "deleted not_listed not_listed")
	b.want("rows", b.text(`SELECT count(*)::text FROM work_item_snapshot`), "5")
	version := b.version()
	b.run(snapshotOnly)
	if b.version() != version {
		t.Fatal("items that are already gone counted as changes")
	}

	// Restored: live again although nothing else about it changed.
	b.fake.items[1] = boardItem(1, "Bug", nil)
	b.fake.links = []int{1}
	b.run(snapshotOnly)
	b.want("restored", b.gone(1), "live")
	if b.version() != version+1 {
		t.Fatal("restoring an item must raise the version")
	}

	// 4 is deleted and 5 moves without either feed noticing; the daily full read finds both.
	delete(b.fake.items, 4)
	b.fake.items[5] = boardItem(1, "Bug", map[string]any{"System.TeamProject": "elsewhere"})
	b.fake.links = nil
	b.run(snapshotOnly)
	b.want("before the full read", b.gone(4)+" "+b.gone(5), "live live")
	b.now = b.now.Add(25 * time.Hour)
	b.run(snapshotOnly)
	b.want("after the full read", b.gone(4)+" "+b.gone(5), "deleted not_listed")

	// Rows are kept for a while after an item goes, then purged by a full read.
	if _, err := b.db.Pool.Exec(context.Background(), `UPDATE work_item_snapshot SET gone_at = gone_at - interval '200 days' WHERE work_item_id = 4`); err != nil {
		t.Fatal(err)
	}
	version = b.version()
	b.now = b.now.Add(25 * time.Hour)
	b.run(Request{Mode: ModeReconcile, Sources: snapshotOnly.Sources})
	b.want("rows", b.text(`SELECT string_agg(work_item_id::text, ',' ORDER BY work_item_id) FROM work_item_snapshot`), "1,2,3,5")
	if b.version() != version+1 {
		t.Fatal("a purge must raise the version")
	}
}

func TestSnapshotSurvivesLostAccess(t *testing.T) {
	b := newBoardTest(t)
	b.fake.items[1] = boardItem(1, "Bug", nil)
	b.run(snapshotOnly)
	b.fake.items = nil
	if err := b.c.Run(context.Background(), Request{Mode: ModeReconcile, Sources: snapshotOnly.Sources}); err == nil {
		t.Fatal("an empty project was accepted")
	}
	b.want("item", b.gone(1), "live")
}

// Renaming an iteration changes its items' path without reporting them as changed.
func TestSnapshotIterationRename(t *testing.T) {
	b := newBoardTest(t)
	iterations := func(names ...string) (out []facts.Iteration) {
		for _, n := range names {
			out = append(out, facts.Iteration{Path: `proj\` + n, Name: n, Depth: 1})
		}
		return out
	}
	path := `SELECT iteration_path FROM work_item_snapshot WHERE work_item_id = 1`
	b.fake.iterations = iterations("Sprint 1", "Sprint 2")
	b.fake.items[1] = boardItem(1, "Bug", map[string]any{"System.IterationPath": `proj\Sprint 1`})
	b.run(snapshotOnly)

	b.now = b.now.Add(2 * time.Hour)
	b.fake.iterations = iterations("Sprint One", "Sprint 2")
	b.fake.items[1] = boardItem(1, "Bug", map[string]any{"System.IterationPath": `proj\Sprint One`})
	b.fake.failBatch = func([]int) error { return errors.New("boom") }
	if err := b.c.Run(context.Background(), snapshotOnly); err == nil {
		t.Fatal("expected failure")
	}
	// The retry must still know that a full read is needed.
	b.fake.failBatch = nil
	b.run(snapshotOnly)
	b.want("path", b.text(path), `proj\Sprint One`)
	b.want("orphaned paths", b.text(`SELECT count(*)::text FROM work_item_snapshot s WHERE NOT EXISTS (SELECT 1 FROM iterations i WHERE i.path = s.iteration_path)`), "0")

	// New dates alone need no full read.
	b.now = b.now.Add(2 * time.Hour)
	b.fake.iterations[0].Start = &b.now
	b.run(snapshotOnly)
	b.want("dates-only run", b.lastRun(), "success 0/0/0/0")
}

func TestSnapshotMassDeletion(t *testing.T) {
	b := newBoardTest(t)
	const items = 400 // two batches
	for id := 1; id <= items; id++ {
		b.fake.items[id] = boardItem(1, "Bug", nil)
	}
	b.run(snapshotOnly)
	reconcile := Request{Mode: ModeReconcile, Sources: snapshotOnly.Sources}
	live := `SELECT count(*)::text FROM work_item_snapshot WHERE gone_at IS NULL`

	// 60 of the first batch's 200 is a lot for one batch, but only 15% of the run.
	for id := 1; id <= 60; id++ {
		delete(b.fake.items, id)
	}
	b.logs.Reset()
	b.run(reconcile)
	b.want("live after ordinary clean-up", b.text(live), "340")
	if !strings.Contains(b.logs.String(), `"gone":60`) {
		t.Fatalf("gone items not logged separately: %s", b.logs.String())
	}

	// 69 of 340 is over 20%. Nothing may be written, not even other changes from the same read.
	for id := 201; id <= 235; id++ {
		delete(b.fake.items, id)
	}
	for id := 301; id <= 334; id++ {
		b.fake.items[id] = boardItem(1, "Bug", map[string]any{"System.TeamProject": "elsewhere"})
	}
	b.fake.items[100].Fields["System.Title"] = "Renamed"
	b.fake.states = []string{"Active"}
	before := b.text(`SELECT concat(version.value, vocabulary.value, (SELECT string_agg(s::text, ',') FROM work_item_type_states s), (SELECT string_agg(k::text, ',') FROM work_item_snapshot k))
		FROM app_metadata version, app_metadata vocabulary WHERE version.key = 'work_item_snapshot_version' AND vocabulary.key = 'work_item_vocab_refreshed_at'`)
	b.now = b.now.Add(time.Minute)
	b.logs.Reset()
	if err := b.c.Run(context.Background(), reconcile); err == nil {
		t.Fatal("mass deletion accepted")
	}
	after := b.text(`SELECT concat(version.value, vocabulary.value, (SELECT string_agg(s::text, ',') FROM work_item_type_states s), (SELECT string_agg(k::text, ',') FROM work_item_snapshot k))
		FROM app_metadata version, app_metadata vocabulary WHERE version.key = 'work_item_snapshot_version' AND vocabulary.key = 'work_item_vocab_refreshed_at'`)
	if after != before {
		t.Fatal("a refused read wrote to the snapshot")
	}
	b.want("class", b.text(`SELECT last_error_class FROM sync_checkpoints WHERE source = 'work_items'`), "mass_deletion")
	if log := b.logs.String(); !strings.Contains(log, "69 of 340") || !strings.Contains(log, "credential") || !strings.Contains(log, "--confirm-mass-deletion") {
		t.Fatalf("operator guidance missing: %s", log)
	}

	// The share is configurable, and an operator can confirm a single run.
	b.c.Config.MaxGonePercent = 21
	b.run(reconcile)
	b.want("live with a higher limit", b.text(live), "271")
	for id := 1; id <= items; id++ {
		delete(b.fake.items, id)
	}
	reconcile.ConfirmMassDeletion = true
	b.run(reconcile)
	b.want("live after confirming", b.text(live), "0")
}

func TestSnapshotSmallProjectCleanUp(t *testing.T) {
	b := newBoardTest(t)
	for id := 1; id <= 20; id++ {
		b.fake.items[id] = boardItem(1, "Bug", nil)
	}
	b.run(snapshotOnly)
	for id := 1; id <= 19; id++ {
		delete(b.fake.items, id)
	}
	b.run(Request{Mode: ModeReconcile, Sources: snapshotOnly.Sources})
	b.want("live", b.text(`SELECT count(*)::text FROM work_item_snapshot WHERE gone_at IS NULL`), "1")
}

// Every stored column must be part of the change detection: re-parenting proves that revision
// and changed date cannot stand in for the others.
func TestSnapshotDetectsEveryColumn(t *testing.T) {
	b := newBoardTest(t)
	b.fake.changed = []int{1}
	base := map[string]any{"System.IterationPath": `proj\Sprint 1`, "System.AreaPath": `proj\Pumps`}
	for _, tc := range []struct {
		column, field string
		value         any
		want          string
	}{
		{"work_item_type", "System.WorkItemType", "Task", "Task"},
		{"title", "System.Title", "Another title", "Another title"},
		{"state", "System.State", "Closed", "Closed"},
		{"assignee_identity_id", "System.AssignedTo", person(1, "Ann"), "00000001-0000-0000-0000-000000000000"},
		{"parent_id", "System.Parent", float64(10), "10"},
		{"iteration_path", "System.IterationPath", `proj\Sprint 2`, `proj\Sprint 2`},
		{"iteration_path", "System.IterationPath", nil, "NULL"},
		{"area_path", "System.AreaPath", `proj\Lights`, `proj\Lights`},
		{"priority", "Microsoft.VSTS.Common.Priority", float64(3), "3"},
		{"tags_raw", "System.Tags", "hotfix", "hotfix"},
		{"created_at", "System.CreatedDate", "2025-12-31T00:00:00Z", "2025-12-31 00:00:00+00"},
		{"changed_at", "System.ChangedDate", "2026-01-05T00:00:00Z", "2026-01-05 00:00:00+00"},
		{"revision", "", nil, "2"},
	} {
		b.fake.items[1] = boardItem(1, "Bug", base)
		b.run(snapshotOnly)
		version := b.version()
		if tc.field == "" {
			b.fake.items[1] = boardItem(2, "Bug", base)
		} else {
			changed := maps.Clone(base)
			changed[tc.field] = tc.value
			b.fake.items[1] = boardItem(1, "Bug", changed)
		}
		b.run(snapshotOnly)
		b.want(tc.column, b.text(`SELECT `+tc.column+`::text FROM work_item_snapshot`), tc.want)
		if b.version() != version+1 {
			t.Fatalf("%s: version %d, want %d", tc.column, b.version(), version+1)
		}
	}
}

// Renaming a person changes what the API serves, whichever job notices it first.
func TestSnapshotAssigneeRename(t *testing.T) {
	b := newBoardTest(t)
	b.fake.items[1] = boardItem(1, "Bug", map[string]any{"System.AssignedTo": person(1, "Ann")})
	b.fake.changed = []int{1}
	b.run(snapshotOnly)
	b.fake.items[1] = boardItem(1, "Bug", map[string]any{"System.AssignedTo": person(1, "Anna")})
	b.run(snapshotOnly)
	b.want("run", b.lastRun(), "success 1/0/0/1")
	if b.version() != 2 {
		t.Fatalf("version %d after a rename seen by the snapshot", b.version())
	}
	b.fake.items[1] = boardItem(1, "Bug", map[string]any{"System.AssignedTo": person(1, "Annika")})
	b.fake.revisions = map[int][]facts.Revision{42: {rev(1, "New", person(1, "Annika"), b.now.Add(-9*time.Hour))}}
	b.run(Request{Mode: ModeScheduled, Sources: map[string]bool{SourceTasks: true}})
	b.run(snapshotOnly)
	if b.version() != 3 {
		t.Fatalf("version %d after a rename seen by the activity job", b.version())
	}
	b.run(snapshotOnly)
	if b.version() != 3 {
		t.Fatal("an unchanged name raised the version")
	}
}

func TestSnapshotReparsesTags(t *testing.T) {
	b := newBoardTest(t)
	b.fake.items[1] = boardItem(1, "Bug", map[string]any{"System.Tags": "team:pumps"})
	b.run(snapshotOnly)
	// As if an older parser had treated every tag as plain.
	if _, err := b.db.Pool.Exec(context.Background(), `UPDATE work_item_tags SET tag_key = NULL, tag_value = NULL;
		UPDATE app_metadata SET value = '0' WHERE key = 'work_item_tag_parser_version'`); err != nil {
		t.Fatal(err)
	}
	version, keyed := b.version(), `SELECT count(tag_key)::text FROM work_item_tags`
	b.run(snapshotOnly)
	b.want("keyed tags before a full read", b.text(keyed), "0")
	reconcile := Request{Mode: ModeReconcile, Sources: snapshotOnly.Sources}
	b.run(reconcile)
	b.want("keyed tags after a full read", b.text(keyed), "1")
	b.run(reconcile)
	if b.version() != version+1 {
		t.Fatalf("version %d, want %d: only one full read parses again", b.version(), version+1)
	}
}

func TestSnapshotTypeConfiguration(t *testing.T) {
	b := newBoardTest(t)
	b.fake.items[1] = boardItem(1, "Bug", nil)
	b.fake.typeWithoutStates = "User Story"
	b.run(snapshotOnly)
	b.want("types", b.text(`SELECT string_agg(DISTINCT work_item_type, ',') FROM work_item_type_states`), "Bug,Epic,Feature,Task")
	if !strings.Contains(b.logs.String(), "work item type does not exist in this project") {
		t.Fatal("no warning about the missing type")
	}
	b.c.Config.BoardWorkItemTypes = []string{"Epic", "bug"}
	err := b.c.Run(context.Background(), Request{Mode: ModeReconcile, Sources: snapshotOnly.Sources})
	if err == nil || !strings.Contains(b.logs.String(), `use \"Bug\"`) {
		t.Fatalf("misspelled type: %v %s", err, b.logs.String())
	}
	b.want("class", b.text(`SELECT last_error_class FROM sync_checkpoints`), "config")
}

// A role that may write the tables but does not own them cannot ANALYZE them.
func TestSnapshotWarnsWithoutStatistics(t *testing.T) {
	b := newBoardTest(t)
	ctx := context.Background()
	exec := func(sql string) {
		t.Helper()
		if _, err := b.db.Pool.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	exec(`CREATE ROLE snapshot_test_writer; GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO snapshot_test_writer`)
	defer exec(`DROP OWNED BY snapshot_test_writer; DROP ROLE snapshot_test_writer`)
	writer, err := store.Open(ctx, os.Getenv("TEST_DATABASE_URL")+"&role=snapshot_test_writer")
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	b.fake.items[1] = boardItem(1, "Bug", nil)
	const warning = "snapshot tables have no statistics"
	b.c.Store = writer
	b.run(snapshotOnly)
	if !strings.Contains(b.logs.String(), warning) {
		t.Fatalf("no warning: %s", b.logs.String())
	}
	b.logs.Reset()
	b.c.Store = b.db
	b.run(Request{Mode: ModeReconcile, Sources: snapshotOnly.Sources})
	if strings.Contains(b.logs.String(), warning) {
		t.Fatal("warned although the owner analyzed the tables")
	}
}

func TestSnapshotUnusableItemKeepsItsRow(t *testing.T) {
	b := newBoardTest(t)
	b.fake.items[1] = boardItem(1, "Bug", nil)
	b.run(snapshotOnly)
	b.fake.items[1] = boardItem(2, "Bug", map[string]any{"System.ChangedDate": "soon"})
	b.fake.changed = []int{1}
	b.run(snapshotOnly)
	b.want("item", b.gone(1)+b.text(`SELECT revision::text FROM work_item_snapshot`), "live1")
	b.want("unusable", b.text(`SELECT max(unknown_stats)::text FROM collection_run_sources`), "1")
}

func TestSnapshotBurstAndFailedBatch(t *testing.T) {
	b := newBoardTest(t)
	b.c.Config.Concurrency = 1 // batches in order, so the failure below follows a commit
	for id := 1; id <= 2600; id++ {
		b.fake.items[id] = boardItem(1, "Task", nil)
	}
	b.run(snapshotOnly)
	b.fake.batches = nil
	b.now = b.now.Add(5 * time.Minute)
	for id := 1; id <= 2600; id++ {
		b.fake.items[id] = boardItem(2, "Task", nil)
		b.fake.changed = append(b.fake.changed, id)
	}
	b.run(snapshotOnly)
	b.want("burst", b.lastRun(), "success 2600/0/2600/0")
	if len(b.fake.batches) != 13 || slices.Max(b.fake.batches) != 200 {
		t.Fatalf("batches %v", b.fake.batches)
	}

	// The first batch commits a change and the second fails: progress stays where it was.
	version, watermark := b.version(), b.text(`SELECT watermark::text FROM sync_checkpoints`)
	b.now = b.now.Add(5 * time.Minute)
	b.fake.items[1] = boardItem(3, "Task", nil)
	b.fake.failBatch = func(ids []int) error {
		if slices.Contains(ids, 201) {
			return errors.New("boom")
		}
		return nil
	}
	if err := b.c.Run(context.Background(), snapshotOnly); err == nil {
		t.Fatal("expected failure")
	}
	b.want("failed run", b.lastRun(), "failed 2600/0/1/199")
	b.want("watermark", b.text(`SELECT watermark::text FROM sync_checkpoints WHERE last_outcome = 'failed'`), watermark)
	if b.version() != version {
		t.Fatal("a failed run must not raise the version")
	}
	// The retry finds the committed change unchanged, yet the version still has to move.
	b.fake.failBatch = nil
	b.run(snapshotOnly)
	b.want("retry", b.lastRun(), "success 2600/0/0/2600")
	if b.version() != version+1 {
		t.Fatal("changes committed by a failed run never raised the version")
	}
}

func TestSnapshotQualityTransaction(t *testing.T) {
	b := newBoardTest(t)
	b.fake.items[1] = boardItem(1, "Bug", nil)
	calls := 0
	b.c.Quality = func(ctx context.Context, tx pgx.Tx, organization, project, today string) (quality.Result, error) {
		calls++
		var items, analyzed int
		var timeout string
		if err := tx.QueryRow(ctx, `SELECT (SELECT count(*) FROM wi_current WHERE organization = $1 AND project = $2),
			(SELECT count(*) FROM pg_class WHERE relname IN ('work_item_snapshot', 'work_item_tags') AND reltuples >= 0),
			current_setting('statement_timeout')`, organization, project).Scan(&items, &analyzed, &timeout); err != nil {
			return quality.Result{}, err
		}
		if items != 1 || analyzed != 2 || timeout != "30s" {
			t.Errorf("rules see %d items, %d analyzed tables, timeout %s", items, analyzed, timeout)
		}
		return quality.Result{Changed: true}, nil
	}
	// Records the timeout in force when the version is raised, later in the same transaction.
	ctx := context.Background()
	if _, err := b.db.Pool.Exec(ctx, `CREATE TABLE test_timeout (value text);
		CREATE FUNCTION test_timeout() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN INSERT INTO test_timeout VALUES (current_setting('statement_timeout')); RETURN NEW; END $$;
		CREATE TRIGGER test_timeout BEFORE UPDATE ON app_metadata FOR EACH ROW WHEN (NEW.key = 'work_item_snapshot_version') EXECUTE FUNCTION test_timeout()`); err != nil {
		t.Fatal(err)
	}
	defer b.db.Pool.Exec(ctx, `DROP TRIGGER test_timeout ON app_metadata; DROP FUNCTION test_timeout(); DROP TABLE test_timeout`)
	b.run(snapshotOnly)
	b.run(snapshotOnly) // rules run even when no item changed
	if calls != 2 || b.version() != 2 {
		t.Fatalf("calls %d version %d", calls, b.version())
	}
	b.want("timeouts after the rules", b.text(`SELECT string_agg(value, ',') FROM test_timeout`), "0,0")
}

// The collector's rule and the read API must name the same sprint at the same instant. Every
// case but the default one gives another sprint when either side uses the UTC date.
func TestBoardTimeZoneAgreement(t *testing.T) {
	day := func(s string) *time.Time {
		d, err := time.Parse(time.DateOnly, s)
		if err != nil {
			t.Fatal(err)
		}
		return &d
	}
	for _, c := range []struct {
		name, zone, at string
		sprint         int
	}{
		{"default", "", "2027-03-01T02:00:00Z", 2},
		{"behind UTC, last evening of the sprint", "America/Phoenix", "2027-03-01T02:00:00Z", 1},
		{"ahead of UTC, first morning of the sprint", "Pacific/Auckland", "2027-02-28T12:00:00Z", 2},
		// Sprint 2 ends on 14 March 2027, when Denver moves from UTC-7 to UTC-6.
		{"daylight saving, before midnight", "America/Denver", "2027-03-15T05:30:00Z", 2},
		{"daylight saving, after midnight", "America/Denver", "2027-03-15T06:30:00Z", 3},
		// Sprint 4 ends on 7 November 2027, when Denver returns to UTC-7.
		{"daylight saving ends, before midnight", "America/Denver", "2027-11-08T06:30:00Z", 4},
	} {
		t.Run(c.name, func(t *testing.T) {
			b := newBoardTest(t)
			var zone *time.Location
			if c.zone != "" {
				var err error
				if zone, err = time.LoadLocation(c.zone); err != nil {
					t.Fatal(err)
				}
			}
			at, err := time.Parse(time.RFC3339, c.at)
			if err != nil {
				t.Fatal(err)
			}
			b.now, b.c.Config.BoardTimeZone = at, zone
			for i, dates := range [][2]string{{"2027-02-15", "2027-02-28"}, {"2027-03-01", "2027-03-14"}, {"2027-03-15", "2027-03-28"},
				{"2027-10-25", "2027-11-07"}, {"2027-11-08", "2027-11-21"}} {
				name := fmt.Sprintf("Sprint %d", i+1)
				b.fake.iterations = append(b.fake.iterations, facts.Iteration{Path: `proj\` + name, Name: name, Depth: 1, Start: day(dates[0]), Finish: day(dates[1])})
				b.fake.items[i+1] = boardItem(1, "Bug", map[string]any{"System.IterationPath": `proj\` + name})
			}
			b.fake.items[99] = boardItem(1, "Epic", map[string]any{"System.Tags": "release:3.2.0"})
			b.run(snapshotOnly)
			b.want("rule", b.text(`SELECT string_agg(work_item_id::text, ',') FROM work_item_findings
				WHERE rule_id = 'no-release-current-iteration' AND resolved_at IS NULL`), fmt.Sprint(c.sprint))
			data, err := b.db.WorkItems(context.Background(), store.WorkItemsOptions{Today: at, TimeZone: zone})
			if err != nil {
				t.Fatal(err)
			}
			if got := data.Iterations.Current; got == nil || *got != fmt.Sprintf(`proj\Sprint %d`, c.sprint) {
				t.Errorf("API current iteration %v, want sprint %d", got, c.sprint)
			}
		})
	}
}

func TestSnapshotFindings(t *testing.T) {
	b := newBoardTest(t)
	ctx := context.Background()
	open := `SELECT coalesce(string_agg(rule_id || ' ' || work_item_id, ',' ORDER BY work_item_id), 'none') FROM work_item_findings WHERE resolved_at IS NULL`
	b.fake.items[1] = boardItem(1, "Task", map[string]any{"System.Title": "Secret title", "System.AssignedTo": person(1, "Ann")})
	b.run(snapshotOnly)
	b.want("findings", b.text(open), "task-without-parent 1")
	if log := b.logs.String(); !strings.Contains(log, `"task-without-parent":{"open":1,"new":1,"reopened":0,"resolved":0,"detail_changed":0}`) ||
		strings.Contains(log, "Secret") || strings.Contains(log, "Ann") {
		t.Fatalf("per-rule counts: %s", log)
	}
	b.run(snapshotOnly)
	if b.version() != 1 {
		t.Fatalf("version %d after an unchanged run", b.version())
	}

	// Only the findings change: this one reopens although no item was touched.
	if _, err := b.db.Pool.Exec(ctx, `UPDATE work_item_findings SET resolved_at = now()`); err != nil {
		t.Fatal(err)
	}
	b.run(snapshotOnly)
	b.want("reopened", b.text(open), "task-without-parent 1")
	b.want("run", b.lastRun(), "success 0/0/0/0")
	if b.version() != 2 {
		t.Fatalf("version %d after a findings-only change", b.version())
	}

	// A rule times out after others have written: the item change and progress are kept, the
	// findings are as they were, and the run is partial.
	b.c.Quality = func(ctx context.Context, tx pgx.Tx, organization, project, today string) (quality.Result, error) {
		if _, err := quality.Run(ctx, tx, organization, project, today); err != nil {
			return quality.Result{}, err
		}
		if _, err := tx.Exec(ctx, `SET LOCAL statement_timeout = '20ms'`); err != nil {
			return quality.Result{}, err
		}
		_, err := tx.Exec(ctx, `SELECT pg_sleep(5)`)
		return quality.Result{Changed: true}, quality.RuleError{RuleID: "slow-rule", Err: err}
	}
	b.now = b.now.Add(5 * time.Minute)
	b.fake.items[2] = boardItem(1, "Epic", nil)
	b.fake.items[1] = boardItem(2, "Task", map[string]any{"System.Parent": float64(2)})
	b.fake.changed = []int{1, 2}
	b.logs.Reset()
	if err := b.c.Run(ctx, snapshotOnly); err == nil {
		t.Fatal("a failing rule must be reported")
	}
	b.want("findings after a failure", b.text(open), "task-without-parent 1")
	b.want("items", b.lastRun(), "success 2/1/1/0")
	b.want("run", b.text(`SELECT outcome || ' ' || error_class FROM collection_runs ORDER BY started_at DESC LIMIT 1`), "partial quality_rules")
	b.want("checkpoint", b.text(`SELECT concat_ws(' ', last_outcome, last_error_class, watermark = $1) FROM sync_checkpoints`, b.now), "success quality_rules t")
	if b.version() != 3 {
		t.Fatalf("version %d: the item change must still be published", b.version())
	}
	if log := b.logs.String(); !strings.Contains(log, `"rule":"slow-rule","sqlstate":"57014"`) || !strings.Contains(log, "work items were saved") {
		t.Fatalf("failure message: %s", log)
	}
	b.now = b.now.Add(5 * time.Minute)
	b.fake.changed = nil
	if err := b.c.Run(ctx, snapshotOnly); err == nil || b.version() != 3 {
		t.Fatalf("failure without changes: %v, version %d", err, b.version())
	}

	// Once the rules work again the findings catch up and the warning clears.
	b.c.Quality = nil
	b.now = b.now.Add(5 * time.Minute)
	b.run(snapshotOnly)
	b.want("findings", b.text(open), "none")
	b.want("checkpoint", b.text(`SELECT concat_ws(' ', last_outcome, last_error_class) FROM sync_checkpoints`), "success")
	if b.version() != 4 {
		t.Fatalf("version %d after recovery", b.version())
	}
}

// The snapshot must not move any activity figure. Ann's commits have no email alias, so they
// count for her Git name; learning an alias from an assignment would move them to her Azure
// identity and to her group, while totals stayed the same.
func TestSnapshotLeavesActivityUnchanged(t *testing.T) {
	b := newBoardTest(t)
	ctx := context.Background()
	hour := b.now.Truncate(time.Hour)
	const repo, ann, ben = "df164785-6f11-4e78-bcb1-ab75ba9677f0", "00000001-0000-0000-0000-000000000000", "00000002-0000-0000-0000-000000000000"
	if err := b.db.UpsertRepository(ctx, facts.Repository{ID: repo, Organization: "org", Project: "proj", Name: "Widgets"}); err != nil {
		t.Fatal(err)
	}
	commits := []facts.Commit{}
	for i, email := range []string{"person1@example.test", "person1@example.test", "person2@example.test"} {
		commits = append(commits, facts.Commit{SHA: fmt.Sprintf("%040d", i+1), AuthorEmail: email, AuthorName: "Dev", CommitterEmail: email, CommitterName: "Dev",
			AuthoredAt: hour.Add(-5 * time.Hour), CommittedAt: hour.Add(-5 * time.Hour), ParentCount: 1, Message: "work", Additions: facts.Int(3),
			Deletions: facts.Int(1), FilesChanged: facts.Int(1), BinaryFiles: facts.Int(0), StatsStatus: facts.StatsOK})
	}
	if _, err := b.db.UpsertCommits(ctx, repo, commits); err != nil {
		t.Fatal(err)
	}
	// Ann is known and in a group, but has no alias.
	if _, err := b.db.Pool.Exec(ctx, `INSERT INTO identities (identity_id, kind, display_name) VALUES ('`+ann+`', 'ado', 'Ann');
		INSERT INTO contributor_groups (group_name) VALUES ('crew');
		INSERT INTO contributor_group_members (group_name, identity_id) VALUES ('crew', '`+ann+`')`); err != nil {
		t.Fatal(err)
	}
	b.fake.revisions = map[int][]facts.Revision{42: {rev(1, "New", person(2, "Ben"), hour.Add(-9*time.Hour)), rev(2, "Closed", person(2, "Ben"), hour.Add(-3*time.Hour))}}
	tasks := map[string]bool{SourceTasks: true}
	b.run(Request{Mode: ModeScheduled, Sources: tasks})

	figures := func() string {
		out := []string{
			b.text(`SELECT concat_ws('|', count(*), min(occurred_at), max(occurred_at), md5(string_agg(t::text, ',' ORDER BY t::text))) FROM task_events t`),
			b.text(`SELECT concat_ws('|', count(*), md5(string_agg(d::text, ',' ORDER BY d::text))) FROM rpt_daily_activity d`),
			b.text(`SELECT md5(string_agg(c::text, ',' ORDER BY c::text)) FROM rpt_commits c`),
			b.text(`SELECT string_agg(email || '=' || identity_id, ',' ORDER BY email) FROM identity_aliases`),
		}
		for _, filter := range []store.ActivityQuery{{}, {IdentityID: ann}, {IdentityID: ben}, {IdentityID: "git:person1@example.test"}, {Group: "crew"}} {
			filter.From, filter.To, filter.Unit, filter.TimeZone = hour.Add(-24*time.Hour), hour, "hour", "UTC"
			buckets, err := b.db.Activity(ctx, filter)
			if err != nil {
				t.Fatal(err)
			}
			commits, completed := 0, 0
			for _, bucket := range buckets {
				commits, completed = commits+bucket.Commits, completed+bucket.TaskCompleted
			}
			out = append(out, fmt.Sprintf("%s%s: %d commits, %d completed", filter.IdentityID, filter.Group, commits, completed))
		}
		active, err := b.db.ActiveIdentities(ctx, hour.Add(-24*time.Hour), hour)
		if err != nil {
			t.Fatal(err)
		}
		return strings.Join(append(out, fmt.Sprint(active)), "\n")
	}
	before := figures()
	b.fake.items[1] = boardItem(1, "Feature", map[string]any{"System.AssignedTo": person(1, "Ann")})
	b.fake.items[2] = boardItem(1, "User Story", map[string]any{"System.AssignedTo": person(2, "Ben")})
	b.fake.items[42] = boardItem(2, "Task", map[string]any{"System.AssignedTo": person(3, "Cat")})
	tasks[SourceWorkItems] = true
	b.run(Request{Mode: ModeScheduled, Sources: tasks})
	b.want("snapshot run", b.lastRun(), "success 3/3/0/0")
	if after := figures(); after != before {
		t.Fatalf("activity figures changed\nbefore:\n%s\nafter:\n%s", before, after)
	}
}

func TestSnapshotAndActivityJobsOverlap(t *testing.T) {
	b := newBoardTest(t)
	b.fake.items[1] = boardItem(1, "Bug", nil)
	b.fake.revisions = map[int][]facts.Revision{42: {rev(1, "New", nil, b.now.Add(-9*time.Hour))}}
	reading, proceed := make(chan struct{}), make(chan struct{})
	finish := sync.OnceFunc(func() { close(proceed) })
	defer finish() // a failed assertion must not leave the paused run holding connections
	b.fake.onBatch = func() { close(reading); <-proceed }
	done := make(chan error, 1)
	go func() { done <- b.collector().Run(context.Background(), snapshotOnly) }()
	<-reading

	// While that snapshot run is reading, the activity job works and only skips the snapshot,
	// and a second snapshot job skips entirely. Neither closes the running row.
	both := Request{Mode: ModeScheduled, Sources: map[string]bool{SourceTasks: true, SourceWorkItems: true}}
	b.run(both)
	b.run(snapshotOnly)
	runs := `SELECT string_agg(job || ' ' || outcome, ', ' ORDER BY job, outcome) FROM collection_runs`
	b.want("runs", b.text(runs), "activity success, work_items running, work_items skipped")
	b.want("sources", b.text(`SELECT string_agg(source || ' ' || outcome, ', ' ORDER BY source, outcome) FROM collection_run_sources`),
		"tasks success, work_items skipped, work_items skipped")
	b.want("skipped checkpoint", b.text(`SELECT count(*)::text FROM sync_checkpoints WHERE source = 'work_items'`), "0")
	finish()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	b.want("runs", b.text(runs), "activity success, work_items skipped, work_items success")
	b.fake.onBatch = nil

	// A snapshot run after a failed activity run must not hide that outcome from monitoring.
	b.fake.failTasks = errors.New("boom")
	b.now = b.now.Add(time.Minute)
	if err := b.c.Run(context.Background(), Request{Mode: ModeScheduled, Sources: map[string]bool{SourceTasks: true}}); err == nil {
		t.Fatal("expected failure")
	}
	b.fake.failTasks = nil
	b.now = b.now.Add(time.Minute)
	b.run(snapshotOnly)
	snap, err := b.db.Metrics(context.Background())
	if err != nil || snap.Last == nil || snap.Last.Outcome != "failed" || snap.Runs["success"] != 1 || snap.Runs["skipped"] != 0 {
		t.Fatalf("metrics %+v %+v %v", snap.Runs, snap.Last, err)
	}
	for _, s := range snap.Sources {
		if s.Source == SourceWorkItems && (s.Totals["skipped"] != 2 || s.LastRun == nil || s.LastRun.Outcome != "success") {
			t.Fatalf("work_items metrics %+v", s)
		}
	}

	// A skipped run is counted, but its zeros must not replace the last real run's numbers.
	release, err := b.db.LockSnapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	b.run(snapshotOnly)
	release()
	if snap, err = b.db.Metrics(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, s := range snap.Sources {
		if s.Source == SourceWorkItems && (s.Totals["skipped"] != 3 || s.LastRun == nil || s.LastRun.Outcome != "success") {
			t.Fatalf("after a skip: work_items metrics %+v", s)
		}
	}

	// A leftover running row is closed only by its own job.
	if _, err := b.db.Pool.Exec(context.Background(), `INSERT INTO collection_runs (run_id, job, mode, started_at, outcome)
		VALUES (gen_random_uuid(), 'activity', 'scheduled', now(), 'running')`); err != nil {
		t.Fatal(err)
	}
	b.run(snapshotOnly)
	b.want("activity row", b.text(`SELECT count(*)::text FROM collection_runs WHERE outcome = 'running'`), "1")
	b.run(Request{Mode: ModeScheduled, Sources: map[string]bool{SourceTasks: true}})
	b.want("activity row", b.text(`SELECT count(*)::text FROM collection_runs WHERE outcome = 'running'`), "0")
}

// Both jobs write the same people at once, listed in opposite orders and renamed each round.
// Without a shared lock order PostgreSQL reports deadlocks.
func TestJobsWriteIdentitiesWithoutDeadlock(t *testing.T) {
	b := newBoardTest(t)
	const people, rounds = 60, 25
	ctx := context.Background()
	names := func(round, i int, job string) facts.Identity {
		return facts.IdentityFromRef(person(i, fmt.Sprintf("%s %d", job, round)))
	}
	if err := b.db.UpsertRepository(ctx, facts.Repository{ID: "df164785-6f11-4e78-bcb1-ab75ba9677f0", Organization: "org", Project: "proj", Name: "Widgets"}); err != nil {
		t.Fatal(err)
	}
	errs := make(chan error, 2)
	go func() {
		for round := range rounds {
			prs := []facts.PullRequest{}
			for i := people; i > 0; i-- {
				prs = append(prs, facts.PullRequest{RepositoryID: "df164785-6f11-4e78-bcb1-ab75ba9677f0", ID: i, Creator: names(round, i, "activity"), Status: "active", CreatedAt: b.now})
			}
			if _, err := b.db.UpsertPullRequests(ctx, prs); err != nil {
				errs <- err
				return
			}
		}
		errs <- nil
	}()
	go func() {
		for round := range rounds {
			items := []facts.SnapshotItem{}
			for i := 1; i <= people; i++ {
				items = append(items, facts.SnapshotItem{ID: i, Type: "Bug", State: "New", Assignee: names(round, i, "snapshot"), CreatedAt: b.now, ChangedAt: b.now, Revision: 1})
			}
			if _, err := b.db.ApplySnapshot(ctx, "org", "proj", store.SnapshotBatch{Items: items}); err != nil {
				errs <- err
				return
			}
		}
		errs <- nil
	}()
	for range 2 {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
}

func TestRequestCounts(t *testing.T) {
	b := newBoardTest(t)
	ctx := context.Background()
	b.fake.items[1] = boardItem(1, "Bug", nil)
	recorded := `SELECT string_agg(coalesce(requests::text, 'NULL'), ',' ORDER BY finished_at) FROM collection_run_sources WHERE source = 'work_items'`
	metric := func(source string) string {
		t.Helper()
		snap, err := b.db.Metrics(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range snap.Sources {
			if s.Source == source {
				total, last := "unknown", "unknown"
				if s.Requests != nil {
					total = fmt.Sprint(*s.Requests)
				}
				if s.LastRun != nil && s.LastRun.Requests != nil {
					last = fmt.Sprint(*s.LastRun.Requests)
				}
				return "total " + total + ", last run " + last
			}
		}
		return "no such source"
	}

	// Runs recorded before requests were counted. Neither may turn into a zero, and a group of
	// nothing but such runs must not break the export.
	if _, err := b.db.Pool.Exec(ctx, `INSERT INTO sync_checkpoints (source, scope) VALUES ('work_items', 'proj'), ('tasks', 'proj');
		INSERT INTO collection_runs (run_id, mode, started_at, outcome) VALUES ('00000000-0000-4000-8000-000000000001', 'scheduled', now() - interval '1 day', 'success');
		INSERT INTO collection_run_sources (run_id, source, scope, started_at, finished_at, outcome)
		SELECT '00000000-0000-4000-8000-000000000001', s, 'proj', now() - interval '1 day', now() - interval '1 day', 'success' FROM unnest(ARRAY['work_items', 'tasks']) s`); err != nil {
		t.Fatal(err)
	}
	b.want("old run", b.text(recorded), "NULL")
	b.want("metric for old runs only", metric("work_items"), "total unknown, last run unknown")

	b.fake.onBatch = func() { b.c.Counters.Requests.Add(5) }
	b.run(snapshotOnly)
	b.fake.changed = []int{1}
	b.fake.onBatch = func() { b.c.Counters.Requests.Add(3) }
	b.run(snapshotOnly)
	b.fake.changed = nil // no batch is read, so this run counts a real zero
	b.run(snapshotOnly)
	b.want("recorded", b.text(recorded), "NULL,5,3,0")
	b.want("metric", metric("work_items"), "total 8, last run 0")
	b.want("metric for an uncounted source", metric("tasks"), "total unknown, last run unknown")
}

func TestSnapshotRequestAndWindow(t *testing.T) {
	cfg := Config{Overlap: 2 * time.Hour, ReconcileEvery: 24 * time.Hour}
	now := time.Date(2026, 10, 15, 13, 5, 0, 0, time.UTC)
	epoch := time.Unix(0, 0)
	watermark, recent, old := now.Add(-5*time.Minute), now.Add(-time.Hour), now.Add(-25*time.Hour)
	for name, tc := range map[string]struct {
		mode string
		cp   store.Checkpoint
		from time.Time
		full bool
	}{
		"first run":      {ModeScheduled, store.Checkpoint{}, epoch, true},
		"incremental":    {ModeScheduled, store.Checkpoint{Watermark: &watermark, LastReconcileAt: &recent}, watermark.Add(-2 * time.Hour), false},
		"full read due":  {ModeScheduled, store.Checkpoint{Watermark: &watermark, LastReconcileAt: &old}, epoch, true},
		"reconcile mode": {ModeReconcile, store.Checkpoint{Watermark: &watermark, LastReconcileAt: &recent}, epoch, true},
		"backfill":       {ModeBackfill, store.Checkpoint{Watermark: &watermark, LastReconcileAt: &recent}, epoch, true},
	} {
		w, err := PlanSnapshotWindow(cfg, Request{Mode: tc.mode}, tc.cp, now)
		if err != nil || !w.From.Equal(tc.from) || !w.To.Equal(now) || w.Reconciled != tc.full || !w.Advance {
			t.Errorf("%s: %+v %v", name, w, err)
		}
	}
	for _, mode := range []string{ModeScheduled, ModeReconcile, ModeBackfill, ModeWindow} {
		if r := (Request{Mode: mode}); r.wants(SourceWorkItems) || !r.wants(SourceTasks) || r.Job() != JobActivity {
			t.Errorf("%s without named sources must collect activity only", mode)
		}
	}
	c := &Collector{Log: slog.New(slog.NewJSONHandler(io.Discard, nil))}
	if err := c.Run(context.Background(), Request{Mode: ModeWindow, Sources: snapshotOnly.Sources}); Classify(err) != "config" {
		t.Errorf("window mode accepted: %v", err)
	}
}
