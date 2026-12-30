package vsphere

import (
	"context"
	"fmt"
	"net"
	"sort"
	"strconv"
	"strings"

	"github.com/vmware/govmomi/fault"
	"github.com/vmware/govmomi/property"
	"github.com/vmware/govmomi/vim25/mo"
	"github.com/vmware/govmomi/vim25/types"

	"github.com/openova-io/openova/products/vm-migration/internal/reader"
	"github.com/openova-io/openova/products/vm-migration/internal/source"
)

// vmProps are the machine properties Describe reads.
var vmProps = []string{
	"name",
	"config.version",
	"config.firmware",
	"config.changeTrackingEnabled",
	"config.guestId",
	"config.annotation",
	"config.hardware.device",
	"snapshot",
	"guest.toolsRunningStatus",
	"guest.net",
	"guest.ipStack",
	"runtime.host",
	"runtime.powerState",
}

// describeSpec is the one property-collector request of Describe: the
// machines, and through the traversals the clusters that own their resource
// pools (for the anti-affinity rules), the distributed portgroups of their
// cards and the hosts of their networks (for the VLANs).
func describeSpec(objs []types.ManagedObjectReference) types.PropertyFilterSpec {
	traversals := []types.BaseSelectionSpec{
		&types.TraversalSpec{
			SelectionSpec: types.SelectionSpec{Name: "vmToPool"},
			Type:          "VirtualMachine",
			Path:          "resourcePool",
			SelectSet:     []types.BaseSelectionSpec{&types.SelectionSpec{Name: "poolToOwner"}},
		},
		&types.TraversalSpec{
			SelectionSpec: types.SelectionSpec{Name: "poolToOwner"},
			Type:          "ResourcePool",
			Path:          "owner",
		},
		&types.TraversalSpec{
			SelectionSpec: types.SelectionSpec{Name: "vmToNetwork"},
			Type:          "VirtualMachine",
			Path:          "network",
			SelectSet:     []types.BaseSelectionSpec{&types.SelectionSpec{Name: "networkToHost"}},
		},
		&types.TraversalSpec{
			SelectionSpec: types.SelectionSpec{Name: "networkToHost"},
			Type:          "Network",
			Path:          "host",
		},
	}
	set := make([]types.ObjectSpec, 0, len(objs))
	for _, o := range objs {
		set = append(set, types.ObjectSpec{Obj: o, SelectSet: traversals})
	}
	return types.PropertyFilterSpec{
		ObjectSet: set,
		PropSet: []types.PropertySpec{
			{Type: "VirtualMachine", PathSet: vmProps},
			{Type: "ComputeResource", PathSet: []string{"configurationEx"}},
			{Type: "DistributedVirtualPortgroup", PathSet: []string{"key", "config.defaultPortConfig"}},
			{Type: "HostSystem", PathSet: []string{"config.network.portgroup"}},
		},
		ReportMissingObjectsInResults: types.NewBool(true),
	}
}

// inventory is what one Describe call collected.
type inventory struct {
	vms []mo.VirtualMachine
	// antiAffinity holds the machines named in an enabled anti-affinity rule.
	antiAffinity map[string]bool
	// portgroups maps a distributed portgroup key to its object.
	portgroups map[string]mo.DistributedVirtualPortgroup
	// hostGroups maps a host to its standard portgroups.
	hostGroups map[string][]types.HostPortGroup
}

// Describe returns the facts of the machines in one property-collector call.
// A machine that does not exist is absent from the map.
func (c *Client) Describe(ctx context.Context, ids []string) (map[string]source.Facts, error) {
	if err := c.session(ctx); err != nil {
		return nil, err
	}
	out := make(map[string]source.Facts, len(ids))
	seen := map[string]bool{}
	refs := make([]types.ManagedObjectReference, 0, len(ids))
	for _, id := range ids {
		if id != "" && !seen[id] {
			seen[id] = true
			refs = append(refs, vmRef(id))
		}
	}
	pc := property.DefaultCollector(c.vc)
	var content []types.ObjectContent
	for tries := 0; len(refs) > 0; tries++ {
		res, err := pc.RetrieveProperties(ctx, types.RetrieveProperties{SpecSet: []types.PropertyFilterSpec{describeSpec(refs)}})
		if err == nil {
			content = res.Returnval
			break
		}
		// An endpoint that does not report missing objects in the results
		// fails the whole call; leave the missing machine out and ask again.
		gone, ok := missingObject(err)
		if !ok || tries >= len(ids) {
			return nil, fmt.Errorf("vsphere: describe: %w", err)
		}
		refs = without(refs, gone)
	}
	inv, err := collect(content)
	if err != nil {
		return nil, err
	}
	for _, vm := range inv.vms {
		if seen[vm.Self.Value] {
			out[vm.Self.Value] = inv.facts(vm)
		}
	}
	return out, nil
}

// missingObject returns the object a ManagedObjectNotFound fault names.
func missingObject(err error) (types.ManagedObjectReference, bool) {
	var obj types.ManagedObjectReference
	found := false
	if err == nil {
		return obj, false
	}
	fault.In(err, func(f types.BaseMethodFault, _ string, _ []types.LocalizableMessage) bool {
		if nf, ok := f.(*types.ManagedObjectNotFound); ok {
			obj, found = nf.Obj, true
			return true
		}
		return false
	})
	return obj, found
}

func without(refs []types.ManagedObjectReference, gone types.ManagedObjectReference) []types.ManagedObjectReference {
	out := refs[:0]
	for _, r := range refs {
		if r != gone {
			out = append(out, r)
		}
	}
	return out
}

// collect sorts the objects of the call. An object the endpoint reports as
// not found is left out; any other property the endpoint could not read, on a
// machine, cluster, host or port group, fails the call, so a fact is never
// guessed.
func collect(content []types.ObjectContent) (*inventory, error) {
	inv := &inventory{
		antiAffinity: map[string]bool{},
		portgroups:   map[string]mo.DistributedVirtualPortgroup{},
		hostGroups:   map[string][]types.HostPortGroup{},
	}
	for _, o := range content {
		gone := false
		for _, m := range o.MissingSet {
			if _, ok := m.Fault.Fault.(*types.ManagedObjectNotFound); ok {
				gone = true
				continue
			}
			return nil, fmt.Errorf("vsphere: describe %s: read %s: %s", o.Obj.Value, m.Path, m.Fault.LocalizedMessage)
		}
		if gone {
			continue
		}
		v, err := mo.ObjectContentToType(o)
		if err != nil {
			return nil, fmt.Errorf("vsphere: describe %s: %w", o.Obj.Value, err)
		}
		switch obj := v.(type) {
		case mo.VirtualMachine:
			inv.vms = append(inv.vms, obj)
		case mo.ClusterComputeResource:
			inv.addRules(obj.ConfigurationEx)
		case mo.ComputeResource:
			inv.addRules(obj.ConfigurationEx)
		case mo.DistributedVirtualPortgroup:
			key := obj.Key
			if key == "" {
				key = obj.Self.Value
			}
			inv.portgroups[key] = obj
		case mo.HostSystem:
			if obj.Config != nil && obj.Config.Network != nil {
				inv.hostGroups[obj.Self.Value] = obj.Config.Network.Portgroup
			}
		}
	}
	sort.Slice(inv.vms, func(i, j int) bool { return inv.vms[i].Self.Value < inv.vms[j].Self.Value })
	return inv, nil
}

// addRules records the machines of the enabled anti-affinity rules of a
// cluster.
func (inv *inventory) addRules(cfg types.BaseComputeResourceConfigInfo) {
	cc, ok := cfg.(*types.ClusterConfigInfoEx)
	if !ok {
		return
	}
	for _, r := range cc.Rule {
		rule, ok := r.(*types.ClusterAntiAffinityRuleSpec)
		if !ok || (rule.Enabled != nil && !*rule.Enabled) {
			continue
		}
		for _, vm := range rule.Vm {
			inv.antiAffinity[vm.Value] = true
		}
	}
}

// facts maps one machine to its facts.
func (inv *inventory) facts(vm mo.VirtualMachine) source.Facts {
	f := source.Facts{
		ID:             vm.Self.Value,
		Name:           vm.Name,
		PoweredOn:      vm.Runtime.PowerState == types.VirtualMachinePowerStatePoweredOn,
		InAntiAffinity: inv.antiAffinity[vm.Self.Value],
	}
	if vm.Runtime.Host != nil {
		f.HostID = vm.Runtime.Host.Value
	}
	if vm.Snapshot != nil {
		f.Snapshots = countSnapshots(vm.Snapshot.RootSnapshotList)
	}
	var guest *types.GuestInfo
	if vm.Guest != nil {
		guest = vm.Guest
		f.ToolsRunning = guest.ToolsRunningStatus == string(types.VirtualMachineToolsRunningStatusGuestToolsRunning)
	}
	if vm.Config == nil {
		return f
	}
	cfg := vm.Config
	f.HardwareVersion = hardwareVersion(cfg.Version)
	f.Firmware = cfg.Firmware
	f.GuestFamily = GuestFamily(cfg.GuestId)
	f.ChangeTracking = cfg.ChangeTrackingEnabled != nil && *cfg.ChangeTrackingEnabled
	f.Annotation = cfg.Annotation
	for _, d := range cfg.Hardware.Device {
		switch dev := d.(type) {
		case *types.VirtualDisk:
			f.Disks = append(f.Disks, diskOf(dev))
		case *types.VirtualTPM:
			f.HasVTPM = true
		case types.BaseVirtualSCSIController:
			bus := dev.GetVirtualSCSIController().SharedBus
			if bus != "" && bus != types.VirtualSCSISharingNoSharing {
				f.SharedBus = true
			}
		case types.BaseVirtualEthernetCard:
			f.NICs = append(f.NICs, inv.nicOf(dev.GetVirtualEthernetCard(), f.HostID))
		}
	}
	if guest != nil {
		addGuestNetwork(&f, guest, cfg.Hardware.Device)
	}
	return f
}

func countSnapshots(list []types.VirtualMachineSnapshotTree) int {
	n := 0
	for _, s := range list {
		n += 1 + countSnapshots(s.ChildSnapshotList)
	}
	return n
}

// hardwareVersion returns NN of a version "vmx-NN", 0 when it is not one.
func hardwareVersion(v string) int {
	n, err := strconv.Atoi(strings.TrimPrefix(v, "vmx-"))
	if err != nil || !strings.HasPrefix(v, "vmx-") {
		return 0
	}
	return n
}

var linuxPrefixes = []string{
	"rhel", "redhat", "centos", "oracle", "sles", "suse", "opensuse", "ubuntu",
	"debian", "almalinux", "rocky", "fedora", "amazonlinux", "asianux",
	"coreos", "fusionos", "genericlinux", "kylinlinux", "mandrake", "mandriva",
	"miraclelinux", "nld", "oes", "pardus", "prolinux", "sjds", "turbolinux",
	"vmwarephoton",
}

// GuestFamily maps a vSphere guest identifier to windows, linux or other.
func GuestFamily(guestID string) string {
	id := strings.ToLower(guestID)
	if strings.HasPrefix(id, "win") {
		return "windows"
	}
	for _, p := range linuxPrefixes {
		if strings.HasPrefix(id, p) {
			return "linux"
		}
	}
	if strings.HasPrefix(id, "other") && strings.Contains(id, "linux") {
		return "linux"
	}
	return "other"
}

// diskOf maps a virtual disk to the disk the readers take.
func diskOf(dev *types.VirtualDisk) reader.Disk {
	d := reader.Disk{Key: dev.Key, CapacityBytes: dev.CapacityInBytes}
	if d.CapacityBytes == 0 {
		d.CapacityBytes = dev.CapacityInKB * 1024
	}
	switch b := dev.Backing.(type) {
	case *types.VirtualDiskFlatVer2BackingInfo:
		d.Mode, d.Sharing = b.DiskMode, b.Sharing
	case *types.VirtualDiskRawDiskMappingVer1BackingInfo:
		// RawDevice is the mapping's compatibility, "physical" or "virtual":
		// validation refuses a physical mapping, which no snapshot covers.
		d.Mode, d.Sharing = b.DiskMode, b.Sharing
		d.RawDevice = strings.TrimSuffix(b.CompatibilityMode, "Mode")
	case *types.VirtualDiskSparseVer2BackingInfo:
		d.Mode = b.DiskMode
	case *types.VirtualDiskSeSparseBackingInfo:
		d.Mode = b.DiskMode
	}
	if fb, ok := dev.Backing.(types.BaseVirtualDeviceFileBackingInfo); ok {
		file := fb.GetVirtualDeviceFileBackingInfo()
		d.File = file.FileName
		if file.Datastore != nil {
			d.DatastoreID = file.Datastore.Value
		}
	}
	return d
}

// nicOf maps a network card to a NIC with its network and VLAN.
func (inv *inventory) nicOf(card *types.VirtualEthernetCard, hostID string) source.NIC {
	n := source.NIC{MAC: card.MacAddress}
	if card.Connectable != nil {
		n.Connected = card.Connectable.Connected
	}
	switch b := card.Backing.(type) {
	case *types.VirtualEthernetCardNetworkBackingInfo:
		if b.Network != nil {
			n.NetworkID = b.Network.Value
		}
		n.VLAN = inv.standardVLAN(b.DeviceName, hostID)
	case *types.VirtualEthernetCardDistributedVirtualPortBackingInfo:
		n.NetworkID = b.Port.PortgroupKey
		if pg, ok := inv.portgroups[b.Port.PortgroupKey]; ok {
			n.NetworkID = pg.Self.Value
			n.VLAN = portgroupVLAN(pg.Config.DefaultPortConfig)
		}
	}
	return n
}

// standardVLAN returns the VLAN of a standard portgroup, read on the host of
// the machine when the call reached it, else on the first host that has it.
func (inv *inventory) standardVLAN(name, hostID string) int {
	if v, ok := groupVLAN(inv.hostGroups[hostID], name); ok {
		return v
	}
	hosts := make([]string, 0, len(inv.hostGroups))
	for h := range inv.hostGroups {
		hosts = append(hosts, h)
	}
	sort.Strings(hosts)
	for _, h := range hosts {
		if v, ok := groupVLAN(inv.hostGroups[h], name); ok {
			return v
		}
	}
	return 0
}

// groupVLAN returns the VLAN of the named portgroup; 4095, the trunk of all
// VLANs, is no single VLAN and gives 0.
func groupVLAN(groups []types.HostPortGroup, name string) (int, bool) {
	for _, g := range groups {
		if g.Spec.Name == name {
			if g.Spec.VlanId == 4095 {
				return 0, true
			}
			return int(g.Spec.VlanId), true
		}
	}
	return 0, false
}

// portgroupVLAN returns the VLAN of a distributed portgroup's default port
// setting; a trunk or private VLAN gives 0.
func portgroupVLAN(s types.BaseDVPortSetting) int {
	vs, ok := s.(*types.VMwareDVSPortSetting)
	if !ok || vs.Vlan == nil {
		return 0
	}
	if id, ok := vs.Vlan.(*types.VmwareDistributedVirtualSwitchVlanIdSpec); ok {
		return int(id.VlanId)
	}
	return 0
}

// addGuestNetwork fills the addresses, the gateway and the DNS servers the
// guest tools report.
func addGuestNetwork(f *source.Facts, g *types.GuestInfo, devices []types.BaseVirtualDevice) {
	cardIndex := map[int32]int{}
	i := 0
	for _, d := range devices {
		if c, ok := d.(types.BaseVirtualEthernetCard); ok {
			cardIndex[c.GetVirtualEthernetCard().Key] = i
			i++
		}
	}
	for _, gn := range g.Net {
		at, ok := cardIndex[gn.DeviceConfigId]
		if !ok {
			continue
		}
		n := &f.NICs[at]
		if gn.IpConfig != nil {
			n.Addresses = len(gn.IpConfig.IpAddress)
			for _, a := range gn.IpConfig.IpAddress {
				if isIPv4(a.IpAddress) {
					n.IP, n.Prefix = a.IpAddress, int(a.PrefixLength)
					break
				}
			}
		} else {
			n.Addresses = len(gn.IpAddress)
			for _, a := range gn.IpAddress {
				if isIPv4(a) {
					n.IP = a
					break
				}
			}
		}
	}
	gateway, device := defaultRoute(g.IpStack)
	if gateway != "" {
		at := -1
		if idx, err := strconv.Atoi(device); err == nil && idx >= 0 && idx < len(g.Net) {
			if ci, ok := cardIndex[g.Net[idx].DeviceConfigId]; ok {
				at = ci
			}
		}
		if at < 0 {
			for k := range f.NICs {
				if f.NICs[k].IP != "" {
					at = k
					break
				}
			}
		}
		if at >= 0 {
			f.NICs[at].Gateway = gateway
		}
	}
	f.DNSServers = dnsServers(g)
}

// defaultRoute returns the IPv4 default gateway and the index, in guest.net,
// of the card it routes through.
func defaultRoute(stacks []types.GuestStackInfo) (string, string) {
	for _, s := range stacks {
		if s.IpRouteConfig == nil {
			continue
		}
		for _, r := range s.IpRouteConfig.IpRoute {
			if r.Network == "0.0.0.0" && r.PrefixLength == 0 && isIPv4(r.Gateway.IpAddress) {
				return r.Gateway.IpAddress, r.Gateway.Device
			}
		}
	}
	return "", ""
}

// dnsServers returns the DNS servers of the guest's IP stack, else those of
// its cards.
func dnsServers(g *types.GuestInfo) []string {
	var out []string
	seen := map[string]bool{}
	add := func(list []string) {
		for _, s := range list {
			if s != "" && !seen[s] {
				seen[s] = true
				out = append(out, s)
			}
		}
	}
	for _, s := range g.IpStack {
		if s.DnsConfig != nil {
			add(s.DnsConfig.IpAddress)
		}
	}
	if len(out) > 0 {
		return out
	}
	for _, n := range g.Net {
		if n.DnsConfig != nil {
			add(n.DnsConfig.IpAddress)
		}
	}
	return out
}

func isIPv4(s string) bool {
	ip := net.ParseIP(s)
	return ip != nil && ip.To4() != nil
}

// NetworkVLAN returns the VLAN of a network: the default port setting of a
// distributed portgroup, or the portgroup of that name on a host of a
// standard network. ok is false when the network does not exist.
func (c *Client) NetworkVLAN(ctx context.Context, networkID string) (int, bool, error) {
	if err := c.session(ctx); err != nil {
		return 0, false, err
	}
	pc := property.DefaultCollector(c.vc)
	if strings.HasPrefix(networkID, "dvportgroup-") {
		var pg mo.DistributedVirtualPortgroup
		ref := types.ManagedObjectReference{Type: "DistributedVirtualPortgroup", Value: networkID}
		err := pc.RetrieveOne(ctx, ref, []string{"config.defaultPortConfig"}, &pg)
		if isNotFound(err) {
			return 0, false, nil
		}
		if err != nil {
			return 0, false, fmt.Errorf("vsphere: read portgroup %s: %w", networkID, err)
		}
		return portgroupVLAN(pg.Config.DefaultPortConfig), true, nil
	}
	var nw mo.Network
	ref := types.ManagedObjectReference{Type: "Network", Value: networkID}
	err := pc.RetrieveOne(ctx, ref, []string{"name", "host"}, &nw)
	if isNotFound(err) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("vsphere: read network %s: %w", networkID, err)
	}
	for _, h := range nw.Host {
		var host mo.HostSystem
		err := pc.RetrieveOne(ctx, h, []string{"config.network.portgroup"}, &host)
		if isNotFound(err) {
			continue
		}
		if err != nil {
			return 0, false, fmt.Errorf("vsphere: read host %s: %w", h.Value, err)
		}
		if host.Config == nil || host.Config.Network == nil {
			continue
		}
		if v, ok := groupVLAN(host.Config.Network.Portgroup, nw.Name); ok {
			return v, true, nil
		}
	}
	return 0, true, nil
}

// DatastoreExists says whether the datastore exists.
func (c *Client) DatastoreExists(ctx context.Context, datastoreID string) (bool, error) {
	if err := c.session(ctx); err != nil {
		return false, err
	}
	var ds mo.Datastore
	ref := types.ManagedObjectReference{Type: "Datastore", Value: datastoreID}
	err := property.DefaultCollector(c.vc).RetrieveOne(ctx, ref, []string{"name"}, &ds)
	if isNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("vsphere: read datastore %s: %w", datastoreID, err)
	}
	return true, nil
}
