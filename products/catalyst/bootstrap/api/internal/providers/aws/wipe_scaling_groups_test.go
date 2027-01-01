package aws

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// answersNoPools answers the two lists of node pools with bounds as a cloud
// that has none. It reports whether the request was one of them.
func answersNoPools(w http.ResponseWriter, r *http.Request) bool {
	switch r.URL.Query().Get("Action") {
	case "DescribeAutoScalingGroups":
		_, _ = fmt.Fprint(w, "<DescribeAutoScalingGroupsResponse><DescribeAutoScalingGroupsResult><AutoScalingGroups/></DescribeAutoScalingGroupsResult></DescribeAutoScalingGroupsResponse>")
	case "DescribeLaunchTemplates":
		_, _ = fmt.Fprint(w, "<DescribeLaunchTemplatesResponse><launchTemplates/></DescribeLaunchTemplatesResponse>")
	default:
		return false
	}
	return true
}

// fakePart is one scaling group or launch template of the stand-in cloud.
type fakePart struct {
	kind, region, id, deployment string
	refuseDelete                 bool
	lingers                      int // listed as being deleted for this many reads
	deleting                     bool
}

// poolCloud is a stand-in for the scaling and the EC2 API: it lists what it
// holds one object a page, whatever the filter says.
type poolCloud struct {
	t      *testing.T
	parts  []*fakePart
	answer map[string]string // an action answered with this body instead
	refuse map[string]bool   // an action answered with a refusal
	log    []string          // the deletes and the destroy, in order
	reads  int
}

func (f *poolCloud) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	action := q.Get("Action")
	region := strings.Trim(r.URL.Path, "/")
	service, bare := strings.CutPrefix(region, "scaling/")
	region = service
	if strings.Contains(action, "AutoScaling") != bare {
		f.t.Errorf("%s went to the wrong service: %s", action, r.URL.Path)
	}
	if bare && !strings.Contains(r.Header.Get("Authorization"), "/"+region+"/autoscaling/aws4_request") {
		f.t.Errorf("%s is not signed for the scaling service: %s", action, r.Header.Get("Authorization"))
	}
	if f.refuse[action] {
		w.WriteHeader(http.StatusForbidden)
		_, _ = fmt.Fprint(w, "<ErrorResponse><Error><Code>AccessDenied</Code></Error></ErrorResponse>")
		return
	}
	if body, ok := f.answer[action]; ok {
		_, _ = fmt.Fprint(w, body)
		return
	}
	switch action {
	case "DescribeAutoScalingGroups":
		f.reads++
		if q.Get("Filters.member.1.Name") != "tag:"+volumeDeploymentTag || q.Get("Filters.member.1.Values.member.1") != sweptDeployment {
			f.t.Errorf("the groups are read without the mark of the installation: %v", q)
		}
		part, next := f.page(groupKind, region, q.Get("NextToken"))
		item := ""
		if part != nil {
			status := ""
			if part.deleting {
				status = "<Status>Delete in progress</Status>"
				part.lingers--
			}
			item = fmt.Sprintf("<member><AutoScalingGroupName>%s</AutoScalingGroupName>%s<Tags><member><Key>%s</Key><Value>%s</Value></member></Tags></member>", part.id, status, volumeDeploymentTag, part.deployment)
		}
		_, _ = fmt.Fprintf(w, "<DescribeAutoScalingGroupsResponse><DescribeAutoScalingGroupsResult><AutoScalingGroups>%s</AutoScalingGroups>%s</DescribeAutoScalingGroupsResult></DescribeAutoScalingGroupsResponse>", item, strings.ReplaceAll(next, "nextToken", "NextToken"))
	case "DescribeLaunchTemplates":
		if q.Get("Filter.1.Name") != "tag:"+volumeDeploymentTag || q.Get("Filter.1.Value.1") != sweptDeployment {
			f.t.Errorf("the templates are read without the mark of the installation: %v", q)
		}
		part, next := f.page(templateKind, region, q.Get("NextToken"))
		item := ""
		if part != nil {
			item = fmt.Sprintf("<item><launchTemplateId>%s</launchTemplateId><tagSet><item><key>%s</key><value>%s</value></item></tagSet></item>", part.id, volumeDeploymentTag, part.deployment)
		}
		_, _ = fmt.Fprintf(w, "<DescribeLaunchTemplatesResponse><launchTemplates>%s</launchTemplates>%s</DescribeLaunchTemplatesResponse>", item, next)
	case "DeleteAutoScalingGroup":
		if q.Get("ForceDelete") != "true" {
			f.t.Error("a group with machines is deleted without ForceDelete")
		}
		f.remove(w, groupKind, region, q.Get("AutoScalingGroupName"))
	case "DeleteLaunchTemplate":
		f.remove(w, templateKind, region, q.Get("LaunchTemplateId"))
	default: // the looks for every other kind, of which the cloud holds none
		body := emptyAnswer(region, action)
		if body == "" {
			f.t.Errorf("unexpected action %q", action)
		}
		_, _ = fmt.Fprint(w, body)
	}
}

// page returns the object at the token and the element of the next token.
func (f *poolCloud) page(kind, region, token string) (*fakePart, string) {
	f.parts = slices.DeleteFunc(f.parts, func(p *fakePart) bool { return p.deleting && p.lingers <= 0 })
	at, _ := strconv.Atoi(token)
	n := 0
	var found *fakePart
	for _, p := range f.parts {
		if p.kind != kind || p.region != region {
			continue
		}
		if n == at {
			found = p
		}
		n++
	}
	if at+1 < n {
		return found, "<nextToken>" + strconv.Itoa(at+1) + "</nextToken>"
	}
	return found, ""
}

func (f *poolCloud) remove(w http.ResponseWriter, kind, region, id string) {
	f.log = append(f.log, id)
	i := slices.IndexFunc(f.parts, func(p *fakePart) bool { return p.kind == kind && p.region == region && p.id == id })
	if i < 0 || f.parts[i].refuseDelete || f.parts[i].deleting {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = fmt.Fprint(w, "<ErrorResponse><Error><Code>ValidationError</Code></Error></ErrorResponse>")
		return
	}
	f.parts[i].deleting = true
	_, _ = fmt.Fprint(w, "<Response/>")
}

func (f *poolCloud) pool(region, name, deployment string) (*fakePart, *fakePart) {
	g := &fakePart{kind: groupKind, region: region, id: name, deployment: deployment}
	l := &fakePart{kind: templateKind, region: region, id: "lt-" + name, deployment: deployment}
	f.parts = append(f.parts, g, l)
	return g, l
}

// poolProvider is an adapter whose every call goes to srv.
func poolProvider(t *testing.T, srv *httptest.Server) *Provider {
	t.Helper()
	kept := leftoverEndpoint
	t.Cleanup(func() { leftoverEndpoint = kept })
	leftoverEndpoint = func(service, _ string) string { return srv.URL + "/" + service }
	p := New()
	p.client = onlyLocal(srv.Client())
	p.ec2 = func(region string) string { return srv.URL + "/" + region }
	p.iam = func() string { return srv.URL + "/iam" }
	p.autoscaling = func(region string) string { return srv.URL + "/scaling/" + region }
	p.wait = func(context.Context, time.Duration) error { return nil }
	return p
}

// wipe runs a wipe over the cloud of f; during runs at the destroy.
func (f *poolCloud) wipe(t *testing.T, during func() error, regions ...string) (*providers.WipeResult, []string) {
	t.Helper()
	f.t = t
	srv := httptest.NewServer(f)
	defer srv.Close()
	p := poolProvider(t, srv)
	p.destroy = func(context.Context, provisioner.Request, chan<- provisioner.Event) error {
		f.log = append(f.log, "destroy")
		if during != nil {
			return during()
		}
		return nil
	}
	spec := providers.WipeSpec{DeploymentID: sweptDeployment, SovereignFQDN: "t01.omani.works", Creds: fixtureCreds()}
	for _, r := range regions {
		spec.Recorded.Regions = append(spec.Recorded.Regions, providers.RegionSpec{CloudRegion: r})
	}
	var progress []string
	res, err := p.Wipe(context.Background(), spec, func(m string) { progress = append(progress, m) })
	if err != nil {
		t.Fatal(err)
	}
	if clean := res.TofuDestroyed && len(res.Errors) == 0 && len(res.ResidualOrphans) == 0; res.VerifiedZeroOrphans != clean {
		t.Errorf("verified %t with the errors %v and the remains %v", res.VerifiedZeroOrphans, res.Errors, res.ResidualOrphans)
	}
	return res, progress
}

// notVerified fails the test unless the result keeps the record and says why.
func notVerified(t *testing.T, res *providers.WipeResult, parts ...string) {
	t.Helper()
	if !res.DisksLeft || res.VerifiedZeroOrphans || res.TofuDestroyed && !res.NotEmpty {
		t.Errorf("the record of the installation is not kept: %+v", res)
	}
	if !namesError(res, append(parts, "not verified")...) {
		t.Errorf("no error says %v: %v", parts, res.Errors)
	}
}

// The groups go first, then their templates, then the destroy; every page and
// every region is read, and another installation's pool stays.
func TestWipe_RemovesTheScalingGroupsBeforeTheMachines(t *testing.T) {
	f := &poolCloud{}
	a, _ := f.pool("eu-west-1", "a", sweptDeployment)
	a.lingers = 3
	f.pool("eu-west-1", "neighbour", "ffffffffffffffff")
	f.pool("eu-west-1", "b", sweptDeployment)
	f.pool("eu-central-1", "c", sweptDeployment)
	res, _ := f.wipe(t, nil, "eu-west-1", "eu-central-1", "eu-west-1")

	if want := []string{"a", "b", "c", "lt-a", "lt-b", "lt-c", "destroy"}; !slices.Equal(f.log, want) {
		t.Errorf("the wipe did %v, want %v", f.log, want)
	}
	if got := res.ProviderPurge; !slices.Equal(got[groupKind], []string{"a", "b", "c"}) || !slices.Equal(got[templateKind], []string{"lt-a", "lt-b", "lt-c"}) {
		t.Errorf("reported as deleted: %v", got)
	}
	if res.DisksLeft || !res.VerifiedZeroOrphans || len(res.ResidualOrphans) != 0 || len(f.parts) != 2 {
		t.Errorf("result %+v, the cloud holds %d objects", res, len(f.parts))
	}
}

// The installation still runs while it is destroyed and may make a group again:
// the look after the destroy removes it.
func TestWipe_RemovesAGroupThatComesBackDuringTheDestroy(t *testing.T) {
	f := &poolCloud{}
	f.pool("eu-west-1", "a", sweptDeployment)
	res, _ := f.wipe(t, func() error { f.pool("eu-west-1", "again", sweptDeployment); return nil }, "eu-west-1")
	if want := []string{"a", "lt-a", "destroy", "again", "lt-again"}; !slices.Equal(f.log, want) {
		t.Errorf("the wipe did %v, want %v", f.log, want)
	}
	if res.DisksLeft {
		t.Errorf("left: %v", res.Errors)
	}
}

// returning puts a group back each time the cloud holds none.
type returning struct{ *poolCloud }

func (r returning) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	r.poolCloud.ServeHTTP(w, req)
	if req.URL.Query().Get("Action") == "DescribeLaunchTemplates" && len(r.parts) == 0 {
		r.pool("eu-west-1", "again", sweptDeployment)
	}
}

func TestWipe_AGroupThatKeepsComingBackIsNotVerified(t *testing.T) {
	f := &poolCloud{t: t}
	srv := httptest.NewServer(returning{f})
	defer srv.Close()
	p := poolProvider(t, srv)
	p.destroy = func(context.Context, provisioner.Request, chan<- provisioner.Event) error {
		f.pool("eu-west-1", "again", sweptDeployment)
		return nil
	}
	res, err := p.Wipe(context.Background(), providers.WipeSpec{DeploymentID: sweptDeployment, SovereignFQDN: "t01.omani.works", Creds: fixtureCreds(),
		Recorded: providers.RecordedPlace{Regions: []providers.RegionSpec{{CloudRegion: "eu-west-1"}}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	notVerified(t, res, "eu-west-1")
}

// A group that cannot be deleted is named, its template stays with it, and the
// destroy does not run.
func TestWipe_NamesTheGroupItCouldNotDelete(t *testing.T) {
	f := &poolCloud{}
	a, _ := f.pool("eu-west-1", "a", sweptDeployment)
	a.refuseDelete = true
	res, _ := f.wipe(t, nil, "eu-west-1")
	notVerified(t, res, "eu-west-1", "scaling groups", "a is left", "it is still listed", "ValidationError", "destroy not run")
	if got := res.ResidualOrphans; !slices.Equal(got[groupKind], []string{"a"}) {
		t.Errorf("left: %v", got)
	}
	if slices.Contains(f.log, "lt-a") || slices.Contains(f.log, "destroy") {
		t.Errorf("with a group that stands the wipe did %v", f.log)
	}
	if f.reads != poolLooks {
		t.Errorf("%d reads, want %d: the wait is bounded", f.reads, poolLooks)
	}
}

// A list that is refused or cannot be read is never an empty list. Groups that
// are not known stop the destroy, but for a key that has no right to read them:
// no later try would end the installation.
func TestWipe_AListThatCannotBeReadIsNotVerified(t *testing.T) {
	const groups, templates = "DescribeAutoScalingGroups", "DescribeLaunchTemplates"
	unnamed := "<Tags><member><Key>" + volumeDeploymentTag + "</Key><Value>" + sweptDeployment + "</Value></member></Tags>"
	for name, f := range map[string]*poolCloud{
		"groups refused":              {refuse: map[string]bool{groups: true}},
		"templates refused":           {refuse: map[string]bool{templates: true}},
		"groups, another document":    {answer: map[string]string{groups: "<html/>"}},
		"templates, another document": {answer: map[string]string{templates: "<html/>"}},
		"groups, cut off":             {answer: map[string]string{groups: "<DescribeAutoScalingGroupsResponse><DescribeAutoScalingGroupsResult>"}},
		"groups, no body":             {answer: map[string]string{groups: ""}},
		"groups, no result":           {answer: map[string]string{groups: "<DescribeAutoScalingGroupsResponse/>"}},
		"templates, no list":          {answer: map[string]string{templates: "<DescribeLaunchTemplatesResponse/>"}},
		"groups without an end":       {answer: map[string]string{groups: "<DescribeAutoScalingGroupsResponse><DescribeAutoScalingGroupsResult><NextToken>1</NextToken></DescribeAutoScalingGroupsResult></DescribeAutoScalingGroupsResponse>"}},
		"templates without an end":    {answer: map[string]string{templates: "<DescribeLaunchTemplatesResponse><launchTemplates/><nextToken>1</nextToken></DescribeLaunchTemplatesResponse>"}},
		"a group without a name":      {answer: map[string]string{groups: "<DescribeAutoScalingGroupsResponse><DescribeAutoScalingGroupsResult><AutoScalingGroups><member>" + unnamed + "</member></AutoScalingGroups></DescribeAutoScalingGroupsResult></DescribeAutoScalingGroupsResponse>"}},
	} {
		t.Run(name, func(t *testing.T) {
			res, progress := f.wipe(t, nil, "eu-west-1")
			notVerified(t, res, "eu-west-1", "cannot be read")
			runs := strings.HasPrefix(name, "templates") || name == "groups refused"
			if res.TofuDestroyed != runs || runs != strings.Contains(strings.Join(progress, "\n"), "before the destroy: eu-west-1") {
				t.Errorf("the destroy ran %v, want %v, progress %v", res.TofuDestroyed, runs, progress)
			}
		})
	}
}

// Without a region in the record nothing can be looked for, which is said; a
// destroy that failed still ends with the look.
func TestWipe_LooksForScalingGroupsAfterAFailedDestroy(t *testing.T) {
	f := &poolCloud{}
	f.pool("eu-west-1", "a", sweptDeployment)
	res, _ := f.wipe(t, nil)
	notVerified(t, res, "scaling groups and launch templates", "names no cloud region")
	if f.reads != 0 {
		t.Errorf("%d reads without a region", f.reads)
	}

	f = &poolCloud{refuse: map[string]bool{"DescribeAutoScalingGroups": true}}
	res, _ = f.wipe(t, func() error { return errors.New("recorded") }, "eu-west-1")
	notVerified(t, res, "eu-west-1")
	if res.TofuDestroyed {
		t.Error("the destroy failed")
	}
}
