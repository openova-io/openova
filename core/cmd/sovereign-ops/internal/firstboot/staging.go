package firstboot

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// stagingDir is the one folder the new form's user data hands its files in:
// the values file and every file the steps read. Its name holds no product
// or company word, so no path of user data does. The program places each
// file at the path today's first boot uses, with today's mode, before the
// first step, and removes the staged copy (shredded where today's shell
// shreds). A node whose user data stages no values file runs as before.
//
// The program runs as root, so it takes only what root put there: the folder
// must be a real directory owned by root that others cannot write, and each
// entry a regular file with exactly one link (a second name may be a file
// elsewhere that the shred would destroy), owned by root, that neither group
// nor others can write. No entry is followed through a link; anything else
// is refused by name before anything is changed.
const stagingDir = "/var/lib/node-firstboot"

// stagedValues is the values file in the staging folder.
const stagedValues = stagingDir + "/values.json"

// placedMark records that every staged file is at its final path; a run
// that stopped after it only finishes removing the staged copies.
const placedMark = doneDir + "/staged"

// stagedFile is one file user data hands the program.
type stagedFile struct {
	name   string            // its name in the staging folder
	final  string            // the path today's first boot uses
	mode   os.FileMode       // the mode it has today
	secret bool              // shredded, as today's shell shreds it
	when   func(Values) bool // nil: always handed
}

// stagedFiles are the files of the new form's user data, with today's paths
// and modes (cloudinit-control-plane.tftpl writes them as root). The values
// file is placed last and removed last, so a run that stopped part way still
// finds its values.
var stagedFiles = []stagedFile{
	{name: "bootstrap-seed.env", final: catalystDir + "/bootstrap-seed.env", mode: 0o600, secret: true},
	{name: "cloud-credentials-secret.yaml", final: catalystDir + "/cloud-credentials-secret.yaml", mode: 0o600, secret: true},
	{name: "k3s-join.yaml", final: catalystDir + "/k3s-join.yaml", mode: 0o600, secret: true},
	{name: "sovereign-seal-profile.yaml", final: catalystDir + "/sovereign-seal-profile.yaml", mode: 0o644},
	{name: "oci_fetch", final: catalystDir + "/oci_fetch", mode: 0o700},
	{name: "crossplane-provider.yaml", final: catalystDir + "/crossplane-provider.yaml", mode: 0o644,
		when: func(v Values) bool { return v.Str("crossplane_provider_yaml") != "" }},
	{name: "values.json", final: defaultValues, mode: 0o600, secret: true},
}

// staged reports whether this boot's values come from the staging folder.
// The values file is looked at, not followed.
func (b *boot) staged() bool {
	_, err := os.Lstat(b.path(stagedValues))
	return err == nil
}

// dest is the path a staged file is placed at: the values file goes where
// the run reads its values.
func (b *boot) dest(f stagedFile) string {
	if f.final == defaultValues {
		return b.values
	}
	return b.path(f.final)
}

// handed returns the staged files the values call for.
func handed(v Values) []stagedFile {
	var out []stagedFile
	for _, f := range stagedFiles {
		if f.when == nil || f.when(v) {
			out = append(out, f)
		}
	}
	return out
}

// ownedByRoot reports whether the entry belongs to root (the boot's
// stageOwner, root on a node).
func (b *boot) ownedByRoot(info fs.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && st.Uid == b.stageOwner
}

// checkStagingDir refuses a staging folder that is not a real directory
// owned by root that others cannot write, and a values file that is not a
// regular file root alone can write; it runs before the values are read.
func (b *boot) checkStagingDir() error {
	info, err := os.Lstat(b.path(stagingDir))
	if err != nil {
		return err
	}
	why := ""
	switch m := info.Mode(); {
	case m&fs.ModeSymlink != 0:
		why = "is a symbolic link"
	case !m.IsDir():
		why = "is not a directory"
	case !b.ownedByRoot(info):
		why = "is not owned by root"
	case m.Perm()&0o002 != 0:
		why = "is writable by others"
	}
	if why != "" {
		return fmt.Errorf("staging folder %s %s", stagingDir, why)
	}
	return b.refuseEntries([]string{"values.json"})
}

// singleLinked tells whether a file has exactly one name: a second name (a
// hard link) may be a file elsewhere that a shred would destroy.
func singleLinked(info fs.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && st.Nlink == 1
}

// oneRegularFile refuses, from the description of an opened descriptor,
// what is not a regular file with exactly one link.
func oneRegularFile(info fs.FileInfo) error {
	if !info.Mode().IsRegular() {
		return errors.New("not a regular file")
	}
	if !singleLinked(info) {
		return errors.New("more than one link")
	}
	return nil
}

// refusal names why a staged entry is not taken, or is empty for a regular
// file with one link, owned by root, that neither group nor others can write.
func (b *boot) refusal(info fs.FileInfo) string {
	switch m := info.Mode(); {
	case m&fs.ModeSymlink != 0:
		return "a symbolic link"
	case m.IsDir():
		return "a directory"
	case !m.IsRegular():
		return "not a regular file"
	case !singleLinked(info):
		return "more than one link"
	case !b.ownedByRoot(info):
		return "not owned by root"
	case m.Perm()&0o022 != 0:
		return "writable by group or others"
	}
	return ""
}

// entryInfo describes a staged entry without following a link at its name.
// A regular file is described from the descriptor opened on it, so its link
// count, owner and mode are those of the very file opened.
func entryInfo(path string) (fs.FileInfo, error) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return info, err
	}
	f, err := os.OpenFile(filepath.Clean(path), os.O_RDONLY|noFollow, 0) // #nosec G304 -- an entry of the staging folder, never followed
	if err != nil {
		return nil, err
	}
	info, err = f.Stat()
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return info, err
}

// refuseEntries looks at each named entry of the staging folder without
// following it and refuses, naming every one, the entries refusal names.
func (b *boot) refuseEntries(names []string) error {
	var refused []string
	for _, n := range names {
		info, err := entryInfo(b.path(filepath.Join(stagingDir, n)))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if why := b.refusal(info); why != "" {
			refused = append(refused, n+" ("+why+")")
		}
	}
	if len(refused) > 0 {
		return fmt.Errorf("staging folder %s: refused files: %s", stagingDir, strings.Join(refused, ", "))
	}
	return nil
}

// checkStaged refuses an entry of the staging folder that is not a regular
// file root alone can write, and a staging folder that lacks a file the
// values call for, naming every one. Once placed, nothing can be missing.
func (b *boot) checkStaged() error {
	names := make([]string, 0, len(stagedFiles))
	for _, f := range stagedFiles {
		names = append(names, f.name)
	}
	if err := b.refuseEntries(names); err != nil {
		return err
	}
	if _, err := os.Stat(b.path(placedMark)); err == nil {
		return nil
	}
	var missing []string
	for _, f := range handed(b.v) {
		if _, err := os.Lstat(b.path(filepath.Join(stagingDir, f.name))); err != nil {
			missing = append(missing, f.name)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("staging folder %s: missing files: %s", stagingDir, strings.Join(missing, ", "))
	}
	return nil
}

// noFollow opens a staged entry without following a link at its name and
// without waiting on a pipe.
const noFollow = syscall.O_NOFOLLOW | syscall.O_NONBLOCK

// readStaged reads a staged entry through a descriptor opened without
// following a link, refusing what is not a regular file.
func readStaged(path string) ([]byte, error) {
	f, err := os.OpenFile(filepath.Clean(path), os.O_RDONLY|noFollow, 0) // #nosec G304 -- an entry of the staging folder, never followed
	if err != nil {
		return nil, err
	}
	var data []byte
	info, err := f.Stat()
	if err == nil {
		if rerr := oneRegularFile(info); rerr != nil {
			err = fmt.Errorf("%s: %w", path, rerr)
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

// shredStaged overwrites a staged regular file through the descriptor it
// opens without following a link, and removes the name only while it still
// names that same file: it never reaches a file through a link.
func shredStaged(path string) error {
	f, err := os.OpenFile(filepath.Clean(path), os.O_WRONLY|noFollow, 0) // #nosec G304 -- an entry of the staging folder, never followed
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("shred %s: %w", path, err)
	}
	info, err := f.Stat()
	if err == nil {
		err = oneRegularFile(info)
	}
	if err == nil {
		_, err = io.CopyN(f, rand.Reader, info.Size())
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		var now fs.FileInfo
		if now, err = os.Lstat(path); err == nil && !os.SameFile(info, now) {
			err = errors.New("the name no longer holds the shredded file")
		}
	}
	if err != nil {
		return fmt.Errorf("shred %s: %w", path, err)
	}
	return os.Remove(path)
}

// place copies every staged file to its final path with today's mode and
// owner (root), marks the placement, then removes the staged copies. It runs
// only after checkStaged took every entry.
func (b *boot) place() error {
	files := handed(b.v)
	if _, err := os.Stat(b.path(placedMark)); err != nil {
		for _, f := range files {
			data, err := readStaged(b.path(filepath.Join(stagingDir, f.name)))
			if err != nil {
				return err
			}
			p := b.dest(f)
			if err := writeFile(p, data, f.mode); err != nil {
				return err
			}
			if os.Geteuid() == 0 {
				if err := os.Chown(p, 0, 0); err != nil {
					return err
				}
			}
		}
		if err := touch(b.path(placedMark)); err != nil {
			return err
		}
	}
	for _, f := range stagedFiles {
		p := b.path(filepath.Join(stagingDir, f.name))
		var err error
		if f.secret {
			err = shredStaged(p)
		} else if err = os.Remove(p); errors.Is(err, fs.ErrNotExist) {
			err = nil
		}
		if err != nil {
			return err
		}
	}
	b.logf("placed %d staged files", len(files))
	return nil
}
