package web

import "github.com/dsmithson/EngineeringActivity/internal/quality"

type staticCatalog []RuleInfo

func (c staticCatalog) Rules() []RuleInfo { return append([]RuleInfo(nil), c...) }

// QualityCatalog adapts the embedded data-quality rules to the RuleCatalog the quality
// endpoint reads. The rules ship with the binary, so the endpoint's ETag includes the app
// version. It fails when a rule file is invalid, so a broken build does not start.
func QualityCatalog() (RuleCatalog, error) {
	rules, err := quality.Rules()
	if err != nil {
		return nil, err
	}
	out := make(staticCatalog, 0, len(rules))
	for _, r := range rules {
		out = append(out, RuleInfo{ID: r.ID, Severity: r.Severity, Title: r.Title, Description: r.Description})
	}
	return out, nil
}
