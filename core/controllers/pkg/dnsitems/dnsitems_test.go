package dnsitems

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// A list Render wrote is read back whole, an empty one too, and says so.
func TestRenderedItemsAreReadBack(t *testing.T) {
	for _, items := range [][]Item{{}, {{Hostname: "shop.acme.example.org", Organization: "acme", Door: "console", Regions: []string{"a", "b"}, TTL: 60, ProbePort: 443}}} {
		raw, err := Render(items)
		if err != nil {
			t.Fatal(err)
		}
		got, counted, err := Parse(string(raw))
		if err != nil || !counted || !reflect.DeepEqual(got, items) {
			t.Errorf("%s read back as %v, counted %v, %v", raw, got, counted, err)
		}
	}
}

// Values without a list, or with another number of items than was written, are
// an error; a list written before the count existed is read as such.
func TestParseTellsAnEmptyListFromAMissingOne(t *testing.T) {
	const one = "[{hostname: a.example.org, regions: [a, b]}]"
	for raw, want := range map[string]struct {
		items   int
		counted bool
		err     string
	}{
		"":                                     {err: "missing"},
		"null":                                 {err: "missing"},
		"{}":                                   {err: "missing"},
		"geoFailover: null":                    {err: "missing"},
		"geoFailover: {}":                      {err: "missing"},
		"geoFailover: {records: null}":         {err: "missing"},
		"geoFailover: {count: 0}":              {err: "missing"},
		"geoFailover: {count: 2, records: []}": {err: "count says 2"},
		"geoFailover: {count: 0, records: " + one + "}": {err: "count says 0"},
		"geoFailover: [":                                {err: "yaml"},
		"geoFailover: {count: 0, records: []}":          {counted: true},
		"geoFailover: {count: 1, records: " + one + "}": {items: 1, counted: true},
		"geoFailover: {records: []}":                    {},
		"geoFailover: {records: " + one + "}":           {items: 1},
	} {
		items, counted, err := Parse(raw)
		if want.err != "" {
			if err == nil || !strings.Contains(err.Error(), want.err) || items != nil {
				t.Errorf("%q: items %v, error %v; want an error with %q", raw, items, err, want.err)
			}
			continue
		}
		if err != nil || len(items) != want.items || counted != want.counted {
			t.Errorf("%q: %d items, counted %v, %v", raw, len(items), counted, err)
		}
	}
}

// The hook of bp-powerdns marks its records with the words this package names.
func TestTheHookWritesTheSameMark(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "platform", "powerdns", "chart", "templates", "zone-bootstrap-job.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"content" "`+OwnerMark+`" "account"`) {
		t.Error("the hook does not write OwnerMark as the content of its comment")
	}
}
