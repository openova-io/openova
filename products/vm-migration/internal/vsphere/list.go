package vsphere

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/vmware/govmomi/view"
	"github.com/vmware/govmomi/vim25/mo"
	"github.com/vmware/govmomi/vim25/types"
)

// Machine is one machine of the source as a list shows it.
type Machine struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	PoweredOn   bool   `json:"poweredOn"`
	GuestFamily string `json:"guestFamily"`
	DiskBytes   int64  `json:"diskBytes"`
	NICs        int    `json:"nics"`
}

// listProperties are the properties a list reads of every machine.
var listProperties = []string{"name", "runtime.powerState", "config.template", "config.guestId", "config.hardware.device"}

// ListMachines returns, sorted by name, at most limit machines whose name
// holds the text given, without regard to case. Templates are left out. It
// only reads the inventory.
func (c *Client) ListMachines(ctx context.Context, name string, limit int) ([]Machine, error) {
	if err := c.session(ctx); err != nil {
		return nil, err
	}
	v, err := view.NewManager(c.vc).CreateContainerView(ctx, c.vc.ServiceContent.RootFolder, []string{"VirtualMachine"}, true)
	if err != nil {
		return nil, fmt.Errorf("vsphere: list machines: %w", err)
	}
	var vms []mo.VirtualMachine
	err = v.Retrieve(ctx, []string{"VirtualMachine"}, listProperties, &vms)
	// The view belongs to the session; it is destroyed even when the read failed.
	if derr := v.Destroy(ctx); err == nil && derr != nil {
		err = derr
	}
	if err != nil {
		return nil, fmt.Errorf("vsphere: list machines: %w", err)
	}
	return pick(vms, name, limit), nil
}

// pick keeps the machines whose name holds the text, sorted by name and then
// by identifier, and at most limit of them.
func pick(vms []mo.VirtualMachine, name string, limit int) []Machine {
	text := strings.ToLower(name)
	out := []Machine{}
	for _, vm := range vms {
		if vm.Config != nil && vm.Config.Template {
			continue
		}
		if !strings.Contains(strings.ToLower(vm.Name), text) {
			continue
		}
		out = append(out, machineOf(vm))
	}
	slices.SortFunc(out, func(a, b Machine) int {
		if c := strings.Compare(a.Name, b.Name); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	if limit >= 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

func machineOf(vm mo.VirtualMachine) Machine {
	m := Machine{ID: vm.Self.Value, Name: vm.Name, PoweredOn: vm.Runtime.PowerState == types.VirtualMachinePowerStatePoweredOn}
	if vm.Config == nil {
		m.GuestFamily = GuestFamily("")
		return m
	}
	m.GuestFamily = GuestFamily(vm.Config.GuestId)
	for _, dev := range vm.Config.Hardware.Device {
		switch d := dev.(type) {
		case *types.VirtualDisk:
			m.DiskBytes += d.CapacityInBytes
		case types.BaseVirtualEthernetCard:
			m.NICs++
		}
	}
	return m
}
