package huawei

import (
	"context"
	"reflect"
	"strings"
	"testing"
)

// withNameServerPools gives the fake's load balancer lbID the two name-server
// pools of NET-186 under the given pool ids and names. Each holds a node that
// stays (10.0.0.1:53), a node that is gone (10.0.0.9:53) and a node at a web
// port instead of 53 (10.0.0.2:443).
func (c *fdCloud) withNameServerPools(lbID string, pools map[string]string) {
	for id, name := range pools {
		c.lbPools[lbID] = append(c.lbPools[lbID], id)
		c.poolNames[id] = name
		c.members[id] = []elbMember{
			{ID: id + "-keep", Address: "10.0.0.1", ProtocolPort: 53, SubnetID: "subnet-1"},
			{ID: id + "-gone", Address: "10.0.0.9", ProtocolPort: 53, SubnetID: "subnet-1"},
			{ID: id + "-webport", Address: "10.0.0.2", ProtocolPort: 443, SubnetID: "subnet-1"},
		}
	}
}

// callsOf returns the member calls on the pools whose id starts with prefix.
func (c *fdCloud) callsOf(prefix string) []string {
	out := []string{}
	for _, line := range c.calls() {
		if _, pool, _ := strings.Cut(line, " "); strings.HasPrefix(pool, prefix) {
			out = append(out, line)
		}
	}
	return out
}

func gatewayNameServerPools() map[string]string {
	return map[string]string{"gw-dns-udp": fdPrefix + "-elb-pool-dns-udp", "gw-dns-tcp": fdPrefix + "-elb-pool-dns-tcp"}
}

// The gateway's two name-server pools converge to the member nodes at
// dnsdist's host port 53 (NET-186): the gone node and the member at a web
// port are removed, the missing node is added at 53, and both health
// monitors point at 53. The web pools keep their own ports.
func TestReconcileFrontDoor_NameServerPoolsAtTheDNSPort(t *testing.T) {
	c := newFDCloud()
	c.withNameServerPools("lb-gw", gatewayNameServerPools())
	c.serve(t)
	in := fdInput("gateway")
	in.DNSPort = 53
	if _, err := New().ReconcileFrontDoor(context.Background(), in); err != nil {
		t.Fatalf("ReconcileFrontDoor: %v", err)
	}
	want := []string{
		"DELETE gw-dns-tcp gw-dns-tcp-gone",
		"DELETE gw-dns-tcp gw-dns-tcp-webport",
		"DELETE gw-dns-udp gw-dns-udp-gone",
		"DELETE gw-dns-udp gw-dns-udp-webport",
		`POST gw-dns-tcp 10.0.0.2:53 subnet="subnet-1"`,
		`POST gw-dns-udp 10.0.0.2:53 subnet="subnet-1"`,
	}
	if got := c.callsOf("gw-dns-"); !reflect.DeepEqual(got, want) {
		t.Fatalf("name-server pool calls:\n got %q\nwant %q", got, want)
	}
	if got := c.addresses("gw-dns-udp"); !reflect.DeepEqual(got, []string{"10.0.0.1:53", "10.0.0.2:53"}) {
		t.Fatalf("UDP pool members = %q, want exactly the member nodes at 53", got)
	}
	wantMon := map[string]int{"gw-https": 443, "gw-http": 80, "gw-dns-udp": 53, "gw-dns-tcp": 53}
	if !reflect.DeepEqual(c.monitors, wantMon) {
		t.Fatalf("monitor ports = %v, want %v", c.monitors, wantMon)
	}
}

// DNSPort 0 (the console's, and the lenient calls') leaves the name-server
// pools alone.
func TestReconcileFrontDoor_NoDNSPortLeavesTheNameServerPools(t *testing.T) {
	c := newFDCloud()
	c.withNameServerPools("lb-gw", gatewayNameServerPools())
	c.serve(t)
	if _, err := New().ReconcileFrontDoor(context.Background(), fdInput("gateway")); err != nil {
		t.Fatalf("ReconcileFrontDoor: %v", err)
	}
	if got := c.callsOf("gw-dns-"); len(got) != 0 {
		t.Fatalf("name-server pool calls = %q, want none", got)
	}
	if _, ok := c.monitors["gw-dns-udp"]; ok {
		t.Fatalf("the UDP pool's monitor was repointed to %d, want untouched", c.monitors["gw-dns-udp"])
	}
}

// The console has no name-server pools: even with a DNS port it gives no
// pool port 53, not the name-server pools on its load balancer and not a
// pool without a name.
func TestReconcileFrontDoor_ConsoleHasNoNameServerPools(t *testing.T) {
	c := newFDCloud()
	c.withNameServerPools("lb-console", map[string]string{
		"co-dns-udp":  fdPrefix + "-elb-pool-dns-udp",
		"co-dns-none": "",
	})
	c.serve(t)
	in := fdInput("console")
	in.DNSPort = 53
	if _, err := New().ReconcileFrontDoor(context.Background(), in); err != nil {
		t.Fatalf("ReconcileFrontDoor: %v", err)
	}
	if got := c.callsOf("co-dns-"); len(got) != 0 {
		t.Fatalf("console calls on pools that are not its own = %q, want none", got)
	}
}

// A gateway built before the name-server pools existed is no failure; a
// load balancer that holds only the name-server pools is: the strict check
// counts the web pools only.
func TestReconcileFrontDoor_StrictCountsTheWebPoolsOnly(t *testing.T) {
	c := newFDCloud()
	c.serve(t)
	in := fdInput("gateway")
	in.DNSPort = 53
	if _, err := New().ReconcileFrontDoor(context.Background(), in); err != nil {
		t.Fatalf("a gateway without name-server pools: %v, want no error", err)
	}

	c = newFDCloud()
	c.lbPools["lb-gw"] = nil
	c.withNameServerPools("lb-gw", gatewayNameServerPools())
	c.serve(t)
	_, err := New().ReconcileFrontDoor(context.Background(), in)
	if err == nil || !strings.Contains(err.Error(), "has no pool named "+fdPrefix+"-elb-pool-https") {
		t.Fatalf("a gateway with the name-server pools only: err = %v, want the no-web-pool failure", err)
	}
	if got := c.callsOf("gw-dns-"); len(got) != 6 {
		t.Fatalf("name-server pool calls = %q, want them converged before the failure", got)
	}
}
