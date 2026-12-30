// Package dnsitems is the contract of the DNS items (ADR-0027 R9, CTL-824)
// between their writer, the application controller, and their readers: the hook
// of bp-powerdns, which writes each item as a record, and the organization
// controller, which leaves a claimed name alone. The items are the values
// `geoFailover.records` of bp-powerdns.
//
// A list of items is only believed when it is there: Parse refuses values
// without one, and Count says how many items the writer wrote, so a list that
// was meant to be empty is told apart from one that is missing or cut short.
package dnsitems

import (
	"errors"
	"fmt"

	"sigs.k8s.io/yaml"
)

// OwnerMark is the content of the comment every record set of an Organization
// carries in the zone; the account of the comment is the Organization's name.
// The hook of bp-powerdns writes the same words
// (platform/powerdns/chart/templates/zone-bootstrap-job.yaml).
const OwnerMark = "written by the platform for the Organization named in account"

// Item is one item: the shape of bp-powerdns geoFailover.records.
type Item struct {
	Hostname string `json:"hostname"`
	// Organization is the name of the Organization the record is written for,
	// the owner in the mark of the record.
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
		Count   *int   `json:"count,omitempty"`
		Records []Item `json:"records"`
	} `json:"geoFailover"`
}

// Render renders the values that hold items, also when there is none.
func Render(items []Item) ([]byte, error) {
	var v values
	n := len(items)
	v.GeoFailover.Count = &n
	v.GeoFailover.Records = append(make([]Item, 0, n), items...)
	return yaml.Marshal(v)
}

// Parse reads values Render wrote. counted is false for values written before
// Count existed. Values without a list, and a list of another length than its
// Count, are an error.
func Parse(raw string) (items []Item, counted bool, err error) {
	var v values
	if err := yaml.Unmarshal([]byte(raw), &v); err != nil {
		return nil, false, err
	}
	g := v.GeoFailover
	if g.Records == nil {
		return nil, false, errors.New("geoFailover.records is missing")
	}
	if g.Count != nil && *g.Count != len(g.Records) {
		return nil, false, fmt.Errorf("geoFailover.records holds %d items, geoFailover.count says %d", len(g.Records), *g.Count)
	}
	return g.Records, g.Count != nil, nil
}
