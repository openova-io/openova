package sitetunnel

import (
	"reflect"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// TestEntriesOf_NoneGivesNone: no registry entries give no wiring entries.
func TestEntriesOf_NoneGivesNone(t *testing.T) {
	if got := EntriesOf(nil); got != nil {
		t.Fatalf("EntriesOf(nil) = %#v, want nil", got)
	}
}

// TestEntriesOf_CarriesEveryField: each registry entry, with or without its
// site tunnel, comes over field for field and in order.
func TestEntriesOf_CarriesEveryField(t *testing.T) {
	regs := []provisioner.RegistryEntry{
		{
			Group: "cloud-one", Code: "a", ClusterName: "one", NodeCIDR: "10.0.0.0/16", PodCIDR: "10.1.0.0/16",
			MeshEndpoint: provisioner.RegistryEndpoint{Port: 32379},
			SiteTunnel:   &provisioner.RegistrySiteTunnel{Endpoint: "203.0.113.1", Port: 51820, GatewayAddress: "10.0.0.5", TunnelAddress: "169.254.0.1/30"},
		},
		{
			Group: "cloud-two", Code: "b", ClusterName: "two", NodeCIDR: "10.2.0.0/16", PodCIDR: "10.3.0.0/16",
			MeshEndpoint: provisioner.RegistryEndpoint{Port: 32380},
		},
	}
	want := []Entry{
		{
			Group: "cloud-one", ClusterName: "one", NodeCIDR: "10.0.0.0/16", PodCIDR: "10.1.0.0/16", MeshPort: 32379,
			SiteTunnel: &Tunnel{Endpoint: "203.0.113.1", GatewayAddress: "10.0.0.5", TunnelAddress: "169.254.0.1/30", ListenPort: 51820},
		},
		{Group: "cloud-two", ClusterName: "two", NodeCIDR: "10.2.0.0/16", PodCIDR: "10.3.0.0/16", MeshPort: 32380},
	}
	if got := EntriesOf(regs); !reflect.DeepEqual(got, want) {
		t.Fatalf("EntriesOf = %#v, want %#v", got, want)
	}
}
