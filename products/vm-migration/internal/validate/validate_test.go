package validate

import (
	"regexp"
	"slices"
	"strings"
	"testing"

	migrationv1alpha1 "github.com/openova-io/openova/products/vm-migration/api/v1alpha1"
	"github.com/openova-io/openova/products/vm-migration/internal/reader"
	"github.com/openova-io/openova/products/vm-migration/internal/source"
)

const (
	hookDigest = "@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	machineID  = "vm-1"
)

// fixture is a warm plan of one machine that raises no concern but
// HardwareAddressChanges, which every machine landing as a cloud server has.
type fixture struct {
	spec  migrationv1alpha1.MigrationPlanSpec
	facts map[string]source.Facts
	in    Inputs
}

func clean() *fixture {
	return &fixture{
		spec: migrationv1alpha1.MigrationPlanSpec{
			Provider: "vcenter",
			Target:   migrationv1alpha1.PlanTarget{Route: migrationv1alpha1.TargetRouteCloudServer, Region: "r1", Organization: "acme"},
			Map:      migrationv1alpha1.PlanMaps{Network: "nets", Storage: "stores"},
			Type:     migrationv1alpha1.MigrationTypeWarm,
			VMs:      []migrationv1alpha1.PlanVM{{ID: machineID, Name: "app01", Flavor: "s.large"}},
			Hooks: []migrationv1alpha1.PlanHook{{
				Name: "notify", Phase: migrationv1alpha1.HookPhasePreCutover, Image: "harbor.example/hooks/notify" + hookDigest,
			}},
		},
		facts: map[string]source.Facts{machineID: {
			ID: machineID, Name: "app01", HardwareVersion: 19, Firmware: "efi", GuestFamily: "linux",
			ToolsRunning: true, ChangeTracking: true,
			Disks: []reader.Disk{{Key: 2000, File: "[ds1] app01/app01.vmdk", CapacityBytes: 10 << 30,
				DatastoreID: "datastore-1", Mode: "persistent", Sharing: "sharingNone"}},
			NICs: []source.NIC{{MAC: "00:50:56:00:00:01", NetworkID: "network-1", IP: "10.0.0.5", Prefix: 24,
				Gateway: "10.0.0.1", Addresses: 1, Connected: true}},
		}},
		in: Inputs{
			Network: &migrationv1alpha1.NetworkMap{
				Spec: migrationv1alpha1.NetworkMapSpec{Map: []migrationv1alpha1.NetworkMapEntry{{
					Source: migrationv1alpha1.MapSource{ID: "network-1"},
				}}},
				Status: migrationv1alpha1.NetworkMapStatus{Resolved: []migrationv1alpha1.ResolvedNetwork{{
					SourceID: "network-1", SubnetID: "subnet-1", CIDR: "10.0.0.0/24",
				}}},
			},
			Storage: &migrationv1alpha1.StorageMap{Spec: migrationv1alpha1.StorageMapSpec{Map: []migrationv1alpha1.StorageMapEntry{{
				Source: migrationv1alpha1.MapSource{ID: "datastore-1"},
			}}}},
			Landing:      Landing{Enabled: true, Image: "ubuntu-22", MaxDisksPerWorker: 2, Firmware: []string{"bios", "efi"}},
			RegistryHost: "harbor.example",
			WriterRegion: "r1",
			Database:     regexp.MustCompile(DefaultDatabasePattern),
		},
	}
}

// machine edits the facts of the fixture's machine.
func (f *fixture) machine(edit func(*source.Facts)) {
	m := f.facts[machineID]
	edit(&m)
	f.facts[machineID] = m
}

func (f *fixture) disk(edit func(*reader.Disk)) {
	f.machine(func(m *source.Facts) { edit(&m.Disks[0]) })
}

func (f *fixture) card(edit func(*source.NIC)) {
	f.machine(func(m *source.Facts) { edit(&m.NICs[0]) })
}

func codes(cs []migrationv1alpha1.Concern) []migrationv1alpha1.ConcernCode {
	out := make([]migrationv1alpha1.ConcernCode, 0, len(cs))
	for _, c := range cs {
		out = append(out, c.Code)
	}
	slices.Sort(out)
	return out
}

func category(cs []migrationv1alpha1.Concern, code migrationv1alpha1.ConcernCode) migrationv1alpha1.ConcernCategory {
	for _, c := range cs {
		if c.Code == code {
			return c.Category
		}
	}
	return ""
}

// TestPlan raises every concern code alone: each case changes the clean
// fixture in one way and expects that code, plus HardwareAddressChanges on a
// machine the source found, and nothing else.
func TestPlan(t *testing.T) {
	const (
		crit = migrationv1alpha1.ConcernCritical
		warn = migrationv1alpha1.ConcernWarning
		info = migrationv1alpha1.ConcernInformation
	)
	cases := []struct {
		name     string
		code     migrationv1alpha1.ConcernCode
		category migrationv1alpha1.ConcernCategory
		edit     func(*fixture)
	}{
		{"the id names no machine", migrationv1alpha1.ConcernCodeNotFound, crit, func(f *fixture) {
			f.facts = map[string]source.Facts{}
		}},
		{"the name differs", migrationv1alpha1.ConcernCodeNameMismatch, crit, func(f *fixture) {
			f.spec.VMs[0].Name = "app02"
		}},
		{"a warm copy of hardware version 4", migrationv1alpha1.ConcernCodeHardwareVersionTooOld, crit, func(f *fixture) {
			f.machine(func(m *source.Facts) { m.HardwareVersion = 4 })
		}},
		{"a warm copy of hardware version 6", migrationv1alpha1.ConcernCodeHardwareVersionTooOld, crit, func(f *fixture) {
			f.machine(func(m *source.Facts) { m.HardwareVersion = 6 })
		}},
		{"a warm copy of hardware version 7 is copied", "", "", func(f *fixture) {
			f.machine(func(m *source.Facts) { m.HardwareVersion = 7 })
		}},
		{"as many disks as a worker attaches", "", "", func(f *fixture) {
			f.machine(func(m *source.Facts) {
				d := m.Disks[0]
				d.Key = 2001
				m.Disks = append(m.Disks, d)
			})
		}},
		{"a physical raw device mapping", migrationv1alpha1.ConcernCodePhysicalRawDevice, crit, func(f *fixture) {
			f.disk(func(d *reader.Disk) { d.RawDevice = "physical" })
		}},
		{"a multi-writer disk", migrationv1alpha1.ConcernCodeSharedDisk, crit, func(f *fixture) {
			f.disk(func(d *reader.Disk) { d.Sharing = "sharingMultiWriter" })
		}},
		{"an independent disk on a warm copy", migrationv1alpha1.ConcernCodeIndependentDisk, crit, func(f *fixture) {
			f.disk(func(d *reader.Disk) { d.Mode = "independent_persistent" })
		}},
		{"more disks than a worker attaches", migrationv1alpha1.ConcernCodeTooManyDisks, crit, func(f *fixture) {
			f.machine(func(m *source.Facts) {
				for _, key := range []int32{2001, 2002} {
					d := m.Disks[0]
					d.Key = key
					m.Disks = append(m.Disks, d)
				}
			})
		}},
		{"a card on an unmapped network", migrationv1alpha1.ConcernCodeUnmappedNetwork, crit, func(f *fixture) {
			f.card(func(n *source.NIC) { n.NetworkID = "network-9" })
		}},
		{"a disk on an unmapped datastore", migrationv1alpha1.ConcernCodeUnmappedDatastore, crit, func(f *fixture) {
			f.disk(func(d *reader.Disk) { d.DatastoreID = "datastore-9" })
		}},
		{"a card address outside the target subnet", migrationv1alpha1.ConcernCodeAddressOutsideSubnet, crit, func(f *fixture) {
			f.card(func(n *source.NIC) { n.IP = "10.1.0.5" })
		}},
		{"no address and no ip", migrationv1alpha1.ConcernCodeAddressUnknown, crit, func(f *fixture) {
			f.card(func(n *source.NIC) { n.IP, n.Prefix, n.Addresses = "", 0, 0 })
		}},
		{"firmware the landing route does not support", migrationv1alpha1.ConcernCodeFirmwareUnsupported, crit, func(f *fixture) {
			f.in.Landing.Firmware = []string{"bios"}
		}},
		{"a guest neither Linux nor Windows", migrationv1alpha1.ConcernCodeGuestUnsupported, crit, func(f *fixture) {
			f.machine(func(m *source.Facts) { m.GuestFamily = "other" })
		}},
		{"a region other than the writer region", migrationv1alpha1.ConcernCodeRegionNotSupported, crit, func(f *fixture) {
			f.spec.Target.Region = "r2"
		}},
		{"snapshots present", migrationv1alpha1.ConcernCodeSnapshotsPresent, warn, func(f *fixture) {
			f.machine(func(m *source.Facts) { m.Snapshots = 2 })
		}},
		{"one snapshot", migrationv1alpha1.ConcernCodeSnapshotsPresent, warn, func(f *fixture) {
			f.machine(func(m *source.Facts) { m.Snapshots = 1 })
		}},
		{"change tracking off on a warm copy", migrationv1alpha1.ConcernCodeChangeTrackingOff, info, func(f *fixture) {
			f.machine(func(m *source.Facts) { m.ChangeTracking = false })
		}},
		{"guest tools not running", migrationv1alpha1.ConcernCodeToolsNotRunning, warn, func(f *fixture) {
			f.machine(func(m *source.Facts) { m.ToolsRunning = false })
		}},
		{"a cold copy of an old machine raises only the hardware address change", migrationv1alpha1.ConcernCodeHardwareAddressChanges, info, func(f *fixture) {
			f.spec.Type = migrationv1alpha1.MigrationTypeCold
			f.machine(func(m *source.Facts) { m.HardwareVersion, m.ChangeTracking = 4, false })
			f.disk(func(d *reader.Disk) { d.Mode = "independent_persistent" })
		}},
		{"a Windows guest with a virtual TPM", migrationv1alpha1.ConcernCodeEncryptedDiskSuspected, warn, func(f *fixture) {
			f.machine(func(m *source.Facts) { m.GuestFamily, m.HasVTPM = "windows", true })
		}},
		{"a Windows guest without a virtual TPM", "", "", func(f *fixture) {
			f.machine(func(m *source.Facts) { m.GuestFamily = "windows" })
		}},
		{"a Linux guest with a virtual TPM", "", "", func(f *fixture) {
			f.machine(func(m *source.Facts) { m.HasVTPM = true })
		}},
		{"a shared bus", migrationv1alpha1.ConcernCodeClusterMemberSuspected, info, func(f *fixture) {
			f.machine(func(m *source.Facts) { m.SharedBus = true })
		}},
		{"an anti-affinity rule", migrationv1alpha1.ConcernCodeClusterMemberSuspected, info, func(f *fixture) {
			f.machine(func(m *source.Facts) { m.InAntiAffinity = true })
		}},
		{"an annotation naming a database", migrationv1alpha1.ConcernCodeDatabaseSuspected, info, func(f *fixture) {
			f.machine(func(m *source.Facts) { m.Annotation = "primary PostgreSQL of billing" })
		}},
		{"a guest name naming a database", migrationv1alpha1.ConcernCodeDatabaseSuspected, info, func(f *fixture) {
			f.spec.VMs[0].Name = "billing-mongo"
			f.machine(func(m *source.Facts) { m.Name = "billing-mongo" })
		}},
		{"a card with two addresses", migrationv1alpha1.ConcernCodeMultipleAddresses, warn, func(f *fixture) {
			f.card(func(n *source.NIC) { n.Addresses = 2 })
		}},
		{"two connected cards", migrationv1alpha1.ConcernCodeMultipleNics, crit, func(f *fixture) {
			f.machine(func(m *source.Facts) {
				n := m.NICs[0]
				n.MAC, n.IP = "00:50:56:00:00:02", "10.0.0.6"
				m.NICs = append(m.NICs, n)
			})
		}},
		{"the cloud-server route not offered", migrationv1alpha1.ConcernCodeRouteNotOffered, crit, func(f *fixture) {
			f.in.Landing.Enabled = false
		}},
		{"landing on with no image to boot", migrationv1alpha1.ConcernCodeRouteNotOffered, crit, func(f *fixture) {
			f.in.Landing.Image = " "
		}},
		{"a hook image from another registry", migrationv1alpha1.ConcernCodeHookImageNotLocal, crit, func(f *fixture) {
			f.spec.Hooks[0].Image = "ghcr.io/hooks/notify" + hookDigest
		}},
		{"a hook image from a host that only starts like the registry", migrationv1alpha1.ConcernCodeHookImageNotLocal, crit, func(f *fixture) {
			f.spec.Hooks[0].Image = "harbor.example.evil.io/hooks/notify" + hookDigest
		}},
		{"a clean warm plan", "", "", func(*fixture) {}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := clean()
			tc.edit(f)
			got := Plan(&f.spec, f.facts, f.in)
			if len(got) != 1 {
				t.Fatalf("Plan returned %d machines, want 1", len(got))
			}
			cs := got[machineID]
			want := []migrationv1alpha1.ConcernCode{migrationv1alpha1.ConcernCodeHardwareAddressChanges}
			switch tc.code {
			case "", migrationv1alpha1.ConcernCodeHardwareAddressChanges:
			case migrationv1alpha1.ConcernCodeNotFound:
				want = []migrationv1alpha1.ConcernCode{tc.code}
			default:
				want = append(want, tc.code)
			}
			slices.Sort(want)
			if !slices.Equal(codes(cs), want) {
				t.Fatalf("codes = %v, want %v (concerns %+v)", codes(cs), want, cs)
			}
			if tc.code != "" {
				if c := category(cs, tc.code); c != tc.category {
					t.Errorf("%s is %q, want %q", tc.code, c, tc.category)
				}
			}
			for _, c := range cs {
				if c.Message == "" {
					t.Errorf("%s has no message", c.Code)
				}
			}
			if HasCritical(cs) != (tc.category == crit) {
				t.Errorf("HasCritical = %v with %v", HasCritical(cs), codes(cs))
			}
		})
	}
}

// TestAddressOverride checks that the plan's ip stands in for the address of
// the first connected card, and only that card.
func TestAddressOverride(t *testing.T) {
	only := []migrationv1alpha1.ConcernCode{migrationv1alpha1.ConcernCodeHardwareAddressChanges}
	cases := []struct {
		name   string
		ip     string
		cardIP string
		want   []migrationv1alpha1.ConcernCode
	}{
		{"an ip inside the subnet replaces a card address outside it", "10.0.0.9", "192.168.1.5", only},
		{"an ip outside the subnet is refused", "10.9.0.9", "10.0.0.5", []migrationv1alpha1.ConcernCode{
			migrationv1alpha1.ConcernCodeAddressOutsideSubnet, migrationv1alpha1.ConcernCodeHardwareAddressChanges,
		}},
		{"an ip stands in for a card without an address", "10.0.0.9", "", only},
		{"an ip that is no address is refused", "not-an-address", "10.0.0.5", []migrationv1alpha1.ConcernCode{
			migrationv1alpha1.ConcernCodeAddressOutsideSubnet, migrationv1alpha1.ConcernCodeHardwareAddressChanges,
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := clean()
			f.spec.VMs[0].IP = tc.ip
			f.card(func(n *source.NIC) { n.IP = tc.cardIP })
			if got := codes(Plan(&f.spec, f.facts, f.in)[machineID]); !slices.Equal(got, tc.want) {
				t.Fatalf("codes = %v, want %v", got, tc.want)
			}
		})
	}

	t.Run("the ip goes to the first connected card", func(t *testing.T) {
		f := clean()
		f.spec.VMs[0].IP = "10.0.0.9"
		f.machine(func(m *source.Facts) {
			first := m.NICs[0]
			first.Connected, first.IP, first.MAC = false, "192.168.1.5", "00:50:56:00:00:00"
			m.NICs = append([]source.NIC{first}, m.NICs...)
		})
		got := codes(Plan(&f.spec, f.facts, f.in)[machineID])
		want := []migrationv1alpha1.ConcernCode{migrationv1alpha1.ConcernCodeAddressOutsideSubnet, migrationv1alpha1.ConcernCodeHardwareAddressChanges}
		if !slices.Equal(got, want) {
			t.Fatalf("codes = %v, want %v", got, want)
		}
	})
}

func TestUncheckedInputs(t *testing.T) {
	t.Run("a network without a resolved subnet is not measured", func(t *testing.T) {
		f := clean()
		f.in.Network.Status.Resolved = nil
		f.card(func(n *source.NIC) { n.IP = "192.168.1.5" })
		want := []migrationv1alpha1.ConcernCode{migrationv1alpha1.ConcernCodeHardwareAddressChanges}
		if got := codes(Plan(&f.spec, f.facts, f.in)[machineID]); !slices.Equal(got, want) {
			t.Fatalf("codes = %v, want %v", got, want)
		}
	})
	t.Run("no worker limit when no route is offered", func(t *testing.T) {
		f := clean()
		f.in.Landing = Landing{Firmware: []string{"efi"}}
		f.machine(func(m *source.Facts) { m.Disks = append(m.Disks, m.Disks[0], m.Disks[0]) })
		want := []migrationv1alpha1.ConcernCode{migrationv1alpha1.ConcernCodeHardwareAddressChanges, migrationv1alpha1.ConcernCodeRouteNotOffered}
		if got := codes(Plan(&f.spec, f.facts, f.in)[machineID]); !slices.Equal(got, want) {
			t.Fatalf("codes = %v, want %v", got, want)
		}
	})
	t.Run("landing on with no image names the missing image", func(t *testing.T) {
		f := clean()
		f.in.Landing.Image = ""
		cs := Plan(&f.spec, f.facts, f.in)[machineID]
		want := []migrationv1alpha1.ConcernCode{migrationv1alpha1.ConcernCodeHardwareAddressChanges, migrationv1alpha1.ConcernCodeRouteNotOffered}
		if got := codes(cs); !slices.Equal(got, want) {
			t.Fatalf("codes = %v, want %v", got, want)
		}
		for _, c := range cs {
			if c.Code == migrationv1alpha1.ConcernCodeRouteNotOffered && !strings.Contains(c.Message, "landing.image") {
				t.Errorf("message %q does not name landing.image", c.Message)
			}
		}
	})
	t.Run("plan-wide concerns reach a machine the source did not find", func(t *testing.T) {
		f := clean()
		f.spec.VMs = append(f.spec.VMs, migrationv1alpha1.PlanVM{ID: "vm-2", Flavor: "s.large"})
		f.spec.Target.Region = "r2"
		got := Plan(&f.spec, f.facts, f.in)
		want := []migrationv1alpha1.ConcernCode{migrationv1alpha1.ConcernCodeNotFound, migrationv1alpha1.ConcernCodeRegionNotSupported}
		if c := codes(got["vm-2"]); !slices.Equal(c, want) {
			t.Fatalf("vm-2 codes = %v, want %v", c, want)
		}
	})
}

func TestStatus(t *testing.T) {
	f := clean()
	f.spec.VMs = append(f.spec.VMs, migrationv1alpha1.PlanVM{ID: "vm-2", Flavor: "s.large"}, migrationv1alpha1.PlanVM{ID: "vm-3", Flavor: "s.large"})
	odd := f.facts[machineID]
	odd.ID, odd.Firmware, odd.GuestFamily = "vm-3", "unknown", "plan9"
	odd.NICs = []source.NIC{{MAC: "00:50:56:00:00:03", Prefix: 300}}
	f.facts["vm-3"] = odd
	concerns := Plan(&f.spec, f.facts, f.in)
	got := Status(&f.spec, f.facts, concerns)
	if len(got) != 3 || got[0].ID != machineID || got[1].ID != "vm-2" || got[2].ID != "vm-3" {
		t.Fatalf("status ids = %+v, want vm-1, vm-2, vm-3 in spec order", got)
	}
	one := got[0]
	if one.Name != "app01" || one.Firmware != migrationv1alpha1.FirmwareEFI || one.GuestFamily != migrationv1alpha1.GuestFamilyLinux {
		t.Errorf("vm-1 = %+v", one)
	}
	wantDisk := migrationv1alpha1.SourceDisk{Key: 2000, File: "[ds1] app01/app01.vmdk", CapacityBytes: 10 << 30, DatastoreID: "datastore-1"}
	if len(one.Disks) != 1 || one.Disks[0] != wantDisk {
		t.Errorf("vm-1 disks = %+v, want %+v", one.Disks, wantDisk)
	}
	wantNIC := migrationv1alpha1.SourceNIC{MAC: "00:50:56:00:00:01", NetworkID: "network-1", Connected: true, IP: "10.0.0.5", Prefix: 24, Gateway: "10.0.0.1"}
	if len(one.NICs) != 1 || one.NICs[0] != wantNIC {
		t.Errorf("vm-1 cards = %+v, want %+v", one.NICs, wantNIC)
	}
	if !slices.Equal(codes(one.Concerns), codes(concerns[machineID])) {
		t.Errorf("vm-1 concerns = %v, want %v", codes(one.Concerns), codes(concerns[machineID]))
	}
	if two := got[1]; two.Name != "" || len(two.Disks) != 0 || len(two.NICs) != 0 ||
		!slices.Equal(codes(two.Concerns), []migrationv1alpha1.ConcernCode{migrationv1alpha1.ConcernCodeNotFound}) {
		t.Errorf("vm-2 = %+v, want only NotFound", two)
	}
	if three := got[2]; three.Name != "app01" || three.Firmware != "" || three.GuestFamily != "" || three.NICs[0].Prefix != 0 {
		t.Errorf("vm-3 = %+v, want values outside the enumerations left empty", three)
	}
	// vm-3 has no name in the plan, so the source's name is no mismatch.
	wantThree := []migrationv1alpha1.ConcernCode{migrationv1alpha1.ConcernCodeAddressUnknown, migrationv1alpha1.ConcernCodeFirmwareUnsupported,
		migrationv1alpha1.ConcernCodeHardwareAddressChanges, migrationv1alpha1.ConcernCodeUnmappedNetwork}
	slices.Sort(wantThree)
	if c := codes(got[2].Concerns); !slices.Equal(c, wantThree) {
		t.Errorf("vm-3 concerns = %v, want %v", c, wantThree)
	}
}

func TestPrimaryCard(t *testing.T) {
	cases := []struct {
		nics []source.NIC
		want int
	}{
		{nil, -1},
		{[]source.NIC{{}, {}}, 0},
		{[]source.NIC{{}, {Connected: true}, {Connected: true}}, 1},
	}
	for _, tc := range cases {
		if got := PrimaryCard(tc.nics); got != tc.want {
			t.Errorf("PrimaryCard(%+v) = %d, want %d", tc.nics, got, tc.want)
		}
	}
}
