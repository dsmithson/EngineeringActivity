package web

import (
	"compress/gzip"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/dsmithson/EngineeringActivity/internal/quality"
	"github.com/dsmithson/EngineeringActivity/internal/store"
)

func get(h http.Handler, path string, headers map[string]string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("GET", path, nil)
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestWorkItemsValidationAndHeaders(t *testing.T) {
	r := &fakeReader{tag: "7-0-0-abc", items: store.EmptyWorkItems(fixedNow)}
	h := newServer(r).Handler()
	for _, p := range []string{"/api/v1/work-items?removed=yes", "/api/v1/work-items?gone=2", "/api/v1/work-items?removed=1&gone=true"} {
		if w := do(h, p); w.Code != 400 {
			t.Errorf("%s: %d", p, w.Code)
		}
	}
	w := do(h, "/api/v1/work-items?removed=1&gone=1")
	if w.Code != 200 || w.Header().Get("Cache-Control") != "private, no-cache" || !strings.HasPrefix(w.Header().Get("ETag"), `W/"7-0-0-abc-`) {
		t.Fatalf("%d %v", w.Code, w.Header())
	}
	if w.Header().Get("Content-Security-Policy") == "" || !strings.Contains(w.Header().Get("Vary"), "Accept-Encoding") {
		t.Fatal("security headers and Vary must be present")
	}
}

func TestWorkItemsETag(t *testing.T) {
	r := &fakeReader{tag: "7-0-0-abc", items: store.EmptyWorkItems(fixedNow)}
	h := newServer(r).Handler()
	etag := get(h, "/api/v1/work-items", nil).Header().Get("ETag")
	r.itemReads = 0
	w := get(h, "/api/v1/work-items", map[string]string{"If-None-Match": etag})
	if w.Code != 304 || w.Body.Len() != 0 || r.itemReads != 0 || w.Header().Get("ETag") == "" {
		t.Fatalf("304 expected without reading items: %d reads=%d", w.Code, r.itemReads)
	}
	if w := get(h, "/api/v1/work-items", map[string]string{"If-None-Match": strings.TrimPrefix(etag, "W/")}); w.Code != 304 {
		t.Fatal("strong form should match too")
	}
	r.tag = "8-0-0-abc"
	if w := get(h, "/api/v1/work-items", map[string]string{"If-None-Match": etag}); w.Code != 200 || w.Header().Get("ETag") == etag {
		t.Fatalf("changed tag must give 200: %d", w.Code)
	}
}

func TestWorkItemsGzip(t *testing.T) {
	r := &fakeReader{tag: "1", items: store.EmptyWorkItems(fixedNow)}
	h := newServer(r).Handler()
	w := get(h, "/api/v1/work-items", map[string]string{"Accept-Encoding": "gzip, deflate"})
	if w.Header().Get("Content-Encoding") != "gzip" {
		t.Fatal("expected gzip")
	}
	zr, err := gzip.NewReader(w.Body)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(zr)
	var resp map[string]any
	if json.Unmarshal(b, &resp) != nil || resp["dataset"] != "fixture" {
		t.Fatal("gzipped body must be the JSON document")
	}
	for _, ae := range []string{"", "identity", "gzip;q=0"} {
		w := get(h, "/api/v1/work-items", map[string]string{"Accept-Encoding": ae})
		if w.Header().Get("Content-Encoding") != "" || !json.Valid(w.Body.Bytes()) {
			t.Errorf("Accept-Encoding %q must not be gzipped", ae)
		}
	}
	// Existing responses are not touched by the new code.
	w = get(h, "/api/v1/status", map[string]string{"Accept-Encoding": "gzip"})
	if w.Header().Get("Content-Encoding") != "" || w.Header().Get("Cache-Control") != "no-store" || !json.Valid(w.Body.Bytes()) {
		t.Fatal("existing endpoints must be unchanged")
	}
}

func TestWorkItemsErrorsDoNotLeak(t *testing.T) {
	r := &fakeReader{itemsErr: errors.New(`pq: password authentication failed for user "secret-user" at db.internal.example`)}
	h := newServer(r).Handler()
	for _, p := range []string{"/api/v1/work-items", "/api/v1/work-items/quality"} {
		w := do(h, p)
		if w.Code != 503 || strings.Contains(w.Body.String(), "secret") || strings.Contains(w.Body.String(), "internal") {
			t.Errorf("%s: %d %q", p, w.Code, w.Body.String())
		}
	}
}

func TestWorkItemsAuthAndDemo(t *testing.T) {
	s := Server{Demo: true, Username: "office", Password: "test-only"}
	h := s.Handler()
	for _, p := range []string{"/api/v1/work-items", "/api/v1/work-items/quality"} {
		if w := do(h, p); w.Code != 401 {
			t.Fatalf("%s unauthenticated: %d", p, w.Code)
		}
		r := httptest.NewRequest("GET", p, nil)
		r.SetBasicAuth("office", "test-only")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		var resp struct {
			Dataset string `json:"dataset"`
			Items   []any  `json:"items"`
		}
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &resp) != nil || resp.Dataset != "demo" {
			t.Fatalf("%s demo: %d %s", p, w.Code, w.Body.String())
		}
	}
}

func TestItemURLBase(t *testing.T) {
	for in, want := range map[string]string{
		"https://dev.azure.com/acme-co":           "https://dev.azure.com/acme-co/My%20Proj/_workitems/edit/",
		"https://dev.azure.com/acme-co/":          "https://dev.azure.com/acme-co/My%20Proj/_workitems/edit/",
		"https://tfs.example.test/tfs/Coll":       "https://tfs.example.test/tfs/Coll/My%20Proj/_workitems/edit/",
		"javascript:alert(1)":                     "",
		"https://user:pw@dev.azure.com/acme-co":   "",
		"https://dev.azure.com/acme-co?token=abc": "",
		"":                                        "",
	} {
		if got := itemURLBase(in, "My Proj"); got != want {
			t.Errorf("%q: %q want %q", in, got, want)
		}
	}
	if itemURLBase("https://dev.azure.com/x", "") != "" {
		t.Error("no project, no links")
	}
}

type fakeRules []RuleInfo

func (f fakeRules) Rules() []RuleInfo { return f }

func TestQualityRulesHonesty(t *testing.T) {
	r := &fakeReader{tag: "3", quality: store.QualityData{Findings: []store.Finding{{Rule: "a-rule", ID: 1}, {Rule: "a-rule", ID: 2}, {Rule: "other", ID: 3}}}}
	s := newServer(r)
	var resp QualityResponse
	_ = json.Unmarshal(do(s.Handler(), "/api/v1/work-items/quality").Body.Bytes(), &resp)
	if resp.RulesAvailable || len(resp.Rules) != 2 || resp.Rules[0].Title != nil || resp.Rules[0].Severity != nil || resp.Rules[0].ID != "a-rule" || resp.Rules[0].Count != 2 {
		t.Fatalf("without a catalog: %+v", resp.Rules)
	}
	s.Rules = fakeRules{{ID: "a-rule", Severity: "error", Title: "T", Description: "D"}, {ID: "quiet", Severity: "info", Title: "Q"}}
	w := do(s.Handler(), "/api/v1/work-items/quality")
	tag1 := w.Header().Get("ETag")
	resp = QualityResponse{}
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if !resp.RulesAvailable || len(resp.Rules) != 3 || *resp.Rules[0].Title != "T" || resp.Rules[1].Count != 0 || resp.Rules[2].ID != "other" || resp.Rules[2].Title != nil {
		t.Fatalf("with a catalog: %+v", resp.Rules)
	}
	s.Rules = fakeRules{{ID: "a-rule", Severity: "error", Title: "T2"}}
	if tag2 := do(s.Handler(), "/api/v1/work-items/quality").Header().Get("ETag"); tag1 == tag2 {
		t.Fatal("rule text changes must change the ETag")
	}
}

// A cached response must not survive an upgrade or a change to the link configuration.
func TestETagFollowsBuildAndLinkBase(t *testing.T) {
	r := &fakeReader{tag: "5-0-0-abc", items: store.EmptyWorkItems(fixedNow)}
	tags := map[string]string{}
	for name, s := range map[string]*Server{
		"base":          {DB: r, Version: "1.0.0", AzureDevOpsURL: ""},
		"new version":   {DB: r, Version: "1.1.0", AzureDevOpsURL: ""},
		"links on":      {DB: r, Version: "1.0.0", AzureDevOpsURL: "https://dev.azure.com/example-org"},
		"other org url": {DB: r, Version: "1.0.0", AzureDevOpsURL: "https://dev.azure.com/other-org"},
	} {
		for _, path := range []string{"/api/v1/work-items", "/api/v1/work-items/quality"} {
			tag := do(s.Handler(), path).Header().Get("ETag")
			if tag == "" {
				t.Fatal("no ETag")
			}
			key := name + " " + path
			tags[key] = tag
		}
	}
	for _, path := range []string{"/api/v1/work-items", "/api/v1/work-items/quality"} {
		if tags["base "+path] == tags["new version "+path] {
			t.Errorf("%s: the app version must change the tag", path)
		}
	}
	if tags["base /api/v1/work-items"] == tags["links on /api/v1/work-items"] || tags["links on /api/v1/work-items"] == tags["other org url /api/v1/work-items"] {
		t.Error("the link base must change the work items tag")
	}
	if tags["base /api/v1/work-items"] != do((&Server{DB: r, Version: "1.0.0"}).Handler(), "/api/v1/work-items").Header().Get("ETag") {
		t.Error("same build and configuration must give the same tag")
	}
}

func TestWorkItemsUseTheBoardTimeZone(t *testing.T) {
	zone := time.FixedZone("Example/Zone", -7*3600)
	r := &fakeReader{tag: "1", items: store.EmptyWorkItems(fixedNow)}
	s := newServer(r)
	s.BoardTimeZone = zone
	do(s.Handler(), "/api/v1/work-items")
	if len(r.options) != 2 {
		t.Fatalf("%d reads, want the tag and the items", len(r.options))
	}
	for _, o := range r.options {
		if o.TimeZone != zone || !o.Today.Equal(fixedNow) {
			t.Errorf("read with %v in %v", o.Today, o.TimeZone)
		}
	}
	// The activity page keeps its own zone.
	do(s.Handler(), "/api/v1/activity")
	if r.lastQuery.TimeZone != "UTC" {
		t.Errorf("activity zone %q", r.lastQuery.TimeZone)
	}
}

func TestPayloadsCarryNoAsOf(t *testing.T) {
	r := &fakeReader{tag: "1", items: store.EmptyWorkItems(fixedNow)}
	h := newServer(r).Handler()
	for _, path := range []string{"/api/v1/work-items", "/api/v1/work-items/quality"} {
		var m map[string]any
		_ = json.Unmarshal(do(h, path).Body.Bytes(), &m)
		if _, ok := m["asOf"]; ok {
			t.Errorf("%s: asOf goes stale behind a 304; pages use the status endpoint", path)
		}
		if _, ok := m["asOfSource"]; ok {
			t.Errorf("%s: asOfSource", path)
		}
	}
}

// Every embedded rule must reach the API with its metadata, in the engine's order, with a
// zero count when it has no findings; a finding of a rule the build does not know must not be
// dropped.
func TestQualityEndpointServesEveryEmbeddedRule(t *testing.T) {
	engine, err := quality.Rules()
	if err != nil || len(engine) == 0 {
		t.Fatalf("rules: %d, %v", len(engine), err)
	}
	catalog, err := QualityCatalog()
	if err != nil {
		t.Fatal(err)
	}
	r := &fakeReader{tag: "4", quality: store.QualityData{Findings: []store.Finding{
		{Rule: engine[0].ID, ID: 11}, {Rule: engine[0].ID, ID: 12}, {Rule: "retired-rule", ID: 13}, {Rule: "another-retired", ID: 14}}}}
	s := &Server{DB: r, Version: "1.2.3", Rules: catalog}
	var resp QualityResponse
	w := do(s.Handler(), "/api/v1/work-items/quality")
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &resp) != nil {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	if !resp.RulesAvailable || len(resp.Rules) != len(engine)+2 {
		t.Fatalf("rules %d, want %d known plus 2 unknown", len(resp.Rules), len(engine))
	}
	for i, want := range engine {
		got := resp.Rules[i]
		if got.ID != want.ID || got.Severity == nil || *got.Severity != want.Severity || got.Title == nil || *got.Title != want.Title ||
			got.Description == nil || *got.Description != want.Description || *got.Title == "" || *got.Description == "" {
			t.Errorf("rule %d: %+v want %+v", i, got, want)
		}
		wantCount := 0
		if i == 0 {
			wantCount = 2
		}
		if got.Count != wantCount {
			t.Errorf("%s: count %d want %d", want.ID, got.Count, wantCount)
		}
	}
	tail := resp.Rules[len(engine):]
	if tail[0].ID != "another-retired" || tail[1].ID != "retired-rule" || tail[0].Count != 1 || tail[0].Title != nil || tail[1].Severity != nil {
		t.Errorf("unknown rules %+v", tail)
	}
	if len(resp.Findings) != 4 {
		t.Errorf("findings must be passed through, got %d", len(resp.Findings))
	}

	// The rules ship with the binary: another build must not reuse a cached response.
	tag := w.Header().Get("ETag")
	s2 := &Server{DB: r, Version: "1.2.4", Rules: catalog}
	if tag2 := do(s2.Handler(), "/api/v1/work-items/quality").Header().Get("ETag"); tag == tag2 {
		t.Error("the quality ETag must change with the app version")
	}
	if tag3 := do((&Server{DB: r, Version: "1.2.3", Rules: catalog}).Handler(), "/api/v1/work-items/quality").Header().Get("ETag"); tag != tag3 {
		t.Error("the same build must give the same tag")
	}
}
