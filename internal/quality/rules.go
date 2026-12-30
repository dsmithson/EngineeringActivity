// Package quality runs the data quality rules over the work item snapshot and keeps the
// findings table in step with what the rules produce.
//
// Each rule is one SQL file in rules/ that starts with a header of "-- name: value" comment
// lines (id, severity, title, description and optionally requires-key). The query takes the
// organization as $1, the project as $2 and, if it needs the date, today as $3 (never the database
// clock, whose date depends on a time zone). It reads wi_current and work_item_tags, and returns
// (work_item_id integer, detail jsonb).
package quality

import (
	"embed"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"
	"unicode/utf8"
)

//go:embed rules/*.sql
var rulesFS embed.FS

// Rule is one data quality rule: the metadata users see, and the query that finds the items.
type Rule struct {
	ID          string `json:"id"`
	Severity    string `json:"severity"` // error, warning or info
	Title       string `json:"title"`
	Description string `json:"description"`

	// RequiresKey is a tag key the rule needs. When no item in the project has that tag key
	// the rule is skipped (it produces nothing and its open findings resolve).
	RequiresKey string `json:"-"`
	SQL         string `json:"-"`
}

// args are the query's parameters. PostgreSQL rejects a parameter that the query does not use.
func (r Rule) args(organization, project, today string) []any {
	if strings.Contains(r.SQL, "$3") {
		return []any{organization, project, today}
	}
	return []any{organization, project}
}

const (
	maxTitleLen       = 60
	maxDescriptionLen = 200
)

var (
	ruleIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)
	headerPattern = regexp.MustCompile(`^--\s*([a-z][a-z-]*):\s*(.*?)\s*$`)
	severityOrder = map[string]int{"error": 0, "warning": 1, "info": 2}

	loadOnce sync.Once
	loaded   []Rule
	loadErr  error
)

// Rules returns every rule, errors first, then warnings, then info, each group by id. The
// slice is a copy and may be modified.
func Rules() ([]Rule, error) {
	loadOnce.Do(func() { loaded, loadErr = loadRules() })
	if loadErr != nil {
		return nil, loadErr
	}
	return append([]Rule(nil), loaded...), nil
}

func loadRules() ([]Rule, error) {
	entries, err := rulesFS.ReadDir("rules")
	if err != nil {
		return nil, err
	}
	var rules []Rule
	seen := map[string]string{}
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".sql") {
			continue
		}
		b, err := rulesFS.ReadFile("rules/" + name)
		if err != nil {
			return nil, err
		}
		r, err := parseRule(strings.TrimSuffix(name, ".sql"), string(b))
		if err != nil {
			return nil, fmt.Errorf("rule file %s: %w", name, err)
		}
		if other, dup := seen[r.ID]; dup {
			return nil, fmt.Errorf("rule file %s: id %q is already used by %s", name, r.ID, other)
		}
		seen[r.ID] = name
		rules = append(rules, r)
	}
	sort.Slice(rules, func(i, j int) bool {
		a, b := rules[i], rules[j]
		if severityOrder[a.Severity] != severityOrder[b.Severity] {
			return severityOrder[a.Severity] < severityOrder[b.Severity]
		}
		return a.ID < b.ID
	})
	return rules, nil
}

// parseRule reads the metadata header (the leading comment lines) of one rule file. The id
// must equal the file name so a rename cannot orphan findings.
func parseRule(fileID, text string) (Rule, error) {
	r := Rule{SQL: text}
	set := map[string]bool{}
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimRight(line, "\r")
		if strings.TrimSpace(line) == "" {
			continue
		}
		if !strings.HasPrefix(line, "--") {
			break
		}
		m := headerPattern.FindStringSubmatch(line)
		if m == nil {
			continue // an ordinary comment
		}
		key, value := m[1], m[2]
		if set[key] {
			return Rule{}, fmt.Errorf("header %q appears twice", key)
		}
		set[key] = true
		switch key {
		case "id":
			r.ID = value
		case "severity":
			r.Severity = value
		case "title":
			r.Title = value
		case "description":
			r.Description = value
		case "requires-key":
			r.RequiresKey = value
		default:
			return Rule{}, fmt.Errorf("unknown header %q", key)
		}
	}
	switch {
	case !ruleIDPattern.MatchString(r.ID):
		return Rule{}, fmt.Errorf("id %q is not a valid rule id", r.ID)
	case r.ID != fileID:
		return Rule{}, fmt.Errorf("id %q does not match the file name", r.ID)
	}
	if _, ok := severityOrder[r.Severity]; !ok {
		return Rule{}, fmt.Errorf("severity %q must be error, warning or info", r.Severity)
	}
	if r.Title == "" || r.Description == "" {
		return Rule{}, fmt.Errorf("title and description are required")
	}
	if n := utf8.RuneCountInString(r.Title); n > maxTitleLen {
		return Rule{}, fmt.Errorf("title is %d characters; keep it to %d", n, maxTitleLen)
	}
	if n := utf8.RuneCountInString(r.Description); n > maxDescriptionLen {
		return Rule{}, fmt.Errorf("description is %d characters; keep it to %d", n, maxDescriptionLen)
	}
	return r, nil
}
