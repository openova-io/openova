package file

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/openova-io/openova/products/vm-migration/internal/reader"
)

// Inventory describes the disks a file reader serves and their change
// tracking, as a JSON document:
//
//	{"disks": [{
//	  "key": 2000,
//	  "file": "/images/disk0.img",
//	  "changeId": "c3",
//	  "allocated": [{"offset": 0, "length": 1048576}],
//	  "changes": {"c2": [{"offset": 4096, "length": 4096}]}
//	}]}
//
// file and changeId are required; changeId identifies the current state of
// the file. allocated lists the areas of a first copy; when it is absent, the
// whole file is copied. changes maps an earlier identifier to the areas written since it.
type Inventory struct {
	disks map[int32]inventoryDisk
}

type inventoryDisk struct {
	Key       int32                    `json:"key"`
	File      string                   `json:"file"`
	ChangeID  string                   `json:"changeId"`
	Allocated []reader.Area            `json:"allocated"`
	Changes   map[string][]reader.Area `json:"changes"`
}

var _ reader.Tracker = (*Inventory)(nil)

// LoadInventory reads the inventory at path.
func LoadInventory(path string) (*Inventory, error) {
	raw, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return nil, fmt.Errorf("inventory: %w", err)
	}
	var doc struct {
		Disks []inventoryDisk `json:"disks"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&doc); err != nil {
		return nil, fmt.Errorf("inventory %s: %w", path, err)
	}
	if len(doc.Disks) == 0 {
		return nil, fmt.Errorf("inventory %s lists no disk", path)
	}
	inv := &Inventory{disks: map[int32]inventoryDisk{}}
	for _, d := range doc.Disks {
		if d.File == "" || d.ChangeID == "" {
			return nil, fmt.Errorf("inventory %s: disk %d needs both a file and a changeId", path, d.Key)
		}
		if _, dup := inv.disks[d.Key]; dup {
			return nil, fmt.Errorf("inventory %s lists disk %d twice", path, d.Key)
		}
		inv.disks[d.Key] = d
	}
	return inv, nil
}

func (inv *Inventory) disk(key int32) (inventoryDisk, error) {
	d, ok := inv.disks[key]
	if !ok {
		return inventoryDisk{}, fmt.Errorf("inventory lists no disk %d", key)
	}
	return d, nil
}

// Disk returns the disk of key, with the size of its file as its capacity.
func (inv *Inventory) Disk(key int32) (reader.Disk, error) {
	d, err := inv.disk(key)
	if err != nil {
		return reader.Disk{}, err
	}
	st, err := os.Stat(d.File)
	if err != nil {
		return reader.Disk{}, fmt.Errorf("inventory: disk %d: %w", key, err)
	}
	return reader.Disk{Key: key, File: d.File, CapacityBytes: st.Size()}, nil
}

// Areas implements reader.Tracker from the inventory.
func (inv *Inventory) Areas(_ context.Context, _, _ string, disk reader.Disk, since string) ([]reader.Area, string, error) {
	d, err := inv.disk(disk.Key)
	if err != nil {
		return nil, "", err
	}
	if since != "" {
		areas, ok := d.Changes[since]
		if !ok {
			return nil, "", fmt.Errorf("disk %d has no changes since %q: %w", disk.Key, since, reader.ErrChangeIDInvalid)
		}
		return slices.Clone(areas), d.ChangeID, nil
	}
	if d.Allocated != nil {
		return slices.Clone(d.Allocated), d.ChangeID, nil
	}
	st, err := os.Stat(d.File)
	if err != nil {
		return nil, "", fmt.Errorf("inventory: disk %d: %w", disk.Key, err)
	}
	if st.Size() == 0 {
		return []reader.Area{}, d.ChangeID, nil
	}
	return []reader.Area{{Offset: 0, Length: st.Size()}}, d.ChangeID, nil
}
