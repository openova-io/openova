package huawei

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// cvCloud is a fake of the calls cascadeDeleteVPC makes. It holds VPC vpc-1
// with subnet sub-1 (Neutron subnet nsub-1), whose router interface and VIP
// port (the site tunnel's huaweicloud_networking_vip of
// infra/providers/huawei/site-tunnel.tf) are still there, and a VIP port of
// another VPC's subnet. Like the cloud, it refuses to delete a subnet that
// still holds a port and a VPC that still holds a subnet.
type cvCloud struct {
	t        *testing.T
	mu       sync.Mutex
	alive    map[string]bool
	calls    []string
	subnetNo int // the status of a refused subnet delete, 0 for none
}

func newCVCloud(t *testing.T) *cvCloud {
	return &cvCloud{t: t, alive: map[string]bool{"vip-1": true, "vip-other": true, "sub-1": true, "sub-other": true, "vpc-1": true}}
}

func (c *cvCloud) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	p, m := r.URL.Path, r.Method
	last := p[strings.LastIndex(p, "/")+1:]
	c.calls = append(c.calls, m+" "+p)
	switch {
	case m == http.MethodGet && strings.HasSuffix(p, "/ports"):
		ports := []map[string]any{{"id": "rif-1", "device_owner": "network:router_interface_distributed", "device_id": "vpc-1",
			"network_id": "sub-1", "fixed_ips": []map[string]string{{"subnet_id": "nsub-1"}}}}
		if c.alive["vip-1"] {
			ports = append(ports, map[string]any{"id": "vip-1", "device_owner": "neutron:VIP_PORT", "device_id": "",
				"network_id": "sub-1", "fixed_ips": []map[string]string{{"subnet_id": "nsub-1"}}})
		}
		if c.alive["vip-other"] {
			ports = append(ports, map[string]any{"id": "vip-other", "device_owner": "neutron:VIP_PORT", "device_id": "",
				"network_id": "sub-other", "fixed_ips": []map[string]string{{"subnet_id": "nsub-other"}}})
		}
		bdAnswer(w, 200, map[string]any{"ports": ports})
	case m == http.MethodGet && strings.HasSuffix(p, "/floatingips"):
		bdAnswer(w, 200, map[string]any{"floatingips": []any{}})
	case m == http.MethodGet && strings.HasSuffix(p, "/subnets"):
		bdAnswer(w, 200, map[string]any{"subnets": []map[string]string{
			{"id": "sub-1", "vpc_id": "vpc-1", "neutron_subnet_id": "nsub-1"},
			{"id": "sub-other", "vpc_id": "vpc-2", "neutron_subnet_id": "nsub-other"}}})
	case m == http.MethodPut && strings.HasSuffix(p, "/routers/vpc-1/remove_router_interface"):
		bdAnswer(w, 200, map[string]any{})
	case m == http.MethodDelete && strings.Contains(p, "/ports/"):
		if last != "vip-1" {
			c.t.Errorf("%s: a port that is not the VIP port of the VPC's subnet", m+" "+p)
		}
		c.alive[last] = false
		bdAnswer(w, 204, nil)
	case m == http.MethodDelete && strings.Contains(p, "/vpcs/vpc-1/subnets/"):
		switch {
		case c.subnetNo != 0:
			bdAnswer(w, c.subnetNo, map[string]string{"code": "VPC.0111", "message": "the subnet cannot be deleted"})
		case c.alive["vip-1"]:
			bdAnswer(w, 409, map[string]string{"code": "VPC.0111", "message": "the subnet holds ports"})
		default:
			c.alive[last] = false
			bdAnswer(w, 204, nil)
		}
	case m == http.MethodDelete && strings.HasSuffix(p, "/vpcs/vpc-1"):
		if c.alive["sub-1"] {
			bdAnswer(w, 409, map[string]string{"code": "VPC.0103", "message": "the VPC holds subnets"})
			return
		}
		c.alive["vpc-1"] = false
		bdAnswer(w, 204, nil)
	default:
		c.t.Errorf("unexpected %s", m+" "+p)
		bdAnswer(w, 405, nil)
	}
}

func cvServe(t *testing.T, c *cvCloud) {
	api := httptest.NewTLSServer(c)
	orig := endpointFor
	endpointFor = func(string, string, string) string { return api.URL }
	t.Cleanup(func() {
		endpointFor = orig
		api.Close()
	})
}

func (c *cvCloud) index(call string) int {
	for i, x := range c.calls {
		if strings.Contains(x, call) {
			return i
		}
	}
	return -1
}

// The sweep deletes the VIP port of the VPC's subnet before the subnet: the
// cloud refuses to delete a subnet that holds a port, so a leftover site
// tunnel VIP kept the subnet and the VPC. The VIP port of another VPC's
// subnet stays.
func TestCascadeDeleteVPC_DeletesTheSubnetsVIPPortBeforeTheSubnet(t *testing.T) {
	c := newCVCloud(t)
	cvServe(t, c)
	if err := cascadeDeleteVPC(context.Background(), httpClientFor(testHW), testHW, testRegion, "vpc-1", deploymentScope{}); err != nil {
		t.Fatalf("cascadeDeleteVPC: %v", err)
	}
	for _, id := range []string{"vip-1", "sub-1", "vpc-1"} {
		if c.alive[id] {
			t.Errorf("%s is still there after the sweep", id)
		}
	}
	if !c.alive["vip-other"] || !c.alive["sub-other"] {
		t.Errorf("the sweep of vpc-1 removed what another VPC holds: vip-other %v, sub-other %v", c.alive["vip-other"], c.alive["sub-other"])
	}
	vip, sub := c.index("DELETE "), c.index("/vpcs/vpc-1/subnets/sub-1")
	if vip < 0 || !strings.HasSuffix(c.calls[vip], "/ports/vip-1") || sub < 0 || vip > sub {
		t.Errorf("calls %v: want the delete of port vip-1 before the delete of subnet sub-1", c.calls)
	}
}

// A subnet the cloud refuses to delete is reported, with its id, the status
// and the cloud's own words; the VPC delete that could only fail on it is
// not the error the caller reads.
func TestCascadeDeleteVPC_ReportsAFailedSubnetDelete(t *testing.T) {
	c := newCVCloud(t)
	c.subnetNo = 500
	cvServe(t, c)
	err := cascadeDeleteVPC(context.Background(), httpClientFor(testHW), testHW, testRegion, "vpc-1", deploymentScope{})
	if err == nil {
		t.Fatal("cascadeDeleteVPC: nil error after the cloud refused the delete of subnet sub-1")
	}
	for _, want := range []string{"sub-1", "500", "the subnet cannot be deleted"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not carry %q", err, want)
		}
	}
	for _, x := range c.calls {
		if strings.HasPrefix(x, "DELETE ") && strings.HasSuffix(x, "/vpcs/vpc-1") {
			t.Errorf("calls %v: the VPC delete ran after its subnet was refused", c.calls)
		}
	}
}
