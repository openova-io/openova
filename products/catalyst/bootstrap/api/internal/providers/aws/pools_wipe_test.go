package aws

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

type poolMember struct {
	id, group, deployment string
	state                 string // empty: running
	stuck                 bool   // it never ends
}

type poolGroup struct {
	name, deployment string
	size             int
	deleting         bool
}

// liveCloud is a stand-in cloud of one region with machines, scaling groups,
// launch templates and the policies of the control plane's role. While a machine
// of the control plane runs, a group that is gone is made again; a group that
// is not being deleted starts a machine for each one that ends.
type liveCloud struct {
	t         *testing.T
	machines  []*poolMember
	groups    []*poolGroup
	templates map[string]string // id: deployment
	policies  []string
	remake    *poolGroup // the group the installation makes again
	refuse    map[string]string
	pageLoop  bool // a list of groups that never ends
	started   int
	destroyed bool
	log       []string
}

// pass is the time between two looks of the wipe.
func (f *liveCloud) pass() {
	for _, m := range f.machines {
		if m.state == "shutting-down" && !m.stuck {
			m.state = "terminated"
		}
	}
	for _, g := range f.groups {
		members := 0
		for _, m := range f.machines {
			if m.group == g.name && m.state == "" {
				members++
			}
		}
		for ; !g.deleting && members < g.size; members++ {
			f.started++
			f.machines = append(f.machines, &poolMember{id: fmt.Sprintf("i-new-%d", f.started), group: g.name, deployment: g.deployment})
		}
	}
	f.groups = slices.DeleteFunc(f.groups, func(g *poolGroup) bool {
		return g.deleting && !slices.ContainsFunc(f.machines, func(m *poolMember) bool { return m.group == g.name && m.state != "terminated" })
	})
	runs := slices.ContainsFunc(f.machines, func(m *poolMember) bool {
		return m.group == "" && m.deployment == sweptDeployment && m.state == ""
	})
	if g := f.remake; g != nil && runs && !slices.ContainsFunc(f.groups, func(o *poolGroup) bool { return o.name == g.name }) {
		again := *g
		f.groups = append(f.groups, &again)
	}
}

func (f *liveCloud) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		f.t.Errorf("the request cannot be read: %v", err)
	}
	action := r.Form.Get("Action")
	if code := f.refuse[action]; code != "" {
		w.WriteHeader(http.StatusForbidden)
		_, _ = fmt.Fprintf(w, "<ErrorResponse><Error><Type>Sender</Type><Code>%s</Code><Message>refused</Message></Error></ErrorResponse>", code)
		return
	}
	tag := func(deployment string) string {
		return "<item><key>" + volumeDeploymentTag + "</key><value>" + deployment + "</value></item>"
	}
	body := ""
	switch action {
	case "DescribeInstances":
		for _, m := range f.machines {
			tags := tag(m.deployment)
			if m.group != "" {
				tags += "<item><key>" + groupMember + "</key><value>" + m.group + "</value></item>"
			}
			state := m.state
			if state == "" {
				state = "running"
			}
			body += "<item><instancesSet><item><instanceId>" + m.id + "</instanceId><instanceState><name>" + state + "</name></instanceState><tagSet>" + tags + "</tagSet></item></instancesSet></item>"
		}
		body = "<reservationSet>" + body + "</reservationSet>"
	case "TerminateInstances":
		id := r.Form.Get("InstanceId.1")
		f.log = append(f.log, "end "+id)
		for _, m := range f.machines {
			if m.id == id {
				m.state = "shutting-down"
			}
		}
	case "DescribeAutoScalingGroups":
		for _, g := range f.groups {
			status := ""
			if g.deleting {
				status = "<Status>Delete in progress</Status>"
			}
			body += "<member><AutoScalingGroupName>" + g.name + "</AutoScalingGroupName>" + status + "<Tags><member><Key>" + volumeDeploymentTag + "</Key><Value>" + g.deployment + "</Value></member></Tags></member>"
		}
		body = "<DescribeAutoScalingGroupsResult><AutoScalingGroups>" + body + "</AutoScalingGroups>"
		if f.pageLoop {
			body += "<NextToken>more</NextToken>"
		}
		body += "</DescribeAutoScalingGroupsResult>"
	case "DeleteAutoScalingGroup":
		name := r.Form.Get("AutoScalingGroupName")
		f.log = append(f.log, "delete "+name)
		if r.Form.Get("ForceDelete") != "true" {
			f.t.Errorf("the group %s is deleted without its machines", name)
		}
		for _, g := range f.groups {
			if g.name == name {
				g.deleting = true
			}
		}
		for _, m := range f.machines {
			if m.group == name && m.state == "" {
				m.state = "shutting-down"
			}
		}
	case "DescribeLaunchTemplates":
		for _, id := range sortedKeys(f.templates) {
			body += "<item><launchTemplateId>" + id + "</launchTemplateId><tagSet>" + tag(f.templates[id]) + "</tagSet></item>"
		}
		body = "<launchTemplates>" + body + "</launchTemplates>"
	case "DeleteLaunchTemplate":
		delete(f.templates, r.Form.Get("LaunchTemplateId"))
	case "ListRoles": // those of the installation and of another one, until the destroy
		if !f.destroyed {
			body = "<member><RoleName>cp-role</RoleName></member><member><RoleName>neighbour-role</RoleName></member>"
		}
		body = "<ListRolesResult><IsTruncated>false</IsTruncated><Roles>" + body + "</Roles></ListRolesResult>"
	case "ListRoleTags":
		owner := map[string]string{"cp-role": sweptDeployment, "neighbour-role": "ffffffffffffffff"}[r.Form.Get("RoleName")]
		body = "<ListRoleTagsResult><IsTruncated>false</IsTruncated><Tags><member><Key>" + volumeDeploymentTag + "</Key><Value>" + owner + "</Value></member></Tags></ListRoleTagsResult>"
	case "ListRolePolicies":
		if got := r.Form.Get("RoleName"); got != "cp-role" {
			f.t.Errorf("the policies of the role %q are asked for", got)
		}
		for _, p := range f.policies {
			body += "<member>" + p + "</member>"
		}
		body = "<ListRolePoliciesResult><PolicyNames>" + body + "</PolicyNames><IsTruncated>false</IsTruncated></ListRolePoliciesResult>"
	case "DeleteRolePolicy":
		if got := r.Form.Get("RoleName"); got != "cp-role" {
			f.t.Errorf("a policy of the role %q is deleted", got)
		}
		name := r.Form.Get("PolicyName")
		f.log = append(f.log, "policy "+name)
		f.policies = slices.DeleteFunc(f.policies, func(p string) bool { return p == name })
	default: // the looks for every other kind, of which the cloud holds none
		body = emptyAnswer(strings.Trim(r.URL.Path, "/"), action)
		if body == "" {
			f.t.Errorf("unexpected action %q", action)
		}
		_, _ = fmt.Fprint(w, body)
		return
	}
	_, _ = fmt.Fprintf(w, "<%sResponse>%s</%sResponse>", action, body, action)
}

// wipePools runs a wipe over f and reports what the destroy found.
func wipePools(t *testing.T, f *liveCloud) (res *providers.WipeResult, destroys int) {
	t.Helper()
	f.t = t
	srv := httptest.NewServer(f)
	defer srv.Close()
	p := poolProvider(t, srv)
	p.wait = func(context.Context, time.Duration) error { f.pass(); return nil }
	p.destroy = func(context.Context, provisioner.Request, chan<- provisioner.Event) error {
		destroys++
		f.destroyed = true
		for _, m := range f.machines {
			if m.deployment == sweptDeployment && m.state != "terminated" {
				t.Errorf("the destroy began while the machine %s was there", m.id)
			}
		}
		for _, g := range f.groups {
			if g.deployment == sweptDeployment {
				t.Errorf("the destroy began while the group %s was there", g.name)
			}
		}
		return nil
	}
	spec := providers.WipeSpec{DeploymentID: sweptDeployment, SovereignFQDN: "t01.omani.works", Creds: fixtureCreds()}
	spec.Recorded.Regions = []providers.RegionSpec{{CloudRegion: "eu-west-1"}}
	res, err := p.Wipe(context.Background(), spec, nil)
	if err != nil {
		t.Fatal(err)
	}
	return res, destroys
}

func pooledCloud() *liveCloud {
	const other = "ffffffffffffffff"
	burst := &poolGroup{name: "sov-burst", deployment: sweptDeployment, size: 2}
	return &liveCloud{
		machines: []*poolMember{
			{id: "i-cp", deployment: sweptDeployment},
			{id: "i-fixed", deployment: sweptDeployment},
			{id: "i-b1", group: "sov-burst", deployment: sweptDeployment},
			{id: "i-b2", group: "sov-burst", deployment: sweptDeployment},
			{id: "i-neighbour", deployment: other},
		},
		groups:    []*poolGroup{burst, {name: "neighbour", deployment: other}},
		remake:    &poolGroup{name: "sov-burst", deployment: sweptDeployment, size: 2},
		templates: map[string]string{"lt-burst": sweptDeployment, "lt-neighbour": other},
		policies:  []string{"node-group-burst", "cloud-controller"},
	}
}

// A wipe of an installation that still has a pool with bounds ends the group
// and every machine before the destroy, and nothing starts again after it.
func TestWipe_EndsThePoolsBeforeTheDestroy(t *testing.T) {
	f := pooledCloud()
	res, destroys := wipePools(t, f)
	if destroys != 1 || !res.TofuDestroyed {
		t.Fatalf("%d destroys, result %+v", destroys, res)
	}
	for range 5 {
		f.pass()
	}
	for _, m := range f.machines {
		if (m.deployment == sweptDeployment) != (m.state == "terminated") {
			t.Errorf("after the wipe the machine %s of %s is %q", m.id, m.deployment, m.state)
		}
	}
	if len(f.groups) != 1 || f.groups[0].name != "neighbour" || f.groups[0].deleting {
		t.Errorf("groups left: %+v", f.groups)
	}
	if len(f.templates) != 1 || f.templates["lt-neighbour"] == "" {
		t.Errorf("launch templates left: %v", f.templates)
	}
	if !slices.Equal(f.policies, []string{"cloud-controller"}) {
		t.Errorf("policies left on the role: %v", f.policies)
	}
	if len(f.log) == 0 || f.log[0] != "policy node-group-burst" || slices.Index(f.log, "end i-cp") > slices.Index(f.log, "delete sov-burst") {
		t.Errorf("order %v: want the autoscaler's right first and the control plane before the group", f.log)
	}
	if slices.ContainsFunc(f.log, func(l string) bool { return strings.HasPrefix(l, "end i-b") }) {
		t.Errorf("a machine of the group was ended by itself, so its group starts another: %v", f.log)
	}
	for kind, want := range map[string]string{groupKind: "sov-burst", templateKind: "lt-burst", machineKind: "i-cp i-fixed i-b1 i-b2"} {
		if got := strings.Join(res.ProviderPurge[kind], " "); got != want {
			t.Errorf("%s ended: %q, want %q", kind, got, want)
		}
	}
}

// A group that the installation makes again while its machines still run is
// ended too.
func TestWipe_EndsAGroupThatIsMadeAgain(t *testing.T) {
	f := pooledCloud()
	f.groups = f.groups[1:]
	f.machines = slices.DeleteFunc(f.machines, func(m *poolMember) bool { return m.group != "" })
	first := true
	f.refuse = map[string]string{"TerminateInstances": "Throttling"} // the control plane outlives the first look
	f.t = t
	srv := httptest.NewServer(f)
	defer srv.Close()
	p := poolProvider(t, srv)
	p.wait = func(context.Context, time.Duration) error {
		f.pass()
		if first {
			first, f.refuse = false, nil
		}
		return nil
	}
	p.destroy = func(context.Context, provisioner.Request, chan<- provisioner.Event) error {
		f.destroyed = true
		if len(f.groups) != 1 {
			t.Errorf("the destroy began with the groups %+v", f.groups)
		}
		return nil
	}
	spec := providers.WipeSpec{DeploymentID: sweptDeployment, SovereignFQDN: "t01.omani.works", Creds: fixtureCreds()}
	spec.Recorded.Regions = []providers.RegionSpec{{CloudRegion: "eu-west-1"}}
	res, err := p.Wipe(context.Background(), spec, nil)
	if err != nil || !res.TofuDestroyed {
		t.Fatalf("result %+v, error %v", res, err)
	}
	if got := strings.Join(res.ProviderPurge[groupKind], " "); got != "sov-burst" {
		t.Errorf("groups ended: %q", got)
	}
}

// What is left or not known stops the wipe before the destroy, by name.
func TestWipe_RunsNoDestroyWhileAMachineCouldStart(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*liveCloud)
		says   []string
	}{
		"a machine that never ends": {func(f *liveCloud) { f.machines[0].stuck = true }, []string{"i-cp", "shutting-down"}},
		"a group that is not deleted": {func(f *liveCloud) {
			f.refuse = map[string]string{"DeleteAutoScalingGroup": "AccessDenied"}
		}, []string{"sov-burst is left", "AccessDenied"}},
		"groups that cannot be read":         {func(f *liveCloud) { f.refuse = map[string]string{"DescribeAutoScalingGroups": "Throttling"} }, []string{"eu-west-1: scaling groups not verified", "Throttling"}},
		"a list of groups without an end":    {func(f *liveCloud) { f.pageLoop = true }, []string{"eu-west-1: scaling groups not verified", "page"}},
		"machines that cannot be read":       {func(f *liveCloud) { f.refuse = map[string]string{"DescribeInstances": "UnauthorizedOperation"} }, []string{"eu-west-1: servers not verified", "UnauthorizedOperation"}},
		"a machine without an id":            {func(f *liveCloud) { f.machines[1].id = "" }, []string{"eu-west-1: servers not verified", "without an id"}},
		"groups hidden, their machines seen": {func(f *liveCloud) { f.refuse = map[string]string{"DescribeAutoScalingGroups": "AccessDenied"} }, []string{"i-b1", "i-b2"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := pooledCloud()
			tc.change(f)
			res, destroys := wipePools(t, f)
			if destroys != 0 || res.TofuDestroyed || !res.DisksLeft || len(res.KindsRead) != 0 || !slices.Contains(res.KindsNotRead, sweptKind) ||
				!slices.Contains(res.KindsNotRead, machineKind) || !namesError(res, append(tc.says, "tofu destroy not run")...) {
				t.Errorf("%d destroys, kinds not read %v, errors %v; want none, every kind and %v", destroys, res.KindsNotRead, res.Errors, tc.says)
			}
		})
	}
}

// A key without the right to read groups does not hold the wipe up, or no later
// try could end the installation. What it could not look for keeps the record.
func TestWipe_WithAKeyThatMayNotReadGroups(t *testing.T) {
	f := pooledCloud()
	f.groups, f.remake, f.templates = nil, nil, nil
	f.machines = f.machines[:2]
	f.refuse = map[string]string{"DescribeAutoScalingGroups": "AccessDenied", "DescribeLaunchTemplates": "UnauthorizedOperation"}
	res, destroys := wipePools(t, f)
	if destroys != 1 || !res.TofuDestroyed {
		t.Errorf("%d destroys, errors %v", destroys, res.Errors)
	}
	notVerified(t, res, "eu-west-1", "scaling groups cannot be read", "AccessDenied")
}

// A wipe that is retried finds no machine any more. It still finds the role by
// its tag and takes the pools' policies from it, or the cloud would refuse its
// end each time.
func TestWipe_RetriedFreesTheRoleOfThePoolsPolicies(t *testing.T) {
	f := pooledCloud()
	f.groups, f.remake, f.machines = nil, nil, nil
	if _, destroys := wipePools(t, f); destroys != 1 || !slices.Equal(f.policies, []string{"cloud-controller"}) {
		t.Errorf("%d destroys, policies left on the role: %v", destroys, f.policies)
	}
}

// Roles that cannot be read hold nothing up: the destroy refuses a role that
// still holds a policy, by name.
func TestWipe_WithRolesThatCannotBeRead(t *testing.T) {
	f := pooledCloud()
	f.refuse = map[string]string{"ListRoles": "AccessDenied"}
	res, destroys := wipePools(t, f)
	if destroys != 1 || len(f.policies) != 2 || res.VerifiedZeroOrphans {
		t.Errorf("%d destroys, policies %v, result %+v", destroys, f.policies, res)
	}
}

// A wipe that is cut off while it waits runs no destroy.
func TestWipe_CutOffWhileThePoolsEnd(t *testing.T) {
	f := pooledCloud()
	f.t = t
	srv := httptest.NewServer(f)
	defer srv.Close()
	p := poolProvider(t, srv)
	p.wait = func(context.Context, time.Duration) error { return errors.New("cut off") }
	p.destroy = func(context.Context, provisioner.Request, chan<- provisioner.Event) error {
		t.Error("the destroy ran")
		return nil
	}
	spec := providers.WipeSpec{DeploymentID: sweptDeployment, SovereignFQDN: "t01.omani.works", Creds: fixtureCreds()}
	spec.Recorded.Regions = []providers.RegionSpec{{CloudRegion: "eu-west-1"}}
	if res, err := p.Wipe(context.Background(), spec, nil); err != nil || !namesError(res, "cut off") {
		t.Errorf("result %+v, error %v", res, err)
	}
}

// The label and the policies are found by the names the pools' module gives
// them: with another name a pool would look empty, and a role would be left.
func TestNodePoolNamesAreTheModules(t *testing.T) {
	if got, want := New().NodePoolLabel(), packProfile(t).Spec.Naming.TagKeyPrefix+"/pool"; got != want {
		t.Errorf("the label of a pool's nodes is %q, want %q", got, want)
	}
	module, err := os.ReadFile(filepath.Join(moduleDir(), "day2", "nodepool", "scaling.tf"))
	if err != nil {
		t.Fatal(err)
	}
	if want := `"` + poolPolicyPrefix + `${var.pool_name}"`; !strings.Contains(string(module), want) {
		t.Errorf("the module names no policy %s", want)
	}
}
