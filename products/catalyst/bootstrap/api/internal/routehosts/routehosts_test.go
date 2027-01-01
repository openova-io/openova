package routehosts

import (
	"reflect"
	"strings"
	"testing"
)

// SEC-648: under the console host of an Organization only the platform serves
// pages, so a parameter that names it is refused at every door before anything
// is written.
func TestRefusal(t *testing.T) {
	const console = "console.acme.example.test"
	host := func(h string) map[string]interface{} {
		return map[string]interface{}{"gateway": map[string]interface{}{"host": h}}
	}
	list := func(hosts ...interface{}) map[string]interface{} {
		return map[string]interface{}{"httpRoute": map[string]interface{}{"hostnames": hosts}}
	}
	for name, c := range map[string]struct {
		params  map[string]interface{}
		console string
		want    string // a part of the message; "" when the parameters are fine
	}{
		"own host":                      {host("shop.acme.example.test"), console, ""},
		"own domain":                    {host("shop.example.org"), console, ""},
		"no parameters":                 {nil, console, ""},
		"no host given":                 {host(""), console, ""},
		"console host":                  {host("console.acme.example.test"), console, "gateway.host"},
		"console host, other case, dot": {host(" Console.Acme.example.test. "), console, "console"},
		"console host, no registration": {host("console.acme.example.test"), "", "console"},
		"console of another":            {host("console.beta.example.test"), console, "console"},
		"wildcard of the console":       {host("*.console.acme.example.test"), console, "console"},
		"second entry of a list":        {list("shop.acme.example.test", "console.acme.example.test"), console, "httpRoute.hostnames[1]"},
		"wildcard of the zone":          {list("*.acme.example.test"), console, "wildcard"},
		"wildcard above the zone":       {list("*.example.test"), console, "wildcard"},
		"every host":                    {list("*"), console, "wildcard"},
		"wildcard below the zone":       {list("*.shop.acme.example.test"), console, "wildcard"},
		"wildcard, no registration":     {list("*.shop.acme.example.test"), "", "wildcard"},
		"a host the chart only announces": {map[string]interface{}{"organization": map[string]interface{}{"tenantHost": console},
			"openovaMCP": map[string]interface{}{"tenantHost": console}}, console, ""},
		"a name that only begins like it": {host("consoles.acme.example.test"), console, ""},
	} {
		got := Refusal(c.params, Owners{ConsoleHost: c.console})
		if (got == "") != (c.want == "") || !strings.Contains(got, c.want) {
			t.Errorf("%s: %q, want a message with %q", name, got, c.want)
		}
	}
}

// The mail chart hears "free-subdomain" only for a zone <slug>.<parent> of a
// registered parent, and never over what the caller typed.
func TestStateMailDomain(t *testing.T) {
	type m = map[string]interface{}
	free := m{"mode": "free-subdomain"}
	for _, c := range []struct {
		what, console string
		in, want      m
	}{
		{"pool parent", "console.acme.homes.example", nil, m{"domain": free}},
		{"the installation as parent", "console.acme.cloud.example", m{"x": 1}, m{"x": 1, "domain": free}},
		{"other domain values stay", "console.acme.homes.example", m{"domain": m{"dkimSelector": "s"}}, m{"domain": m{"dkimSelector": "s", "mode": "free-subdomain"}}},
		{"own domain", "console.acme.example", nil, nil},
		{"own domain below a name", "console.mail.acme.example", nil, nil},
		{"the installation itself", "console.cloud.example", nil, nil},
		{"two labels below the parent", "console.a.b.homes.example", nil, nil},
		{"no console", "", nil, nil},
		{"typed domain", "console.acme.homes.example", m{"domain": m{"primary": "acme.example"}}, m{"domain": m{"primary": "acme.example"}}},
		{"typed mode", "console.acme.homes.example", m{"domain": m{"mode": "byo"}}, m{"domain": m{"mode": "byo"}}},
		{"typed string", "console.acme.homes.example", m{"domain": "acme.example"}, m{"domain": "acme.example"}},
	} {
		o := Owners{Installation: "cloud.example", Parents: []string{"homes.example"}, ConsoleHost: c.console}
		if got := o.StateMailDomain("bp-stalwart-tenant", c.in); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: %v, want %v", c.what, got, c.want)
		}
		if got := o.StateMailDomain("bp-wordpress-tenant", c.in); !reflect.DeepEqual(got, c.in) {
			t.Errorf("%s: another Blueprint's parameters became %v", c.what, got)
		}
	}
}
