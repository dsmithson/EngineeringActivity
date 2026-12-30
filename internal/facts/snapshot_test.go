package facts

import (
	"reflect"
	"strings"
	"testing"
)

func TestParseTags(t *testing.T) {
	for raw, want := range map[string][]Tag{
		"":              {},
		" ; ;":          {},
		"release:3.3.0": {{"release:3.3.0", "release", "3.3.0"}},
		"url:https://x": {{"url:https://x", "url", "https://x"}},
		"Release : 3.3": {{"Release : 3.3", "release", "3.3"}},
		":oops; 3d:print; hotfix; 3.1.0; empty: ": {{Text: ":oops"}, {Text: "3d:print"}, {Text: "hotfix"}, {Text: "3.1.0"}, {Text: "empty:"}},
		"Hotfix; hotfix; HOTFIX":                  {{Text: "Hotfix"}},
		"team:Example One;team:example  one":      {{"team:Example One", "team", "Example One"}, {"team:example  one", "team", "example  one"}},
		"release:3.2.0; release: 3.2.0":           {{"release:3.2.0", "release", "3.2.0"}, {"release: 3.2.0", "release", "3.2.0"}},
	} {
		if got := ParseTags(raw); !reflect.DeepEqual(got, want) {
			t.Errorf("ParseTags(%q) = %+v, want %+v", raw, got, want)
		}
	}
}

func snapshotFields() map[string]any {
	return map[string]any{
		"System.TeamProject": "proj", "System.WorkItemType": "Bug", "System.Title": "Leaky valve", "System.State": "Active",
		"System.CreatedDate": "2026-01-01T00:00:00Z", "System.ChangedDate": "2026-01-02T03:04:05.67Z",
		"System.Parent": float64(10), "Microsoft.VSTS.Common.Priority": float64(2), "System.Tags": "a; b:c",
		"System.AssignedTo": map[string]any{"id": "ABC", "displayName": "Ann", "uniqueName": "ann@example.test"},
	}
}

func TestNewSnapshotItem(t *testing.T) {
	item, err := NewSnapshotItem(50, 3, snapshotFields())
	if err != nil {
		t.Fatal(err)
	}
	if item.ID != 50 || item.Revision != 3 || *item.ParentID != 10 || *item.Priority != 2 || item.Assignee.ID != "abc" || item.TagsRaw != "a; b:c" {
		t.Fatalf("%+v", item)
	}
	f := snapshotFields()
	delete(f, "System.Parent")
	delete(f, "System.AssignedTo")
	f["Microsoft.VSTS.Common.Priority"] = float64(99999)
	if item, err = NewSnapshotItem(50, 3, f); err != nil || item.ParentID != nil || item.Priority != nil || item.Assignee != Unassigned {
		t.Fatalf("%+v %v", item, err)
	}
	for _, key := range []string{"System.TeamProject", "System.WorkItemType", "System.State", "System.CreatedDate", "System.ChangedDate"} {
		f := snapshotFields()
		delete(f, key)
		if _, err := NewSnapshotItem(50, 3, f); err == nil || strings.Contains(err.Error(), "Leaky") {
			t.Errorf("without %s: %v", key, err)
		}
	}
}
