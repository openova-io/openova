package aws

import (
	"context"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

const (
	leftoverID     = "0123abcd99"
	leftoverPrefix = "plat-t1-example-test-0123abcd"
	ownTag         = "<item><key>plat/deployment</key><value>" + leftoverID + "</value></item>"
	otherTag       = "<item><key>plat/deployment</key><value>ffff0000ff</value></item>"
	driverTag      = "<item><key>" + volumeDriverTag + "</key><value>true</value></item>"
)

func leftoverSpec() providers.LeftoverSpec {
	return providers.LeftoverSpec{Creds: fixtureCreds(), SovereignFQDN: "t1.example.test", DeploymentID: leftoverID, CloudRegion: "region-1"}
}

func wrap(inner string, elements ...string) string {
	for _, e := range slices.Backward(elements) {
		inner = "<" + e + ">" + inner + "</" + e + ">"
	}
	return inner
}

func ec2Answer(action, list, items string) string {
	return wrap(wrap(items, list), action+"Response")
}

func iamAnswer(action, list, items string) string {
	return wrap(items, action+"Response", action+"Result", list)
}

func elbAnswer(action, list, items string) string {
	return wrap(items, action+"Response", action+"Result", list)
}

// cleanAccount answers every call of an account that holds things of another
// deployment and nothing of ours. A key is <service>:<call>, with "/<name>"
// for the read of one thing's tags and "#<token>" for a further page. The
// service "classic" is the older version of the load balancers' service.
func cleanAccount() map[string]string {
	return map[string]string{
		"ec2:DescribeInstances": ec2Answer("DescribeInstances", "reservationSet", "<item><instancesSet>"+
			"<item><instanceId>i-other</instanceId><instanceState><name>running</name></instanceState><tagSet>"+otherTag+"</tagSet></item>"+
			"<item><instanceId>i-gone</instanceId><instanceState><name>terminated</name></instanceState><tagSet>"+ownTag+"</tagSet></item>"+
			"</instancesSet></item>"),
		"ec2:DescribeVolumes": ec2Answer("DescribeVolumes", "volumeSet",
			"<item><volumeId>vol-csi</volumeId><status>available</status><tagSet>"+driverTag+otherTag+"</tagSet></item>"+
				"<item><volumeId>vol-used</volumeId><status>in-use</status></item>"),
		"ec2:DescribeAddresses": ec2Answer("DescribeAddresses", "addressesSet",
			"<item><allocationId>eip-free</allocationId></item><item><allocationId>eip-used</allocationId><associationId>a</associationId></item>"),
		"ec2:DescribeVpcs":             ec2Answer("DescribeVpcs", "vpcSet", "<item><vpcId>vpc-default</vpcId></item>"),
		"ec2:DescribeSecurityGroups":   ec2Answer("DescribeSecurityGroups", "securityGroupInfo", "<item><groupId>sg-1</groupId><groupName>default</groupName></item>"),
		"ec2:DescribeNatGateways":      ec2Answer("DescribeNatGateways", "natGatewaySet", "<item><natGatewayId>nat-gone</natGatewayId><state>deleted</state><tagSet>"+ownTag+"</tagSet></item>"),
		"ec2:DescribeInternetGateways": ec2Answer("DescribeInternetGateways", "internetGatewaySet", ""),
		"ec2:DescribeVpcEndpoints":     ec2Answer("DescribeVpcEndpoints", "vpcEndpointSet", ""),
		"ec2:DescribeKeyPairs":         ec2Answer("DescribeKeyPairs", "keySet", ""),
		"ec2:DescribeImages":           ec2Answer("DescribeImages", "imagesSet", ""),
		"elasticloadbalancing:DescribeLoadBalancers": wrap("<member><LoadBalancerArn>arn-other</LoadBalancerArn><LoadBalancerName>other</LoadBalancerName></member>",
			"DescribeLoadBalancersResponse", "DescribeLoadBalancersResult", "LoadBalancers"),
		"elasticloadbalancing:DescribeTags/arn-other": elbAnswer("DescribeTags", "TagDescriptions", "<member><ResourceArn>arn-other</ResourceArn><Tags/></member>"),
		"elasticloadbalancing:DescribeTargetGroups": elbAnswer("DescribeTargetGroups", "TargetGroups",
			"<member><TargetGroupArn>tg-other</TargetGroupArn><TargetGroupName>other</TargetGroupName></member>"),
		"elasticloadbalancing:DescribeTags/tg-other": elbAnswer("DescribeTags", "TagDescriptions", "<member><ResourceArn>tg-other</ResourceArn><Tags/></member>"),
		"classic:DescribeLoadBalancers":              elbAnswer("DescribeLoadBalancers", "LoadBalancerDescriptions", "<member><LoadBalancerName>other</LoadBalancerName></member>"),
		"classic:DescribeTags/other":                 elbAnswer("DescribeTags", "TagDescriptions", "<member><LoadBalancerName>other</LoadBalancerName><Tags/></member>"),
		"ec2:DescribeSnapshots": ec2Answer("DescribeSnapshots", "snapshotSet",
			"<item><snapshotId>snap-other</snapshotId><tagSet>"+otherTag+"</tagSet></item>"),
		"iam:ListUsers":            iamAnswer("ListUsers", "Users", ""),
		"iam:ListRoles":            iamAnswer("ListRoles", "Roles", "<member><RoleName>service</RoleName></member>"),
		"iam:ListRoleTags/service": iamAnswer("ListRoleTags", "Tags", ""),
		"iam:ListInstanceProfiles": iamAnswer("ListInstanceProfiles", "InstanceProfiles", ""),
		"s3:/":                     wrap("<Buckets><Bucket><Name>other</Name></Bucket></Buckets>", "ListAllMyBucketsResult"),
		"s3:/other":                "!404 <Error><Code>NoSuchTagSet</Code></Error>",
		"servicequotas:vpc":        `{"Quota":{"Value":5.0}}`,
		"servicequotas:ec2":        `{"Quota":{"Value":10.0}}`,
	}
}

// fakeAccount serves answers; an answer "!<code> <body>" is a refusal.
func fakeAccount(t *testing.T, answers map[string]string) *Provider {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		service, path, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
		q := r.URL.Query()
		key := service + ":" + q.Get("Action")
		if service == elbService && q.Get("Version") == "2012-06-01" {
			key = "classic:" + q.Get("Action")
		}
		switch service {
		case s3Service:
			key = service + ":/" + path
		case quotaService:
			body, _ := io.ReadAll(r.Body)
			key = service + ":ec2"
			if strings.Contains(string(body), `"vpc"`) {
				key = service + ":vpc"
			}
			if r.Header.Get("X-Amz-Target") != quotaTarget {
				t.Errorf("the call to %s has the target %q", service, r.Header.Get("X-Amz-Target"))
			}
		}
		if r.Method != http.MethodGet && service != quotaService {
			t.Errorf("%s was called with %s: the lister only reads", key, r.Method)
		}
		if r.Header.Get("Authorization") == "" {
			t.Errorf("%s was called without a signature", key)
		}
		for _, name := range []string{"UserName", "RoleName", "InstanceProfileName", "ResourceArns.member.1", "LoadBalancerNames.member.1"} {
			if v := q.Get(name); v != "" {
				key += "/" + v
			}
		}
		for _, name := range []string{"NextToken", "Marker", "continuation-token"} {
			if v := q.Get(name); v != "" {
				key += "#" + v
			}
		}
		body, ok := answers[key]
		if !ok {
			t.Errorf("a call that the test does not know: %s", key)
			w.WriteHeader(http.StatusNotImplemented)
			return
		}
		if refusal, is := strings.CutPrefix(body, "!"); is {
			w.WriteHeader(map[string]int{"403": 403, "404": 404}[refusal[:3]])
			body = refusal[4:]
		}
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	kept := leftoverEndpoint
	t.Cleanup(func() { leftoverEndpoint = kept })
	leftoverEndpoint = func(service, _ string) string { return srv.URL + "/" + service }
	p := New()
	p.client = srv.Client()
	p.ec2 = func(string) string { return srv.URL + "/ec2" }
	p.iam = func() string { return srv.URL + "/iam" }
	return p
}

func kindNamed(t *testing.T, rep *providers.LeftoverReport, name string) providers.LeftoverKind {
	t.Helper()
	for _, k := range rep.Kinds {
		if k.Kind == name {
			return k
		}
	}
	t.Fatalf("the report has no kind %s", name)
	return providers.LeftoverKind{}
}

func TestAWSLeftoversCleanAccount(t *testing.T) {
	if n := packProfile(t).Spec.Naming; n == nil || n.ResourceNamePrefix != defaultNaming || n.TagKeyPrefix != defaultNaming {
		t.Errorf("the pack's naming is %+v, the lister takes %q", n, defaultNaming)
	}
	rep, err := fakeAccount(t, cleanAccount()).ListLeftovers(context.Background(), leftoverSpec())
	if err != nil {
		t.Fatal(err)
	}
	if rep.NamePrefix != leftoverPrefix {
		t.Errorf("name prefix %q, want %q", rep.NamePrefix, leftoverPrefix)
	}
	want := map[string]int{"servers": 1, "volumes": 2, "addresses": 2, "load_balancers": 1, "networks": 1, "security_groups": 1,
		"buckets": 1, "gateways": 0, "endpoints": 0, "identities": 1, "key_pairs": 0, "images": 0,
		"target_groups": 1, "classic_load_balancers": 1, "snapshots": 1}
	if len(rep.Kinds) != len(want) {
		t.Errorf("%d kinds, want %d", len(rep.Kinds), len(want))
	}
	limits := map[string]int{"networks": 5, "addresses": 10}
	for _, k := range rep.Kinds {
		if len(k.Leftovers) != 0 || k.Leftovers == nil || k.Used != want[k.Kind] {
			t.Errorf("%s: used %d, leftovers %#v, want %d and an empty list", k.Kind, k.Used, k.Leftovers, want[k.Kind])
		}
		if limit, has := limits[k.Kind]; has != (k.Limit != nil) || has && *k.Limit != limit {
			t.Errorf("%s: limit %v, want %d (named: %t)", k.Kind, k.Limit, limit, has)
		}
	}
	if k := kindNamed(t, rep, "addresses"); !slices.Equal(k.NotCounted, []string{"eip-free"}) || k.Note == "" {
		t.Errorf("addresses: named apart %v (%q), want eip-free with a note", k.NotCounted, k.Note)
	}
}

func TestAWSLeftoversNamesEveryKind(t *testing.T) {
	tagged := "<tagSet>" + ownTag + "</tagSet>"
	iamTag := "<member><Key>plat/deployment</Key><Value>" + leftoverID + "</Value></member>"
	for _, c := range []struct {
		name, kind, want string
		answers          map[string]string
	}{
		{"server", "servers", "i-1", map[string]string{"ec2:DescribeInstances": ec2Answer("DescribeInstances", "reservationSet",
			"<item><instancesSet><item><instanceId>i-1</instanceId>"+tagged+"</item></instancesSet></item>")}},
		{"volume", "volumes", "vol-1", map[string]string{"ec2:DescribeVolumes": ec2Answer("DescribeVolumes", "volumeSet",
			"<item><volumeId>vol-1</volumeId><status>available</status>"+tagged+"</item>")}},
		{"snapshot on the second page", "snapshots", "snap-1", map[string]string{
			"ec2:DescribeSnapshots": wrap("<snapshotSet><item><snapshotId>snap-0</snapshotId></item></snapshotSet><nextToken>p2</nextToken>", "DescribeSnapshotsResponse"),
			"ec2:DescribeSnapshots#p2": ec2Answer("DescribeSnapshots", "snapshotSet",
				"<item><snapshotId>snap-1</snapshotId>"+tagged+"</item>")}},
		{"target group on the second page", "target_groups", "tg-1", map[string]string{
			"elasticloadbalancing:DescribeTargetGroups": wrap("<TargetGroups/><NextMarker>p2</NextMarker>", "DescribeTargetGroupsResponse", "DescribeTargetGroupsResult"),
			"elasticloadbalancing:DescribeTargetGroups#p2": elbAnswer("DescribeTargetGroups", "TargetGroups",
				"<member><TargetGroupArn>arn-tg-1</TargetGroupArn><TargetGroupName>tg-1</TargetGroupName></member>"),
			"elasticloadbalancing:DescribeTags/arn-tg-1": elbAnswer("DescribeTags", "TagDescriptions", "<member><ResourceArn>arn-tg-1</ResourceArn><Tags>"+iamTag+"</Tags></member>")}},
		{"classic load balancer on the second page", "classic_load_balancers", "a0123", map[string]string{
			"classic:DescribeLoadBalancers":    wrap("<LoadBalancerDescriptions/><NextMarker>p2</NextMarker>", "DescribeLoadBalancersResponse", "DescribeLoadBalancersResult"),
			"classic:DescribeLoadBalancers#p2": elbAnswer("DescribeLoadBalancers", "LoadBalancerDescriptions", "<member><LoadBalancerName>a0123</LoadBalancerName></member>"),
			"classic:DescribeTags/a0123":       elbAnswer("DescribeTags", "TagDescriptions", "<member><LoadBalancerName>a0123</LoadBalancerName><Tags>"+iamTag+"</Tags></member>")}},
		{"address", "addresses", "eip-1", map[string]string{"ec2:DescribeAddresses": ec2Answer("DescribeAddresses", "addressesSet",
			"<item><allocationId>eip-1</allocationId>"+tagged+"</item>")}},
		{"load balancer", "load_balancers", "c0123-gw", map[string]string{
			"elasticloadbalancing:DescribeLoadBalancers": wrap("<member><LoadBalancerArn>arn-1</LoadBalancerArn><LoadBalancerName>c0123-gw</LoadBalancerName></member>",
				"DescribeLoadBalancersResponse", "DescribeLoadBalancersResult", "LoadBalancers"),
			"elasticloadbalancing:DescribeTags/arn-1": elbAnswer("DescribeTags", "TagDescriptions", "<member><ResourceArn>arn-1</ResourceArn><Tags>"+iamTag+"</Tags></member>")}},
		{"network by its name alone", "networks", "vpc-1 (" + leftoverPrefix + "-eu1)", map[string]string{"ec2:DescribeVpcs": ec2Answer("DescribeVpcs", "vpcSet",
			"<item><vpcId>vpc-1</vpcId><tagSet><item><key>Name</key><value>"+leftoverPrefix+"-eu1</value></item></tagSet></item>")}},
		{"security group", "security_groups", "sg-2 (" + leftoverPrefix + "-eu1)", map[string]string{"ec2:DescribeSecurityGroups": ec2Answer("DescribeSecurityGroups", "securityGroupInfo",
			"<item><groupId>sg-2</groupId><groupName>"+leftoverPrefix+"-eu1</groupName></item>")}},
		{"bucket by its name", "buckets", leftoverPrefix + "-obj", map[string]string{"s3:/": wrap("<Buckets><Bucket><Name>"+leftoverPrefix+"-obj</Name></Bucket></Buckets>", "ListAllMyBucketsResult")}},
		{"bucket by its tag", "buckets", "node-boot-1", map[string]string{
			"s3:/":            wrap("<Buckets><Bucket><Name>node-boot-1</Name></Bucket></Buckets>", "ListAllMyBucketsResult"),
			"s3:/node-boot-1": wrap("<Tag><Key>plat/deployment</Key><Value>"+leftoverID+"</Value></Tag>", "Tagging", "TagSet")}},
		{"bucket on the second page", "buckets", leftoverPrefix + "-obj", map[string]string{
			"s3:/":    wrap("<Buckets/><ContinuationToken>p2</ContinuationToken>", "ListAllMyBucketsResult"),
			"s3:/#p2": wrap("<Buckets><Bucket><Name>"+leftoverPrefix+"-obj</Name></Bucket></Buckets>", "ListAllMyBucketsResult")}},
		{"nat gateway", "gateways", "nat-1", map[string]string{"ec2:DescribeNatGateways": ec2Answer("DescribeNatGateways", "natGatewaySet",
			"<item><natGatewayId>nat-1</natGatewayId><state>available</state>"+tagged+"</item>")}},
		{"internet gateway on the second page", "gateways", "igw-1", map[string]string{
			"ec2:DescribeInternetGateways": wrap("<internetGatewaySet/><nextToken>p2</nextToken>", "DescribeInternetGatewaysResponse"),
			"ec2:DescribeInternetGateways#p2": ec2Answer("DescribeInternetGateways", "internetGatewaySet",
				"<item><internetGatewayId>igw-1</internetGatewayId>"+tagged+"</item>")}},
		{"endpoint", "endpoints", "vpce-1", map[string]string{"ec2:DescribeVpcEndpoints": ec2Answer("DescribeVpcEndpoints", "vpcEndpointSet",
			"<item><vpcEndpointId>vpce-1</vpcEndpointId>"+tagged+"</item>")}},
		{"user by its name", "identities", "User/" + leftoverPrefix + "-obj", map[string]string{"iam:ListUsers": iamAnswer("ListUsers", "Users",
			"<member><UserName>"+leftoverPrefix+"-obj</UserName></member>")}},
		{"role without the prefix", "identities", "Role/node-identity-1", map[string]string{
			"iam:ListRoles":                    iamAnswer("ListRoles", "Roles", "<member><RoleName>node-identity-1</RoleName></member>"),
			"iam:ListRoleTags/node-identity-1": iamAnswer("ListRoleTags", "Tags", iamTag)}},
		{"instance profile without the prefix", "identities", "InstanceProfile/node-identity-1", map[string]string{
			"iam:ListInstanceProfiles":                    iamAnswer("ListInstanceProfiles", "InstanceProfiles", "<member><InstanceProfileName>node-identity-1</InstanceProfileName></member>"),
			"iam:ListInstanceProfileTags/node-identity-1": iamAnswer("ListInstanceProfileTags", "Tags", iamTag)}},
		{"key pair", "key_pairs", "key-1 (" + leftoverPrefix + ")", map[string]string{"ec2:DescribeKeyPairs": ec2Answer("DescribeKeyPairs", "keySet",
			"<item><keyPairId>key-1</keyPairId><keyName>"+leftoverPrefix+"</keyName></item>")}},
		{"image", "images", "ami-1 (seed)", map[string]string{"ec2:DescribeImages": ec2Answer("DescribeImages", "imagesSet",
			"<item><imageId>ami-1</imageId><name>seed</name>"+tagged+"</item>")}},
	} {
		t.Run(c.name, func(t *testing.T) {
			answers := cleanAccount()
			maps.Copy(answers, c.answers)
			rep, err := fakeAccount(t, answers).ListLeftovers(context.Background(), leftoverSpec())
			if err != nil {
				t.Fatal(err)
			}
			for _, k := range rep.Kinds {
				want := []string{}
				if k.Kind == c.kind {
					want = []string{c.want}
				}
				if !slices.Equal(k.Leftovers, want) {
					t.Errorf("%s: leftovers %q, want %q", k.Kind, k.Leftovers, want)
				}
			}
		})
	}
}

// A disk that is in no use is the deployment's only where it says so. One that
// names no deployment is named apart, one of another deployment is not named.
func TestAWSLeftoversFreeDisks(t *testing.T) {
	disk := func(id, status, tags string) string {
		return "<item><volumeId>" + id + "</volumeId><status>" + status + "</status><tagSet>" + tags + "</tagSet></item>"
	}
	answers := cleanAccount()
	answers["ec2:DescribeVolumes"] = ec2Answer("DescribeVolumes", "volumeSet", disk("vol-own", "available", driverTag+ownTag)+
		disk("vol-unnamed", "available", driverTag)+disk("vol-plain", "available", "")+disk("vol-other", "available", driverTag+otherTag)+disk("vol-used", "in-use", driverTag))
	renamed := leftoverSpec()
	renamed.Creds = fixtureCreds()
	renamed.Creds.Raw = maps.Clone(renamed.Creds.Raw)
	renamed.Creds.Raw["tag_key_prefix"] = "lab" // the storage driver's tag keeps its own key
	for name, spec := range map[string]providers.LeftoverSpec{"the pack's tag key": leftoverSpec(), "another tag key": renamed} {
		rep, err := fakeAccount(t, answers).ListLeftovers(context.Background(), spec)
		if err != nil {
			t.Fatal(err)
		}
		k := kindNamed(t, rep, "volumes")
		if !slices.Equal(k.Leftovers, []string{"vol-own"}) || !slices.Equal(k.NotCounted, []string{"vol-plain", "vol-unnamed"}) || !strings.Contains(k.Note, "name no deployment") {
			t.Errorf("%s: leftovers %q, named apart %q (%q); want vol-own, and vol-plain and vol-unnamed with a note", name, k.Leftovers, k.NotCounted, k.Note)
		}
	}
}

func TestAWSLeftoversFailsClosed(t *testing.T) {
	refused := "!403 <Error><Code>AccessDenied</Code></Error>"
	type failure struct {
		name, key, answer, want string
	}
	var cases []failure
	for key := range cleanAccount() {
		want := strings.NewReplacer("s3:/other", "s3:GetBucketTagging other", "s3:/", "s3:ListBuckets",
			"servicequotas:", "servicequotas:GetServiceQuota ", "ListRoleTags/service", "ListRoleTags", "classic:", "elasticloadbalancing:",
			"DescribeTags/arn-other", "DescribeTags", "DescribeTags/tg-other", "DescribeTags", "DescribeTags/other", "DescribeTags").Replace(key)
		cases = append(cases, failure{"refused " + key, key, refused, want})
	}
	vpcs := func(inner string) string { return wrap(inner, "DescribeVpcsResponse") }
	cases = append(cases,
		failure{"not XML", "ec2:DescribeVpcs", "<html", "ec2:DescribeVpcs"},
		failure{"another answer", "ec2:DescribeVpcs", "<html/>", "ec2:DescribeVpcs"},
		failure{"no list", "ec2:DescribeVpcs", vpcs(""), "ec2:DescribeVpcs"},
		failure{"a page that repeats itself", "ec2:DescribeVpcs", vpcs("<vpcSet><item><vpcId>v</vpcId></item></vpcSet><nextToken>p2</nextToken>"), "list networks"},
		failure{"a list without an end", "ec2:DescribeVpcs", vpcs("<vpcSet/><nextToken>p2</nextToken>"), "does not end"},
		failure{"a cut list that names no next page", "iam:ListUsers", wrap("<Users/><IsTruncated>true</IsTruncated>", "ListUsersResponse", "ListUsersResult"), "iam:ListUsers"},
		failure{"tags of a load balancer missing", "elasticloadbalancing:DescribeTags/arn-other", elbAnswer("DescribeTags", "TagDescriptions", ""), "arn-other"},
		failure{"a limit without a value", "servicequotas:vpc", `{"Quota":{}}`, "servicequotas:GetServiceQuota"},
		failure{"a bucket that is gone", "s3:/other", "!404 <Error><Code>NoSuchBucket</Code></Error>", "s3:GetBucketTagging"},
	)
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			answers := cleanAccount()
			answers[c.key] = c.answer
			if strings.Contains(c.answer, "p2") {
				answers[c.key+"#p2"] = c.answer
			}
			rep, err := fakeAccount(t, answers).ListLeftovers(context.Background(), leftoverSpec())
			if err == nil || rep != nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("report %v, error %v, want no report and an error that names %q", rep, err, c.want)
			}
		})
	}
	t.Run("a lost page", func(t *testing.T) {
		answers := cleanAccount()
		answers["ec2:DescribeVpcs"] = vpcs("<vpcSet/><nextToken>p2</nextToken>")
		answers["ec2:DescribeVpcs#p2"] = refused
		if _, err := fakeAccount(t, answers).ListLeftovers(context.Background(), leftoverSpec()); err == nil || !strings.Contains(err.Error(), "ec2:DescribeVpcs") {
			t.Errorf("error %v, want one that names ec2:DescribeVpcs", err)
		}
	})
	for name, change := range map[string]func(*providers.LeftoverSpec){
		"no region":        func(s *providers.LeftoverSpec) { s.CloudRegion = "" },
		"no domain":        func(s *providers.LeftoverSpec) { s.SovereignFQDN = "" },
		"no deployment id": func(s *providers.LeftoverSpec) { s.DeploymentID = "0123" },
		"no credentials":   func(s *providers.LeftoverSpec) { s.Creds = providers.ProviderCreds{} },
	} {
		t.Run(name, func(t *testing.T) {
			spec := leftoverSpec()
			change(&spec)
			if rep, err := New().ListLeftovers(context.Background(), spec); err == nil {
				t.Errorf("report %v without an error", rep)
			}
		})
	}
}
