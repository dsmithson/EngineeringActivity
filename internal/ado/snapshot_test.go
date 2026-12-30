package ado

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/dsmithson/EngineeringActivity/internal/facts"
)

// fakeService serves the SDK's resource discovery and passes other requests to handle.
func fakeService(t *testing.T, handle func(r *http.Request) any) *Client {
	t.Helper()
	location := func(id, area, resource, route string) map[string]any {
		return map[string]any{"id": id, "area": area, "resourceName": resource, "routeTemplate": route, "resourceVersion": 3, "minVersion": "1.0", "maxVersion": "7.2", "releasedVersion": "7.1"}
	}
	locations := []any{
		location("b5b5b6d0-0308-40a1-b3f4-b9bb3c66878f", "wit", "workItemLinks", "{project}/_apis/{area}/reporting/{resource}"),
		location("908509b6-4248-4475-a1cd-829139ba419f", "wit", "workitemsbatch", "{project}/_apis/{area}/{resource}"),
		location("a70579d1-f53a-48ee-a5be-7be8659023b9", "wit", "classificationNodes", "{project}/_apis/{area}/{resource}/{structureGroup}/{*path}"),
		location("7c9d7a76-4a09-43e8-b5df-bd792f4ac6aa", "wit", "states", "{project}/_apis/{area}/workitemtypes/{type}/{resource}"),
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodOptions {
			json.NewEncoder(w).Encode(map[string]any{"count": len(locations), "value": locations})
			return
		}
		json.NewEncoder(w).Encode(handle(r))
	}))
	t.Cleanup(srv.Close)
	return New(srv.URL, "org", "proj", srv.Client())
}

func link(source, target int, active bool) any {
	return map[string]any{"rel": "System.LinkTypes.Hierarchy-Forward", "attributes": map[string]any{"sourceId": source, "targetId": target, "isActive": active}}
}

func TestChangedHierarchyLinkIDs(t *testing.T) {
	queries := []map[string][]string{}
	c := fakeService(t, func(r *http.Request) any {
		q := r.URL.Query()
		queries = append(queries, q)
		if q.Get("continuationToken") == "" {
			return map[string]any{"values": []any{link(10, 50, true), link(11, 50, false)}, "isLastBatch": false, "continuationToken": "next"}
		}
		return map[string]any{"values": []any{link(70, 10, true)}, "isLastBatch": true, "continuationToken": "later"}
	})
	since := time.Date(2026, 5, 1, 2, 3, 4, 0, time.UTC)
	ids, err := c.ChangedHierarchyLinkIDs(context.Background(), since)
	if err != nil || !reflect.DeepEqual(ids, []int{10, 11, 50, 70}) {
		t.Fatalf("%v %v", ids, err)
	}
	if len(queries) != 2 || queries[0]["linkTypes"][0] != "System.LinkTypes.Hierarchy" || queries[0]["startDateTime"][0] != "2026-05-01T02:03:04Z" ||
		queries[1]["continuationToken"][0] != "next" || queries[1]["startDateTime"] != nil {
		t.Fatalf("queries %v", queries)
	}
}

func TestChangedHierarchyLinkIDsRejectsPartialFeeds(t *testing.T) {
	for name, page := range map[string]map[string]any{
		"unknown row shape": {"values": []any{map[string]any{"sourceId": 1, "targetId": 2}}, "isLastBatch": true},
		"no token":          {"values": []any{}, "isLastBatch": false},
		"repeated token":    {"values": []any{}, "isLastBatch": false, "continuationToken": "same"},
	} {
		c := fakeService(t, func(*http.Request) any { return page })
		if ids, err := c.ChangedHierarchyLinkIDs(context.Background(), time.Now()); err == nil {
			t.Errorf("%s: accepted with %v", name, ids)
		}
	}
}

func TestWorkItemsBatch(t *testing.T) {
	var body map[string]any
	var path string
	c := fakeService(t, func(r *http.Request) any {
		path = r.URL.Path
		json.NewDecoder(r.Body).Decode(&body)
		return map[string]any{"count": 2, "value": []any{map[string]any{"id": 5, "rev": 3, "fields": map[string]any{"System.Parent": 10}}, nil}}
	})
	items, err := c.WorkItemsBatch(context.Background(), []int{5, 6}, facts.SnapshotFields)
	if err != nil || len(items) != 1 || items[5].Rev != 3 || items[5].Fields["System.Parent"] != float64(10) {
		t.Fatalf("%v %v", items, err)
	}
	if body["errorPolicy"] != "omit" || strings.Contains(path, "proj") || strings.Contains(fmt.Sprint(body["fields"]), "Description") {
		t.Fatalf("path %s body %v", path, body)
	}
	if _, err := c.WorkItemsBatch(context.Background(), make([]int, WorkItemBatchSize+1), nil); err == nil {
		t.Fatal("oversized batch accepted")
	}
}

func TestIterationsAndStates(t *testing.T) {
	c := fakeService(t, func(r *http.Request) any {
		if strings.HasSuffix(r.URL.Path, "/states") {
			return map[string]any{"count": 1, "value": []any{map[string]any{"name": "New", "color": "b2b2b2", "category": "Proposed"}}}
		}
		sprint := map[string]any{"name": "Sprint 1", "path": `\proj\Iteration\R1\Sprint 1`, "attributes": map[string]any{"startDate": "2026-03-01T00:00:00Z", "finishDate": "2026-03-14T00:00:00Z"}}
		return map[string]any{"count": 2, "value": []any{
			map[string]any{"name": "proj", "structureType": "area"},
			map[string]any{"name": "proj", "structureType": "iteration", "children": []any{map[string]any{"name": "R1", "children": []any{sprint}}}},
		}}
	})
	list, err := c.Iterations(context.Background())
	if err != nil || len(list) != 3 || list[0].Path != "proj" || list[0].Depth != 0 || list[2].Path != `proj\R1\Sprint 1` || list[2].Depth != 2 ||
		list[1].Start != nil || list[2].Finish.Format(time.DateOnly) != "2026-03-14" {
		t.Fatalf("%+v %v", list, err)
	}
	states, err := c.WorkItemTypeStates(context.Background(), "Bug")
	if err != nil || !reflect.DeepEqual(states, []facts.WorkItemState{{Name: "New", Category: "Proposed", Color: "b2b2b2"}}) {
		t.Fatalf("%+v %v", states, err)
	}
}
