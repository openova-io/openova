package firstboot

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"unsafe"

	"golang.org/x/sys/unix"
)

// heldDisk is a disk that is open for this program alone. While it is, the
// kernel refuses to mount it or a partition of it, or to build another device on
// it, and what is written goes to this disk, whatever its name means by then.
type heldDisk interface {
	// number is the device's own number, as the kernel shows it for a name.
	number() (string, error)
	// zero writes zeros and returns when they are on the disk.
	zero(at, length int64) error
	Close() error
}

type openDisk struct{ *os.File }

// holdDisk opens a disk with O_EXCL, which on a device means: nobody else uses
// it or a partition of it, in whatever name space, and nobody can begin to.
func holdDisk(device string) (heldDisk, error) {
	f, err := os.OpenFile(filepath.Clean(device), os.O_RDWR|os.O_EXCL, 0) // #nosec G304 -- a disk of the record
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err == nil && st.Mode()&(os.ModeDevice|os.ModeCharDevice) != os.ModeDevice {
		err = errors.New(device + " is not a disk")
	}
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return openDisk{f}, nil
}

func (o openDisk) number() (string, error) {
	var st unix.Stat_t
	if err := unix.Fstat(int(o.Fd()), &st); err != nil { // #nosec G115 -- a file descriptor is a small number
		return "", err
	}
	return fmt.Sprintf("%d:%d", unix.Major(st.Rdev), unix.Minor(st.Rdev)), nil
}

func (o openDisk) zero(at, length int64) error {
	part := [2]uint64{uint64(at), uint64(length)}                                                        // #nosec G115 -- a place on a disk is not negative
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, o.Fd(), unix.BLKZEROOUT, uintptr(unsafe.Pointer(&part))) // #nosec G103 -- the kernel reads the two numbers
	if errno != 0 {
		return fmt.Errorf("BLKZEROOUT: %w", errno)
	}
	return o.Sync()
}

// zeros tells whether the MiB at each of the places is zero.
func zeros(p string, places []int64) (bool, error) {
	f, err := os.Open(filepath.Clean(p)) // #nosec G304 -- a disk of the machine or a partition of it
	if err != nil {
		return false, err
	}
	defer func() { _ = f.Close() }()
	buf, none := make([]byte, mib), make([]byte, mib)
	for _, at := range places {
		if at < 0 {
			continue
		}
		if _, err := io.ReadFull(io.NewSectionReader(f, at, mib), buf); err != nil {
			return false, fmt.Errorf("the read at %d: %w", at, err)
		}
		if !bytes.Equal(buf, none) {
			return false, nil
		}
	}
	return true, nil
}

// neverMounted tells whether the ext4 file system on p is as mkfs left it: the
// first mount for writing sets the time of the last mount and counts itself.
func neverMounted(p string) (bool, error) {
	f, err := os.Open(filepath.Clean(p)) // #nosec G304 -- a partition of a disk of the record
	if err != nil {
		return false, err
	}
	defer func() { _ = f.Close() }()
	super := make([]byte, 1024)
	if _, err := f.ReadAt(super, 1024); err != nil {
		return false, err
	}
	if binary.LittleEndian.Uint16(super[0x38:]) != 0xEF53 {
		return false, errors.New("it has no superblock of ext4")
	}
	return binary.LittleEndian.Uint32(super[0x2C:]) == 0 && binary.LittleEndian.Uint16(super[0x34:]) == 0, nil
}
