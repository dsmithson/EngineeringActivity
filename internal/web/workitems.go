package web

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/dsmithson/EngineeringActivity/internal/store"
)

// RuleInfo describes one data-quality rule. The quality engine supplies these; until it is
// wired in (Server.Rules is nil) the quality endpoint says so instead of inventing text.
type RuleInfo struct {
	ID          string `json:"id"`
	Severity    string `json:"severity"`
	Title       string `json:"title"`
	Description string `json:"description"`
}

// RuleCatalog is the seam between the quality engine and the read API.
type RuleCatalog interface {
	Rules() []RuleInfo
}

// WorkItemsResponse is the GET /api/v1/work-items contract.
type WorkItemsResponse struct {
	Dataset     string `json:"dataset"`
	ItemURLBase string `json:"itemUrlBase"` // append the item id; empty when no Azure DevOps URL is configured
	store.WorkItemsData
}

type ruleSummary struct {
	ID          string  `json:"id"`
	Severity    *string `json:"severity"`
	Title       *string `json:"title"`
	Description *string `json:"description"`
	Count       int     `json:"count"`
}

// QualityResponse is the GET /api/v1/work-items/quality contract.
type QualityResponse struct {
	Dataset        string        `json:"dataset"`
	RulesAvailable bool          `json:"rulesAvailable"` // false: rules lists ids and counts only, without severity or text
	Rules          []ruleSummary `json:"rules"`
	store.QualityData
}

// itemURLBase builds "<org url>/<project>/_workitems/edit/" from configuration. Only http(s)
// URLs without credentials, query or fragment are accepted; anything else disables links.
func itemURLBase(orgURL, project string) string {
	u, err := url.Parse(strings.TrimSpace(orgURL))
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || project == "" {
		return ""
	}
	return strings.TrimRight(u.Scheme+"://"+u.Host+u.EscapedPath(), "/") + "/" + url.PathEscape(project) + "/_workitems/edit/"
}

func flag(r *http.Request, name string) (bool, bool) {
	switch v := r.URL.Query().Get(name); v {
	case "", "0":
		return false, true
	case "1":
		return true, true
	}
	return false, false
}

// etagMatches implements weak comparison of If-None-Match against our tag.
func etagMatches(header, tag string) bool {
	for _, part := range strings.Split(header, ",") {
		p := strings.TrimSpace(part)
		if p == "*" || strings.TrimPrefix(p, "W/") == `"`+tag+`"` {
			return true
		}
	}
	return false
}

// writeCached sends v as JSON with a validator, gzipped when the client accepts it. It sets
// the same cache headers on 200 and 304.
func writeCached(w http.ResponseWriter, r *http.Request, tag string, v any) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	_ = enc.Encode(v)
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Cache-Control", "private, no-cache")
	h.Set("ETag", `W/"`+tag+`"`)
	h.Add("Vary", "Accept-Encoding")
	if acceptsGzip(r) {
		h.Set("Content-Encoding", "gzip")
		zw, _ := gzip.NewWriterLevel(w, gzip.DefaultCompression)
		_, _ = zw.Write(buf.Bytes())
		_ = zw.Close()
		return
	}
	_, _ = w.Write(buf.Bytes())
}

func notModified(w http.ResponseWriter, r *http.Request, tag string) bool {
	if !etagMatches(r.Header.Get("If-None-Match"), tag) {
		return false
	}
	h := w.Header()
	h.Set("Cache-Control", "private, no-cache")
	h.Set("ETag", `W/"`+tag+`"`)
	h.Add("Vary", "Accept-Encoding")
	w.WriteHeader(http.StatusNotModified)
	return true
}

func acceptsGzip(r *http.Request) bool {
	for _, part := range strings.Split(r.Header.Get("Accept-Encoding"), ",") {
		name, params, _ := strings.Cut(strings.TrimSpace(part), ";")
		if strings.EqualFold(strings.TrimSpace(name), "gzip") {
			return !strings.Contains(strings.ReplaceAll(params, " ", ""), "q=0") || strings.Contains(strings.ReplaceAll(params, " ", ""), "q=0.")
		}
	}
	return false
}

func (s *Server) workItems(w http.ResponseWriter, r *http.Request) {
	removed, ok1 := flag(r, "removed")
	gone, ok2 := flag(r, "gone")
	if !ok1 || !ok2 {
		http.Error(w, "removed and gone must be 0 or 1", http.StatusBadRequest)
		return
	}
	if s.Demo {
		resp := WorkItemsResponse{Dataset: "demo", WorkItemsData: store.EmptyWorkItems(s.now())}
		writeCached(w, r, "demo", resp)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	o := store.WorkItemsOptions{IncludeRemoved: removed, IncludeGone: gone, Today: s.now(), TimeZone: s.BoardTimeZone}
	tag, err := s.DB.WorkItemsTag(ctx, o)
	if err != nil {
		s.fail(w, r, http.StatusServiceUnavailable, "Unable to read work items", err)
		return
	}
	// The payload also depends on the build (new fields) and on the link configuration.
	tag += "-" + shortTag(s.Version, s.AzureDevOpsURL)
	if notModified(w, r, tag) {
		return
	}
	data, err := s.DB.WorkItems(ctx, o)
	if err != nil {
		s.fail(w, r, http.StatusServiceUnavailable, "Unable to read work items", err)
		return
	}
	dataset, err := s.DB.Dataset(ctx)
	if err != nil {
		s.fail(w, r, http.StatusServiceUnavailable, "Unable to read dataset", err)
		return
	}
	writeCached(w, r, tag, WorkItemsResponse{Dataset: dataset, ItemURLBase: itemURLBase(s.AzureDevOpsURL, data.Project), WorkItemsData: data})
}

func (s *Server) quality(w http.ResponseWriter, r *http.Request) {
	if s.Demo {
		writeCached(w, r, "demo", QualityResponse{Dataset: "demo", Rules: []ruleSummary{}, QualityData: store.QualityData{Findings: []store.Finding{}, Resolved: []store.Finding{}}})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	tag, err := s.DB.QualityTag(ctx, store.WorkItemsOptions{})
	if err != nil {
		s.fail(w, r, http.StatusServiceUnavailable, "Unable to read data quality", err)
		return
	}
	// The payload depends on the build, and rule text can change with a release without a
	// snapshot change.
	tag += "-" + shortTag(s.Version)
	if s.Rules != nil {
		tag += "-" + ruleFingerprint(s.Rules.Rules())
	}
	if notModified(w, r, tag) {
		return
	}
	data, err := s.DB.Quality(ctx, store.WorkItemsOptions{})
	if err != nil {
		s.fail(w, r, http.StatusServiceUnavailable, "Unable to read data quality", err)
		return
	}
	dataset, err := s.DB.Dataset(ctx)
	if err != nil {
		s.fail(w, r, http.StatusServiceUnavailable, "Unable to read dataset", err)
		return
	}
	resp := QualityResponse{Dataset: dataset, QualityData: data, Rules: []ruleSummary{}}
	counts := map[string]int{}
	for _, f := range data.Findings {
		counts[f.Rule]++
	}
	if s.Rules != nil {
		resp.RulesAvailable = true
		for _, ru := range s.Rules.Rules() {
			sev, title, desc := ru.Severity, ru.Title, ru.Description
			resp.Rules = append(resp.Rules, ruleSummary{ID: ru.ID, Severity: &sev, Title: &title, Description: &desc, Count: counts[ru.ID]})
			delete(counts, ru.ID)
		}
	}
	var rest []string
	for id := range counts {
		rest = append(rest, id)
	}
	sort.Strings(rest)
	for _, id := range rest { // findings of a rule the catalog does not know: id and count only
		resp.Rules = append(resp.Rules, ruleSummary{ID: id, Count: counts[id]})
	}
	writeCached(w, r, tag, resp)
}

// shortTag hashes configuration into a short ETag component.
func shortTag(parts ...string) string {
	b, _ := json.Marshal(parts)
	return ruleFingerprintBytes(b)[:10]
}

func ruleFingerprint(rules []RuleInfo) string {
	b, _ := json.Marshal(rules)
	return ruleFingerprintBytes(b)
}

func ruleFingerprintBytes(b []byte) string {
	var h uint64 = 14695981039346656037
	for _, c := range b {
		h = (h ^ uint64(c)) * 1099511628211
	}
	const hex = "0123456789abcdef"
	out := make([]byte, 16)
	for i := 15; i >= 0; i-- {
		out[i] = hex[h&15]
		h >>= 4
	}
	return string(out)
}
