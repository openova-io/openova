// last_reading.go: the last reading of a wipe, for the kinds the purge passes
// do not read (verifyZeroOrphans reads theirs after every pass). Together the
// two cover every kind that the modules under infra/providers/huawei make. It
// runs once, after the last delete of the wipe, and deletes nothing.

package huawei

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

// lastKind is one kind of the last reading: its name in the report, its key in
// ResidualOrphans, and how it is listed: by the leftover listing of that kind,
// or by lists of its own.
type lastKind struct {
	name, key, listed string
	lists             []leftoverListing
}

// A name that the modules give begins with the name prefix of the deployment,
// so every rule here but one compares the name and nothing else. A list that the
// gateway does not publish is a service this cloud does not offer
// (optionalServices): it holds nothing, and the report names it (KindsNotOffered).
//
// Two modules cut a long name to its first 48 characters (day2/waf, and
// day2/virtualmachine the name of a disk), which a prefix of 49 or more would not
// survive whole. No such installation stands: the edge security group of every
// region is <prefix>-<region code>-edge-sg. With the cloud's limit of 64 characters
// for a name that prefix leaves 6 for the code, and the codes in use have 13.
var lastKinds = []lastKind{
	{name: "peerings", key: "vpc_peerings", listed: "peerings"},
	{name: "users", key: "iam_users", listed: "iam_users"},
	{name: otherVolumes, key: "volumes", listed: "volumes"},
	{name: "images", key: "images", lists: []leftoverListing{
		{"images", "ims", "/v2/cloudimages?__imagetype=private", "images", byMarker, leftoverByName},
	}},
	{name: "managed clusters", key: "managed_clusters", lists: []leftoverListing{
		{"managed_clusters", "cce", "/api/v3/projects/{p}/clusters", "items", unpaged, func(it map[string]any, of sweepScope) (string, verdict) {
			meta, _ := it["metadata"].(map[string]any)
			return leftoverByName(meta, of)
		}},
	}},
	{name: "databases", key: "databases", lists: []leftoverListing{
		{"databases", "rds", "/v3/{p}/instances", "instances", byOffset100, leftoverByName},
	}},
	{name: "web application firewalls", key: "web_application_firewalls", lists: []leftoverListing{
		{"web_application_firewalls", "waf", "/v1/{p}/premium-waf/instance", "items", byPageNumber, func(it map[string]any, of sweepScope) (string, verdict) {
			return leftoverByName(map[string]any{"name": itemString(it, "instancename")}, of)
		}},
		{"web_application_firewall_policies", "waf", "/v1/{p}/waf/policy", "items", byPageNumber, leftoverByName},
		// A protected host name is a domain: it is the deployment's by its policy,
		// which cannot go before it and so stands in the list before this one.
		{"web_application_firewall_hosts", "waf", "/v1/{p}/premium-waf/host", "items", byPageNumber, func(it map[string]any, of sweepScope) (string, verdict) {
			if policy := itemString(it, "policyid"); policy != "" && of.ids[policy] {
				return itemString(it, "hostname"), leftover
			}
			return itemString(it, "hostname"), otherUse
		}},
	}},
	{name: "address groups", key: "address_groups", lists: []leftoverListing{
		{"address_groups", "elb", "/v3/{p}/elb/ipgroups", "ipgroups", byMarker, leftoverByName},
	}},
}

// otherVolumes are the disks that carry the deployment's name; those of the
// storage driver are sweptKind.
const otherVolumes = "other volumes"

// lastReading reads every kind of lastKinds and the buckets, and writes into out
// which were read, which were not and why, and what of the deployment stands.
// After it NotEmpty is set when anything stands or any kind of the whole wipe
// was not read, and the wipe is verified only when neither is so.
func lastReading(ctx context.Context, client *http.Client, hw hwCreds, region string, scope deploymentScope, progress func(msg string), out *providers.WipeResult) {
	hw.Region = region
	of := sweepScope{deploymentScope: scope}
	judge := func(name, key string, left []string, err error) {
		if errors.Is(err, errNotOffered) {
			out.KindsNotOffered = append(out.KindsNotOffered, name)
			err = nil
		} else if err != nil {
			out.KindsNotRead = append(out.KindsNotRead, name)
			out.Errors = append(out.Errors, "the wipe is not verified, "+name+" could not be listed: "+err.Error())
		} else {
			out.KindsRead = append(out.KindsRead, name)
		}
		if name == otherVolumes && (err != nil || len(left) > 0) {
			out.DisksLeft = true
		}
		if len(left) == 0 {
			return
		}
		sort.Strings(left)
		if out.ResidualOrphans == nil {
			out.ResidualOrphans = map[string][]string{}
		}
		out.ResidualOrphans[key] = append(out.ResidualOrphans[key], left...)
		out.Errors = append(out.Errors, name+" of the deployment still stand: "+strings.Join(left, ", "))
	}
	for _, k := range lastKinds {
		lists := k.lists
		if k.listed != "" {
			lists = []leftoverListing{listingOf(k.listed)}
			lists[0].pick = leftoverByName
		}
		left, absent, err := readLists(ctx, client, hw, lists, of)
		if err == nil && len(absent) == len(lists) {
			err = errNotOffered
		} else {
			out.KindsNotOffered = append(out.KindsNotOffered, absent...)
		}
		judge(k.name, k.key, left, err)
	}
	buckets, err := listBuckets(ctx, client.Transport, hw, region)
	var left []string
	for _, b := range buckets {
		if name, v := leftoverByName(b, of); v == leftover {
			left = append(left, name)
		}
	}
	judge("buckets", "s3_buckets", left, err)

	out.NotEmpty = out.NotEmpty || len(out.KindsNotRead) > 0 || len(out.ResidualOrphans) > 0
	out.VerifiedZeroOrphans = out.VerifiedZeroOrphans && !out.NotEmpty
	progress(fmt.Sprintf("last reading: %d kind(s) read, %d not read, %d not offered by this cloud, %d kind(s) with something of the deployment left",
		len(out.KindsRead), len(out.KindsNotRead), len(out.KindsNotOffered), len(out.ResidualOrphans)))
}

// readLists reads lists to their end and returns what of the deployment they
// hold, and which of them the cloud does not offer. The lists that answered count
// also when another one failed.
func readLists(ctx context.Context, client *http.Client, hw hwCreds, lists []leftoverListing, of sweepScope) (left, absent []string, failed error) {
	of.ids = map[string]bool{}
	for _, l := range lists {
		items, note, err := listItems(ctx, client, hw, l)
		if err != nil {
			failed = err
			continue
		}
		if note != "" {
			absent = append(absent, strings.ReplaceAll(l.kind, "_", " "))
		}
		for _, it := range items {
			if name, v := l.pick(it, of); v == leftover {
				left = append(left, name)
				of.ids[itemString(it, "id")] = true
			}
		}
	}
	return left, absent, failed
}
