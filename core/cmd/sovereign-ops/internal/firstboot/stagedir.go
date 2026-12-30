package firstboot

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"slices"
	"sort"
	"strings"

	"golang.org/x/sys/unix"
)

// stageDir is a staging folder opened once, and the ONLY way a staged file
// is reached: the values, the seed, the credentials, the join file and the
// seal files. The folder is opened component by component from the root
// without following a link, each component must be a directory, and owner
// and mode are checked on the open handles, never on a name. Every entry is
// then opened relative to the folder's handle without following a link and
// checked on the entry's own open handle: a regular file with one link,
// owned by root, that neither group nor others can write. No staged path is
// walked twice, so a folder or a parent swapped for a link after the check
// is never followed; still() tells when a name no longer holds the folder
// that was checked. TestNoStagedFileOpenedByPath holds that no other file
// of the package reaches a staged file by its path.
type stageDir struct {
	b     *boot
	name  string   // the folder on the node, as the messages name it
	comps []string // its path components below the root
	fds   []int    // fds[0] the root, fds[i] the folder of comps[:i]
}

const (
	dirFlags  = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
	fileFlags = unix.O_NOFOLLOW | unix.O_NONBLOCK | unix.O_CLOEXEC
)

// openStage opens the staging folder dir under the boot's root. A missing
// component is an error wrapping fs.ErrNotExist; a component that is a link
// or no directory, and a folder or parent not root's alone, is refused by
// name.
func (b *boot) openStage(dir string) (*stageDir, error) {
	root := b.root
	if root == "" {
		root = "/"
	}
	rfd, err := unix.Open(root, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, &fs.PathError{Op: "open", Path: root, Err: err}
	}
	d := &stageDir{b: b, name: dir, comps: strings.Split(strings.Trim(dir, "/"), "/"), fds: []int{rfd}}
	for i, c := range d.comps {
		fd, err := unix.Openat(d.fds[i], c, dirFlags, 0)
		if err == nil {
			d.fds = append(d.fds, fd)
			continue
		}
		var refused error
		if errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) {
			why := "is not a directory"
			var st unix.Stat_t
			if unix.Fstatat(d.fds[i], c, &st, unix.AT_SYMLINK_NOFOLLOW) == nil && st.Mode&unix.S_IFMT == unix.S_IFLNK {
				why = "is a symbolic link"
			}
			refused = d.refused(i+1, why)
		} else {
			refused = &fs.PathError{Op: "open", Path: d.at(i + 1), Err: err}
		}
		d.close()
		return nil, refused
	}
	// The folder first, then each parent, all on the open handles.
	for i := len(d.fds) - 1; i >= 1; i-- {
		var st unix.Stat_t
		if err := unix.Fstat(d.fds[i], &st); err != nil {
			d.close()
			return nil, &fs.PathError{Op: "stat", Path: d.at(i), Err: err}
		}
		if why := b.dirWhy(&st); why != "" {
			refused := d.refused(i, why)
			d.close()
			return nil, refused
		}
	}
	return d, nil
}

// fd is the open folder's handle.
func (d *stageDir) fd() int { return d.fds[len(d.fds)-1] }

// at names the folder of the first i components.
func (d *stageDir) at(i int) string { return "/" + strings.Join(d.comps[:i], "/") }

// refused names why the folder of the first i components is not taken.
func (d *stageDir) refused(i int, why string) error {
	if i == len(d.comps) {
		return fmt.Errorf("staging folder %s %s", d.name, why)
	}
	return fmt.Errorf("staging folder %s: %s %s", d.name, d.at(i), why)
}

func (d *stageDir) pathErr(op, name string, err error) error {
	return &fs.PathError{Op: op, Path: d.name + "/" + name, Err: err}
}

// close closes every handle of the folder.
func (d *stageDir) close() {
	for _, fd := range d.fds {
		_ = unix.Close(fd)
	}
	d.fds = nil
}

// dirWhy names why a folder is not taken, or is empty for a directory owned
// by root that others cannot write.
func (b *boot) dirWhy(st *unix.Stat_t) string {
	switch {
	case st.Mode&unix.S_IFMT != unix.S_IFDIR:
		return "is not a directory"
	case st.Uid != b.stageOwner:
		return "is not owned by root"
	case st.Mode&0o002 != 0:
		return "is writable by others"
	}
	return ""
}

// fileWhy names why an entry is not taken, or is empty for a regular file
// with one link, owned by root, that neither group nor others can write.
func (b *boot) fileWhy(st *unix.Stat_t) string {
	switch {
	case st.Mode&unix.S_IFMT == unix.S_IFLNK:
		return "a symbolic link"
	case st.Mode&unix.S_IFMT == unix.S_IFDIR:
		return "a directory"
	case st.Mode&unix.S_IFMT != unix.S_IFREG:
		return "not a regular file"
	case st.Nlink != 1:
		return "more than one link"
	case st.Uid != b.stageOwner:
		return "not owned by root"
	case st.Mode&0o022 != 0:
		return "writable by group or others"
	}
	return ""
}

// has tells whether the folder holds an entry of that name, not followed.
func (d *stageDir) has(name string) bool {
	var st unix.Stat_t
	return unix.Fstatat(d.fd(), name, &st, unix.AT_SYMLINK_NOFOLLOW) == nil
}

// stat describes an entry without following it; a regular file from the
// handle opened on it, so the link count, owner and mode are the opened
// file's.
func (d *stageDir) stat(name string) (*unix.Stat_t, error) {
	var st unix.Stat_t
	if err := unix.Fstatat(d.fd(), name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return nil, d.pathErr("lstat", name, err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		return &st, nil
	}
	fd, err := unix.Openat(d.fd(), name, unix.O_RDONLY|fileFlags, 0)
	if err != nil {
		return nil, d.pathErr("open", name, err)
	}
	err = unix.Fstat(fd, &st)
	if cerr := unix.Close(fd); err == nil {
		err = cerr
	}
	if err != nil {
		return nil, d.pathErr("stat", name, err)
	}
	return &st, nil
}

// names lists the folder's entries, sorted, through a handle opened on the
// folder's own handle.
func (d *stageDir) names() ([]string, error) {
	fd, err := unix.Openat(d.fd(), ".", dirFlags, 0)
	if err != nil {
		return nil, d.pathErr("open", ".", err)
	}
	f := os.NewFile(uintptr(fd), d.name)
	names, err := f.Readdirnames(-1)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	sort.Strings(names)
	return names, err
}

// refuse looks at each named entry and refuses, naming every one, what
// fileWhy names; with listed set, an entry it lacks is refused as not
// listed. A missing entry is skipped.
func (d *stageDir) refuse(names []string, listed map[string]bool) error {
	var refused []string
	for _, n := range names {
		if listed != nil && !listed[n] {
			refused = append(refused, n+" (not listed)")
			continue
		}
		st, err := d.stat(n)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if why := d.b.fileWhy(st); why != "" {
			refused = append(refused, n+" ("+why+")")
		}
	}
	if len(refused) > 0 {
		return fmt.Errorf("staging folder %s: refused files: %s", d.name, strings.Join(refused, ", "))
	}
	return nil
}

// read reads an entry through a handle opened relative to the folder
// without following a link, refusing on that handle what fileWhy names.
func (d *stageDir) read(name string) ([]byte, error) {
	fd, err := unix.Openat(d.fd(), name, unix.O_RDONLY|fileFlags, 0)
	if err != nil {
		return nil, d.pathErr("open", name, err)
	}
	f := os.NewFile(uintptr(fd), d.name+"/"+name)
	var data []byte
	var st unix.Stat_t
	if err = unix.Fstat(fd, &st); err == nil {
		if why := d.b.fileWhy(&st); why != "" {
			err = fmt.Errorf("%s/%s: %s", d.name, name, why)
		}
	}
	if err == nil {
		data, err = io.ReadAll(f)
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return data, err
}

// shred overwrites an entry through a handle opened relative to the folder
// without following a link, and removes the name only while it still holds
// that same file. A missing entry is no error.
func (d *stageDir) shred(name string) error {
	fd, err := unix.Openat(d.fd(), name, unix.O_WRONLY|fileFlags, 0)
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("shred %s/%s: %w", d.name, name, err)
	}
	f := os.NewFile(uintptr(fd), d.name+"/"+name)
	var st unix.Stat_t
	err = unix.Fstat(fd, &st)
	switch {
	case err != nil:
	case st.Mode&unix.S_IFMT != unix.S_IFREG:
		err = errors.New("not a regular file")
	case st.Nlink != 1:
		err = errors.New("more than one link")
	}
	if err == nil {
		_, err = io.CopyN(f, rand.Reader, st.Size)
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		var now unix.Stat_t
		if err = unix.Fstatat(d.fd(), name, &now, unix.AT_SYMLINK_NOFOLLOW); err == nil && (now.Dev != st.Dev || now.Ino != st.Ino) {
			err = errors.New("the name no longer holds the shredded file")
		}
	}
	if err != nil {
		return fmt.Errorf("shred %s/%s: %w", d.name, name, err)
	}
	return d.remove(name)
}

// remove removes an entry relative to the folder; a missing one is no error.
func (d *stageDir) remove(name string) error {
	if err := unix.Unlinkat(d.fd(), name, 0); err != nil && !errors.Is(err, unix.ENOENT) {
		return d.pathErr("remove", name, err)
	}
	return nil
}

// removeSelf removes the emptied folder relative to its parent's handle.
func (d *stageDir) removeSelf() error {
	n := len(d.comps)
	if err := unix.Unlinkat(d.fds[n-1], d.comps[n-1], unix.AT_REMOVEDIR); err != nil && !errors.Is(err, unix.ENOENT) {
		return &fs.PathError{Op: "remove", Path: d.name, Err: err}
	}
	return nil
}

// still refuses when a name of the folder's path no longer holds the folder
// that was opened and checked: a component swapped for a link or another
// folder after the check.
func (d *stageDir) still() error {
	for i := 1; i < len(d.fds); i++ {
		var now, held unix.Stat_t
		err := unix.Fstatat(d.fds[i-1], d.comps[i-1], &now, unix.AT_SYMLINK_NOFOLLOW)
		if err == nil {
			err = unix.Fstat(d.fds[i], &held)
		}
		if err != nil || now.Dev != held.Dev || now.Ino != held.Ino {
			return fmt.Errorf("staging folder %s: %s was replaced after it was checked", d.name, d.at(i))
		}
	}
	return nil
}

// onMemory refuses a folder that is not on a memory file system (tmpfs),
// told from its open handle.
func (b *boot) onMemory(d *stageDir) error {
	var ok bool
	var err error
	if b.memoryFS != nil {
		ok, err = b.memoryFS(d.fd())
	} else {
		var s unix.Statfs_t
		if err = unix.Fstatfs(d.fd(), &s); err == nil {
			ok = s.Type == unix.TMPFS_MAGIC
		}
	}
	if err != nil {
		return fmt.Errorf("staging folder %s: %w", d.name, err)
	}
	if !ok {
		return fmt.Errorf("staging folder %s is not on a memory file system (tmpfs)", d.name)
	}
	return nil
}

// stagedPlace splits the path of a file user data hands the program into its
// staging folder and its name there: a file of stagedFiles, or a file of the
// seal folder. ok is false for any other path.
func stagedPlace(p string) (dir, name string, ok bool) {
	if name, ok = strings.CutPrefix(p, stagingDir+"/"); ok {
		return stagingDir, name, slices.ContainsFunc(stagedFiles, func(f stagedFile) bool { return f.name == name })
	}
	if name, ok = strings.CutPrefix(p, sealStaged+"/"); ok {
		return sealStaged, name, name != "" && name != "." && name != ".." && !strings.Contains(name, "/")
	}
	return "", "", false
}

// makeStage creates the staging folder dir where it is missing and opens it
// with the checks of openStage. The seal folder is taken only on a memory
// file system, before a key is written to it.
func (b *boot) makeStage(dir string) (*stageDir, error) {
	if err := os.MkdirAll(b.path(dir), 0o700); err != nil {
		return nil, err
	}
	d, err := b.openStage(dir)
	if err == nil && dir == sealStaged {
		if err = b.onMemory(d); err != nil {
			d.close()
			return nil, err
		}
	}
	return d, err
}

// write makes a new entry with exactly mode through the folder's handle; an
// entry of that name is replaced, never written through.
func (d *stageDir) write(name string, data []byte, mode os.FileMode) error {
	if err := d.remove(name); err != nil {
		return err
	}
	fd, err := unix.Openat(d.fd(), name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|fileFlags, 0o600)
	if err != nil {
		return d.pathErr("create", name, err)
	}
	f := os.NewFile(uintptr(fd), d.name+"/"+name)
	_, err = f.Write(data)
	if err == nil {
		err = f.Chmod(mode)
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}
