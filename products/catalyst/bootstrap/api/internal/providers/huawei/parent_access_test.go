package huawei

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

const parentRange = "192.0.2.10/32"

type fakeGroupRule map[string]any

func ingress(id, cidr string, low, high int) fakeGroupRule {
	return fakeGroupRule{"id": id, "direction": "ingress", "ethertype": "IPv4", "protocol": "tcp", "port_range_min": low, "port_range_max": high, "remote_ip_prefix": cidr}
}

// ruleCloud is a stand-in for the security groups of one region.
type ruleCloud struct {
	t       *testing.T
	groups  map[string][]fakeGroupRule
	status  int    // of the list, 0: 200
	body    string // in place of the list
	noRules bool   // the list carries no rules
	refuse  int    // the status of a removal, 0: 204
	keeps   bool   // it answers a removal and changes nothing
	removed []string
}

func (f *ruleCloud) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !strings.HasPrefix(r.Header.Get("Authorization"), hwAlgorithm) {
		f.t.Errorf("a request without a signature: %s %s", r.Method, r.URL.Path)
	}
	if id, ok := strings.CutPrefix(r.URL.Path, "/v1/proj-1/security-group-rules/"); ok && r.Method == http.MethodDelete {
		f.removed = append(f.removed, id)
		if f.refuse != 0 {
			w.WriteHeader(f.refuse)
			return
		}
		for n, rules := range f.groups {
			if !f.keeps {
				f.groups[n] = slices.DeleteFunc(rules, func(g fakeGroupRule) bool { return g["id"] == id })
			}
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodGet || r.URL.Path != "/v1/proj-1/security-groups" {
		f.t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
	}
	if f.status != 0 {
		w.WriteHeader(f.status)
	}
	if f.body != "" {
		_, _ = w.Write([]byte(f.body))
		return
	}
	list := []map[string]any{}
	for n, rules := range f.groups {
		g := map[string]any{"id": "id-" + n, "name": n}
		if !f.noRules {
			g["security_group_rules"] = append([]fakeGroupRule{}, rules...)
		}
		list = append(list, g)
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"security_groups": list})
}

func (f *ruleCloud) serve(t *testing.T) *Provider {
	f.t = t
	srv := httptest.NewTLSServer(f)
	orig := endpointFor
	endpointFor = func(service, region, domain string) string {
		if service != "vpc" || region != "region-1" || domain != "cloud.test" {
			t.Errorf("endpoint of %s %s %s", service, region, domain)
		}
		return srv.URL
	}
	t.Cleanup(func() { endpointFor = orig; srv.Close() })
	return New()
}

const groupPrefix = "catalyst-t1-omani-works-01234567-"

func accessIn() providers.ParentAccessInput {
	return providers.ParentAccessInput{Creds: probeCreds(), DeploymentID: "0123456789abcdef", SovereignFQDN: "t1.omani.works",
		Regions: []providers.ParentAccessRegion{{Code: "a", CloudRegion: "region-1"}, {Code: "b", CloudRegion: "region-1"}},
		Sources: []string{parentRange}}
}

func parentCloud() *ruleCloud {
	egress := ingress("egress", parentRange, 6443, 6443)
	egress["direction"] = "egress"
	udp := ingress("udp", parentRange, 6443, 6443)
	udp["protocol"] = "udp"
	return &ruleCloud{groups: map[string][]fakeGroupRule{
		groupPrefix + "a-sg":      {ingress("a-parent", parentRange, 6443, 6443), ingress("a-admin", "198.51.100.0/24", 6443, 6443), ingress("a-ssh", parentRange, 22, 22), egress, udp},
		groupPrefix + "b-sg":      {ingress("b-parent", parentRange, 6443, 6443)},
		groupPrefix + "a-edge-sg": {ingress("edge", "0.0.0.0/0", 443, 443)},
		"another-group":           {ingress("another", parentRange, 6443, 6443)},
	}}
}

// The access of the parent is closed in the group of every region and nothing
// else changes.
func TestParentAccessIsClosedAndReadAsClosed(t *testing.T) {
	f := parentCloud()
	p := f.serve(t)
	open, err := p.OpenParentAccess(context.Background(), accessIn())
	if err != nil || len(open) != 2 || !strings.Contains(open[0], groupPrefix+"a-sg in region-1 lets "+parentRange) {
		t.Fatalf("open %q, %v", open, err)
	}
	for range 2 {
		if err := p.CloseParentAccess(context.Background(), accessIn()); err != nil {
			t.Fatal(err)
		}
	}
	if !slices.Equal(f.removed, []string{"a-parent", "b-parent"}) {
		t.Errorf("removed %q", f.removed)
	}
	if open, err := p.OpenParentAccess(context.Background(), accessIn()); err != nil || len(open) != 0 {
		t.Errorf("after the close: open %q, %v", open, err)
	}
}

// A rule that opens more than the API port is reported and never removed, and
// a rule the cloud keeps is read as open.
func TestParentAccessThatStaysOpenIsNamed(t *testing.T) {
	every := ingress("every", parentRange, 0, 0)
	for _, k := range []string{"protocol", "port_range_min", "port_range_max"} {
		every[k] = nil
	}
	for name, c := range map[string]struct {
		rule  fakeGroupRule
		keeps bool
	}{
		"every protocol": {every, false},
		"a wide range":   {ingress("wide", parentRange, 1, 65535), false},
		"kept":           {ingress("kept", parentRange, 6443, 6443), true},
	} {
		t.Run(name, func(t *testing.T) {
			f := parentCloud()
			f.keeps = c.keeps
			f.groups[groupPrefix+"a-sg"] = []fakeGroupRule{c.rule}
			p, in := f.serve(t), accessIn()
			in.Regions = in.Regions[:1]
			if err := p.CloseParentAccess(context.Background(), in); err != nil {
				t.Fatal(err)
			}
			if open, err := p.OpenParentAccess(context.Background(), in); err != nil || len(open) != 1 {
				t.Errorf("open %q, %v", open, err)
			}
			if (len(f.removed) > 0) != c.keeps {
				t.Errorf("removals %q", f.removed)
			}
		})
	}
}

// Without an answer that can be judged, nothing is read as closed.
func TestParentAccessNotKnownIsAnError(t *testing.T) {
	for name, change := range map[string]func(*ruleCloud, *providers.ParentAccessInput){
		"the list is refused":       func(f *ruleCloud, _ *providers.ParentAccessInput) { f.status = 403 },
		"the list is not there":     func(f *ruleCloud, _ *providers.ParentAccessInput) { f.status = 404 },
		"not JSON":                  func(f *ruleCloud, _ *providers.ParentAccessInput) { f.body = "<html>" },
		"no list":                   func(f *ruleCloud, _ *providers.ParentAccessInput) { f.body = "{}" },
		"a group without its rules": func(f *ruleCloud, _ *providers.ParentAccessInput) { f.noRules = true },
		"a list cut short":          func(f *ruleCloud, _ *providers.ParentAccessInput) { delete(f.groups, groupPrefix+"b-sg") },
		"no deployment id":          func(_ *ruleCloud, in *providers.ParentAccessInput) { in.DeploymentID = "" },
		"a region without a name":   func(_ *ruleCloud, in *providers.ParentAccessInput) { in.Regions[0].CloudRegion = "" },
		"no source":                 func(_ *ruleCloud, in *providers.ParentAccessInput) { in.Sources = nil },
	} {
		t.Run(name, func(t *testing.T) {
			f, in := parentCloud(), accessIn()
			change(f, &in)
			p := f.serve(t)
			if open, err := p.OpenParentAccess(context.Background(), in); err == nil || open != nil {
				t.Errorf("read as %q", open)
			} else if strings.Contains(err.Error(), probeSecret) {
				t.Errorf("the error holds the secret: %v", err)
			}
			if err := p.CloseParentAccess(context.Background(), in); err == nil {
				t.Error("closed without an error")
			}
		})
	}
	t.Run("a removal", func(t *testing.T) {
		f := parentCloud()
		f.refuse = 403
		p := f.serve(t)
		if err := p.CloseParentAccess(context.Background(), accessIn()); err == nil || !strings.Contains(err.Error(), "a-sg") {
			t.Errorf("refused: %v", err)
		}
		f.refuse = 404
		if err := p.CloseParentAccess(context.Background(), accessIn()); err != nil {
			t.Errorf("gone already: %v", err)
		}
	})
}
