package firstboot

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/etcdsnapshotkey"
)

// clusterPlaces are what the node content, k3s, the network and the first boot
// put on a machine, beside the files the record keeps. The check refuses a
// machine that has anything there; a folder that was there and empty is empty again.
var clusterPlaces = append([]string{
	"/etc/rancher", "/etc/cni", "/opt/cni", "/var/lib/cni", "/run/k3s", "/run/flannel", "/run/cilium", "/sys/fs/bpf/cilium",
	"/usr/local/bin/k3s", "/usr/local/bin/kubectl", "/usr/local/bin/crictl", "/usr/local/bin/ctr", "/usr/local/bin/helm",
	// Deleted and never run: they delete by pattern, on the owner's network too.
	"/usr/local/bin/k3s-killall.sh", "/usr/local/bin/k3s-uninstall.sh",
	"/etc/systemd/system/k3s.service", "/etc/systemd/system/k3s.service.env", "/etc/systemd/system/k3s.service.d",
	"/etc/sysctl.d/99-zzz-override_cilium.conf", "/etc/node-content", "/usr/local/share/node-content",
	"/var/log/pods", "/var/log/containers",
	// The first boot's document with its tokens, the seal key, a file of its step resolver.
	stagingDir, "/run/node-firstboot", "/etc/resolv.new",
	// The kit's own: the network's filter, and the rules for the owner's updates.
	"/var/lib/openova", updatesFile + ".dpkg-tmp",
	"/etc/apt/apt.conf.d/52unattended-upgrades-catalyst", "/etc/apt/apt.conf.d/52unattended-upgrades-catalyst.dpkg-tmp",
}, etcdsnapshotkey.Placed...) // the timer of the etcd snapshots

// updatesFile is the owner's, and the kit writes over it on a machine with
// apt: so the preparation writes it down, and the removal puts it back.
const updatesFile = "/etc/apt/apt.conf.d/20auto-upgrades"

// foundLeft names what this program could not take away or put back. With such
// a finding the removal never says that nothing is left.
const foundLeft = "left"

// emptiedPlaces are folders that go only when nothing is left in them.
var emptiedPlaces = []string{rancherDir, kubeletDir, volumesDir, "/etc/systemd/resolved.conf.d", "/usr/local/lib/sovereign-ops"}

// lastPlaces go when also the data on the disks is gone: this program, and the
// folder in which only the record is left by then.
var lastPlaces = []string{"/usr/local/bin/sovereign-ops", catalystDir}

// hostsMarker stands in the one line the cluster keeps in /etc/hosts
// (internal/nodehosts).
const hostsMarker = "# managed by bp-self-sovereign-cutover registry-pivot"

// clusterInterface matches the network's own interfaces, never the bridge of
// another container system of the owner.
var clusterInterface = regexp.MustCompile(`^(cilium_[a-z0-9]+|lxc_health|lxc[0-9a-f]{12})$`)

// remove takes away what the record says and what the cluster made.
func (m *machine) remove(ctx context.Context, erase bool) ([]string, error) {
	return m.removeOf(ctx, "", erase)
}

// eraseCall is the call that erases the data of the record's installation.
func (r *record) eraseCall() string {
	if r.Installation == "" {
		return "machine-remove --erase-data"
	}
	return fmt.Sprintf("machine-remove --installation=%q --erase-data", r.Installation)
}

// removeOf is remove, only when the machine is the named installation's.
func (m *machine) removeOf(ctx context.Context, installation string, erase bool) ([]string, error) {
	unlock, err := m.lock()
	if err != nil {
		return nil, err
	}
	defer unlock()
	rec, err := m.loadRecord()
	if err != nil {
		return nil, err
	}
	if installation != "" && rec != nil && rec.Installation != installation {
		return nil, fmt.Errorf("the machine carries the installation %q, not %q, so nothing was removed", rec.Installation, installation)
	}
	f := &findings{}
	if rec == nil {
		f.add("record", findingStated, "", "this program has changed nothing on this machine, so it takes nothing away", "")
		return append(f.lines(), machineRemoved+": nothing was changed"), nil
	}
	if fault := m.foreign(rec); fault != "" {
		f.add("record", findingRefused, "", fault+": nothing was removed", foreignRepair)
		return f.lines(), errors.New(fault + ", so nothing was removed")
	}
	if rec.Installation != "" {
		if erase && installation == "" {
			f.add("installation", findingRefused, rec.Installation, "the machine carries this installation, and its data is erased only by a call that names it: nothing was removed",
				"when it is the one you mean: "+rec.eraseCall())
			return f.lines(), fmt.Errorf("the machine carries the installation %q and the call names none, so nothing was removed", rec.Installation)
		}
		f.add("installation", findingStated, rec.Installation, "this is the installation that is removed", "")
	}
	if !rec.Kept {
		rec.Ready, rec.Removing = false, true
		if err := m.save(rec); err != nil {
			return nil, err
		}
		if err := m.removeCluster(ctx, f, rec); err != nil {
			return f.lines(), fmt.Errorf("%w (the next run of machine-remove continues here)", err)
		}
	}
	if erase {
		if err := m.eraseDisks(ctx, f, rec); err != nil {
			return f.lines(), err
		}
	}
	if err := m.dropUntouched(rec); err != nil {
		return f.lines(), err
	}
	m.statHome(f)
	m.statSSH(f)
	if len(rec.Disks) > 0 {
		var all, names []string
		for _, r := range rec.Disks {
			all = append(all, r.Name)
			if d, err := m.disk(r.Name); err != nil || !m.emptied(ctx, d, r) {
				names = append(names, r.Name)
			}
		}
		seal, last := "", "the cluster is gone, the data is kept"
		if m.exists(sealDir) {
			seal = "; the key that opens the secret store in it is kept in " + sealDir + ": save it with the data, without it nobody can open that store"
		}
		if names == nil { // the owner erased every one himself
			last = "the cluster is gone, and its disks are empty"
			f.add("data", findingStated, strings.Join(all, " "), "nothing is on the disks of the installation any more, and the record "+machineRecord+" still names them",
				rec.eraseCall()+" ends it: it deletes the record and the key of the secret store ("+sealDir+")")
		} else {
			f.add("data", findingStated, strings.Join(names, " "), "the data of the Applications' volumes is still there (file system kube-volumes), and the record "+machineRecord+" names it"+seal,
				"when it is not needed any more: "+rec.eraseCall())
		}
		if err := m.keepOnly(&record{Machine: rec.Machine, NodeIP: rec.NodeIP, Installation: rec.Installation, Before: rec.Before, Disks: rec.Disks, Kept: true}, true); err != nil {
			return f.lines(), err
		}
		return append(f.lines(), removedLine(f, last)), nil
	}
	if m.exists(sealDir) {
		f.add("data", findingStated, "", "the key of the secret store ("+sealDir+") is deleted with the data", "")
	}
	// The record goes last: a run that breaks off before is continued by it.
	if err := m.keepOnly(rec, false); err != nil {
		return f.lines(), err
	}
	for _, p := range lastPlaces {
		if err := m.clear(p); err != nil {
			return f.lines(), err
		}
	}
	return append(f.lines(), removedLine(f, nothingLeft)), nil
}

const nothingLeft = "nothing of the cluster is left"

// removedLine ends a removal with what is so. Never nothingLeft beside a
// finding that names something: then the line names it too.
func removedLine(f *findings, what string) string {
	var left []string
	for _, x := range *f {
		if x.Check == foundLeft {
			left = append(left, x.Subject)
		}
	}
	if left != nil {
		if what == nothingLeft {
			what = "the cluster is gone"
		}
		what += ", and the findings \"" + foundLeft + "\" name what this program did not take away: " + strings.Join(left, ", ")
	}
	return machineRemoved + ": " + what
}

func (m *machine) removeCluster(ctx context.Context, f *findings, rec *record) error {
	unit := m.exists("/etc/systemd/system/k3s.service")
	if unit {
		if err := m.run(ctx, "systemctl", "stop", "k3s"); err != nil {
			return err
		}
	}
	if err := m.again(ctx, m.endContainers); err != nil {
		return err
	}
	if err := m.again(ctx, m.endShims); err != nil {
		return err
	}
	// Only now can no Job lay the timer again.
	timer := m.exists("/etc/systemd/system/" + etcdsnapshotkey.TimerUnit)
	for _, u := range []string{etcdsnapshotkey.TimerUnit, etcdsnapshotkey.ServiceUnit} {
		if m.exists("/etc/systemd/system/" + u) {
			if err := m.run(ctx, "systemctl", "stop", u); err != nil {
				return err
			}
		}
	}
	// A volume of an Application is mounted into its Pod's folder. Deleting
	// the folder while it is would delete the data: so every mount goes
	// first, and is read back, before anything is deleted.
	if err := m.unmountBelow(ctx, append([]string{"/run/k3s", "/run/cilium"}, dataDirs...)); err != nil {
		return err
	}
	if unit {
		if err := m.run(ctx, "systemctl", "disable", "k3s"); err != nil {
			return err
		}
	}
	if timer {
		if err := m.run(ctx, "systemctl", "disable", etcdsnapshotkey.TimerUnit); err != nil {
			return err
		}
	}
	if err := m.removeNetwork(ctx); err != nil {
		return err
	}
	// The first boot's tokens and values. They must not wait for the disks: one
	// can be refused, and an erase takes hours and can break off.
	if err := m.keepOnly(rec, true); err != nil {
		return err
	}
	if err := m.releaseDisks(ctx, f, rec); err != nil {
		return err
	}
	for _, p := range clusterPlaces {
		if slices.Contains(rec.Before, p) {
			if err := m.empty(p); err != nil {
				return err
			}
		} else if err := m.clear(p); err != nil {
			return err
		}
	}
	if err := m.clearHome(rec); err != nil {
		return err
	}
	restart, err := m.undo(ctx, f, rec)
	if err != nil {
		return err
	}
	for _, p := range emptiedPlaces {
		if !slices.Contains(rec.Before, p) && !m.filled(p) {
			if err := m.clear(p); err != nil {
				return err
			}
		}
	}
	if left := m.leftovers(ctx, rec); left != nil {
		for _, x := range left {
			f.add(foundLeft, findingRefused, x, "it is left of the cluster", "run machine-remove again; when it stays, look for what uses it, end that and run it once more")
		}
		return fmt.Errorf("this is left of the cluster: %s", strings.Join(left, ", "))
	}
	reason := "kernel modules that were loaded, kernel settings, the network's policy routes (ip rule), its IPsec entries (ip xfrm) and the network name spaces of the Pods (/run/netns) stay in memory until the next restart"
	if restart {
		reason += ", and the kernel line is as it was before only from then on"
	}
	f.add("restart", findingStated, "", reason, "")
	return nil
}

// endContainers kills every process of the Pods, so that nothing holds their
// mounts, and fails while one lives. It works on every kernel; cgroup.kill
// came with 5.14 only.
func (m *machine) endContainers() error {
	found := 0
	for _, g := range []string{"kubepods.slice", "kubepods"} {
		top := m.path("/sys/fs/cgroup/" + g)
		if err := filepath.WalkDir(top, func(p string, d fs.DirEntry, err error) error {
			if errors.Is(err, fs.ErrNotExist) {
				return nil // a group goes with its last process
			}
			if err != nil || d.Name() != "cgroup.procs" {
				return err
			}
			data, err := os.ReadFile(p) // #nosec G304 -- the kernel's own list of the Pods' processes
			if err != nil {
				if errors.Is(err, fs.ErrNotExist) || errors.Is(err, unix.ENODEV) {
					return nil
				}
				return err
			}
			for _, w := range strings.Fields(string(data)) {
				pid, err := strconv.Atoi(w)
				if err != nil || pid < 2 {
					continue
				}
				found++
				if err := m.kill(pid); err != nil && !errors.Is(err, unix.ESRCH) {
					return err
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}
	if found > 0 {
		return fmt.Errorf("%d processes of the containers are still ending", found)
	}
	return nil
}

// shimsDir holds the programs k3s unpacked for itself.
const shimsDir = rancherDir + "/k3s/data"

// endShims kills the programs that held k3s' containers. They run in the group
// of k3s' own unit, which a stop of the unit leaves alive. One of another
// container system is another file, also where a container shows it under the
// same path: so the file itself is compared, not only its name.
func (m *machine) endShims() error {
	list, err := os.ReadDir(m.path("/proc"))
	if err != nil {
		return err
	}
	found := 0
	for _, e := range list {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid < 2 {
			continue
		}
		exe := m.path("/proc/" + e.Name() + "/exe")
		file, err := os.Readlink(exe)
		if err != nil || !below(file, m.path(shimsDir)) || !strings.HasPrefix(path.Base(file), "containerd-shim") {
			continue // it ended, or it is a part of the kernel or somebody else's
		}
		runs, errRuns := os.Stat(exe)
		ours, errOurs := os.Stat(file)
		if errRuns != nil || errOurs != nil || !os.SameFile(runs, ours) {
			continue
		}
		found++
		if err := m.kill(pid); err != nil && !errors.Is(err, unix.ESRCH) {
			return err
		}
	}
	if found > 0 {
		return fmt.Errorf("%d programs that held the containers are still ending", found)
	}
	return nil
}

func below(p, dir string) bool { return strings.HasPrefix(p, strings.TrimSuffix(dir, "/")+"/") }

// unmountBelow takes every mount below dirs away, the deepest first, and
// fails while one is left.
func (m *machine) unmountBelow(ctx context.Context, dirs []string) error {
	return m.again(ctx, func() error {
		points, err := m.mountsBelow(dirs)
		if err != nil {
			return err
		}
		for _, p := range points {
			if err := m.run(ctx, "umount", m.path(p)); err != nil {
				m.logf("%v", err)
			}
		}
		if points, err = m.mountsBelow(dirs); err != nil {
			return err
		}
		if len(points) > 0 {
			return fmt.Errorf("still in use, so nothing was deleted: %s", strings.Join(points, ", "))
		}
		return nil
	})
}

func (m *machine) mountsBelow(dirs []string) ([]string, error) {
	list, err := m.mounts()
	if err != nil {
		return nil, err
	}
	var out []string
	for _, x := range list {
		if slices.ContainsFunc(dirs, func(d string) bool { return below(x.point, d) }) {
			out = append(out, x.point)
		}
	}
	slices.Sort(out)
	slices.Reverse(out)
	return out, nil
}

// clear deletes p, and refuses while anything is mounted at it or below it.
func (m *machine) clear(p string) error {
	list, err := m.mounts()
	if err != nil {
		return err
	}
	for _, x := range list {
		if x.point == p || below(x.point, p) {
			return fmt.Errorf("%s is mounted, so %s was not deleted", x.point, p)
		}
	}
	return os.RemoveAll(m.path(p))
}

// empty deletes what is in the folder p and leaves the folder.
func (m *machine) empty(p string) error {
	list, err := os.ReadDir(m.path(p))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, e := range list {
		if err := m.clear(path.Join(p, e.Name())); err != nil {
			return err
		}
	}
	return nil
}

// trafficFilter is a program of the cluster's network on a card of the
// machine; its place on the card is its preference.
var trafficFilter = regexp.MustCompile(`\bpref (\d+) bpf\b.*\bcil_`)

// trafficFilters are the arguments that name each of them to tc.
func (m *machine) trafficFilters(ctx context.Context) [][]string {
	if !m.program("tc") {
		return nil
	}
	var out [][]string
	list, _ := os.ReadDir(m.path("/sys/class/net"))
	for _, e := range list {
		for _, way := range []string{"ingress", "egress"} {
			// A card without any filter answers with an error.
			text, _ := m.ask(ctx, "tc", "filter", "show", "dev", e.Name(), way)
			for _, l := range strings.Split(text, "\n") {
				if x := trafficFilter.FindStringSubmatch(l); x != nil {
					out = append(out, []string{"dev", e.Name(), way, "pref", x[1]})
				}
			}
		}
	}
	return out
}

func (m *machine) removeNetwork(ctx context.Context) error {
	for _, name := range m.interfaces() {
		// The other end of a pair goes with the first.
		if !m.exists("/sys/class/net/" + name) {
			continue
		}
		if err := m.run(ctx, "ip", "link", "delete", name); err != nil {
			m.logf("%v", err) // what is left is looked for at the end
		}
	}
	for _, x := range m.trafficFilters(ctx) {
		if err := m.run(ctx, "tc", append([]string{"filter", "del"}, x...)...); err != nil {
			m.logf("%v", err)
		}
	}
	for _, p := range []string{"iptables", "ip6tables"} {
		if !m.program(p + "-save") {
			continue
		}
		out, err := m.r.Run(ctx, Cmd{Name: p + "-save", Capture: true})
		if err != nil {
			return fmt.Errorf("%s-save: %w", p, err)
		}
		var keep []string
		lines := strings.Split(string(out), "\n")
		for _, l := range lines {
			if !strings.Contains(l, "CILIUM_") && !strings.Contains(l, "KUBE-") {
				keep = append(keep, l)
			}
		}
		if len(keep) == len(lines) {
			continue
		}
		if _, err := m.r.Run(ctx, Cmd{Name: p + "-restore", Stdin: []byte(strings.Join(keep, "\n"))}); err != nil {
			return fmt.Errorf("%s-restore: %w", p, err)
		}
	}
	return nil
}

func (m *machine) interfaces() []string {
	list, _ := os.ReadDir(m.path("/sys/class/net"))
	var out []string
	for _, e := range list {
		if clusterInterface.MatchString(e.Name()) {
			out = append(out, e.Name())
		}
	}
	return out
}

// toClear tells whether the part still holds the cluster's own state.
func (p recordPart) toClear() bool { return p.Formatted && p.Mount != volumesDir && !p.Cleared }

// releaseDisks deletes the cluster's own state from the disks, leaves the
// volumes' file system as it is, and takes all of them out of the machine.
func (m *machine) releaseDisks(ctx context.Context, f *findings, rec *record) error {
	for i := range rec.Disks {
		r := &rec.Disks[i]
		d, err := m.disk(r.Name)
		if err != nil {
			f.add(foundLeft, findingStated, r.Name, "the machine does not have this disk any more: what is on it was not deleted", "")
			continue
		}
		if slices.ContainsFunc(r.Parts, func(p recordPart) bool { return p.toClear() }) {
			if fault := m.diskFault(ctx, d, *r); fault != "" {
				if m.emptied(ctx, d, *r) {
					continue // the owner erased it himself, as this program told him
				}
				repair := "bring the installation's own disk back, or take this one out of the machine, and run machine-remove again"
				// An erase by hand is named only where emptied accepts the disk after it.
				switch {
				case m.anotherDisk(d, *r) != "":
				case r.Hardware != "":
					repair += "; or, when nothing on this one is needed, also no data of the Applications, unmount its partitions first, erase it yourself (blkdiscard --zeroout " + r.Name + "; add --force only when it refuses because of what is on the disk, never when the disk is in use) and run machine-remove again, with --erase-data only when the data on every disk of the installation may go"
				default:
					repair += "; to erase it yourself is no way on here: it has no identity of its own, so this program cannot tell it, empty, from another disk"
				}
				f.add("disk", findingRefused, r.Name, fault+": nothing on it was written", repair)
				return fmt.Errorf("%s: %s, so nothing on it was deleted", r.Name, fault)
			}
		}
		for j := range r.Parts {
			p := &r.Parts[j]
			kernel := partitionName(d.kernel, j+1)
			if p.toClear() {
				if err := m.mountPart(ctx, kernel, *p, "UUID="+p.UUID, m.path(p.Mount)); err != nil {
					return err
				}
				if err := m.empty(p.Mount); err != nil {
					return err
				}
				p.Cleared = true
				if err := m.save(rec); err != nil {
					return err
				}
			}
			on, err := m.mountedPart(kernel, *p)
			if err != nil {
				return err
			}
			if on {
				if err := m.again(ctx, func() error { return m.run(ctx, "umount", m.path(p.Mount)) }); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// emptied tells whether d is the installation's own disk, by what the disk says
// it is, and nothing is on it any more.
func (m *machine) emptied(ctx context.Context, d disk, r recordDisk) bool {
	if r.Hardware == "" || m.anotherDisk(d, r) != "" || m.diskUsed(d.kernel) != "" {
		return false
	}
	if err := m.reread(ctx, m.path("/dev/"+d.kernel)); err != nil {
		return false
	}
	_, reason, _ := m.unfitDisk(r.Name)
	return reason == ""
}

// undo puts back what the preparation changed, and tells whether the machine
// needs a restart for it.
func (m *machine) undo(ctx context.Context, f *findings, rec *record) (bool, error) {
	for _, file := range []string{"/etc/fstab", "/etc/sysctl.conf"} {
		if _, err := m.edit(file, func(l string) string { return strings.TrimPrefix(l, muted) }); err != nil {
			return false, err
		}
	}
	if err := m.dropLines("/etc/fstab", func(l string) bool {
		return slices.ContainsFunc(rec.Disks, func(d recordDisk) bool {
			return slices.ContainsFunc(d.Parts, func(p recordPart) bool { return strings.HasPrefix(l, "UUID="+p.UUID+" ") })
		})
	}); err != nil {
		return false, err
	}
	if err := m.dropLines("/etc/hosts", func(l string) bool { return strings.Contains(l, hostsMarker) }); err != nil {
		return false, err
	}
	for _, k := range rec.Files {
		if err := m.restore(k); err != nil {
			return false, fmt.Errorf("%s: %w", k.Path, err)
		}
	}
	if !rec.has(updatesFile) && m.exists(updatesFile) {
		f.add(foundLeft, findingStated, updatesFile, "the cluster switches the machine's own updates off in this file, and the program that prepared the machine did not write down what it said before",
			"look into it, and switch the updates on again when you want them")
	}
	restart, err := m.undoKernelLine(ctx, f, rec)
	if err != nil {
		return false, err
	}
	if rec.Enforcing {
		if err := os.WriteFile(m.path("/sys/fs/selinux/enforce"), []byte("1"), 0o600); err != nil {
			return false, err
		}
	}
	if err := m.run(ctx, "systemctl", "daemon-reload"); err != nil {
		return false, err
	}
	for unit, verb := range map[string]string{"systemd-resolved": "restart", "NetworkManager": "reload"} {
		if m.active(ctx, unit) {
			if err := m.run(ctx, "systemctl", verb, unit); err != nil {
				return false, err
			}
		}
	}
	if rec.SwapOff && !m.swapInUse() {
		if err := m.run(ctx, "swapon", "-a"); err != nil {
			return false, err
		}
	}
	for _, c := range rec.Copies {
		if err := m.clear(c.Copy); err != nil {
			return false, err
		}
	}
	return restart, nil
}

func (m *machine) restore(k keptFile) error {
	p := m.path(k.Path)
	if !k.Existed {
		if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	if k.Link == "" {
		if st, err := os.Lstat(p); err == nil && st.Mode() == k.Mode && m.text(k.Path) == string(k.Data) {
			return nil // as it was
		}
		return replaceFile(p, k.Data, k.Mode)
	}
	if at, err := os.Readlink(p); err == nil && at == k.Link {
		return nil
	}
	next := p + ".kube-next"
	if err := os.Remove(next); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := os.Symlink(k.Link, next); err != nil {
		return err
	}
	return os.Rename(next, p)
}

// leftovers looks at the machine once more, whatever the steps said.
func (m *machine) leftovers(ctx context.Context, rec *record) []string {
	var out []string
	for _, p := range slices.Concat(clusterPlaces, dataDirs) {
		if m.exists(p) && !slices.Contains(rec.Before, p) {
			out = append(out, p)
		}
	}
	for _, p := range slices.Concat(clusterPlaces, dataDirs) {
		if slices.Contains(rec.Before, p) && m.filled(p) {
			out = append(out, p)
		}
	}
	if hosts, err := m.read("/etc/hosts"); err != nil || strings.Contains(hosts, hostsMarker) {
		out = append(out, "a line in /etc/hosts")
	}
	for _, x := range m.trafficFilters(ctx) {
		out = append(out, "a traffic filter ("+strings.Join(x, " ")+")")
	}
	return append(out, m.interfaces()...)
}

// dropUntouched forgets the disks that were claimed and never written.
func (m *machine) dropUntouched(rec *record) error {
	var keep []recordDisk
	for _, r := range rec.Disks {
		if !r.Partitioned && !r.Erasing {
			if d, reason, _ := m.unfitDisk(r.Name); reason == "" && m.anotherDisk(d, r) == "" {
				continue
			}
		}
		keep = append(keep, r)
	}
	if len(keep) == len(rec.Disks) {
		return nil
	}
	rec.Disks = keep
	return m.save(rec)
}

// keepOnly leaves nothing in the program's own folder but the record and, with
// the data, the key that opens the secret store in it.
func (m *machine) keepOnly(rec *record, seal bool) error {
	if err := m.save(rec); err != nil {
		return err
	}
	for _, dir := range []string{catalystDir, stateDir} {
		list, err := os.ReadDir(m.path(dir))
		if err != nil {
			return err
		}
		for _, e := range list {
			p := path.Join(dir, e.Name())
			if p == stateDir || p == machineRecord || (seal && p == sealDir) {
				continue
			}
			if err := m.clear(p); err != nil {
				return err
			}
		}
	}
	return nil
}
