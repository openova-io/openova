// Package dnsitems is the contract of the DNS items (ADR-0027 R9, CTL-824)
// between their writer, the application controller, and their readers: the hook
// of bp-powerdns, which writes each item as a record, and the organization
// controller, which leaves a claimed name alone. The items are the values
// `geoFailover.records` of bp-powerdns.
//
// A list of items is only believed when it is there: Parse refuses values
// without one, and Count says how many items the writer wrote, so a list that
// was meant to be empty is told apart from one that is missing or cut short.
//
// That a name is not in the list never says that its record may go: a list that
// was made anew holds only the items its writer has seen since. The writer names
// the ones that went in `geoFailover.released`, when it takes an item out of a
// list that held it; a new list has none. The released names stand behind the
// items, so values that end early release nothing.
package dnsitems

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"

	"sigs.k8s.io/yaml"
)

// OwnerMark is the content of the comment every record set of an Organization
// carries in the zone; the account of the comment is Mark of its name.
// The hook of bp-powerdns writes the same words
// (platform/powerdns/chart/templates/zone-bootstrap-job.yaml).
const OwnerMark = "written by the platform for the Organization named in account"

// markLength is the length of the column that holds the account of a comment
// (comments.account, platform/powerdns/chart/templates/cnpg-cluster.yaml).
const markLength = 40

// Mark is what stands for the Organization org as the account of OwnerMark: its
// name, or, for a name longer than the column, its beginning and a digest of the
// whole name, always the same for one name.
func Mark(org string) string {
	if len(org) <= markLength {
		return org
	}
	digest := fmt.Sprintf("-%.6x", sha256.Sum256([]byte(org)))
	return org[:markLength-len(digest)] + digest
}

// Item is one item: the shape of bp-powerdns geoFailover.records.
type Item struct {
	Hostname string `json:"hostname"`
	// Organization is Mark of the Organization the record is written for, the
	// owner in the mark of the record.
	Organization string   `json:"organization,omitempty"`
	Door         string   `json:"door,omitempty"`
	Regions      []string `json:"regions"`
	TTL          int      `json:"ttl"`
	ProbePort    int      `json:"probePort"`
}

type values struct {
	GeoFailover struct {
		// Count is the number of Records. Files written before it existed
		// have none.
		Count    *int     `json:"count,omitempty"`
		Records  []Item   `json:"records"`
		Released []string `json:"released,omitempty"`
	} `json:"geoFailover"`
}

// List is what the values hold.
type List struct {
	Items []Item
	// Released are the hostnames whose item stood in this list and was taken
	// out: the records of these, and of no other name, may go.
	Released []string
	// Counted is false for values written before Count existed.
	Counted bool
}

// Render renders the values that hold items, also when there is none, and the
// released hostnames.
func Render(items []Item, released []string) ([]byte, error) {
	var v values
	n := len(items)
	v.GeoFailover.Count = &n
	v.GeoFailover.Records = append(make([]Item, 0, n), items...)
	v.GeoFailover.Released = released
	return yaml.Marshal(v)
}

// Parse reads values Render wrote. Values without a list, a list of another
// length than its Count, and an item without a host, are an error.
func Parse(raw string) (List, error) {
	var v values
	if err := yaml.Unmarshal([]byte(raw), &v); err != nil {
		return List{}, err
	}
	g := v.GeoFailover
	if g.Records == nil {
		return List{}, errors.New("geoFailover.records is missing")
	}
	if g.Count != nil && *g.Count != len(g.Records) {
		return List{}, fmt.Errorf("geoFailover.records holds %d items, geoFailover.count says %d", len(g.Records), *g.Count)
	}
	for i, it := range g.Records {
		if strings.TrimSpace(it.Hostname) == "" {
			return List{}, fmt.Errorf("record %d of geoFailover.records names no host", i)
		}
	}
	return List{Items: g.Records, Released: g.Released, Counted: g.Count != nil}, nil
}
