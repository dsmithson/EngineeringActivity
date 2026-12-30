package quality

import (
	"strings"
	"testing"
)

var wantRuleIDs = []string{
	"hierarchy-skip", "multiple-releases", "no-release-current-iteration", "open-child-closed-parent",
	"parent-out-of-scope", "parent-without-release-mixed", "parent-without-release-single", "release-mismatch",
	"tag-variant", "task-without-parent", "version-tag-not-release",
}

func TestRulesMetadata(t *testing.T) {
	rules, err := Rules()
	if err != nil {
		t.Fatal(err)
	}
	if len(rules) != 11 {
		t.Fatalf("got %d rules, want 11", len(rules))
	}
	got := map[string]Rule{}
	for _, r := range rules {
		got[r.ID] = r
		if strings.ContainsAny(r.Title+r.Description, "\"<>&") {
			t.Errorf("%s: title and description are shown as text; avoid quotes and markup characters", r.ID)
		}
		for _, c := range r.Title + r.Description {
			if c > 126 {
				t.Errorf("%s: use plain ASCII in titles and descriptions", r.ID)
				break
			}
		}
		if !strings.HasSuffix(r.Description, ".") || strings.HasSuffix(r.Title, ".") {
			t.Errorf("%s: description is a sentence ending in a full stop, title is not", r.ID)
		}
		if !strings.Contains(r.SQL, "$1") || !strings.Contains(r.SQL, "$2") {
			t.Errorf("%s: query must use the organization and project parameters", r.ID)
		}
		for _, clock := range []string{"now()", "current_date", "current_timestamp", "localtimestamp"} {
			if strings.Contains(strings.ToLower(r.SQL), clock) {
				t.Errorf("%s: uses %s; take the board's date from $3 instead", r.ID, clock)
			}
		}
	}
	for _, id := range wantRuleIDs {
		if _, ok := got[id]; !ok {
			t.Errorf("missing rule %s", id)
		}
	}
	// Order: errors, then warnings, then info.
	for i := 1; i < len(rules); i++ {
		if severityOrder[rules[i-1].Severity] > severityOrder[rules[i].Severity] {
			t.Errorf("rules not sorted by severity at %s", rules[i].ID)
		}
	}
	// Mutating the returned slice must not affect later callers.
	rules[0].Title = "changed"
	again, _ := Rules()
	if again[0].Title == "changed" {
		t.Error("Rules returned shared storage")
	}
}

func TestParseRuleErrors(t *testing.T) {
	ok := "-- id: a-rule\n-- severity: info\n-- title: T\n-- description: D.\nSELECT 1"
	if _, err := parseRule("a-rule", ok); err != nil {
		t.Fatal(err)
	}
	cases := map[string]string{
		"id mismatch":      strings.Replace(ok, "a-rule", "other", 1),
		"bad severity":     strings.Replace(ok, "info", "fatal", 1),
		"missing title":    strings.Replace(ok, "-- title: T\n", "", 1),
		"duplicate":        strings.Replace(ok, "-- title: T\n", "-- title: T\n-- title: U\n", 1),
		"unknown header":   strings.Replace(ok, "-- title: T\n", "-- title: T\n-- colour: red\n", 1),
		"long title":       strings.Replace(ok, "T\n", strings.Repeat("x", 61)+"\n", 1),
		"header after sql": "SELECT 1\n" + ok,
	}
	for name, text := range cases {
		if _, err := parseRule("a-rule", text); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}
