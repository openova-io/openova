package vsphere

import (
	"context"
	"fmt"

	"github.com/vmware/govmomi/fault"
	"github.com/vmware/govmomi/property"
	"github.com/vmware/govmomi/vim25/methods"
	"github.com/vmware/govmomi/vim25/mo"
	"github.com/vmware/govmomi/vim25/types"

	"github.com/openova-io/openova/products/vm-migration/internal/reader"
)

// allAllocated is the change identifier that asks vSphere for every
// allocated area of a disk.
const allAllocated = "*"

// Areas returns the areas of a disk changed since the change identifier
// since, or every allocated area when since is empty, as the disk stands in
// the snapshot snapshotID (the running machine when it is empty). now is the
// change identifier of the disk in that snapshot. A since vSphere rejects
// returns reader.ErrChangeIDInvalid.
func (c *Client) Areas(ctx context.Context, vmID, snapshotID string, disk reader.Disk, since string) ([]reader.Area, string, error) {
	if err := c.session(ctx); err != nil {
		return nil, "", err
	}
	now, capacity, err := c.diskState(ctx, vmID, snapshotID, disk.Key)
	if err != nil {
		return nil, "", err
	}
	if capacity <= 0 {
		capacity = disk.CapacityBytes
	}
	if capacity <= 0 {
		// A disk of unknown size would read as a disk with no areas.
		return nil, "", fmt.Errorf("vsphere: disk %d of %s: neither the snapshot nor the description gives its capacity", disk.Key, vmID)
	}
	id := since
	if id == "" {
		id = allAllocated
	}
	req := types.QueryChangedDiskAreas{
		This:      vmRef(vmID),
		DeviceKey: disk.Key,
		ChangeId:  id,
	}
	if snapshotID != "" {
		req.Snapshot = &types.ManagedObjectReference{Type: "VirtualMachineSnapshot", Value: snapshotID}
	}
	var areas []reader.Area
	for offset := int64(0); offset < capacity; {
		req.StartOffset = offset
		res, err := methods.QueryChangedDiskAreas(ctx, c.vc, &req)
		if err != nil {
			if id != allAllocated && rejectsChangeID(err) {
				return nil, "", fmt.Errorf("vsphere: disk %d of %s: %w: %w", disk.Key, vmID, reader.ErrChangeIDInvalid, err)
			}
			return nil, "", fmt.Errorf("vsphere: changed areas of disk %d of %s at %d: %w", disk.Key, vmID, offset, err)
		}
		info := res.Returnval
		for _, e := range info.ChangedArea {
			areas = append(areas, reader.Area{Offset: e.Start, Length: e.Length})
		}
		next := info.StartOffset + info.Length
		if info.Length <= 0 || next <= offset {
			break
		}
		offset = next
	}
	return areas, now, nil
}

// rejectsChangeID reports whether a fault of QueryChangedDiskAreas means the
// change identifier is not valid any longer.
func rejectsChangeID(err error) bool {
	found := false
	if err == nil {
		return false
	}
	fault.In(err, func(f types.BaseMethodFault, _ string, _ []types.LocalizableMessage) bool {
		switch f.(type) {
		case types.BaseInvalidArgument, types.BaseFileFault:
			found = true
		}
		return found
	})
	return found
}

// diskState returns the change identifier and the capacity of a disk as the
// snapshot (or, with no snapshot, the machine) holds it.
func (c *Client) diskState(ctx context.Context, vmID, snapshotID string, key int32) (string, int64, error) {
	pc := property.DefaultCollector(c.vc)
	var devices []types.BaseVirtualDevice
	if snapshotID != "" {
		var s mo.VirtualMachineSnapshot
		ref := types.ManagedObjectReference{Type: "VirtualMachineSnapshot", Value: snapshotID}
		if err := pc.RetrieveOne(ctx, ref, []string{"config.hardware.device"}, &s); err != nil {
			return "", 0, fmt.Errorf("vsphere: read snapshot %s of %s: %w", snapshotID, vmID, err)
		}
		devices = s.Config.Hardware.Device
	} else {
		var m mo.VirtualMachine
		if err := pc.RetrieveOne(ctx, vmRef(vmID), []string{"config.hardware.device"}, &m); err != nil {
			return "", 0, fmt.Errorf("vsphere: read machine %s: %w", vmID, err)
		}
		if m.Config == nil {
			return "", 0, fmt.Errorf("vsphere: machine %s has no configuration", vmID)
		}
		devices = m.Config.Hardware.Device
	}
	for _, d := range devices {
		vd, ok := d.(*types.VirtualDisk)
		if !ok || vd.Key != key {
			continue
		}
		capacity := vd.CapacityInBytes
		if capacity <= 0 {
			capacity = vd.CapacityInKB * 1024
		}
		id := changeID(vd.Backing)
		if id == "" {
			return "", 0, fmt.Errorf("vsphere: disk %d of %s has no change identifier: change tracking is off", key, vmID)
		}
		return id, capacity, nil
	}
	return "", 0, fmt.Errorf("vsphere: %s has no disk %d", vmID, key)
}

// changeID returns the change identifier of a disk backing.
func changeID(b types.BaseVirtualDeviceBackingInfo) string {
	switch v := b.(type) {
	case *types.VirtualDiskFlatVer2BackingInfo:
		return v.ChangeId
	case *types.VirtualDiskRawDiskMappingVer1BackingInfo:
		return v.ChangeId
	case *types.VirtualDiskSparseVer2BackingInfo:
		return v.ChangeId
	case *types.VirtualDiskSeSparseBackingInfo:
		return v.ChangeId
	}
	return ""
}
