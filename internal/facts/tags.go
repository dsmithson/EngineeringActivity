package facts

import (
	"regexp"
	"strings"
)

// Tag is one work item tag. A "key:value" tag has a lowercased Key and a trimmed Value whose
// case is kept; a plain tag has neither.
type Tag struct {
	Text  string // trimmed, as written
	Key   string
	Value string
}

var tagKey = regexp.MustCompile(`^[a-z][a-z0-9_-]*$`)

// TagParserVersion identifies the rules of ParseTags. Raise it when they change, and the next
// full read parses every stored tag again.
const TagParserVersion = 1

// ParseTags splits a System.Tags value ("a; b; key:value"). Azure DevOps treats tag names as
// case-insensitive, so repeats that differ only in case are dropped and the first spelling
// is kept. Values are never normalized beyond trimming: near-duplicates such as "release:3.2"
// and "release: 3.2" are both returned, for the data-quality rules to report.
func ParseTags(raw string) []Tag {
	out := []Tag{}
	seen := map[string]bool{}
	for _, part := range strings.Split(raw, ";") {
		text := strings.TrimSpace(part)
		folded := strings.ToLower(text)
		if text == "" || seen[folded] {
			continue
		}
		seen[folded] = true
		tag := Tag{Text: text}
		if left, right, ok := strings.Cut(text, ":"); ok {
			key, value := strings.ToLower(strings.TrimSpace(left)), strings.TrimSpace(right)
			if tagKey.MatchString(key) && value != "" {
				tag.Key, tag.Value = key, value
			}
		}
		out = append(out, tag)
	}
	return out
}
