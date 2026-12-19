// Package validate checks the machines of a MigrationPlan against what the
// source says about them, the plan's maps and what the landing route offers.
// It is a pure function of its inputs: it reads nothing and changes nothing.
package validate

import (
	"fmt"
	"net/netip"
	"regexp"
	"slices"
	"strings"

	migrationv1alpha1 "github.com/openova-io/openova/products/vm-migration/api/v1alpha1"
	"github.com/openova-io/openova/products/vm-migration/internal/source"
)

// minWarmHardwareVersion is the oldest virtual hardware version that tracks
// changed blocks, which a warm copy needs.
const minWarmHardwareVersion = 7

// DefaultDatabasePattern is the pattern of a guest name or annotation that
// suggests a database server.
const DefaultDatabasePattern = `(?i)(sql|ora|db|pg|mongo)`

// Landing is what the landing route of the Sovereign offers.
type Landing struct {
	// Enabled says whether landing is switched on. The cloud-server route is
	// offered only when it is and Image is set.
	Enabled bool
	// Image is the key of the image catalogue a landed machine boots. Empty,
	// the controller runs no Migration reconciler, so the route is not
	// offered even with Enabled.
	Image string
	// MaxDisksPerWorker is the most disks one worker attaches; 0 when no
	// route is offered, and then no machine is measured against it.
	MaxDisksPerWorker int
	// Firmware lists the boot firmware the landed server supports.
	Firmware []string
}

// Inputs are everything validation reads besides the plan and the facts.
type Inputs struct {
	// Network is the plan's network map, its status resolved by the maps
	// controller.
	Network *migrationv1alpha1.NetworkMap
	// Storage is the plan's storage map.
	Storage *migrationv1alpha1.StorageMap
	// Landing is what the landing route offers.
	Landing Landing
	// RegistryHost is the Sovereign's own registry host.
	RegistryHost string
	// WriterRegion is the region whose controller writes.
	WriterRegion string
	// Database matches a guest name or annotation that suggests a database
	// server; the controller's configuration always sets it.
	Database *regexp.Regexp
}

// Plan returns the concerns of every machine of spec, by machine id. facts
// holds what the source answered for each id; an id it does not hold names
// no machine.
func Plan(spec *migrationv1alpha1.MigrationPlanSpec, facts map[string]source.Facts, in Inputs) map[string][]migrationv1alpha1.Concern {
	planWide := planConcerns(spec, in)
	out := make(map[string][]migrationv1alpha1.Concern, len(spec.VMs))
	for _, vm := range spec.VMs {
		var cs []migrationv1alpha1.Concern
		f, found := facts[vm.ID]
		if found {
			cs = machine(spec, vm, f, in)
		} else {
			cs = append(cs, critical(migrationv1alpha1.ConcernCodeNotFound,
				fmt.Sprintf("the source has no machine %q", vm.ID)))
		}
		out[vm.ID] = append(cs, planWide...)
	}
	return out
}

// Status returns the status entry of every machine of spec, in spec order:
// what the source said about it and its concerns. A firmware or guest family
// outside the API's enumerations is left empty, so the status stays writable.
func Status(spec *migrationv1alpha1.MigrationPlanSpec, facts map[string]source.Facts, concerns map[string][]migrationv1alpha1.Concern) []migrationv1alpha1.PlanVMStatus {
	out := make([]migrationv1alpha1.PlanVMStatus, 0, len(spec.VMs))
	for _, vm := range spec.VMs {
		s := migrationv1alpha1.PlanVMStatus{ID: vm.ID, Concerns: concerns[vm.ID]}
		if f, ok := facts[vm.ID]; ok {
			s.Name = f.Name
			if fw := migrationv1alpha1.Firmware(f.Firmware); fw == migrationv1alpha1.FirmwareBIOS || fw == migrationv1alpha1.FirmwareEFI {
				s.Firmware = fw
			}
			switch g := migrationv1alpha1.GuestFamily(f.GuestFamily); g {
			case migrationv1alpha1.GuestFamilyLinux, migrationv1alpha1.GuestFamilyWindows, migrationv1alpha1.GuestFamilyOther:
				s.GuestFamily = g
			}
			for _, d := range f.Disks {
				s.Disks = append(s.Disks, migrationv1alpha1.SourceDisk{Key: d.Key, File: d.File, CapacityBytes: d.CapacityBytes, DatastoreID: d.DatastoreID})
			}
			for _, n := range f.NICs {
				s.NICs = append(s.NICs, migrationv1alpha1.SourceNIC{MAC: n.MAC, NetworkID: n.NetworkID, Connected: n.Connected, IP: n.IP, Prefix: prefixLength(n.Prefix), Gateway: n.Gateway})
			}
		}
		out = append(out, s)
	}
	return out
}

// prefixLength keeps a prefix length that an address can have, 0 otherwise.
func prefixLength(p int) int32 {
	if p < 0 || p > 128 {
		return 0
	}
	return int32(p)
}

// HasCritical says whether any concern is critical.
func HasCritical(concerns []migrationv1alpha1.Concern) bool {
	return slices.ContainsFunc(concerns, func(c migrationv1alpha1.Concern) bool {
		return c.Category == migrationv1alpha1.ConcernCritical
	})
}

// planConcerns are the concerns of the plan's target and hooks; every
// machine carries them.
func planConcerns(spec *migrationv1alpha1.MigrationPlanSpec, in Inputs) []migrationv1alpha1.Concern {
	var cs []migrationv1alpha1.Concern
	if spec.Target.Region != in.WriterRegion {
		cs = append(cs, critical(migrationv1alpha1.ConcernCodeRegionNotSupported,
			fmt.Sprintf("target region %q is not the writer region %q", spec.Target.Region, in.WriterRegion)))
	}
	if spec.Target.Route == migrationv1alpha1.TargetRouteCloudServer {
		switch {
		case !in.Landing.Enabled:
			cs = append(cs, critical(migrationv1alpha1.ConcernCodeRouteNotOffered,
				"the cloud-server route is not offered on this Sovereign"))
		case strings.TrimSpace(in.Landing.Image) == "":
			cs = append(cs, critical(migrationv1alpha1.ConcernCodeRouteNotOffered,
				"the cloud-server route is not offered on this Sovereign: landing names no image (landing.image) for a landed machine to boot"))
		}
	}
	for _, h := range spec.Hooks {
		if !strings.HasPrefix(h.Image, in.RegistryHost+"/") {
			cs = append(cs, critical(migrationv1alpha1.ConcernCodeHookImageNotLocal,
				fmt.Sprintf("hook %q image does not come from the registry %s", h.Name, in.RegistryHost)))
		}
	}
	return cs
}

// machine returns the concerns of one machine the source described.
func machine(spec *migrationv1alpha1.MigrationPlanSpec, vm migrationv1alpha1.PlanVM, f source.Facts, in Inputs) []migrationv1alpha1.Concern {
	warm := spec.Type == migrationv1alpha1.MigrationTypeWarm
	cloudServer := spec.Target.Route == migrationv1alpha1.TargetRouteCloudServer
	var cs []migrationv1alpha1.Concern
	add := func(c migrationv1alpha1.Concern) { cs = append(cs, c) }

	if vm.Name != "" && vm.Name != f.Name {
		add(critical(migrationv1alpha1.ConcernCodeNameMismatch,
			fmt.Sprintf("the machine is named %q, the plan expects %q", f.Name, vm.Name)))
	}
	if warm && f.HardwareVersion < minWarmHardwareVersion {
		add(critical(migrationv1alpha1.ConcernCodeHardwareVersionTooOld,
			fmt.Sprintf("hardware version %d is below %d, which a warm copy needs", f.HardwareVersion, minWarmHardwareVersion)))
	}
	cs = append(cs, disks(f, warm, in)...)
	cs = append(cs, cards(vm, f, cloudServer, in)...)
	if !slices.Contains(in.Landing.Firmware, f.Firmware) {
		add(critical(migrationv1alpha1.ConcernCodeFirmwareUnsupported,
			fmt.Sprintf("firmware %q is not supported by the landing route", f.Firmware)))
	}
	if f.GuestFamily == string(migrationv1alpha1.GuestFamilyOther) {
		add(critical(migrationv1alpha1.ConcernCodeGuestUnsupported, "the guest is neither Linux nor Windows"))
	}
	if f.Snapshots > 0 {
		add(warning(migrationv1alpha1.ConcernCodeSnapshotsPresent,
			fmt.Sprintf("the machine has %d snapshots; the copy reads the current state only", f.Snapshots)))
	}
	if warm && !f.ChangeTracking {
		add(information(migrationv1alpha1.ConcernCodeChangeTrackingOff,
			"changed block tracking is off; the migration turns it on"))
	}
	if !f.ToolsRunning {
		add(warning(migrationv1alpha1.ConcernCodeToolsNotRunning,
			"the guest tools are not running; addresses and a clean shutdown cannot be read"))
	}
	if cloudServer {
		add(information(migrationv1alpha1.ConcernCodeHardwareAddressChanges,
			"the landed server's cards get new hardware addresses"))
	}
	if f.GuestFamily == string(migrationv1alpha1.GuestFamilyWindows) && f.HasVTPM {
		add(warning(migrationv1alpha1.ConcernCodeEncryptedDiskSuspected,
			"a Windows guest with a virtual TPM may have encrypted disks"))
	}
	if f.SharedBus || f.InAntiAffinity {
		add(information(migrationv1alpha1.ConcernCodeClusterMemberSuspected,
			"a shared bus or an anti-affinity rule suggests a cluster member"))
	}
	if in.Database.MatchString(f.Name) || in.Database.MatchString(f.Annotation) {
		add(information(migrationv1alpha1.ConcernCodeDatabaseSuspected,
			"the guest name or annotation suggests a database server"))
	}
	return cs
}

// disks returns the concerns of a machine's disks.
func disks(f source.Facts, warm bool, in Inputs) []migrationv1alpha1.Concern {
	var cs []migrationv1alpha1.Concern
	mapped := storageSources(in.Storage)
	for _, d := range f.Disks {
		if d.RawDevice == "physical" {
			cs = append(cs, critical(migrationv1alpha1.ConcernCodePhysicalRawDevice,
				fmt.Sprintf("disk %d is a physical raw device mapping", d.Key)))
		}
		if d.Sharing == "sharingMultiWriter" {
			cs = append(cs, critical(migrationv1alpha1.ConcernCodeSharedDisk,
				fmt.Sprintf("disk %d is shared by several writers", d.Key)))
		}
		if warm && strings.HasPrefix(d.Mode, "independent") {
			cs = append(cs, critical(migrationv1alpha1.ConcernCodeIndependentDisk,
				fmt.Sprintf("disk %d is independent, which a snapshot does not cover", d.Key)))
		}
		if !mapped[d.DatastoreID] {
			cs = append(cs, critical(migrationv1alpha1.ConcernCodeUnmappedDatastore,
				fmt.Sprintf("disk %d is on datastore %q, which the storage map does not map", d.Key, d.DatastoreID)))
		}
	}
	if in.Landing.MaxDisksPerWorker > 0 && len(f.Disks) > in.Landing.MaxDisksPerWorker {
		cs = append(cs, critical(migrationv1alpha1.ConcernCodeTooManyDisks,
			fmt.Sprintf("%d disks are more than the %d a worker attaches", len(f.Disks), in.Landing.MaxDisksPerWorker)))
	}
	return cs
}

// cards returns the concerns of a machine's network cards and addresses.
func cards(vm migrationv1alpha1.PlanVM, f source.Facts, cloudServer bool, in Inputs) []migrationv1alpha1.Concern {
	var cs []migrationv1alpha1.Concern
	mapped, cidrs := networkSources(in.Network)
	primary := PrimaryCard(f.NICs)
	known := vm.IP != ""
	connected := 0
	for i, n := range f.NICs {
		if n.Connected {
			connected++
		}
		if !mapped[n.NetworkID] {
			cs = append(cs, critical(migrationv1alpha1.ConcernCodeUnmappedNetwork,
				fmt.Sprintf("card %s is on network %q, which the network map does not map", n.MAC, n.NetworkID)))
		}
		if n.Addresses > 1 {
			cs = append(cs, warning(migrationv1alpha1.ConcernCodeMultipleAddresses,
				fmt.Sprintf("card %s has %d addresses; only the first is kept", n.MAC, n.Addresses)))
		}
		address := n.IP
		if i == primary && vm.IP != "" {
			address = vm.IP
		}
		if n.IP != "" {
			known = true
		}
		if c, ok := outside(n, address, cidrs[n.NetworkID]); ok {
			cs = append(cs, c)
		}
	}
	if !known {
		cs = append(cs, critical(migrationv1alpha1.ConcernCodeAddressUnknown,
			"no card reports an IPv4 address and the plan sets no ip"))
	}
	if cloudServer && connected > 1 {
		cs = append(cs, critical(migrationv1alpha1.ConcernCodeMultipleNics,
			fmt.Sprintf("%d connected cards; a cloud server lands with one", connected)))
	}
	return cs
}

// outside returns AddressOutsideSubnet when address lies outside cidr. An
// empty address or cidr is not checked.
func outside(n source.NIC, address, cidr string) (migrationv1alpha1.Concern, bool) {
	if address == "" || cidr == "" {
		return migrationv1alpha1.Concern{}, false
	}
	prefix, perr := netip.ParsePrefix(cidr)
	addr, aerr := netip.ParseAddr(address)
	if perr == nil && aerr == nil && prefix.Contains(addr) {
		return migrationv1alpha1.Concern{}, false
	}
	return critical(migrationv1alpha1.ConcernCodeAddressOutsideSubnet,
		fmt.Sprintf("card %s address %q is outside the target subnet %s", n.MAC, address, cidr)), true
}

// PrimaryCard is the index of the card that gets the plan's ip: the first
// connected card, else the first card; -1 when the machine has no card.
func PrimaryCard(nics []source.NIC) int {
	if i := slices.IndexFunc(nics, func(n source.NIC) bool { return n.Connected }); i >= 0 {
		return i
	}
	if len(nics) > 0 {
		return 0
	}
	return -1
}

func storageSources(sm *migrationv1alpha1.StorageMap) map[string]bool {
	mapped := map[string]bool{}
	for _, e := range sm.Spec.Map {
		mapped[e.Source.ID] = true
	}
	return mapped
}

func networkSources(nm *migrationv1alpha1.NetworkMap) (mapped map[string]bool, cidrs map[string]string) {
	mapped, cidrs = map[string]bool{}, map[string]string{}
	for _, e := range nm.Spec.Map {
		mapped[e.Source.ID] = true
	}
	for _, r := range nm.Status.Resolved {
		cidrs[r.SourceID] = r.CIDR
	}
	return mapped, cidrs
}

func critical(code migrationv1alpha1.ConcernCode, msg string) migrationv1alpha1.Concern {
	return migrationv1alpha1.Concern{Category: migrationv1alpha1.ConcernCritical, Code: code, Message: msg}
}

func warning(code migrationv1alpha1.ConcernCode, msg string) migrationv1alpha1.Concern {
	return migrationv1alpha1.Concern{Category: migrationv1alpha1.ConcernWarning, Code: code, Message: msg}
}

func information(code migrationv1alpha1.ConcernCode, msg string) migrationv1alpha1.Concern {
	return migrationv1alpha1.Concern{Category: migrationv1alpha1.ConcernInformation, Code: code, Message: msg}
}
