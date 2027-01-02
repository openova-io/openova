package firstboot

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/netip"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// A given machine is one server its owner has already: no cloud made it and
// nothing says what is on it. These actions carry the first boot onto it and
// off it again (docs/RUNBOOKS.md section 18; the plan and the findings are the
// contract given-machine.schema.json):
//
//	machine-check    looks, changes nothing, and returns every finding
//	machine-prepare  looks, and only when nothing is refused makes the machine fit
//	machine-content  lays the node content onto a machine that is ready
//	machine-remove   takes away what was put there, from the record of it
//	machine-encryption  tells how the cluster encrypts between its machines,
//	                 and changes it (machine_encryption.go)
//
// Every change is written to the record before it is made. So a run that broke
// off is finished by the next one, and a removal undoes also a half-made change.

const machineUsage = "usage: firstboot (machine-check | machine-prepare) --plan <file> | machine-content --want <version> --layer-sha256 <sum> | machine-remove [--installation <id>] [--erase-data] | machine-encryption [--turn-on | --rotate-key]"

const (
	// machineRecord is what the program changed on the machine.
	machineRecord = stateDir + "/machine.json"
	// machineBootLog is the log of the first boot on such a machine.
	machineBootLog = stateDir + "/boot.log"
	// The last line of the evidence begins with one of these words.
	machineFits    = "fits"
	machineReady   = "ready"
	machineRestart = "restart-needed"
	machineRemoved = "removed"
	restartText    = machineRestart + ": restart the machine once, then run machine-prepare again with the same plan"
	// kernelWord makes the kernel use control groups version 2.
	kernelWord = "systemd.unified_cgroup_hierarchy=1"
	// muted stands before a line of the owner that the program switched off.
	muted = "#kube# "
	mib   = int64(1) << 20
	gib   = int64(1) << 30
)

// machinePlan is what the owner says about the machine. It holds no secret.
type machinePlan struct {
	// Installation names whose machine it is, so that no other one is laid over it.
	Installation      string         `json:"installation,omitempty"`
	Architecture      string         `json:"architecture"`
	NodeIP            string         `json:"nodeIP"`
	ClusterCIDR       string         `json:"clusterCIDR"`
	ServiceCIDR       string         `json:"serviceCIDR"`
	Disks             []string       `json:"disks"`
	NameServers       []string       `json:"nameServers,omitempty"`
	SELinuxPermissive bool           `json:"selinuxPermissive,omitempty"`
	Minimum           machineMinimum `json:"minimum"`
}

// machineMinimum is the room the pack asks for.
type machineMinimum struct {
	CPUs      int `json:"cpus"`
	MemoryMiB int `json:"memoryMiB"`
	RootGiB   int `json:"rootGiB"`
	DisksGiB  int `json:"disksGiB"`
}

func parsePlan(data []byte) (machinePlan, error) {
	var p machinePlan
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return p, fmt.Errorf("the plan: %w", err)
	}
	if ip, err := netip.ParseAddr(p.NodeIP); err != nil || !ip.Is4() {
		return p, fmt.Errorf("the plan: nodeIP %q is not an IPv4 address", p.NodeIP)
	}
	for name, c := range map[string]string{"clusterCIDR": p.ClusterCIDR, "serviceCIDR": p.ServiceCIDR} {
		if n, err := netip.ParsePrefix(c); err != nil || !n.Addr().Is4() || n != n.Masked() {
			return p, fmt.Errorf("the plan: %s %q is not an IPv4 network", name, c)
		}
	}
	if p.networks()[0].Overlaps(p.networks()[1]) {
		return p, errors.New("the plan: clusterCIDR and serviceCIDR overlap")
	}
	if len(p.Disks) < 1 || len(p.Disks) > 2 {
		return p, errors.New("the plan: name one or two empty disks for the data")
	}
	if len(p.NameServers) > 3 {
		return p, errors.New("the plan: at most three name servers")
	}
	for _, s := range p.NameServers {
		if ip, err := netip.ParseAddr(s); err != nil || !usableServer(ip) {
			return p, fmt.Errorf("the plan: name server %q is not an IPv4 address of another machine", s)
		}
	}
	m := p.Minimum
	if m.CPUs < 1 || m.MemoryMiB < 1 || m.RootGiB < 1 || m.DisksGiB < 1 {
		return p, errors.New("the plan: minimum needs cpus, memoryMiB, rootGiB and disksGiB")
	}
	return p, nil
}

// networks are the Pods' network and the Services' network.
func (p machinePlan) networks() []netip.Prefix {
	var out []netip.Prefix
	for _, c := range []string{p.ClusterCIDR, p.ServiceCIDR} {
		n, _ := netip.ParsePrefix(c) // parsePlan refused what is none
		out = append(out, n)
	}
	return out
}

func usableServer(ip netip.Addr) bool {
	return ip.Is4() && !ip.IsLoopback() && !ip.IsUnspecified() && !ip.IsMulticast()
}

// The states of a finding.
const (
	findingOK      = "ok"
	findingChange  = "will-change" // machine-prepare makes it fit
	findingStated  = "stated"      // a limit the owner is told
	findingRefused = "refused"     // the owner has to act: Repair says how
)

// finding is one thing the check found.
type finding struct {
	Check   string `json:"check"`
	State   string `json:"state"`
	Subject string `json:"subject,omitempty"`
	Reason  string `json:"reason,omitempty"`
	Repair  string `json:"repair,omitempty"`
}

type findings []finding

func (f *findings) add(check, state, subject, reason, repair string) {
	*f = append(*f, finding{Check: check, State: state, Subject: subject, Reason: reason, Repair: repair})
}

// lines are the findings as evidence, one JSON object each.
func (f findings) lines() []string {
	var out []string
	for _, x := range f {
		var b bytes.Buffer
		enc := json.NewEncoder(&b)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(x); err == nil {
			out = append(out, strings.TrimSpace(b.String()))
		}
	}
	return out
}

// refusal is nil when nothing is refused, else every reason with its repair.
func (f findings) refusal() error {
	var parts []string
	for _, x := range f {
		if x.State == findingRefused {
			subject := ""
			if x.Subject != "" {
				subject = " (" + x.Subject + ")"
			}
			parts = append(parts, x.Check+subject+": "+x.Reason+". To repair: "+x.Repair+".")
		}
	}
	if parts == nil {
		return nil
	}
	return fmt.Errorf("the machine does not fit, nothing was changed. %s", strings.Join(parts, " "))
}

// record is what the program changed on the machine.
type record struct {
	// Machine is /etc/machine-id: the record is of use on that machine only.
	Machine      string       `json:"machine,omitempty"`
	NodeIP       string       `json:"nodeIP"`
	Installation string       `json:"installation,omitempty"`
	Files        []keptFile   `json:"files,omitempty"`
	Disks        []recordDisk `json:"disks,omitempty"`
	// Before are the cluster's places that existed before the first change.
	Before []string `json:"before,omitempty"`
	// Enforcing tells that SELinux enforced before.
	Enforcing bool `json:"enforcing,omitempty"`
	// SwapOff tells that swap was in use before.
	SwapOff bool `json:"swapOff,omitempty"`
	// KernelLine tells that the program added kernelWord to the kernel line,
	// MenuBoot the boot of the machine during which the menu was written.
	KernelLine bool   `json:"kernelLine,omitempty"`
	MenuBoot   string `json:"menuBoot,omitempty"`
	// Copies are old files the program keeps beside the ones it wrote: those a
	// machine needs to start, for the owner who has to put one back by hand.
	Copies []fileCopy `json:"copies,omitempty"`
	Ready  bool       `json:"ready,omitempty"`
	// Removing: a removal has begun. Until it ends nothing is prepared.
	Removing bool `json:"removing,omitempty"`
	// Kept: the cluster is removed, the data on the disks is still there.
	Kept bool `json:"kept,omitempty"`
}

// has tells whether the record knows the file p as it was before.
func (r *record) has(p string) bool {
	return slices.ContainsFunc(r.Files, func(k keptFile) bool { return k.Path == p })
}

// keptFile is a file as it was before the program wrote it.
type keptFile struct {
	Path    string      `json:"path"`
	Existed bool        `json:"existed"`
	Link    string      `json:"link,omitempty"`
	Mode    os.FileMode `json:"mode,omitempty"`
	Data    []byte      `json:"data,omitempty"`
}

type fileCopy struct {
	Path string `json:"path"`
	Copy string `json:"copy"`
}

// recordDisk is a disk the owner named and the program found empty. Hardware is
// what the disk itself says it is, Table the identifier of its partition table,
// chosen before the first write.
type recordDisk struct {
	Name        string       `json:"name"`
	Bytes       int64        `json:"bytes"`
	Hardware    string       `json:"hardware,omitempty"`
	Table       string       `json:"table,omitempty"`
	Partitioned bool         `json:"partitioned,omitempty"`
	Erasing     bool         `json:"erasing,omitempty"`
	Parts       []recordPart `json:"parts"`
}

// recordPart is one file system. UUID is chosen before the first write.
type recordPart struct {
	Label     string `json:"label"`
	Mount     string `json:"mount"`
	UUID      string `json:"uuid"`
	GiB       int64  `json:"gib,omitempty"` // 0: the rest of the disk
	Formatted bool   `json:"formatted,omitempty"`
	Cleared   bool   `json:"cleared,omitempty"` // by a removal
	Made      bool   `json:"made,omitempty"`    // not written down as formatted, and there when an erase began
}

// machine is the given machine; the fields that are functions are the reads a
// folder cannot stand in for in a test.
type machine struct {
	root     string
	r        Runner
	log      io.Writer
	arch     string
	pageSize int
	cpus     int
	addrs    func() ([]netip.Addr, error)
	hostname func() (string, error)
	free     func(path string) (int64, error)
	answers  func(ctx context.Context, server string) error
	sleep    func(context.Context, time.Duration) error
	uuid     func() (string, error)
	kill     func(pid int) error
	fill     int64 // the bytes one step of an erase writes
	hold     func(device string) (heldDisk, error)
	zeros    func(device string, places []int64) (bool, error)
}

func newMachine(root string, log io.Writer) *machine {
	return &machine{root: root, r: execRunner{log: log}, log: log, arch: runtime.GOARCH, pageSize: os.Getpagesize(), cpus: runtime.NumCPU(),
		addrs: machineAddrs, hostname: os.Hostname, free: freeBytes, answers: serverAnswers, sleep: sleepCtx, uuid: newUUID,
		kill: func(pid int) error { return unix.Kill(pid, unix.SIGKILL) }, fill: fillStep, hold: holdDisk, zeros: zeros}
}

// hangUp ends ctx also when the terminal of the run goes away, as an SSH session
// that breaks takes it: what runs then stops as it does at Ctrl-C, instead of
// going on with nobody to tell. A run that was told to outlive its terminal
// (nohup) does.
func hangUp(ctx context.Context) (context.Context, context.CancelFunc) {
	if signal.Ignored(unix.SIGHUP) {
		return context.WithCancel(ctx)
	}
	return signal.NotifyContext(ctx, unix.SIGHUP)
}

func (m *machine) path(p string) string { return filepath.Join(m.root, p) }

func (m *machine) logf(format string, a ...any) {
	_, _ = fmt.Fprintf(m.log, "[machine] "+format+"\n", a...)
}

func (m *machine) run(ctx context.Context, name string, args ...string) error {
	if _, err := m.r.Run(ctx, Cmd{Name: name, Args: args}); err != nil {
		return fmt.Errorf("%s %s: %w", name, strings.Join(args, " "), err)
	}
	return nil
}

func (m *machine) ask(ctx context.Context, name string, args ...string) (string, error) {
	out, err := m.r.Run(ctx, Cmd{Name: name, Args: args, Capture: true})
	return strings.TrimSpace(string(out)), err
}

func (m *machine) active(ctx context.Context, unit string) bool {
	return m.run(ctx, "systemctl", "is-active", "-q", unit) == nil
}

// text reads a file of the machine; a missing one is empty.
func (m *machine) text(p string) string {
	data, _ := os.ReadFile(m.path(p)) // #nosec G304 -- fixed files of the machine under its root
	return string(data)
}

// read is text for a file that is written anew from what it says: only a
// missing file is empty, one that cannot be read is an error.
func (m *machine) read(p string) (string, error) {
	data, err := os.ReadFile(m.path(p))
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	return string(data), err
}

func flock(f *os.File) error {
	return unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB) // #nosec G115 -- a file descriptor is a small number
}

// lock lets one run at a time change the machine. It holds the root folder
// itself, so it makes no file, and it ends with the program.
func (m *machine) lock() (func(), error) {
	f, err := os.Open(m.path("/"))
	if err != nil {
		return nil, err
	}
	if err := flock(f); err != nil {
		_ = f.Close()
		return nil, errors.New("another run of this program is at work on this machine, so nothing was changed by this one: wait until that one has ended")
	}
	return func() { _ = f.Close() }, nil
}

// exists tells whether p is there, without following a last link.
func (m *machine) exists(p string) bool {
	_, err := os.Lstat(m.path(p))
	return err == nil
}

// filled tells whether p is there and, when a folder, holds anything.
func (m *machine) filled(p string) bool {
	list, err := os.ReadDir(m.path(p))
	if err != nil {
		return m.exists(p)
	}
	return len(list) > 0
}

// program tells whether the machine has a program.
func (m *machine) program(name string) bool {
	for _, d := range []string{"/usr/local/sbin", "/usr/local/bin", "/usr/sbin", "/usr/bin", "/sbin", "/bin"} {
		if st, err := os.Stat(m.path(path.Join(d, name))); err == nil && !st.IsDir() && st.Mode()&0o111 != 0 {
			return true
		}
	}
	return false
}

// mount is one line of the machine's mounts.
type mount struct{ dev, point, source string }

// unescape reads a name as the lists of mounts write it.
var unescape = strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)

func (m *machine) mounts() ([]mount, error) {
	data, err := os.ReadFile(m.path("/proc/self/mountinfo"))
	if err != nil {
		return nil, err
	}
	var out []mount
	for _, l := range strings.Split(string(data), "\n") {
		left, right, ok := strings.Cut(l, " - ")
		f, r := strings.Fields(left), strings.Fields(right)
		if !ok || len(f) < 5 || len(r) < 2 {
			continue
		}
		out = append(out, mount{dev: f[2], point: unescape.Replace(f[4]), source: unescape.Replace(r[1])})
	}
	if out == nil {
		return nil, errors.New("the list of mounts is empty")
	}
	return out, nil
}

// loadRecord returns nil when the program never changed this machine.
func (m *machine) loadRecord() (*record, error) {
	data, err := os.ReadFile(m.path(machineRecord))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var rec record
	if err := json.Unmarshal(data, &rec); err != nil {
		return nil, fmt.Errorf("the record %s: %w", machineRecord, err)
	}
	return &rec, nil
}

func (m *machine) save(rec *record) error {
	data, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	return replaceFile(m.path(machineRecord), data, 0o600)
}

// replaceFile puts data at p in one step and on the disk, so a machine that
// loses power has the old file or the new one. A link at p is replaced.
func replaceFile(p string, data []byte, mode os.FileMode) error {
	// #nosec G301 -- folders of the system, read by its services
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	next := p + ".kube-next"
	f, err := os.OpenFile(filepath.Clean(next), os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode) // #nosec G304 -- beside the file the step names
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if old, serr := os.Stat(p); serr == nil && err == nil { // the owner of the file stays its owner
		if st, ok := old.Sys().(*syscall.Stat_t); ok {
			err = f.Chown(int(st.Uid), int(st.Gid))
		}
	}
	if err == nil {
		err = f.Chmod(mode)
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(next, p)
	}
	if err != nil {
		_ = os.Remove(next)
		return err
	}
	d, err := os.Open(filepath.Dir(p))
	if err != nil {
		return err
	}
	err = d.Sync()
	if cerr := d.Close(); err == nil {
		err = cerr
	}
	return err
}

// keep writes p into the record as it is now, once.
func (m *machine) keep(rec *record, p string) error {
	if rec.has(p) {
		return nil
	}
	k := keptFile{Path: p}
	st, err := os.Lstat(m.path(p))
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return err
	case st.Mode()&os.ModeSymlink != 0:
		k.Existed = true
		if k.Link, err = os.Readlink(m.path(p)); err != nil {
			return err
		}
	default:
		k.Existed, k.Mode = true, st.Mode().Perm()
		if k.Data, err = os.ReadFile(m.path(p)); err != nil {
			return err
		}
	}
	rec.Files = append(rec.Files, k)
	return m.save(rec)
}

// put gives the machine a file of the program and tells whether it changed.
func (m *machine) put(rec *record, p, data string) (bool, error) {
	if st, err := os.Lstat(m.path(p)); err == nil && st.Mode().IsRegular() && m.text(p) == data {
		return false, nil
	}
	if err := m.keep(rec, p); err != nil {
		return false, err
	}
	return true, replaceFile(m.path(p), []byte(data), 0o644)
}

// edit changes the lines of a file of the owner and leaves the rest alone.
func (m *machine) edit(p string, change func(line string) string) (bool, error) {
	st, err := os.Stat(m.path(p))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	old, err := m.read(p)
	if err != nil {
		return false, err
	}
	lines := strings.Split(old, "\n")
	for i, l := range lines {
		lines[i] = change(l)
	}
	next := strings.Join(lines, "\n")
	if next == old {
		return false, nil
	}
	return true, replaceFile(m.path(p), []byte(next), st.Mode().Perm())
}

// rewrite gives a file of the owner a new text and leaves its mode alone.
func (m *machine) rewrite(p, text string) error {
	mode := os.FileMode(0o644)
	if st, err := os.Stat(m.path(p)); err == nil {
		mode = st.Mode().Perm()
	}
	return replaceFile(m.path(p), []byte(text), mode)
}

// dropLines takes lines out of a file of the owner and leaves the rest alone.
func (m *machine) dropLines(p string, drop func(line string) bool) error {
	old, err := m.read(p)
	if err != nil {
		return err
	}
	next := strings.Join(slices.DeleteFunc(strings.SplitAfter(old, "\n"), drop), "")
	if next == old {
		return nil
	}
	return m.rewrite(p, next)
}

// keepCopy lays a file beside itself as it is now, once, before the program
// writes it for the first time.
func (m *machine) keepCopy(rec *record, p string) error {
	i := slices.IndexFunc(rec.Copies, func(c fileCopy) bool { return c.Path == p })
	if i >= 0 && m.exists(rec.Copies[i].Copy) {
		return nil
	}
	st, err := os.Stat(m.path(p))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	data, err := os.ReadFile(m.path(p))
	if err != nil {
		return err
	}
	if i < 0 {
		c := fileCopy{Path: p, Copy: p + ".before-kube"}
		for n := 2; m.exists(c.Copy); n++ { // a copy of somebody else stays
			c.Copy = fmt.Sprintf("%s.before-kube-%d", p, n)
		}
		i = len(rec.Copies)
		rec.Copies = append(rec.Copies, c)
		if err := m.save(rec); err != nil {
			return err
		}
	}
	return replaceFile(m.path(rec.Copies[i].Copy), data, st.Mode().Perm())
}

// fstabLine is what a line of /etc/fstab mounts, and where; "" when it mounts
// nothing.
func fstabLine(l string) (source, point string) {
	f := strings.Fields(l)
	if len(f) < 2 || strings.HasPrefix(f[0], "#") {
		return "", ""
	}
	return f[0], path.Clean(unescape.Replace(f[1]))
}

func swapLine(l string) bool {
	f := strings.Fields(l)
	return len(f) > 2 && !strings.HasPrefix(f[0], "#") && f[2] == "swap"
}

// sysctlUndone matches a line of /etc/sysctl.conf, which is read last, that
// would cut the Pods off again.
var sysctlUndone = regexp.MustCompile(`^\s*net[./]ipv4[./](ip_forward\s*=\s*0|conf[./](all|default)[./](forwarding\s*=\s*0|rp_filter\s*=\s*1))\s*$`)

func machineAddrs() ([]netip.Addr, error) {
	list, err := net.InterfaceAddrs()
	if err != nil {
		return nil, err
	}
	var out []netip.Addr
	for _, a := range list {
		if p, err := netip.ParsePrefix(a.String()); err == nil {
			out = append(out, p.Addr().Unmap())
		}
	}
	return out, nil
}

func freeBytes(p string) (int64, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(p, &st); err != nil {
		return 0, err
	}
	return int64(st.Bavail) * int64(st.Bsize), nil // #nosec G115 -- the size of a real file system
}

// serverAnswers asks a name server for a name that no one has: "there is no
// such name" is an answer.
func serverAnswers(ctx context.Context, server string) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	res := &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, net.JoinHostPort(server, "53"))
	}}
	_, err := res.LookupHost(ctx, "name-server-check.invalid.")
	var dns *net.DNSError
	if errors.As(err, &dns) && dns.IsNotFound {
		return nil
	}
	return err
}

func newUUID() (string, error) {
	data, err := os.ReadFile("/proc/sys/kernel/random/uuid")
	return strings.TrimSpace(string(data)), err
}

// machineMain runs one of the four actions.
func machineMain(ctx context.Context, action string, args []string, stderr io.Writer) ([]string, error) {
	fs := flag.NewFlagSet("firstboot "+action, flag.ContinueOnError)
	fs.SetOutput(stderr)
	root := fs.String("root", "/", "the root folder of the machine")
	plan := fs.String("plan", "", "the plan: what the owner says about the machine; - reads it from the standard input")
	erase := fs.Bool("erase-data", false, "machine-remove: write the data disks with zeros too")
	owner := fs.String("installation", "", "machine-remove: only when the machine is this installation's; demanded with --erase-data when the machine names one")
	want := fs.String("want", "", "machine-content: the version of the node content")
	layerSum := fs.String("layer-sha256", "", "machine-content: the sum of the content's layer, which comes on the standard input")
	turnOn := fs.Bool("turn-on", false, "machine-encryption: encrypt between machines, on a cluster of one machine that did not")
	rotate := fs.Bool("rotate-key", false, "machine-encryption: give a cluster that encrypts with IPsec its next key")
	if err := fs.Parse(args); err != nil || fs.NArg() > 0 {
		return nil, errors.New(machineUsage)
	}
	if !slices.Contains([]string{"machine-check", "machine-prepare", machineContent, "machine-remove", machineEncryption}, action) {
		return nil, errors.New(machineUsage)
	}
	ctx, stop := hangUp(ctx)
	defer stop()
	m := newMachine(*root, stderr)
	guarded := false
	fs.Visit(func(f *flag.Flag) { guarded = guarded || f.Name == "installation" })
	if guarded && action != "machine-remove" {
		return nil, errors.New(machineUsage)
	}
	// A caller whose variable is not set asked for the guard and gave none.
	if guarded && strings.TrimSpace(*owner) == "" {
		return nil, errors.New("--installation is empty, so nothing was removed: name the installation that may be removed")
	}
	if action == machineContent {
		if *plan != "" || *erase || *turnOn || *rotate {
			return nil, errors.New(machineUsage)
		}
		return m.content(ctx, os.Stdin, *want, *layerSum)
	}
	if *want != "" || *layerSum != "" {
		return nil, errors.New(machineUsage)
	}
	if action == machineEncryption {
		if *plan != "" || *erase || (*turnOn && *rotate) {
			return nil, errors.New(machineUsage)
		}
		return m.encryption(ctx, *turnOn, *rotate)
	}
	if *turnOn || *rotate {
		return nil, errors.New(machineUsage)
	}
	if action == "machine-remove" {
		if *plan != "" {
			return nil, errors.New(machineUsage)
		}
		return m.removeOf(ctx, *owner, *erase)
	}
	if *plan == "" || *erase {
		return nil, errors.New(machineUsage)
	}
	var data []byte
	var err error
	if *plan == "-" {
		data, err = io.ReadAll(io.LimitReader(os.Stdin, 1<<20))
	} else {
		data, err = os.ReadFile(filepath.Clean(*plan)) // #nosec G304 -- the plan the caller names
	}
	if err != nil {
		return nil, err
	}
	p, err := parsePlan(data)
	if err != nil {
		return nil, err
	}
	if action == "machine-check" {
		rec, err := m.loadRecord()
		if err != nil {
			return nil, err
		}
		f := m.check(ctx, p, rec)
		if err := f.refusal(); err != nil {
			return f.lines(), err
		}
		return append(f.lines(), machineFits+": nothing was changed"), nil
	}
	return m.prepare(ctx, p)
}

// givenMachine tells whether the first boot runs on a machine its owner gave,
// and refuses one whose preparation is not finished.
func (b *boot) givenMachine() (bool, error) {
	rec, err := (&machine{root: b.root}).loadRecord()
	if err != nil || rec == nil {
		return false, err
	}
	if rec.Removing || rec.Kept {
		return true, errors.New("the installation was removed from the machine, or its removal has begun: run firstboot machine-remove until it answers " + machineRemoved + ", then machine-prepare")
	}
	if !rec.Ready {
		return true, errors.New("the machine is not prepared: run firstboot machine-prepare until it answers " + machineReady)
	}
	return true, nil
}

// hold is givenMachine for a run that changes the machine: a given one is held
// for this run alone, until the function it returns is called.
func (b *boot) hold() (func(), error) {
	given, err := b.givenMachine()
	if err != nil || !given {
		return func() {}, err
	}
	unlock, err := (&machine{root: b.root}).lock()
	if err != nil {
		return nil, err
	}
	// Judged again: a removal may have ended in between.
	if given, err = b.givenMachine(); err == nil && !given {
		err = errors.New("the machine is not prepared any more")
	}
	if err != nil {
		unlock()
		return nil, err
	}
	return unlock, nil
}
