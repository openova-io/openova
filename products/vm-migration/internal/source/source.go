// Package source describes the machines of a migration source and the
// controls the worker uses on them: describe, fence, unfence, power and the
// clean-up of snapshots it left behind. Package vsphere implements it for a
// vCenter or ESXi endpoint.
package source

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/products/vm-migration/internal/reader"
)

// FenceAnnotation is the key of the annotation line that names the owner of
// a fence: a line FenceAnnotation + "=" + owner.
const FenceAnnotation = "openova.io/migration-fenced"

// FenceCardsAnnotation is the key of the annotation line in which a fence
// records the flags of each network card as it found them: a line
// FenceCardsAnnotation + "=" + key:connected:atPowerOn of each card, 1 or 0,
// separated by commas.
const FenceCardsAnnotation = "openova.io/migration-fenced-cards"

// Disk is one virtual disk of a machine; it is the disk the readers and the
// change trackers take.
type Disk = reader.Disk

// NIC is one network card of a machine. The address fields come from the
// guest tools and are empty when the tools do not report them.
type NIC struct {
	MAC       string
	NetworkID string
	// VLAN is the VLAN of the network the card is on, 0 when the network
	// has none or its VLAN is unknown.
	VLAN int
	// IP is the first IPv4 address of the card, Prefix its prefix length.
	IP     string
	Prefix int
	// Gateway is the default gateway the guest routes through this card.
	Gateway string
	// IfName is the name of the card inside the guest, empty when the source
	// does not report it; vSphere does not, so it is always empty there.
	IfName string
	// Addresses is how many addresses the guest reports on the card.
	Addresses int
	Connected bool
}

// Facts is what the worker knows about one machine.
type Facts struct {
	ID              string
	Name            string
	HostID          string
	HardwareVersion int
	Firmware        string
	// GuestFamily is windows, linux or other.
	GuestFamily    string
	ToolsRunning   bool
	ChangeTracking bool
	// Snapshots is how many snapshots the machine has.
	Snapshots int
	HasVTPM   bool
	// SharedBus says a disk controller shares its bus with other machines.
	SharedBus bool
	// InAntiAffinity says the machine is named in an anti-affinity rule of
	// its cluster.
	InAntiAffinity bool
	Annotation     string
	PoweredOn      bool
	DNSServers     []string
	Disks          []Disk
	NICs           []NIC
}

// Control is what the worker does to the machines of a source.
type Control interface {
	// Ping logs in and returns the product name and the unique identifier of
	// the endpoint.
	Ping(ctx context.Context) (product, uuid string, err error)
	// Describe returns the facts of the machines; a machine that does not
	// exist is absent from the map.
	Describe(ctx context.Context, ids []string) (map[string]Facts, error)
	// NetworkVLAN returns the VLAN of a network; ok is false when the
	// network does not exist.
	NetworkVLAN(ctx context.Context, networkID string) (vlan int, ok bool, err error)
	DatastoreExists(ctx context.Context, datastoreID string) (bool, error)
	// PowerOff shuts the guest down when its tools run, waits up to grace,
	// then powers the machine off.
	PowerOff(ctx context.Context, id string, grace time.Duration) error
	PowerOn(ctx context.Context, id string) error
	// Fence records the connected and connect-at-power-on flags of each
	// network card as it finds them in the line FenceCardsAnnotation,
	// disconnects every card, clears connect at power on and writes the line
	// FenceAnnotation=owner. Fencing again by the same owner checks the cards
	// and disconnects one that is connected again; a fence of another owner
	// returns ErrNotFencedByOwner. A change by another writer in between
	// makes it read again, and after a bounded number of attempts it returns
	// ErrConcurrentChange.
	Fence(ctx context.Context, id, owner string) error
	// Unfence restores exactly the flags the fence recorded and removes the
	// two fence lines; the annotation's other text stays as it is. A card the
	// record does not know is left as it is and its key is returned in
	// unknown. It returns ErrNotFencedByOwner when the line names another
	// owner and ErrConcurrentChange as Fence does. When the fence line is
	// gone it connects nothing: a machine whose cards are all connected is a
	// clean no-op, and otherwise the disconnected cards are returned in
	// unknown with ErrFenceRecordMissing.
	Unfence(ctx context.Context, id, owner string) (unknown []int32, err error)
	// RemoveStaleSnapshots removes the snapshots, children included, whose
	// name stale accepts (the stale of CycleSnapshot) and that are older than
	// olderThan, and returns how many it removed.
	RemoveStaleSnapshots(ctx context.Context, id string, stale func(name string) bool, olderThan time.Duration) (int, error)
}

// CycleSnapshot is the one place the snapshot names of a migration are made
// and read, so that the two cannot drift. It returns the name of the snapshot
// of the cycle, prefix + migration + "-c" + the cycle in decimal, and stale,
// which accepts the name of any cycle of the same migration: it strips prefix,
// splits the rest at its last "-c", compares the part before with migration
// whole and requires one or more decimal digits after it and nothing more. A
// migration may hold any characters and is refused only when empty: its "-c"
// is the last one of the name, so no migration, not even one that ends in "-c"
// and digits, reads as another. Every run must use the same prefix: with a-
// and a-b-, migration b-m1 of the first and m1 of the second name alike.
func CycleSnapshot(prefix, migration string, cycle int) (name string, stale func(name string) bool) {
	return prefix + migration + "-c" + strconv.Itoa(cycle), func(name string) bool {
		rest, ok := strings.CutPrefix(name, prefix)
		id, digits := rest, ""
		if i := strings.LastIndex(rest, "-c"); i >= 0 {
			id, digits = rest[:i], rest[i+2:]
		}
		return ok && id == migration && digits != "" && strings.Trim(digits, "0123456789") == ""
	}
}

// ErrNotFencedByOwner is returned when the fence of a machine belongs to
// another owner.
var ErrNotFencedByOwner = errors.New("source: fenced by another owner")

// ErrFenceRecordMissing is returned by Unfence when the fence line is gone
// while cards of the machine are disconnected: nothing records whether the
// fence or someone else disconnected them, so none is connected.
var ErrFenceRecordMissing = errors.New("source: FenceRecordMissing: the fence line is gone while cards are disconnected")

// ErrConcurrentChange is returned when another writer kept changing the
// configuration of a machine while a reconfiguration was read and sent.
var ErrConcurrentChange = errors.New("source: the machine's configuration was changed by another writer")
