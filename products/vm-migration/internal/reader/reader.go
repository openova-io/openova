// Package reader is how vmcopy reads a source disk. A Reader exposes one disk
// of a virtual machine as a read-only NBD export; a Tracker names the areas of
// that disk to copy: the allocated areas on a first copy, the areas changed
// since an earlier change identifier on a later one.
package reader

import (
	"context"
	"errors"
)

// Area is a byte range of a disk.
type Area struct {
	Offset int64 `json:"offset"`
	Length int64 `json:"length"`
}

// Disk is one virtual disk of the source machine.
type Disk struct {
	// Key is the device key of the disk in the machine's configuration.
	Key int32
	// File is the backing file of the disk as the source names it.
	File          string
	CapacityBytes int64
	DatastoreID   string
	Mode          string
	Sharing       string
	// RawDevice is the compatibility of a raw device mapping, "physical" or
	// "virtual"; it is empty for a disk that is not a mapping.
	RawDevice string
}

// OpenRequest names the disk a Reader exposes.
type OpenRequest struct {
	VMID       string
	SnapshotID string
	Disk       Disk
	// Connections is how many reads the copy keeps in flight at once.
	Connections int
}

// Export is an open, read-only NBD export of one disk.
type Export interface {
	// URI is the NBD address of the export, nbd+unix:// or nbd://.
	URI() string
	// Size is the size of the disk in bytes.
	Size() int64
	// Close stops the export and removes what Open created.
	Close() error
}

// Reader opens disks as NBD exports.
type Reader interface {
	Open(ctx context.Context, req OpenRequest) (Export, error)
}

// Tracker returns the areas of a disk to copy and the change identifier that
// marks the state they describe. An empty since asks for every allocated area;
// otherwise the areas changed after since. A since the source does not accept
// any longer returns ErrChangeIDInvalid, and the caller copies the whole disk.
type Tracker interface {
	Areas(ctx context.Context, vmID, snapshotID string, disk Disk, since string) (areas []Area, now string, err error)
}

// ErrChangeIDInvalid is the error of a Tracker that cannot answer from the
// change identifier it was given.
var ErrChangeIDInvalid = errors.New("reader: change identifier rejected by the source")
