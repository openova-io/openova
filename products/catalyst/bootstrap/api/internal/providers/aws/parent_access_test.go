package aws

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

// fakeRule is one incoming rule of the stand-in cloud.
type fakeRule struct {
	proto    string
	from, to int
	cidr     string
}

type fakeGroup struct {
	region, id, deployment string
	rules                  []fakeRule
}

// groupCloud is a stand-in for the EC2 API of several regions. It lists every
// group of the region, one on a page, whatever the filter says.
type groupCloud struct {
	t       *testing.T
	groups  []*fakeGroup
	refuse  map[string]string // an action and the code it is refused with
	keeps   bool              // it answers a removal and changes nothing
	page    string            // a body in place of every listing
	removed []string
}

func (f *groupCloud) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	region := strings.Trim(r.URL.Path, "/")
	q := r.URL.Query()
	action := q.Get("Action")
	if code := f.refuse[action]; code != "" {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = fmt.Fprintf(w, "<Response><Errors><Error><Code>%s</Code></Error></Errors></Response>", code)
		return
	}
	switch action {
	case "DescribeSecurityGroups":
		if f.page != "" {
			_, _ = fmt.Fprint(w, f.page)
			return
		}
		if got := q.Get("Filter.1.Name") + "=" + q.Get("Filter.1.Value.1"); got != "tag:plat/deployment=dep-1" {
			f.t.Errorf("the list is asked with the filter %s", got)
		}
		var here []*fakeGroup
		for _, g := range f.groups {
			if g.region == region {
				here = append(here, g)
			}
		}
		at := len(q.Get("NextToken"))
		_, _ = fmt.Fprint(w, "<DescribeSecurityGroupsResponse><securityGroupInfo>")
		if at < len(here) {
			g := here[at]
			_, _ = fmt.Fprintf(w, "<item><groupId>%s</groupId><tagSet><item><key>plat/deployment</key><value>%s</value></item></tagSet><ipPermissions>", g.id, g.deployment)
			for _, p := range g.rules {
				ports := fmt.Sprintf("<fromPort>%d</fromPort><toPort>%d</toPort>", p.from, p.to)
				if p.proto == "-1" {
					ports = ""
				}
				_, _ = fmt.Fprintf(w, "<item><ipProtocol>%s</ipProtocol>%s<ipRanges><item><cidrIp>%s</cidrIp></item></ipRanges></item>", p.proto, ports, p.cidr)
			}
			_, _ = fmt.Fprint(w, "</ipPermissions></item>")
		}
		_, _ = fmt.Fprint(w, "</securityGroupInfo>")
		if at+1 < len(here) {
			_, _ = fmt.Fprintf(w, "<nextToken>%s</nextToken>", strings.Repeat("n", at+1))
		}
		_, _ = fmt.Fprint(w, "</DescribeSecurityGroupsResponse>")
	case "RevokeSecurityGroupIngress":
		if q.Get("IpPermissions.1.IpProtocol") != "tcp" || q.Get("IpPermissions.1.FromPort") != "6443" || q.Get("IpPermissions.1.ToPort") != "6443" {
			f.t.Errorf("a removal of %v", q)
		}
		cidr := q.Get("IpPermissions.1.IpRanges.1.CidrIp")
		f.removed = append(f.removed, region+"/"+q.Get("GroupId")+" "+cidr)
		for _, g := range f.groups {
			if g.region == region && g.id == q.Get("GroupId") && !f.keeps {
				g.rules = slices.DeleteFunc(g.rules, func(p fakeRule) bool { return p == fakeRule{"tcp", 6443, 6443, cidr} })
			}
		}
		_, _ = fmt.Fprint(w, "<RevokeSecurityGroupIngressResponse><return>true</return></RevokeSecurityGroupIngressResponse>")
	default:
		f.t.Errorf("unexpected action %q", action)
	}
}

func (f *groupCloud) serve(t *testing.T) *Provider {
	f.t = t
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	p := New()
	p.client, p.ec2 = srv.Client(), func(region string) string { return srv.URL + "/" + region }
	return p
}

const parentRange = "192.0.2.10/32"

func accessIn() providers.ParentAccessInput {
	return providers.ParentAccessInput{Creds: fixtureCreds(), DeploymentID: "dep-1", SovereignFQDN: "t1.omani.works",
		Regions: []providers.ParentAccessRegion{{Code: "a", CloudRegion: "eu-west-1"}, {Code: "b", CloudRegion: "eu-central-1"}},
		Sources: []string{parentRange}}
}

func parentCloud() *groupCloud {
	api := fakeRule{"tcp", 6443, 6443, parentRange}
	admin := fakeRule{"tcp", 6443, 6443, "198.51.100.0/24"}
	return &groupCloud{groups: []*fakeGroup{
		{"eu-west-1", "sg-edge", "dep-1", []fakeRule{{"tcp", 443, 443, "0.0.0.0/0"}}},
		{"eu-west-1", "sg-1", "dep-1", []fakeRule{api, admin, {"tcp", 22, 22, parentRange}}},
		{"eu-west-1", "sg-other", "dep-2", []fakeRule{api}},
		{"eu-central-1", "sg-2", "dep-1", []fakeRule{admin, api}},
	}}
}

// The access of the parent is closed in every region, on every page, and
// nothing else changes: not the sovereign-admin's range, not another port, not
// another deployment's group.
func TestParentAccessIsClosedAndReadAsClosed(t *testing.T) {
	f := parentCloud()
	p := f.serve(t)
	open, err := p.OpenParentAccess(context.Background(), accessIn())
	if err != nil || len(open) != 2 || !strings.Contains(open[0], "sg-1 in eu-west-1 lets "+parentRange) || !strings.Contains(open[1], "sg-2 in eu-central-1") {
		t.Fatalf("open %q, %v", open, err)
	}
	for range 2 { // a repeat finds nothing to do
		if err := p.CloseParentAccess(context.Background(), accessIn()); err != nil {
			t.Fatal(err)
		}
	}
	if want := []string{"eu-west-1/sg-1 " + parentRange, "eu-central-1/sg-2 " + parentRange}; !slices.Equal(f.removed, want) {
		t.Errorf("removed %q, want %q", f.removed, want)
	}
	if len(f.groups[1].rules) != 2 || len(f.groups[2].rules) != 1 || len(f.groups[3].rules) != 1 {
		t.Errorf("another rule changed: %v %v %v", f.groups[1].rules, f.groups[2].rules, f.groups[3].rules)
	}
	if open, err := p.OpenParentAccess(context.Background(), accessIn()); err != nil || len(open) != 0 {
		t.Errorf("after the close: open %q, %v", open, err)
	}
}

// A rule that opens more than the API port is reported and never removed, and
// a cloud that takes the call and keeps the rule is read as open.
func TestParentAccessThatStaysOpenIsNamed(t *testing.T) {
	for name, f := range map[string]*groupCloud{
		"every protocol": {groups: []*fakeGroup{{"eu-west-1", "sg-1", "dep-1", []fakeRule{{"-1", 0, 0, parentRange}}}}},
		"a wide range":   {groups: []*fakeGroup{{"eu-west-1", "sg-1", "dep-1", []fakeRule{{"tcp", 1, 65535, parentRange}}}}},
		"kept":           {keeps: true, groups: []*fakeGroup{{"eu-west-1", "sg-1", "dep-1", []fakeRule{{"tcp", 6443, 6443, parentRange}}}}},
	} {
		p, in := f.serve(t), accessIn()
		in.Regions = in.Regions[:1]
		if err := p.CloseParentAccess(context.Background(), in); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if open, err := p.OpenParentAccess(context.Background(), in); err != nil || len(open) != 1 {
			t.Errorf("%s: open %q, %v", name, open, err)
		}
		if (len(f.removed) > 0) != f.keeps {
			t.Errorf("%s: removals %q", name, f.removed)
		}
	}
}

// Without an answer that can be judged, nothing is read as closed.
func TestParentAccessNotKnownIsAnError(t *testing.T) {
	for name, change := range map[string]func(*groupCloud, *providers.ParentAccessInput){
		"the list is refused": func(f *groupCloud, _ *providers.ParentAccessInput) {
			f.refuse = map[string]string{"DescribeSecurityGroups": "UnauthorizedOperation"}
		},
		"a region lists none":        func(f *groupCloud, _ *providers.ParentAccessInput) { f.groups = f.groups[:3] },
		"an answer of another shape": func(f *groupCloud, _ *providers.ParentAccessInput) { f.page = "<html/>" },
		"an empty answer":            func(f *groupCloud, _ *providers.ParentAccessInput) { f.page = " " },
		"a region without a name":    func(_ *groupCloud, in *providers.ParentAccessInput) { in.Regions[1].CloudRegion = "" },
		"no deployment id":           func(_ *groupCloud, in *providers.ParentAccessInput) { in.DeploymentID = "" },
		"no source":                  func(_ *groupCloud, in *providers.ParentAccessInput) { in.Sources = nil },
	} {
		f, in := parentCloud(), accessIn()
		change(f, &in)
		p := f.serve(t)
		if open, err := p.OpenParentAccess(context.Background(), in); err == nil || open != nil {
			t.Errorf("%s: read as %q", name, open)
		} else if strings.Contains(err.Error(), "fixture-access") {
			t.Errorf("%s: the error holds the key: %v", name, err)
		}
		if err := p.CloseParentAccess(context.Background(), in); err == nil {
			t.Errorf("%s: closed without an error", name)
		}
	}
	f := parentCloud()
	f.refuse = map[string]string{"RevokeSecurityGroupIngress": "UnauthorizedOperation"}
	if err := f.serve(t).CloseParentAccess(context.Background(), accessIn()); err == nil || !strings.Contains(err.Error(), "sg-1 in eu-west-1") {
		t.Errorf("a removal that is refused: %v", err)
	}
	f.refuse = map[string]string{"RevokeSecurityGroupIngress": ruleGoneCode}
	if err := f.serve(t).CloseParentAccess(context.Background(), accessIn()); err != nil {
		t.Errorf("a rule that is gone already: %v", err)
	}
}
