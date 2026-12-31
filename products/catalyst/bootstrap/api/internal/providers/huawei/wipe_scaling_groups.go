// wipe_scaling_groups.go — FND-683. The machines of a node pool with bounds
// belong to a scaling group of the cloud (infra/providers/huawei/day2/nodepool,
// scaling.tf). The destroy does not know the group, which a Workspace of the
// Sovereign made, and the purge deletes servers one by one: a group that still
// stands starts a new server for each. So the wipe removes the deployment's
// groups before anything else, the cloud ends their machines with them, and
// then the configurations, which the cloud keeps while a group uses them.
package huawei

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// scalingPageSize is the largest page the scaling API gives.
const scalingPageSize = 100

// scalingObject is a scaling group or a scaling configuration.
type scalingObject struct{ ID, Name string }

// scalingKind is one kind of object of the scaling API: its path, the key of
// its list in an answer, and the query of its delete.
type scalingKind struct{ path, list, deleteQuery string }

var (
	// force_delete: the cloud removes the machines of the group and ends them.
	scalingGroups         = scalingKind{"scaling_group", "scaling_groups", "?force_delete=yes"}
	scalingConfigurations = scalingKind{"scaling_configuration", "scaling_configurations", ""}
)

func scalingBase(c beforeDestroyCloud) string {
	return endpointFor("as", c.region, c.hw.Domain) + "/autoscaling-api/v1/" + c.hw.ProjectID + "/"
}

// removeScalingGroupsBeforeDestroy removes the deployment's scaling groups with
// their machines, then its scaling configurations. Configurations stay when a
// group could not be removed: the group still uses one.
func removeScalingGroupsBeforeDestroy(ctx context.Context, c beforeDestroyCloud) ([]string, error) {
	removed, err := removeScalingObjects(ctx, c, scalingGroups)
	if err != nil {
		return removed, err
	}
	more, err := removeScalingObjects(ctx, c, scalingConfigurations)
	return append(removed, more...), err
}

// removeScalingObjects deletes every object of the kind that is the
// deployment's and lists again, until none is listed or the wait ends. An
// object counts as removed once a later list omits it. When the first list
// fails, the step ends with that error, as the other steps do.
func removeScalingObjects(ctx context.Context, c beforeDestroyCloud, kind scalingKind) ([]string, error) {
	deadline := time.Now().Add(beforeDestroyScalingWait)
	var left []scalingObject // the objects of the last list that answered
	var removed []string
	for first := true; ; first = false {
		now, last := listScalingObjects(c, kind)
		if first && last != nil {
			return nil, fmt.Errorf("%s: list: %w", kind.path, last)
		}
		if last == nil {
			listed := map[string]bool{}
			for _, o := range now {
				listed[o.ID] = true
			}
			for _, o := range left {
				if !listed[o.ID] {
					removed = append(removed, kind.path+"/"+o.Name)
				}
			}
			if left = now; len(left) == 0 {
				return removed, nil
			}
			for _, o := range left {
				b, st, err := doSignedRequest(c.client, c.hw, http.MethodDelete, scalingBase(c)+kind.path+"/"+o.ID+kind.deleteQuery, nil)
				if err != nil || (st >= 300 && st != http.StatusNotFound) {
					last = fmt.Errorf("delete %s: status %d %v %s", o.Name, st, err, snippet(b, 160))
				}
			}
		}
		if !time.Now().Before(deadline) {
			names := make([]string, 0, len(left))
			for _, o := range left {
				names = append(names, o.Name)
			}
			return removed, fmt.Errorf("%s: could not be read as gone within %s; last listed [%s], last answer %v", kind.path, beforeDestroyScalingWait, strings.Join(names, " "), last)
		}
		if err := pauseBeforeDestroy(ctx); err != nil {
			return removed, err
		}
	}
}

// listScalingObjects lists the deployment's objects of the kind. A list
// answered not-found is empty: the cloud has no scaling service, so no pool
// of the deployment has bounds.
func listScalingObjects(c beforeDestroyCloud, kind scalingKind) ([]scalingObject, error) {
	var own []scalingObject
	for start := 0; ; {
		q := url.Values{"start_number": {strconv.Itoa(start)}, "limit": {strconv.Itoa(scalingPageSize)}}
		var got map[string]any
		gone, err := readJSON(c, scalingBase(c)+kind.path+"?"+q.Encode(), &got)
		if err != nil {
			return nil, err
		}
		if gone {
			return nil, nil
		}
		list, ok := got[kind.list].([]any)
		if !ok {
			return nil, fmt.Errorf("the answer has no list %q", kind.list)
		}
		for _, it := range list {
			item, _ := it.(map[string]any)
			o := scalingObject{ID: itemString(item, kind.path+"_id"), Name: itemString(item, kind.path+"_name")}
			if o.ID != "" && c.scope.owns(o.Name) {
				own = append(own, o)
			}
		}
		if len(list) < scalingPageSize {
			return own, nil
		}
		start += len(list)
	}
}
