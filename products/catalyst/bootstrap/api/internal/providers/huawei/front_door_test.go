package huawei

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

// fdCloud is a fake ELB v3 API of one project: load balancers, their pools,
// the members of each pool and the health monitors. It records every member
// call, every monitor port and the region of every endpoint lookup.
type fdCloud struct {
	mu        sync.Mutex
	lbs       []elbLB             // the load balancers the list returns
	lbPools   map[string][]string // load balancer id -> pool ids
	poolNames map[string]string   // pool id -> pool name
	members   map[string][]elbMember
	failPost  map[string]bool // pool id -> a member POST answers 500
	ops       []memberOp
	monitors  map[string]int // pool id -> the monitor port of the last PUT
	regions   []string
	requests  int
	lbPuts    int // PUTs of a load balancer (ip_target_enable)
}

type elbLB struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

const fdPrefix = "catalyst-hw9-omani-works-5b413990"

// newFDCloud holds both load balancers of a Sovereign, each with its two
// pools. Every pool holds: a node that stays (10.0.0.1, same VPC), a node that
// is gone (10.0.0.9, same VPC), a node of another region (10.218.1.5,
// cross-VPC, at the pool's port), a cross-VPC member at a node port
// (10.218.1.6:31443) and a member with no address.
func newFDCloud() *fdCloud {
	c := &fdCloud{
		lbs: []elbLB{{ID: "lb-gw", Name: fdPrefix + "-elb-primary"}, {ID: "lb-console", Name: fdPrefix + "-elb-console"}},
		lbPools: map[string][]string{
			"lb-gw":      {"gw-https", "gw-http"},
			"lb-console": {"co-https", "co-http"},
		},
		poolNames: map[string]string{
			"gw-https": fdPrefix + "-elb-pool-https", "gw-http": fdPrefix + "-elb-pool-http",
			"co-https": fdPrefix + "-elb-pool-console-https", "co-http": fdPrefix + "-elb-pool-console-http",
		},
		members:  map[string][]elbMember{},
		failPost: map[string]bool{},
		monitors: map[string]int{},
	}
	ports := map[string]int{"gw-https": 443, "gw-http": 80, "co-https": 8443, "co-http": 8080}
	for pool, port := range ports {
		c.members[pool] = []elbMember{
			{ID: pool + "-keep", Address: "10.0.0.1", ProtocolPort: port, SubnetID: "subnet-1"},
			{ID: pool + "-gone", Address: "10.0.0.9", ProtocolPort: port, SubnetID: "subnet-1"},
			{ID: pool + "-peer", Address: "10.218.1.5", ProtocolPort: port},
			{ID: pool + "-peer-nodeport", Address: "10.218.1.6", ProtocolPort: 31443},
			{ID: pool + "-empty", Address: "", ProtocolPort: port},
		}
	}
	return c
}

// serve starts the fake and points endpointFor at it until the test ends.
func (c *fdCloud) serve(t *testing.T) {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(c.handle))
	orig := endpointFor
	endpointFor = func(_, region, _ string) string {
		c.mu.Lock()
		c.regions = append(c.regions, region)
		c.mu.Unlock()
		return srv.URL
	}
	t.Cleanup(func() {
		endpointFor = orig
		srv.Close()
	})
}

func (c *fdCloud) handle(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.requests++
	_, rest, _ := strings.Cut(r.URL.Path, "/elb/")
	seg := strings.Split(strings.Trim(rest, "/"), "/")
	write := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	switch {
	case r.Method == http.MethodGet && len(seg) == 1 && seg[0] == "loadbalancers":
		write(map[string]any{"loadbalancers": c.lbs})
	case r.Method == http.MethodGet && len(seg) == 2 && seg[0] == "loadbalancers":
		var pools []map[string]string
		for _, id := range c.lbPools[seg[1]] {
			pools = append(pools, map[string]string{"id": id})
		}
		write(map[string]any{"loadbalancer": map[string]any{"vip_subnet_cidr_id": "subnet-vip", "pools": pools}})
	case r.Method == http.MethodPut && len(seg) == 2 && seg[0] == "loadbalancers":
		c.lbPuts++
		write(map[string]any{})
	case r.Method == http.MethodGet && len(seg) == 2 && seg[0] == "pools":
		write(map[string]any{"pool": map[string]string{"name": c.poolNames[seg[1]], "healthmonitor_id": "hm-" + seg[1]}})
	case r.Method == http.MethodGet && len(seg) == 3 && seg[2] == "members":
		write(map[string]any{"members": c.members[seg[1]]})
	case r.Method == http.MethodDelete && len(seg) == 4 && seg[2] == "members":
		c.ops = append(c.ops, memberOp{verb: "DELETE", poolID: seg[1], id: seg[3]})
		kept := []elbMember{}
		for _, m := range c.members[seg[1]] {
			if m.ID != seg[3] {
				kept = append(kept, m)
			}
		}
		c.members[seg[1]] = kept
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodPost && len(seg) == 3 && seg[2] == "members":
		var body struct {
			Member map[string]any `json:"member"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		addr, _ := body.Member["address"].(string)
		port, _ := body.Member["protocol_port"].(float64)
		subnet, hasSubnet := body.Member["subnet_cidr_id"].(string)
		c.ops = append(c.ops, memberOp{verb: "POST", poolID: seg[1], address: addr, port: int(port), subnet: subnet, hasSubnet: hasSubnet})
		if c.failPost[seg[1]] {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error_msg":"backend busy"}`))
			return
		}
		c.members[seg[1]] = append(c.members[seg[1]], elbMember{ID: "m-new", Address: addr, ProtocolPort: int(port), SubnetID: subnet})
		w.WriteHeader(http.StatusCreated)
		write(map[string]any{"member": map[string]string{"id": "m-new"}})
	case r.Method == http.MethodPut && len(seg) == 2 && seg[0] == "healthmonitors":
		var body struct {
			HealthMonitor struct {
				MonitorPort int `json:"monitor_port"`
			} `json:"healthmonitor"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		c.monitors[strings.TrimPrefix(seg[1], "hm-")] = body.HealthMonitor.MonitorPort
		write(map[string]any{})
	default:
		w.WriteHeader(http.StatusNotFound)
		_, _ = fmt.Fprintf(w, `{"error_msg":"no route %s %s"}`, r.Method, r.URL.Path)
	}
}

// calls returns the member calls as sorted "VERB pool what" lines.
func (c *fdCloud) calls() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := []string{}
	for _, o := range c.ops {
		if o.verb == "DELETE" {
			out = append(out, "DELETE "+o.poolID+" "+o.id)
			continue
		}
		out = append(out, fmt.Sprintf("POST %s %s:%d subnet=%q", o.poolID, o.address, o.port, o.subnet))
	}
	sort.Strings(out)
	return out
}

// The region keys of the fake Sovereign: a is the primary region.
const (
	fdRegionA = "hw-me-east-215-a-rtz-prod"
	fdRegionB = "hw-me-east-215-b-rtz-prod"
)

// fdInput is the input of the primary region's controller.
func fdInput(door string) providers.FrontDoorInput {
	in := providers.FrontDoorInput{
		Creds:            providers.ProviderCreds{Raw: callCreds(map[string]string{"access_key": "ak", "secret_key": "sk", "project_id": "proj"})},
		SovereignFQDN:    "hw9.omani.works",
		DeploymentID:     "5b413990-1c2d-4e5f-8a9b-0c1d2e3f4a5b",
		RegionKey:        fdRegionA,
		PrimaryRegionKey: fdRegionA,
		Door:             door,
		PrimaryIPs:       []string{"10.0.0.1", "10.0.0.2"},
		SweepStale:       true,
	}
	in.HTTPSPort, in.HTTPPort = 443, 80
	if door == "console" {
		in.HTTPSPort, in.HTTPPort = 8443, 8080
	}
	return in
}

// The in-Sovereign controller knows the nodes of its own region only
// (PeerIPs nil): a new node is added in the network of the load balancer, a
// gone node of the same network is removed, the node of another region stays,
// and a cross-VPC member at a node port or with no address is removed. Each
// door touches its own load balancer at its own ports, and the health
// monitors point at those ports.
func TestReconcileFrontDoor_ConvergesOwnRegionKeepsOtherRegions(t *testing.T) {
	for _, tc := range []struct {
		door            string
		https, http     string
		httpsP, httpP   int
		untouchedPrefix string
	}{
		{door: "gateway", https: "gw-https", http: "gw-http", httpsP: 443, httpP: 80, untouchedPrefix: "co-"},
		{door: "console", https: "co-https", http: "co-http", httpsP: 8443, httpP: 8080, untouchedPrefix: "gw-"},
	} {
		t.Run(tc.door, func(t *testing.T) {
			c := newFDCloud()
			c.serve(t)
			changed, err := New().ReconcileFrontDoor(context.Background(), fdInput(tc.door))
			if err != nil {
				t.Fatalf("ReconcileFrontDoor: %v", err)
			}
			var want []string
			for pool, port := range map[string]int{tc.https: tc.httpsP, tc.http: tc.httpP} {
				want = append(want,
					"DELETE "+pool+" "+pool+"-gone",
					"DELETE "+pool+" "+pool+"-peer-nodeport",
					"DELETE "+pool+" "+pool+"-empty",
					fmt.Sprintf("POST %s 10.0.0.2:%d subnet=%q", pool, port, "subnet-1"))
			}
			sort.Strings(want)
			if got := c.calls(); !reflect.DeepEqual(got, want) {
				t.Fatalf("member calls:\n got %q\nwant %q", got, want)
			}
			if changed != len(want) {
				t.Fatalf("changed = %d, want %d", changed, len(want))
			}
			wantMon := map[string]int{tc.https: tc.httpsP, tc.http: tc.httpP}
			if !reflect.DeepEqual(c.monitors, wantMon) {
				t.Fatalf("monitor ports = %v, want %v", c.monitors, wantMon)
			}
			if c.lbPuts != 0 {
				t.Fatalf("%d load balancer PUTs, want none: no node of another region is added", c.lbPuts)
			}
		})
	}
}

// A caller that does know the other regions' nodes (PeerIPs set) gets the
// full sweep: a cross-VPC member not in PeerIPs is removed, and a peer node
// that is missing is added without a subnet.
func TestReconcileFrontDoor_KnownPeersAreSwept(t *testing.T) {
	c := newFDCloud()
	c.lbs = c.lbs[:1]
	c.lbPools["lb-gw"] = []string{"gw-https"}
	c.serve(t)
	in := fdInput("gateway")
	in.PeerIPs = []string{"10.218.1.7"}
	if _, err := New().ReconcileFrontDoor(context.Background(), in); err != nil {
		t.Fatalf("ReconcileFrontDoor: %v", err)
	}
	want := []string{
		"DELETE gw-https gw-https-empty",
		"DELETE gw-https gw-https-gone",
		"DELETE gw-https gw-https-peer",
		"DELETE gw-https gw-https-peer-nodeport",
		`POST gw-https 10.0.0.2:443 subnet="subnet-1"`,
		`POST gw-https 10.218.1.7:443 subnet=""`,
	}
	if got := c.calls(); !reflect.DeepEqual(got, want) {
		t.Fatalf("member calls:\n got %q\nwant %q", got, want)
	}
	if c.lbPuts != 1 {
		t.Fatalf("%d load balancer PUTs, want 1 (ip_target_enable before the cross-VPC add)", c.lbPuts)
	}
}

// SweepStale false only adds: no member is removed.
func TestReconcileFrontDoor_NoSweepOnlyAdds(t *testing.T) {
	c := newFDCloud()
	c.serve(t)
	in := fdInput("gateway")
	in.SweepStale = false
	if _, err := New().ReconcileFrontDoor(context.Background(), in); err != nil {
		t.Fatalf("ReconcileFrontDoor: %v", err)
	}
	want := []string{`POST gw-http 10.0.0.2:80 subnet="subnet-1"`, `POST gw-https 10.0.0.2:443 subnet="subnet-1"`}
	if got := c.calls(); !reflect.DeepEqual(got, want) {
		t.Fatalf("member calls:\n got %q\nwant %q", got, want)
	}
}

// addresses returns the members of a pool as sorted "address:port".
func (c *fdCloud) addresses(pool string) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := []string{}
	for _, m := range c.members[pool] {
		out = append(out, fmt.Sprintf("%s:%d", m.Address, m.ProtocolPort))
	}
	sort.Strings(out)
	return out
}

// The controller of a region passes an EMPTY list of peers: a pool that holds
// an edge node of the region, a node of the region that is not an edge node,
// a node of another region and a stale address ends with exactly the region's
// edge nodes, in both doors.
func TestReconcileFrontDoor_EmptyPeersEndWithExactlyTheEdgeNodes(t *testing.T) {
	for _, tc := range []struct {
		door, https, http string
		httpsP, httpP     int
	}{
		{"gateway", "gw-https", "gw-http", 443, 80},
		{"console", "co-https", "co-http", 8443, 8080},
	} {
		t.Run(tc.door, func(t *testing.T) {
			c := newFDCloud()
			for pool, port := range map[string]int{tc.https: tc.httpsP, tc.http: tc.httpP} {
				c.members[pool] = []elbMember{
					{ID: pool + "-edge", Address: "10.0.0.1", ProtocolPort: port, SubnetID: "subnet-1"},
					{ID: pool + "-not-edge", Address: "10.0.0.3", ProtocolPort: port, SubnetID: "subnet-1"},
					{ID: pool + "-other-region", Address: "10.218.1.5", ProtocolPort: port},
					{ID: pool + "-stale", Address: "10.0.0.9", ProtocolPort: port, SubnetID: "subnet-1"},
				}
			}
			c.serve(t)
			in := fdInput(tc.door)
			in.PeerIPs = []string{}
			if _, err := New().ReconcileFrontDoor(context.Background(), in); err != nil {
				t.Fatalf("ReconcileFrontDoor: %v", err)
			}
			for pool, port := range map[string]int{tc.https: tc.httpsP, tc.http: tc.httpP} {
				want := []string{fmt.Sprintf("10.0.0.1:%d", port), fmt.Sprintf("10.0.0.2:%d", port)}
				if got := c.addresses(pool); !reflect.DeepEqual(got, want) {
					t.Fatalf("pool %s holds %q after the pass, want exactly the region's edge nodes %q", pool, got, want)
				}
			}
			if c.lbPuts != 0 {
				t.Fatalf("%d load balancer PUTs, want none: no cross-VPC member is added", c.lbPuts)
			}
		})
	}
}

// The controller of a region that passes its own node network (PeerIPs nil,
// OwnNetwork set) owns only the members inside it: a member of another region
// stays, whatever its port or subnet, a stale member of its own network and a
// member with no address are removed, and its missing edge node is added.
func TestReconcileFrontDoor_OwnNetworkLeavesOtherRegionsMembers(t *testing.T) {
	c := newFDCloud()
	c.lbs = c.lbs[:1]
	c.lbPools["lb-gw"] = []string{"gw-https"}
	c.members["gw-https"] = []elbMember{
		{ID: "edge", Address: "10.0.0.1", ProtocolPort: 443, SubnetID: "subnet-1"},
		{ID: "own-stale", Address: "10.0.0.9", ProtocolPort: 443, SubnetID: "subnet-1"},
		{ID: "own-wrong-port", Address: "10.0.0.1", ProtocolPort: 8443, SubnetID: "subnet-1"},
		{ID: "no-address", Address: "", ProtocolPort: 443},
		{ID: "peer-cross-vpc", Address: "10.218.1.5", ProtocolPort: 443},
		{ID: "peer-other-port", Address: "10.218.1.6", ProtocolPort: 8443},
		{ID: "peer-with-subnet", Address: "10.1.0.4", ProtocolPort: 443, SubnetID: "subnet-b"},
	}
	c.serve(t)
	in := fdInput("gateway")
	in.OwnNetwork = "10.0.0.0/24"
	if _, err := New().ReconcileFrontDoor(context.Background(), in); err != nil {
		t.Fatalf("ReconcileFrontDoor: %v", err)
	}
	want := []string{
		"DELETE gw-https no-address",
		"DELETE gw-https own-stale",
		"DELETE gw-https own-wrong-port",
		`POST gw-https 10.0.0.2:443 subnet="subnet-1"`,
	}
	if got := c.calls(); !reflect.DeepEqual(got, want) {
		t.Fatalf("member calls:\n got %q\nwant %q", got, want)
	}
	wantLeft := []string{"10.0.0.1:443", "10.0.0.2:443", "10.1.0.4:443", "10.218.1.5:443", "10.218.1.6:8443"}
	if got := c.addresses("gw-https"); !reflect.DeepEqual(got, wantLeft) {
		t.Fatalf("pool holds %q, want %q: every other region's member survives", got, wantLeft)
	}
}

// OwnNetwork is ignored when the caller passes an empty peer list (the sweep
// of the other regions' members is on), and an OwnNetwork that is not a CIDR
// fails the call before any cloud call.
func TestReconcileFrontDoor_OwnNetworkWithEmptyPeersAndInvalid(t *testing.T) {
	c := newFDCloud()
	c.lbs = c.lbs[:1]
	c.lbPools["lb-gw"] = []string{"gw-https"}
	c.members["gw-https"] = []elbMember{
		{ID: "edge", Address: "10.0.0.1", ProtocolPort: 443, SubnetID: "subnet-1"},
		{ID: "peer-cross-vpc", Address: "10.218.1.5", ProtocolPort: 443},
	}
	c.serve(t)
	in := fdInput("gateway")
	in.PeerIPs = []string{}
	in.OwnNetwork = "10.0.0.0/24"
	if _, err := New().ReconcileFrontDoor(context.Background(), in); err != nil {
		t.Fatalf("ReconcileFrontDoor: %v", err)
	}
	if got, want := c.addresses("gw-https"), []string{"10.0.0.1:443", "10.0.0.2:443"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("pool holds %q, want exactly the region's edge nodes %q", got, want)
	}
	bad := fdInput("gateway")
	bad.OwnNetwork = "10.0.0.0"
	if _, err := New().ReconcileFrontDoor(context.Background(), bad); err == nil || !strings.Contains(err.Error(), "not a CIDR") {
		t.Fatalf("ReconcileFrontDoor with OwnNetwork %q: err = %v, want 'not a CIDR'", bad.OwnNetwork, err)
	}
}

// The controller of a peer region finds its own region's load balancer by its
// exact name, "<prefix>-<code>-elb-gateway", and touches no pool of the
// primary region's "<prefix>-elb-primary".
func TestReconcileFrontDoor_PeerRegionFindsItsOwnDoorByExactName(t *testing.T) {
	c := newFDCloud()
	c.lbs = append([]elbLB{{ID: "lb-gw-b", Name: fdPrefix + "-me-east-215-b-elb-gateway"}}, c.lbs...)
	c.lbPools["lb-gw-b"] = []string{"gwb-https", "gwb-http"}
	c.poolNames["gwb-https"] = fdPrefix + "-me-east-215-b-elb-pool-https"
	c.poolNames["gwb-http"] = fdPrefix + "-me-east-215-b-elb-pool-http"
	for pool, port := range map[string]int{"gwb-https": 443, "gwb-http": 80} {
		c.members[pool] = []elbMember{{ID: pool + "-gone", Address: "10.1.0.9", ProtocolPort: port, SubnetID: "subnet-b"}}
	}
	c.serve(t)
	in := fdInput("gateway")
	in.RegionKey = fdRegionB
	in.PrimaryIPs = []string{"10.1.0.1"}
	in.PeerIPs = []string{}
	if _, err := New().ReconcileFrontDoor(context.Background(), in); err != nil {
		t.Fatalf("ReconcileFrontDoor: %v", err)
	}
	want := []string{
		"DELETE gwb-http gwb-http-gone",
		"DELETE gwb-https gwb-https-gone",
		`POST gwb-http 10.1.0.1:80 subnet="subnet-b"`,
		`POST gwb-https 10.1.0.1:443 subnet="subnet-b"`,
	}
	if got := c.calls(); !reflect.DeepEqual(got, want) {
		t.Fatalf("member calls:\n got %q\nwant %q (region b's pools only)", got, want)
	}
}

// The failure states: each is an error, and none leaves a member call that
// should not have happened.
func TestReconcileFrontDoor_Failures(t *testing.T) {
	for _, tc := range []struct {
		name      string
		door      string
		arrange   func(c *fdCloud)
		edit      func(in *providers.FrontDoorInput)
		wantErr   string
		noFront   bool
		wantCalls bool // member calls still ran on the other pool or pools
		noRequest bool
	}{
		{name: "unknown door", door: "admin", wantErr: `front door "admin" is not gateway or console`, noRequest: true},
		{name: "gateway load balancer absent", door: "gateway", arrange: func(c *fdCloud) { c.lbs = c.lbs[1:] }, wantErr: "no ELB named " + fdPrefix + "-elb-primary for", noFront: true},
		{name: "console load balancer absent", door: "console", arrange: func(c *fdCloud) { c.lbs = c.lbs[:1] }, wantErr: "no ELB named " + fdPrefix + "-elb-console for", noFront: true},
		// A name that only ENDS like the door (another deployment of the
		// same FQDN) is not the door.
		{name: "only a suffix match", door: "gateway", arrange: func(c *fdCloud) { c.lbs[0].Name = "catalyst-hw9-omani-works-00000000-elb-primary" }, wantErr: "no ELB named " + fdPrefix + "-elb-primary for", noFront: true},
		// A longer name that ends with the door pool's whole name is not
		// the door's pool: the names are compared whole.
		{name: "a pool name that ends with the door pool's name", door: "gateway", arrange: func(c *fdCloud) {
			c.poolNames["gw-https"] = "old-" + fdPrefix + "-elb-pool-https"
			c.lbPools["lb-gw"] = []string{"gw-https"}
		}, wantErr: "has no pool named " + fdPrefix + "-elb-pool-https or"},
		{name: "a member POST fails", door: "gateway", arrange: func(c *fdCloud) { c.failPost["gw-http"] = true }, wantErr: "1 failure(s): gateway-elb: pool " + fdPrefix + "-elb-pool-http: add member 10.0.0.2:80 failed (status 500)", wantCalls: true},
		{name: "no pool of the door", door: "gateway", arrange: func(c *fdCloud) { c.lbPools["lb-gw"] = []string{"co-https"} }, wantErr: "has no pool named " + fdPrefix + "-elb-pool-https or " + fdPrefix + "-elb-pool-http"},
		{name: "a pool named for another region", door: "gateway", arrange: func(c *fdCloud) {
			c.poolNames["gw-https"] = fdPrefix + "-me-east-215-b-elb-pool-https"
			c.lbPools["lb-gw"] = []string{"gw-https"}
		}, wantErr: "has no pool named " + fdPrefix + "-elb-pool-https or"},
		{name: "no region key", door: "gateway", edit: func(in *providers.FrontDoorInput) { in.RegionKey = "" }, wantErr: `region key "" is not hw-<region code>-rtz-prod`, noRequest: true},
		{name: "no deployment id", door: "console", edit: func(in *providers.FrontDoorInput) { in.DeploymentID = "" }, wantErr: "the Sovereign FQDN and the deployment id are both required", noRequest: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newFDCloud()
			if tc.arrange != nil {
				tc.arrange(c)
			}
			c.serve(t)
			in := fdInput(tc.door)
			if tc.edit != nil {
				tc.edit(&in)
			}
			_, err := New().ReconcileFrontDoor(context.Background(), in)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want one containing %q", err, tc.wantErr)
			}
			if got := errors.Is(err, providers.ErrNoFrontDoor); got != tc.noFront {
				t.Fatalf("errors.Is(err, ErrNoFrontDoor) = %v, want %v", got, tc.noFront)
			}
			if got := len(c.calls()) > 0; got != tc.wantCalls {
				t.Fatalf("member calls %q, want some = %v", c.calls(), tc.wantCalls)
			}
			if tc.noRequest && c.requests != 0 {
				t.Fatalf("%d requests reached the cloud, want none", c.requests)
			}
		})
	}
}

// in.CloudRegion is the region of every call, and the caller's credentials
// map is not changed.
func TestReconcileFrontDoor_CloudRegionOverridesTheCredsRegion(t *testing.T) {
	c := newFDCloud()
	c.serve(t)
	in := fdInput("gateway")
	before := fmt.Sprint(in.Creds.Raw)
	in.CloudRegion = " me-east-215-b "
	if _, err := New().ReconcileFrontDoor(context.Background(), in); err != nil {
		t.Fatalf("ReconcileFrontDoor: %v", err)
	}
	if len(c.regions) == 0 {
		t.Fatal("no endpoint was looked up")
	}
	for _, r := range c.regions {
		if r != "me-east-215-b" {
			t.Fatalf("regions = %q, want every one me-east-215-b", c.regions)
		}
	}
	if after := fmt.Sprint(in.Creds.Raw); after != before {
		t.Fatalf("the caller's credentials changed: %s -> %s", before, after)
	}
	if in.Creds.Raw["region"] != testRegion {
		t.Fatalf("creds region = %q, want %q", in.Creds.Raw["region"], testRegion)
	}
}
