package vsphere

import (
	"reflect"
	"testing"

	"github.com/vmware/govmomi/vim25/mo"
	"github.com/vmware/govmomi/vim25/types"
)

// TestDiskOfNamesTheCompatibilityOfAMapping proves a raw device mapping
// carries its compatibility, which validation reads, and not its device name.
func TestDiskOfNamesTheCompatibilityOfAMapping(t *testing.T) {
	for _, tc := range []struct {
		name    string
		backing types.BaseVirtualDeviceBackingInfo
		want    string
	}{
		{"a physical mapping", &types.VirtualDiskRawDiskMappingVer1BackingInfo{
			CompatibilityMode: "physicalMode", DeviceName: "vml.0200000000"}, "physical"},
		{"a virtual mapping", &types.VirtualDiskRawDiskMappingVer1BackingInfo{
			CompatibilityMode: "virtualMode", DeviceName: "vml.0200000000"}, "virtual"},
		{"a flat disk", &types.VirtualDiskFlatVer2BackingInfo{DiskMode: "persistent"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dev := &types.VirtualDisk{VirtualDevice: types.VirtualDevice{Key: 2000, Backing: tc.backing}}
			if got := diskOf(dev).RawDevice; got != tc.want {
				t.Errorf("RawDevice = %q, want %q", got, tc.want)
			}
		})
	}
}

// listed is a machine of the inventory, powered on, with one disk and one card.
func listed(id, name string, template bool) mo.VirtualMachine {
	vm := mo.VirtualMachine{Config: &types.VirtualMachineConfigInfo{
		Template: template,
		GuestId:  "rhel9_64Guest",
		Hardware: types.VirtualHardware{Device: []types.BaseVirtualDevice{
			&types.VirtualDisk{CapacityInBytes: 1 << 30},
			&types.VirtualVmxnet3{},
		}},
	}}
	vm.Self = types.ManagedObjectReference{Type: "VirtualMachine", Value: id}
	vm.Name = name
	vm.Runtime.PowerState = types.VirtualMachinePowerStatePoweredOn
	return vm
}

// TestPick: a list leaves templates out, matches the name without regard to
// case, sorts by name and then by identifier when two names are equal, and
// keeps at most the limit.
func TestPick(t *testing.T) {
	vms := []mo.VirtualMachine{
		listed("vm-9", "app", false),
		listed("vm-5", "Billing-DB", false),
		listed("vm-2", "app", false),
		listed("vm-7", "app-template", true),
		listed("vm-1", "web", false),
	}
	m := func(id, name string) Machine {
		return Machine{ID: id, Name: name, PoweredOn: true, GuestFamily: GuestFamily("rhel9_64Guest"), DiskBytes: 1 << 30, NICs: 1}
	}
	cases := []struct {
		name  string
		text  string
		limit int
		want  []Machine
	}{
		{"every machine", "", -1, []Machine{m("vm-5", "Billing-DB"), m("vm-2", "app"), m("vm-9", "app"), m("vm-1", "web")}},
		{"equal names by identifier", "app", -1, []Machine{m("vm-2", "app"), m("vm-9", "app")}},
		{"without regard to case", "billing-db", -1, []Machine{m("vm-5", "Billing-DB")}},
		{"at most the limit", "", 2, []Machine{m("vm-5", "Billing-DB"), m("vm-2", "app")}},
		{"one over the limit", "app", 1, []Machine{m("vm-2", "app")}},
		{"a limit of none", "", 0, []Machine{}},
		{"nothing holds the text", "mongo", -1, []Machine{}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := pick(vms, c.text, c.limit); !reflect.DeepEqual(got, c.want) {
				t.Fatalf("pick(%q, %d) = %+v, want %+v", c.text, c.limit, got, c.want)
			}
		})
	}
}
