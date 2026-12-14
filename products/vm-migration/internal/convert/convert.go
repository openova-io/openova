// Package convert makes a copied guest ready to boot on KubeVirt. It describes
// the copied disks to virt-v2v-in-place as a libvirt domain and runs the
// conversion. For a Linux guest it then keeps the network interface working
// under its new hardware address: the old address is replaced in the network
// configuration files and a udev rule gives the interface its old name.
// Conversion never changes an address, a route or a name server.
package convert

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/openova-io/openova/products/vm-migration/internal/result"
)

// Family is the operating system family of the guest.
type Family string

// Firmware is how the guest boots.
type Firmware string

const (
	Linux   Family   = "linux"
	Windows Family   = "windows"
	BIOS    Firmware = "bios"
	EFI     Firmware = "efi"
)

// The paths of the worker image.
const (
	DefaultWorkDir   = "/work"
	DefaultVirtioWin = "/usr/share/virtio-win/virtio-win.iso"
	UdevRule         = "/etc/udev/rules.d/70-openova-migrated-net.rules"
)

const (
	maxConfigFile = 1 << 20 // larger files are not network configuration
	tailRunes     = 400     // of a tool's error output kept in the error
	waitDelay     = 30 * time.Second
)

// networkDirs are the guest directories whose files may name the old hardware
// address: netplan, ifcfg, ifupdown, NetworkManager and systemd-networkd (its
// .network and .link files match an interface by MACAddress=).
var networkDirs = []string{"/etc/netplan", "/etc/sysconfig/network-scripts", "/etc/network/interfaces.d", "/etc/NetworkManager/system-connections", "/etc/systemd/network"}

const selinuxConfig = "/etc/selinux/config"

// unsupported are the parts of the tools' error output that say the guest's
// operating system cannot be converted, in lower case.
var unsupported = []string{"could not detect", "unable to detect", "unable to convert this guest", "operating systems are not supported", "not supported by libguestfs inspection", "unsupported", "no operating system"}

var (
	ifName     = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,15}$`)
	errNoValue = errors.New("want name=value")
)

// selinuxOn reads the guest's SELinux mode the way libselinux does: the first
// line that starts with SELINUX= and whose value, after spaces and in any case,
// begins with enforcing, permissive or disabled decides; what follows the value
// (a comment) is ignored.
func selinuxOn(config []byte) bool {
	for _, line := range strings.Split(string(config), "\n") {
		v, ok := strings.CutPrefix(line, "SELINUX=")
		if !ok {
			continue
		}
		v = strings.ToLower(strings.TrimLeft(v, " \t\r\v\f"))
		switch {
		case strings.HasPrefix(v, "enforcing"), strings.HasPrefix(v, "permissive"):
			return true
		case strings.HasPrefix(v, "disabled"):
			return false
		}
	}
	return false
}

// NIC is the one network interface of the guest: its hardware address at the
// source, the one of its new port, and the IPv4 settings it keeps.
type NIC struct {
	OldMAC, NewMAC string
	IP, Gateway    netip.Addr
	Prefix         int
	DNS            []netip.Addr
}

// Options are the inputs of one conversion; they mirror the flags of
// vmcopy convert.
type Options struct {
	Disks     []string // device or file paths, the system disk first
	Family    Family
	Firmware  Firmware
	NIC       NIC
	OldIfName string // the name a Linux guest gave the interface; empty writes no udev rule
	WorkDir   string // DefaultWorkDir when empty
	VirtioWin string // DefaultVirtioWin when empty
	Log       io.Writer
	Run       Runner // Exec(Log) when nil
}

// Cmd is one run of a tool.
type Cmd struct {
	Name  string
	Args  []string
	Env   []string // added to the environment of the process
	Stdin string
}

// Runner runs a tool and returns its output.
type Runner func(ctx context.Context, c Cmd) (stdout, stderr []byte, err error)

// Error is a failed conversion with the reason of the result.
type Error struct {
	Reason result.Reason
	Msg    string
}

func (e *Error) Error() string { return e.Msg }

func failed(format string, args ...any) *Error {
	return &Error{Reason: result.ConversionFailed, Msg: fmt.Sprintf(format, args...)}
}

// during names the step in which err happened; the reason of an *Error and the
// cause of any other error (a stopped context) are kept.
func during(step string, err error) error {
	var e *Error
	switch {
	case err == nil:
		return nil
	case errors.As(err, &e):
		return &Error{Reason: e.Reason, Msg: step + ": " + e.Msg}
	default:
		return fmt.Errorf("%s: %w", step, err)
	}
}

// ParseNIC reads <old mac>=<new mac>,ip=<a.b.c.d>,prefix=<n>,gw=<a.b.c.d>
// [,dns=<a.b.c.d>[;<a.b.c.d>]].
func ParseNIC(s string) (NIC, error) {
	parts := strings.Split(s, ",")
	oldMAC, newMAC, ok := strings.Cut(parts[0], "=")
	if !ok {
		return NIC{}, errors.New("want <old mac>=<new mac> first")
	}
	var n NIC
	var err error
	if n.OldMAC, err = parseMAC(oldMAC); err != nil {
		return NIC{}, err
	}
	if n.NewMAC, err = parseMAC(newMAC); err != nil {
		return NIC{}, err
	}
	seen := map[string]bool{}
	for _, p := range parts[1:] {
		k, v, ok := strings.Cut(p, "=")
		switch {
		case !ok || v == "":
			return NIC{}, errNoValue
		case seen[k]:
			return NIC{}, fmt.Errorf("%s is given twice", k)
		}
		seen[k] = true
		switch k {
		case "ip":
			n.IP, err = parseIPv4(k, v)
		case "gw":
			n.Gateway, err = parseIPv4(k, v)
		case "prefix":
			n.Prefix, err = strconv.Atoi(v)
			if err != nil || n.Prefix < 0 || n.Prefix > 32 {
				err = fmt.Errorf("prefix %q is not a number from 0 to 32", v)
			}
		case "dns":
			for _, d := range strings.Split(v, ";") {
				var a netip.Addr
				if a, err = parseIPv4(k, d); err != nil {
					break
				}
				n.DNS = append(n.DNS, a)
			}
		default:
			err = fmt.Errorf("unknown field %q, want ip, prefix, gw or dns", k)
		}
		if err != nil {
			return NIC{}, err
		}
	}
	for _, k := range []string{"ip", "prefix", "gw"} {
		if !seen[k] {
			return NIC{}, fmt.Errorf("%s is required", k)
		}
	}
	return n, nil
}

// ParseOldIfName reads <old mac>=<interface name>.
func ParseOldIfName(s string) (mac, name string, err error) {
	m, name, ok := strings.Cut(s, "=")
	if !ok {
		return "", "", errors.New("want <old mac>=<interface name>")
	}
	if mac, err = parseMAC(m); err != nil {
		return "", "", err
	}
	if !ifName.MatchString(name) || name == "." || name == ".." {
		return "", "", fmt.Errorf("%q is not an interface name of 1 to 15 letters, digits, '_', '.' or '-'", name)
	}
	return mac, name, nil
}

func parseMAC(s string) (string, error) {
	hw, err := net.ParseMAC(s)
	if err != nil || len(hw) != 6 || strings.Count(s, ":") != 5 {
		return "", fmt.Errorf("%q is not a hardware address like 52:54:00:aa:bb:cc", s)
	}
	return hw.String(), nil
}

func parseIPv4(name, s string) (netip.Addr, error) {
	a, err := netip.ParseAddr(s)
	if err != nil || !a.Is4() {
		return netip.Addr{}, fmt.Errorf("%s %q is not an IPv4 address", name, s)
	}
	return a, nil
}

// Check reports the first option that cannot be used.
func (o Options) Check() error {
	seen := map[string]bool{}
	for _, d := range o.Disks {
		if d == "" || seen[d] {
			return fmt.Errorf("the disk %q is empty or given twice", d)
		}
		seen[d] = true
	}
	switch {
	case len(o.Disks) == 0:
		return errors.New("at least one disk is required")
	case o.Family != Linux && o.Family != Windows:
		return fmt.Errorf("the guest family is %q, want linux or windows", o.Family)
	case o.Firmware != BIOS && o.Firmware != EFI:
		return fmt.Errorf("the firmware is %q, want bios or efi", o.Firmware)
	case o.NIC.OldMAC == "" || o.NIC.NewMAC == "" || !o.NIC.IP.Is4() || !o.NIC.Gateway.Is4():
		return errors.New("the network interface needs both hardware addresses, ip and gw")
	case o.OldIfName != "" && o.Family != Linux:
		return errors.New("the old interface name is for a linux guest only")
	case o.OldIfName != "" && (!ifName.MatchString(o.OldIfName) || o.OldIfName == "." || o.OldIfName == ".."):
		return fmt.Errorf("%q is not an interface name", o.OldIfName)
	}
	return nil
}

// Run converts the guest on the disks in place. A tool that fails gives an
// *Error; a stopped context gives an error wrapping the context's error.
func Run(ctx context.Context, o Options) error {
	if err := o.Check(); err != nil {
		return failed("%v", err)
	}
	if o.WorkDir == "" {
		o.WorkDir = DefaultWorkDir
	}
	if o.VirtioWin == "" {
		o.VirtioWin = DefaultVirtioWin
	}
	if o.Log == nil {
		o.Log = io.Discard
	}
	if o.Run == nil {
		o.Run = Exec(o.Log)
	}
	raw, err := o.domainXML()
	if err != nil {
		return err
	}
	desc := filepath.Join(o.WorkDir, "domain.xml")
	if err := os.WriteFile(desc, raw, 0o600); err != nil {
		return failed("write the domain description: %v", err)
	}
	// -i disk is never used: it reads a single-disk guest only.
	args := []string{"-i", "libvirtxml", desc, "--block-driver", "virtio-blk"}
	if o.Family == Windows {
		args = append(args, "--mac", o.staticIP())
	}
	if _, err := o.exec(ctx, Cmd{Name: "virt-v2v-in-place", Args: args, Env: []string{"VIRTIO_WIN=" + o.VirtioWin}}); err != nil {
		return err
	}
	if o.Family == Linux {
		return o.linuxNetwork(ctx)
	}
	return nil
}

// staticIP is the value of --mac that has virt-v2v re-apply the guest's static
// address at its first boot; the guest finds the adapter by its new address.
func (o Options) staticIP() string {
	v := fmt.Sprintf("%s:ip:%s,%s,%d", o.NIC.NewMAC, o.NIC.IP, o.NIC.Gateway, o.NIC.Prefix)
	for _, d := range o.NIC.DNS {
		v += "," + d.String()
	}
	return v
}

type domain struct {
	XMLName xml.Name  `xml:"domain"`
	Type    string    `xml:"type,attr"`
	Name    string    `xml:"name"`
	Memory  unitValue `xml:"memory"`
	VCPU    int       `xml:"vcpu"`
	OS      struct {
		Firmware string `xml:"firmware,attr"`
		Type     struct {
			Arch  string `xml:"arch,attr"`
			Value string `xml:",chardata"`
		} `xml:"type"`
	} `xml:"os"`
	Disks []domainDisk `xml:"devices>disk"`
}

type unitValue struct {
	Unit  string `xml:"unit,attr"`
	Value int    `xml:",chardata"`
}

type domainDisk struct {
	Type   string `xml:"type,attr"`
	Device string `xml:"device,attr"`
	Driver struct {
		Name string `xml:"name,attr"`
		Type string `xml:"type,attr"`
	} `xml:"driver"`
	Source struct {
		Dev  string `xml:"dev,attr,omitempty"`
		File string `xml:"file,attr,omitempty"`
	} `xml:"source"`
	Target struct {
		Dev string `xml:"dev,attr"`
		Bus string `xml:"bus,attr"`
	} `xml:"target"`
}

// domainXML is the libvirt description of the guest: the disks in the order
// given, raw, a block device as type block and a file as type file.
func (o Options) domainXML() ([]byte, error) {
	d := domain{Type: "kvm", Name: "migrated", Memory: unitValue{Unit: "KiB", Value: 1 << 20}, VCPU: 1}
	d.OS.Firmware = string(o.Firmware)
	d.OS.Type.Arch, d.OS.Type.Value = "x86_64", "hvm"
	for i, p := range o.Disks {
		st, err := os.Stat(p)
		if err != nil {
			return nil, failed("disk %d: %v", i, err)
		}
		var dd domainDisk
		if !dd.setSource(p, st.Mode()) {
			return nil, failed("disk %d: %s is neither a block device nor a file", i, p)
		}
		dd.Device, dd.Driver.Name, dd.Driver.Type = "disk", "qemu", "raw"
		dd.Target.Dev, dd.Target.Bus = driveName(i), "virtio"
		d.Disks = append(d.Disks, dd)
	}
	out, err := xml.MarshalIndent(d, "", "  ")
	if err != nil {
		return nil, failed("write the domain description: %v", err)
	}
	return append(out, '\n'), nil
}

// setSource describes the disk at p, of mode m, as a block device or a file; it
// is false for anything else, a character device among them.
func (dd *domainDisk) setSource(p string, m fs.FileMode) bool {
	switch {
	case m&fs.ModeDevice != 0 && m&fs.ModeCharDevice == 0:
		dd.Type, dd.Source.Dev = "block", p
	case m.IsRegular():
		dd.Type, dd.Source.File = "file", p
	default:
		return false
	}
	return true
}

// driveName is the libvirt name of the i-th virtio disk: vda to vdz, then vdaa.
func driveName(i int) string {
	name := ""
	for i++; i > 0; i = (i - 1) / 26 {
		name = string(rune('a'+(i-1)%26)) + name
	}
	return "vd" + name
}

// linuxNetwork copies the network configuration out of the guest, replaces the
// old hardware address in it, and writes the changed files and the udev rule
// back. Nothing is written when nothing changed and no name is kept.
func (o Options) linuxNetwork(ctx context.Context) error {
	dir, err := os.MkdirTemp(o.WorkDir, "guest-")
	if err != nil {
		return failed("make a work directory: %v", err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	// Most guests lack some of the paths, so the guest is asked which it has and
	// only those are copied: a copy that fails then fails the conversion.
	paths := append(append([]string{}, networkDirs...), selinuxConfig)
	var probe strings.Builder
	for _, g := range networkDirs {
		fmt.Fprintf(&probe, "is-dir %s\n", quote(g))
	}
	fmt.Fprintf(&probe, "is-file %s\n", quote(selinuxConfig))
	out, err := o.exec(ctx, o.guestfish(true, probe.String()))
	if err != nil {
		return err
	}
	has := strings.Fields(string(out))
	if len(has) != len(paths) {
		return failed("guestfish: asked which of %d paths the guest has, it answered %q", len(paths), out)
	}
	var read strings.Builder
	for i, g := range paths {
		switch has[i] {
		case "false":
			continue
		case "true":
		default:
			return failed("guestfish: asked whether the guest has %s, it answered %q", g, has[i])
		}
		parent := filepath.Join(dir, filepath.Dir(g))
		if err := os.MkdirAll(parent, 0o700); err != nil {
			return failed("make a work directory: %v", err)
		}
		fmt.Fprintf(&read, "copy-out %s %s\n", quote(g), quote(parent))
	}
	if read.Len() > 0 {
		if _, err := o.exec(ctx, o.guestfish(true, read.String())); err != nil {
			return during("copy the guest's network configuration out", err)
		}
	}
	var write strings.Builder
	for _, g := range networkDirs {
		if err := filepath.WalkDir(filepath.Join(dir, g), func(p string, e fs.DirEntry, err error) error {
			switch {
			case errors.Is(err, fs.ErrNotExist):
				return nil
			case err != nil:
				return err
			case !e.Type().IsRegular():
				return nil
			}
			changed, err := replaceMAC(p, o.NIC.OldMAC, o.NIC.NewMAC)
			if err != nil || !changed {
				return err
			}
			// A line break in a name would end the guestfish command.
			if strings.ContainsFunc(p, unicode.IsControl) {
				return fmt.Errorf("the guest file %q has a control character in its name", p)
			}
			fmt.Fprintf(&write, "upload %s %s\n", quote(p), quote(strings.TrimPrefix(p, dir)))
			say(o.Log, "the old hardware address is replaced in %s\n", strings.TrimPrefix(p, dir))
			return nil
		}); err != nil {
			return failed("replace the hardware address: %v", err)
		}
	}
	if o.OldIfName != "" {
		rule := filepath.Join(dir, "rule")
		// DRIVERS matches the physical interface only, never a VLAN or bridge on it
		// that has the same address.
		line := fmt.Sprintf("SUBSYSTEM==\"net\", ACTION==\"add\", DRIVERS==\"?*\", ATTR{address}==\"%s\", NAME=\"%s\"\n", o.NIC.NewMAC, o.OldIfName)
		if err := os.WriteFile(rule, []byte(line), 0o600); err != nil {
			return failed("write the udev rule: %v", err)
		}
		fmt.Fprintf(&write, "mkdir-p /etc/udev/rules.d\nupload %s %s\nchmod 0644 %s\n", quote(rule), quote(UdevRule), quote(UdevRule))
		// A new file has no SELinux label, so the guest relabels at first boot.
		if raw, err := os.ReadFile(filepath.Clean(filepath.Join(dir, selinuxConfig))); err == nil && selinuxOn(raw) {
			write.WriteString("touch /.autorelabel\n")
		}
	}
	if write.Len() == 0 {
		say(o.Log, "the guest's network configuration names no old hardware address and no interface name is kept\n")
		return nil
	}
	_, err = o.exec(ctx, o.guestfish(false, write.String()))
	return during("write the guest's network configuration", err)
}

// replaceMAC replaces the old hardware address in the file p, in any case; an
// address written in capitals is replaced in capitals.
func replaceMAC(p, oldMAC, newMAC string) (bool, error) {
	info, err := os.Lstat(p)
	if err != nil || info.Size() > maxConfigFile {
		return false, err
	}
	raw, err := os.ReadFile(filepath.Clean(p))
	if err != nil {
		return false, err
	}
	re := regexp.MustCompile("(?i)" + regexp.QuoteMeta(oldMAC))
	out := re.ReplaceAllFunc(raw, func(m []byte) []byte {
		if bytes.Equal(m, bytes.ToUpper(m)) && !bytes.Equal(m, bytes.ToLower(m)) {
			return []byte(strings.ToUpper(newMAC))
		}
		return []byte(newMAC)
	})
	if bytes.Equal(out, raw) {
		return false, nil
	}
	return true, os.WriteFile(p, out, info.Mode().Perm())
}

// quote writes s as a guestfish string in double quotes.
func quote(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}

func (o Options) guestfish(readOnly bool, script string) Cmd {
	args := []string{"--format=raw"}
	if readOnly {
		args = append(args, "--ro")
	}
	for _, d := range o.Disks {
		args = append(args, "-a", d)
	}
	return Cmd{Name: "guestfish", Args: append(args, "-i"), Stdin: script}
}

// exec runs c; a tool that fails gives an *Error with the end of its error
// output, GuestUnsupported when that output says the guest cannot be converted.
func (o Options) exec(ctx context.Context, c Cmd) ([]byte, error) {
	stdout, stderr, err := o.Run(ctx, c)
	if err == nil {
		return stdout, nil
	}
	if ctx.Err() != nil {
		return nil, fmt.Errorf("%s: %w", c.Name, ctx.Err())
	}
	text := strings.TrimSpace(string(stderr))
	reason := result.ConversionFailed
	lower := strings.ToLower(text)
	for _, u := range unsupported {
		if strings.Contains(lower, u) {
			reason = result.GuestUnsupported
			break
		}
	}
	if r := []rune(text); len(r) > tailRunes {
		text = string(r[len(r)-tailRunes:])
	}
	return nil, &Error{Reason: reason, Msg: fmt.Sprintf("%s: %v: %s", c.Name, err, text)}
}

// Exec runs the tools as processes; their output is also written to log.
func Exec(log io.Writer) Runner {
	return func(ctx context.Context, c Cmd) ([]byte, []byte, error) {
		// #nosec G204 -- the program is one of the conversion tools; the arguments are an argument vector, never a shell line
		cmd := exec.CommandContext(ctx, c.Name, c.Args...)
		cmd.Env = append(os.Environ(), c.Env...)
		cmd.Stdin = strings.NewReader(c.Stdin)
		var stdout, stderr bytes.Buffer
		cmd.Stdout = io.MultiWriter(&stdout, log)
		cmd.Stderr = io.MultiWriter(&stderr, log)
		// A child the tool started (the appliance) may keep the output open after
		// the tool is killed; Wait gives up on it after this delay.
		cmd.WaitDelay = waitDelay
		err := cmd.Run()
		return stdout.Bytes(), stderr.Bytes(), err
	}
}

func say(w io.Writer, format string, args ...any) {
	_, _ = fmt.Fprintf(w, format, args...)
}
