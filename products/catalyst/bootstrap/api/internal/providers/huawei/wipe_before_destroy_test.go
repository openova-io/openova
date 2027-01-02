package huawei

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// The deployment of these tests: Sovereign t1.omani.works, deployment 0123abcd99.
const (
	bdFQDN, bdDep, bdBucket = "t1.omani.works", "0123abcd99", "catalyst-t1-omani-works-0123abcd"
	bdLB, bdNAT             = "catalyst-t1-omani-works-0123abcd-elb-primary", "catalyst-t1-omani-works-0123abcd-me-east-215-b-nat"
)

type bdRule struct {
	kind, gateway string
	deleted       bool
	lag           int // reads that still list the rule after its delete
}

// bdPool: a pool is refused with a conflict while it lists a member, holds a
// monitor or is a listener's default pool.
type bdPool struct {
	lb      string
	members map[string]int // id -> reads that still list it after its delete
	leaving map[string]bool
	monitor string
	refuse  int // member deletes still refused with a conflict
}

// bdCloud: load balancer lb1 with listeners l1 and l2 whose pools are set (a
// delete is refused with a conflict while the pool is set) and pools p1 (two members, one listed twice after its
// delete, the first delete refused; a monitor) and p2 (one member); gateway gwb with
// rules s1, s2 (rotated, listed once after its delete) and d1; lb9 with pool
// p9 and its member, gw9 and rule s9 of another deployment of the same Sovereign, s9 in every
// unfiltered rule listing.
type bdCloud struct {
	t         *testing.T
	mu        sync.Mutex
	lbs, nats map[string]string    // id -> name
	listeners map[string][2]string // id -> load balancer, default pool
	pools     map[string]*bdPool
	rules     map[string]*bdRule
	failRead  bool // reads of listeners, pools and rule listings answer 500
	conflicts int
	log       []string
}

func newBDCloud(t *testing.T) *bdCloud {
	return &bdCloud{t: t,
		lbs:       map[string]string{"lb1": bdLB, "lb9": "catalyst-t1-omani-works-99887766-elb-primary"},
		nats:      map[string]string{"gwb": bdNAT, "gw9": "catalyst-t1-omani-works-99887766-me-east-215-b-nat"},
		listeners: map[string][2]string{"l1": {"lb1", "p1"}, "l2": {"lb1", "p2"}, "l9": {"lb9", "p9"}},
		pools: map[string]*bdPool{"p1": {lb: "lb1", members: map[string]int{"m1": 0, "m2": 2}, leaving: map[string]bool{}, monitor: "h1", refuse: 1},
			"p2": {lb: "lb1", members: map[string]int{"m3": 0}, leaving: map[string]bool{}},
			"p9": {lb: "lb9", members: map[string]int{"m9": 0}, leaving: map[string]bool{}, monitor: "h9"}},
		rules: map[string]*bdRule{"s1": {kind: "snat_rules", gateway: "gwb"}, "s2": {kind: "snat_rules", gateway: "gwb", lag: 1},
			"d1": {kind: "dnat_rules", gateway: "gwb"}, "s9": {kind: "snat_rules", gateway: "gw9"}},
	}
}

func bdAnswer(w http.ResponseWriter, code int, v any) {
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func bdNamed(m map[string]string, ids ...string) []map[string]string {
	out := []map[string]string{}
	for _, id := range ids {
		if name, ok := m[id]; ok {
			out = append(out, map[string]string{"id": id, "name": name})
		}
	}
	return out
}

// servePool answers the calls on pools, their members and their monitors.
func (c *bdCloud) servePool(w http.ResponseWriter, m string, seg []string) {
	last, pool, member := seg[len(seg)-1], "", ""
	switch {
	case seg[len(seg)-2] == "pools":
		pool = last
	case seg[len(seg)-2] == "members":
		pool, member = seg[len(seg)-3], last
	default:
		for id, x := range c.pools {
			if x.monitor == last {
				pool = id
			}
		}
	}
	x := c.pools[pool]
	if x == nil {
		bdAnswer(w, 404, nil)
		return
	}
	if x.lb != "lb1" {
		c.t.Errorf("%s %v on pool %s of another deployment", m, seg, pool)
	}
	conflict := func() {
		c.conflicts++
		bdAnswer(w, 409, map[string]string{"error_msg": "conflict in the request"})
	}
	switch {
	case m == http.MethodGet && pool == last && c.failRead:
		bdAnswer(w, 500, map[string]string{"error_msg": "internal"})
	case m == http.MethodGet && pool == last:
		list := bdNamed(map[string]string{})
		for id, lag := range x.members {
			if x.leaving[id] && lag == 0 {
				delete(x.members, id)
				continue
			}
			if x.leaving[id] {
				x.members[id]--
			}
			list = append(list, map[string]string{"id": id})
		}
		bdAnswer(w, 200, map[string]any{"pool": map[string]any{"id": pool, "members": list, "healthmonitor_id": x.monitor}})
	case m == http.MethodDelete && member != "":
		if _, ok := x.members[member]; !ok || x.leaving[member] {
			bdAnswer(w, 404, nil)
			return
		}
		if x.refuse > 0 {
			x.refuse--
			conflict()
			return
		}
		x.leaving[member] = true
		bdAnswer(w, 204, nil)
	case m == http.MethodDelete && pool == last:
		for _, l := range c.listeners {
			if l[1] == pool {
				conflict()
				return
			}
		}
		if len(x.members) > 0 || x.monitor != "" {
			conflict()
			return
		}
		delete(c.pools, pool)
		bdAnswer(w, 204, nil)
	case m == http.MethodDelete:
		x.monitor = ""
		bdAnswer(w, 204, nil)
	default:
		c.t.Errorf("unexpected %s %v", m, seg)
		bdAnswer(w, 405, nil)
	}
}

func (c *bdCloud) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	p, m := r.URL.Path, r.Method
	c.log = append(c.log, m+" "+p)
	seg := strings.Split(strings.Trim(p, "/"), "/")
	last := seg[len(seg)-1]
	l, isL := c.listeners[last]
	isL = isL && strings.Contains(p, "/elb/listeners/")
	if isL && l[0] != "lb1" && m != http.MethodGet {
		c.t.Errorf("%s on listener %s of another deployment", m, last)
	}
	switch {
	case strings.Contains(p, "/elb/pools/") || strings.Contains(p, "/elb/healthmonitors/"):
		c.servePool(w, m, seg)
	case m == http.MethodGet && strings.HasSuffix(p, "/elb/loadbalancers"):
		bdAnswer(w, 200, map[string]any{"loadbalancers": bdNamed(c.lbs, "lb1", "lb9"), "request_id": "r"})
	case m == http.MethodGet && strings.Contains(p, "/elb/loadbalancers/") && c.lbs[last] != "":
		ls := []map[string]string{}
		for _, id := range []string{"l1", "l2", "l9"} {
			if x, ok := c.listeners[id]; ok && x[0] == last {
				ls = append(ls, map[string]string{"id": id})
			}
		}
		ps := []map[string]string{}
		for _, id := range []string{"p1", "p2", "p9"} {
			if x := c.pools[id]; x != nil && x.lb == last {
				ps = append(ps, map[string]string{"id": id})
			}
		}
		bdAnswer(w, 200, map[string]any{"loadbalancer": map[string]any{"id": last, "listeners": ls, "pools": ps}})
	case m == http.MethodGet && c.failRead && (strings.Contains(p, "/elb/listeners/") || strings.HasSuffix(p, "_rules")):
		bdAnswer(w, 500, map[string]string{"error_msg": "internal"})
	case m == http.MethodGet && isL:
		bdAnswer(w, 200, map[string]any{"listener": map[string]any{"id": last, "default_pool_id": l[1]}})
	case m == http.MethodPut && isL:
		if body, _ := io.ReadAll(r.Body); string(body) != `{"listener":{"default_pool_id":null}}` {
			c.t.Errorf("PUT listener %s with %s", last, body)
		}
		c.listeners[last] = [2]string{l[0], ""}
		bdAnswer(w, 200, map[string]any{"listener": map[string]any{"id": last}})
	case m == http.MethodDelete && isL && l[1] != "":
		c.conflicts++
		bdAnswer(w, 409, map[string]string{"error_msg": "The request could not be processed due to conflict in the request"})
	case m == http.MethodDelete && isL:
		delete(c.listeners, last)
		bdAnswer(w, 204, nil)
	case m == http.MethodGet && strings.HasSuffix(p, "/nat_gateways"):
		bdAnswer(w, 200, map[string]any{"nat_gateways": bdNamed(c.nats, "gwb", "gw9")})
	case m == http.MethodGet && (last == "snat_rules" || last == "dnat_rules"):
		list := []map[string]string{}
		for _, id := range []string{"s1", "s2", "d1", "s9"} {
			if x := c.rules[id]; x.kind == last && (!x.deleted || x.lag > 0) {
				if x.deleted {
					x.lag--
				}
				list = append(list, map[string]string{"id": id, "nat_gateway_id": x.gateway})
			}
		}
		bdAnswer(w, 200, map[string]any{last: list, "request_id": "r"})
	case m == http.MethodDelete && len(seg) >= 4 && seg[len(seg)-4] == "nat_gateways":
		x := c.rules[last]
		if x == nil || x.gateway != seg[len(seg)-3] || x.kind != seg[len(seg)-2] || x.gateway != "gwb" {
			c.t.Errorf("deleted %s: not a rule of the Sovereign's gateway on its own path", p)
		}
		if x == nil || x.deleted {
			bdAnswer(w, 404, nil)
			return
		}
		x.deleted = true
		bdAnswer(w, 204, nil)
	case m == http.MethodGet && strings.Contains(p, "/autoscaling-api/"): // no scaling group
		bdAnswer(w, 200, map[string]any{"total_number": 0, "scaling_groups": []any{}, "scaling_configurations": []any{}})
	case m == http.MethodGet && slices.Contains([]string{"detail", "publicips", "vpcs", "security-groups", "os-keypairs", "peerings", "users", "cloudimages", "clusters", "instances", "instance", "policy", "ipgroups"}, last): // the account holds none
		bdAnswer(w, 200, json.RawMessage(emptyLists))
	case m == http.MethodGet || m == http.MethodDelete && strings.Contains(p, "/elb/listeners/"):
		bdAnswer(w, 404, nil)
	case m == http.MethodPost && strings.HasSuffix(p, "/resource_instances/action"): // the purge's server listing by tag
		bdAnswer(w, 200, map[string]any{"resources": []any{}})
	default:
		c.t.Errorf("unexpected %s %s", m, p)
		bdAnswer(w, 405, nil)
	}
}

// bdServe points both seams at fakes (the API at cloud; the object store at
// an S3 fake that holds the deployment's bucket with three versions and an
// unfinished upload when bucket is true) and shrinks the waits.
func bdServe(t *testing.T, cloud *bdCloud, bucket bool) *obsFakeS3 {
	s3 := &obsFakeS3{bucket: bdBucket, exists: bucket}
	if bucket {
		s3.versions = []obsFakeVersion{{Key: "wal/1", VersionID: "v1"}, {Key: "wal/1", VersionID: "v2"}, {Key: "base/1", VersionID: "v3", IsDelete: true}}
		s3.uploads = []obsFakeUpload{{Key: "base/2", UploadID: "u1"}}
	}
	api, obs := httptest.NewTLSServer(cloud), httptest.NewTLSServer(s3.handler())
	origAPI, origOBS, origPoll, origL, origN := endpointFor, obsEndpointFor, beforeDestroyPoll, beforeDestroyListenerWait, beforeDestroyNATRuleWait
	origP, origS, origG := beforeDestroyPoolWait, beforeDestroyScalingWait, purgeScalingWait
	purgeScalingWait = 20 * time.Millisecond
	beforeDestroyPoolWait, beforeDestroyScalingWait = 200*time.Millisecond, 200*time.Millisecond
	endpointFor = func(string, string, string) string { return api.URL }
	obsEndpointFor = func(string, string) string { return strings.TrimPrefix(obs.URL, "https://") }
	beforeDestroyPoll, beforeDestroyListenerWait, beforeDestroyNATRuleWait = time.Millisecond, 200*time.Millisecond, 200*time.Millisecond
	t.Cleanup(func() {
		endpointFor, obsEndpointFor, beforeDestroyPoll, beforeDestroyListenerWait, beforeDestroyNATRuleWait = origAPI, origOBS, origPoll, origL, origN
		beforeDestroyPoolWait, beforeDestroyScalingWait, purgeScalingWait = origP, origS, origG
		api.Close()
		obs.Close()
	})
	return s3
}

var bdCreds = providers.ProviderCreds{Raw: callCreds(map[string]string{"access_key": "ak", "secret_key": "sk", "project_id": "proj"})}

func bdRun(t *testing.T, cloud *bdCloud, bucket bool) (*providers.WipeResult, *obsFakeS3) {
	s3 := bdServe(t, cloud, bucket)
	out := &providers.WipeResult{ProviderPurge: map[string][]string{}}
	removeBeforeDestroy(context.Background(), beforeDestroyCloud{client: httpClientFor(testHW), hw: testHW,
		region: testRegion, sovereignFQDN: bdFQDN, deployment: bdDep, scope: bdScope(t), progress: func(string) {}}, out)
	return out, s3
}

var bdNone = map[string][]string{beforeDestroyScalingGroups: {}, beforeDestroyBuckets: {}, beforeDestroyListeners: {}, beforeDestroyPools: {}, beforeDestroyNATRules: {}}

// The steps remove the bucket, the two listeners, the two pools and the three rules
// of the deployment, and the report names each; nothing of another
// deployment of the same Sovereign is touched.
func TestRemoveBeforeDestroy_RemovesTheFourAndNamesThem(t *testing.T) {
	cloud := newBDCloud(t)
	out, s3 := bdRun(t, cloud, true)
	want := map[string][]string{beforeDestroyScalingGroups: {}, beforeDestroyBuckets: {bdBucket}, beforeDestroyListeners: {bdLB + "/l1", bdLB + "/l2"},
		beforeDestroyPools:    {bdLB + "/p2", bdLB + "/p1"}, // p1 waits for its members
		beforeDestroyNATRules: {bdNAT + "/snat_rules/s1", bdNAT + "/dnat_rules/d1", bdNAT + "/snat_rules/s2"}}
	if !reflect.DeepEqual(out.ProviderPurge, want) || len(out.Errors) != 0 {
		t.Fatalf("report %v, errors %v; want %v and no error", out.ProviderPurge, out.Errors, want)
	}
	if s3.exists || len(s3.versions) != 0 || len(s3.deletedKeys) != 3 || len(s3.abortedUps) != 1 {
		t.Errorf("bucket exists %v, %d versions left, %d deleted, %d uploads aborted; want gone, 0, 3, 1",
			s3.exists, len(s3.versions), len(s3.deletedKeys), len(s3.abortedUps))
	}
	if cloud.listeners["l9"] != [2]string{"lb9", "p9"} || cloud.conflicts != 1 || cloud.rules["s9"].deleted {
		t.Errorf("listener l9 %v, conflicts %d, rule s9 deleted %v; want l9 untouched, only the refused member delete, s9 kept", cloud.listeners["l9"], cloud.conflicts, cloud.rules["s9"].deleted)
	}
	if p9 := cloud.pools["p9"]; len(cloud.pools) != 1 || p9 == nil || len(p9.members) != 1 || len(p9.leaving) != 0 || p9.monitor != "h9" {
		t.Errorf("pools left %v, p9 %+v; want only p9 of the other deployment, with its member and monitor", cloud.pools, p9)
	}
	// One listener at a time: l1 reads as gone before l2 is touched.
	at := func(suffix string, lastOne bool) int {
		n := -1
		for i, l := range cloud.log {
			if strings.HasSuffix(l, suffix) && (n < 0 || lastOne) {
				n = i
			}
		}
		return n
	}
	if g, f := at("/listeners/l1", true), at("/listeners/l2", false); g < 0 || f < 0 || g > f || !strings.HasPrefix(cloud.log[g], "GET ") {
		t.Errorf("last request on l1 at %d, first on l2 at %d; want l1 read back as gone first (log %v)", g, f, cloud.log)
	}
}

// A read that fails is never taken for gone: the step names what it could
// not remove and reports nothing for it, and the next step still runs.
func TestRemoveBeforeDestroy_AFailedReadIsNotGone(t *testing.T) {
	cloud := newBDCloud(t)
	cloud.failRead = true
	out, _ := bdRun(t, cloud, false)
	text := strings.Join(out.Errors, "\n")
	if !reflect.DeepEqual(out.ProviderPurge, bdNone) || len(out.Errors) != 3 {
		t.Fatalf("report %v, errors %v; want %v and one error per stopped step", out.ProviderPurge, out.Errors, bdNone)
	}
	for _, w := range []string{beforeDestroyListeners + ": listener l1 of " + bdLB + ": still present", "listener l2 of " + bdLB + ": still present",
		beforeDestroyPools + ": load balancer " + bdLB + ": still lists 2 pool(s)",
		beforeDestroyNATRules + ": NAT gateway " + bdNAT + ": its rules could not be read"} {
		if !strings.Contains(text, w) {
			t.Errorf("errors %q; want one containing %q", text, w)
		}
	}
}

// A pool that a listener still names stays refused: the step ends after its
// wait and names what is left, and the other pool is removed all the same.
func TestRemovePoolsBeforeDestroy_ARefusedPoolIsNamed(t *testing.T) {
	cloud := newBDCloud(t)
	bdServe(t, cloud, false)
	delete(cloud.listeners, "l2")
	removed, err := removePoolsBeforeDestroy(context.Background(), beforeDestroyCloud{client: httpClientFor(testHW), hw: testHW,
		region: testRegion, sovereignFQDN: bdFQDN, deployment: bdDep, scope: bdScope(t), progress: func(string) {}})
	if !reflect.DeepEqual(removed, []string{bdLB + "/p2"}) || err == nil ||
		!strings.Contains(err.Error(), "still lists 1 pool(s)") || !strings.Contains(err.Error(), "delete pool p1: status 409") {
		t.Fatalf("removed %v, error %v; want p2 removed and p1 named with the conflict", removed, err)
	}
}

// A deployment that holds none of the four: nothing is written, and each
// step is still named, with an empty list.
func TestRemoveBeforeDestroy_NothingToRemove(t *testing.T) {
	cloud := newBDCloud(t)
	cloud.lbs, cloud.nats = map[string]string{}, map[string]string{}
	out, _ := bdRun(t, cloud, false)
	if !reflect.DeepEqual(out.ProviderPurge, bdNone) || len(out.Errors) != 0 || strings.Contains(strings.Join(cloud.log, " "), "DELETE") {
		t.Fatalf("report %v, errors %v, requests %v; want %v, no error and no delete", out.ProviderPurge, out.Errors, cloud.log, bdNone)
	}
}

// Wipe runs the steps before the destroy: when the destroy starts, the
// bucket, the listeners, the pools and the rules are gone, and the destroy
// finishes. Like the cloud, the fake refuses a load balancer that holds a pool.
func TestWipe_RemovesBeforeTheDestroy(t *testing.T) {
	cloud := newBDCloud(t)
	s3 := bdServe(t, cloud, true)
	calls, orig := 0, tofuDestroy
	tofuDestroy = func(_ context.Context, req provisioner.Request, _ chan<- provisioner.Event) error {
		calls++
		cloud.mu.Lock()
		defer cloud.mu.Unlock()
		_, l1 := cloud.listeners["l1"]
		_, l2 := cloud.listeners["l2"]
		if req.DeploymentID != bdDep || l1 || l2 || !cloud.rules["s1"].deleted || !cloud.rules["s2"].deleted || !cloud.rules["d1"].deleted || s3.exists {
			t.Errorf("when the destroy of %s starts: listeners %v, rules s1 %v s2 %v d1 %v deleted, bucket there %v; want all gone", req.DeploymentID,
				cloud.listeners, cloud.rules["s1"].deleted, cloud.rules["s2"].deleted, cloud.rules["d1"].deleted, s3.exists)
		}
		for id, x := range cloud.pools {
			if x.lb == "lb1" {
				return fmt.Errorf("pool %s: conflict in the request", id)
			}
		}
		delete(cloud.lbs, "lb1") // the destroy removes the rest
		delete(cloud.nats, "gwb")
		return nil
	}
	t.Cleanup(func() { tofuDestroy = orig })
	out, err := New().Wipe(context.Background(), providers.WipeSpec{DeploymentID: bdDep, SovereignFQDN: bdFQDN, Creds: bdCreds}, nil)
	if err != nil || calls != 1 || !out.TofuDestroyed || strings.Contains(strings.Join(out.Errors, "\n"), "before_destroy_") {
		t.Fatalf("Wipe error %v, destroy calls %d, report %+v; want nil, 1, the destroy finished and no step error", err, calls, out)
	}
	if p := out.ProviderPurge; !reflect.DeepEqual(p[beforeDestroyBuckets], []string{bdBucket}) || len(p[beforeDestroyListeners]) != 2 || len(p[beforeDestroyPools]) != 2 || len(p[beforeDestroyNATRules]) != 3 {
		t.Errorf("report %v; want the bucket, 2 listeners, 2 pools and 3 rules", p)
	}
	if len(cloud.pools) != 1 || cloud.pools["p9"] == nil || len(cloud.lbs) != 1 || cloud.lbs["lb9"] == "" {
		t.Errorf("left: pools %v, load balancers %v; want only those of the other deployment", cloud.pools, cloud.lbs)
	}
}

// bdScope is the selector of the deployment of these tests.
func bdScope(t *testing.T) deploymentScope {
	s, err := newDeploymentScope(bdFQDN, bdDep)
	if err != nil {
		t.Fatal(err)
	}
	return s
}
