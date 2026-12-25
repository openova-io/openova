package firstboot

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

const (
	sealKey1 = "openbao-seal-0123456789abcdef.key"
	sealKey2 = "openbao-seal-fedcba9876543210.key"
	fstabWas = "UUID=0a1b / ext4 defaults 0 1\n"
)

// sealBoot is stageBoot with two seal files listed and staged, today's
// owner and mode, and the seal volume dev.
func sealBoot(t *testing.T, dev string, change func(Values)) (*boot, *fakeRunner, *bytes.Buffer) {
	t.Helper()
	srv := newLogServer(t, http.StatusOK)
	b, f, log := stageBoot(t, srv.URL, func(v Values) {
		v["seal_files"] = []any{
			map[string]any{"name": sealKey1, "owner": "100:1000", "permissions": "0400"},
			map[string]any{"name": sealKey2, "owner": "100:1000", "permissions": "0400"},
		}
		v["seal_volume_device"] = dev
		if change != nil {
			change(v)
		}
	})
	put(t, b.root, sealStaged+"/"+sealKey1, "KEY-BYTES-ONE")
	put(t, b.root, sealStaged+"/"+sealKey2, "KEY-BYTES-TWO")
	put(t, b.root, "/etc/fstab", fstabWas)
	return b, f, log
}

// TestSealInstallIsTodaysShell runs the boot with seal files on the fake
// root for each seal volume the packs name (Huawei's, Hetzner's, none) and
// holds it to today's runcmd item: the commands, the fstab line, the folder
// and every file at today's path, mode and owner, the stage gone. A second
// run of the step changes nothing.
func TestSealInstallIsTodaysShell(t *testing.T) {
	const line = "LABEL=catalyst-seal /var/lib/catalyst/seal ext4 defaults,nodev,nosuid,noexec 0 2\n"
	for _, dev := range []string{"/dev/vdb", "/dev/sdb", ""} {
		t.Run("device="+dev, func(t *testing.T) {
			b, f, log := sealBoot(t, dev, nil)
			var asked []string
			b.blockDevice = func(d string) bool { asked = append(asked, d); return true }
			owners := map[string][2]int{}
			b.chown = func(p string, uid, gid int) error {
				owners[strings.TrimPrefix(p, b.root)] = [2]int{uid, gid}
				return nil
			}
			var want []string
			if dev != "" {
				d := b.root + dev
				want = []string{"blkid " + d, "mount " + b.root + "/var/lib/catalyst/seal"}
				if dev == "/dev/vdb" {
					f.fail = map[string]int{"blkid " + d: 1} // a new volume: no file system yet
					want = []string{"blkid " + d, "mkfs.ext4 -q -L catalyst-seal " + d, "mount " + b.root + "/var/lib/catalyst/seal"}
				}
			}
			if _, err := runBoot(context.Background(), b, "v1"); err != nil {
				t.Fatalf("run: %v\n%s", err, log)
			}
			var got []string
			for _, c := range f.cmds {
				if c.Name == "blkid" || c.Name == "mkfs.ext4" || c.Name == "mount" {
					got = append(got, c.Name+" "+strings.Join(c.Args, " "))
				}
			}
			if strings.Join(got, "\n") != strings.Join(want, "\n") {
				t.Errorf("commands %q, want %q", got, want)
			}
			if dev != "" && (len(asked) != 1 || asked[0] != dev) {
				t.Errorf("block device asked for %q, want %s", asked, dev)
			}
			wantFstab := fstabWas
			if dev != "" {
				wantFstab += line
			}
			for run := 0; run < 2; run++ {
				if data, _ := os.ReadFile(filepath.Join(b.root, "etc/fstab")); string(data) != wantFstab {
					t.Errorf("run %d: fstab %q, want %q", run, data, wantFstab)
				}
				info, err := os.Stat(filepath.Join(b.root, "var/lib/catalyst/seal"))
				if err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 || owners["/var/lib/catalyst/seal"] != [2]int{100, 1000} {
					t.Errorf("run %d: seal folder %v %v owner %v, want mode 700 owner 100:1000", run, info, err, owners["/var/lib/catalyst/seal"])
				}
				for name, body := range map[string]string{sealKey1: "KEY-BYTES-ONE", sealKey2: "KEY-BYTES-TWO"} {
					p := "/var/lib/catalyst/seal/" + name
					info, err := os.Stat(b.root + p)
					data, _ := os.ReadFile(filepath.Clean(b.root + p))
					if err != nil || info.Mode().Perm() != 0o400 || string(data) != body || owners[p] != [2]int{100, 1000} {
						t.Errorf("run %d: %s: %v %v owner %v, want mode 400 owner 100:1000 and the staged bytes", run, p, info, err, owners[p])
					}
				}
				if exists(b.root, sealStaged) {
					t.Errorf("run %d: the seal stage is left behind", run)
				}
				if err := b.seal(context.Background()); err != nil {
					t.Fatalf("second run of the step: %v", err)
				}
			}
			if !strings.Contains(log.String(), "seal: installed 2 of 2 files under /var/lib/catalyst/seal") {
				t.Errorf("the log does not name the install:\n%s", log)
			}
			if strings.Contains(log.String(), "KEY-BYTES") {
				t.Error("the log holds key bytes")
			}
		})
	}
}

// TestSealNotABlockDeviceStopsTheBoot is today's `exit 96`: the boot stops
// at the seal step without a failure mark and before any seal command.
func TestSealNotABlockDeviceStopsTheBoot(t *testing.T) {
	b, f, log := sealBoot(t, "/dev/vdb", nil)
	b.blockDevice = func(string) bool { return false }
	_, err := runBoot(context.Background(), b, "v1")
	if err == nil || err.Error() != "step seal: /dev/vdb is not a block device" {
		t.Fatalf("got %v", err)
	}
	if f.count("dev/vdb") != 0 || exists(b.root, doneDir+"/seal") || !exists(b.root, sealStaged+"/"+sealKey1) {
		t.Errorf("the seal step went on:\n%s", log)
	}
}

// TestSealFailedCommandsGoOnAsTodaysShell: a failed mount, a folder owner
// not given and a file owner not given are logged and the step goes on, as
// today's shell does; the other file is installed and the stage is gone.
func TestSealFailedCommandsGoOnAsTodaysShell(t *testing.T) {
	b, f, log := sealBoot(t, "/dev/vdb", nil)
	b.blockDevice = func(string) bool { return true }
	f.fail = map[string]int{"mount " + b.root + sealDir: 32}
	b.chown = func(p string, _, _ int) error {
		if p == b.root+sealDir || p == b.root+sealDir+"/"+sealKey1 {
			return errors.New("operation not permitted")
		}
		return nil
	}
	if _, err := runBoot(context.Background(), b, "v1"); err != nil {
		t.Fatalf("run: %v\n%s", err, log)
	}
	for _, want := range []string{
		"seal: mount " + sealDir + ":",
		"seal: chown " + sealDir + ": operation not permitted",
		"seal: install " + sealDir + "/" + sealKey1 + ": operation not permitted",
		"seal: installed 1 of 2 files under " + sealDir,
	} {
		if !strings.Contains(log.String(), want) {
			t.Errorf("the log does not hold %q:\n%s", want, log)
		}
	}
	if data, err := os.ReadFile(filepath.Join(b.root, sealDir, sealKey2)); err != nil || string(data) != "KEY-BYTES-TWO" {
		t.Errorf("%s not installed: %q %v", sealKey2, data, err)
	}
	if exists(b.root, sealStaged) || !exists(b.root, doneDir+"/seal") {
		t.Errorf("the step did not finish:\n%s", log)
	}
}

// TestStagedBootWithoutSealFilesRunsTodaysItem: in the new form a node with
// no seal files staged and no seal_files in its values still gets today's
// seal folder, mode 0700 and owner 100:1000, as today's item does.
func TestStagedBootWithoutSealFilesRunsTodaysItem(t *testing.T) {
	b, _, log := sealBoot(t, "", func(v Values) { delete(v, "seal_files") })
	if err := os.RemoveAll(filepath.Join(b.root, sealStaged)); err != nil {
		t.Fatal(err)
	}
	owners := map[string][2]int{}
	b.chown = func(p string, uid, gid int) error {
		owners[strings.TrimPrefix(p, b.root)] = [2]int{uid, gid}
		return nil
	}
	if _, err := runBoot(context.Background(), b, "v1"); err != nil {
		t.Fatalf("run: %v\n%s", err, log)
	}
	info, err := os.Stat(filepath.Join(b.root, sealDir))
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 || owners[sealDir] != [2]int{sealUID, sealGID} {
		t.Errorf("seal folder %v %v owner %v, want mode 700 owner 100:1000", info, err, owners[sealDir])
	}
	if !strings.Contains(log.String(), "seal: installed 0 of 0 files under "+sealDir) {
		t.Errorf("the log does not name the install:\n%s", log)
	}
}

// swapSealStage is the review's attack: after every check passed, while the
// step makes the seal folder, the name swap (the seal staging folder or its
// parent) is replaced by a link to a folder outside holding the same names
// with other bytes. The step must stop naming the swapped name: nothing is
// installed, the outside files keep their bytes and no key byte is logged.
func swapSealStage(t *testing.T, swap, want string) {
	t.Helper()
	b, _, log := sealBoot(t, "", nil)
	outside := filepath.Join(t.TempDir(), "outside")
	inner := strings.TrimPrefix(strings.TrimPrefix(sealStaged, swap), "/")
	for _, name := range []string{sealKey1, sealKey2} {
		put(t, outside, filepath.Join(inner, name), "FOREIGN-"+name)
	}
	before := tree(t, outside)
	swapped := false
	b.chown = func(p string, _, _ int) error {
		if p != b.root+sealDir || swapped {
			return nil
		}
		swapped = true
		at := filepath.Join(b.root, swap)
		if err := os.Rename(at, filepath.Join(b.root, "moved")); err != nil {
			return err
		}
		return os.Symlink(outside, at)
	}
	_, err := runBoot(context.Background(), b, "v1")
	if !swapped {
		t.Fatalf("the swap never ran: %v\n%s", err, log)
	}
	if err == nil || err.Error() != "step seal: "+want {
		t.Fatalf("got %v, want %q\n%s", err, "step seal: "+want, log)
	}
	for _, name := range []string{sealKey1, sealKey2} {
		if exists(b.root, sealDir+"/"+name) {
			t.Errorf("%s was installed from the swapped folder", name)
		}
	}
	if after := tree(t, outside); !maps.Equal(before, after) {
		t.Errorf("the outside folder changed: %d entries before, %d after", len(before), len(after))
	}
	for _, name := range []string{sealKey1, sealKey2} {
		if data, err := os.ReadFile(filepath.Clean(filepath.Join(outside, inner, name))); err != nil || string(data) != "FOREIGN-"+name {
			t.Errorf("the outside %s changed: %q %v", name, data, err)
		}
	}
	if strings.Contains(log.String(), "KEY-BYTES") || strings.Contains(log.String(), "FOREIGN-") {
		t.Error("the log holds key bytes")
	}
}

// TestSealFolderSwappedAfterTheCheckStopsTheBoot is the review's swap test,
// kept as a regression test: the seal staging folder swapped for a link
// after the check is never followed.
func TestSealFolderSwappedAfterTheCheckStopsTheBoot(t *testing.T) {
	swapSealStage(t, sealStaged, "staging folder "+sealStaged+": "+sealStaged+" was replaced after it was checked")
}

// TestSealParentSwappedAfterTheCheckStopsTheBoot tries the same swap on the
// seal staging folder's parent.
func TestSealParentSwappedAfterTheCheckStopsTheBoot(t *testing.T) {
	parent := filepath.Dir(sealStaged)
	swapSealStage(t, parent, "staging folder "+sealStaged+": "+parent+" was replaced after it was checked")
}

// TestSealStageNotOnMemoryRefusedBeforeAnyChange: the seal files are staged
// on memory, as today's are; a seal staging folder on another file system is
// refused by name before any change, told from the folder's open handle.
func TestSealStageNotOnMemoryRefusedBeforeAnyChange(t *testing.T) {
	b, f, log := sealBoot(t, "", nil)
	var asked []bool
	b.memoryFS = func(fd int) (bool, error) {
		var held, named syscall.Stat_t
		same := syscall.Fstat(fd, &held) == nil && syscall.Stat(filepath.Join(b.root, sealStaged), &named) == nil &&
			held.Dev == named.Dev && held.Ino == named.Ino
		asked = append(asked, same)
		return false, nil
	}
	put(t, b.root, contentVersion, "v0\n")
	before := tree(t, b.root)
	_, err := runBoot(context.Background(), b, "v1")
	const want = "staging folder " + sealStaged + " is not on a memory file system (tmpfs)"
	if err == nil || err.Error() != want {
		t.Fatalf("got %v, want %q", err, want)
	}
	if len(asked) != 1 || !asked[0] {
		t.Errorf("the check was not asked once on the seal folder's handle: %v", asked)
	}
	if after := tree(t, b.root); !maps.Equal(before, after) {
		t.Errorf("the fake root changed: %d entries before, %d after", len(before), len(after))
	}
	if len(f.cmds) != 0 || len(f.started) != 0 {
		t.Errorf("%d commands ran, %d started", len(f.cmds), len(f.started))
	}
	if !strings.Contains(log.String(), "FATAL: "+want) {
		t.Errorf("refusal not logged: %q", log.String())
	}
}

// TestMemoryCheckReadsTheFileSystemOfTheHandle runs the check without the
// hook: a folder on the system's /run (memory) passes, and a test folder is
// refused unless it is itself on memory.
func TestMemoryCheckReadsTheFileSystemOfTheHandle(t *testing.T) {
	var s syscall.Statfs_t
	if err := syscall.Statfs("/run", &s); err == nil && s.Type == 0x01021994 { // TMPFS_MAGIC
		run := &boot{root: "/", stageOwner: 0}
		if d, err := run.openStage("/run"); err == nil {
			if err := run.onMemory(d); err != nil {
				t.Errorf("/run refused: %v", err)
			}
			d.close()
		}
	}
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "stage"), 0o700); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(filepath.Join(root, "stage"))
	if err != nil {
		t.Fatal(err)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatal("no owner in the folder's status")
	}
	b := &boot{root: root, stageOwner: st.Uid}
	d, err := b.openStage("/stage")
	if err != nil {
		t.Fatal(err)
	}
	defer d.close()
	onMemory := syscall.Statfs(root, &s) == nil && s.Type == 0x01021994
	if err := b.onMemory(d); (err == nil) != onMemory {
		t.Errorf("a folder on memory=%v: %v", onMemory, err)
	}
}

// TestSealRefusedByNameBeforeAnyChange: fields, a seal staging folder or
// seal files the install would not take are refused by name with the other
// staged files, before the content check and before any change.
func TestSealRefusedByNameBeforeAnyChange(t *testing.T) {
	entry := func(name, owner, perm string) func(Values) {
		return func(v Values) {
			v["seal_files"] = []any{map[string]any{"name": name, "owner": owner, "permissions": perm}}
		}
	}
	const dir = "staging folder " + sealStaged
	for _, c := range []struct {
		name   string
		dev    string
		change func(Values)
		after  func(t *testing.T, b *boot)
		want   string
	}{
		{name: "not a list", change: func(v Values) { v["seal_files"] = "x" }, want: "values: seal_files: not a list"},
		{name: "not an object", change: func(v Values) { v["seal_files"] = []any{"x"} }, want: "values: seal_files: entry 0: not an object of name, owner and permissions"},
		{name: "path as name", change: entry("../"+sealKey1, "100:1000", "0400"), want: `values: seal_files: entry 0: name "../` + sealKey1 + `" is not a base name`},
		{name: "dot name", change: entry("..", "100:1000", "0400"), want: `values: seal_files: entry 0: name ".." is not a base name`},
		{name: "twice", change: func(v Values) {
			e := map[string]any{"name": sealKey1, "owner": "100:1000", "permissions": "0400"}
			v["seal_files"] = []any{e, maps.Clone(e)}
		}, want: `values: seal_files: entry 1: name "` + sealKey1 + `" given twice`},
		{name: "owner by name", change: entry(sealKey1, "openbao:openbao", "0400"), want: `values: seal_files: entry 0: owner "openbao:openbao" is not <uid>:<gid>`},
		{name: "special bits", change: entry(sealKey1, "100:1000", "4755"), want: `values: seal_files: entry 0: permissions "4755" are not three octal digits`},
		{name: "device outside /dev", dev: "/dev/../etc/shadow", want: `values: seal_volume_device: "/dev/../etc/shadow" is not a path under /dev/`},
		{name: "linked file", after: func(t *testing.T, b *boot) {
			p := filepath.Join(b.root, sealStaged, sealKey1)
			if err := os.Remove(p); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("/etc/shadow", p); err != nil {
				t.Fatal(err)
			}
		}, want: dir + ": refused files: " + sealKey1 + " (a symbolic link)"},
		{name: "second name", after: func(t *testing.T, b *boot) {
			if err := os.Link(filepath.Join(b.root, sealStaged, sealKey2), filepath.Join(b.root, "keep")); err != nil {
				t.Fatal(err)
			}
		}, want: dir + ": refused files: " + sealKey2 + " (more than one link)"},
		{name: "not listed", after: func(t *testing.T, b *boot) { put(t, b.root, sealStaged+"/other", "x") }, want: dir + ": refused files: other (not listed)"},
		{name: "missing", after: func(t *testing.T, b *boot) {
			if err := os.Remove(filepath.Join(b.root, sealStaged, sealKey2)); err != nil {
				t.Fatal(err)
			}
		}, want: dir + ": missing files: " + sealKey2},
		{name: "linked folder", after: func(t *testing.T, b *boot) {
			p := filepath.Join(b.root, sealStaged)
			if err := os.Rename(p, filepath.Join(b.root, "elsewhere")); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join(b.root, "elsewhere"), p); err != nil {
				t.Fatal(err)
			}
		}, want: dir + " is a symbolic link"},
		{name: "linked parent", after: func(t *testing.T, b *boot) {
			p := filepath.Join(b.root, filepath.Dir(sealStaged))
			if err := os.Rename(p, filepath.Join(b.root, "elsewhere")); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join(b.root, "elsewhere"), p); err != nil {
				t.Fatal(err)
			}
		}, want: dir + ": " + filepath.Dir(sealStaged) + " is a symbolic link"},
		{name: "files without the field", change: func(v Values) { delete(v, "seal_files") }, want: dir + ": refused files: " + sealKey1 + " (not listed), " + sealKey2 + " (not listed)"},
	} {
		t.Run(c.name, func(t *testing.T) {
			b, f, log := sealBoot(t, c.dev, c.change)
			if c.after != nil {
				c.after(t, b)
			}
			put(t, b.root, contentVersion, "v0\n")
			before := tree(t, b.root)
			_, err := runBoot(context.Background(), b, "v1")
			if err == nil || err.Error() != c.want {
				t.Fatalf("got %v, want %q", err, c.want)
			}
			if after := tree(t, b.root); !maps.Equal(before, after) {
				t.Errorf("the fake root changed: %d entries before, %d after", len(before), len(after))
			}
			if len(f.cmds) != 0 || len(f.started) != 0 {
				t.Errorf("%d commands ran, %d started", len(f.cmds), len(f.started))
			}
			if !strings.Contains(log.String(), "FATAL: "+c.want) {
				t.Errorf("refusal not logged: %q", log.String())
			}
		})
	}
}

// TestPacksStageSealFilesAtTheProgramsFolder: the place a seal file is
// installed at is forced by the packs: each pack's seal module names every
// seal file under the program's seal folder, so the program keeps today's
// install path while the stage moves to sealStaged, a generic name on
// memory.
func TestPacksStageSealFilesAtTheProgramsFolder(t *testing.T) {
	repo := filepath.Join("..", "..", "..", "..", "..")
	mods, err := filepath.Glob(filepath.Join(repo, "infra", "providers", "*", "seal", "main.tf"))
	if err != nil || len(mods) == 0 {
		t.Fatalf("no pack's seal module found: %v", err)
	}
	for _, m := range mods {
		data, err := os.ReadFile(filepath.Clean(m))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(data), `"`+sealDir+`/openbao-seal-`) {
			t.Errorf("%s names no seal file under %s", m, sealDir)
		}
	}
	for _, w := range []string{"catalyst", "openova"} {
		if strings.Contains(strings.ToLower(sealStaged), w) {
			t.Errorf("the seal staging folder %s holds %q", sealStaged, w)
		}
	}
}
