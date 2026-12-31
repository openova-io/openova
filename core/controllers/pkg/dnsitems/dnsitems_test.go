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
		for _, released := range [][]string{nil, {"old.acme.example.org"}} {
			raw, err := Render(items, released)
			if err != nil {
				t.Fatal(err)
			}
			got, err := Parse(string(raw))
			if want := (List{Items: items, Released: released, Counted: true}); err != nil || !reflect.DeepEqual(got, want) {
				t.Errorf("%s read back as %+v, %v", raw, got, err)
			}
		}
	}
}

// Values that end early release no name before their items are whole.
func TestValuesThatEndEarlyReleaseNothingBeforeTheItemsAreWhole(t *testing.T) {
	items := []Item{{Hostname: "a.acme.example.org", Regions: []string{"a", "b"}}, {Hostname: "b.acme.example.org", Regions: []string{"a", "b"}}}
	raw, err := Render(items, []string{"old.acme.example.org"})
	if err != nil {
		t.Fatal(err)
	}
	for i := range raw {
		if got, err := Parse(string(raw[:i])); err == nil && len(got.Released) > 0 && !reflect.DeepEqual(got.Items, items) {
			t.Fatalf("%d bytes read as %+v", i, got)
		}
	}
}

// Mark fits the column of the zone's database, is the name where that fits, and
// differs for two names with the same beginning.
func TestMark(t *testing.T) {
	forty := strings.Repeat("a", 40)
	if got := Mark(forty); got != forty {
		t.Errorf("Mark of 40 characters = %q", got)
	}
	one, two := Mark(forty+"-one"), Mark(forty+"-two")
	if len(one) != 40 || len(two) != 40 || one == two || one != Mark(forty+"-one") || !strings.HasPrefix(one, "aaaa") {
		t.Errorf("Mark = %q and %q", one, two)
	}
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "platform", "powerdns", "chart", "templates", "cnpg-cluster.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(strings.Fields(string(raw)), " "), "account VARCHAR(40) DEFAULT NULL, comment ") {
		t.Error("comments.account is no longer VARCHAR(40)")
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
		"geoFailover: {count: 0, records: " + one + "}":       {err: "count says 0"},
		"geoFailover: {count: 1, records: [{hostname: ' '}]}": {err: "names no host"},
		"geoFailover: [":                                {err: "yaml"},
		"geoFailover: {count: 0, records: []}":          {counted: true},
		"geoFailover: {count: 1, records: " + one + "}": {items: 1, counted: true},
		"geoFailover: {records: []}":                    {},
		"geoFailover: {records: " + one + "}":           {items: 1},
	} {
		got, err := Parse(raw)
		if want.err != "" {
			if err == nil || !strings.Contains(err.Error(), want.err) || got.Items != nil {
				t.Errorf("%q: %+v, error %v; want an error with %q", raw, got, err, want.err)
			}
			continue
		}
		if err != nil || len(got.Items) != want.items || got.Counted != want.counted {
			t.Errorf("%q: %+v, %v", raw, got, err)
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
