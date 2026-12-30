package ado

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/dsmithson/EngineeringActivity/internal/facts"
	"github.com/microsoft/azure-devops-go-api/azuredevops/v7"
	"github.com/microsoft/azure-devops-go-api/azuredevops/v7/workitemtracking"
)

// WorkItemBatchSize is the most ids the work items batch API accepts in one call.
const WorkItemBatchSize = 200

// hierarchyLinks is the link type name the reporting feed accepts. The directional form
// (System.LinkTypes.Hierarchy-Forward) returns nothing.
const hierarchyLinks = "System.LinkTypes.Hierarchy"

func (c *Client) ChangedHierarchyLinkIDs(ctx context.Context, since time.Time) ([]int, error) {
	args := workitemtracking.GetReportingLinksByLinkTypeArgs{
		Project: &c.Project, LinkTypes: &[]string{hierarchyLinks}, StartDateTime: &azuredevops.Time{Time: since.UTC()},
	}
	ids := map[int]bool{}
	for {
		page, err := c.wit.GetReportingLinksByLinkType(ctx, args)
		if err != nil {
			return nil, err
		}
		if page.Values != nil {
			for _, v := range *page.Values {
				source, target, ok := linkEnds(v)
				if !ok {
					// Skipping it could hide a re-parented item, so fail instead.
					return nil, errors.New("work item link without source and target ids")
				}
				ids[source], ids[target] = true, true
			}
		}
		if page.IsLastBatch != nil && *page.IsLastBatch {
			break
		}
		if str(page.ContinuationToken) == "" || str(page.ContinuationToken) == str(args.ContinuationToken) {
			return nil, errors.New("work item links feed stopped before its last batch")
		}
		// The token alone continues the feed, as in the service's own nextLink.
		args.ContinuationToken, args.StartDateTime = page.ContinuationToken, nil
	}
	out := make([]int, 0, len(ids))
	for id := range ids {
		out = append(out, id)
	}
	sort.Ints(out)
	return out, nil
}

// linkEnds reads the ids of a reporting link row, which nests them under "attributes".
func linkEnds(v any) (source, target int, ok bool) {
	row, _ := v.(map[string]any)
	attributes, _ := row["attributes"].(map[string]any)
	s, sok := attributes["sourceId"].(float64)
	t, tok := attributes["targetId"].(float64)
	return int(s), int(t), sok && tok && s > 0 && t > 0
}

func (c *Client) WorkItemsBatch(ctx context.Context, ids []int, fields []string) (map[int]facts.Revision, error) {
	if len(ids) > WorkItemBatchSize {
		return nil, fmt.Errorf("at most %d work items per batch", WorkItemBatchSize)
	}
	// Not scoped to the project, so an item that moved away is returned with its new project
	// rather than looking deleted.
	items, err := c.wit.GetWorkItemsBatch(ctx, workitemtracking.GetWorkItemsBatchArgs{WorkItemGetRequest: &workitemtracking.WorkItemBatchGetRequest{
		Ids: &ids, Fields: &fields, ErrorPolicy: &workitemtracking.WorkItemErrorPolicyValues.Omit,
	}})
	if err != nil {
		return nil, err
	}
	out := make(map[int]facts.Revision, len(*items))
	for _, w := range *items {
		if w.Id == nil {
			continue // omitted items can appear as null
		}
		if w.Rev == nil || w.Fields == nil {
			return nil, fmt.Errorf("work item %d: response without fields", *w.Id)
		}
		out[*w.Id] = facts.Revision{Rev: *w.Rev, Fields: *w.Fields}
	}
	return out, nil
}

// maxIterationDepth is the deepest iteration tree Azure DevOps allows.
const maxIterationDepth = 14

func (c *Client) Iterations(ctx context.Context) ([]facts.Iteration, error) {
	depth := maxIterationDepth
	roots, err := c.wit.GetRootNodes(ctx, workitemtracking.GetRootNodesArgs{Project: &c.Project, Depth: &depth})
	if err != nil {
		return nil, err
	}
	for _, root := range *roots {
		if root.StructureType != nil && *root.StructureType == workitemtracking.TreeNodeStructureTypeValues.Iteration {
			return flattenIterations(nil, root, "", 0)
		}
	}
	return nil, errors.New("project has no iteration tree")
}

// flattenIterations builds paths from node names: the API's own path has an extra
// "Iteration" segment that System.IterationPath lacks.
func flattenIterations(out []facts.Iteration, n workitemtracking.WorkItemClassificationNode, parent string, depth int) ([]facts.Iteration, error) {
	name := str(n.Name)
	if name == "" {
		return nil, errors.New("iteration without a name")
	}
	it := facts.Iteration{Path: name, Name: name, Depth: depth}
	if parent != "" {
		it.Path = parent + `\` + name
	}
	if n.Attributes != nil {
		var err error
		if it.Start, err = iterationDate(*n.Attributes, "startDate"); err != nil {
			return nil, err
		}
		if it.Finish, err = iterationDate(*n.Attributes, "finishDate"); err != nil {
			return nil, err
		}
	}
	out = append(out, it)
	if n.Children != nil {
		for _, child := range *n.Children {
			var err error
			if out, err = flattenIterations(out, child, it.Path, depth+1); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

func iterationDate(attributes map[string]any, key string) (*time.Time, error) {
	v, _ := attributes[key].(string)
	if v == "" {
		return nil, nil
	}
	t, err := time.Parse(time.RFC3339Nano, v)
	if err != nil {
		return nil, fmt.Errorf("iteration %s: invalid date", key)
	}
	return &t, nil
}
