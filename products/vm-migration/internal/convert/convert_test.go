package convert

import (
	"context"
	"encoding/xml"
	"errors"
	"io/fs"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/vm-migration/internal/result"
)

// fake stands in for the conversion tools. The read-only guestfish answers
// is-dir and is-file and copies the guest files out as guestfish would, failing
// on a path the guest lacks; the writing one records what it uploads.
type fake struct {
	guest   map[string]string
	cmds    []Cmd
	uploads map[string]string
	script  string // of the writing guestfish
	fail    func(c Cmd) (stderr string, err error)
}

var (
	isPath  = regexp.MustCompile(`^is-(dir|file) (".*")$`)
	copyOut = regexp.MustCompile(`^copy-out (".*") (".*")$`)
	upload  = regexp.MustCompile(`^upload (".*") (".*")$`)
)

func (f *fake) run(ctx context.Context, c Cmd) ([]byte, []byte, error) {
	f.cmds = append(f.cmds, c)
	if f.fail != nil {
		if stderr, err := f.fail(c); err != nil {
			return nil, []byte(stderr), err
		}
	}
	if c.Name != "guestfish" {
		return nil, nil, nil
	}
	readOnly := false
	for _, a := range c.Args {
		readOnly = readOnly || a == "--ro"
	}
	var stdout strings.Builder
	for _, line := range strings.Split(strings.TrimSpace(c.Stdin), "\n") {
		if m := isPath.FindStringSubmatch(line); readOnly && m != nil {
			g, has := unquote(m[2]), false
			for p := range f.guest {
				has = has || (m[1] == "file" && p == g) || (m[1] == "dir" && strings.HasPrefix(p, g+"/"))
			}
			stdout.WriteString(strconv.FormatBool(has) + "\n")
		} else if m := copyOut.FindStringSubmatch(line); readOnly && m != nil {
			g, parent, copied := unquote(m[1]), unquote(m[2]), false
			for p, content := range f.guest {
				if p != g && !strings.HasPrefix(p, g+"/") {
					continue
				}
				copied = true
				local := filepath.Join(parent, strings.TrimPrefix(p, filepath.Dir(g)))
				if err := os.MkdirAll(filepath.Dir(local), 0o700); err != nil {
					return nil, nil, err
				}
				if err := os.WriteFile(local, []byte(content), 0o600); err != nil {
					return nil, nil, err
				}
			}
			if !copied {
				return nil, []byte("libguestfs: error: " + g + ": not a file or directory"), errors.New("exit status 1")
			}
		} else if m := upload.FindStringSubmatch(line); !readOnly && m != nil {
			raw, err := os.ReadFile(unquote(m[1]))
			if err != nil {
				return nil, nil, err
			}
			f.uploads[unquote(m[2])] = string(raw)
		}
	}
	if !readOnly {
		f.script = c.Stdin
	}
	return []byte(stdout.String()), nil, nil
}

func unquote(s string) string {
	u, err := strconv.Unquote(s)
	if err != nil {
		panic(err)
	}
	return u
}

func nic(t *testing.T) NIC {
	t.Helper()
	n, err := ParseNIC("52:54:00:00:00:01=52:54:00:aa:bb:cc,ip=10.0.0.5,prefix=24,gw=10.0.0.1,dns=10.0.0.2;10.0.0.3")
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func disk(t *testing.T, dir, name string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// convert runs a conversion of the given family on one disk against f.
func convert(t *testing.T, family Family, f *fake, edit func(o *Options)) (Options, error) {
	t.Helper()
	if f.uploads == nil {
		f.uploads = map[string]string{}
	}
	o := Options{Disks: []string{disk(t, t.TempDir(), "disk0")}, Family: family, Firmware: BIOS, NIC: nic(t), WorkDir: t.TempDir(), Run: f.run}
	if edit != nil {
		edit(&o)
	}
	return o, Run(context.Background(), o)
}

func TestTheDomainListsEveryDiskInOrder(t *testing.T) {
	dir := t.TempDir()
	f := &fake{}
	o, err := convert(t, Windows, f, func(o *Options) {
		o.Disks = []string{disk(t, dir, "system"), disk(t, dir, "data")}
		o.Firmware = EFI
	})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(o.WorkDir, "domain.xml"))
	if err != nil {
		t.Fatal(err)
	}
	var d domain
	if err := xml.Unmarshal(raw, &d); err != nil {
		t.Fatalf("the domain description is not XML: %v\n%s", err, raw)
	}
	if d.Name != "migrated" || d.OS.Firmware != "efi" || d.OS.Type.Arch != "x86_64" || d.OS.Type.Value != "hvm" || d.Memory != (unitValue{"KiB", 1 << 20}) {
		t.Errorf("domain = %+v", d)
	}
	if len(d.Disks) != 2 {
		t.Fatalf("disks = %+v", d.Disks)
	}
	for i, want := range []struct{ file, target string }{{o.Disks[0], "vda"}, {o.Disks[1], "vdb"}} {
		got := d.Disks[i]
		if got.Type != "file" || got.Device != "disk" || got.Source.File != want.file || got.Source.Dev != "" || got.Driver.Type != "raw" || got.Target.Dev != want.target || got.Target.Bus != "virtio" {
			t.Errorf("disk %d = %+v, want the file %s as %s", i, got, want.file, want.target)
		}
	}
	if !strings.Contains(string(raw), `<os firmware="efi">`) {
		t.Errorf("the firmware is not an attribute of os:\n%s", raw)
	}
	if !strings.HasPrefix(string(raw), `<domain type="kvm">`) {
		t.Errorf("the domain is not of type kvm:\n%s", raw)
	}
	if !strings.Contains(string(raw), "\n  <vcpu>1</vcpu>\n") {
		t.Errorf("the domain does not have 1 vCPU:\n%s", raw)
	}
	if n := strings.Count(string(raw), `<driver name="qemu" type="raw">`); n != 2 {
		t.Errorf("%d disks have the qemu driver, want 2:\n%s", n, raw)
	}
	if info, err := os.Stat(filepath.Join(o.WorkDir, "domain.xml")); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("domain.xml: %v %v", info, err)
	}
}

func TestDriveNames(t *testing.T) {
	for i, want := range map[int]string{0: "vda", 1: "vdb", 25: "vdz", 26: "vdaa", 27: "vdab", 701: "vdzz", 702: "vdaaa"} {
		if got := driveName(i); got != want {
			t.Errorf("driveName(%d) = %s, want %s", i, got, want)
		}
	}
}

func TestADiskThatIsNoDiskFails(t *testing.T) {
	for name, path := range map[string]string{"missing": filepath.Join(t.TempDir(), "none"), "directory": t.TempDir(), "character device": "/dev/null"} {
		f := &fake{}
		_, err := convert(t, Linux, f, func(o *Options) { o.Disks = []string{path} })
		var e *Error
		if !errors.As(err, &e) || e.Reason != result.ConversionFailed || !strings.Contains(e.Msg, "disk 0") {
			t.Errorf("%s: err = %v", name, err)
		}
		if len(f.cmds) != 0 {
			t.Errorf("%s: a tool ran: %+v", name, f.cmds)
		}
	}
	// A block device is the disk itself; a test has none to stat, so the
	// choice is checked on the mode alone.
	var dd domainDisk
	if !dd.setSource("/dev/vdb", fs.ModeDevice|0o660) || dd.Type != "block" || dd.Source.Dev != "/dev/vdb" || dd.Source.File != "" {
		t.Errorf("a block device gives %+v", dd)
	}
	for _, m := range []fs.FileMode{fs.ModeDevice | fs.ModeCharDevice, fs.ModeDir, fs.ModeNamedPipe} {
		if dd := (domainDisk{}); dd.setSource("/dev/x", m) {
			t.Errorf("the mode %v gives %+v", m, dd)
		}
	}
}

func TestWindowsKeepsItsStaticAddressAndNeedsNoGuestfish(t *testing.T) {
	f := &fake{}
	o, err := convert(t, Windows, f, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := []Cmd{{
		Name: "virt-v2v-in-place",
		Args: []string{"-i", "libvirtxml", filepath.Join(o.WorkDir, "domain.xml"), "--block-driver", "virtio-blk", "--mac", "52:54:00:aa:bb:cc:ip:10.0.0.5,10.0.0.1,24,10.0.0.2,10.0.0.3"},
		Env:  []string{"VIRTIO_WIN=/usr/share/virtio-win/virtio-win.iso"},
	}}
	if !reflect.DeepEqual(f.cmds, want) {
		t.Errorf("commands = %+v\nwant %+v", f.cmds, want)
	}
}

// The kept name is mig0, not the common ens3, so that a name written into the
// code instead of the one given fails.
func TestLinuxKeepsItsInterfaceUnderTheNewAddress(t *testing.T) {
	f := &fake{guest: map[string]string{
		"/etc/netplan/50-cloud-init.yaml":                 "ethernets:\n  mig0:\n    match:\n      macaddress: 52:54:00:00:00:01\n    addresses: [10.0.0.5/24]\n",
		"/etc/sysconfig/network-scripts/ifcfg-mig0":       "DEVICE=mig0\nHWADDR=52:54:00:00:00:01\nIPADDR=10.0.0.5\n",
		"/etc/NetworkManager/system-connections/a.nmconn": "[ethernet]\nmac-address=11:22:33:44:55:66\n",
		"/etc/network/interfaces.d/mig0":                  "iface mig0 inet static\n  hwaddress 52:54:00:00:00:01 52:54:00:00:00:01\n",
		"/etc/selinux/config":                             "# comment\nSELINUX=enforcing\nSELINUXTYPE=targeted\n",
		"/etc/hostname":                                   "52:54:00:00:00:01\n",
	}}
	o, err := convert(t, Linux, f, func(o *Options) { o.OldIfName = "mig0" })
	if err != nil {
		t.Fatal(err)
	}
	if len(f.cmds) != 4 {
		t.Fatalf("commands = %+v", f.cmds)
	}
	if args := f.cmds[0].Args; f.cmds[0].Name != "virt-v2v-in-place" || len(args) != 5 {
		t.Errorf("a linux conversion passes no --mac: %+v", f.cmds[0])
	}
	probe, read, write := f.cmds[1], f.cmds[2], f.cmds[3]
	for _, c := range []Cmd{probe, read} {
		if want := []string{"--format=raw", "--ro", "-a", o.Disks[0], "-i"}; c.Name != "guestfish" || !reflect.DeepEqual(c.Args, want) {
			t.Errorf("read = %+v", c)
		}
	}
	if want := []string{"--format=raw", "-a", o.Disks[0], "-i"}; write.Name != "guestfish" || !reflect.DeepEqual(write.Args, want) {
		t.Errorf("write = %+v", write)
	}
	if want := "is-dir \"/etc/netplan\"\nis-dir \"/etc/sysconfig/network-scripts\"\nis-dir \"/etc/network/interfaces.d\"\nis-dir \"/etc/NetworkManager/system-connections\"\nis-dir \"/etc/systemd/network\"\nis-file \"/etc/selinux/config\"\n"; probe.Stdin != want {
		t.Errorf("the probe asks\n%s\nwant\n%s", probe.Stdin, want)
	}
	if n := strings.Count(read.Stdin, "copy-out "); n != 5 || strings.Contains(read.Stdin, "-copy-out") {
		t.Errorf("the read copies out %d paths, want 5, each with its error kept:\n%s", n, read.Stdin)
	}
	want := map[string]string{
		"/etc/netplan/50-cloud-init.yaml":           "ethernets:\n  mig0:\n    match:\n      macaddress: 52:54:00:aa:bb:cc\n    addresses: [10.0.0.5/24]\n",
		"/etc/sysconfig/network-scripts/ifcfg-mig0": "DEVICE=mig0\nHWADDR=52:54:00:aa:bb:cc\nIPADDR=10.0.0.5\n",
		"/etc/network/interfaces.d/mig0":            "iface mig0 inet static\n  hwaddress 52:54:00:aa:bb:cc 52:54:00:aa:bb:cc\n",
		UdevRule:                                    "SUBSYSTEM==\"net\", ACTION==\"add\", DRIVERS==\"?*\", ATTR{address}==\"52:54:00:aa:bb:cc\", NAME=\"mig0\"\n",
	}
	if !reflect.DeepEqual(f.uploads, want) {
		t.Errorf("uploads = %q\nwant %q", f.uploads, want)
	}
	for _, line := range []string{"mkdir-p /etc/udev/rules.d", `chmod 0644 "` + UdevRule + `"`, "touch /.autorelabel"} {
		if !strings.Contains(f.script, line+"\n") {
			t.Errorf("the write lacks %q:\n%s", line, f.script)
		}
	}
	entries, err := os.ReadDir(o.WorkDir)
	if err != nil || len(entries) != 1 || entries[0].Name() != "domain.xml" {
		t.Errorf("the work directory keeps %v %v", entries, err)
	}
}

func TestSystemdNetworkdFilesTakeTheNewAddress(t *testing.T) {
	f := &fake{guest: map[string]string{
		"/etc/systemd/network/10-mig0.network": "[Match]\nMACAddress=52:54:00:00:00:01\n\n[Network]\nAddress=10.0.0.5/24\n",
		"/etc/systemd/network/10-mig0.link":    "[Match]\nMACAddress=52:54:00:00:00:01\n\n[Link]\nName=mig0\n",
		"/etc/systemd/network/99-other.link":   "[Match]\nMACAddress=11:22:33:44:55:66\n",
	}}
	if _, err := convert(t, Linux, f, nil); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"/etc/systemd/network/10-mig0.network": "[Match]\nMACAddress=52:54:00:aa:bb:cc\n\n[Network]\nAddress=10.0.0.5/24\n",
		"/etc/systemd/network/10-mig0.link":    "[Match]\nMACAddress=52:54:00:aa:bb:cc\n\n[Link]\nName=mig0\n",
	}
	if !reflect.DeepEqual(f.uploads, want) {
		t.Errorf("uploads = %q\nwant %q", f.uploads, want)
	}
}

// A copy or a write that fails after the probe succeeded fails the conversion
// and says which of the two failed.
func TestACopyOrWriteThatFailsAfterTheProbeNamesItsStep(t *testing.T) {
	guest := map[string]string{"/etc/netplan/a.yaml": "macaddress: 52:54:00:00:00:01\n"}
	for _, c := range []struct {
		name  string
		fails func(c Cmd) bool
		step  string
		cmds  int
	}{
		{"copy", func(c Cmd) bool { return strings.Contains(c.Stdin, "copy-out ") }, "copy the guest's network configuration out: ", 3},
		{"write", func(c Cmd) bool { return c.Name == "guestfish" && !slices.Contains(c.Args, "--ro") }, "write the guest's network configuration: ", 4},
	} {
		f := &fake{guest: guest, fail: func(cmd Cmd) (string, error) {
			if c.fails(cmd) {
				return "libguestfs: error: disk is busy", errors.New("exit status 1")
			}
			return "", nil
		}}
		_, err := convert(t, Linux, f, nil)
		var e *Error
		if !errors.As(err, &e) || e.Reason != result.ConversionFailed || e.Msg != c.step+"guestfish: exit status 1: libguestfs: error: disk is busy" {
			t.Errorf("%s: err = %v", c.name, err)
		}
		if len(f.cmds) != c.cmds {
			t.Errorf("%s: %d commands ran, want %d: %+v", c.name, len(f.cmds), c.cmds, f.cmds)
		}
		if c.name == "copy" && (f.script != "" || len(f.uploads) != 0) {
			t.Errorf("a failed copy still wrote %q", f.script)
		}
	}
}

func TestAnAddressInCapitalsIsReplacedInCapitals(t *testing.T) {
	f := &fake{guest: map[string]string{"/etc/sysconfig/network-scripts/ifcfg-eth0": "HWADDR=52:54:00:0A:00:01\nMACADDR=52:54:00:0a:00:01\n"}}
	_, err := convert(t, Linux, f, func(o *Options) { o.NIC.OldMAC = "52:54:00:0a:00:01" })
	if err != nil {
		t.Fatal(err)
	}
	if got, want := f.uploads["/etc/sysconfig/network-scripts/ifcfg-eth0"], "HWADDR=52:54:00:AA:BB:CC\nMACADDR=52:54:00:aa:bb:cc\n"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestAGuestFileNameWithALineBreakIsRefused(t *testing.T) {
	f := &fake{guest: map[string]string{"/etc/netplan/a\nupload x /etc/shadow": "macaddress: 52:54:00:00:00:01\n"}}
	_, err := convert(t, Linux, f, nil)
	var e *Error
	if !errors.As(err, &e) || e.Reason != result.ConversionFailed || f.script != "" {
		t.Errorf("err = %v, write = %q", err, f.script)
	}
}

func TestNothingIsWrittenWhenNothingChanges(t *testing.T) {
	f := &fake{guest: map[string]string{"/etc/netplan/a.yaml": "dhcp4: true\n", "/etc/selinux/config": "SELINUX=enforcing\n"}}
	if _, err := convert(t, Linux, f, nil); err != nil {
		t.Fatal(err)
	}
	if len(f.cmds) != 3 || f.script != "" {
		t.Errorf("commands = %+v", f.cmds)
	}
	// A guest that has none of the paths is asked once and copies nothing.
	f = &fake{}
	if _, err := convert(t, Linux, f, nil); err != nil || len(f.cmds) != 2 {
		t.Errorf("an empty guest: %v after %+v", err, f.cmds)
	}
	// A probe answer that is not one word per path fails the conversion.
	for _, answer := range []string{"true\n", "true\ntrue\ntrue\ntrue\ntrue\nmaybe\n"} {
		f = &fake{}
		_, err := convert(t, Linux, f, func(o *Options) {
			o.Run = func(ctx context.Context, c Cmd) ([]byte, []byte, error) {
				f.cmds = append(f.cmds, c)
				if c.Name == "guestfish" {
					return []byte(answer), nil, nil
				}
				return nil, nil, nil
			}
		})
		var e *Error
		if !errors.As(err, &e) || e.Reason != result.ConversionFailed || len(f.cmds) != 2 {
			t.Errorf("answer %q: %v after %+v", answer, err, f.cmds)
		}
	}
}

// The mode is read as libselinux reads it: a line that starts with SELINUX=,
// spaces after the sign, the value in any case, a comment after it.
func TestRelabelOnlyWithSELinux(t *testing.T) {
	for config, relabel := range map[string]bool{
		"SELINUX=enforcing\n":                    true,
		"# comment\nSELINUX=permissive\n":        true,
		"SELINUX=Enforcing\n":                    true,
		"SELINUX=PERMISSIVE\n":                   true,
		"SELINUX=enforcing # set by kickstart\n": true,
		"SELINUX= \tpermissive\n":                true,
		"SELINUX=enforcing":                      true,
		"SELINUX=unknown\nSELINUX=enforcing\n":   true,
		"SELINUX=disabled\nSELINUX=enforcing\n":  false,
		"SELINUX=disabled\n":                     false,
		"SELINUX=Disabled # was enforcing\n":     false,
		"":                                       false,
		"#SELINUX=enforcing\n":                   false,
		" SELINUX=enforcing\n":                   false,
		"SELINUX =enforcing\n":                   false,
		"SELINUXTYPE=enforcing\n":                false,
	} {
		f := &fake{guest: map[string]string{"/etc/selinux/config": config}}
		if config == "" {
			f.guest = map[string]string{}
		}
		if _, err := convert(t, Linux, f, func(o *Options) { o.OldIfName = "mig0" }); err != nil {
			t.Fatal(err)
		}
		if want := "SUBSYSTEM==\"net\", ACTION==\"add\", DRIVERS==\"?*\", ATTR{address}==\"52:54:00:aa:bb:cc\", NAME=\"mig0\"\n"; f.uploads[UdevRule] != want {
			t.Errorf("config %q: the rule is %q, want %q", config, f.uploads[UdevRule], want)
		}
		if strings.Contains(f.script, "touch /.autorelabel\n") != relabel {
			t.Errorf("config %q: want relabel %v, write = %s", config, relabel, f.script)
		}
	}
}

func TestAFailedToolGivesTheReasonAndTheEndOfItsOutput(t *testing.T) {
	long := strings.Repeat("é", 500)
	for _, c := range []struct {
		name, tool, stderr string
		reason             result.Reason
		end                string
	}{
		{"no os", "virt-v2v-in-place", "virt-v2v-in-place: error: inspection could not detect the source guest (or physical machine).\n", result.GuestUnsupported, "or physical machine)."},
		{"guest type", "virt-v2v-in-place", "virt-v2v-in-place: error: virt-v2v is unable to convert this guest type (linux/unknown)", result.GuestUnsupported, "(linux/unknown)"},
		{"multi boot", "virt-v2v-in-place", "error: multi-boot operating systems are not supported", result.GuestUnsupported, "not supported"},
		{"early unsupported", "virt-v2v-in-place", "UNSUPPORTED guest\n" + long, result.GuestUnsupported, long[len(long)-20:]},
		{"initrd", "virt-v2v-in-place", "error: unable to rebuild initrd", result.ConversionFailed, "unable to rebuild initrd"},
		{"long", "virt-v2v-in-place", "start " + long + " end", result.ConversionFailed, " end"},
		{"read", "guestfish", "libguestfs: error: could not create appliance", result.ConversionFailed, "appliance"},
	} {
		f := &fake{fail: func(cmd Cmd) (string, error) {
			if cmd.Name == c.tool {
				return c.stderr, errors.New("exit status 1")
			}
			return "", nil
		}}
		_, err := convert(t, Linux, f, nil)
		var e *Error
		if !errors.As(err, &e) {
			t.Fatalf("%s: err = %v", c.name, err)
		}
		if e.Reason != c.reason || !strings.HasPrefix(e.Msg, c.tool+": exit status 1: ") || !strings.HasSuffix(e.Msg, c.end) {
			t.Errorf("%s: %s %q", c.name, e.Reason, e.Msg)
		}
		if tail, want := []rune(strings.TrimPrefix(e.Msg, c.tool+": exit status 1: ")), min(len([]rune(strings.TrimSpace(c.stderr))), tailRunes); len(tail) != want {
			t.Errorf("%s: %d runes of output kept, want %d", c.name, len(tail), want)
		}
	}
}

func TestAStoppedContextIsNotAConversionFailure(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	f := &fake{fail: func(Cmd) (string, error) { cancel(); return "killed", errors.New("signal: killed") }}
	o := Options{Disks: []string{disk(t, t.TempDir(), "d")}, Family: Windows, Firmware: BIOS, NIC: nic(t), WorkDir: t.TempDir(), Run: f.run}
	err := Run(ctx, o)
	var e *Error
	if !errors.Is(err, context.Canceled) || errors.As(err, &e) {
		t.Errorf("err = %v", err)
	}
}

func TestCheck(t *testing.T) {
	good := Options{Disks: []string{"/dev/vdb"}, Family: Linux, Firmware: BIOS, NIC: nic(t), OldIfName: "eth0"}
	if err := good.Check(); err != nil {
		t.Fatal(err)
	}
	for name, edit := range map[string]func(o *Options){
		"no disk":           func(o *Options) { o.Disks = nil },
		"empty disk":        func(o *Options) { o.Disks = []string{""} },
		"disk twice":        func(o *Options) { o.Disks = []string{"/dev/vdb", "/dev/vdb"} },
		"family":            func(o *Options) { o.Family = "bsd" },
		"firmware":          func(o *Options) { o.Firmware = "uefi" },
		"no nic":            func(o *Options) { o.NIC = NIC{} },
		"no gateway":        func(o *Options) { o.NIC.Gateway = netip.Addr{} },
		"windows ifname":    func(o *Options) { o.Family = Windows },
		"ifname with slash": func(o *Options) { o.OldIfName = "../x" },
		"ifname too long":   func(o *Options) { o.OldIfName = "abcdefghijklmnop" },
	} {
		o := good
		edit(&o)
		if o.Check() == nil {
			t.Errorf("%s: accepted", name)
		}
		f := &fake{}
		o.Run = f.run
		if err := Run(context.Background(), o); err == nil || len(f.cmds) != 0 {
			t.Errorf("%s: Run = %v after %d commands", name, err, len(f.cmds))
		}
	}
}

func TestParseNIC(t *testing.T) {
	n, err := ParseNIC("52:54:00:00:00:01=52:54:00:AA:BB:CC,ip=10.0.0.5,prefix=24,gw=10.0.0.1")
	want := NIC{OldMAC: "52:54:00:00:00:01", NewMAC: "52:54:00:aa:bb:cc", IP: netip.MustParseAddr("10.0.0.5"), Gateway: netip.MustParseAddr("10.0.0.1"), Prefix: 24}
	if err != nil || !reflect.DeepEqual(n, want) {
		t.Errorf("ParseNIC = %+v, %v", n, err)
	}
	if n := nic(t); len(n.DNS) != 2 || n.DNS[1] != netip.MustParseAddr("10.0.0.3") {
		t.Errorf("dns = %v", n.DNS)
	}
	for _, s := range []string{
		"",
		"52:54:00:00:00:01,ip=10.0.0.5,prefix=24,gw=10.0.0.1",
		"52:54:00:00:00=52:54:00:aa:bb:cc,ip=10.0.0.5,prefix=24,gw=10.0.0.1",
		"52-54-00-00-00-01=52:54:00:aa:bb:cc,ip=10.0.0.5,prefix=24,gw=10.0.0.1",
		"52:54:00:00:00:01:02:03=52:54:00:aa:bb:cc,ip=10.0.0.5,prefix=24,gw=10.0.0.1",
		"52:54:00:00:00:01=52:54:00:aa:bb:cc,ip=fd00::5,prefix=24,gw=10.0.0.1",
		"52:54:00:00:00:01=52:54:00:aa:bb:cc,ip=10.0.0.5,prefix=33,gw=10.0.0.1",
		"52:54:00:00:00:01=52:54:00:aa:bb:cc,ip=10.0.0.5,prefix=x,gw=10.0.0.1",
		"52:54:00:00:00:01=52:54:00:aa:bb:cc,ip=10.0.0.5,prefix=24",
		"52:54:00:00:00:01=52:54:00:aa:bb:cc,ip=10.0.0.5,prefix=24,gw=10.0.0.1,ip=10.0.0.6",
		"52:54:00:00:00:01=52:54:00:aa:bb:cc,ip=10.0.0.5,prefix=24,gw=10.0.0.1,mtu=1500",
		"52:54:00:00:00:01=52:54:00:aa:bb:cc,ip=10.0.0.5,prefix=24,gw=10.0.0.1,dns=",
		"52:54:00:00:00:01=52:54:00:aa:bb:cc,ip=10.0.0.5,prefix=24,gw=10.0.0.1,dns=10.0.0.2;x",
	} {
		if n, err := ParseNIC(s); err == nil {
			t.Errorf("ParseNIC(%q) = %+v", s, n)
		}
	}
}

func TestParseOldIfName(t *testing.T) {
	if mac, name, err := ParseOldIfName("52:54:00:00:00:0A=mig0"); err != nil || mac != "52:54:00:00:00:0a" || name != "mig0" {
		t.Errorf("= %s %s %v", mac, name, err)
	}
	for _, s := range []string{"ens3", "52:54:00:00:00:01=", "52:54:00:00:00:01=..", "52:54:00:00:00:01=a b", "52:54:00:00:00:01=a/b", "x=ens3"} {
		if _, _, err := ParseOldIfName(s); err == nil {
			t.Errorf("ParseOldIfName(%q) accepted", s)
		}
	}
}

func TestQuote(t *testing.T) {
	if got, want := quote(`/a "b"\c`), `"/a \"b\"\\c"`; got != want {
		t.Errorf("quote = %s, want %s", got, want)
	}
}
