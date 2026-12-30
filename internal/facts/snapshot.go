package facts

import (
	"errors"
	"math"
	"strings"
	"time"
)

// SnapshotFields are the only work item fields the snapshot reads. Descriptions, comments
// and other long text are deliberately never requested.
var SnapshotFields = []string{
	"System.Id", "System.Rev", "System.WorkItemType", "System.Title", "System.State", "System.AssignedTo",
	"System.Parent", "System.Tags", "System.IterationPath", "System.AreaPath", "System.CreatedDate",
	"System.ChangedDate", "Microsoft.VSTS.Common.Priority", "System.TeamProject",
}

// SnapshotItem is the current state of one work item. Revision and ChangedAt are
// informational: re-parenting an item can leave both unchanged.
type SnapshotItem struct {
	ID            int
	Project       string // the project the item is in now
	Type          string
	Title         string
	State         string
	Assignee      Identity
	ParentID      *int
	IterationPath string
	AreaPath      string
	Priority      *int
	TagsRaw       string
	CreatedAt     time.Time
	ChangedAt     time.Time
	Revision      int
}

// WorkItemState is one state of a work item type; the API lists them in workflow order.
type WorkItemState struct {
	Name     string
	Category string // Proposed, InProgress, Resolved, Completed or Removed
	Color    string // hex without '#'
}

// Iteration is one node of the project's iteration tree. Path has the form used by
// System.IterationPath, and the root (the project itself) has depth 0.
type Iteration struct {
	Path   string
	Name   string
	Depth  int
	Start  *time.Time
	Finish *time.Time
}

// NewSnapshotItem reads a work item's current fields. Errors name fields, never values.
func NewSnapshotItem(id, revision int, f map[string]any) (SnapshotItem, error) {
	item := SnapshotItem{
		ID: id, Revision: revision,
		Project:       fieldString(f, "System.TeamProject"),
		Type:          fieldString(f, "System.WorkItemType"),
		Title:         fieldString(f, "System.Title"),
		State:         strings.TrimSpace(fieldString(f, "System.State")),
		Assignee:      IdentityFromRef(f["System.AssignedTo"]),
		ParentID:      fieldInt(f, "System.Parent"),
		IterationPath: fieldString(f, "System.IterationPath"),
		AreaPath:      fieldString(f, "System.AreaPath"),
		Priority:      fieldInt(f, "Microsoft.VSTS.Common.Priority"),
		TagsRaw:       fieldString(f, "System.Tags"),
	}
	if item.Priority != nil && (*item.Priority < 0 || *item.Priority > math.MaxInt16) {
		item.Priority = nil
	}
	if item.Project == "" || item.Type == "" || item.State == "" {
		return item, errors.New("project, type or state missing")
	}
	var err error
	if item.CreatedAt, err = parseTime(f, "System.CreatedDate"); err != nil {
		return item, err
	}
	item.ChangedAt, err = parseTime(f, "System.ChangedDate")
	return item, err
}

// fieldInt reads a JSON number; anything missing or not a whole number is nil.
func fieldInt(f map[string]any, key string) *int {
	v, ok := f[key].(float64)
	if !ok || v != math.Trunc(v) || math.Abs(v) > math.MaxInt32 {
		return nil
	}
	return Int(int(v))
}
