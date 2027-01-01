// leftovers.go — the read-only leftover lister (providers.LeftoverLister).
// It lists the kinds of ListLeftovers and names what the wiped deployment
// left. It makes calls that list or describe, no other.
//
// A leftover carries the deployment's identity: the module's default tag
// (<tag key prefix>/deployment = the deployment id), or, for a kind that
// carries a name, the module's name prefix. The tag finds what the name does
// not: the node identities and the first-boot bucket have fixed name prefixes.
// The storage driver of a cluster tags its disks with volumeDeploymentTag. A free
// disk or a free address that names no deployment is named apart
// (LeftoverKind.NotCounted) and never counted.
//
// The kinds are listed in the region LeftoverSpec.CloudRegion, where the
// module builds everything it builds; the identities are the account's.
// Every page of an answer is read. Fail closed: a refused call, an answer that
// does not decode or lacks its list, a page that repeats an item, or a list
// that does not end is an error that names the call, and no report.
//
// Credentials: aws_access_key and aws_secret_key. resource_name_prefix and
// tag_key_prefix are read from the same document; empty means the naming of
// the pack's profile.yaml, as in the module.

package aws

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

var _ providers.LeftoverLister = (*Provider)(nil)

const (
	// defaultNaming is naming.resourceNamePrefix and naming.tagKeyPrefix of
	// the pack's profile.yaml; a test holds the two equal.
	defaultNaming = "plat"

	iamRegion              = "us-east-1"
	elbService, elbVersion = "elasticloadbalancing", "2015-12-01"
	classicVersion         = "2012-06-01" // the version that lists the classic load balancers
	s3Service              = "s3"
	quotaService           = "servicequotas"
	quotaTarget            = "ServiceQuotasV20190624.GetServiceQuota"

	// tagsPerCall is the most items one elasticloadbalancing:DescribeTags takes.
	tagsPerCall = 20
)

// leftoverEndpoint is the address of a service that has no field in Provider,
// as ec2 and iam have. A package variable only so tests can point it at a test
// server.
var leftoverEndpoint = func(service, region string) string {
	return "https://" + service + "." + region + ".amazonaws.com"
}

// sweep is one listing: the account, the region and the deployment's identity.
type sweep struct {
	p                    *Provider
	creds                credentials
	region               string
	tagKey, deploymentID string
	namePrefix           string
}

// resource is one listed item. free is set where the item is in no use and
// names no deployment: it is named apart.
type resource struct {
	id, name string
	tags     map[string]string
	arn      string // of an item of the load balancing
	network  string // the network that an internet gateway is attached to
	busy     string // why a sweep must not ask for its deletion yet

	free bool
}

// deploymentTagKey is the key of the tag that holds the deployment id.
func deploymentTagKey(creds providers.ProviderCreds) string {
	return cmp.Or(creds.Get("tag_key_prefix"), defaultNaming) + "/deployment"
}

// deploymentNamePrefix is what the names of a deployment's items begin with.
func deploymentNamePrefix(creds providers.ProviderCreds, fqdn, id string) string {
	return cmp.Or(creds.Get("resource_name_prefix"), defaultNaming) + "-" + strings.ReplaceAll(fqdn, ".", "-") + "-" + shortID(id)
}

// label is the id with the name, where the id does not end in it.
func (r resource) label() string {
	name := cmp.Or(r.name, r.tags["Name"])
	if name == "" || strings.HasSuffix(r.id, name) {
		return r.id
	}
	return r.id + " (" + name + ")"
}

// ListLeftovers implements providers.LeftoverLister.
func (p *Provider) ListLeftovers(ctx context.Context, spec providers.LeftoverSpec) (*providers.LeftoverReport, error) {
	if len(spec.DeploymentID) < 8 || spec.SovereignFQDN == "" || spec.CloudRegion == "" {
		return nil, errors.New("aws leftovers: the deployment id (at least 8 characters), the domain of the Sovereign and the cloud region are all needed to find its resources")
	}
	c, err := credentialsOf(spec.Creds)
	if err != nil {
		return nil, fmt.Errorf("aws leftovers: %w", err)
	}
	s := sweep{
		p: p, creds: c, region: spec.CloudRegion, deploymentID: spec.DeploymentID,
		tagKey:     deploymentTagKey(spec.Creds),
		namePrefix: deploymentNamePrefix(spec.Creds, spec.SovereignFQDN, spec.DeploymentID),
	}
	kinds := []struct {
		name  string
		list  func(context.Context) ([]resource, error)
		quota [2]string // the service and the code of the kind's limit
		note  string    // what a free item that is named apart is
	}{
		{name: "servers", list: s.ec2("DescribeInstances", "reservationSet/item/instancesSet/item", "instanceId", "", "instanceState/name", "terminated", "")},
		{name: "volumes", list: s.volumes, note: "disks that are in no use and name no deployment"},
		{name: "snapshots", list: s.ec2("DescribeSnapshots", "snapshotSet/item", "snapshotId", "", "", "", "Owner.1=self")},
		{name: "addresses", list: s.addresses, quota: [2]string{"ec2", "L-0263D0A3"}, note: "addresses that are in no use and carry no deployment tag"},
		{name: "load_balancers", list: s.loadBalancers},
		{name: "target_groups", list: s.targetGroups},
		{name: "classic_load_balancers", list: s.balancing(classicVersion, "DescribeLoadBalancers", "LoadBalancerDescriptions", "LoadBalancerName", "LoadBalancerName", "LoadBalancerName")},
		{name: "networks", list: s.ec2("DescribeVpcs", "vpcSet/item", "vpcId", "", "", "", ""), quota: [2]string{"vpc", "L-F678F1CE"}},
		{name: "security_groups", list: s.ec2("DescribeSecurityGroups", "securityGroupInfo/item", "groupId", "groupName", "", "", "")},
		{name: "buckets", list: s.buckets},
		{name: "gateways", list: join(
			s.ec2("DescribeNatGateways", "natGatewaySet/item", "natGatewayId", "", "state", "deleted", ""),
			s.ec2("DescribeInternetGateways", "internetGatewaySet/item", "internetGatewayId", "", "", "", ""))},
		{name: "endpoints", list: s.ec2("DescribeVpcEndpoints", "vpcEndpointSet/item", "vpcEndpointId", "", "state", "deleted", "")},
		{name: "identities", list: join(
			s.identities("ListUsers", "Users", "UserName", "ListUserTags"),
			s.identities("ListRoles", "Roles", "RoleName", "ListRoleTags"),
			s.identities("ListInstanceProfiles", "InstanceProfiles", "InstanceProfileName", "ListInstanceProfileTags"))},
		{name: "key_pairs", list: s.ec2("DescribeKeyPairs", "keySet/item", "keyPairId", "keyName", "", "", onePage)},
		{name: "images", list: s.ec2("DescribeImages", "imagesSet/item", "imageId", "name", "", "", "Owner.1=self")},
	}
	rep := &providers.LeftoverReport{NamePrefix: s.namePrefix}
	for _, k := range kinds {
		found, err := k.list(ctx)
		if err != nil {
			return nil, fmt.Errorf("aws leftovers: list %s: %w", k.name, err)
		}
		kind, err := s.judge(k.name, found)
		if err != nil {
			return nil, err
		}
		if len(kind.NotCounted) > 0 {
			kind.Note = k.note
		}
		if k.quota[0] != "" {
			limit, err := s.quota(ctx, k.quota[0], k.quota[1])
			if err != nil {
				return nil, fmt.Errorf("aws leftovers: limit of %s: %w", k.name, err)
			}
			kind.Limit = &limit
		}
		rep.Kinds = append(rep.Kinds, kind)
	}
	return rep, nil
}

// judge sorts the listed items of one kind into the deployment's and the rest.
func (s sweep) judge(kind string, found []resource) (providers.LeftoverKind, error) {
	k := providers.LeftoverKind{Kind: kind, Used: len(found), Leftovers: []string{}}
	seen := map[string]bool{}
	for _, r := range found {
		if r.id == "" || seen[r.id] {
			return k, fmt.Errorf("aws leftovers: list %s: the answer names the item %q twice or without an id", kind, r.id)
		}
		seen[r.id] = true
		switch {
		case r.tags[s.tagKey] == s.deploymentID || s.ownsName(cmp.Or(r.name, r.tags["Name"])):
			k.Leftovers = append(k.Leftovers, r.label())
		case r.free:
			k.NotCounted = append(k.NotCounted, r.label())
		}
	}
	sort.Strings(k.Leftovers)
	sort.Strings(k.NotCounted)
	return k, nil
}

// ownsName says whether name is the deployment's. Without a prefix none is.
func (s sweep) ownsName(name string) bool {
	return s.namePrefix != "" && (name == s.namePrefix || strings.HasPrefix(name, s.namePrefix+"-"))
}

// join lists several calls as one kind.
func join(lists ...func(context.Context) ([]resource, error)) func(context.Context) ([]resource, error) {
	return func(ctx context.Context) ([]resource, error) {
		var out []resource
		for _, list := range lists {
			found, err := list(ctx)
			if err != nil {
				return nil, err
			}
			out = append(out, found...)
		}
		return out, nil
	}
}

// onePage marks an ec2 call that takes no page size and answers in one page.
const onePage = "one page"

// ec2 lists one kind of the compute service. items is the path of the items in
// the answer; id, name and state are paths in an item (empty: none); an item
// in the state gone (several: "a|b") no longer exists. extra is a further parameter or onePage.
func (s sweep) ec2(action, items, id, name, state, gone, extra string) func(context.Context) ([]resource, error) {
	return func(ctx context.Context) ([]resource, error) {
		found, err := s.ec2Items(ctx, action, items, extra)
		if err != nil {
			return nil, err
		}
		var out []resource
		for _, it := range found {
			if gone != "" && slices.Contains(strings.Split(gone, "|"), it.text(state)) {
				continue
			}
			out = append(out, resource{id: it.text(id), name: it.text(name), tags: it.tags("tagSet/item", "key", "value"), network: it.text("attachmentSet/item/vpcId")})
		}
		return out, nil
	}
}

func (s sweep) ec2Items(ctx context.Context, action, items, extra string) ([]node, error) {
	q := url.Values{}
	if extra != onePage {
		q.Set("MaxResults", ec2PageSize)
		if k, v, ok := strings.Cut(extra, "="); ok {
			q.Set(k, v)
		}
	}
	list, _, _ := strings.Cut(items, "/")
	return s.pages(ctx, call{service: ec2Service, version: ec2Version, action: action}, q, "NextToken", items, list,
		func(root node) (string, error) { return root.text("nextToken"), nil })
}

func (s sweep) volumes(ctx context.Context) ([]resource, error) {
	found, err := s.ec2Items(ctx, "DescribeVolumes", "volumeSet/item", "")
	if err != nil {
		return nil, err
	}
	var out []resource
	for _, it := range found {
		tags := it.tags("tagSet/item", "key", "value")
		tags[s.tagKey] = cmp.Or(tags[s.tagKey], tags[volumeDeploymentTag])
		r := resource{id: it.text("volumeId"), tags: tags}
		if state := it.text("status"); state != volumeFree {
			r.busy = "its state is " + state
		}
		r.free = tags[s.tagKey] == "" && r.busy == ""
		out = append(out, r)
	}
	return out, nil
}

func (s sweep) addresses(ctx context.Context) ([]resource, error) {
	found, err := s.ec2Items(ctx, "DescribeAddresses", "addressesSet/item", onePage)
	if err != nil {
		return nil, err
	}
	var out []resource
	for _, it := range found {
		out = append(out, resource{id: it.text("allocationId"), tags: it.tags("tagSet/item", "key", "value"), free: it.text("associationId") == ""})
	}
	return out, nil
}

func (s sweep) loadBalancers(ctx context.Context) ([]resource, error) {
	return s.balancing(elbVersion, "DescribeLoadBalancers", "LoadBalancers", "LoadBalancerName", "LoadBalancerArn", "ResourceArn")(ctx)
}

// targetGroups lists what the load balancers send to.
func (s sweep) targetGroups(ctx context.Context) ([]resource, error) {
	return s.balancing(elbVersion, "DescribeTargetGroups", "TargetGroups", "TargetGroupName", "TargetGroupArn", "ResourceArn")(ctx)
}

// balancing lists one kind of the load balancers' service with its tags. list is
// the list in the answer of action, name and key are fields of an item, and
// tagged is the field that holds the key in an answer of DescribeTags, whose
// parameter is its plural.
func (s sweep) balancing(version, action, list, name, key, tagged string) func(context.Context) ([]resource, error) {
	return func(ctx context.Context) ([]resource, error) {
		result := action + "Result/"
		found, err := s.pages(ctx, call{service: elbService, version: version, action: action}, url.Values{}, "Marker", result+list+"/member", result+list,
			func(root node) (string, error) { return root.text(result + "NextMarker"), nil })
		if err != nil {
			return nil, err
		}
		var out []resource
		for part := range slices.Chunk(found, tagsPerCall) {
			q := url.Values{}
			for i, it := range part {
				q.Set(tagged+"s.member."+strconv.Itoa(i+1), it.text(key))
			}
			c := call{service: elbService, version: version, action: "DescribeTags"}
			root, err := s.query(ctx, c, q)
			if err != nil {
				return nil, err
			}
			tags := map[string]map[string]string{}
			for _, d := range root.all("DescribeTagsResult/TagDescriptions/member") {
				tags[d.text(tagged)] = d.tags("Tags/member", "Key", "Value")
			}
			for _, it := range part {
				t, ok := tags[it.text(key)]
				if !ok {
					return nil, fmt.Errorf("%s: the answer lacks the tags of %q", c, it.text(key))
				}
				out = append(out, resource{id: it.text(name), arn: it.text(key), tags: t})
			}
		}
		return out, nil
	}
}

// identities lists one kind of identity. The tags are read for a name that
// does not say already that the identity is the deployment's.
func (s sweep) identities(action, list, nameKey, tagsAction string) func(context.Context) ([]resource, error) {
	return func(ctx context.Context) ([]resource, error) {
		found, err := s.iamPages(ctx, action, url.Values{}, list)
		if err != nil {
			return nil, err
		}
		var out []resource
		for _, it := range found {
			name := it.text(nameKey)
			r := resource{id: strings.TrimSuffix(nameKey, "Name") + "/" + name, name: name}
			if !s.ownsName(name) {
				tags, err := s.iamPages(ctx, tagsAction, url.Values{nameKey: {name}}, "Tags")
				if err != nil {
					return nil, err
				}
				r.tags = tagMap(tags, "Key", "Value")
			}
			out = append(out, r)
		}
		return out, nil
	}
}

func (s sweep) iamPages(ctx context.Context, action string, q url.Values, list string) ([]node, error) {
	result := action + "Result/"
	return s.pages(ctx, call{service: iamService, version: iamVersion, action: action}, q, "Marker", result+list+"/member", result+list,
		func(root node) (string, error) {
			marker := root.text(result + "Marker")
			if root.text(result+"IsTruncated") == "true" && marker == "" {
				return "", errors.New("the answer is cut and names no next page")
			}
			return marker, nil
		})
}

// buckets lists the buckets of the region. The tags are read for a name that
// does not say already that the bucket is the deployment's.
func (s sweep) buckets(ctx context.Context) ([]resource, error) {
	var out []resource
	q := url.Values{"bucket-region": {s.region}, "max-buckets": {"1000"}}
	for range maxPages {
		root, _, err := s.s3(ctx, "ListBuckets", "/", q, "ListAllMyBucketsResult", "")
		if err != nil {
			return nil, err
		}
		if len(root.all("Buckets")) == 0 {
			return nil, errors.New("s3:ListBuckets: the answer has no list Buckets")
		}
		for _, b := range root.all("Buckets/Bucket") {
			r := resource{id: b.text("Name"), name: b.text("Name")}
			if r.id != "" && !s.ownsName(r.id) {
				tagging, none, err := s.s3(ctx, "GetBucketTagging "+r.id, "/"+r.id, url.Values{"tagging": {""}}, "Tagging", "NoSuchTagSet")
				if err != nil {
					return nil, err
				}
				if !none {
					r.tags = tagging.tags("TagSet/Tag", "Key", "Value")
				}
			}
			out = append(out, r)
		}
		token := root.text("ContinuationToken")
		if token == "" {
			return out, nil
		}
		q.Set("continuation-token", token)
	}
	return nil, fmt.Errorf("s3:ListBuckets: the list does not end after %d pages", maxPages)
}

// s3 sends one signed read of the object storage. none is true when the cloud
// answers with the error code absent, which says that there is nothing to read.
func (s sweep) s3(ctx context.Context, action, path string, q url.Values, root, absent string) (answer node, none bool, err error) {
	status, body, err := s.s3Send(ctx, http.MethodGet, path, q, nil)
	if err != nil {
		return node{}, false, fmt.Errorf("s3:%s: %w", action, err)
	}
	if status == http.StatusNotFound && absent != "" {
		var refusal node
		if xml.Unmarshal(body, &refusal) == nil && refusal.text("Code") == absent {
			return node{}, true, nil
		}
	}
	answer, err = parse(status, body, root)
	if err != nil {
		return node{}, false, fmt.Errorf("s3:%s: %w", action, err)
	}
	return answer, false, nil
}

// s3Send sends one signed call to the object storage.
func (s sweep) s3Send(ctx context.Context, method, path string, q url.Values, body []byte) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, leftoverEndpoint(s3Service, s.region)+path, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.URL.RawQuery = canonicalQuery(q.Encode())
	req.Header.Set("X-Amz-Content-Sha256", hexSHA256(body))
	if body != nil {
		req.Header.Set("X-Amz-Checksum-Sha256", checksum(body))
	}
	return s.send(req, body, s3Service, s.region)
}

// quota reads the number that the account may hold of one kind.
func (s sweep) quota(ctx context.Context, service, code string) (int, error) {
	limit, err := func() (int, error) {
		body, err := json.Marshal(map[string]string{"ServiceCode": service, "QuotaCode": code})
		if err != nil {
			return 0, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, leftoverEndpoint(quotaService, s.region)+"/", bytes.NewReader(body))
		if err != nil {
			return 0, err
		}
		req.Header.Set("Content-Type", "application/x-amz-json-1.1")
		req.Header.Set("X-Amz-Target", quotaTarget)
		status, answer, err := s.send(req, body, quotaService, s.region)
		if err != nil {
			return 0, err
		}
		if status != http.StatusOK {
			return 0, fmt.Errorf("status %d: %s", status, snippet(answer))
		}
		var got struct {
			Quota struct{ Value *float64 }
		}
		if err := json.Unmarshal(answer, &got); err != nil {
			return 0, fmt.Errorf("the answer cannot be read: %w", err)
		}
		if got.Quota.Value == nil {
			return 0, errors.New("the answer names no value")
		}
		return int(*got.Quota.Value), nil
	}()
	if err != nil {
		return 0, fmt.Errorf("%s:GetServiceQuota %s/%s: %w", quotaService, service, code, err)
	}
	return limit, nil
}

// call is one action of a service with the vendor's query interface. Its text
// is the name of the permission that the call needs.
type call struct{ service, version, action string }

func (c call) String() string { return c.service + ":" + c.action }

// pages reads every page of c and returns the items at the path items. list is
// the path of the list itself, which every answer must hold, also an empty one.
// next returns what names the next page, sent as the parameter tokenParam.
func (s sweep) pages(ctx context.Context, c call, q url.Values, tokenParam, items, list string, next func(node) (string, error)) ([]node, error) {
	var out []node
	for range maxPages {
		root, err := s.query(ctx, c, q)
		if err != nil {
			return nil, err
		}
		if len(root.all(list)) == 0 {
			return nil, fmt.Errorf("%s: the answer has no list %s", c, list)
		}
		out = append(out, root.all(items)...)
		token, err := next(root)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", c, err)
		}
		if token == "" {
			return out, nil
		}
		q.Set(tokenParam, token)
	}
	return nil, fmt.Errorf("%s: the list does not end after %d pages", c, maxPages)
}

// query sends one signed call of the vendor's query interface.
func (s sweep) query(ctx context.Context, c call, q url.Values) (node, error) {
	q.Set("Action", c.action)
	q.Set("Version", c.version)
	base, region := leftoverEndpoint(c.service, s.region), s.region
	switch c.service {
	case ec2Service:
		base = s.p.ec2(region)
	case iamService:
		base, region = s.p.iam(), iamRegion
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/", nil)
	if err != nil {
		return node{}, fmt.Errorf("%s: %w", c, err)
	}
	req.URL.RawQuery = canonicalQuery(q.Encode())
	status, body, err := s.send(req, nil, c.service, region)
	if err != nil {
		return node{}, fmt.Errorf("%s: %w", c, err)
	}
	root, err := parse(status, body, c.action+"Response")
	if err != nil {
		return node{}, fmt.Errorf("%s: %w", c, err)
	}
	return root, nil
}

// send signs req, sends it and reads its answer.
func (s sweep) send(req *http.Request, body []byte, service, region string) (int, []byte, error) {
	if _, err := sign(req, body, s.creds, region, service, s.p.now()); err != nil {
		return 0, nil, err
	}
	resp, err := s.p.client.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("the cloud did not answer: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	answer, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswerBytes))
	if err != nil {
		return 0, nil, fmt.Errorf("the answer cannot be read: %w", err)
	}
	return resp.StatusCode, answer, nil
}

// parse reads an answer whose outermost element must be root.
func parse(status int, body []byte, root string) (node, error) {
	if status != http.StatusOK {
		return node{}, fmt.Errorf("status %d: %s", status, snippet(body))
	}
	var n node
	if err := xml.Unmarshal(body, &n); err != nil {
		return node{}, fmt.Errorf("the answer cannot be read: %w", err)
	}
	if n.XMLName.Local != root {
		return node{}, fmt.Errorf("the answer cannot be read: it is %q, not %q", n.XMLName.Local, root)
	}
	return n, nil
}

// node is one element of an answer. The answers of four services are read by
// path instead of by a type for each.
type node struct {
	XMLName  xml.Name
	Text     string `xml:",chardata"`
	Children []node `xml:",any"`
}

// all returns the elements at path, a list of local names joined by "/".
func (n node) all(path string) []node {
	level := []node{n}
	for name := range strings.SplitSeq(path, "/") {
		var below []node
		for _, l := range level {
			for _, c := range l.Children {
				if c.XMLName.Local == name {
					below = append(below, c)
				}
			}
		}
		level = below
	}
	return level
}

// text returns the text of the first element at path, "" when there is none.
func (n node) text(path string) string {
	if at := n.all(path); len(at) > 0 {
		return strings.TrimSpace(at[0].Text)
	}
	return ""
}

func (n node) tags(path, key, value string) map[string]string {
	return tagMap(n.all(path), key, value)
}

func tagMap(items []node, key, value string) map[string]string {
	out := map[string]string{}
	for _, t := range items {
		out[t.text(key)] = t.text(value)
	}
	return out
}
