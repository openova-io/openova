// wipe_scaling_groups.go — FND-683. The machines of a node pool with bounds
// belong to a scaling group of the cloud (infra/providers/huawei/day2/nodepool,
// scaling.tf). The destroy does not know the group, which a Workspace of the
// Sovereign made, and the purge deletes servers one by one: a group that still
// stands starts a new server for each. So the wipe removes the deployment's
// groups before anything else, the cloud ends their machines with them, and
// then the configurations, which the cloud keeps while a group uses them.
//
// Until the destroy has ended, the Workspace still runs in the Sovereign and
// may make the group again. So every purge pass removes them once more, before
// the servers, and the verification of the wipe lists both kinds (FND-713).
package huawei

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// scalingPageSize is the largest page the scaling API gives.
const scalingPageSize = 100

// The keys of the two kinds in WipeResult.ResidualOrphans; the first is also
// the key under which ProviderPurge names what the passes removed.
const (
	keyScalingGroups         = "scaling_groups"
	keyScalingConfigurations = "scaling_configurations"
)

// purgeScalingWait bounds the step in one purge pass; the passes repeat it.
// A package variable only so tests run instantly.
var purgeScalingWait = 60 * time.Second

// scalingObject is a scaling group or a scaling configuration.
type scalingObject struct{ ID, Name string }

// scalingKind is one kind of object of the scaling API: its path, the key of
// its list in an answer, and the query of its delete.
type scalingKind struct{ path, list, deleteQuery string }

var (
	// force_delete: the cloud removes the machines of the group and ends them.
	scalingGroups         = scalingKind{"scaling_group", keyScalingGroups, "?force_delete=yes"}
	scalingConfigurations = scalingKind{"scaling_configuration", keyScalingConfigurations, ""}
)

func scalingBase(c beforeDestroyCloud) string {
	return endpointFor("as", c.region, c.hw.Domain) + "/autoscaling-api/v1/" + c.hw.ProjectID + "/"
}

// removeScalingGroupsBeforeDestroy removes the deployment's scaling groups with
// their machines, then its scaling configurations. Configurations stay when a
// group could not be removed: the group still uses one.
func removeScalingGroupsBeforeDestroy(ctx context.Context, c beforeDestroyCloud) ([]string, error) {
	return removeScaling(ctx, c, beforeDestroyScalingWait)
}

// removeScaling is that step with a wait of its own for each of the two kinds.
func removeScaling(ctx context.Context, c beforeDestroyCloud, wait time.Duration) ([]string, error) {
	removed, err := removeScalingObjects(ctx, c, scalingGroups, wait)
	if err != nil {
		return removed, err
	}
	more, err := removeScalingObjects(ctx, c, scalingConfigurations, wait)
	return append(removed, more...), err
}

// removeScalingObjects deletes every object of the kind that is the
// deployment's and lists again, until none is listed or the wait ends. An
// object counts as removed once a later list omits it. When the first list
// fails, the step ends with that error, as the other steps do.
func removeScalingObjects(ctx context.Context, c beforeDestroyCloud, kind scalingKind, wait time.Duration) ([]string, error) {
	deadline := time.Now().Add(wait)
	var left []scalingObject // the objects of the last list that answered
	var removed []string
	for first := true; ; first = false {
		now, last := listScalingObjects(c, kind)
		if errors.Is(last, errNotOffered) {
			last = nil // nothing can stand there
		}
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
			return removed, fmt.Errorf("%s: could not be read as gone within %s; last listed [%s], last answer %v", kind.path, wait, strings.Join(names, " "), last)
		}
		if err := pauseBeforeDestroy(ctx); err != nil {
			return removed, err
		}
	}
}

// listScalingObjects lists the deployment's objects of the kind. A cloud without
// a scaling API answers with errNotOffered.
func listScalingObjects(c beforeDestroyCloud, kind scalingKind) ([]scalingObject, error) {
	all, offered, err := allScalingObjects(c.client, c.hw, c.region, kind)
	if err == nil && !offered {
		return nil, errNotOffered
	}
	var own []scalingObject
	for _, o := range all {
		if c.scope.owns(o.Name) {
			own = append(own, o)
		}
	}
	return own, err
}

// allScalingObjects lists every object of the kind in the project. It answers
// only with the whole list: a page that fails, an item without an id or a name,
// an item listed twice, a count that changes from page to page or that the
// items do not reach is an error, and no part of the list is returned with it.
// offered is false when the gateway of the cloud publishes no scaling API at
// all (noSuchAPI): then nothing can stand there. Any other not-found is an
// error like every failed read.
func allScalingObjects(client *http.Client, hw hwCreds, region string, kind scalingKind) (all []scalingObject, offered bool, err error) {
	base := endpointFor("as", region, hw.Domain) + "/autoscaling-api/v1/" + hw.ProjectID + "/" + kind.path
	seen, total := map[string]bool{}, -1
	for {
		q := url.Values{"start_number": {strconv.Itoa(len(all))}, "limit": {strconv.Itoa(scalingPageSize)}}
		body, status, err := doSignedRequest(client, hw, http.MethodGet, base+"?"+q.Encode(), nil)
		if err != nil {
			return nil, true, fmt.Errorf("read: %w", err)
		}
		if len(all) == 0 && noSuchAPI(status, body) {
			return nil, false, nil
		}
		var got map[string]json.RawMessage
		if status != http.StatusOK || json.Unmarshal(body, &got) != nil {
			return nil, true, fmt.Errorf("read from item %d: status %d %s", len(all), status, snippet(body, 160))
		}
		var page []map[string]any
		if raw, ok := got[kind.list]; !ok || json.Unmarshal(raw, &page) != nil {
			return nil, true, fmt.Errorf("the answer has no list %q", kind.list)
		}
		count := -1 // the answer counts the whole list
		if raw, ok := got["total_number"]; ok && (json.Unmarshal(raw, &count) != nil || count < 0) {
			return nil, true, fmt.Errorf("the answer's total_number is %s", snippet(raw, 40))
		}
		if len(all) > 0 && count != total {
			return nil, true, fmt.Errorf("the list changed while it was read: it counted %d, then %d", total, count)
		}
		if page == nil && count != 0 {
			return nil, true, fmt.Errorf("the answer has no list %q", kind.list)
		}
		total = count
		for _, item := range page {
			o := scalingObject{ID: itemString(item, kind.path+"_id"), Name: itemString(item, kind.path+"_name")}
			if o.ID == "" || o.Name == "" {
				return nil, true, fmt.Errorf("an item of %q has no id or no name", kind.list)
			}
			if seen[o.ID] {
				return nil, true, fmt.Errorf("%s is listed twice: the list cannot be read to its end", o.Name)
			}
			seen[o.ID] = true
			all = append(all, o)
		}
		switch {
		case total >= 0 && len(all) == total:
			return all, true, nil
		case total >= 0 && len(all) > total:
			return nil, true, fmt.Errorf("the answer counts %d and lists %d", total, len(all))
		case len(page) == 0 && total >= 0:
			return nil, true, fmt.Errorf("the answer counts %d and lists %d", total, len(all))
		case len(page) == 0: // no count given: the list ends with an empty page
			return all, true, nil
		}
	}
}
