package firstboot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/etcdsnapshotkey"
)

const (
	diskA    = "/dev/disk/by-id/nvme-A"
	diskB    = "/dev/disk/by-id/scsi-B"
	oldMenu  = "menuentry 'system' {\n  linux /vmlinuz-6.6.0-test root=UUID=aa ro console=tty0\n  initrd /initramfs-6.6.0-test.img\n}\n"
	testMenu = "/boot/grub2/grub.cfg"
)

// standIn is a machine in a folder. It answers the commands the way a machine
// would: a partition table shows partitions, a mount shows a mount.
type standIn struct {
	t       *testing.T
	root    string
	store   string // the contents of the file systems that are not mounted
	m       *machine
	cmds    []string
	stopAt  int // the command from which on every command fails; -1: none
	broken  map[string]bool
	failing string          // every command that begins with it fails; "": none
	zeroed  map[string]bool // disks whose table is gone and still in the kernel
	units   map[string]bool // running
	enabled map[string]bool
	missing map[string]bool // kernel modules
	noClock bool
	rules   string
	routes  string
	filters []string // of the traffic control on the card eth0
	badMenu bool
	boots   int
	formats []string
	after   func(line string) // looks at every command and every step of zeros that has run; nil: nobody
	held    map[string]bool   // disks that a run has for itself alone
}

// exitCode is the error of a command that ended with it.
type exitCode int

func (c exitCode) Error() string { return fmt.Sprintf("exit status %d", int(c)) }
func (c exitCode) ExitCode() int { return int(c) }

func (s *standIn) put(p, data string) { put(s.t, s.root, p, data) }

func (s *standIn) read(p string) string {
	data, _ := os.ReadFile(filepath.Join(s.root, p)) // #nosec G304 -- the test's own folder
	return string(data)
}

func (s *standIn) must(err error) {
	s.t.Helper()
	if err != nil {
		s.t.Fatal(err)
	}
}

// unreadable makes a file one that nobody can read: a link to itself. A mode
// of 0 stops an ordinary user only, and the program runs as root, as the
// tests do where they run in a container.
func (s *standIn) unreadable(p string) {
	s.t.Helper()
	full := filepath.Join(s.root, p)
	s.must(os.Remove(full))
	s.must(os.Symlink(filepath.Base(full), full))
}

func (s *standIn) addDisk(name, kernel, dev string, gibs int64) {
	s.must(os.MkdirAll(filepath.Join(s.root, "/dev/disk/by-id"), 0o750))
	s.put("/dev/"+kernel, "")
	s.must(os.Truncate(filepath.Join(s.root, "/dev", kernel), gibs*gib))
	s.must(os.Symlink("../../"+kernel, filepath.Join(s.root, name)))
	s.put("/sys/class/block/"+kernel+"/size", fmt.Sprint(gibs*gib/512))
	s.put("/sys/class/block/"+kernel+"/dev", dev+":0")
	s.put("/sys/class/block/"+kernel+"/ro", "0")
	s.put("/sys/class/block/"+kernel+"/wwid", "eui."+kernel+"\n")
	s.must(os.MkdirAll(filepath.Join(s.root, "/sys/class/block", kernel, "holders"), 0o750))
}

func newStandIn(t *testing.T) *standIn {
	t.Helper()
	s := &standIn{t: t, root: t.TempDir(),
		routes: "default via 192.0.2.1 dev eth0 proto static\n192.0.2.0/24 dev eth0 proto kernel scope link src 192.0.2.10\nlocal 127.0.0.0/8 dev lo table local proto kernel\n",
		store:  t.TempDir(), stopAt: -1, broken: map[string]bool{}, zeroed: map[string]bool{}, held: map[string]bool{},
		units: map[string]bool{"NetworkManager": true}, enabled: map[string]bool{}, missing: map[string]bool{}}
	s.put("/proc/cmdline", "BOOT_IMAGE=/vmlinuz-6.6.0-test root=UUID=aa ro console=tty0\n")
	s.put("/proc/sys/kernel/osrelease", "6.6.0-test\n")
	s.put("/proc/sys/kernel/random/boot_id", "boot-0\n")
	s.put("/proc/self/mountinfo", "1 0 8:1 / / rw - ext4 /dev/sdz1 rw\n")
	s.put("/proc/swaps", "Filename Type Size Used Priority\n")
	s.put("/proc/meminfo", "MemTotal:       263000000 kB\n")
	s.put("/proc/net/tcp", "  sl  local_address rem_address   st\n   0: 00000000:0016 00000000:0000 0A\n")
	s.put("/proc/net/tcp6", "  sl  local_address rem_address   st\n")
	s.put("/sys/fs/cgroup/cgroup.controllers", "cpuset cpu io memory hugetlb pids\n")
	s.put("/etc/resolv.conf", "search example.test\nnameserver 192.0.2.53\n")
	s.put("/etc/fstab", "UUID=aa / ext4 defaults 1 1\n/dev/sdz2 none swap defaults 0 0\n")
	s.put("/etc/sysctl.conf", "net.ipv4.ip_forward=0\nkernel.sysrq=0\n")
	s.put("/etc/default/grub", "GRUB_TIMEOUT=5\nGRUB_CMDLINE_LINUX=\"console=tty0\"\n")
	s.put(testMenu, oldMenu)
	s.put("/boot/vmlinuz-6.6.0-test", "kernel")
	s.put("/boot/initramfs-6.6.0-test.img", "initrd")
	s.put("/etc/hosts", "127.0.0.1 localhost\n")
	s.put("/etc/machine-id", "0123456789abcdef\n")
	s.put("/usr/local/bin/sovereign-ops", "the program")
	s.must(os.MkdirAll(filepath.Join(s.root, "/sys/class/net/eth0"), 0o750))
	s.must(os.MkdirAll(filepath.Join(s.root, "/sys/class/net/lxcbr0"), 0o750))
	for _, d := range []string{"/var/lib", "/opt", "/usr/bin", "/etc/NetworkManager/conf.d", "/etc/sysctl.d", "/etc/modules-load.d", wants, timerWants, "/root/.config", "/root/.cache", "/root/.local/share", "/etc/systemd/resolved.conf.d", "/var/log"} {
		s.must(os.MkdirAll(filepath.Join(s.root, d), 0o750))
	}
	for _, p := range append([]string{"grub2-mkconfig", "iptables-save", "blkid"}, neededPrograms...) {
		s.must(os.WriteFile(filepath.Join(s.root, "/usr/bin", p), nil, 0o700)) // #nosec G306 -- a program has to be one that can run
	}
	s.addDisk(diskA, "nvme0n1", "259", 1000)
	s.addDisk(diskB, "sdb", "8", 2000)
	s.m = &machine{root: s.root, r: s, log: io.Discard, arch: "arm64", pageSize: 4096, cpus: 64,
		addrs:    func() ([]netip.Addr, error) { return []netip.Addr{netip.MustParseAddr("192.0.2.10")}, nil },
		hostname: func() (string, error) { return "one-server", nil },
		free:     func(string) (int64, error) { return 100 * gib, nil },
		answers:  func(context.Context, string) error { return nil },
		kill:     func(int) error { return nil },
		sleep:    func(context.Context, time.Duration) error { return nil },
		fill:     600 * gib,
		hold:     s.hold,
		zeros:    zerosOfSparse,
		uuid:     func() (string, error) { return fmt.Sprintf("uuid-%d", time.Now().UnixNano()), nil }}
	return s
}

func testPlan(disks ...string) machinePlan {
	return machinePlan{Architecture: "arm64", NodeIP: "192.0.2.10", ClusterCIDR: "10.42.0.0/16", ServiceCIDR: "10.96.0.0/16", Disks: disks,
		Minimum: machineMinimum{CPUs: 16, MemoryMiB: 65536, RootGiB: 40, DisksGiB: 500}}
}

func (s *standIn) Start(Cmd) error { return errors.New("nothing of the preparation outlives it") }

func (s *standIn) Run(ctx context.Context, c Cmd) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err // as a command that is not started any more
	}
	args := slices.Clone(c.Args)
	for i := range args {
		args[i] = strings.TrimPrefix(args[i], s.root)
	}
	line := strings.TrimSpace(c.Name + " " + strings.Join(args, " "))
	s.cmds = append(s.cmds, line)
	if s.stopAt >= 0 && len(s.cmds) > s.stopAt {
		return nil, errors.New("the run broke off")
	}
	if s.broken[line] || (s.failing != "" && strings.HasPrefix(line, s.failing)) {
		return nil, errors.New("exit status 32")
	}
	if s.after != nil {
		defer s.after(line)
	}
	no := errors.New("exit status 1")
	last := ""
	if len(args) > 0 {
		last = args[len(args)-1]
	}
	switch c.Name {
	case "modprobe":
		if args[0] == "-n" && s.missing[last] {
			return nil, no
		}
	case "systemctl":
		switch args[0] {
		case "is-active":
			if !s.units[last] {
				return nil, no
			}
		case "is-enabled":
			if !s.enabled[last] {
				return nil, no
			}
		case "stop":
			s.units[last] = false
		case "disable":
			s.must(os.RemoveAll(filepath.Join(s.root, wants, last+".service")))
			s.must(os.RemoveAll(filepath.Join(s.root, timerWants, last)))
		}
	case "timedatectl":
		if s.noClock {
			return []byte("no\n"), nil
		}
		return []byte("yes\n"), nil
	case "swapoff":
		s.put("/proc/swaps", "Filename Type Size Used Priority\n")
	case "swapon":
		s.put("/proc/swaps", "Filename Type Size Used Priority\n/dev/sdz2 partition 1 0 -1\n")
	case "sfdisk":
		return nil, s.sfdisk(last, string(c.Stdin))
	case "mkfs.ext4":
		s.formats = append(s.formats, last)
		if on := s.mountOf(last); on != "" {
			s.t.Errorf("%s was formatted while mounted at %s", last, on)
		}
		s.mkfs(filepath.Base(last), args[5])
	case "mount":
		id := ""
		if len(args) > 1 {
			id = strings.TrimPrefix(args[len(args)-2], "UUID=")
		}
		return nil, s.mount(id, last)
	case "umount":
		return nil, s.umount(last)
	case zeroStep:
		s.discard(args)
	case "blockdev":
		if s.held[s.kernel(last)] {
			return nil, no
		}
		if kernel := s.kernel(last); s.zeroed[kernel] {
			for _, p := range s.m.partitions(kernel) {
				s.must(os.RemoveAll(filepath.Join(s.root, "/sys/class/block", kernel, p)))
				s.must(os.RemoveAll(filepath.Join(s.root, "/sys/class/block", p)))
				s.must(os.Remove(filepath.Join(s.root, "/dev", p)))
			}
		}
	case "blkid":
		return s.blkid("/sys/class/block/" + filepath.Base(last))
	case "grub2-mkconfig":
		word := ""
		for _, l := range strings.Split(s.read("/etc/default/grub"), "\n") {
			// As a shell reads it: a remark is none of the value, quotes are taken off.
			if v, ok := strings.CutPrefix(strings.TrimSpace(l), "GRUB_CMDLINE_LINUX="); ok {
				v, _, _ = strings.Cut(v, " #")
				word = strings.Trim(v, `"'`)
			}
		}
		text := strings.Replace(oldMenu, "console=tty0", word, 1)
		if s.badMenu {
			text = strings.Replace(text, "root=UUID=aa", "root=UUID=other", 1)
		}
		s.put(last, text)
	case "tc":
		if args[1] == "show" && slices.Contains(args, "eth0") && last == "ingress" {
			return []byte(strings.Join(s.filters, "\n")), nil
		}
		if args[1] == "del" {
			s.filters = slices.DeleteFunc(s.filters, func(l string) bool { return strings.Contains(l, " pref "+last+" ") })
		}
	case "ip":
		if args[0] == "-4" {
			return []byte(s.routes), nil
		}
		s.must(os.RemoveAll(filepath.Join(s.root, "/sys/class/net", last)))
	case "iptables-save":
		return []byte(s.rules), nil
	case "iptables-restore":
		s.rules = string(c.Stdin)
	case "sh", "bash", "dash", "env":
		s.t.Errorf("a shell was run: %s", line)
	default:
		if strings.Contains(c.Name, "/") {
			s.t.Errorf("a program by its path was run: %s", line)
		}
	}
	return nil, nil
}

// blkid tells what is on a disk or a partition: a file system by its identifier,
// a partition table by its own, and whatever else a test wrote down there.
func (s *standIn) blkid(sys string) ([]byte, error) {
	other := s.read(sys + "/other")
	if other == "two things" {
		return nil, exitCode(8)
	}
	if id := s.read(sys + "/fsuuid"); id != "" && other == "" {
		other += "UUID=" + id + "\nTYPE=ext4\n"
	}
	if id := s.read(sys + "/ptuuid"); id != "" {
		other += "PTUUID=" + id + "\nPTTYPE=gpt\n"
	}
	if s.m.exists(sys + "/partition") {
		other += "PART_ENTRY_SCHEME=gpt\nPART_ENTRY_UUID=x\n"
	}
	if other == "" || !s.m.exists("/dev/"+filepath.Base(sys)) {
		return nil, exitCode(2)
	}
	return []byte("DEVNAME=/dev/x\n" + other), nil
}

// discard writes zeros to the disk, or to the part of it that is named. The
// kernel shows the partitions until it reads the table again.
func (s *standIn) discard(args []string) {
	kernel := s.kernel(args[len(args)-1])
	f, err := os.OpenFile(filepath.Join(s.root, "/dev", kernel), os.O_RDWR, 0) // #nosec G304 -- the test's own folder
	s.must(err)
	defer func() { _ = f.Close() }()
	st, err := f.Stat()
	s.must(err)
	value := func(name string, or int64) int64 {
		i := slices.Index(args, name)
		if i < 0 {
			return or
		}
		n, err := strconv.ParseInt(args[i+1], 10, 64)
		s.must(err)
		return n
	}
	at := value("--offset", 0)
	length := value("--length", st.Size()-at)
	s.must(unix.Fallocate(int(f.Fd()), unix.FALLOC_FL_PUNCH_HOLE|unix.FALLOC_FL_KEEP_SIZE, at, length)) // #nosec G115 -- a file descriptor is a small number
	for _, p := range s.m.partitions(kernel) {
		start, err := strconv.ParseInt(s.read("/sys/class/block/"+p+"/start"), 10, 64)
		s.must(err)
		if start *= 512; start >= at && start < at+length {
			_ = os.Remove(filepath.Join(s.root, "/sys/class/block", p, "fsuuid"))
			s.blank(p)
		}
	}
	if at == 0 {
		s.zeroed[kernel] = true
		_ = os.Remove(filepath.Join(s.root, "/sys/class/block", kernel, "ptuuid"))
	}
}

// zeroStep is how the stand-in writes a step of zeros down among its commands.
const zeroStep = "zeros"

// standInDisk is a disk of the stand-in that a run has for itself alone.
type standInDisk struct {
	s              *standIn
	device, kernel string
	dev            string
}

// hold refuses a disk that is mounted, or a partition of which is, as O_EXCL does.
func (s *standIn) hold(device string) (heldDisk, error) {
	kernel := filepath.Base(device)
	if s.held[kernel] || s.m.diskUsed(kernel) != "" {
		return nil, unix.EBUSY
	}
	s.held[kernel] = true
	return standInDisk{s, device, kernel, s.read("/sys/class/block/" + kernel + "/dev")}, nil
}

func (h standInDisk) number() (string, error) { return h.dev, nil }

func (h standInDisk) zero(at, length int64) error {
	_, err := h.s.Run(context.Background(), Cmd{Name: zeroStep, Args: []string{"--offset", fmt.Sprint(at), "--length", fmt.Sprint(length), h.device}})
	return err
}

func (h standInDisk) Close() error {
	delete(h.s.held, h.kernel)
	return nil
}

// zerosOfSparse is zeros for a disk of the stand-in, a sparse file. Where the
// file system knows of no data at a place, the place reads as zeros and is not
// read: a look at a disk is 192 MiB, and the suite looks thousands of times.
// Every other place, and one behind the end of the disk, is read by zeros.
func zerosOfSparse(p string, places []int64) (bool, error) {
	f, err := os.Open(p) // #nosec G304 -- a disk of the stand-in
	if err != nil {
		return false, err
	}
	defer func() { _ = f.Close() }()
	st, err := f.Stat()
	if err != nil {
		return false, err
	}
	var read []int64
	for _, at := range places {
		if at >= 0 && at+mib <= st.Size() {
			data, err := unix.Seek(int(f.Fd()), at, unix.SEEK_DATA) // #nosec G115 -- a file descriptor is a small number
			if errors.Is(err, unix.ENXIO) || err == nil && data >= at+mib {
				continue // no data from here to the end, or only behind this place
			}
		}
		read = append(read, at)
	}
	return zeros(p, read)
}

// The short cut of the stand-in answers as the read of the whole does.
func TestZerosOfSparseIsZeros(t *testing.T) {
	s := newStandIn(t)
	p, size := filepath.Join(s.root, "/dev/nvme0n1"), 1000*gib
	places := []int64{-mib, 0, mib, 500 * gib, size - mib}
	same := func(name string, places []int64, want bool, fails bool) {
		t.Helper()
		a, errA := zeros(p, places)
		b, errB := zerosOfSparse(p, places)
		if a != want || b != want || (errA != nil) != fails || (errB != nil) != fails {
			t.Errorf("%s: the read says %v (%v), the short cut %v (%v); want %v", name, a, errA, b, errB, want)
		}
	}
	same("an empty disk", places, true, false)
	same("behind the end", []int64{size - mib + 1}, false, true)
	s.write("nvme0n1", 2*mib, []byte{1})
	same("data beside the places", places, true, false)
	s.write("nvme0n1", 500*gib, []byte{0})
	same("a written zero", places, true, false)
	s.write("nvme0n1", size-1, []byte{1})
	same("the last byte", places, false, false)
	same("the last byte is not asked for", places[:4], true, false)
}

// blank makes a partition read as zeros.
func (s *standIn) blank(kernel string) {
	n, err := strconv.ParseInt(s.read("/sys/class/block/"+kernel+"/size"), 10, 64)
	s.must(err)
	s.put("/dev/"+kernel, "")
	s.must(os.Truncate(filepath.Join(s.root, "/dev", kernel), n*512))
}

// mkfs makes the file system id, with the superblock of one never mounted.
func (s *standIn) mkfs(kernel, id string) {
	s.must(os.RemoveAll(filepath.Join(s.store, id)))
	s.must(os.MkdirAll(filepath.Join(s.store, id), 0o750))
	s.put("/sys/class/block/"+kernel+"/fsuuid", id)
	s.blank(kernel)
	s.write(kernel, 1024+0x38, []byte{0x53, 0xEF})
}

// used counts a mount in the superblock, as the kernel does.
func (s *standIn) used(kernel string) { s.write(kernel, 1024+0x34, []byte{1}) }

func (s *standIn) write(kernel string, at int64, data []byte) {
	f, err := os.OpenFile(filepath.Join(s.root, "/dev", kernel), os.O_WRONLY, 0) // #nosec G304 -- the test's own folder
	s.must(err)
	_, err = f.WriteAt(data, at)
	s.must(err)
	s.must(f.Close())
}

func (s *standIn) kernel(name string) string {
	real, err := filepath.EvalSymlinks(filepath.Join(s.root, name))
	s.must(err)
	return filepath.Base(real)
}

func (s *standIn) sfdisk(name, table string) error {
	kernel := s.kernel(name)
	f, err := os.OpenFile(filepath.Join(s.root, "/dev", kernel), os.O_WRONLY, 0) // #nosec G304 -- the test's own folder
	s.must(err)
	_, err = f.WriteAt([]byte("EFI PART"), 512)
	s.must(err)
	s.must(f.Close())
	s.zeroed[kernel] = false
	st, err := os.Stat(filepath.Join(s.root, "/dev", kernel))
	s.must(err)
	n, start := 0, int64(1)<<20
	for _, l := range strings.Split(table, "\n") {
		if id, ok := strings.CutPrefix(l, "label-id: "); ok {
			s.put("/sys/class/block/"+kernel+"/ptuuid", strings.ToUpper(id))
		}
		if _, label, ok := strings.Cut(l, "name="); ok {
			n++
			p := partitionName(kernel, n)
			s.put("/sys/class/block/"+kernel+"/"+p+"/partition", fmt.Sprint(n))
			s.put("/sys/class/block/"+p+"/partition", fmt.Sprint(n))
			s.put("/sys/class/block/"+p+"/start", fmt.Sprint(start/512))
			size := st.Size() - start - mib // the second table lies at the end
			var gibs int64
			if _, err := fmt.Sscanf(l, "size=%dGiB", &gibs); err == nil {
				size = gibs * gib
			}
			s.put("/sys/class/block/"+p+"/size", fmt.Sprint(size/512))
			s.blank(p)
			start += size
			s.put("/sys/class/block/"+p+"/uevent", "PARTN=1\nPARTNAME="+label+"\n")
			s.put("/sys/class/block/"+p+"/dev", s.read("/sys/class/block/"+kernel+"/dev")+fmt.Sprint(n))
		}
	}
	return nil
}

func (s *standIn) mountOf(dev string) string {
	list, err := s.m.mounts()
	s.must(err)
	for _, x := range list {
		if x.source == dev {
			return x.point
		}
	}
	return ""
}

// mount mounts the file system id, or without one what fstab says.
func (s *standIn) mount(id, point string) error {
	for _, l := range strings.Split(s.read("/etc/fstab"), "\n") {
		w := strings.Fields(l)
		if id == "" && len(w) > 1 && w[1] == point {
			id = strings.TrimPrefix(w[0], "UUID=")
		}
	}
	if id != "" {
		list, _ := filepath.Glob(filepath.Join(s.root, "/sys/class/block/*/fsuuid"))
		for _, f := range list {
			kernel := filepath.Base(filepath.Dir(f))
			if s.read("/sys/class/block/"+kernel+"/fsuuid") == id {
				s.used(kernel)
				s.must(os.Remove(filepath.Join(s.root, point)))
				s.must(os.Rename(filepath.Join(s.store, id), filepath.Join(s.root, point)))
				s.addMount(s.read("/sys/class/block/"+kernel+"/dev"), point, "/dev/"+kernel)
				return nil
			}
		}
	}
	return errors.New("exit status 32")
}

func (s *standIn) addMount(dev, point, source string) {
	s.put("/proc/self/mountinfo", s.read("/proc/self/mountinfo")+fmt.Sprintf("9 1 %s / %s rw - ext4 %s rw\n", dev, point, source))
}

func (s *standIn) umount(point string) error {
	var keep []string
	found := false
	for _, l := range strings.SplitAfter(s.read("/proc/self/mountinfo"), "\n") {
		w := strings.Fields(l)
		if len(w) > 8 && w[4] == point {
			found = true
			if id := s.read("/sys/class/block/" + strings.TrimPrefix(w[8], "/dev/") + "/fsuuid"); id != "" && slices.Contains(dataDirs, point) {
				s.must(os.Rename(filepath.Join(s.root, point), filepath.Join(s.store, id)))
				s.must(os.Mkdir(filepath.Join(s.root, point), 0o750))
			}
			continue
		}
		keep = append(keep, l)
	}
	if !found {
		return errors.New("not mounted")
	}
	s.put("/proc/self/mountinfo", strings.Join(keep, ""))
	return nil
}

// restart starts the machine again from its boot menu.
func (s *standIn) restart() {
	for _, d := range dataDirs {
		_ = s.umount(d)
	}
	s.boots++
	s.put("/proc/sys/kernel/random/boot_id", fmt.Sprintf("boot-%d\n", s.boots))
	entry, err := s.m.defaultEntry(testMenu, s.read(testMenu))
	s.must(err)
	for _, l := range entry.lines {
		if line, ok := strings.CutPrefix(l, "linux "); ok {
			s.put("/proc/cmdline", "BOOT_IMAGE="+line+"\n")
		}
	}
	if strings.Contains(s.read("/proc/cmdline"), kernelWord) {
		s.put("/sys/fs/cgroup/cgroup.controllers", "cpuset cpu io memory hugetlb pids\n")
	}
	for _, d := range dataDirs {
		if strings.Contains(s.read("/etc/fstab"), " "+d+" ") {
			s.must(s.mount("", d))
		}
	}
}

// versionOne makes it a machine with control groups version 1.
func (s *standIn) versionOne() {
	s.must(os.Remove(filepath.Join(s.root, "/sys/fs/cgroup/cgroup.controllers")))
}

// state is everything on the machine but what the kernel shows by itself.
func (s *standIn) state(skip ...string) map[string]string {
	out := map[string]string{}
	s.must(filepath.WalkDir(s.root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel := strings.TrimPrefix(p, s.root)
		if slices.Contains(skip, rel) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		what := info.Mode().String()
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			link, err := os.Readlink(p)
			s.must(err)
			what += link
		case info.Size() > gib:
			// Nothing was written to a sparse file that holds no blocks.
			what += fmt.Sprintf("disk blocks=%d", info.Sys().(*syscall.Stat_t).Blocks)
		case !d.IsDir():
			what += s.read(rel)
		}
		out[rel] = what
		return nil
	}))
	return out
}

func diff(a, b map[string]string) []string {
	var out []string
	for k, v := range a {
		if b[k] != v {
			out = append(out, fmt.Sprintf("%s: %q, was %q", k, b[k], v))
		}
	}
	for k := range b {
		if _, ok := a[k]; !ok {
			out = append(out, k+": new")
		}
	}
	slices.Sort(out)
	return out
}

// homeOfTheFirstBoot is what its kubectl and its helm keep for root, beside
// helm's list.
var homeOfTheFirstBoot = []string{"/root/.kube/cache/discovery/127.0.0.1_6443/v1/serverresources.json", "/root/.kube/cache/http/0123abcd",
	"/root/.cache/helm/repository/cilium-index.yaml", "/root/.cache/helm/repository/cilium-charts.txt", "/root/.cache/helm/repository/cilium-1.20.4.tgz"}

// ownEntry is the first boot's entry of helm's list, as helm writes it.
const ownEntry = `- caFile: ""
  certFile: ""
  insecure_skip_tls_verify: false
  keyFile: ""
  name: cilium
  pass_credentials_all: false
  password: ""
  url: https://helm.cilium.io/
  username: ""
`

func helmList(entries ...string) string {
	return "apiVersion: \"\"\ngenerated: \"0001-01-01T00:00:00Z\"\nrepositories:\n" + strings.Join(entries, "")
}

// wants is the folder in which systemd keeps what it starts with the machine.
const wants = "/etc/systemd/system/multi-user.target.wants"

// timerWants is the same for its timers.
const timerWants = "/etc/systemd/system/timers.target.wants"

// install leaves on the machine what the first boot and a cluster leave.
func (s *standIn) install() {
	s.must(os.MkdirAll(filepath.Join(s.root, wants), 0o750))
	_ = os.Remove(filepath.Join(s.root, wants, "k3s.service"))
	s.must(os.Symlink("/etc/systemd/system/k3s.service", filepath.Join(s.root, wants, "k3s.service")))
	for _, p := range []string{"/usr/local/bin/k3s", "/usr/local/bin/kubectl", "/usr/local/bin/helm", "/usr/local/bin/k3s-killall.sh", "/usr/local/bin/k3s-uninstall.sh",
		"/etc/systemd/system/k3s.service", "/etc/rancher/k3s/k3s.yaml", "/etc/node-content/version", "/opt/cni/bin/cilium-cni", "/etc/cni/net.d/05-cilium.conflist",
		rancherDir + "/k3s/server/db/state", kubeletDir + "/pods/one/file", volumesDir + "/pvc-one/data", catalystDir + "/variables.env", doneDir + "/complete",
		"/var/log/pods/one/0.log", machineBootLog, "/etc/sysctl.d/99-zzz-override_cilium.conf", "/etc/systemd/resolved.conf.d/90-no-stub.conf"} {
		s.put(p, "of the cluster")
	}
	for _, p := range homeOfTheFirstBoot {
		s.put(p, "of the first boot")
	}
	for _, p := range etcdsnapshotkey.Placed {
		s.put(p, "of the timer")
	}
	link := filepath.Join(s.root, timerWants, etcdsnapshotkey.TimerUnit)
	_ = os.Remove(link)
	s.must(os.Symlink("/etc/systemd/system/"+etcdsnapshotkey.TimerUnit, link))
	s.put("/root/.config/helm/repositories.lock", "")
	s.put("/root/.config/helm/repositories.yaml", helmList(ownEntry))
	s.put("/etc/resolv.conf", "nameserver 192.0.2.53\n")
	s.units["k3s"] = true
	s.rules = "*filter\n:INPUT ACCEPT\n:CILIUM_INPUT -\n-A INPUT -j CILIUM_INPUT\n-A INPUT -j OWNER\nCOMMIT\n"
	for _, n := range []string{"cilium_host", "lxc_health", "lxc0123456789ab"} {
		s.must(os.MkdirAll(filepath.Join(s.root, "/sys/class/net", n), 0o750))
	}
	s.addMount("259:3", kubeletDir+"/pods/one/volumes/pvc-one", "/dev/bound")
}

func (s *standIn) ready(p machinePlan) {
	s.t.Helper()
	out, err := s.m.prepare(context.Background(), p)
	if err != nil || !strings.HasPrefix(out[len(out)-1], machineReady) {
		s.t.Fatalf("prepare: %v, %v", out, err)
	}
}

func TestEveryUnfitStateIsRefusedAndNothingChanges(t *testing.T) {
	with := func(f func(*machinePlan)) func(*standIn, *machinePlan) {
		return func(_ *standIn, p *machinePlan) { f(p) }
	}
	cases := map[string]struct {
		check, reason string
		make          func(*standIn, *machinePlan)
	}{
		"another architecture":      {"architecture", "chosen for amd64", with(func(p *machinePlan) { p.Architecture = "amd64" })},
		"no content for it":         {"architecture", "no content", func(s *standIn, _ *machinePlan) { s.m.arch = "riscv64" }},
		"large memory pages":        {"architecture", "4096", func(s *standIn, _ *machinePlan) { s.m.pageSize = 65536 }},
		"controller switched off":   {"control-groups", "switches off", func(s *standIn, _ *machinePlan) { s.put("/proc/cmdline", "root=UUID=aa cgroup_disable=memory") }},
		"controller missing":        {"control-groups", "does not offer", func(s *standIn, _ *machinePlan) { s.put("/sys/fs/cgroup/cgroup.controllers", "cpu io memory pids") }},
		"version 1, no menu":        {"control-groups", "version 2", func(s *standIn, _ *machinePlan) { s.versionOne(); s.put(testMenu, "") }},
		"version 1, menu elsewhere": {"control-groups", "blscfg", func(s *standIn, _ *machinePlan) { s.versionOne(); s.put(testMenu, "blscfg\n") }},
		"version 1, two menus":      {"control-groups", "2 menus", func(s *standIn, _ *machinePlan) { s.versionOne(); s.put("/boot/efi/EFI/x/grub.cfg", oldMenu) }},
		"kernel module missing":     {"kernel-modules", "does not have", func(s *standIn, _ *machinePlan) { s.missing["xt_TPROXY"] = true }},
		"SELinux enforcing":         {"security-module", "no policy", func(s *standIn, _ *machinePlan) { s.put("/sys/fs/selinux/enforce", "1") }},
		"SELinux after a restart": {"security-module", "no policy", func(s *standIn, _ *machinePlan) {
			s.put("/sys/fs/selinux/enforce", "0")
			s.put("/etc/selinux/config", "SELINUX=enforcing\n")
		}},
		"firewall running":         {"firewall", "removes the rules", func(s *standIn, _ *machinePlan) { s.units["firewalld"] = true }},
		"firewall after a restart": {"firewall", "removes the rules", func(s *standIn, _ *machinePlan) { s.enabled["ufw"] = true }},
		"program missing":          {"programs", "lacks programs", func(s *standIn, _ *machinePlan) { s.must(os.Remove(filepath.Join(s.root, "/usr/bin/jq"))) }},
		"clock not kept":           {"time", "clock", func(s *standIn, _ *machinePlan) { s.noClock = true }},
		"no name for a node": {"host-name", "name of a node", func(s *standIn, _ *machinePlan) {
			s.m.hostname = func() (string, error) { return "localhost.localdomain", nil }
		}},
		"address elsewhere":      {"address", "no network card", with(func(p *machinePlan) { p.NodeIP = "192.0.2.99" })},
		"address in the cluster": {"address", "inside a network", with(func(p *machinePlan) { p.ClusterCIDR = "192.0.2.0/24" })},
		"no name server":         {"name-servers", "no name server", func(s *standIn, _ *machinePlan) { s.put("/etc/resolv.conf", "nameserver 127.0.0.1\n") }},
		"name server silent": {"name-servers", "does not answer", func(s *standIn, _ *machinePlan) {
			s.m.answers = func(context.Context, string) error { return errors.New("timeout") }
		}},
		"name server in the cluster":  {"name-servers", "inside a network", with(func(p *machinePlan) { p.NameServers = []string{"10.42.0.10"} })},
		"few processors":              {"room", "needs 128", with(func(p *machinePlan) { p.Minimum.CPUs = 128 })},
		"little memory":               {"room", "needs 999999 MiB", with(func(p *machinePlan) { p.Minimum.MemoryMiB = 999999 })},
		"little room":                 {"room", "needs 40 GiB", func(s *standIn, _ *machinePlan) { s.m.free = func(string) (int64, error) { return gib, nil } }},
		"port taken":                  {"ports", "another program listens", func(s *standIn, _ *machinePlan) { s.put("/proc/net/tcp6", "0: 0:01BB 0:0 0A\n") }},
		"another cluster":             {"earlier-cluster", "did not make", func(s *standIn, _ *machinePlan) { s.put("/etc/kubernetes/admin.conf", "x") }},
		"disk by its changing name":   {"disk", "after a restart", with(func(p *machinePlan) { p.Disks = []string{"/dev/sdb"} })},
		"disk path that leaves":       {"disk", "after a restart", with(func(p *machinePlan) { p.Disks = []string{"/dev/disk/by-id/../../sdb"} })},
		"disk not there":              {"disk", "does not have it", with(func(p *machinePlan) { p.Disks = []string{"/dev/disk/by-id/nvme-C"} })},
		"disk named twice":            {"disk", "twice", with(func(p *machinePlan) { p.Disks = []string{diskA, diskA} })},
		"a partition":                 {"disk", "whole disk", func(s *standIn, _ *machinePlan) { s.put("/sys/class/block/nvme0n1/partition", "1") }},
		"disk read-only":              {"disk", "only be read", func(s *standIn, _ *machinePlan) { s.put("/sys/class/block/nvme0n1/ro", "1") }},
		"disk mounted":                {"disk", "mounted at /data", func(s *standIn, _ *machinePlan) { s.addMount("259:0", "/data", "/dev/nvme0n1") }},
		"disk under another device":   {"disk", "built on it", func(s *standIn, _ *machinePlan) { s.put("/sys/class/block/nvme0n1/holders/md0", "") }},
		"disk is swap":                {"disk", "swap", func(s *standIn, _ *machinePlan) { s.put("/proc/swaps", "Filename\n/dev/nvme0n1 partition\n") }},
		"disk with partitions":        {"disk", "has partitions", func(s *standIn, _ *machinePlan) { s.put("/sys/class/block/nvme0n1/nvme0n1p1/partition", "1") }},
		"disk with data at its start": {"disk", "not empty", func(s *standIn, _ *machinePlan) { s.dirty("nvme0n1", 3<<20) }},
		"disk with data at its end":   {"disk", "not empty", func(s *standIn, _ *machinePlan) { s.dirty("nvme0n1", 1000*gib-1) }},
		"network of a second card":    {"networks", "uses this network", func(s *standIn, _ *machinePlan) { s.routes += "10.42.7.0/24 dev eth1 scope link\n" }},
		"network behind a route":      {"networks", "uses this network", func(s *standIn, _ *machinePlan) { s.routes += "10.0.0.0/8 via 192.0.2.1 dev eth0\n" }},
		"routes cannot be read": {"networks", "cannot be read", func(s *standIn, _ *machinePlan) {
			s.broken["ip -4 -o route show table all"] = true
		}},
		"mount table unreadable": {"mount-table", "cannot be read", func(s *standIn, _ *machinePlan) { s.unreadable("/etc/fstab") }},
		"the owner's mount at a data folder": {"mount-table", "/dev/sdq1 is mounted there", func(s *standIn, _ *machinePlan) {
			s.must(os.MkdirAll(filepath.Join(s.root, rancherDir), 0o750)) // empty: no trace of a cluster
			s.addMount("8:77", rancherDir, "/dev/sdq1")
		}},
		"the owner's mount below one": {"mount-table", "/dev/sdq1 is mounted there", func(s *standIn, _ *machinePlan) {
			s.addMount("8:77", kubeletDir+"/pods", "/dev/sdq1")
		}},
		"mounts cannot be read": {"mount-table", "mounts cannot be read", func(s *standIn, _ *machinePlan) { s.put("/proc/self/mountinfo", "") }},
		"the owner's line for a data folder": {"mount-table", "it mounts UUID=owners-data at /var/lib/rancher", func(s *standIn, _ *machinePlan) {
			s.put("/etc/fstab", s.read("/etc/fstab")+"UUID=owners-data /var/lib/rancher xfs noauto 0 0\n")
		}},
		"the owner's line, written another way": {"mount-table", "it mounts /dev/sdq1 at /opt/local-path-provisioner/a b", func(s *standIn, _ *machinePlan) {
			s.put("/etc/fstab", s.read("/etc/fstab")+"  /dev/sdq1\t/opt//local-path-provisioner/a\\040b/ xfs noauto 0 0\n")
		}},
		"the owner's unit for a data folder": {"mount-table", "it mounts something at /opt/local-path-provisioner", func(s *standIn, _ *machinePlan) {
			s.put(`/etc/systemd/system/opt-local\x2dpath\x2dprovisioner.mount`, "[Mount]\n")
		}},
		"the owner's helm": {"earlier-cluster", "would replace", func(s *standIn, _ *machinePlan) { s.put("/usr/local/bin/helm", "x") }},
		"port of the network taken": {"ports", "another program listens", func(s *standIn, _ *machinePlan) {
			s.put("/proc/net/udp", "0: 00000000:2118 00000000:0000 07\n")
		}},
		"packet rules of a service": {"firewall", "removes the rules", func(s *standIn, _ *machinePlan) { s.enabled["nftables"] = true }},
		"data folder is a link": {"places", "it is a link", func(s *standIn, _ *machinePlan) {
			s.must(os.Remove(filepath.Join(s.root, "/opt")))
			s.must(os.Symlink("srv", filepath.Join(s.root, "/opt")))
		}},
		"disks too small": {"disk", "needs 5000 GiB", with(func(p *machinePlan) { p.Minimum.DisksGiB = 5000 })},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			s := newStandIn(t)
			p := testPlan(diskA)
			c.make(s, &p)
			before := s.state()
			for _, f := range []func() error{
				func() error { return s.m.check(context.Background(), p, nil).refusal() },
				func() error { _, err := s.m.prepare(context.Background(), p); return err },
			} {
				err := f()
				if err == nil {
					t.Fatal("the machine was taken")
				}
				if !strings.Contains(err.Error(), c.check) || !strings.Contains(err.Error(), c.reason) {
					t.Errorf("the refusal does not say why: %v", err)
				}
			}
			for _, x := range s.m.check(context.Background(), p, nil) {
				if x.State == findingRefused && (x.Reason == "" || x.Repair == "") {
					t.Errorf("a refusal without a reason or a repair: %+v", x)
				}
			}
			if d := diff(before, s.state()); d != nil {
				t.Errorf("the machine was changed: %v", d)
			}
			for _, l := range s.cmds {
				if !strings.HasPrefix(l, "modprobe -n -q ") && !strings.HasPrefix(l, "systemctl is-") && !strings.HasPrefix(l, "timedatectl show ") && !strings.HasPrefix(l, "ip -4 -o route show ") {
					t.Errorf("a command that is no pure read: %s", l)
				}
			}
		})
	}
}

func (s *standIn) dirty(kernel string, at int64) {
	s.write(kernel, at, []byte{1})
}

func TestCheckNamesEveryRefusalAtOnce(t *testing.T) {
	s := newStandIn(t)
	s.units["firewalld"], s.noClock = true, true
	err := s.m.check(context.Background(), testPlan(diskA), nil).refusal()
	if err == nil || !strings.Contains(err.Error(), "firewall") || !strings.Contains(err.Error(), "time") {
		t.Fatalf("one run names one fault only: %v", err)
	}
}

func TestMissingWireguardIsStatedNotRefused(t *testing.T) {
	s := newStandIn(t)
	s.missing["wireguard"] = true
	f := s.m.check(context.Background(), testPlan(diskA), nil)
	if err := f.refusal(); err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(f, func(x finding) bool { return x.Check == "node-encryption" && x.State == findingStated }) {
		t.Fatal("the owner is not told")
	}
}

func TestPrepareThenRemoveLeavesTheMachineAsItWas(t *testing.T) {
	for name, disks := range map[string][]string{"one disk": {diskA}, "two disks": {diskA, diskB}} {
		t.Run(name, func(t *testing.T) {
			s := newStandIn(t)
			p := testPlan(disks...)
			s.versionOne()
			s.put("/proc/swaps", "Filename Type Size Used Priority\n/dev/sdz2 partition 1 0 -1\n")
			s.put("/sys/fs/selinux/enforce", "1")
			s.put("/etc/selinux/config", "# text\nSELINUX=enforcing\nSELINUXTYPE=targeted\n")
			p.SELinuxPermissive = true
			p.NameServers = []string{"192.0.2.54", "192.0.2.55"}
			before := s.state("/proc", "/sys", "/usr/local")

			out, err := s.m.prepare(context.Background(), p)
			if err != nil || !strings.HasPrefix(out[len(out)-1], machineRestart) {
				t.Fatalf("version 1 needs one restart: %v, %v", out, err)
			}
			b := &boot{root: s.root}
			if _, err := b.givenMachine(); err == nil {
				t.Fatal("the first boot would run on a machine that is not ready")
			}
			// Without the restart nothing gets better, and nothing is done twice.
			if out, err = s.m.prepare(context.Background(), p); err != nil || !strings.HasPrefix(out[len(out)-1], machineRestart) {
				t.Fatalf("%v, %v", out, err)
			}
			s.restart()
			s.ready(p)
			s.ready(p)
			if given, err := b.givenMachine(); !given || err != nil {
				t.Fatalf("%v %v", given, err)
			}
			if len(s.formats) != 3 {
				t.Errorf("three file systems are made once: %v", s.formats)
			}
			if list, _ := s.m.mounts(); len(list) != 4 {
				t.Errorf("the data folders are not mounted: %v", list)
			}
			if got := s.read("/etc/resolv.conf"); got != "nameserver 192.0.2.54\nnameserver 192.0.2.55\n" {
				t.Errorf("name servers: %q", got)
			}
			if s.m.swapInUse() || strings.TrimSpace(s.read("/sys/fs/selinux/enforce")) != "0" {
				t.Error("swap or SELinux is still on")
			}

			s.install()
			out, err = s.m.remove(context.Background(), true)
			if err != nil || !strings.HasPrefix(out[len(out)-1], machineRemoved) {
				t.Fatalf("%v, %v", out, err)
			}
			if d := diff(before, s.state("/proc", "/sys", "/usr/local")); d != nil {
				t.Errorf("this is left: %v", d)
			}
			if s.m.exists("/usr/local/bin/k3s") || s.m.exists("/usr/local/bin/helm") || s.m.exists("/usr/local/bin/sovereign-ops") {
				t.Error("programs are left")
			}
			if strings.Contains(s.rules, "CILIUM") || !strings.Contains(s.rules, "OWNER") {
				t.Errorf("packet rules: %q", s.rules)
			}
			if !s.m.exists("/sys/class/net/lxcbr0") || s.m.exists("/sys/class/net/cilium_host") {
				t.Error("network interfaces")
			}
			if !s.m.swapInUse() || s.read("/sys/fs/selinux/enforce") != "1" {
				t.Error("swap or SELinux is not on again")
			}
			if out, err = s.m.remove(context.Background(), true); err != nil {
				t.Errorf("a second removal: %v, %v", out, err)
			}
		})
	}
}

// Every command is once the place where a run breaks off; the next run ends it.
func TestARunThatBrokeOffIsFinishedByTheNext(t *testing.T) {
	for n := 0; ; n++ {
		s := newStandIn(t)
		s.versionOne()
		p := testPlan(diskA, diskB)
		before := s.state("/proc", "/sys", "/usr/local")
		s.stopAt = n
		_, err := s.m.prepare(context.Background(), p)
		if err == nil {
			if n < 40 {
				t.Fatalf("only %d commands were tried", n)
			}
			break
		}
		s.stopAt = -1
		if out, err := s.m.prepare(context.Background(), p); err != nil || !strings.HasPrefix(out[len(out)-1], machineRestart) {
			t.Fatalf("broken off at command %d (%s): %v, %v", n, s.cmds[n], out, err)
		}
		s.restart()
		s.ready(p)
		s.install()

		// The removal breaks off as well, a little further each time.
		s.cmds, s.stopAt = nil, n%25
		_, _ = s.m.remove(context.Background(), true)
		s.stopAt = -1
		if out, err := s.m.remove(context.Background(), true); err != nil {
			t.Fatalf("the removal broke off at command %d: %v, %v", n%25, out, err)
		}
		if d := diff(before, s.state("/proc", "/sys", "/usr/local")); d != nil {
			t.Fatalf("broken off at %d, this is left: %v", n, d)
		}
	}
}

func TestRemoveAfterAHalfPreparationLeavesNothing(t *testing.T) {
	for n := 0; n < 60; n++ {
		s := newStandIn(t)
		s.versionOne()
		before := s.state("/proc", "/sys", "/usr/local")
		s.stopAt = n
		_, _ = s.m.prepare(context.Background(), testPlan(diskA))
		s.stopAt = -1
		if out, err := s.m.remove(context.Background(), true); err != nil {
			t.Fatalf("broken off at command %d: %v, %v", n, out, err)
		}
		if d := diff(before, s.state("/proc", "/sys", "/usr/local")); d != nil {
			t.Fatalf("broken off at command %d, this is left: %v", n, d)
		}
	}
}

func TestDataIsKeptWithoutTheWord(t *testing.T) {
	s := newStandIn(t)
	p := testPlan(diskA)
	s.ready(p)
	s.install()
	out, err := s.m.remove(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	if text := strings.Join(out, "\n"); !strings.Contains(text, diskA) || !strings.Contains(text, "--erase-data") {
		t.Errorf("the owner is not told where the data is: %s", text)
	}
	data, _ := filepath.Glob(filepath.Join(s.store, "*", "pvc-one", "data"))
	state, _ := filepath.Glob(filepath.Join(s.store, "*", "k3s"))
	if len(data) != 1 || state != nil {
		t.Errorf("volumes kept %v, the cluster's own state left %v", data, state)
	}
	for _, l := range s.cmds {
		if strings.HasPrefix(l, zeroStep) {
			t.Error("a disk was erased without the word")
		}
	}
	if list, _ := os.ReadDir(filepath.Join(s.root, catalystDir)); len(list) != 1 {
		t.Errorf("more than the record is left: %v", list)
	}
	if _, err := s.m.prepare(context.Background(), p); err == nil || !strings.Contains(err.Error(), "data was kept") {
		t.Errorf("a new installation would take the kept disk: %v", err)
	}
	if _, err := s.m.remove(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	if s.m.exists(catalystDir) {
		t.Error("the record is left")
	}
	s.ready(p)
}

func TestABoundVolumeStopsTheRemovalBeforeAnythingIsDeleted(t *testing.T) {
	s := newStandIn(t)
	s.ready(testPlan(diskA))
	s.install()
	s.broken["umount "+kubeletDir+"/pods/one/volumes/pvc-one"] = true
	before := s.state("/proc", "/sys", catalystDir)
	if _, err := s.m.remove(context.Background(), true); err == nil || !strings.Contains(err.Error(), "still in use") {
		t.Fatalf("the volume would have been deleted through its mount: %v", err)
	}
	if d := diff(before, s.state("/proc", "/sys", catalystDir)); d != nil {
		t.Errorf("deleted or changed: %v", d)
	}
}

func TestADiskThatIsNotAsThisProgramLeftItIsNotErased(t *testing.T) {
	s := newStandIn(t)
	s.ready(testPlan(diskA))
	s.put("/sys/class/block/nvme0n1p1/uevent", "PARTNAME=somebody\n")
	if _, err := s.m.remove(context.Background(), true); err == nil || !strings.Contains(err.Error(), "did not make") {
		t.Fatalf("%v", err)
	}
}

// What an earlier run mounted and wrote down is not held against the machine,
// nor what the cluster mounts below it; what the owner adds is, and no disk is
// written.
func TestMountsOfALaterRun(t *testing.T) {
	s := newStandIn(t)
	p := testPlan(diskA)
	s.put("/etc/fstab", s.read("/etc/fstab")+"# UUID=x /var/lib/rancher xfs\nUUID=home /var/lib/rancher-of-mine ext4 defaults 0 2\n")
	s.addMount("8:78", "/var/lib/rancher-of-mine", "/dev/sdz3")
	s.ready(p)
	s.addMount("0:99", kubeletDir+"/pods/one/volumes/token", "tmpfs")
	s.ready(p)
	formats := len(s.formats)
	refuses := func(name, says string) {
		t.Helper()
		before, n := s.state(), len(s.cmds)
		if _, err := s.m.prepare(context.Background(), p); err == nil || !strings.Contains(err.Error(), says) {
			t.Errorf("%s: %v", name, err)
		}
		if d := diff(before, s.state()); d != nil || len(s.formats) != formats {
			t.Errorf("%s: the machine was changed: %v", name, d)
		}
		if slices.ContainsFunc(s.cmds[n:], func(l string) bool {
			return strings.HasPrefix(l, "mount ") || strings.HasPrefix(l, "sfdisk") || strings.HasPrefix(l, "mkfs")
		}) {
			t.Errorf("%s: commands %q", name, s.cmds[n:])
		}
	}
	fstab, mounts := s.read("/etc/fstab"), s.read("/proc/self/mountinfo")
	s.put("/etc/fstab", "UUID=owners-data /var/lib/rancher xfs noauto 0 0\n"+fstab)
	refuses("a line of the owner", "line 1 of /etc/fstab")
	s.put("/etc/fstab", fstab)
	s.addMount("8:77", rancherDir, "/dev/sdq1")
	refuses("a mount over ours", "/dev/sdq1 is mounted there")
	s.put("/proc/self/mountinfo", mounts)
	s.ready(p)
}

// A run that broke off before its disk was written has claimed the disk: what
// the owner mounted since is refused before the disk is written after all.
func TestAMountThatCameAfterABrokenRun(t *testing.T) {
	s := newStandIn(t)
	p := testPlan(diskA)
	s.failing = "sfdisk"
	if _, err := s.m.prepare(context.Background(), p); err == nil {
		t.Fatal("no error")
	}
	s.failing, s.cmds = "", nil
	s.must(os.MkdirAll(filepath.Join(s.root, rancherDir), 0o750))
	s.addMount("8:77", rancherDir, "/dev/sdq1")
	before := s.state()
	if _, err := s.m.prepare(context.Background(), p); err == nil || !strings.Contains(err.Error(), "/dev/sdq1 is mounted there") {
		t.Errorf("%v", err)
	}
	if d := diff(before, s.state()); d != nil || len(s.formats) != 0 || slices.ContainsFunc(s.cmds, func(l string) bool { return strings.HasPrefix(l, "sfdisk") }) {
		t.Errorf("the machine was changed: %v, %q", d, s.cmds)
	}
}

// Ours is mounted by the identifier of its file system: a line the owner writes
// while the disks are formatted does not bring his disk to the folder.
func TestTheMountNamesOurFileSystem(t *testing.T) {
	s := newStandIn(t)
	wrote := false
	s.after = func(l string) {
		if strings.HasPrefix(l, "mkfs") && !wrote {
			wrote = true
			s.put("/etc/fstab", "UUID=owners-data /var/lib/rancher xfs noauto 0 0\n"+s.read("/etc/fstab"))
		}
	}
	s.ready(testPlan(diskA))
	rec, err := s.m.loadRecord()
	s.must(err)
	for _, part := range rec.Disks[0].Parts {
		if want := "mount -t ext4 -o defaults,noatime UUID=" + part.UUID + " " + part.Mount; !slices.Contains(s.cmds, want) {
			t.Errorf("%q did not run", want)
		}
	}
	if !wrote {
		t.Error("the owner's line was not written")
	}
}

// NetworkManager reads the files of its folder one after another: "=" sets the
// list, "+=" adds to it. The owner's cards stay his.
func TestTheOwnersUnmanagedCardsStayUnmanaged(t *testing.T) {
	s := newStandIn(t)
	const owners, his = "/etc/NetworkManager/conf.d/10-owner.conf", "[keyfile]\nunmanaged-devices=interface-name:eth0;mac:02:00:00:00:00:01\n"
	s.put(owners, his)
	told := func(state string) bool {
		return slices.ContainsFunc(s.m.check(context.Background(), testPlan(diskA), nil), func(x finding) bool {
			return x.Check == "network-cards" && x.State == state
		})
	}
	if !told(findingChange) {
		t.Error("the owner is not told")
	}
	s.ready(testPlan(diskA))
	files, err := filepath.Glob(filepath.Join(s.root, "/etc/NetworkManager/conf.d/*.conf"))
	s.must(err)
	list := ""
	for _, file := range files { // by name, as NetworkManager reads them
		for _, l := range strings.Split(s.read(strings.TrimPrefix(file, s.root)), "\n") {
			if v, ok := strings.CutPrefix(l, "unmanaged-devices+="); ok {
				list += ";" + v
			} else if v, ok := strings.CutPrefix(l, "unmanaged-devices="); ok {
				list = v
			}
		}
	}
	if want := "interface-name:eth0;mac:02:00:00:00:00:01;interface-name:cilium*;interface-name:lxc*"; list != want {
		t.Errorf("NetworkManager leaves alone %q, want %q", list, want)
	}
	if s.read(owners) != his {
		t.Error("the owner's file was changed")
	}
}

func TestDataThatCameAfterTheCheckIsNotOverwritten(t *testing.T) {
	s := newStandIn(t)
	p := testPlan(diskA)
	s.broken["sfdisk -q --no-tell-kernel "+diskA] = true
	if _, err := s.m.prepare(context.Background(), p); err == nil {
		t.Fatal("no error")
	}
	delete(s.broken, "sfdisk -q --no-tell-kernel "+diskA)
	s.dirty("nvme0n1", 0)
	s.cmds = nil
	if _, err := s.m.prepare(context.Background(), p); err == nil || !strings.Contains(err.Error(), "not empty") {
		t.Fatalf("%v", err)
	}
	if slices.ContainsFunc(s.cmds, func(l string) bool { return strings.HasPrefix(l, "sfdisk") || strings.HasPrefix(l, "mkfs") }) {
		t.Error("the disk was written")
	}
}

func TestAMenuThatWouldNotStartTheMachineIsNotTaken(t *testing.T) {
	s := newStandIn(t)
	s.versionOne()
	s.badMenu = true
	before := s.state()
	if _, err := s.m.prepare(context.Background(), testPlan(diskA)); err == nil || !strings.Contains(err.Error(), "old menu stays") {
		t.Fatalf("%v", err)
	}
	if d := diff(before, s.state()); d != nil {
		t.Errorf("the machine was changed: %v", d)
	}
}

func TestARestartFromAnotherMenuIsSaidNotRepeated(t *testing.T) {
	s := newStandIn(t)
	s.versionOne()
	p := testPlan(diskA)
	if _, err := s.m.prepare(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	s.put("/proc/sys/kernel/random/boot_id", "boot-x\n")
	if _, err := s.m.prepare(context.Background(), p); err == nil || !strings.Contains(err.Error(), "did not start from that menu") {
		t.Fatalf("%v", err)
	}
}

func TestRemoveWithoutARecordTouchesNothing(t *testing.T) {
	s := newStandIn(t)
	s.put("/etc/rancher/k3s/k3s.yaml", "of the owner")
	before := s.state()
	if _, err := s.m.remove(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	if d := diff(before, s.state()); d != nil || s.cmds != nil {
		t.Errorf("%v %v", d, s.cmds)
	}
}

func TestGivenMachineKeepsItsCloudInit(t *testing.T) {
	s := newStandIn(t)
	s.ready(testPlan(diskA))
	s.put("/var/lib/cloud/instance/user-data.txt", "of the owner")
	if err := (&boot{root: s.root}).cloudShred(context.Background()); err != nil {
		t.Fatal(err)
	}
	if s.read("/var/lib/cloud/instance/user-data.txt") != "of the owner" || s.m.exists("/etc/cloud/cloud-init.disabled") {
		t.Error("the owner's cloud-init was changed")
	}
}

func TestMachineActionsAreReachable(t *testing.T) {
	root := t.TempDir()
	put(t, root, "/plan.json", `{"architecture":"arm64","nodeIP":"192.0.2.10","clusterCIDR":"10.42.0.0/16","serviceCIDR":"10.96.0.0/16","disks":["/dev/disk/by-id/none"],"minimum":{"cpus":1,"memoryMiB":1,"rootGiB":1,"disksGiB":1}}`)
	out, err := Main(context.Background(), []string{"machine-check", "--root=" + root, "--plan=" + filepath.Join(root, "plan.json")}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "the machine does not fit") || len(out) == 0 {
		t.Fatalf("machine-check: %v, %v", out, err)
	}
	if _, err := Main(context.Background(), []string{"machine-remove", "--root=" + root}, io.Discard); err != nil {
		t.Fatalf("machine-remove: %v", err)
	}
	for _, args := range [][]string{{"machine-check"}, {"machine-prepare"}, {"machine-prepare", "--plan=x", "--erase-data"}, {"machine-other", "--plan=" + filepath.Join(root, "plan.json")}} {
		if _, err := Main(context.Background(), append(args, "--root="+root), io.Discard); err == nil {
			t.Errorf("%v was taken", args)
		}
	}
}

func TestPlanIsReadStrictly(t *testing.T) {
	good := testPlan(diskA)
	for name, change := range map[string]func(*machinePlan){
		"no disk":               func(p *machinePlan) { p.Disks = nil },
		"three disks":           func(p *machinePlan) { p.Disks = []string{"a", "b", "c"} },
		"address":               func(p *machinePlan) { p.NodeIP = "one" },
		"network":               func(p *machinePlan) { p.ServiceCIDR = "10.96.0.1/16" },
		"loopback resolver":     func(p *machinePlan) { p.NameServers = []string{"127.0.0.53"} },
		"networks that overlap": func(p *machinePlan) { p.ServiceCIDR = "10.42.128.0/20" },
		"no minimum":            func(p *machinePlan) { p.Minimum = machineMinimum{} },
		"four name servers":     func(p *machinePlan) { p.NameServers = []string{"192.0.2.1", "192.0.2.2", "192.0.2.3", "192.0.2.4"} },
		"line in a resolver":    func(p *machinePlan) { p.NameServers = []string{"192.0.2.1\noptions x"} },
	} {
		p := good
		change(&p)
		data, _ := json.Marshal(p)
		if _, err := parsePlan(data); err == nil {
			t.Errorf("%s: taken", name)
		}
	}
	if _, err := parsePlan([]byte(`{"password":"x"}`)); err == nil {
		t.Error("an unknown field was taken")
	}
	data, _ := json.Marshal(good)
	if p, err := parsePlan(data); err != nil || !reflect.DeepEqual(p, good) {
		t.Errorf("%+v, %v", p, err)
	}
}

// The contract's file and the program's types hold the same fields.
func TestContractAgreesWithTheProgram(t *testing.T) {
	data, err := os.ReadFile("given-machine.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	type object struct {
		Required   []string                   `json:"required"`
		Properties map[string]json.RawMessage `json:"properties"`
	}
	var schema struct {
		Defs map[string]object `json:"$defs"`
	}
	if err := json.Unmarshal(data, &schema); err != nil {
		t.Fatal(err)
	}
	for name, v := range map[string]any{"plan": machinePlan{}, "minimum": machineMinimum{}, "finding": finding{}} {
		var fields, required []string
		typ := reflect.TypeOf(v)
		for i := 0; i < typ.NumField(); i++ {
			tag, rest, _ := strings.Cut(typ.Field(i).Tag.Get("json"), ",")
			fields = append(fields, tag)
			if rest == "" {
				required = append(required, tag)
			}
		}
		var have []string
		for k := range schema.Defs[name].Properties {
			have = append(have, k)
		}
		slices.Sort(fields)
		slices.Sort(have)
		need := slices.Clone(schema.Defs[name].Required)
		slices.Sort(need)
		slices.Sort(required)
		if !slices.Equal(fields, have) || !slices.Equal(required, need) {
			t.Errorf("%s: the program has %v (required %v), the contract %v (required %v)", name, fields, required, have, need)
		}
	}
}
