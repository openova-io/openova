package firstboot

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// The seal install of today's runcmd item, done by the program in the new
// form: today's paths, label, owner and fstab line are constants of the
// program, so user data names none of them. The seal files are staged on
// memory, as today's are under /run, in a folder of a generic name; the
// program reads them there only through the folder's handle (stagedir.go)
// and refuses the folder when it is not on a memory file system.
const (
	sealDir    = catalystDir + "/seal"
	sealStaged = "/run/node-firstboot/seal"
	sealLabel  = "catalyst-seal"
	sealUID    = 100
	sealGID    = 1000
	sealFstab  = "LABEL=" + sealLabel + " " + sealDir + " ext4 defaults,nodev,nosuid,noexec 0 2"
)

// sealFile is one entry of seal_files: a base name, its owner and its mode.
type sealFile struct {
	name     string
	uid, gid int
	mode     os.FileMode
}

var (
	ownerForm = regexp.MustCompile(`^([0-9]{1,10}):([0-9]{1,10})$`)
	permForm  = regexp.MustCompile(`^0?[0-7]{3}$`)
)

// sealFiles reads the field seal_files; present tells whether the values
// name it at all (an empty list too).
func sealFiles(v Values) (files []sealFile, present bool, err error) {
	raw, present := v["seal_files"]
	if !present {
		return nil, false, nil
	}
	list, ok := raw.([]any)
	if !ok {
		return nil, true, errors.New("values: seal_files: not a list")
	}
	seen := map[string]bool{}
	for i, e := range list {
		obj, ok := e.(map[string]any)
		name, nok := obj["name"].(string)
		owner, ook := obj["owner"].(string)
		perm, pok := obj["permissions"].(string)
		if !ok || !nok || !ook || !pok || len(obj) != 3 {
			return nil, true, fmt.Errorf("values: seal_files: entry %d: not an object of name, owner and permissions", i)
		}
		if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\x00") {
			return nil, true, fmt.Errorf("values: seal_files: entry %d: name %q is not a base name", i, name)
		}
		if seen[name] {
			return nil, true, fmt.Errorf("values: seal_files: entry %d: name %q given twice", i, name)
		}
		seen[name] = true
		m := ownerForm.FindStringSubmatch(owner)
		var uid, gid uint64
		if m != nil {
			uid, err = strconv.ParseUint(m[1], 10, 32)
			if err == nil {
				gid, err = strconv.ParseUint(m[2], 10, 32)
			}
		}
		if m == nil || err != nil {
			return nil, true, fmt.Errorf("values: seal_files: entry %d: owner %q is not <uid>:<gid>", i, owner)
		}
		mode, err := strconv.ParseUint(perm, 8, 32)
		if !permForm.MatchString(perm) || err != nil {
			return nil, true, fmt.Errorf("values: seal_files: entry %d: permissions %q are not three octal digits", i, perm)
		}
		//nolint:gosec // ParseUint with bit size 32 keeps both ids below 2^32, which an int holds
		files = append(files, sealFile{name: name, uid: int(uid), gid: int(gid), mode: os.FileMode(mode)})
	}
	return files, true, nil
}

// sealDevice reads seal_volume_device: empty for no seal volume.
func sealDevice(v Values) (string, error) {
	d := v.Str("seal_volume_device")
	if d == "" {
		return "", nil
	}
	if !strings.HasPrefix(d, "/dev/") || len(d) == len("/dev/") || filepath.Clean(d) != d {
		return "", fmt.Errorf("values: seal_volume_device: %q is not a path under /dev/", d)
	}
	return d, nil
}

// sealHandle opens the seal staging folder once per run: nil when there is
// none.
func (b *boot) sealHandle() (*stageDir, error) {
	if !b.sealOpened {
		d, err := b.openStage(sealStaged)
		if errors.Is(err, fs.ErrNotExist) {
			d, err = nil, nil
		}
		if err != nil {
			return nil, err
		}
		b.sealStage, b.sealOpened = d, true
	}
	return b.sealStage, nil
}

// closeSeal closes the seal staging folder's handle.
func (b *boot) closeSeal() {
	if b.sealStage != nil {
		b.sealStage.close()
	}
	b.sealStage, b.sealOpened = nil, false
}

// stagedForm tells whether this node boots from the new form: its staged
// files were placed.
func (b *boot) stagedForm() bool {
	_, err := os.Stat(b.path(placedMark))
	return err == nil
}

// checkSeal refuses, naming each, what the seal install would not take: the
// fields, a seal staging folder not on a memory file system, an entry of it
// that is not listed or not a regular file root alone can write, and a
// listed file neither staged nor installed. It changes nothing. In the new
// form (staged) a missing seal_files is an empty list.
func (b *boot) checkSeal(staged bool) error {
	files, present, err := sealFiles(b.v)
	if err != nil {
		return err
	}
	if !present && !staged {
		return nil
	}
	if _, err := sealDevice(b.v); err != nil {
		return err
	}
	d, err := b.sealHandle()
	if err != nil {
		return err
	}
	if d != nil {
		if err := b.onMemory(d); err != nil {
			return err
		}
		names, err := d.names()
		if err != nil {
			return err
		}
		listed := map[string]bool{}
		for _, f := range files {
			listed[f.name] = true
		}
		if err := d.refuse(names, listed); err != nil {
			return err
		}
	}
	var missing []string
	for _, f := range files {
		if d != nil && d.has(f.name) {
			continue
		}
		if _, err := os.Lstat(b.path(sealDir + "/" + f.name)); err == nil {
			continue
		}
		missing = append(missing, f.name)
	}
	if len(missing) > 0 {
		return fmt.Errorf("staging folder %s: missing files: %s", sealStaged, strings.Join(missing, ", "))
	}
	return nil
}

// isBlockDevice is today's `[ -b <device> ]`.
func (b *boot) isBlockDevice(dev string) bool {
	if b.blockDevice != nil {
		return b.blockDevice(dev)
	}
	info, err := os.Stat(b.path(dev))
	return err == nil && info.Mode()&fs.ModeDevice != 0 && info.Mode()&fs.ModeCharDevice == 0
}

// own gives path its owner: root alone can, so a run as another user skips
// it, as the placement of the staged files does.
func (b *boot) own(path string, uid, gid int) error {
	if b.chown != nil {
		return b.chown(path, uid, gid)
	}
	if os.Geteuid() != 0 {
		return nil
	}
	return os.Chown(path, uid, gid)
}

// sealFstabLine is today's `grep -q catalyst-seal /etc/fstab || echo ... >>/etc/fstab`.
func (b *boot) sealFstabLine() error {
	p := b.path("/etc/fstab")
	data, err := os.ReadFile(p) //nolint:gosec // the node's own fstab
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if strings.Contains(string(data), sealLabel) {
		return nil
	}
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644) //nolint:gosec // the node's own fstab, world-readable as today
	if err != nil {
		return err
	}
	_, err = f.WriteString(sealFstab + "\n")
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// installSealFile is today's `install -m <mode> -o <uid> -g <gid>` of one
// seal file at its final path.
func (b *boot) installSealFile(p string, data []byte, f sealFile) error {
	if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := writeFile(p, data, f.mode); err != nil {
		return err
	}
	return b.own(p, f.uid, f.gid)
}

// seal is today's seal install, step for step: the seal volume when one is
// named, the seal folder with its mode and owner, each listed file at its
// final path with its mode and owner, then the staged copies shredded and
// the staging folder removed. A failed command is logged and the step goes
// on, as the shell does; a device that is not a block device, a staged file
// refused, and a name of the staging folder's path that no longer holds the
// folder that was checked stop the boot. In the old form without seal_files
// it does nothing.
func (b *boot) seal(ctx context.Context) error {
	defer b.closeSeal()
	staged := b.stagedForm()
	files, present, err := sealFiles(b.v)
	if err != nil {
		return err
	}
	if !present && !staged {
		return nil
	}
	if err := b.checkSeal(staged); err != nil {
		return err
	}
	dev, _ := sealDevice(b.v)
	dir := b.path(sealDir)
	if dev != "" {
		if !b.isBlockDevice(dev) {
			return fmt.Errorf("%s is not a block device", dev)
		}
		if _, err := b.r.Run(ctx, Cmd{Name: "blkid", Args: []string{b.path(dev)}, Capture: true}); err != nil {
			if _, err := b.r.Run(ctx, Cmd{Name: "mkfs.ext4", Args: []string{"-q", "-L", sealLabel, b.path(dev)}}); err != nil {
				b.logf("seal: mkfs.ext4 %s: %v", dev, err)
			}
		}
		if err := b.sealFstabLine(); err != nil {
			b.logf("seal: fstab line: %v", err)
		}
		if err := os.MkdirAll(dir, 0o700); err != nil {
			b.logf("seal: mkdir %s: %v", sealDir, err)
		}
		if _, err := b.r.Run(ctx, Cmd{Name: "mount", Args: []string{dir}}); err != nil {
			b.logf("seal: mount %s: %v", sealDir, err)
		}
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		b.logf("seal: install -d %s: %v", sealDir, err)
	} else if err := os.Chmod(dir, 0o700); err != nil { //nolint:gosec // a folder: 0700 is today's `install -d -m 0700`
		b.logf("seal: install -d %s: %v", sealDir, err)
	}
	if err := b.own(dir, sealUID, sealGID); err != nil {
		b.logf("seal: chown %s: %v", sealDir, err)
	}
	d, err := b.sealHandle()
	if err != nil {
		return err
	}
	installed := 0
	if d != nil {
		for _, f := range files {
			data, err := d.read(f.name)
			if errors.Is(err, fs.ErrNotExist) {
				continue // installed by a run that stopped after it
			}
			if err != nil {
				return err
			}
			if err := d.still(); err != nil {
				return err
			}
			if err := b.installSealFile(filepath.Join(dir, f.name), data, f); err != nil {
				b.logf("seal: install %s/%s: %v", sealDir, f.name, err)
				continue
			}
			installed++
		}
		for _, f := range files {
			if err := d.shred(f.name); err != nil {
				return err
			}
		}
		if err := d.removeSelf(); err != nil {
			b.logf("seal: %v", err)
		}
	}
	b.logf("seal: installed %d of %d files under %s", installed, len(files), sealDir)
	return nil
}
