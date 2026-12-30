package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// EmptyWorkItems is the payload for a database with no snapshot (and for demo mode).
func EmptyWorkItems(today time.Time) WorkItemsData {
	return buildWorkItems(workItemInput{limit: DefaultWorkItemLimit, today: WorkItemsOptions{Today: today}.today(), people: map[string]WorkItemPerson{}})
}

// DefaultWorkItemLimit is the safety valve on the size of the work item graph. Reaching it
// sets Truncated; the newest items by changed date are kept.
const DefaultWorkItemLimit = 50000

// WorkItemsOptions selects what the work item graph contains. Only Removed and gone items
// can be left out (and the Limit cap, which is reported); nothing else is ever filtered.
type WorkItemsOptions struct {
	IncludeRemoved bool // state category Removed
	IncludeGone    bool // deleted or no longer listed in the project
	Limit          int  // 0 = DefaultWorkItemLimit
	Today          time.Time
	// Organization and Project pick one scope. When empty, the scope with the most items wins,
	// which is the only one in a normal installation.
	Organization, Project string
}

func (o WorkItemsOptions) limit() int {
	if o.Limit > 0 {
		return o.Limit
	}
	return DefaultWorkItemLimit
}

func (o WorkItemsOptions) today() string {
	t := o.Today
	if t.IsZero() {
		t = time.Now()
	}
	return t.UTC().Format("2006-01-02")
}

// WorkItemsData is the payload of GET /api/v1/work-items, apart from the fields the web layer
// adds (dataset, itemUrlBase). Field names are the API contract.
type WorkItemsData struct {
	Project    string              `json:"project"`
	AsOf       *time.Time          `json:"asOf"`
	AsOfSource string              `json:"asOfSource"` // "collector" (last successful run) or "snapshot" (newest row update)
	Truncated  bool                `json:"truncated"`
	Omitted    OmittedWorkItems    `json:"omitted"`
	Types      []WorkItemType      `json:"types"`
	Levels     map[string][]string `json:"levels"`
	People     []WorkItemPerson    `json:"people"`
	Iterations WorkItemIterations  `json:"iterations"`
	AreaPaths  []string            `json:"areaPaths"`
	TagKeys    []TagKeySummary     `json:"tagKeys"`
	PlainTags  []PlainTagSummary   `json:"plainTags"`
	Items      []WorkItem          `json:"items"`
}

// OmittedWorkItems counts the items left out by the removed/gone options (not by the cap).
type OmittedWorkItems struct {
	Removed int `json:"removed"`
	Gone    int `json:"gone"`
}

type WorkItemType struct {
	Name   string          `json:"name"`
	Level  string          `json:"level"` // feature, story, task, epic or other
	States []WorkItemState `json:"states"`
}

type WorkItemState struct {
	Name     string `json:"name"`
	Category string `json:"category"` // Proposed, InProgress, Resolved, Completed, Removed or Unknown
	Color    string `json:"color,omitempty"`
}

type WorkItemPerson struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	IsService bool   `json:"isService"`
}

type WorkItemIterations struct {
	Current *string         `json:"current"`
	Nodes   []IterationNode `json:"nodes"`
}

type IterationNode struct {
	Path   string  `json:"path"`
	Name   string  `json:"name"`
	Depth  int     `json:"depth"`
	Start  *string `json:"start"`
	Finish *string `json:"finish"`
}

type TagKeySummary struct {
	Key    string            `json:"key"`
	Uses   int               `json:"uses"` // distinct items with the key
	Values []TagValueSummary `json:"values"`
}

type TagValueSummary struct {
	Value string `json:"value"`
	Count int    `json:"count"` // distinct items with the value
}

type PlainTagSummary struct {
	Tag   string `json:"tag"`
	Count int    `json:"count"`
}

// WorkItem is one row. t, a, it and ap index into types, people, iterations.nodes and
// areaPaths (-1 = none); p is the parent id (null = no parent) and pin says the parent is
// live in this payload.
type WorkItem struct {
	ID        int          `json:"id"`
	Type      int          `json:"t"`
	Title     string       `json:"title"`
	State     string       `json:"st"`
	Assignee  int          `json:"a"`
	Parent    *int         `json:"p"`
	ParentIn  bool         `json:"pin"`
	Iteration int          `json:"it"`
	AreaPath  int          `json:"ap"`
	Priority  *int16       `json:"pri"`
	Changed   time.Time    `json:"ch"`
	Tags      [][2]*string `json:"tags"` // [key, value] or [null, plain tag]
	Gone      string       `json:"gone,omitempty"`
}

type rawWorkItem struct {
	id        int
	typ       string
	title     string
	state     string
	person    string
	parent    *int
	iteration *string
	area      *string
	priority  *int16
	changed   time.Time
	gone      string
}

type rawTag struct {
	id    int
	key   *string
	value *string
	tag   string
}

type rawStateRow struct {
	typ, state, category, color string
}

type workItemInput struct {
	rows    []rawWorkItem // newest first, possibly one more than the cap
	tags    []rawTag
	states  []rawStateRow
	nodes   []IterationNode
	people  map[string]WorkItemPerson
	omitted OmittedWorkItems
	asOf    *time.Time
	asOfSrc string
	limit   int
	today   string
	project string
}

var typeOrder = []string{"Epic", "Feature", "User Story", "Bug", "Task"}

var defaultLevels = map[string]string{"Epic": "epic", "Feature": "feature", "User Story": "story", "Bug": "story", "Task": "task"}

func levelOfType(name string) string {
	if l, ok := defaultLevels[name]; ok {
		return l
	}
	return "other"
}

// CurrentIteration picks the deepest node with both dates that contains today (a leaf sprint
// beats its release node); otherwise the dated node that started most recently on or before
// today; otherwise nil. Dates compare as ISO strings. Ties go to the later start, then the
// path, so the result never depends on row order.
func CurrentIteration(nodes []IterationNode, today string) *string {
	var best *IterationNode
	better := func(a, b *IterationNode, byDepth bool) bool { // is a better than b
		if byDepth && a.Depth != b.Depth {
			return a.Depth > b.Depth
		}
		if *a.Start != *b.Start {
			return *a.Start > *b.Start
		}
		if !byDepth && a.Depth != b.Depth {
			return a.Depth > b.Depth
		}
		return a.Path < b.Path
	}
	for i := range nodes {
		n := &nodes[i]
		if n.Start != nil && n.Finish != nil && *n.Start <= today && today <= *n.Finish && (best == nil || better(n, best, true)) {
			best = n
		}
	}
	if best == nil {
		for i := range nodes {
			n := &nodes[i]
			if n.Start != nil && *n.Start <= today && (best == nil || better(n, best, false)) {
				best = n
			}
		}
	}
	if best == nil {
		return nil
	}
	p := best.Path
	return &p
}

// buildWorkItems turns rows into the response. It is pure so the rules (indexes, distinct
// counts, parent flags, cap) can be tested without a database.
func buildWorkItems(in workItemInput) WorkItemsData {
	out := WorkItemsData{Levels: map[string][]string{"feature": {"Feature"}, "story": {"User Story", "Bug"}, "task": {"Task"}},
		People: []WorkItemPerson{}, AreaPaths: []string{}, TagKeys: []TagKeySummary{}, PlainTags: []PlainTagSummary{}, Items: []WorkItem{},
		Project: in.project, Omitted: in.omitted, AsOf: in.asOf, AsOfSource: in.asOfSrc}
	rows := in.rows
	if len(rows) > in.limit {
		rows = rows[:in.limit] // newest first, so the oldest go
		out.Truncated = true
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].id < rows[j].id })

	// Types and states: the collected vocabulary first, then anything the items use that the
	// vocabulary does not know (category Unknown), so no item refers to a missing state.
	statesOf := map[string][]WorkItemState{}
	seenState := map[[2]string]bool{}
	typeSet := map[string]bool{}
	for _, s := range in.states {
		statesOf[s.typ] = append(statesOf[s.typ], WorkItemState{Name: s.state, Category: s.category, Color: s.color})
		seenState[[2]string{s.typ, s.state}] = true
		typeSet[s.typ] = true
	}
	for _, r := range rows {
		typeSet[r.typ] = true
		if !seenState[[2]string{r.typ, r.state}] {
			seenState[[2]string{r.typ, r.state}] = true
			statesOf[r.typ] = append(statesOf[r.typ], WorkItemState{Name: r.state, Category: "Unknown"})
		}
	}
	var names []string
	for t := range typeSet {
		names = append(names, t)
	}
	rank := func(t string) int {
		for i, n := range typeOrder {
			if n == t {
				return i
			}
		}
		return len(typeOrder)
	}
	sort.Slice(names, func(i, j int) bool {
		if ri, rj := rank(names[i]), rank(names[j]); ri != rj {
			return ri < rj
		}
		return names[i] < names[j]
	})
	typeIdx := map[string]int{}
	for i, n := range names {
		typeIdx[n] = i
		st := statesOf[n]
		if st == nil {
			st = []WorkItemState{}
		}
		out.Types = append(out.Types, WorkItemType{Name: n, Level: levelOfType(n), States: st})
	}
	if out.Types == nil {
		out.Types = []WorkItemType{}
	}

	// People (merged identities resolved by the query), sorted by name.
	used := map[string]bool{}
	for _, r := range rows {
		if r.person != "unassigned" {
			used[r.person] = true
		}
	}
	for id := range used {
		p, ok := in.people[id]
		if !ok {
			p = WorkItemPerson{ID: id, Name: id}
		}
		out.People = append(out.People, p)
	}
	sort.Slice(out.People, func(i, j int) bool {
		if out.People[i].Name != out.People[j].Name {
			return out.People[i].Name < out.People[j].Name
		}
		return out.People[i].ID < out.People[j].ID
	})
	personIdx := map[string]int{}
	for i, p := range out.People {
		personIdx[p.ID] = i
	}

	// Iterations: the tree, plus a node for any path an item uses that the tree lacks.
	nodes := append([]IterationNode{}, in.nodes...)
	iterIdx := map[string]int{}
	for i, n := range nodes {
		iterIdx[n.Path] = i
	}
	areaSet := map[string]bool{}
	for _, r := range rows {
		if r.iteration != nil {
			if _, ok := iterIdx[*r.iteration]; !ok {
				segs := strings.Split(*r.iteration, `\`)
				iterIdx[*r.iteration] = len(nodes)
				nodes = append(nodes, IterationNode{Path: *r.iteration, Name: segs[len(segs)-1], Depth: len(segs) - 1})
			}
		}
		if r.area != nil {
			areaSet[*r.area] = true
		}
	}
	out.Iterations = WorkItemIterations{Current: CurrentIteration(nodes, in.today), Nodes: nodes}
	for a := range areaSet {
		out.AreaPaths = append(out.AreaPaths, a)
	}
	sort.Strings(out.AreaPaths)
	areaIdx := map[string]int{}
	for i, a := range out.AreaPaths {
		areaIdx[a] = i
	}

	// Items, with distinct (key, value) pairs per item: "release:3.2.0" and "release: 3.2.0"
	// parse to the same pair and count once.
	tagsOf := map[int][][2]*string{}
	seenTag := map[string]bool{}
	for _, t := range in.tags {
		k := fmt.Sprintf("%d\x00%s\x00%s", t.id, deref(t.key), deref2(t.key, t.value, t.tag))
		if seenTag[k] {
			continue
		}
		seenTag[k] = true
		if t.key != nil {
			tagsOf[t.id] = append(tagsOf[t.id], [2]*string{t.key, t.value})
		} else {
			tag := t.tag
			tagsOf[t.id] = append(tagsOf[t.id], [2]*string{nil, &tag})
		}
	}
	live := map[int]bool{}
	for _, r := range rows {
		if r.gone == "" {
			live[r.id] = true
		}
	}
	keyItems := map[string]map[int]bool{}
	valItems := map[string]map[string]map[int]bool{}
	plainItems := map[string]map[int]bool{}
	out.Items = make([]WorkItem, 0, len(rows))
	for _, r := range rows {
		it := WorkItem{ID: r.id, Type: typeIdx[r.typ], Title: r.title, State: r.state, Assignee: -1, Parent: r.parent,
			Iteration: -1, AreaPath: -1, Priority: r.priority, Changed: r.changed.UTC().Truncate(time.Second), Gone: r.gone}
		if i, ok := personIdx[r.person]; ok {
			it.Assignee = i
		}
		if r.parent != nil {
			it.ParentIn = live[*r.parent]
		}
		if r.iteration != nil {
			it.Iteration = iterIdx[*r.iteration]
		}
		if r.area != nil {
			it.AreaPath = areaIdx[*r.area]
		}
		it.Tags = tagsOf[r.id]
		if it.Tags == nil {
			it.Tags = [][2]*string{}
		}
		for _, t := range it.Tags {
			if t[0] == nil {
				add(plainItems, *t[1], r.id)
				continue
			}
			k, v := *t[0], *t[1]
			if keyItems[k] == nil {
				keyItems[k] = map[int]bool{}
				valItems[k] = map[string]map[int]bool{}
			}
			keyItems[k][r.id] = true
			add(valItems[k], v, r.id)
		}
		out.Items = append(out.Items, it)
	}
	for k, items := range keyItems {
		ks := TagKeySummary{Key: k, Uses: len(items), Values: []TagValueSummary{}}
		for v, ids := range valItems[k] {
			ks.Values = append(ks.Values, TagValueSummary{Value: v, Count: len(ids)})
		}
		sort.Slice(ks.Values, func(i, j int) bool {
			if ks.Values[i].Count != ks.Values[j].Count {
				return ks.Values[i].Count > ks.Values[j].Count
			}
			return ks.Values[i].Value < ks.Values[j].Value
		})
		out.TagKeys = append(out.TagKeys, ks)
	}
	sort.Slice(out.TagKeys, func(i, j int) bool {
		if out.TagKeys[i].Uses != out.TagKeys[j].Uses {
			return out.TagKeys[i].Uses > out.TagKeys[j].Uses
		}
		return out.TagKeys[i].Key < out.TagKeys[j].Key
	})
	for t, ids := range plainItems {
		out.PlainTags = append(out.PlainTags, PlainTagSummary{Tag: t, Count: len(ids)})
	}
	sort.Slice(out.PlainTags, func(i, j int) bool {
		if out.PlainTags[i].Count != out.PlainTags[j].Count {
			return out.PlainTags[i].Count > out.PlainTags[j].Count
		}
		return out.PlainTags[i].Tag < out.PlainTags[j].Tag
	})
	return out
}

func add[K comparable](m map[K]map[int]bool, k K, id int) {
	if m[k] == nil {
		m[k] = map[int]bool{}
	}
	m[k][id] = true
}

func deref(s *string) string {
	if s == nil {
		return "\x01"
	}
	return *s
}

// deref2 is the identity of a tag for de-duplication: its parsed value, or its text if plain.
func deref2(key, value *string, tag string) string {
	if key == nil {
		return tag
	}
	return *value
}

// workItemScope finds the organization and project the snapshot describes.
func workItemScope(ctx context.Context, tx pgx.Tx, o WorkItemsOptions) (org, project string, found bool, err error) {
	err = tx.QueryRow(ctx, `SELECT organization, project FROM work_item_snapshot
		WHERE ($1 = '' OR organization = $1) AND ($2 = '' OR project = $2)
		GROUP BY organization, project ORDER BY count(*) DESC, organization, project LIMIT 1`, o.Organization, o.Project).Scan(&org, &project)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", false, nil
	}
	return org, project, err == nil, err
}

func (s *Store) readTx(ctx context.Context, fn func(pgx.Tx) error) error {
	tx, err := s.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func snapshotVersion(ctx context.Context, tx pgx.Tx) (string, error) {
	var v string
	err := tx.QueryRow(ctx, `SELECT value FROM app_metadata WHERE key = 'work_item_snapshot_version'`).Scan(&v)
	if errors.Is(err, pgx.ErrNoRows) {
		return "0", nil
	}
	return v, err
}

func shortHash(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		h.Write([]byte(p))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))[:20]
}

const stateJoin = `LEFT JOIN work_item_type_states st ON st.organization = s.organization AND st.project = s.project
		AND st.work_item_type = s.work_item_type AND st.state = s.state`

// WorkItemsTag returns the validator for the payload WorkItems would build now. It covers
// the collector's snapshot version and a fingerprint of every field the payload shows
// (parent, tags, state, assignee, iteration, vocabularies), so a change that leaves the
// revision, changed date and row count alone, such as a new parent, still changes it. Only
// the time of the last successful run (asOf) is left out, so an idle collector does not
// invalidate caches; the status endpoint carries that.
func (s *Store) WorkItemsTag(ctx context.Context, o WorkItemsOptions) (string, error) {
	var tag string
	err := s.readTx(ctx, func(tx pgx.Tx) error {
		version, err := snapshotVersion(ctx, tx)
		if err != nil {
			return err
		}
		org, project, found, err := workItemScope(ctx, tx, o)
		if err != nil {
			return err
		}
		if !found {
			tag = fmt.Sprintf("%s-0-0-%s", version, shortHash("empty", o.today()))
			return nil
		}
		var removed, gone int
		var items, tags, vocab string
		err = tx.QueryRow(ctx, `SELECT
			count(*) FILTER (WHERE s.gone_at IS NOT NULL AND NOT $3),
			count(*) FILTER (WHERE NOT (s.gone_at IS NOT NULL AND NOT $3) AND coalesce(st.category, '') = 'Removed' AND NOT $4),
			coalesce(sum(hashtextextended(concat_ws(E'\x1f', s.work_item_id, s.work_item_type, s.title, s.state, coalesce(im.canonical_identity_id, s.assignee_identity_id),
				i.display_name, i.is_service, s.parent_id, s.iteration_path, s.area_path, s.priority, s.changed_at, s.gone_reason, coalesce(st.category, '')), 0)), 0)::text,
			(SELECT coalesce(sum(hashtextextended(concat_ws(E'\x1f', t.work_item_id, t.tag, t.tag_key, t.tag_value), 0)), 0)::text
				FROM work_item_tags t WHERE t.organization = $1 AND t.project = $2),
			(SELECT coalesce(sum(hashtextextended(concat_ws(E'\x1f', v.work_item_type, v.state, v.category, v.color, v.sort_order), 0)), 0)::text
				FROM work_item_type_states v WHERE v.organization = $1 AND v.project = $2)
			|| '/' || (SELECT coalesce(sum(hashtextextended(concat_ws(E'\x1f', n.path, n.depth, n.start_date, n.finish_date), 0)), 0)::text
				FROM iterations n WHERE n.organization = $1 AND n.project = $2)
			FROM work_item_snapshot s `+stateJoin+`
			LEFT JOIN identity_merges im ON im.identity_id = s.assignee_identity_id
			JOIN identities i ON i.identity_id = coalesce(im.canonical_identity_id, s.assignee_identity_id)
			WHERE s.organization = $1 AND s.project = $2`, org, project, o.IncludeGone, o.IncludeRemoved).Scan(&gone, &removed, &items, &tags, &vocab)
		if err != nil {
			return err
		}
		flags := fmt.Sprintf("r%t g%t l%d", o.IncludeRemoved, o.IncludeGone, o.limit())
		tag = fmt.Sprintf("%s-%d-%d-%s", version, removed, gone, shortHash(flags, o.today(), items, tags, vocab))
		return nil
	})
	return tag, err
}

// WorkItems reads the whole graph (minus what the options leave out) in one consistent snapshot.
func (s *Store) WorkItems(ctx context.Context, o WorkItemsOptions) (WorkItemsData, error) {
	var out WorkItemsData
	err := s.readTx(ctx, func(tx pgx.Tx) error {
		org, project, found, err := workItemScope(ctx, tx, o)
		if err != nil {
			return err
		}
		in := workItemInput{limit: o.limit(), today: o.today(), people: map[string]WorkItemPerson{}, project: project}
		if found {
			if err := loadWorkItems(ctx, tx, org, project, o, &in); err != nil {
				return err
			}
		}
		out = buildWorkItems(in)
		return nil
	})
	return out, err
}

func loadWorkItems(ctx context.Context, tx pgx.Tx, org, project string, o WorkItemsOptions, in *workItemInput) error {
	rows, err := tx.Query(ctx, `SELECT s.work_item_id, s.work_item_type, s.title, s.state, coalesce(im.canonical_identity_id, s.assignee_identity_id),
			s.parent_id, s.iteration_path, s.area_path, s.priority, s.changed_at, coalesce(s.gone_reason, '')
		FROM work_item_snapshot s `+stateJoin+`
		LEFT JOIN identity_merges im ON im.identity_id = s.assignee_identity_id
		WHERE s.organization = $1 AND s.project = $2 AND ($3 OR s.gone_at IS NULL) AND ($4 OR coalesce(st.category, '') <> 'Removed')
		ORDER BY s.changed_at DESC, s.work_item_id DESC LIMIT $5`, org, project, o.IncludeGone, o.IncludeRemoved, o.limit()+1)
	if err != nil {
		return err
	}
	for rows.Next() {
		var r rawWorkItem
		if err := rows.Scan(&r.id, &r.typ, &r.title, &r.state, &r.person, &r.parent, &r.iteration, &r.area, &r.priority, &r.changed, &r.gone); err != nil {
			rows.Close()
			return err
		}
		in.rows = append(in.rows, r)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := tx.QueryRow(ctx, `SELECT
			count(*) FILTER (WHERE s.gone_at IS NOT NULL AND NOT $3),
			count(*) FILTER (WHERE NOT (s.gone_at IS NOT NULL AND NOT $3) AND coalesce(st.category, '') = 'Removed' AND NOT $4)
		FROM work_item_snapshot s `+stateJoin+` WHERE s.organization = $1 AND s.project = $2`,
		org, project, o.IncludeGone, o.IncludeRemoved).Scan(&in.omitted.Gone, &in.omitted.Removed); err != nil {
		return err
	}
	trows, err := tx.Query(ctx, `SELECT work_item_id, tag_key, tag_value, tag FROM work_item_tags
		WHERE organization = $1 AND project = $2 ORDER BY work_item_id, tag`, org, project)
	if err != nil {
		return err
	}
	wanted := make(map[int]bool, len(in.rows))
	for _, r := range in.rows {
		wanted[r.id] = true
	}
	for trows.Next() {
		var t rawTag
		if err := trows.Scan(&t.id, &t.key, &t.value, &t.tag); err != nil {
			trows.Close()
			return err
		}
		if wanted[t.id] {
			in.tags = append(in.tags, t)
		}
	}
	if err := trows.Err(); err != nil {
		return err
	}
	srows, err := tx.Query(ctx, `SELECT work_item_type, state, category, coalesce(color, '') FROM work_item_type_states
		WHERE organization = $1 AND project = $2 ORDER BY work_item_type, sort_order, state`, org, project)
	if err != nil {
		return err
	}
	for srows.Next() {
		var v rawStateRow
		if err := srows.Scan(&v.typ, &v.state, &v.category, &v.color); err != nil {
			srows.Close()
			return err
		}
		in.states = append(in.states, v)
	}
	if err := srows.Err(); err != nil {
		return err
	}
	nrows, err := tx.Query(ctx, `SELECT path, name, depth, start_date::text, finish_date::text FROM iterations
		WHERE organization = $1 AND project = $2 ORDER BY path`, org, project)
	if err != nil {
		return err
	}
	for nrows.Next() {
		var n IterationNode
		if err := nrows.Scan(&n.Path, &n.Name, &n.Depth, &n.Start, &n.Finish); err != nil {
			nrows.Close()
			return err
		}
		in.nodes = append(in.nodes, n)
	}
	if err := nrows.Err(); err != nil {
		return err
	}
	ids := map[string]bool{}
	for _, r := range in.rows {
		ids[r.person] = true
	}
	list := make([]string, 0, len(ids))
	for id := range ids {
		list = append(list, id)
	}
	prows, err := tx.Query(ctx, `SELECT identity_id, display_name, is_service FROM identities WHERE identity_id = ANY($1)`, list)
	if err != nil {
		return err
	}
	for prows.Next() {
		var p WorkItemPerson
		if err := prows.Scan(&p.ID, &p.Name, &p.IsService); err != nil {
			prows.Close()
			return err
		}
		in.people[p.ID] = p
	}
	if err := prows.Err(); err != nil {
		return err
	}
	in.asOf, in.asOfSrc, err = snapshotAsOf(ctx, tx, org, project)
	return err
}

// snapshotAsOf is when the data was last confirmed: the work_items checkpoint's last success,
// or, where there is none (fixture data, a run that never finished), the newest row update.
func snapshotAsOf(ctx context.Context, tx pgx.Tx, org, project string) (*time.Time, string, error) {
	var t *time.Time
	err := tx.QueryRow(ctx, `SELECT max(last_success_at) FROM sync_checkpoints WHERE source = 'work_items'`).Scan(&t)
	if err != nil {
		return nil, "", err
	}
	if t != nil {
		u := t.UTC().Truncate(time.Second)
		return &u, "collector", nil
	}
	err = tx.QueryRow(ctx, `SELECT max(updated_at) FROM work_item_snapshot WHERE organization = $1 AND project = $2`, org, project).Scan(&t)
	if err != nil || t == nil {
		return nil, "", err
	}
	u := t.UTC().Truncate(time.Second)
	return &u, "snapshot", nil
}

// Finding is one data-quality finding. Detail is rule-specific JSON, passed through as stored.
type Finding struct {
	Rule       string          `json:"rule"`
	ID         int             `json:"id"`
	Detail     json.RawMessage `json:"detail"`
	FirstSeen  time.Time       `json:"firstSeen"`
	ResolvedAt *time.Time      `json:"resolvedAt,omitempty"`
}

// QualityData is the payload of GET /api/v1/work-items/quality apart from rule metadata.
type QualityData struct {
	AsOf       *time.Time   `json:"asOf"`
	AsOfSource string       `json:"asOfSource"`
	Findings   []Finding    `json:"findings"`
	Resolved   []Finding    `json:"recentlyResolved"`
	Stats      QualityStats `json:"stats"`
}

type QualityStats struct {
	Items             int `json:"items"`   // live items, Removed included
	Removed           int `json:"removed"` // live items in state category Removed
	Gone              int `json:"gone"`
	BugsWithoutParent int `json:"bugsWithoutParent"` // live, not Removed
}

// ResolvedFindingDays is how long resolved findings stay in the response.
const ResolvedFindingDays = 90

// QualityTag is the validator for Quality: the snapshot version and a fingerprint of the findings and counts.
func (s *Store) QualityTag(ctx context.Context) (string, error) {
	var tag string
	err := s.readTx(ctx, func(tx pgx.Tx) error {
		version, err := snapshotVersion(ctx, tx)
		if err != nil {
			return err
		}
		org, project, found, err := workItemScope(ctx, tx, WorkItemsOptions{})
		if err != nil || !found {
			tag = version + "-empty"
			return err
		}
		var open, resolved int
		var fp, stats string
		err = tx.QueryRow(ctx, `SELECT count(*) FILTER (WHERE resolved_at IS NULL), count(*) FILTER (WHERE resolved_at IS NOT NULL),
				coalesce(sum(hashtextextended(concat_ws(E'\x1f', rule_id, work_item_id, detail::text, first_seen_at, resolved_at), 0)), 0)::text
			FROM work_item_findings WHERE organization = $1 AND project = $2
				AND (resolved_at IS NULL OR resolved_at > now() - make_interval(days => $3))`, org, project, ResolvedFindingDays).Scan(&open, &resolved, &fp)
		if err != nil {
			return err
		}
		qs, err := qualityStats(ctx, tx, org, project)
		if err != nil {
			return err
		}
		stats = fmt.Sprintf("%+v", qs)
		tag = fmt.Sprintf("%s-%d-%d-%s", version, open, resolved, shortHash(fp, stats))
		return nil
	})
	return tag, err
}

func qualityStats(ctx context.Context, tx pgx.Tx, org, project string) (QualityStats, error) {
	var q QualityStats
	err := tx.QueryRow(ctx, `SELECT count(*) FILTER (WHERE s.gone_at IS NULL),
			count(*) FILTER (WHERE s.gone_at IS NULL AND coalesce(st.category, '') = 'Removed'),
			count(*) FILTER (WHERE s.gone_at IS NOT NULL),
			count(*) FILTER (WHERE s.gone_at IS NULL AND s.work_item_type = 'Bug' AND s.parent_id IS NULL AND coalesce(st.category, '') <> 'Removed')
		FROM work_item_snapshot s `+stateJoin+` WHERE s.organization = $1 AND s.project = $2`, org, project).Scan(&q.Items, &q.Removed, &q.Gone, &q.BugsWithoutParent)
	return q, err
}

// Quality reads open findings, recently resolved ones and the headline counts.
func (s *Store) Quality(ctx context.Context) (QualityData, error) {
	out := QualityData{Findings: []Finding{}, Resolved: []Finding{}}
	err := s.readTx(ctx, func(tx pgx.Tx) error {
		org, project, found, err := workItemScope(ctx, tx, WorkItemsOptions{})
		if err != nil || !found {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT rule_id, work_item_id, detail, first_seen_at, resolved_at FROM work_item_findings
			WHERE organization = $1 AND project = $2 AND (resolved_at IS NULL OR resolved_at > now() - make_interval(days => $3))
			ORDER BY rule_id, work_item_id`, org, project, ResolvedFindingDays)
		if err != nil {
			return err
		}
		for rows.Next() {
			var f Finding
			if err := rows.Scan(&f.Rule, &f.ID, &f.Detail, &f.FirstSeen, &f.ResolvedAt); err != nil {
				rows.Close()
				return err
			}
			f.FirstSeen = f.FirstSeen.UTC().Truncate(time.Second)
			if f.ResolvedAt != nil {
				r := f.ResolvedAt.UTC().Truncate(time.Second)
				f.ResolvedAt = &r
				out.Resolved = append(out.Resolved, f)
			} else {
				out.Findings = append(out.Findings, f)
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if out.Stats, err = qualityStats(ctx, tx, org, project); err != nil {
			return err
		}
		out.AsOf, out.AsOfSource, err = snapshotAsOf(ctx, tx, org, project)
		return err
	})
	return out, err
}
