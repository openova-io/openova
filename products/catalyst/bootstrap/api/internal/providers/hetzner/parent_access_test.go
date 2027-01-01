package hetzner

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

const (
	parentRange = "192.0.2.10/32"
	adminRange  = "198.51.100.0/24"
	fwName      = "catalyst-sov1-omani-works-fw"
)

func inRule(port string, sources ...any) map[string]any {
	return map[string]any{"direction": "in", "protocol": "tcp", "port": port, "source_ips": sources, "destination_ips": []any{}, "description": "kept as it is"}
}

// fwCloud is a stand-in for the firewalls of one project.
type fwCloud struct {
	t      *testing.T
	name   string
	rules  []map[string]any
	status int  // of the list, 0: 200
	refuse int  // the status of set_rules, 0: 201
	keeps  bool // it takes set_rules and changes nothing
	sets   int
}

func (f *fwCloud) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer "+fakeToken {
		f.t.Errorf("a request without the token: %s %s", r.Method, r.URL)
	}
	switch r.Method + " " + r.URL.RequestURI() {
	case "GET /firewalls?name=" + fwName:
		if f.status != 0 {
			w.WriteHeader(f.status)
			return
		}
		list := []map[string]any{}
		if f.name == fwName {
			list = append(list, map[string]any{"id": 7, "name": f.name, "rules": f.rules})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"firewalls": list})
	case "POST /firewalls/7/actions/set_rules":
		f.sets++
		if f.refuse != 0 {
			w.WriteHeader(f.refuse)
			return
		}
		var in struct {
			Rules []map[string]any `json:"rules"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			f.t.Errorf("set_rules: %v", err)
		}
		if !f.keeps {
			f.rules = in.Rules
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"actions":[]}`))
	default:
		f.t.Errorf("unexpected %s %s", r.Method, r.URL.RequestURI())
	}
}

func (f *fwCloud) serve(t *testing.T) *Provider {
	f.t = t
	s := httptest.NewServer(f)
	t.Cleanup(s.Close)
	p := New()
	p.api, p.client = s.URL, s.Client()
	return p
}

func accessIn() providers.ParentAccessInput {
	return providers.ParentAccessInput{Creds: fakeCreds, DeploymentID: dep1, SovereignFQDN: sov1,
		Regions: []providers.ParentAccessRegion{{Code: "a", CloudRegion: "fsn1"}}, Sources: []string{parentRange}}
}

// The parent's range leaves the rule of the API port. The sovereign-admin's
// range and every other rule go back to the cloud as they were read; a rule
// without a range left is dropped.
func TestParentAccessIsClosedAndReadAsClosed(t *testing.T) {
	icmp := map[string]any{"direction": "in", "protocol": "icmp", "port": nil, "source_ips": []any{"0.0.0.0/0"}, "destination_ips": []any{}, "description": nil}
	web := inRule("443", "0.0.0.0/0", "::/0")
	for name, c := range map[string]struct {
		api  map[string]any
		want []map[string]any
	}{
		"beside the sovereign-admin": {inRule("6443", adminRange, parentRange), []map[string]any{web, inRule("6443", adminRange), icmp}},
		"alone":                      {inRule("6443", parentRange), []map[string]any{web, icmp}},
	} {
		f := &fwCloud{name: fwName, rules: []map[string]any{web, c.api, icmp}}
		p := f.serve(t)
		if open, err := p.OpenParentAccess(context.Background(), accessIn()); err != nil || len(open) != 1 || !strings.Contains(open[0], fwName+" lets "+parentRange) {
			t.Fatalf("%s: open %q, %v", name, open, err)
		}
		for range 2 {
			if err := p.CloseParentAccess(context.Background(), accessIn()); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
		}
		if f.sets != 1 || !reflect.DeepEqual(f.rules, c.want) {
			t.Errorf("%s: after %d calls the rules are %v, want %v", name, f.sets, f.rules, c.want)
		}
		if open, err := p.OpenParentAccess(context.Background(), accessIn()); err != nil || len(open) != 0 {
			t.Errorf("%s: after the close: open %q, %v", name, open, err)
		}
	}
}

// A rule that opens more than the API port is reported and never changed, and
// a rule the cloud keeps is read as open.
func TestParentAccessThatStaysOpenIsNamed(t *testing.T) {
	for port, keeps := range map[string]bool{"any": false, "6000-7000": false, "6443": true} {
		f := &fwCloud{name: fwName, rules: []map[string]any{inRule(port, parentRange)}, keeps: keeps}
		p := f.serve(t)
		if err := p.CloseParentAccess(context.Background(), accessIn()); err != nil {
			t.Errorf("%s: %v", port, err)
		}
		if open, err := p.OpenParentAccess(context.Background(), accessIn()); err != nil || len(open) != 1 {
			t.Errorf("%s: open %q, %v", port, open, err)
		}
		if (f.sets > 0) != keeps {
			t.Errorf("%s: %d changes", port, f.sets)
		}
	}
}

// Without an answer that can be judged, nothing is read as closed.
func TestParentAccessNotKnownIsAnError(t *testing.T) {
	for name, f := range map[string]*fwCloud{
		"the list is refused":          {name: fwName, status: 403},
		"no such firewall":             {name: "another"},
		"a firewall without its rules": {name: fwName},
		"a port no one can read":       {name: fwName, rules: []map[string]any{inRule("x", parentRange)}},
		"a rule without a source":      {name: fwName, rules: []map[string]any{{"direction": "in", "protocol": "tcp", "port": "6443"}}},
	} {
		p := f.serve(t)
		if open, err := p.OpenParentAccess(context.Background(), accessIn()); err == nil || open != nil {
			t.Errorf("%s: read as %q", name, open)
		} else if strings.Contains(err.Error(), fakeToken) {
			t.Errorf("%s: the error holds the token", name)
		}
	}
	f := &fwCloud{name: fwName, rules: []map[string]any{inRule("6443", parentRange)}, refuse: 409}
	p := f.serve(t)
	if err := p.CloseParentAccess(context.Background(), accessIn()); err == nil || !strings.Contains(err.Error(), fwName) {
		t.Errorf("a change that is refused: %v", err)
	}
	for name, change := range map[string]func(*providers.ParentAccessInput){
		"no token": func(in *providers.ParentAccessInput) { in.Creds = providers.ProviderCreds{} },
		"no name":  func(in *providers.ParentAccessInput) { in.SovereignFQDN = "" },
		"no range": func(in *providers.ParentAccessInput) { in.Sources = nil },
	} {
		in := accessIn()
		change(&in)
		if err := p.CloseParentAccess(context.Background(), in); err == nil {
			t.Errorf("%s: closed without an error", name)
		}
	}
}
