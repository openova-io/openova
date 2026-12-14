package vsphere

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/vmware/govmomi/fault"
	"github.com/vmware/govmomi/object"
	vtask "github.com/vmware/govmomi/task"
	"github.com/vmware/govmomi/vim25/methods"
	"github.com/vmware/govmomi/vim25/mo"
	"github.com/vmware/govmomi/vim25/soap"
	"github.com/vmware/govmomi/vim25/types"

	"github.com/openova-io/openova/products/vm-migration/internal/source"
)

const (
	// changeTrackingSnapshot starts change tracking on a running machine; its
	// default prefix lets the clean-up find a cycle cut short.
	changeTrackingSnapshot = "openova-mig-ctk"
	// reconfigAttempts bounds the reads and sends of a reconfiguration that
	// another writer's change refuses.
	reconfigAttempts = 3
)

// cleanupTimeout bounds a submitted snapshot task and a removal, which run on
// after the caller's context ended. A test shortens it.
var cleanupTimeout = 10 * time.Minute

// SnapshotError ends a snapshot step after its task was submitted. Removed
// says no snapshot of the step is left: none was made, or it was removed.
type SnapshotError struct {
	Removed bool
	Err     error
}

func (e *SnapshotError) Error() string { return e.Err.Error() }

func (e *SnapshotError) Unwrap() error { return e.Err }

func (c *Client) vm(id string) *object.VirtualMachine {
	return object.NewVirtualMachine(c.vc, vmRef(id))
}

// read loads properties of a machine.
func (c *Client) read(ctx context.Context, id string, props []string) (*mo.VirtualMachine, error) {
	if err := c.session(ctx); err != nil {
		return nil, err
	}
	var m mo.VirtualMachine
	vm := c.vm(id)
	if err := vm.Properties(ctx, vm.Reference(), props, &m); err != nil {
		return nil, fmt.Errorf("vsphere: read machine %s: %w", id, err)
	}
	return &m, nil
}

func wait(ctx context.Context, task *object.Task, err error, what string) error {
	if err != nil {
		return fmt.Errorf("vsphere: %s: %w", what, err)
	}
	if err := task.Wait(ctx); err != nil {
		return fmt.Errorf("vsphere: %s: %w", what, err)
	}
	return nil
}

// PowerOff shuts the guest down when its tools run and waits up to grace for
// the machine to stop; then, or when the tools do not run, it powers the
// machine off. A machine that is off already is left as it is.
func (c *Client) PowerOff(ctx context.Context, id string, grace time.Duration) error {
	m, err := c.read(ctx, id, []string{"runtime.powerState", "guest.toolsRunningStatus"})
	if err != nil {
		return err
	}
	if m.Runtime.PowerState == types.VirtualMachinePowerStatePoweredOff {
		return nil
	}
	vm := c.vm(id)
	tools := m.Guest != nil && m.Guest.ToolsRunningStatus == string(types.VirtualMachineToolsRunningStatusGuestToolsRunning)
	if tools && grace > 0 {
		if err := vm.ShutdownGuest(ctx); err == nil {
			wctx, cancel := context.WithTimeout(ctx, grace)
			err = vm.WaitForPowerState(wctx, types.VirtualMachinePowerStatePoweredOff)
			cancel()
			if err == nil {
				return nil
			}
			if ctx.Err() != nil {
				return fmt.Errorf("vsphere: power off %s: %w", id, ctx.Err())
			}
		}
	}
	task, err := vm.PowerOff(ctx)
	if err = wait(ctx, task, err, "power off "+id); err != nil {
		// The guest may have finished its shutdown in the meantime.
		if m, rerr := c.read(ctx, id, []string{"runtime.powerState"}); rerr == nil && m.Runtime.PowerState == types.VirtualMachinePowerStatePoweredOff {
			return nil
		}
		return err
	}
	return nil
}

// PowerOn powers the machine on; a machine that runs already is left as it is.
func (c *Client) PowerOn(ctx context.Context, id string) error {
	m, err := c.read(ctx, id, []string{"runtime.powerState"})
	if err != nil {
		return err
	}
	if m.Runtime.PowerState == types.VirtualMachinePowerStatePoweredOn {
		return nil
	}
	task, err := c.vm(id).PowerOn(ctx)
	return wait(ctx, task, err, "power on "+id)
}

// cardFlags are the two flags of a network card a fence changes.
type cardFlags struct {
	connected bool
	atPowerOn bool
}

func ethernet(d types.BaseVirtualDevice) (*types.VirtualEthernetCard, bool) {
	c, ok := d.(types.BaseVirtualEthernetCard)
	if !ok {
		return nil, false
	}
	return c.GetVirtualEthernetCard(), true
}

func flagsOf(card *types.VirtualEthernetCard) cardFlags {
	if card.Connectable == nil {
		return cardFlags{}
	}
	return cardFlags{connected: card.Connectable.Connected, atPowerOn: card.Connectable.StartConnected}
}

// edit sets the flags of a card and returns the edit (never a removal) of it.
func edit(d types.BaseVirtualDevice, card *types.VirtualEthernetCard, f cardFlags) types.VirtualDeviceConfigSpec {
	if card.Connectable == nil {
		card.Connectable = &types.VirtualDeviceConnectInfo{}
	}
	card.Connectable.Connected = f.connected
	card.Connectable.StartConnected = f.atPowerOn
	return types.VirtualDeviceConfigSpec{Operation: types.VirtualDeviceConfigSpecOperationEdit, Device: d}
}

// Fence records each network card's flags as found in an annotation line of
// its own and disconnects every card, in one reconfiguration. A second fence
// by the same owner checks the cards again and records new ones.
func (c *Client) Fence(ctx context.Context, id, owner string) error {
	props := []string{"config.annotation", "config.hardware.device"}
	return c.change(ctx, id, "fence "+id, props, func(m *mo.VirtualMachine) (*reconfigSpec, error) {
		rec := map[int64]cardFlags{}
		if cur, ok := fenceOwner(m.Config.Annotation); ok {
			if cur != owner {
				return nil, source.ErrNotFencedByOwner
			}
			var err error
			if rec, err = fenceCards(m.Config.Annotation); err != nil {
				return nil, err
			}
		}
		var edits []types.VirtualDeviceConfigSpec
		for _, d := range m.Config.Hardware.Device {
			card, ok := ethernet(d)
			if !ok {
				continue
			}
			found := flagsOf(card)
			if _, known := rec[int64(card.Key)]; !known {
				rec[int64(card.Key)] = found
			}
			if found != (cardFlags{}) {
				edits = append(edits, edit(d, card, cardFlags{}))
			}
		}
		next := withFence(m.Config.Annotation, owner, rec)
		if len(edits) == 0 && next == m.Config.Annotation {
			return nil, nil
		}
		return &reconfigSpec{Annotation: &next, DeviceChange: edits}, nil
	})
}

// Unfence restores the recorded flags of each card (connected at once only on
// a running machine) and removes the fence lines, keeping all other text. A
// card the record does not know is left as it is and returned in unknown.
// When the fence line is gone nothing is connected: the cards that are
// disconnected are returned in unknown with source.ErrFenceRecordMissing, and
// a machine whose cards are all connected is a clean no-op.
func (c *Client) Unfence(ctx context.Context, id, owner string) (unknown []int32, err error) {
	props := []string{"config.annotation", "config.hardware.device", "runtime.powerState"}
	err = c.change(ctx, id, "unfence "+id, props, func(m *mo.VirtualMachine) (*reconfigSpec, error) {
		unknown = nil
		on := m.Runtime.PowerState == types.VirtualMachinePowerStatePoweredOn
		cur, ok := fenceOwner(m.Config.Annotation)
		if !ok {
			for _, d := range m.Config.Hardware.Device {
				if card, ok := ethernet(d); ok {
					if f := flagsOf(card); !f.atPowerOn || (on && !f.connected) {
						unknown = append(unknown, card.Key)
					}
				}
			}
			if unknown != nil {
				return nil, source.ErrFenceRecordMissing
			}
			return nil, nil
		}
		if cur != owner {
			return nil, source.ErrNotFencedByOwner
		}
		rec, err := fenceCards(m.Config.Annotation)
		if err != nil {
			return nil, err
		}
		var edits []types.VirtualDeviceConfigSpec
		for _, d := range m.Config.Hardware.Device {
			card, ok := ethernet(d)
			if !ok {
				continue
			}
			was, known := rec[int64(card.Key)]
			if !known {
				unknown = append(unknown, card.Key)
				continue
			}
			want := cardFlags{connected: was.connected && on, atPowerOn: was.atPowerOn}
			if flagsOf(card) != want {
				edits = append(edits, edit(d, card, want))
			}
		}
		next := withoutFence(m.Config.Annotation)
		return &reconfigSpec{Annotation: &next, DeviceChange: edits}, nil
	})
	if err != nil && !errors.Is(err, source.ErrFenceRecordMissing) {
		return nil, err
	}
	return unknown, err
}

func fenceLine(owner string) string { return source.FenceAnnotation + "=" + owner }

// fenceOwner returns the owner the fence line of an annotation names.
func fenceOwner(annotation string) (string, bool) {
	for _, line := range strings.Split(annotation, "\n") {
		if v, ok := strings.CutPrefix(strings.TrimRight(line, "\r"), source.FenceAnnotation+"="); ok {
			return v, true
		}
	}
	return "", false
}

var bit = map[bool]string{false: "0", true: "1"}

// cardsLine writes the record of the cards: key:connected:atPowerOn of each
// card, 1 or 0, in the order of the keys, separated by commas.
func cardsLine(rec map[int64]cardFlags) string {
	keys := slices.Sorted(maps.Keys(rec))
	parts := make([]string, len(keys))
	for i, k := range keys {
		f := rec[k]
		parts[i] = strconv.FormatInt(k, 10) + ":" + bit[f.connected] + ":" + bit[f.atPowerOn]
	}
	return source.FenceCardsAnnotation + "=" + strings.Join(parts, ",")
}

// fenceCards reads the record of the cards; without the line it is empty.
func fenceCards(annotation string) (map[int64]cardFlags, error) {
	rec := map[int64]cardFlags{}
	for _, line := range strings.Split(annotation, "\n") {
		v, ok := strings.CutPrefix(strings.TrimRight(line, "\r"), source.FenceCardsAnnotation+"=")
		if !ok || v == "" {
			continue
		}
		for _, f := range strings.Split(v, ",") {
			p := strings.Split(f, ":")
			key, err := strconv.ParseInt(p[0], 10, 32)
			if err != nil || len(p) != 3 || (p[1] != "0" && p[1] != "1") || (p[2] != "0" && p[2] != "1") {
				return nil, fmt.Errorf("the card record %q is not key:connected:atPowerOn", f)
			}
			rec[key] = cardFlags{connected: p[1] == "1", atPowerOn: p[2] == "1"}
		}
		return rec, nil
	}
	return rec, nil
}

// withFence puts the fence line and the record of the cards in front of the
// annotation's other text, which follows as it is.
func withFence(annotation, owner string, rec map[int64]cardFlags) string {
	return fenceLine(owner) + "\n" + cardsLine(rec) + "\n" + withoutFence(annotation)
}

// withoutFence takes the fence lines out and keeps every other byte.
func withoutFence(annotation string) string {
	var b strings.Builder
	for _, seg := range strings.SplitAfter(annotation, "\n") {
		line := strings.TrimRight(seg, "\r\n")
		if strings.HasPrefix(line, source.FenceAnnotation+"=") || strings.HasPrefix(line, source.FenceCardsAnnotation+"=") {
			continue
		}
		b.WriteString(seg)
	}
	return b.String()
}

// reconfigSpec is the part of a machine configuration this package changes,
// in the schema's order. ChangeVersion makes the endpoint refuse a change on
// a configuration another writer changed since it was read. Unlike the SDK's
// type it always sends a set annotation, so it can clear one.
type reconfigSpec struct {
	ChangeVersion         string                          `xml:"changeVersion,omitempty"`
	Annotation            *string                         `xml:"annotation,omitempty"`
	DeviceChange          []types.VirtualDeviceConfigSpec `xml:"deviceChange,omitempty"`
	ChangeTrackingEnabled *bool                           `xml:"changeTrackingEnabled,omitempty"`
}

type reconfigRequest struct {
	This types.ManagedObjectReference `xml:"_this"`
	Spec reconfigSpec                 `xml:"spec"`
}

type reconfigBody struct {
	Req    *reconfigRequest               `xml:"urn:vim25 ReconfigVM_Task,omitempty"`
	Res    *types.ReconfigVM_TaskResponse `xml:"ReconfigVM_TaskResponse,omitempty"`
	Fault_ *soap.Fault                    `xml:"http://schemas.xmlsoap.org/soap/envelope/ Fault,omitempty"`
}

func (b *reconfigBody) Fault() *soap.Fault { return b.Fault_ }

func (c *Client) reconfigure(ctx context.Context, id string, spec *reconfigSpec) error {
	body := reconfigBody{Req: &reconfigRequest{This: vmRef(id), Spec: *spec}}
	if err := c.vc.RoundTrip(ctx, &body, &body); err != nil {
		return err
	}
	if body.Res == nil {
		return errors.New("the endpoint returned no task")
	}
	return object.NewTask(c.vc, body.Res.Returnval).Wait(ctx)
}

// change reads the machine and its configuration's version, builds the
// reconfiguration (none for a nil spec) and sends it with that version; a
// concurrent change is read and built again up to reconfigAttempts times.
func (c *Client) change(ctx context.Context, id, what string, props []string, build func(*mo.VirtualMachine) (*reconfigSpec, error)) error {
	props = append(props[:len(props):len(props)], "config.changeVersion")
	for range reconfigAttempts {
		m, err := c.read(ctx, id, props)
		if err != nil {
			return err
		}
		if m.Config == nil {
			return fmt.Errorf("vsphere: %s: the machine has no configuration", what)
		}
		spec, err := build(m)
		if err != nil {
			return fmt.Errorf("vsphere: %s: %w", what, err)
		}
		if spec == nil {
			return nil
		}
		spec.ChangeVersion = m.Config.ChangeVersion
		err = c.reconfigure(ctx, id, spec)
		if err == nil {
			return nil
		}
		if !fault.Is(err, &types.ConcurrentAccess{}) {
			return fmt.Errorf("vsphere: %s: %w", what, err)
		}
	}
	return fmt.Errorf("vsphere: %s: %w after %d attempts", what, source.ErrConcurrentChange, reconfigAttempts)
}

// CreateSnapshot takes a snapshot of the disks only, without memory or
// quiescing, and returns its id. A submitted task is awaited on a context the
// caller's end does not cancel; if the caller's context ended meanwhile, the
// snapshot is removed. Errors from the submission on are *SnapshotError; one
// that is not Removed names the snapshot and the machine and says that the
// snapshot may remain.
func (c *Client) CreateSnapshot(ctx context.Context, id, name string) (string, error) {
	if err := c.session(ctx); err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", fmt.Errorf("vsphere: snapshot %s: %w", id, err)
	}
	fail := func(removed bool, err error) error {
		if removed {
			return &SnapshotError{Removed: true, Err: fmt.Errorf("vsphere: snapshot %s: %w", id, err)}
		}
		return &SnapshotError{Err: fmt.Errorf("vsphere: snapshot %s: the snapshot %q of the VM %s may remain: %w", id, name, id, err)}
	}
	tctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	task, err := c.vm(id).CreateSnapshot(tctx, name, "", false, false)
	if err != nil {
		// A fault is the endpoint's refusal: there is no task and no
		// snapshot. Without one the request may have reached the endpoint.
		return "", fail(soap.IsSoapFault(err) || soap.IsVimFault(err), err)
	}
	info, err := task.WaitForResult(tctx)
	if err != nil {
		// A task that ended in error made no snapshot; a wait that ended
		// without the task's end, its own limit included, does not know.
		var failed vtask.Error
		return "", fail(errors.As(err, &failed), err)
	}
	ref, ok := info.Result.(types.ManagedObjectReference)
	if !ok {
		return "", fail(false, errors.New("the task returned no snapshot"))
	}
	if err := ctx.Err(); err != nil {
		rerr := c.removeAfter(ctx, id, ref.Value)
		return "", fail(rerr == nil, errors.Join(err, rerr))
	}
	return ref.Value, nil
}

// removeAfter removes a snapshot on a context the caller's end does not
// cancel, bounded by cleanupTimeout.
func (c *Client) removeAfter(ctx context.Context, id, snapshotID string) error {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	return c.RemoveSnapshot(rctx, id, snapshotID)
}

// RemoveSnapshot removes one snapshot and consolidates the disks; the
// snapshots under it stay.
func (c *Client) RemoveSnapshot(ctx context.Context, id, snapshotID string) error {
	if err := c.session(ctx); err != nil {
		return err
	}
	req := types.RemoveSnapshot_Task{
		This:        types.ManagedObjectReference{Type: "VirtualMachineSnapshot", Value: snapshotID},
		Consolidate: types.NewBool(true),
	}
	res, err := methods.RemoveSnapshot_Task(ctx, c.vc, &req)
	if err != nil {
		return fmt.Errorf("vsphere: remove snapshot %s of %s: %w", snapshotID, id, err)
	}
	if err := object.NewTask(c.vc, res.Returnval).Wait(ctx); err != nil {
		return fmt.Errorf("vsphere: remove snapshot %s of %s: %w", snapshotID, id, err)
	}
	return nil
}

// EnableChangeTracking turns change tracking on; a running machine tracks only
// after a snapshot cycle, whose submission cycled says. Every error after the
// submission is a *SnapshotError.
func (c *Client) EnableChangeTracking(ctx context.Context, id string) (cycled bool, err error) {
	turnOn, running := false, false
	props := []string{"config.changeTrackingEnabled", "runtime.powerState"}
	err = c.change(ctx, id, "enable change tracking on "+id, props, func(m *mo.VirtualMachine) (*reconfigSpec, error) {
		running = m.Runtime.PowerState == types.VirtualMachinePowerStatePoweredOn
		turnOn = m.Config.ChangeTrackingEnabled == nil || !*m.Config.ChangeTrackingEnabled
		if !turnOn {
			return nil, nil
		}
		return &reconfigSpec{ChangeTrackingEnabled: types.NewBool(true)}, nil
	})
	if err != nil || !turnOn || !running {
		return false, err
	}
	snap, err := c.CreateSnapshot(ctx, id, changeTrackingSnapshot)
	if err != nil {
		var se *SnapshotError
		return errors.As(err, &se), err
	}
	if err := c.removeAfter(ctx, id, snap); err != nil {
		return true, &SnapshotError{Err: err}
	}
	return true, nil
}

// RemoveStaleSnapshots removes the snapshots, children included, whose name
// stale accepts and that are older than olderThan.
func (c *Client) RemoveStaleSnapshots(ctx context.Context, id string, stale func(name string) bool, olderThan time.Duration) (int, error) {
	if stale == nil {
		return 0, errors.New("vsphere: remove stale snapshots: no test of the names")
	}
	m, err := c.read(ctx, id, []string{"snapshot"})
	if err != nil {
		return 0, err
	}
	if m.Snapshot == nil {
		return 0, nil
	}
	var old []types.ManagedObjectReference
	var walk func([]types.VirtualMachineSnapshotTree)
	walk = func(list []types.VirtualMachineSnapshotTree) {
		for _, s := range list {
			if stale(s.Name) && time.Since(s.CreateTime) > olderThan {
				old = append(old, s.Snapshot)
			}
			walk(s.ChildSnapshotList)
		}
	}
	walk(m.Snapshot.RootSnapshotList)
	removed := 0
	for _, s := range old {
		if err := c.RemoveSnapshot(ctx, id, s.Value); err != nil {
			return removed, err
		}
		removed++
	}
	return removed, nil
}
