package vsphere

import (
	"context"
	"crypto/tls"
	"encoding/pem"
	"errors"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/vmware/govmomi/find"
	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/property"
	"github.com/vmware/govmomi/simulator"
	"github.com/vmware/govmomi/vim25/methods"
	"github.com/vmware/govmomi/vim25/mo"
	"github.com/vmware/govmomi/vim25/soap"
	"github.com/vmware/govmomi/vim25/types"
	"github.com/vmware/govmomi/vim25/xml"

	"github.com/openova-io/openova/products/vm-migration/internal/source"
)

// lab is one in-process vCenter simulator with a client signed in to it.
type lab struct {
	t          *testing.T
	ctx        context.Context
	srv        *simulator.Server
	url        string
	thumb      string
	userFile   string
	secretFile string
	c          *Client
	finder     *find.Finder
}

func newLab(t *testing.T) *lab {
	t.Helper()
	m := simulator.VPX()
	if err := m.Create(); err != nil {
		t.Fatalf("create the simulator model: %v", err)
	}
	m.Service.TLS = new(tls.Config)
	s := m.Service.NewServer()
	t.Cleanup(func() {
		s.Close()
		m.Remove()
	})
	dir := t.TempDir()
	l := &lab{
		t:          t,
		ctx:        context.Background(),
		srv:        s,
		url:        s.URL.String(),
		thumb:      s.CertificateInfo().ThumbprintSHA1,
		userFile:   filepath.Join(dir, "user"),
		secretFile: filepath.Join(dir, "secret"),
	}
	writeFile(t, l.userFile, "administrator@vsphere.local\n")
	writeFile(t, l.secretFile, "lab-only\n")
	c, err := New(l.ctx, l.url, l.thumb, "", l.userFile, l.secretFile)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		if err := c.Close(context.Background()); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	l.c = c
	l.finder = find.NewFinder(c.vc, true)
	dc, err := l.finder.DefaultDatacenter(l.ctx)
	if err != nil {
		t.Fatalf("find the datacenter: %v", err)
	}
	l.finder.SetDatacenter(dc)
	return l
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func (l *lab) vmID(name string) string {
	l.t.Helper()
	vm, err := l.finder.VirtualMachine(l.ctx, name)
	if err != nil {
		l.t.Fatalf("find %s: %v", name, err)
	}
	return vm.Reference().Value
}

func (l *lab) networkID(name string) string {
	l.t.Helper()
	nw, err := l.finder.Network(l.ctx, name)
	if err != nil {
		l.t.Fatalf("find network %s: %v", name, err)
	}
	return nw.Reference().Value
}

func (l *lab) facts(id string) source.Facts {
	l.t.Helper()
	got, err := l.c.Describe(l.ctx, []string{id})
	if err != nil {
		l.t.Fatalf("Describe %s: %v", id, err)
	}
	f, ok := got[id]
	if !ok {
		l.t.Fatalf("Describe %s: the machine is missing", id)
	}
	return f
}

// startConnected returns the connect-at-power-on flag of every network card.
func (l *lab) startConnected(id string) []bool {
	l.t.Helper()
	m, err := l.c.read(l.ctx, id, []string{"config.hardware.device"})
	if err != nil {
		l.t.Fatalf("read %s: %v", id, err)
	}
	var out []bool
	for _, d := range m.Config.Hardware.Device {
		if c, ok := d.(types.BaseVirtualEthernetCard); ok {
			card := c.GetVirtualEthernetCard()
			out = append(out, card.Connectable != nil && card.Connectable.StartConnected)
		}
	}
	return out
}

// tasks returns the names of the machine's recent tasks, each between spaces.
func (l *lab) tasks(id string) string {
	l.t.Helper()
	var m mo.VirtualMachine
	pc := property.DefaultCollector(l.c.vc)
	if err := pc.RetrieveOne(l.ctx, vmRef(id), []string{"recentTask"}, &m); err != nil {
		l.t.Fatalf("read the tasks of %s: %v", id, err)
	}
	names := " "
	if len(m.RecentTask) == 0 {
		return names
	}
	var ts []mo.Task
	if err := pc.Retrieve(l.ctx, m.RecentTask, []string{"info"}, &ts); err != nil {
		l.t.Fatalf("read the tasks of %s: %v", id, err)
	}
	for _, t := range ts {
		names += t.Info.Name + " "
	}
	return names
}

func (l *lab) wait(what string, task interface {
	Wait(context.Context) error
}, err error) {
	l.t.Helper()
	if err == nil {
		err = task.Wait(l.ctx)
	}
	if err != nil {
		l.t.Fatalf("%s: %v", what, err)
	}
}

// hook sees every request of the client before it is sent; next sends it.
type hook func(ctx context.Context, req, res soap.HasFault, next soap.RoundTripper) error

type hooked struct {
	fn   hook
	next soap.RoundTripper
}

func (h *hooked) RoundTrip(ctx context.Context, req, res soap.HasFault) error {
	return h.fn(ctx, req, res, h.next)
}

// hook puts fn in front of the client's requests until the test ends.
func (l *lab) hook(fn hook) {
	next := l.c.vc.RoundTripper
	l.c.vc.RoundTripper = &hooked{fn: fn, next: next}
	l.t.Cleanup(func() { l.c.vc.RoundTripper = next })
}

// delayTask makes the simulator's task of that name run ms milliseconds
// later, without holding the machine's lock meanwhile, until the test ends.
func delayTask(t *testing.T, name string, ms int) {
	t.Helper()
	old := simulator.TaskDelay
	simulator.TaskDelay = simulator.DelayConfig{MethodDelay: map[string]int{name: ms, "LockHandoff": 0}}
	t.Cleanup(func() { simulator.TaskDelay = old })
}

// refusal is the endpoint's fault for a request a hook does not send.
func refusal(f types.BaseMethodFault) error {
	return soap.WrapSoapFault(simulator.Fault("refused by the test", f))
}

// settle waits until none of the machine's recent tasks is queued or running.
func (l *lab) settle(id string) {
	l.t.Helper()
	pc := property.DefaultCollector(l.c.vc)
	for range 100 {
		var m mo.VirtualMachine
		if err := pc.RetrieveOne(l.ctx, vmRef(id), []string{"recentTask"}, &m); err != nil {
			l.t.Fatalf("read the tasks of %s: %v", id, err)
		}
		var ts []mo.Task
		if len(m.RecentTask) > 0 {
			if err := pc.Retrieve(l.ctx, m.RecentTask, []string{"info"}, &ts); err != nil {
				l.t.Fatalf("read the tasks of %s: %v", id, err)
			}
		}
		busy := false
		for _, t := range ts {
			busy = busy || t.Info.State == types.TaskInfoStateQueued || t.Info.State == types.TaskInfoStateRunning
		}
		if !busy {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	l.t.Fatalf("the tasks of %s did not end", id)
}

// cards returns the flags of every network card of the machine by its key.
func (l *lab) cards(id string) map[int32]cardFlags {
	l.t.Helper()
	m, err := l.c.read(l.ctx, id, []string{"config.hardware.device"})
	if err != nil {
		l.t.Fatalf("read %s: %v", id, err)
	}
	out := map[int32]cardFlags{}
	for _, d := range m.Config.Hardware.Device {
		if card, ok := ethernet(d); ok {
			out[card.Key] = flagsOf(card)
		}
	}
	return out
}

// addCard adds a network card with those flags, as another writer would,
// and returns its key.
func (l *lab) addCard(id string, f cardFlags) int32 {
	l.t.Helper()
	nw, err := l.finder.Network(l.ctx, "VM Network")
	if err != nil {
		l.t.Fatalf("find the network: %v", err)
	}
	backing, err := nw.EthernetCardBackingInfo(l.ctx)
	if err != nil {
		l.t.Fatalf("read the network's backing: %v", err)
	}
	d, err := object.VirtualDeviceList{}.CreateEthernetCard("vmxnet3", backing)
	if err != nil {
		l.t.Fatalf("make a card: %v", err)
	}
	card, _ := ethernet(d)
	card.Connectable = &types.VirtualDeviceConnectInfo{Connected: f.connected, StartConnected: f.atPowerOn}
	before := l.cards(id)
	if err := l.c.vm(id).AddDevice(l.ctx, d); err != nil {
		l.t.Fatalf("add a card: %v", err)
	}
	for k := range l.cards(id) {
		if _, ok := before[k]; !ok {
			return k
		}
	}
	l.t.Fatal("the added card is missing")
	return 0
}

// setCard sets the flags of one card, as another writer would.
func (l *lab) setCard(id string, key int32, f cardFlags) {
	l.t.Helper()
	vm := l.c.vm(id)
	devs, err := vm.Device(l.ctx)
	if err != nil {
		l.t.Fatalf("read the devices of %s: %v", id, err)
	}
	d := devs.FindByKey(key)
	card, ok := ethernet(d)
	if !ok {
		l.t.Fatalf("the card %d is missing", key)
	}
	card.Connectable = &types.VirtualDeviceConnectInfo{Connected: f.connected, StartConnected: f.atPowerOn}
	if err := vm.EditDevice(l.ctx, d); err != nil {
		l.t.Fatalf("set the card %d: %v", key, err)
	}
}

func TestPing(t *testing.T) {
	l := newLab(t)
	product, uuid, err := l.c.Ping(l.ctx)
	if err != nil {
		t.Fatalf("Ping: %v", err)
	}
	if !strings.Contains(product, "vCenter") || uuid == "" {
		t.Fatalf("Ping = %q, %q; want the vCenter product and a unique identifier", product, uuid)
	}
}

func TestDescribe(t *testing.T) {
	l := newLab(t)
	standalone := l.vmID("DC0_H0_VM0")
	clustered := l.vmID("DC0_C0_RP0_VM0")
	other := l.vmID("DC0_C0_RP0_VM1")

	cluster, err := l.finder.ClusterComputeResource(l.ctx, "DC0_C0")
	if err != nil {
		t.Fatalf("find the cluster: %v", err)
	}
	rule := &types.ClusterAntiAffinityRuleSpec{
		ClusterRuleInfo: types.ClusterRuleInfo{Name: "apart", Enabled: types.NewBool(true)},
		Vm: []types.ManagedObjectReference{
			{Type: "VirtualMachine", Value: clustered},
			{Type: "VirtualMachine", Value: other},
		},
	}
	task, err := cluster.Reconfigure(l.ctx, &types.ClusterConfigSpecEx{RulesSpec: []types.ClusterRuleSpec{{
		ArrayUpdateSpec: types.ArrayUpdateSpec{Operation: types.ArrayUpdateOperationAdd},
		Info:            rule,
	}}}, true)
	l.wait("add the anti-affinity rule", task, err)
	setVLAN(l, "DC0_DVPG0", 42)

	got, err := l.c.Describe(l.ctx, []string{standalone, clustered, "vm-missing", standalone})
	if err != nil {
		t.Fatalf("Describe: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("Describe returned %d machines, want 2: %v", len(got), got)
	}
	if _, ok := got["vm-missing"]; ok {
		t.Fatal("Describe returned the missing machine")
	}
	for _, id := range []string{standalone, clustered} {
		f := got[id]
		if f.ID != id || f.Name == "" || f.HostID == "" {
			t.Errorf("%s: identity = %q %q %q", id, f.ID, f.Name, f.HostID)
		}
		if !f.PoweredOn || f.GuestFamily != "other" || f.ChangeTracking || f.Snapshots != 0 {
			t.Errorf("%s: power %v family %q tracking %v snapshots %d", id, f.PoweredOn, f.GuestFamily, f.ChangeTracking, f.Snapshots)
		}
		if f.HardwareVersion == 0 {
			t.Errorf("%s: no hardware version", id)
		}
		if len(f.Disks) != 1 || f.Disks[0].CapacityBytes != 10<<30 || f.Disks[0].File == "" {
			t.Errorf("%s: disks = %+v; want one disk of 10 GiB with its file", id, f.Disks)
		}
		if len(f.NICs) != 1 || f.NICs[0].MAC == "" {
			t.Errorf("%s: NICs = %+v; want one card with its address", id, f.NICs)
			continue
		}
		nic := f.NICs[0]
		if !strings.HasPrefix(nic.NetworkID, "dvportgroup-") || nic.VLAN != 42 {
			t.Errorf("%s: NIC network %q VLAN %d; want the distributed portgroup on VLAN 42", id, nic.NetworkID, nic.VLAN)
		}
	}
	if got[standalone].InAntiAffinity || !got[clustered].InAntiAffinity {
		t.Errorf("anti-affinity: standalone %v clustered %v", got[standalone].InAntiAffinity, got[clustered].InAntiAffinity)
	}

	denied := types.ObjectContent{Obj: cluster.Reference(), MissingSet: []types.MissingProperty{{
		Path: "configurationEx", Fault: types.LocalizedMethodFault{Fault: &types.NoPermission{}, LocalizedMessage: "denied"},
	}}}
	if _, err := collect([]types.ObjectContent{denied}); err == nil || !strings.Contains(err.Error(), "read configurationEx: denied") {
		t.Errorf("collect did not name the cluster rules it could not read: %v", err)
	}

	// The facts the simulator does not set, on a machine built here: host-1
	// trunks all VLANs on "trunk", "lan" is VLAN 7 on host-2 only.
	inv := &inventory{hostGroups: map[string][]types.HostPortGroup{
		"host-1": {{Spec: types.HostPortGroupSpec{Name: "trunk", VlanId: 4095}}},
		"host-2": {{Spec: types.HostPortGroupSpec{Name: "lan", VlanId: 7}}},
	}}
	card := func(key int32, name string) types.BaseVirtualDevice {
		backing := &types.VirtualEthernetCardNetworkBackingInfo{}
		backing.DeviceName = name
		return &types.VirtualE1000{VirtualEthernetCard: types.VirtualEthernetCard{VirtualDevice: types.VirtualDevice{Key: key, Backing: backing}}}
	}
	scsi := &types.VirtualLsiLogicController{}
	scsi.SharedBus = types.VirtualSCSISharingPhysicalSharing
	f := inv.facts(mo.VirtualMachine{
		Runtime: types.VirtualMachineRuntimeInfo{Host: &types.ManagedObjectReference{Type: "HostSystem", Value: "host-1"}},
		Guest: &types.GuestInfo{
			ToolsRunningStatus: string(types.VirtualMachineToolsRunningStatusGuestToolsRunning),
			Net: []types.GuestNicInfo{{DeviceConfigId: 4001, IpConfig: &types.NetIpConfigInfo{IpAddress: []types.NetIpConfigInfoIpAddress{
				{IpAddress: "fe80::1", PrefixLength: 64}, {IpAddress: "10.0.0.5", PrefixLength: 24},
			}}}},
			IpStack: []types.GuestStackInfo{{
				DnsConfig: &types.NetDnsConfigInfo{IpAddress: []string{"10.0.0.53"}},
				IpRouteConfig: &types.NetIpRouteConfigInfo{IpRoute: []types.NetIpRouteConfigInfoIpRoute{{
					Network: "0.0.0.0", Gateway: types.NetIpRouteConfigInfoGateway{IpAddress: "10.0.0.1", Device: "0"},
				}}},
			}},
		},
		Config: &types.VirtualMachineConfigInfo{Firmware: "efi", Hardware: types.VirtualHardware{Device: []types.BaseVirtualDevice{
			card(4000, "trunk"), card(4001, "lan"), &types.VirtualTPM{}, scsi,
		}}},
	})
	if !f.ToolsRunning || f.Firmware != "efi" || !f.HasVTPM || !f.SharedBus || len(f.NICs) != 2 {
		t.Fatalf("built machine: %+v", f)
	}
	if n := f.NICs; n[0].VLAN != 0 || n[1].VLAN != 7 || n[0].IP != "" {
		t.Errorf("built machine NICs = %+v; want the trunk on no VLAN and lan on VLAN 7", n)
	}
	if n := f.NICs[1]; n.IP != "10.0.0.5" || n.Prefix != 24 || n.Gateway != "10.0.0.1" || n.Addresses != 2 {
		t.Errorf("built machine lan card = %+v", n)
	}
	if len(f.DNSServers) != 1 || f.DNSServers[0] != "10.0.0.53" {
		t.Errorf("built machine DNS = %v", f.DNSServers)
	}
}

func setVLAN(l *lab, portgroup string, vlan int32) {
	l.t.Helper()
	nw, err := l.finder.Network(l.ctx, portgroup)
	if err != nil {
		l.t.Fatalf("find %s: %v", portgroup, err)
	}
	dvpg := object.NewDistributedVirtualPortgroup(l.c.vc, nw.Reference())
	task, err := dvpg.Reconfigure(l.ctx, types.DVPortgroupConfigSpec{
		Name:     portgroup,
		Type:     string(types.DistributedVirtualPortgroupPortgroupTypeEarlyBinding),
		NumPorts: 8,
		DefaultPortConfig: &types.VMwareDVSPortSetting{
			Vlan: &types.VmwareDistributedVirtualSwitchVlanIdSpec{VlanId: vlan},
		},
	})
	l.wait("set the VLAN of "+portgroup, task, err)
}

func TestNetworkVLAN(t *testing.T) {
	l := newLab(t)
	setVLAN(l, "DC0_DVPG0", 42)
	cases := []struct {
		id   string
		vlan int
		ok   bool
	}{
		{l.networkID("DC0_DVPG0"), 42, true},
		{l.networkID("VM Network"), 0, true},
		{"dvportgroup-404", 0, false},
		{"network-404", 0, false},
	}
	for _, tc := range cases {
		vlan, ok, err := l.c.NetworkVLAN(l.ctx, tc.id)
		if err != nil {
			t.Errorf("NetworkVLAN(%s): %v", tc.id, err)
			continue
		}
		if vlan != tc.vlan || ok != tc.ok {
			t.Errorf("NetworkVLAN(%s) = %d, %v; want %d, %v", tc.id, vlan, ok, tc.vlan, tc.ok)
		}
	}
}

func TestDatastoreExists(t *testing.T) {
	l := newLab(t)
	ds, err := l.finder.Datastore(l.ctx, "LocalDS_0")
	if err != nil {
		t.Fatalf("find the datastore: %v", err)
	}
	for id, want := range map[string]bool{ds.Reference().Value: true, "datastore-404": false} {
		got, err := l.c.DatastoreExists(l.ctx, id)
		if err != nil || got != want {
			t.Errorf("DatastoreExists(%s) = %v, %v; want %v", id, got, err, want)
		}
	}
}

func TestFenceThenUnfence(t *testing.T) {
	l := newLab(t)
	id := l.vmID("DC0_H0_VM0")
	// The note ends with a line end, which the unfence keeps.
	task, err := l.c.vm(id).Reconfigure(l.ctx, types.VirtualMachineConfigSpec{Annotation: "note\n"})
	l.wait("set the annotation", task, err)
	var key int32
	for k := range l.cards(id) {
		key = k
	}
	fenced := source.FenceAnnotation + "=mig-1\n" + source.FenceCardsAnnotation + "=" + strconv.Itoa(int(key)) + ":1:1\nnote\n"

	if err := l.c.Fence(l.ctx, id, "mig-1"); err != nil {
		t.Fatalf("Fence: %v", err)
	}
	f := l.facts(id)
	if f.Annotation != fenced {
		t.Errorf("fenced annotation = %q; want %q", f.Annotation, fenced)
	}
	if len(f.NICs) != 1 || f.NICs[0].Connected {
		t.Errorf("fenced NICs = %+v; want one disconnected card", f.NICs)
	}
	if got := l.startConnected(id); len(got) != 1 || got[0] {
		t.Errorf("fenced connect at power on = %v; want [false]", got)
	}
	if err := l.c.Fence(l.ctx, id, "mig-1"); err != nil {
		t.Errorf("Fence again by the same owner: %v", err)
	}
	if f := l.facts(id); f.Annotation != fenced {
		t.Errorf("annotation after the second fence = %q; want %q", f.Annotation, fenced)
	}
	// Another writer connects the card again: a second fence checks the
	// cards, disconnects it and keeps the flags the first one found.
	l.setCard(id, key, cardFlags{connected: true, atPowerOn: true})
	if err := l.c.Fence(l.ctx, id, "mig-1"); err != nil {
		t.Errorf("Fence of a card connected again: %v", err)
	}
	if got := l.cards(id)[key]; got != (cardFlags{}) {
		t.Errorf("card after the fence of a card connected again = %+v; want disconnected", got)
	}
	if f := l.facts(id); f.Annotation != fenced {
		t.Errorf("annotation after the fence of a card connected again = %q; want %q", f.Annotation, fenced)
	}
	if err := l.c.Fence(l.ctx, id, "mig-2"); !errors.Is(err, source.ErrNotFencedByOwner) {
		t.Errorf("Fence by another owner = %v; want ErrNotFencedByOwner", err)
	}

	unknown, err := l.c.Unfence(l.ctx, id, "mig-1")
	if err != nil || len(unknown) != 0 {
		t.Fatalf("Unfence = %v, %v; want no unknown card", unknown, err)
	}
	f = l.facts(id)
	if f.Annotation != "note\n" {
		t.Errorf("unfenced annotation = %q; want the note as it was", f.Annotation)
	}
	if len(f.NICs) != 1 || !f.NICs[0].Connected {
		t.Errorf("unfenced NICs = %+v; want one connected card", f.NICs)
	}
	if got := l.startConnected(id); len(got) != 1 || !got[0] {
		t.Errorf("unfenced connect at power on = %v; want [true]", got)
	}
	if unknown, err := l.c.Unfence(l.ctx, id, "mig-1"); err != nil || unknown != nil {
		t.Errorf("Unfence of a machine without a fence line and with all cards connected = %v, %v; want a clean no-op", unknown, err)
	}

	t.Run("the fence line gone while a card is disconnected connects nothing", func(t *testing.T) {
		l := newLab(t)
		id := l.vmID("DC0_H0_VM0")
		var key int32
		for k := range l.cards(id) {
			key = k
		}
		if err := l.c.Fence(l.ctx, id, "mig-1"); err != nil {
			t.Fatalf("Fence: %v", err)
		}
		// Another writer replaces the note, the fence lines with it.
		task, err := l.c.vm(id).Reconfigure(l.ctx, types.VirtualMachineConfigSpec{Annotation: "other\n"})
		l.wait("replace the annotation", task, err)
		unknown, err := l.c.Unfence(l.ctx, id, "mig-1")
		if !errors.Is(err, source.ErrFenceRecordMissing) || !strings.Contains(err.Error(), "FenceRecordMissing") {
			t.Errorf("Unfence without the fence line = %v; want ErrFenceRecordMissing", err)
		}
		if !slices.Equal(unknown, []int32{key}) {
			t.Errorf("Unfence without the fence line returned %v; want the disconnected card %d", unknown, key)
		}
		if got := l.cards(id)[key]; got != (cardFlags{}) {
			t.Errorf("card after the unfence without the fence line = %+v; want it still disconnected", got)
		}
		if f := l.facts(id); f.Annotation != "other\n" {
			t.Errorf("annotation after the unfence without the fence line = %q; want it as it was", f.Annotation)
		}
	})

	t.Run("a card disconnected before the fence stays disconnected", func(t *testing.T) {
		l := newLab(t)
		id := l.vmID("DC0_H0_VM0")
		off := l.addCard(id, cardFlags{})
		before := l.cards(id)
		if err := l.c.Fence(l.ctx, id, "mig-1"); err != nil {
			t.Fatalf("Fence: %v", err)
		}
		if unknown, err := l.c.Unfence(l.ctx, id, "mig-1"); err != nil || len(unknown) != 0 {
			t.Fatalf("Unfence = %v, %v", unknown, err)
		}
		if got := l.cards(id); !maps.Equal(got, before) || got[off] != (cardFlags{}) {
			t.Errorf("cards after the unfence = %+v; want them as before the fence, %+v", got, before)
		}
	})

	t.Run("a card the fence line does not know is left as it is and named", func(t *testing.T) {
		l := newLab(t)
		id := l.vmID("DC0_H0_VM0")
		if err := l.c.Fence(l.ctx, id, "mig-1"); err != nil {
			t.Fatalf("Fence: %v", err)
		}
		added := l.addCard(id, cardFlags{connected: true, atPowerOn: true})
		unknown, err := l.c.Unfence(l.ctx, id, "mig-1")
		if err != nil || !slices.Equal(unknown, []int32{added}) {
			t.Fatalf("Unfence = %v, %v; want the card %d named", unknown, err, added)
		}
		for k, got := range l.cards(id) {
			if got != (cardFlags{connected: true, atPowerOn: true}) {
				t.Errorf("card %d after the unfence = %+v; want connected", k, got)
			}
		}
	})

	t.Run("a change by another writer is read again", func(t *testing.T) {
		l := newLab(t)
		id := l.vmID("DC0_H0_VM0")
		task, err := l.c.vm(id).Reconfigure(l.ctx, types.VirtualMachineConfigSpec{Annotation: "note"})
		l.wait("set the annotation", task, err)
		var versions []string
		var added int32
		l.hook(func(ctx context.Context, req, res soap.HasFault, next soap.RoundTripper) error {
			body, ok := req.(*reconfigBody)
			if !ok {
				return next.RoundTrip(ctx, req, res)
			}
			versions = append(versions, body.Req.Spec.ChangeVersion)
			if len(versions) == 1 {
				// A card is added between the read and the change.
				added = l.addCard(id, cardFlags{connected: true, atPowerOn: true})
				return refusal(&types.ConcurrentAccess{})
			}
			return next.RoundTrip(ctx, req, res)
		})
		if err := l.c.Fence(l.ctx, id, "mig-1"); err != nil {
			t.Fatalf("Fence: %v", err)
		}
		if len(versions) != 2 || versions[0] == "" || versions[1] == "" || versions[0] == versions[1] {
			t.Fatalf("versions sent = %q; want the one read before and after the other change", versions)
		}
		if got := l.cards(id)[added]; got != (cardFlags{}) {
			t.Errorf("card added in between = %+v; want it disconnected", got)
		}
		if f := l.facts(id); !strings.Contains(f.Annotation, strconv.Itoa(int(added))+":1:1") {
			t.Errorf("annotation = %q; want the card added in between recorded", f.Annotation)
		}
		if _, err := l.c.Unfence(l.ctx, id, "mig-1"); err != nil || len(versions) != 3 || versions[2] == "" {
			t.Errorf("Unfence = %v; versions sent %q; want the version read", err, versions)
		}
	})

	t.Run("a change by another writer every time ends with a named reason", func(t *testing.T) {
		l := newLab(t)
		id := l.vmID("DC0_H0_VM0")
		calls := 0
		l.hook(func(ctx context.Context, req, res soap.HasFault, next soap.RoundTripper) error {
			if _, ok := req.(*reconfigBody); ok {
				calls++
				return refusal(&types.ConcurrentAccess{})
			}
			return next.RoundTrip(ctx, req, res)
		})
		if err := l.c.Fence(l.ctx, id, "mig-1"); !errors.Is(err, source.ErrConcurrentChange) || calls != reconfigAttempts {
			t.Fatalf("Fence = %v after %d changes; want ErrConcurrentChange after %d", err, calls, reconfigAttempts)
		}
		if f := l.facts(id); strings.Contains(f.Annotation, source.FenceAnnotation) || !f.NICs[0].Connected {
			t.Errorf("after the refused fence: annotation %q NICs %+v; want the machine as it was", f.Annotation, f.NICs)
		}
	})
}

func TestUnfenceByAnotherOwner(t *testing.T) {
	l := newLab(t)
	id := l.vmID("DC0_C0_RP0_VM0")
	if err := l.c.Fence(l.ctx, id, "mig-1"); err != nil {
		t.Fatalf("Fence: %v", err)
	}
	if _, err := l.c.Unfence(l.ctx, id, "mig-2"); !errors.Is(err, source.ErrNotFencedByOwner) {
		t.Fatalf("Unfence by another owner = %v; want ErrNotFencedByOwner", err)
	}
	if f := l.facts(id); !strings.Contains(f.Annotation, source.FenceAnnotation+"=mig-1") || f.NICs[0].Connected {
		t.Fatalf("the fence did not stay: annotation %q NICs %+v", f.Annotation, f.NICs)
	}
	// A machine that is off is unfenced too; its card connects at power on.
	if err := l.c.PowerOff(l.ctx, id, 0); err != nil {
		t.Fatalf("PowerOff: %v", err)
	}
	if _, err := l.c.Unfence(l.ctx, id, "mig-1"); err != nil {
		t.Fatalf("Unfence of a machine that is off: %v", err)
	}
	if got := l.startConnected(id); len(got) != 1 || !got[0] || l.facts(id).NICs[0].Connected {
		t.Errorf("unfenced while off: connect at power on %v; want [true] and the card not connected now", got)
	}
}

func TestPowerOffThenPowerOn(t *testing.T) {
	l := newLab(t)
	id := l.vmID("DC0_H0_VM1")
	tools := types.VirtualMachineConfigSpec{ExtraConfig: []types.BaseOptionValue{&types.OptionValue{
		Key: "SET.guest.toolsRunningStatus", Value: string(types.VirtualMachineToolsRunningStatusGuestToolsRunning),
	}}}
	task, err := l.c.vm(id).Reconfigure(l.ctx, tools)
	l.wait("start the guest tools", task, err)
	if !l.facts(id).ToolsRunning {
		t.Fatal("the guest tools do not run")
	}
	if err := l.c.PowerOff(l.ctx, id, time.Second); err != nil {
		t.Fatalf("PowerOff: %v", err)
	}
	if l.facts(id).PoweredOn {
		t.Fatal("the machine still runs after PowerOff")
	}
	if got := l.tasks(id); !strings.Contains(got, " ShutdownGuest ") || strings.Contains(got, " PowerOff ") {
		t.Errorf("tasks = %q; want the guest shut down and no hard power off", got)
	}
	if err := l.c.PowerOff(l.ctx, id, time.Second); err != nil {
		t.Errorf("PowerOff of a machine that is off: %v", err)
	}
	if err := l.c.PowerOn(l.ctx, id); err != nil {
		t.Fatalf("PowerOn: %v", err)
	}
	if !l.facts(id).PoweredOn {
		t.Fatal("the machine is off after PowerOn")
	}
	if err := l.c.PowerOn(l.ctx, id); err != nil {
		t.Errorf("PowerOn of a machine that runs: %v", err)
	}
	if err := l.c.PowerOff(l.ctx, id, 0); err != nil {
		t.Fatalf("PowerOff without a grace: %v", err)
	}
	if got := l.tasks(id); l.facts(id).PoweredOn || !strings.Contains(got, " PowerOff ") {
		t.Errorf("PowerOff without a grace: tasks %q; want a hard power off", got)
	}
}

func TestSnapshotsAndChangeTracking(t *testing.T) {
	l := newLab(t)
	id := l.vmID("DC0_C0_RP0_VM1")
	if cycled, err := l.c.EnableChangeTracking(l.ctx, id); err != nil || !cycled {
		t.Fatalf("EnableChangeTracking = %v, %v; want a snapshot cycle", cycled, err)
	}
	if f := l.facts(id); !f.ChangeTracking || f.Snapshots != 0 {
		t.Fatalf("after EnableChangeTracking: tracking %v snapshots %d; want on and none left", f.ChangeTracking, f.Snapshots)
	}
	// The snapshot cycle turns the tracking on in the disks of a running machine.
	if got := l.tasks(id); !strings.Contains(got, " CreateSnapshotEx ") || !strings.Contains(got, " RemoveSnapshot ") {
		t.Errorf("tasks = %q; want the change-tracking snapshot taken and removed", got)
	}
	if cycled, err := l.c.EnableChangeTracking(l.ctx, id); err != nil || cycled {
		t.Fatalf("EnableChangeTracking again = %v, %v; want no snapshot", cycled, err)
	}

	// Ours is taken second, so it is a child of the manual one.
	manual, err := l.c.CreateSnapshot(l.ctx, id, "before-upgrade")
	if err != nil {
		t.Fatalf("CreateSnapshot: %v", err)
	}
	ours, err := l.c.CreateSnapshot(l.ctx, id, "openova-mig-m1-c1")
	if err != nil {
		t.Fatalf("CreateSnapshot: %v", err)
	}
	if !strings.HasPrefix(ours, "snapshot-") {
		t.Errorf("snapshot identifier = %q", ours)
	}
	if n := l.facts(id).Snapshots; n != 2 {
		t.Fatalf("snapshots = %d, want 2", n)
	}
	if _, err := l.c.RemoveStaleSnapshots(l.ctx, id, nil, 0); err == nil {
		t.Error("RemoveStaleSnapshots with no test of the names succeeded")
	}
	if _, other := source.CycleSnapshot("p-", "m1-c5", 0); !other("p-m1-c5-c3") || other("p-m1-c5") {
		t.Error("the stale of the migration m1-c5 misreads p-m1-c5-c3 or p-m1-c5: the cycle is after the last -c")
	}
	_, stale := source.CycleSnapshot("openova-mig-", "m1", 2)
	if n, err := l.c.RemoveStaleSnapshots(l.ctx, id, stale, time.Hour); err != nil || n != 0 {
		t.Errorf("RemoveStaleSnapshots of young snapshots = %d, %v; want 0", n, err)
	}
	if n, err := l.c.RemoveStaleSnapshots(l.ctx, id, stale, 0); err != nil || n != 1 {
		t.Errorf("RemoveStaleSnapshots = %d, %v; want 1", n, err)
	}
	if n := l.facts(id).Snapshots; n != 1 {
		t.Fatalf("snapshots after the clean-up = %d, want the other one", n)
	}
	if err := l.c.RemoveSnapshot(l.ctx, id, manual); err != nil {
		t.Fatalf("RemoveSnapshot: %v", err)
	}
	if n := l.facts(id).Snapshots; n != 0 {
		t.Fatalf("snapshots = %d, want 0", n)
	}

	t.Run("the run ends while the snapshot task runs", func(t *testing.T) {
		l := newLab(t)
		id := l.vmID("DC0_C0_RP0_VM1")
		delayTask(t, "CreateSnapshotEx", 300)
		ctx, cancel := context.WithCancel(l.ctx)
		defer cancel()
		l.hook(func(hctx context.Context, req, res soap.HasFault, next soap.RoundTripper) error {
			err := next.RoundTrip(hctx, req, res)
			if _, ok := req.(*methods.CreateSnapshot_TaskBody); ok {
				cancel()
			}
			return err
		})
		_, err := l.c.CreateSnapshot(ctx, id, "openova-mig-m1-c1")
		var se *SnapshotError
		if !errors.As(err, &se) || !se.Removed || !errors.Is(err, context.Canceled) {
			t.Fatalf("CreateSnapshot = %v; want a snapshot error that says the snapshot was removed", err)
		}
		l.settle(id)
		if n := l.facts(id).Snapshots; n != 0 {
			t.Errorf("snapshots = %d; want 0", n)
		}
	})

	t.Run("a refused snapshot leaves none", func(t *testing.T) {
		l := newLab(t)
		id := l.vmID("DC0_C0_RP0_VM1")
		l.hook(func(hctx context.Context, req, res soap.HasFault, next soap.RoundTripper) error {
			if _, ok := req.(*methods.CreateSnapshot_TaskBody); ok {
				return refusal(&types.InvalidState{})
			}
			return next.RoundTrip(hctx, req, res)
		})
		_, err := l.c.CreateSnapshot(l.ctx, id, "openova-mig-m1-c1")
		var se *SnapshotError
		if !errors.As(err, &se) || !se.Removed {
			t.Fatalf("CreateSnapshot = %v; want a snapshot error that says none is left", err)
		}
		cycled, err := l.c.EnableChangeTracking(l.ctx, id)
		if !cycled || !errors.As(err, &se) || !se.Removed {
			t.Fatalf("EnableChangeTracking = %v, %v; want the cycle's snapshot refused and none left", cycled, err)
		}
		if n := l.facts(id).Snapshots; n != 0 {
			t.Errorf("snapshots = %d; want 0", n)
		}
	})

	t.Run("the wait's own limit runs out and names the snapshot that may remain", func(t *testing.T) {
		l := newLab(t)
		id := l.vmID("DC0_C0_RP0_VM1")
		delayTask(t, "CreateSnapshotEx", 1000)
		old := cleanupTimeout
		cleanupTimeout = 100 * time.Millisecond
		t.Cleanup(func() { cleanupTimeout = old })
		_, err := l.c.CreateSnapshot(l.ctx, id, "openova-mig-m1-c1")
		var se *SnapshotError
		if !errors.As(err, &se) || se.Removed || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("CreateSnapshot = %v; want a snapshot error of the wait's limit that says the snapshot may remain", err)
		}
		for _, want := range []string{`"openova-mig-m1-c1"`, "the VM " + id, "may remain"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("CreateSnapshot error %q does not say %q", err, want)
			}
		}
		l.settle(id)
		if n := l.facts(id).Snapshots; n != 1 {
			t.Errorf("snapshots = %d; want the one the late task made", n)
		}
	})

	t.Run("a failed removal says the snapshot stays", func(t *testing.T) {
		l := newLab(t)
		id := l.vmID("DC0_C0_RP0_VM1")
		ctx, cancel := context.WithCancel(l.ctx)
		defer cancel()
		l.hook(func(hctx context.Context, req, res soap.HasFault, next soap.RoundTripper) error {
			if _, ok := req.(*methods.RemoveSnapshot_TaskBody); ok {
				return refusal(&types.InvalidState{})
			}
			err := next.RoundTrip(hctx, req, res)
			if _, ok := req.(*methods.CreateSnapshot_TaskBody); ok {
				cancel()
			}
			return err
		})
		_, err := l.c.CreateSnapshot(ctx, id, "openova-mig-m1-c1")
		var se *SnapshotError
		if !errors.As(err, &se) || se.Removed {
			t.Fatalf("CreateSnapshot = %v; want a snapshot error that says the snapshot was not removed", err)
		}
		l.settle(id)
		if n := l.facts(id).Snapshots; n != 1 {
			t.Errorf("snapshots = %d; want the one whose removal failed", n)
		}
	})
}

func TestThumbprintMismatch(t *testing.T) {
	l := newLab(t)
	wrong := "00:11:22:33:44:55:66:77:88:99:AA:BB:CC:DD:EE:FF:00:11:22:33"
	if _, err := New(l.ctx, l.url, wrong, "", l.userFile, l.secretFile); !errors.Is(err, ErrThumbprintMismatch) {
		t.Fatalf("New with a wrong thumbprint = %v; want ErrThumbprintMismatch", err)
	}
	ca := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: l.srv.Certificate().Raw}))
	if _, err := New(l.ctx, l.url, wrong, ca, l.userFile, l.secretFile); !errors.Is(err, ErrThumbprintMismatch) {
		t.Fatalf("New with a trusted CA and a wrong thumbprint = %v; want ErrThumbprintMismatch", err)
	}
	c, err := New(l.ctx, l.url, strings.ToLower(l.thumb), ca, l.userFile, l.secretFile)
	if err != nil {
		t.Fatalf("New with a trusted CA and the thumbprint: %v", err)
	}
	if err := c.Close(l.ctx); err != nil {
		t.Errorf("Close: %v", err)
	}
	if _, err := New(l.ctx, l.url, "", "", l.userFile, l.secretFile); err == nil {
		t.Error("New without a thumbprint succeeded")
	}

	// Through a proxy net/http makes its own handshake past the dialer: the
	// client reaches the endpoint directly, and its TLS settings check the
	// thumbprint in any handshake.
	if l.c.vc.DefaultTransport().Proxy != nil {
		t.Error("the client takes a proxy from the environment")
	}
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		up, err := net.Dial("tcp", r.Host)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		down, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			_ = up.Close()
			return
		}
		_, _ = io.WriteString(down, "HTTP/1.1 200 Connection established\r\n\r\n")
		go func() { _, _ = io.Copy(up, down); _ = up.Close() }()
		_, _ = io.Copy(down, up)
		_ = down.Close()
	}))
	defer proxy.Close()
	pu, err := url.Parse(proxy.URL)
	if err != nil {
		t.Fatalf("parse the proxy url: %v", err)
	}
	for tp, want := range map[string]error{wrong: ErrThumbprintMismatch, strings.ToUpper(l.thumb): nil} {
		cfg, err := tlsConfig(tp, ca)
		if err != nil {
			t.Fatalf("tlsConfig: %v", err)
		}
		hc := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(pu), TLSClientConfig: cfg}}
		req, err := http.NewRequestWithContext(l.ctx, http.MethodGet, l.url, nil)
		if err != nil {
			t.Fatalf("request: %v", err)
		}
		resp, err := hc.Do(req)
		if err == nil {
			_ = resp.Body.Close()
		}
		hc.CloseIdleConnections()
		if !errors.Is(err, want) {
			t.Errorf("through a proxy with thumbprint %s: %v; want %v", tp, err, want)
		}
	}
}

// TestCredentialsReadAtEverySignIn ends the session and checks the next call
// signs in again from the files, as they are at that moment.
func TestCredentialsReadAtEverySignIn(t *testing.T) {
	l := newLab(t)
	for path, content := range map[string]string{l.userFile: "administrator@vsphere.local\n", l.secretFile: "lab-only\n"} {
		if err := l.c.sm.Logout(l.ctx); err != nil {
			t.Fatalf("end the session: %v", err)
		}
		// The keep-alive check never signs in: that is left to the next call.
		if err := l.c.keepAlive(); err != nil {
			t.Errorf("keepAlive: %v", err)
		}
		if s, err := l.c.sm.UserSession(l.ctx); err != nil || s != nil {
			t.Errorf("session after keepAlive = %v, %v; want none", s, err)
		}
		if err := os.Remove(path); err != nil {
			t.Fatalf("remove %s: %v", path, err)
		}
		if _, _, err := l.c.Ping(l.ctx); err == nil || !strings.Contains(err.Error(), "credential file") {
			t.Fatalf("Ping without %s = %v; want a credential file error", path, err)
		}
		writeFile(t, path, content)
		if _, _, err := l.c.Ping(l.ctx); err != nil {
			t.Fatalf("Ping after %s came back: %v", path, err)
		}
	}
	if _, err := New(l.ctx, l.url, l.thumb, "", filepath.Join(t.TempDir(), "none"), l.secretFile); err == nil {
		t.Error("New without a user file succeeded")
	}
	empty := filepath.Join(t.TempDir(), "empty")
	writeFile(t, empty, "\n")
	if _, err := New(l.ctx, l.url, l.thumb, "", l.userFile, empty); err == nil {
		t.Error("New with an empty secret file succeeded")
	}
}

func TestGuestFamily(t *testing.T) {
	cases := map[string]string{
		"windows2019srv_64Guest": "windows",
		"winNetStandardGuest":    "windows",
		"rhel9_64Guest":          "linux",
		"centos8_64Guest":        "linux",
		"oracleLinux8_64Guest":   "linux",
		"sles15_64Guest":         "linux",
		"ubuntu64Guest":          "linux",
		"debian12_64Guest":       "linux",
		"almalinux_64Guest":      "linux",
		"rockylinux_64Guest":     "linux",
		"fedora64Guest":          "linux",
		"amazonlinux3_64Guest":   "linux",
		"other5xLinux64Guest":    "linux",
		"otherGuest":             "other",
		"freebsd13_64Guest":      "other",
		"":                       "other",
	}
	for id, want := range cases {
		if got := GuestFamily(id); got != want {
			t.Errorf("GuestFamily(%q) = %q, want %q", id, got, want)
		}
	}
	// Every guest id vSphere knows: the non-Linux systems are named here, so
	// a Linux id the prefix list misses fails.
	notLinux := []string{"win", "dos", "freebsd", "solaris", "os2", "ecomstation", "netware",
		"openserver", "unixware", "darwin", "vmkernel", "crx", "otherguest"}
	for _, id := range types.VirtualMachineGuestOsIdentifier("").Strings() {
		want := "linux"
		for _, p := range notLinux {
			if strings.HasPrefix(strings.ToLower(id), p) {
				want = "other"
			}
		}
		if strings.HasPrefix(id, "win") {
			want = "windows"
		}
		if got := GuestFamily(id); got != want {
			t.Errorf("GuestFamily(%q) = %q, want %q", id, got, want)
		}
	}
}

// TestReconfigureSendsAnEmptyAnnotation checks the fence request clears an
// annotation: the simulator ignores an empty one, so the wire form is checked.
func TestReconfigureSendsAnEmptyAnnotation(t *testing.T) {
	d := &types.VirtualE1000{}
	card, ok := ethernet(d)
	if !ok {
		t.Fatal("an E1000 is not a network card")
	}
	empty := ""
	spec := reconfigSpec{ChangeVersion: "v1", Annotation: &empty, DeviceChange: []types.VirtualDeviceConfigSpec{edit(d, card, cardFlags{})}}
	body := reconfigBody{Req: &reconfigRequest{This: vmRef("vm-1"), Spec: spec}}
	b, err := xml.Marshal(&body)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	out := string(b)
	for _, want := range []string{"<changeVersion>v1</changeVersion><annotation></annotation>", `<operation>edit</operation>`, `type="VirtualE1000"`} {
		if !strings.Contains(out, want) {
			t.Errorf("request %s lacks %s", out, want)
		}
	}
	if strings.Contains(out, "remove") {
		t.Errorf("request %s removes a device", out)
	}
	body.Req.Spec = reconfigSpec{ChangeTrackingEnabled: types.NewBool(true)}
	if b, err = xml.Marshal(&body); err != nil || strings.Contains(string(b), "annotation") {
		t.Errorf("a change without an annotation sends %s, %v", b, err)
	}
}

func TestFenceLines(t *testing.T) {
	rec := map[int64]cardFlags{4001: {}, 4000: {connected: true}}
	want := source.FenceAnnotation + "=m\n" + source.FenceCardsAnnotation + "=4000:1:0,4001:0:0\n"
	if got := withFence("", "m", rec); got != want {
		t.Errorf("withFence on empty = %q; want %q", got, want)
	}
	if got, err := fenceCards(want); err != nil || !maps.Equal(got, rec) {
		t.Errorf("fenceCards = %v, %v; want %v", got, err, rec)
	}
	if got := withoutFence("a\n" + want + "b\n"); got != "a\nb\n" {
		t.Errorf("withoutFence = %q; want the other lines byte for byte", got)
	}
	if got := withoutFence(source.FenceAnnotation + "=m"); got != "" {
		t.Errorf("withoutFence of the line alone = %q", got)
	}
	for _, bad := range []string{"4000:1", "4000:2:0", "x:1:0"} {
		if _, err := fenceCards(source.FenceCardsAnnotation + "=" + bad); err == nil {
			t.Errorf("fenceCards of %q succeeded", bad)
		}
	}
	if _, ok := fenceOwner("plain note"); ok {
		t.Error("fenceOwner found an owner in a plain note")
	}
}
