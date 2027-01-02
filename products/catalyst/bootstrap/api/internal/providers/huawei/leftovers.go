// leftovers.go — the read-only leftover lister (providers.LeftoverLister).
// It lists every kind the module infra/providers/huawei creates, in the whole
// project, and names what the wiped deployment left. It never deletes.
//
// A leftover is a resource that carries the deployment's identity in its name
// (deployment_scope.go), or a detached CSI volume (pvc-*, available, no
// attachment) whose metadata does not name another deployment: the wipe takes
// every such volume. One whose metadata names no deployment says so. An address
// that is DOWN with no port and carries no name of the deployment belongs to
// somebody else: the wipe never releases it, so it is named apart
// (LeftoverKind.NotCounted) and never counted. The bastion's is not named.
// Paging: every kind is read to the last page of its list. The call takes a page
// size, or the answer links the next page (the users).
// Fail closed: a transport error, a status other than 200, an answer without
// its list or that does not decode, a "count" above the number of items read,
// users without the links that name the next page, or a page that repeats an
// item or itself ends the call with an error and no report.
// The one exception is a cloud that publishes no identity API or no scaling API
// (noSuchAPI): it has no such object to list, which is a note.
// Credentials: huawei_access_key, huawei_secret_key, huawei_project_id and
// huawei_region (the variables document), or access_key, secret_key,
// project_id and region; and the settings the engine stamps from the
// installation document (provisioner.CloudCallKeys). A missing region or
// setting is refused before any request (callSettings).

package huawei

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

var _ providers.LeftoverLister = (*Provider)(nil)

// obsEndpointFor is the object-storage host of a region. A package variable
// only so tests can point it at a test server.
var obsEndpointFor = func(region, domain string) string {
	return fmt.Sprintf("obs.%s.%s", region, domain)
}

// verdict is what a listed resource is to the wiped deployment.
type verdict int

const (
	otherUse     verdict = iota // not the deployment's, or in use: not named
	leftover                    // the deployment's: counted
	notCountedAs                // abandoned by somebody else: named apart
)

// paging is how a listing call takes the start of the next page.
type paging int

const (
	byMarker     paging = iota // marker = the id of the last item read, a key pair's name
	byPage                     // offset = the page number, the first is 1
	byOffset                   // offset = the number of items read
	byLink                     // the query of the answer's links.next, null on the last page
	byOffset100                // byOffset, for a service that gives at most 100 items a page
	byPageNumber               // page = the page number, the first is 1, and pagesize
	unpaged                    // one answer holds the whole list
)

// leftoverPageSize is the page size asked of every call that takes one.
const leftoverPageSize = 200

// size is the page size a listing asks for.
func (p paging) size() int {
	if p == byOffset100 || p == byPageNumber {
		return 100
	}
	return leftoverPageSize
}

// optionalServices are the services that a cloud may not offer, with the note of
// the report: where the gateway publishes none (noSuchAPI), there is nothing to
// list. Of a service every cloud has, the same answer is a failed list.
var optionalServices = map[string]string{
	"iam": noIdentityNote,
	"ims": "this cloud has no image API: nothing to list",
	"cce": "this cloud has no managed cluster API: nothing to list",
	"rds": "this cloud has no database API: nothing to list",
	"waf": "this cloud has no web application firewall API: nothing to list",
}

const (
	noIdentityNote = "this cloud has no identity API: nothing to list"
	noScalingNote  = "this cloud has no scaling API: nothing to list"
)

// sweepScope is the wiped deployment as the sweep knows it: by the scope of
// its names, and by the first 8 characters of its id, which the metadata of a
// CSI volume carries in the cluster's name.
type sweepScope struct {
	deploymentScope
	dep8 string
	// ids are the objects of the deployment in the earlier lists of a kind (readLists).
	ids map[string]bool
}

// own reports whether a name is the deployment's. The scope never selects a
// name that holds "bastion", so that no call deletes one; the sweep deletes
// nothing and counts it.
func (s sweepScope) own(name string) bool {
	return s.owns(name) || name == s.prefix || strings.HasPrefix(name, s.prefix+"-")
}

// leftoverListing is one listing call: the report kind, the service, the
// path ({p} is the project id), the key of the list in the answer, how it
// pages, and the rule that returns an item's label and its verdict.
type leftoverListing struct {
	kind, service, path, key string
	paging                   paging
	pick                     func(item map[string]any, of sweepScope) (string, verdict)
}

func itemString(item map[string]any, key string) string {
	s, _ := item[key].(string)
	return s
}

// keyPair is the key pair of an item of their list, which has no other field.
func keyPair(item map[string]any) map[string]any {
	kp, _ := item["keypair"].(map[string]any)
	return kp
}

func leftoverByName(item map[string]any, of sweepScope) (string, verdict) {
	name := itemString(item, "name")
	if of.own(name) {
		return name, leftover
	}
	return name, otherUse
}

// leftoverVolume counts a detached CSI volume unless its metadata names only
// other deployments. The storage driver writes no deployment on a volume, so
// one that names none may be this deployment's: it counts, and its label says
// that it names none.
func leftoverVolume(it map[string]any, of sweepScope) (string, verdict) {
	name := itemString(it, "name")
	if of.own(name) {
		return name, leftover
	}
	att, _ := it["attachments"].([]any)
	if !strings.HasPrefix(name, "pvc-") || itemString(it, "status") != "available" || len(att) != 0 {
		return name, otherUse
	}
	meta, _ := it["metadata"].(map[string]any)
	label, v := name+" (names no deployment)", leftover
	for key := range meta {
		value := itemString(meta, key)
		if strings.Contains(value, of.dep8) {
			return name, leftover
		}
		if strings.HasPrefix(value, "catalyst-") {
			label, v = name, notCountedAs
		}
	}
	return label, v
}

func leftoverAddress(it map[string]any, of sweepScope) (string, verdict) {
	e := rawPublicIP{Address: itemString(it, "public_ip_address"), BandwidthName: itemString(it, "bandwidth_name")}
	switch {
	case of.own(e.BandwidthName):
		return e.Address, leftover
	case itemString(it, "status") != "DOWN" || itemString(it, "port_id") != "" || isProtectedBastionEIP(e):
		return e.Address, otherUse
	case e.BandwidthName == "":
		return e.Address + " (no bandwidth name)", notCountedAs
	default:
		return fmt.Sprintf("%s (bandwidth %q)", e.Address, e.BandwidthName), notCountedAs
	}
}

var leftoverListings = []leftoverListing{
	{"servers", "ecs", "/v1/{p}/cloudservers/detail", "servers", byPage, leftoverByName},
	{"volumes", "evs", "/v2/{p}/cloudvolumes/detail", "volumes", byOffset, leftoverVolume},
	{"addresses", "vpc", "/v1/{p}/publicips", "publicips", byMarker, leftoverAddress},
	{"load_balancers", "elb", "/v3/{p}/elb/loadbalancers", "loadbalancers", byMarker, leftoverByName},
	{"nat_gateways", "nat", "/v2/{p}/nat_gateways", "nat_gateways", byMarker, leftoverByName},
	{"networks", "vpc", "/v1/{p}/vpcs", "vpcs", byMarker, leftoverByName},
	{"security_groups", "vpc", "/v1/{p}/security-groups", "security_groups", byMarker, leftoverByName},
	{"keypairs", "ecs", "/v2/{p}/os-keypairs", "keypairs", byMarker, func(it map[string]any, of sweepScope) (string, verdict) {
		return leftoverByName(keyPair(it), of)
	}},
	{"peerings", "vpc", "/v2.0/vpc/peerings", "peerings", byMarker, leftoverByName},
	// The IAM users of the ObjectBucket module's buckets.
	{"iam_users", "iam", "/v3/users", "users", byLink, leftoverByName},
}

// noIdentityAPI reports whether an answer of the identity service says that
// the cloud has no identity API, so there is no user to list
// (docs/ledger/plan/spikes/SOV-070.md).
func noIdentityAPI(status int, body []byte) bool { return noSuchAPI(status, body) }

// noSuchAPI reports whether an answer is the gateway's "this API is not
// published" (404, error code APIGW.0101): the cloud does not offer the
// service. Any other failure is a failure.
func noSuchAPI(status int, body []byte) bool {
	var answer struct {
		ErrorCode string `json:"error_code"`
	}
	return status == http.StatusNotFound && json.Unmarshal(body, &answer) == nil && answer.ErrorCode == "APIGW.0101"
}

// listPage runs one listing call and returns its items, the answer's own
// count, -1 when it gives none, and its links, nil when it gives none. A cloud
// that does not offer one of optionalServices answers with errNotOffered.
func listPage(client *http.Client, hw hwCreds, service, url, key string) ([]map[string]any, int, json.RawMessage, error) {
	body, status, err := doSignedRequest(client, hw, http.MethodGet, url, nil)
	if err != nil {
		return nil, 0, nil, err
	}
	if optionalServices[service] != "" && noSuchAPI(status, body) {
		return nil, 0, nil, errNotOffered
	}
	if status != http.StatusOK {
		return nil, 0, nil, fmt.Errorf("status %d: %s", status, snippet(body, 240))
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(body, &top); err != nil {
		return nil, 0, nil, fmt.Errorf("decode the answer: %w", err)
	}
	list, ok := top[key]
	if !ok {
		return nil, 0, nil, fmt.Errorf("the answer has no %q list", key)
	}
	var items []map[string]any
	if err := json.Unmarshal(list, &items); err != nil {
		return nil, 0, nil, fmt.Errorf("decode %q: %w", key, err)
	}
	count := -1
	for _, name := range []string{"count", "total_count", "total"} {
		if c, ok := top[name]; ok && json.Unmarshal(c, &count) == nil {
			break
		}
		count = -1
	}
	return items, count, top["links"], nil
}

// nextLink is the query of the page that the links of an answer name as the
// next one, nil on the last page.
func nextLink(links json.RawMessage) (url.Values, error) {
	var l struct {
		Next *string `json:"next"`
	}
	if links == nil || string(links) == "null" {
		return nil, errors.New("the answer has no links: its last page is not known")
	}
	if err := json.Unmarshal(links, &l); err != nil {
		return nil, fmt.Errorf("decode the links of the answer: %w", err)
	}
	if l.Next == nil || *l.Next == "" {
		return nil, nil
	}
	next, err := url.Parse(*l.Next)
	if err != nil {
		return nil, fmt.Errorf("read the link of the next page: %w", err)
	}
	return next.Query(), nil
}

var errNotOffered = errors.New("this cloud does not offer the service")

// listItems reads the whole list of one kind, failing closed, and returns its
// items and the note of the report.
func listItems(ctx context.Context, client *http.Client, hw hwCreds, l leftoverListing) ([]map[string]any, string, error) {
	path, fixed, _ := strings.Cut(l.path, "?")
	base := endpointFor(l.service, hw.Region, hw.Domain) + strings.ReplaceAll(path, "{p}", hw.ProjectID)
	var all []map[string]any
	seen := map[string]bool{}
	query, err := url.ParseQuery(fixed)
	if err != nil {
		return nil, "", err
	}
	size := l.paging.size()
	switch l.paging {
	case byLink, unpaged:
	case byPageNumber:
		query.Set("page", "1")
		query.Set("pagesize", strconv.Itoa(size))
	default:
		query.Set("limit", strconv.Itoa(size))
	}
	for page := 1; ; page++ {
		if err := ctx.Err(); err != nil {
			return nil, "", err
		}
		items, count, links, err := listPage(client, hw, l.service, base+"?"+query.Encode(), l.key)
		if page == 1 && errors.Is(err, errNotOffered) {
			return nil, optionalServices[l.service], nil
		}
		if err != nil {
			return nil, "", err
		}
		last := ""
		for _, it := range items {
			last = cmp.Or(itemString(it, "id"), itemString(keyPair(it), "name"))
			if last != "" && seen[last] {
				return nil, "", fmt.Errorf("page %d repeats the item %s: the list cannot be read to its end", page, last)
			}
			seen[last] = true
		}
		all = append(all, items...)
		end := len(items) < size || l.paging == unpaged
		if l.paging == byLink {
			next, err := nextLink(links)
			if err != nil {
				return nil, "", err
			}
			if end = next == nil; !end && next.Encode() == query.Encode() {
				return nil, "", fmt.Errorf("page %d names itself as the next one: the list cannot be read to its end", page)
			}
			query = next
		}
		if end {
			if count > len(all) {
				return nil, "", fmt.Errorf("the answer counts %d but lists %d", count, len(all))
			}
			return all, "", nil
		}
		if l.paging != byLink && last == "" {
			return nil, "", fmt.Errorf("page %d is full and its last item has no id: the list cannot be read to its end", page)
		}
		switch l.paging {
		case byMarker:
			query.Set("marker", last)
		case byPage:
			query.Set("offset", strconv.Itoa(page+1))
		case byOffset, byOffset100:
			query.Set("offset", strconv.Itoa(len(all)))
		case byPageNumber:
			query.Set("page", strconv.Itoa(page+1))
		}
	}
}

// listBuckets lists every bucket of the account as items with a name.
func listBuckets(ctx context.Context, transport http.RoundTripper, hw hwCreds, region string) ([]map[string]any, error) {
	client, err := minio.New(obsEndpointFor(region, hw.Domain), &minio.Options{Secure: true, Region: region, Transport: transport,
		Creds: credentials.NewStaticV4(hw.AccessKey, hw.SecretKey, "")})
	if err != nil {
		return nil, err
	}
	buckets, err := client.ListBuckets(ctx)
	items := make([]map[string]any, 0, len(buckets))
	for _, b := range buckets {
		items = append(items, map[string]any{"name": b.Name})
	}
	return items, err
}

// ListLeftovers implements providers.LeftoverLister.
func (p *Provider) ListLeftovers(ctx context.Context, spec providers.LeftoverSpec) (*providers.LeftoverReport, error) {
	first := func(keys ...string) string {
		for _, k := range keys {
			if v := strings.TrimSpace(spec.Creds.Get(k)); v != "" {
				return v
			}
		}
		return ""
	}
	hw := hwCreds{AccessKey: first("huawei_access_key", "access_key"), SecretKey: first("huawei_secret_key", "secret_key"),
		ProjectID: first("huawei_project_id", "project_id")}
	if hw.AccessKey == "" || hw.SecretKey == "" || hw.ProjectID == "" {
		return nil, errors.New("huawei leftovers: the access key, the secret key and the project id are required")
	}
	hw.Region, hw.Domain = first("huawei_region", "region"), first(provisioner.CloudAPIDomainKey)
	if err := callSettings(&hw, first(provisioner.CloudAPIInsecureTLSKey)); err != nil {
		return nil, fmt.Errorf("huawei leftovers: %w", err)
	}
	scope, err := newDeploymentScope(spec.SovereignFQDN, spec.DeploymentID)
	if err != nil {
		return nil, fmt.Errorf("huawei leftovers: %w", err)
	}
	of := sweepScope{deploymentScope: scope, dep8: strings.TrimSpace(spec.DeploymentID)[:8]}
	report := &providers.LeftoverReport{NamePrefix: scope.prefix}
	collect := func(l leftoverListing, items []map[string]any, note string) {
		k := providers.LeftoverKind{Kind: l.kind, Used: len(items), Leftovers: []string{}, Note: note}
		for _, it := range items {
			switch label, v := l.pick(it, of); v {
			case leftover:
				k.Leftovers = append(k.Leftovers, label)
			case notCountedAs:
				k.NotCounted = append(k.NotCounted, label)
			}
		}
		sort.Strings(k.Leftovers)
		sort.Strings(k.NotCounted)
		report.Kinds = append(report.Kinds, k)
	}
	client := httpClientFor(hw)
	for _, l := range leftoverListings {
		items, note, err := listItems(ctx, client, hw, l)
		if err != nil {
			return nil, fmt.Errorf("huawei leftovers: list %s: %w", l.kind, err)
		}
		collect(l, items, note)
	}
	// The scaling groups of the node pools with bounds, and their configurations.
	for _, kind := range []scalingKind{scalingGroups, scalingConfigurations} {
		all, offered, err := allScalingObjects(client, hw, hw.Region, kind)
		if err != nil {
			return nil, fmt.Errorf("huawei leftovers: list %s: %w", kind.list, err)
		}
		note := ""
		if !offered {
			note = noScalingNote
		}
		items := make([]map[string]any, 0, len(all))
		for _, o := range all {
			items = append(items, map[string]any{"name": o.Name})
		}
		collect(leftoverListing{kind: kind.list, pick: leftoverByName}, items, note)
	}
	items, err := listBuckets(ctx, client.Transport, hw, hw.Region)
	if err != nil {
		return nil, fmt.Errorf("huawei leftovers: list buckets: %w", err)
	}
	collect(leftoverListing{kind: "buckets", pick: leftoverByName}, items, "")
	return report, nil
}
