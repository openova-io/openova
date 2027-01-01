package aws

import (
	"context"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// listedKind says how the cloud lists and deletes one kind.
type listedKind struct{ kind, service, list, items, id, remove, param string }

var sweptKinds = []listedKind{
	{"load_balancers", elbService, "DescribeLoadBalancers", "LoadBalancers", "LoadBalancer", "DeleteLoadBalancer", "LoadBalancerArn"},
	{"target_groups", elbService, "DescribeTargetGroups", "TargetGroups", "TargetGroup", "DeleteTargetGroup", "TargetGroupArn"},
	{"servers", ec2Service, "DescribeInstances", "reservationSet", "instanceId", "TerminateInstances", "InstanceId.1"},
	{"images", ec2Service, "DescribeImages", "imagesSet", "imageId", "DeregisterImage", "ImageId"},
	{"snapshots", ec2Service, "DescribeSnapshots", "snapshotSet", "snapshotId", "DeleteSnapshot", "SnapshotId"},
	{"nat_gateways", ec2Service, "DescribeNatGateways", "natGatewaySet", "natGatewayId", "DeleteNatGateway", "NatGatewayId"},
	{"endpoints", ec2Service, "DescribeVpcEndpoints", "vpcEndpointSet", "vpcEndpointId", "DeleteVpcEndpoints", "VpcEndpointId.1"},
	{"addresses", ec2Service, "DescribeAddresses", "addressesSet", "allocationId", "ReleaseAddress", "AllocationId"},
	{"volumes", ec2Service, "DescribeVolumes", "volumeSet", "volumeId", "DeleteVolume", "VolumeId"},
	{"peerings", ec2Service, "DescribeVpcPeeringConnections", "vpcPeeringConnectionSet", "vpcPeeringConnectionId", "DeleteVpcPeeringConnection", "VpcPeeringConnectionId"},
	{"internet_gateways", ec2Service, "DescribeInternetGateways", "internetGatewaySet", "internetGatewayId", "DeleteInternetGateway", "InternetGatewayId"},
	{"subnets", ec2Service, "DescribeSubnets", "subnetSet", "subnetId", "DeleteSubnet", "SubnetId"},
	{"route_tables", ec2Service, "DescribeRouteTables", "routeTableSet", "routeTableId", "DeleteRouteTable", "RouteTableId"},
	{"security_groups", ec2Service, "DescribeSecurityGroups", "securityGroupInfo", "groupId", "DeleteSecurityGroup", "GroupId"},
	{"networks", ec2Service, "DescribeVpcs", "vpcSet", "vpcId", "DeleteVpc", "VpcId"},
	{"key_pairs", ec2Service, "DescribeKeyPairs", "keySet", "keyPairId", "DeleteKeyPair", "KeyPairId"},
	{"buckets", s3Service, "", "", "", "", ""},
	{"instance_profiles", iamService, "ListInstanceProfiles", "InstanceProfiles", "InstanceProfileName", "DeleteInstanceProfile", "InstanceProfileName"},
	{"roles", iamService, "ListRoles", "Roles", "RoleName", "DeleteRole", "RoleName"},
	{"users", iamService, "ListUsers", "Users", "UserName", "DeleteUser", "UserName"},
}

// keptKinds are only reported: one image can serve several installations.
var keptKinds = []string{"images", "snapshots"}

// listAnswer is the answer to one list with the items in it.
func (k listedKind) listAnswer(items string) string {
	switch k.service {
	case ec2Service:
		return ec2Answer(k.list, k.items, items)
	case s3Service:
		return wrap(items, "ListAllMyBucketsResult", "Buckets")
	}
	return iamAnswer(k.list, k.items, items)
}

// emptyAnswer is the answer of a service that holds nothing; empty when the
// call is not a list of that service.
func emptyAnswer(service, action string) string {
	for _, k := range sweptKinds {
		if k.list == action && (k.service == service || k.service == ec2Service && !slices.Contains([]string{s3Service, elbService, iamService}, service)) {
			return k.listAnswer("")
		}
	}
	return ""
}

type cloudItem struct{ kind, region, id, name, deployment string }

// accountCloud is a stand-in for one account: it lists what it holds, deletes
// what it is told to, and refuses what the cloud refuses.
type accountCloud struct {
	t       *testing.T
	items   []cloudItem
	parts   map[string]bool // "Action name" of the parts that left an identity or a bucket
	refused string          // a list or a deletion that the cloud refuses
	signer  string          // the user that owns the access key of the calls
	calls   int
	changes []string
}

func (f *accountCloud) find(kind, id string) int {
	return slices.IndexFunc(f.items, func(it cloudItem) bool {
		return it.kind == kind && (it.id == id || "arn-"+it.id == id)
	})
}

// partsOf is what the stand-in puts into every identity and every bucket.
var partsOf = map[string]struct{ list, item, remove string }{
	"instance_profiles": {"GetInstanceProfile", "<RoleName>part</RoleName>", "RemoveRoleFromInstanceProfile"},
	"roles":             {"ListRolePolicies", "part", "DeleteRolePolicy"},
	"users":             {"ListAccessKeys", "<AccessKeyId>part</AccessKeyId>", "DeleteAccessKey"},
	"buckets":           {"versions", "<Version><Key>part</Key><VersionId>1</VersionId></Version>", "delete"},
}

func (f *accountCloud) answer(r *http.Request) (int, string) {
	refuse := func(code string) (int, string) {
		return http.StatusBadRequest, "<Response><Errors><Error><Code>" + code + "</Code></Error></Errors></Response>"
	}
	f.calls++
	path := strings.SplitN(strings.Trim(r.URL.Path, "/"), "/", 3)
	service, region, q := path[0], path[1], r.URL.Query()
	action := q.Get("Action")
	if service == s3Service && len(path) == 3 {
		return f.bucket(r, path[2], q)
	}
	if action != "" && action == f.refused {
		return refuse("UnauthorizedOperation")
	}
	tagsOf := func(it cloudItem, element, key, value string) string {
		var out string
		if it.deployment != "" {
			out = wrap(wrap("plat/deployment", key)+wrap(it.deployment, value), element)
		}
		return out
	}
	for _, k := range sweptKinds {
		if k.service != service {
			continue
		}
		named := q.Get(k.param)
		switch {
		case action == k.list:
			var items string
			for _, it := range f.items {
				if it.kind != k.kind || it.region != region && service != iamService {
					continue
				}
				switch service {
				case ec2Service:
					item := wrap(wrap(it.id, k.id)+wrap("available", "status")+
						wrap(tagsOf(it, "item", "key", "value")+wrap(wrap("Name", "key")+wrap(it.name, "value"), "item"), "tagSet")+
						wrap(wrap("vpc-of-"+it.id, "vpcId"), "attachmentSet", "item"), "item")
					if k.kind == "servers" {
						item = wrap(item, "item", "instancesSet")
					}
					items += item
				case elbService:
					items += wrap(wrap(it.id, k.id+"Name")+wrap("arn-"+it.id, k.id+"Arn"), "member")
				case s3Service:
					items += wrap(it.id, "Bucket", "Name")
				default:
					items += wrap(wrap(it.id, k.id), "member")
				}
			}
			return http.StatusOK, k.listAnswer(items)
		case service == elbService && action == "DescribeTags":
			var items string
			for i := 1; q.Get(fmt.Sprintf("ResourceArns.member.%d", i)) != ""; i++ {
				arn := q.Get(fmt.Sprintf("ResourceArns.member.%d", i))
				for _, it := range f.items {
					if "arn-"+it.id == arn {
						items += wrap(wrap(arn, "ResourceArn")+wrap(tagsOf(it, "member", "Key", "Value"), "Tags"), "member")
					}
				}
			}
			return http.StatusOK, wrap(items, "DescribeTagsResponse", "DescribeTagsResult", "TagDescriptions")
		case service == iamService && action == "List"+strings.TrimSuffix(k.param, "Name")+"Tags":
			return http.StatusOK, iamAnswer(action, "Tags", tagsOf(f.items[f.find(k.kind, named)], "member", "Key", "Value"))
		case service == iamService && named != "" && action == partsOf[k.kind].list:
			item := wrap(partsOf[k.kind].item, "member")
			if f.parts[named] {
				item = ""
			}
			switch action {
			case "GetInstanceProfile":
				return http.StatusOK, iamAnswer(action, "InstanceProfile", wrap(item, "Roles"))
			case "ListAccessKeys":
				if named == f.signer {
					item = wrap("fixture-access", "member", "AccessKeyId")
				}
				return http.StatusOK, iamAnswer(action, "AccessKeyMetadata", item)
			}
			return http.StatusOK, iamAnswer(action, "PolicyNames", item)
		case service == iamService && (action == "ListUserPolicies" || strings.HasPrefix(action, "ListAttached")):
			list, item := "AttachedPolicies", ""
			if action == "ListAttachedRolePolicies" && !f.parts["policy of "+named] {
				item = wrap("arn-policy-of-another-owner", "member", "PolicyArn")
			}
			if action == "ListUserPolicies" {
				list = "PolicyNames"
			}
			return http.StatusOK, iamAnswer(action, list, item)
		case action == "DetachRolePolicy" && k.kind == "roles":
			f.changes, f.parts["policy of "+named] = append(f.changes, action+" "+named), true
			return http.StatusOK, wrap("", action+"Response")
		case service == iamService && named != "" && action == partsOf[k.kind].remove:
			f.changes, f.parts[named] = append(f.changes, action+" "+named), true
			return http.StatusOK, wrap("", action+"Response")
		case action == "DetachInternetGateway" && k.kind == "internet_gateways":
			f.changes, f.parts[named] = append(f.changes, action+" "+named), q.Get("VpcId") == "vpc-of-"+named
			return http.StatusOK, wrap("", action+"Response")
		case action == k.remove:
			f.changes = append(f.changes, action+" "+named)
			i := f.find(k.kind, named)
			if i < 0 {
				return refuse("NotFound")
			}
			_, hasParts := partsOf[k.kind]
			if (hasParts || k.kind == "internet_gateways") && !f.parts[named] || k.kind == "roles" && !f.parts["policy of "+named] {
				return refuse("DeleteConflict")
			}
			if k.kind == "networks" && slices.ContainsFunc(f.items, func(it cloudItem) bool {
				return it.kind == "subnets" && it.deployment == f.items[i].deployment
			}) {
				return refuse("DependencyViolation")
			}
			f.items = slices.Delete(f.items, i, i+1)
			return http.StatusOK, wrap("", action+"Response")
		}
	}
	f.t.Errorf("a call that the test does not know: %s %s", service, r.URL.RawQuery)
	return http.StatusNotImplemented, ""
}

func (f *accountCloud) bucket(r *http.Request, name string, q url.Values) (int, string) {
	i := f.find("buckets", name)
	switch {
	case r.Method == http.MethodGet && q.Has("tagging"):
		if f.items[i].deployment == "" {
			return http.StatusNotFound, "<Error><Code>NoSuchTagSet</Code></Error>"
		}
		return http.StatusOK, wrap(wrap("plat/deployment", "Key")+wrap(f.items[i].deployment, "Value"), "Tagging", "TagSet", "Tag")
	case r.Method == http.MethodGet && q.Has("versions"):
		if f.parts[name] {
			return http.StatusOK, wrap("", "ListVersionsResult")
		}
		return http.StatusOK, wrap(partsOf["buckets"].item, "ListVersionsResult")
	case r.Method == http.MethodPost && q.Has("delete"):
		body, _ := io.ReadAll(r.Body)
		if r.Header.Get("X-Amz-Checksum-Sha256") != checksum(body) || !strings.Contains(string(body), "<Key>part</Key><VersionId>1</VersionId>") {
			f.t.Errorf("the deletion of the objects of %s is not what the cloud takes: %s", name, body)
		}
		f.changes, f.parts[name] = append(f.changes, "DeleteObjects "+name), true
		return http.StatusOK, wrap("", "DeleteResult")
	case r.Method == http.MethodDelete:
		f.changes = append(f.changes, "DeleteBucket "+name)
		if !f.parts[name] {
			return http.StatusConflict, "<Error><Code>BucketNotEmpty</Code></Error>"
		}
		f.items = slices.Delete(f.items, i, i+1)
		return http.StatusNoContent, ""
	}
	f.t.Errorf("a call that the test does not know: %s %s", r.Method, r.URL)
	return http.StatusNotImplemented, ""
}

const (
	endedID     = "aaaa1111aaaa1111"
	runningID   = "bbbb2222bbbb2222"
	protectedID = "cccc3333cccc3333" // called ended by mistake, protected by its prefix
)

// fullAccount holds, of every kind, one item of an installation that has
// ended, one of a running one, one of a protected one and one without a mark.
// The names say nothing: every one of them begins like the ended one's. Two
// marks are not the ended one's id either: its start alone, and a longer text.
func fullAccount() []cloudItem {
	// What several installations share carries no mark of one.
	out := []cloudItem{
		{kind: "buckets", region: "region-1", id: "registry-store"},
		{kind: "users", region: "region-1", id: "registry-store-user"},
		{kind: "users", region: "region-1", id: "provisioning-engine"},
		{kind: "images", region: "region-1", id: "shared-machine-image"},
		{kind: "snapshots", region: "region-1", id: "shared-machine-image-disk"},
	}
	for _, k := range sweptKinds {
		for whose, id := range map[string]string{"ended": endedID, "running": runningID, "protected": protectedID, "unmarked": "", "cut": endedID[:8], "longer": endedID + "-2"} {
			out = append(out, cloudItem{kind: k.kind, region: "region-1", id: k.kind + "-" + whose, name: "plat-t1-example-test-" + whose, deployment: id})
		}
	}
	return out
}

type localTransport struct{ next http.RoundTripper }

func (l localTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if host := r.URL.Hostname(); host != "127.0.0.1" {
		return nil, fmt.Errorf("the test would leave this machine for %s", host)
	}
	return l.next.RoundTrip(r)
}

// onlyLocal fails every call to a real cloud: a test that forgets to replace
// one endpoint sends nothing.
func onlyLocal(c *http.Client) *http.Client {
	return &http.Client{Transport: localTransport{c.Transport}}
}

func serve(t *testing.T, f *accountCloud) *Provider {
	t.Helper()
	f.t, f.parts = t, map[string]bool{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if answersNoPools(w, r) {
			return
		}
		status, body := f.answer(r)
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	kept := leftoverEndpoint
	t.Cleanup(func() { leftoverEndpoint = kept })
	leftoverEndpoint = func(service, region string) string { return srv.URL + "/" + service + "/" + region }
	p := New()
	p.client = onlyLocal(srv.Client())
	p.ec2 = func(region string) string { return srv.URL + "/ec2/" + region }
	p.autoscaling = p.ec2
	p.iam = func() string { return srv.URL + "/iam/global" }
	p.wait = func(context.Context, time.Duration) error { return nil }
	p.destroy = func(context.Context, provisioner.Request, chan<- provisioner.Event) error { return nil }
	return p
}

func sweepInput(lines *[]string) providers.SweepInput {
	return providers.SweepInput{
		Creds:        fixtureCreds(),
		ProtectedIDs: map[string]struct{}{runningID[:8]: {}, protectedID[:8]: {}},
		Ended: []providers.EndedInstallation{
			{ID: endedID, CloudRegions: []string{"region-1", "region-2"}},
			{ID: protectedID, CloudRegions: []string{"region-1"}},
		},
		Destructive: true,
		Progress:    func(line string) { *lines = append(*lines, line) },
	}
}

func ids(items []cloudItem) []string {
	var out []string
	for _, it := range items {
		out = append(out, it.id)
	}
	slices.Sort(out)
	return out
}

func without(items []cloudItem, deployment string) []string {
	return ids(slices.DeleteFunc(slices.Clone(items), func(it cloudItem) bool { return it.deployment == deployment }))
}

// keptItems are the images and snapshots of the ended installation.
func keptItems(items []cloudItem) []string {
	return ids(slices.DeleteFunc(slices.Clone(items), func(it cloudItem) bool {
		return it.deployment != endedID || !slices.Contains(keptKinds, it.kind)
	}))
}

// The sweep deletes of every kind what carries the mark of an installation
// that has ended, and nothing else; it names what it leaves alone.
func TestSweepOrphans_DeletesOnlyWhatAnEndedInstallationOwns(t *testing.T) {
	before := fullAccount()
	f := &accountCloud{items: slices.Clone(before)}
	p := serve(t, f)
	var _ providers.OrphanSweeper = p
	var lines []string
	res, err := p.SweepOrphans(context.Background(), sweepInput(&lines))
	if err != nil {
		t.Fatal(err)
	}
	want := slices.Sorted(slices.Values(append(without(before, endedID), keptItems(before)...)))
	if got := ids(f.items); !slices.Equal(got, want) {
		t.Errorf("after the sweep the account holds\n%v, want\n%v", got, want)
	}
	for _, kind := range p.SweepKinds() {
		if want := sweepable(kind); res.Deleted[kind] != want {
			t.Errorf("%s: %d deleted, want %d", kind, res.Deleted[kind], want)
		}
		for what, id := range map[string]string{
			"without the mark of an installation":                        kind + "-unmarked",
			"of an installation that has not ended or is not known here": kind + "-running",
		} {
			if !slices.ContainsFunc(lines, func(l string) bool {
				return strings.Contains(l, " "+kind+" "+what) && strings.Contains(l, id) && strings.Contains(l, "not touched")
			}) {
				t.Errorf("no line reports %s as %s", id, what)
			}
		}
	}
	if remaining := []string{"region-1 images images-ended", "region-1 snapshots snapshots-ended"}; len(p.SweepKinds()) != len(sweptKinds) || !slices.Equal(res.Remaining[endedID], remaining) {
		t.Errorf("%d kinds, want %d; remaining %v, want %v", len(p.SweepKinds()), len(sweptKinds), res.Remaining, remaining)
	}
	changes := len(f.changes)
	if _, err := p.SweepOrphans(context.Background(), sweepInput(&lines)); err != nil || len(f.changes) != changes {
		t.Errorf("the second sweep: error %v, changes %v, want none", err, f.changes[changes:])
	}
}

// sweepable is how many items of a kind a sweep of fullAccount deletes.
func sweepable(kind string) int {
	if slices.Contains(keptKinds, kind) {
		return 0
	}
	return 1
}

// The user whose key signs the calls is the engine's own: it stays whole even
// with the mark of an ended installation.
func TestSweepOrphans_NeverTouchesTheUserItSignsWith(t *testing.T) {
	f := &accountCloud{items: []cloudItem{{kind: "users", region: "region-1", id: "engine", deployment: endedID}}, signer: "engine"}
	var lines []string
	res, err := serve(t, f).SweepOrphans(context.Background(), sweepInput(&lines))
	if err != nil || len(f.changes) != 0 || !slices.Equal(res.Remaining[endedID], []string{"region-1 users User/engine"}) {
		t.Errorf("error %v, changes %v, remaining %v; want the user named and untouched", err, f.changes, res.Remaining)
	}
	if !strings.Contains(strings.Join(lines, "\n"), "is the user these calls are signed with") {
		t.Errorf("no line says why: %v", lines)
	}
}

// A sweep that may not delete names what is left and sends no change.
func TestSweepOrphans_WithoutDestructiveOnlyReads(t *testing.T) {
	f := &accountCloud{items: fullAccount()}
	var lines []string
	in := sweepInput(&lines)
	in.Destructive = false
	res, err := serve(t, f).SweepOrphans(context.Background(), in)
	if err != nil || len(f.changes) != 0 {
		t.Errorf("error %v, changes %v, want none", err, f.changes)
	}
	for _, k := range sweptKinds {
		if want := sweepable(k.kind); res.Deleted[k.kind] != want {
			t.Errorf("%s: %d would go, want %d", k.kind, res.Deleted[k.kind], want)
		}
	}
	if got := res.Remaining[endedID]; len(res.Remaining) != 1 || len(got) != len(sweptKinds) || !slices.Contains(got, "region-1 servers servers-ended") {
		t.Errorf("remaining %v, want one of every kind of the ended installation", res.Remaining)
	}
}

// Without the list of what is protected, or without an ended installation
// whose region is known, nothing is asked of the cloud.
func TestSweepOrphans_AsksNothingItMayNot(t *testing.T) {
	for name, tc := range map[string]struct {
		change  func(*providers.SweepInput)
		refused bool
		skipped string // the id the answer names as not searched
	}{
		"no protected ids":          {func(in *providers.SweepInput) { in.ProtectedIDs = nil }, true, ""},
		"no installation has ended": {func(in *providers.SweepInput) { in.Ended = nil }, false, ""},
		"no region is known":        {func(in *providers.SweepInput) { in.Ended = []providers.EndedInstallation{{ID: endedID}} }, false, endedID},
		"the id is cut":             {func(in *providers.SweepInput) { in.Ended[0].ID, in.Ended = endedID[:8], in.Ended[:1] }, false, endedID[:8]},
		"the id is empty":           {func(in *providers.SweepInput) { in.Ended[0].ID, in.Ended = "", in.Ended[:1] }, false, ""},
	} {
		t.Run(name, func(t *testing.T) {
			f := &accountCloud{items: fullAccount()}
			var lines []string
			in := sweepInput(&lines)
			tc.change(&in)
			res, err := serve(t, f).SweepOrphans(context.Background(), in)
			if (err != nil) != tc.refused || f.calls != 0 {
				t.Errorf("error %v (want one: %t) after %d calls, want none", err, tc.refused, f.calls)
			}
			if tc.skipped != "" && res.NotSearched[tc.skipped] == "" {
				t.Errorf("not searched = %v, want %s named", res.NotSearched, tc.skipped)
			}
		})
	}
}

// What the cloud refuses to delete stays named as remaining, and a list that
// fails is an error: neither ends as "nothing is left".
func TestSweepOrphans_NamesWhatItCouldNotFinish(t *testing.T) {
	var lines []string
	account := slices.DeleteFunc(fullAccount(), func(it cloudItem) bool { return slices.Contains(keptKinds, it.kind) })
	f := &accountCloud{items: slices.Clone(account), refused: "ReleaseAddress"}
	res, err := serve(t, f).SweepOrphans(context.Background(), sweepInput(&lines))
	if got, want := ids(f.items), slices.Sorted(slices.Values(append(without(account, endedID), "addresses-ended"))); !slices.Equal(got, want) {
		t.Errorf("the account holds\n%v, want\n%v", got, want)
	}
	if !slices.ContainsFunc(lines, func(l string) bool {
		return strings.Contains(l, "addresses-ended") && strings.Contains(l, "UnauthorizedOperation")
	}) {
		t.Errorf("no line gives the cloud's own words: %v", lines)
	}
	if want := []string{"region-1 addresses addresses-ended"}; err != nil || !slices.Equal(res.Remaining[endedID], want) {
		t.Errorf("remaining %v, error %v, want %v", res.Remaining, err, want)
	}
	f = &accountCloud{items: fullAccount(), refused: "DescribeSubnets"}
	if _, err := serve(t, f).SweepOrphans(context.Background(), sweepInput(&lines)); err == nil || !strings.Contains(err.Error(), "subnets are not known") {
		t.Errorf("error %v, want one that names the subnets", err)
	}
}

func wipeAccount(t *testing.T, f *accountCloud) *providers.WipeResult {
	t.Helper()
	res, err := serve(t, f).Wipe(context.Background(), providers.WipeSpec{
		DeploymentID: endedID, SovereignFQDN: "t1.example.test", Creds: fixtureCreds(),
		Recorded: providers.RecordedPlace{Regions: []providers.RegionSpec{{CloudRegion: "region-1"}, {CloudRegion: "region-2"}}},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// After its destroy a wipe deletes what still carries the tag of its
// deployment, touches nothing else, and says that nothing is left.
func TestWipe_VerifiesThatNothingIsLeft(t *testing.T) {
	before := slices.DeleteFunc(fullAccount(), func(it cloudItem) bool {
		return it.deployment == endedID && slices.Contains(keptKinds, it.kind)
	})
	f := &accountCloud{items: slices.Clone(before)}
	res := wipeAccount(t, f)
	if !res.VerifiedZeroOrphans || res.NotEmpty || len(res.ResidualOrphans) != 0 || len(res.Errors) != 0 {
		t.Errorf("verified %t, left %v, errors %v, want a verified wipe", res.VerifiedZeroOrphans, res.ResidualOrphans, res.Errors)
	}
	if got, want := ids(f.items), without(before, endedID); !slices.Equal(got, want) {
		t.Errorf("after the wipe the account holds\n%v, want\n%v", got, want)
	}
	if kinds := slices.Sorted(maps.Keys(res.ProviderPurge)); len(kinds) != len(sweptKinds)-len(keptKinds) {
		t.Errorf("the report names the deleted kinds %v, want all %d", kinds, len(sweptKinds)-len(keptKinds))
	}
}

// What has the name of the deployment and not its tag is named and kept, and
// a wipe that could not read a kind is not verified.
func TestWipe_IsNotVerifiedWhileSomethingIsLeftOrUnknown(t *testing.T) {
	item := cloudItem{kind: "networks", region: "region-2", id: "vpc-1", name: "plat-t1-example-test-aaaa1111-net"}
	f := &accountCloud{items: []cloudItem{item}}
	res := wipeAccount(t, f)
	if res.VerifiedZeroOrphans || !res.NotEmpty || len(res.ResidualOrphans["networks"]) != 1 || len(f.changes) != 0 {
		t.Errorf("verified %t, left %v, changes %v, want the network named and kept", res.VerifiedZeroOrphans, res.ResidualOrphans, f.changes)
	}
	f = &accountCloud{items: []cloudItem{{kind: "images", region: "region-1", id: "image-1", deployment: endedID}}}
	res = wipeAccount(t, f)
	if res.VerifiedZeroOrphans || len(res.ResidualOrphans["images"]) != 1 || len(f.changes) != 0 {
		t.Errorf("verified %t, left %v, changes %v, want the image named and kept", res.VerifiedZeroOrphans, res.ResidualOrphans, f.changes)
	}
	res = wipeAccount(t, &accountCloud{refused: "DescribeNatGateways"})
	if res.VerifiedZeroOrphans || !res.NotEmpty || !slices.Equal(res.KindsNotRead, []string{"nat_gateways"}) || !namesError(res, "region-2", "nat_gateways are not known", "UnauthorizedOperation") {
		t.Errorf("verified %t, errors %v, want the unread kind named", res.VerifiedZeroOrphans, res.Errors)
	}
}
