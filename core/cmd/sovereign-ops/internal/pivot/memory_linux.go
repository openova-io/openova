//go:build linux

package pivot

import "syscall"

// tmpfsMagic is the file system type of tmpfs, which an emptyDir of medium
// Memory is.
const tmpfsMagic = 0x01021994

// inMemory tells whether dir is on tmpfs.
func inMemory(dir string) (bool, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return false, err
	}
	return st.Type == tmpfsMagic, nil
}
