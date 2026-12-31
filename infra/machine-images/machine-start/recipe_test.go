package main

import (
	"bytes"
	"debug/elf"
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The drivers of the recipe's kernel that write the firmware of a card as they start, without
// being asked: the name by which the kernel asks for the driver of one of its cards, and what else
// the driver says about itself (modinfo of the kernel in packages.lock).
var firmwareWriters = map[string]struct {
	card    string
	modinfo []string
}{
	"cxgb4":    {"pci:v00001425d00006092sv00001425sd00000000bc02sc00i00", []string{"alias=pci:v00001425d00006092sv*sd*bc*sc*i*"}},
	"csiostor": {"pci:v00001425d00006692sv00001425sd00000000bc01sc00i00", []string{"alias=pci:v00001425d00006692sv*sd*bc*sc*i*", "softdep=pre: cxgb4"}},
}

// run runs one of the scripts below in the folder of the recipe's steps. The programs of the package
// kmod are not on the PATH of every ordinary user.
func run(t *testing.T, script *exec.Cmd) string {
	t.Helper()
	script.Dir = "../openeuler-24.03-arm64/steps"
	script.Env = append(script.Environ(), "PATH="+os.Getenv("PATH")+":/usr/sbin:/sbin")
	out, err := script.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	return string(out)
}

// module gives the smallest file that depmod and modprobe take for a driver: it only says about
// itself what is in modinfo.
func module(t *testing.T, modinfo []string) []byte {
	t.Helper()
	const names = "\x00.modinfo\x00.shstrtab\x00"
	const head, section = 64, 64
	var info [256]byte
	if n := copy(info[:], strings.Join(modinfo, "\x00")); n == len(info) {
		t.Fatal("the text about the driver is too long for this test")
	}
	h := elf.Header64{Type: uint16(elf.ET_REL), Machine: uint16(elf.EM_AARCH64), Version: 1, Ehsize: head, Shentsize: section, Shnum: 3, Shstrndx: 2,
		Shoff: uint64(head + len(info) + len(names))}
	copy(h.Ident[:], []byte{0x7f, 'E', 'L', 'F', byte(elf.ELFCLASS64), byte(elf.ELFDATA2LSB), byte(elf.EV_CURRENT)})
	var b bytes.Buffer
	for _, part := range []any{h, info, []byte(names), elf.Section64{},
		elf.Section64{Name: 1, Type: uint32(elf.SHT_PROGBITS), Off: head, Size: uint64(len(info)), Addralign: 1},
		elf.Section64{Name: 10, Type: uint32(elf.SHT_STRTAB), Off: uint64(head + len(info)), Size: uint64(len(names)), Addralign: 1}} {
		if err := binary.Write(&b, binary.LittleEndian, part); err != nil {
			t.Fatal(err)
		}
	}
	return b.Bytes()
}

func write(t *testing.T, file string, content []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(file), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, content, 0o600); err != nil {
		t.Fatal(err)
	}
}

// The real modprobe is asked for the driver of a card, with the image's own settings and drivers
// that say the same about themselves as those of the kernel. Only usr/lib/modprobe.d counts: dracut
// leaves etc/modprobe.d out of a start-up image that is made for other machines.
func TestNoDriverWritesFirmwareByItself(t *testing.T) {
	const (
		index = `depmod -b "$ROOT" "$KERNEL"`
		// SETTINGS is a pattern: every folder that it names counts.
		ask  = `for d in $SETTINGS; do c+=(-C "$d"); done; modprobe "${c[@]}" -d "$ROOT" -S "$KERNEL" -n -v "$NAME"`
		ours = "*/root/usr/lib/modprobe.d"
		// In the later kernel cxgb4 too names a driver to be loaded first.
		pinned, later = "6.6.0", "6.6.1"
	)
	root, none := t.TempDir(), t.TempDir()
	t.Setenv("ROOT", root)
	for _, kernel := range []string{pinned, later} {
		folder := filepath.Join(root, "lib/modules", kernel, "kernel")
		for name, driver := range firmwareWriters {
			info := driver.modinfo
			if kernel == later && name == "cxgb4" {
				info = append([]string{"softdep=pre: ptp"}, info...)
			}
			write(t, filepath.Join(folder, name+".ko"), module(t, info))
		}
		write(t, filepath.Join(folder, "ptp.ko"), module(t, []string{"license=GPL"}))
		t.Setenv("KERNEL", kernel)
		run(t, exec.Command("bash", "-c", index))
	}
	loads := func(kernel, settings, name, driver string) (bool, string) {
		t.Setenv("KERNEL", kernel)
		t.Setenv("SETTINGS", settings)
		t.Setenv("NAME", name)
		out := run(t, exec.Command("bash", "-c", ask))
		return strings.Contains(out, "/"+driver+".ko"), out
	}
	for _, kernel := range []string{pinned, later} {
		for name, driver := range firmwareWriters {
			if yes, out := loads(kernel, none, driver.card, name); !yes {
				t.Fatalf("this test shows nothing: kernel %s: without any settings the card of %s does not get it: %q", kernel, name, out)
			}
			if yes, out := loads(kernel, ours, driver.card, name); yes {
				t.Errorf("kernel %s: a card gets the driver %s:\n%s", kernel, name, out)
			}
		}
	}
	// A driver that asks for another one: csiostor, asked for by its name, brings cxgb4 along.
	if yes, _ := loads(pinned, none, "csiostor", "cxgb4"); !yes {
		t.Fatal("this test shows nothing: csiostor does not ask for cxgb4")
	}
	if yes, out := loads(pinned, ours, "csiostor", "cxgb4"); yes {
		t.Errorf("cxgb4 is loaded when another driver asks for it:\n%s", out)
	}
}

// The settings of dracut are read in the order of their names, and the names to leave out are
// worked out as dracut 059 does it: a name that is also asked for stays in.
func TestStartUpImageLeavesFirmwareWritersOut(t *testing.T) {
	const omitted = `
for f in $(printf '%s\n' */root/etc/dracut.conf.d/*.conf | awk -F/ '{ print $NF "\t" $0 }' | sort | cut -f2); do . "$f"; done
for d in $omit_drivers; do
  [[ " $drivers $add_drivers " == *\ $d\ * ]] && continue
  [[ " $drivers $force_drivers " == *\ $d\ * ]] && continue
  omit+="^$d$|"
done
echo "${omit%|}"`
	pattern := strings.TrimSpace(run(t, exec.Command("bash", "-c", omitted)))
	left := regexp.MustCompile(pattern)
	for name := range firmwareWriters {
		if pattern == "" || !left.MatchString(name) {
			t.Errorf("%s goes into the start-up image; left out is only %q", name, pattern)
		}
	}
	for _, name := range []string{"hiraid", "megaraid_sas", "mpt3sas", "nvme", "ahci"} {
		if pattern != "" && left.MatchString(name) {
			t.Errorf("the storage driver %s is left out of the start-up image by %q", name, pattern)
		}
	}
}
