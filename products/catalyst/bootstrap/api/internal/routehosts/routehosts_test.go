package routehosts

import (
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
