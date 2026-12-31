package firstboot

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// The folders of the cluster that lie on the data disks.
const (
	rancherDir = "/var/lib/rancher"
	kubeletDir = "/var/lib/kubelet"
	volumesDir = "/opt/local-path-provisioner"
)

var dataDirs = []string{rancherDir, kubeletDir, volumesDir}

// clusterTraces are places a cluster of anybody leaves on a machine.
var clusterTraces = []string{catalystDir, "/etc/rancher", rancherDir, kubeletDir, volumesDir, "/etc/kubernetes", "/var/lib/etcd", "/etc/cni/net.d", "/var/lib/cni",
	"/usr/local/bin/k3s", "/usr/bin/kubelet", "/etc/systemd/system/k3s.service", "/etc/systemd/system/k3s-agent.service"}

// kernelModules are those the network and the container runtime need
// (Cilium 1.20, system requirements). WireGuard is judged on its own.
var kernelModules = strings.Fields("overlay br_netfilter cls_bpf sch_ingress sch_fq xt_socket xt_TPROXY xt_CT xt_mark xt_comment ip_tables iptable_nat iptable_mangle iptable_filter iptable_raw veth dummy")

var neededPrograms = strings.Fields("systemctl modprobe sysctl mount umount swapoff swapon ip iptables curl jq tar gzip sfdisk mkfs.ext4 blockdev blkdiscard blkid udevadm timedatectl")

// What the cluster listens on, on the machine's own network.
var clusterPortsUDP = []int{53, 8472, 51871}
var clusterPorts = []int{53, 80, 443, 2379, 2380, 2381, 4240, 4244, 4245, 5001, 6443, 6444, 9878, 9879, 9890, 9891, 9964, 10010, 10248, 10249, 10250, 10256, 10257, 10258, 10259}

var nodeName = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]{0,61}[a-z0-9])?$`)

// check looks at the machine and changes nothing. rec is what an earlier run
// recorded: what this program made is not held against the machine.
func (m *machine) check(ctx context.Context, p machinePlan, rec *record) findings {
	f := &findings{}
	m.checkEarlier(f, p, rec)
	m.checkPlaces(f)
	m.checkArchitecture(f, p)
	m.checkControlGroups(f, rec)
	m.checkModules(ctx, f)
	m.checkLimits(f)
	m.checkSecurityModule(f, p)
	m.checkFirewall(ctx, f)
	m.checkPrograms(ctx, f)
	m.checkAddress(f, p)
	m.checkNetworks(ctx, f, p, rec)
	m.checkCards(ctx, f)
	m.checkNameServers(ctx, f, p)
	m.checkSwap(f)
	m.checkMounts(f, rec)
	m.checkRoom(f, p, rec)
	m.checkPorts(f, rec)
	m.checkDisks(f, p, rec)
	return *f
}

func (m *machine) checkEarlier(f *findings, p machinePlan, rec *record) {
	const c = "earlier-cluster"
	switch {
	case rec != nil && m.foreign(rec) != "":
		f.add(c, findingRefused, "", m.foreign(rec), foreignRepair)
		return
	case rec != nil && rec.Removing:
		f.add(c, findingRefused, "", "a removal has begun on this machine and has not ended", "run machine-remove until it answers "+machineRemoved)
		return
	case rec != nil && rec.Kept:
		f.add(c, findingRefused, "", "an installation was removed from this machine and its data was kept on the disks",
			"save what you need from the disks, then run "+rec.eraseCall())
		return
	case rec != nil && rec.Installation != p.Installation:
		f.add(c, findingRefused, rec.Installation, "the machine was made fit for another installation, which may run on it",
			"give a machine of its own, or run machine-remove first when that installation is not needed any more")
		return
	case rec != nil && rec.NodeIP != p.NodeIP:
		f.add(c, findingRefused, rec.NodeIP, "the earlier run was made for another address of the machine",
			"give the address of the earlier run, or run machine-remove first")
		return
	case rec != nil:
		f.add(c, findingOK, "", "an earlier run is continued", "")
		return
	}
	found := false
	for _, t := range clusterTraces {
		if m.filled(t) {
			found = true
			f.add(c, findingRefused, t, "the machine carries a cluster, or what is left of one, that this program did not make",
				"remove that cluster with its own uninstall program, or give a machine without one")
		}
	}
	// What the installation puts there replaces what is there, and its removal
	// takes it away again: so the owner's own must not lie in it.
	for _, p := range slices.Concat(clusterPlaces, homeFolders) {
		if m.filled(p) && !slices.ContainsFunc(clusterTraces, func(t string) bool { return (t == p || below(t, p) || below(p, t)) && m.filled(t) }) {
			found = true
			f.add(c, findingRefused, p, "the installation puts its own there and would replace what the machine has", "move it aside (mv "+p+" "+p+".mine), or take away the package it belongs to")
		}
	}
	if !found {
		f.add(c, findingOK, "", "", "")
	}
}

// checkPlaces refuses a data folder that is reached over a link: a mount shows
// under the real path, and k3s would be held up for one that never comes.
func (m *machine) checkPlaces(f *findings) {
	for _, p := range append([]string{"/var", "/var/lib", "/opt", catalystDir}, dataDirs...) {
		if st, err := os.Lstat(m.path(p)); err == nil && st.Mode()&os.ModeSymlink != 0 {
			f.add("places", findingRefused, p, "it is a link, and the data disks are mounted there or below it", "make it a folder of its own")
		}
	}
}

func (m *machine) checkArchitecture(f *findings, p machinePlan) {
	const c = "architecture"
	switch {
	case m.arch != "amd64" && m.arch != "arm64":
		f.add(c, findingRefused, m.arch, "there is no content for this kind of processor", "give a machine with an amd64 or arm64 processor")
	case m.arch != p.Architecture:
		f.add(c, findingRefused, m.arch, "the installation was chosen for "+p.Architecture, "choose the architecture "+m.arch+" for this machine")
	case m.pageSize != 4096:
		f.add(c, findingRefused, fmt.Sprintf("memory pages of %d bytes", m.pageSize), "parts of the platform run only with pages of 4096 bytes", "start the machine with its kernel of 4 KiB pages")
	default:
		f.add(c, findingOK, m.arch, "", "")
	}
}

func (m *machine) checkControlGroups(f *findings, rec *record) {
	const c = "control-groups"
	for _, w := range strings.Fields(m.text("/proc/cmdline")) {
		if off, ok := strings.CutPrefix(w, "cgroup_disable="); ok {
			for _, name := range strings.Split(off, ",") {
				if slices.Contains([]string{"cpuset", "cpu", "io", "memory", "pids"}, name) {
					f.add(c, findingRefused, w, "the kernel line switches off a controller that Kubernetes needs", "take "+w+" out of the kernel line and restart the machine")
					return
				}
			}
		}
	}
	if m.exists("/sys/fs/cgroup/cgroup.controllers") {
		have := strings.Fields(m.text("/sys/fs/cgroup/cgroup.controllers"))
		for _, name := range []string{"cpuset", "cpu", "io", "memory", "pids"} {
			if !slices.Contains(have, name) {
				f.add(c, findingRefused, name, "the kernel does not offer this controller", "start the machine with a kernel that has it")
				return
			}
		}
		m.checkNextStart(f, c)
		return
	}
	menu, err := m.bootMenu()
	if err == nil {
		// The menu as it is must start this system as it runs: only then is
		// its layout understood, and a new one can be judged by it.
		fault := m.menuFault(menu, m.text(menu), false, true)
		if fault != "" && m.menuFault(menu, m.text(menu), true, true) != "" {
			err = errors.New(fault)
		}
	}
	if err == nil && rec != nil && rec.MenuBoot != "" && rec.MenuBoot != m.bootID() && m.menuFault(menu, m.text(menu), true, true) == "" {
		f.add(c, findingRefused, "version 1", "the machine was restarted after its boot menu was written and still runs version 1: it did not start from that menu",
			"put the word "+kernelWord+" into the kernel line the machine really starts with, and restart it")
		return
	}
	if err != nil {
		f.add(c, findingRefused, "version 1", "Kubernetes needs version 2, and the boot menu cannot be written by this program: "+err.Error(),
			"put the word "+kernelWord+" into the kernel line yourself, and restart the machine")
		return
	}
	f.add(c, findingChange, "version 1", "the word "+kernelWord+" is added to the kernel line in "+menu+", when the new menu differs in nothing else; the machine needs one restart", "")
}

// checkNextStart judges a machine that runs version 2 by its next start: see
// hierarchyWord for the rule.
func (m *machine) checkNextStart(f *findings, c string) {
	const two = "version 2"
	runs := hierarchyWord(strings.Fields(m.text("/proc/cmdline")))
	next, err := m.nextHierarchyWord()
	switch {
	case err != nil && runs != "":
		// Not a refusal: where the entries lie in files of their own, an owner
		// who wrote the word himself, as this check asks for, could never pass.
		f.add(c, findingStated, two, "the machine runs it by the word "+runs+" on its kernel line, and this program cannot read whether the next start has the word too: "+err.Error(),
			"make sure that the entry that starts by default holds the word "+kernelWord+", and GRUB_CMDLINE_LINUX in /etc/default/grub too, from which the next menu is made")
	case next != "" && !startsVersionTwo(next):
		// The owner wrote this word, or his system did. This program adds one
		// word and takes the same one out again; it never takes out or turns
		// round a word of somebody else, and beside it its own word would
		// leave a line that says both. So he is asked, before anything changes.
		f.add(c, findingRefused, next, "the machine runs version 2, and its boot menu starts it with version 1 the next time, which Kubernetes does not run on",
			"take the word "+next+" out of /etc/default/grub and of the boot menu")
	case runs != "" && next != "" && hierarchyWord(m.sourceWords()) == "":
		f.add(c, findingStated, two, "the machine runs it by the word "+runs+", the boot menu has the word, and /etc/default/grub has not: the next menu, which a new kernel package writes, would start version 1",
			"put the word "+kernelWord+" into GRUB_CMDLINE_LINUX in /etc/default/grub")
	case runs == "" || next != "":
		f.add(c, findingOK, two, "", "")
	default:
		menu, err := m.bootMenu()
		if err == nil {
			if fault := m.menuFault(menu, m.text(menu), false, true); fault != "" {
				err = errors.New(fault)
			}
		}
		if err != nil {
			f.add(c, findingRefused, two, "the machine runs it by the word "+runs+" on its kernel line, the boot menu lacks the word, so the next start brings version 1, and this program cannot write the menu: "+err.Error(),
				"put the word "+kernelWord+" into the kernel line of the entry that starts by default yourself, and into GRUB_CMDLINE_LINUX in /etc/default/grub, from which the next menu is made")
			return
		}
		f.add(c, findingChange, two, "the boot menu lacks the word "+kernelWord+" that the machine runs with, so the next start would bring version 1: it is added to the kernel line in "+menu+", when the new menu differs in nothing else; no restart is needed", "")
	}
}

func (m *machine) bootID() string {
	return strings.TrimSpace(m.text("/proc/sys/kernel/random/boot_id"))
}

// menuProgram is the program that writes the boot menu.
func (m *machine) menuProgram() string {
	for _, p := range []string{"grub2-mkconfig", "grub-mkconfig"} {
		if m.program(p) {
			return p
		}
	}
	return ""
}

var grubLine = regexp.MustCompile(`^GRUB_CMDLINE_LINUX="([^"]*)"\s*$`)

// menuFile is the one file the machine starts from. A file that only points to
// another one is not it.
func (m *machine) menuFile() (string, error) {
	files := []string{"/boot/grub2/grub.cfg", "/boot/grub/grub.cfg"}
	for _, dir := range []string{"/boot/efi/EFI", "/boot/EFI"} {
		list, _ := os.ReadDir(m.path(dir))
		for _, e := range list {
			files = append(files, path.Join(dir, e.Name(), "grub.cfg"))
		}
	}
	var found []string
	for _, p := range files {
		text := m.text(p)
		if strings.Contains(text, "blscfg") {
			return "", errors.New("its entries lie in files of their own (blscfg)")
		}
		if strings.Contains(text, "menuentry") {
			found = append(found, p)
		}
	}
	if len(found) != 1 {
		return "", fmt.Errorf("%d menus were found, one is expected", len(found))
	}
	return found[0], nil
}

// bootMenu is the menuFile, when this program can write it.
func (m *machine) bootMenu() (string, error) {
	menu, err := m.menuFile()
	if err != nil {
		return "", err
	}
	if m.menuProgram() == "" {
		return "", errors.New("the program grub2-mkconfig is missing")
	}
	n := 0
	for _, l := range strings.Split(m.text("/etc/default/grub"), "\n") {
		if grubLine.MatchString(l) {
			n++
		}
	}
	if n != 1 {
		return "", errors.New(`/etc/default/grub has not exactly one line GRUB_CMDLINE_LINUX="..."`)
	}
	return menu, nil
}

func (m *machine) checkModules(ctx context.Context, f *findings) {
	const c = "kernel-modules"
	if !m.program("modprobe") {
		return // the programs' check refuses it
	}
	var missing []string
	for _, mod := range kernelModules {
		if m.run(ctx, "modprobe", "-n", "-q", mod) != nil {
			missing = append(missing, mod)
		}
	}
	if missing != nil {
		f.add(c, findingRefused, strings.Join(missing, " "), "the kernel does not have these modules", "install the package with the kernel's further modules, or start the machine with a kernel that has them")
	} else {
		f.add(c, findingOK, "", "", "")
	}
	if m.run(ctx, "modprobe", "-n", "-q", "wireguard") != nil {
		f.add("wireguard", findingStated, "", "this kernel cannot encrypt the traffic between machines; one machine has none, and a second machine cannot join while this is so", "")
	}
}

var (
	limitLine = regexp.MustCompile(`^\s*-?\s*fs[./]inotify[./](max_\w+)\s*=\s*(\d+)\s*$`)
	limits    = map[string]int{"max_user_instances": 8192, "max_user_watches": 1048576, "max_queued_events": 16384}
)

// checkLimits names a file of the owner that sets a limit of the kernel's file
// watches back at every start, because it is read after this program's.
func (m *machine) checkLimits(f *findings) {
	files := []string{"/etc/sysctl.conf"}
	for _, dir := range []string{"/etc/sysctl.d", "/run/sysctl.d", "/usr/lib/sysctl.d"} {
		list, _ := os.ReadDir(m.path(dir))
		for _, e := range list {
			if strings.HasSuffix(e.Name(), ".conf") && e.Name() > path.Base(sysctlFile) {
				files = append(files, path.Join(dir, e.Name()))
			}
		}
	}
	for _, file := range files {
		for _, l := range strings.Split(m.text(file), "\n") {
			x := limitLine.FindStringSubmatch(l)
			if x == nil {
				continue
			}
			if n, err := strconv.Atoi(x[2]); err == nil && n < limits[x[1]] {
				f.add("file-watch-limits", findingStated, file, fmt.Sprintf("it sets fs.inotify.%s to %d at every start, after this program's own file, and the cluster needs %d", x[1], n, limits[x[1]]),
					"raise the number there, or take the line out")
			}
		}
	}
}

func seConfig(text string) string {
	for _, l := range strings.Split(text, "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(l), "SELINUX="); ok {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func (m *machine) checkSecurityModule(f *findings, p machinePlan) {
	now := strings.TrimSpace(m.text("/sys/fs/selinux/enforce")) == "1"
	later := m.exists("/sys/fs/selinux/enforce") && seConfig(m.text("/etc/selinux/config")) == "enforcing"
	switch {
	case !now && !later:
		f.add("security-module", findingOK, "", "", "")
	case p.SELinuxPermissive:
		f.add("security-module", findingChange, "SELinux", "it is set to permissive, now and after a restart: it still writes down what it would refuse", "")
	default:
		f.add("security-module", findingRefused, "SELinux enforcing", "the cluster has no policy for this system, so SELinux would stop it", "allow SELinux to be permissive in the plan (selinuxPermissive), or give a machine without SELinux")
	}
}

func (m *machine) checkFirewall(ctx context.Context, f *findings) {
	if !m.program("systemctl") {
		return
	}
	found := false
	for _, unit := range []string{"firewalld", "ufw", "nftables"} {
		if m.active(ctx, unit) || m.run(ctx, "systemctl", "is-enabled", "-q", unit) == nil {
			found = true
			f.add("firewall", findingRefused, unit, "it removes the rules of the cluster's network", "let the network in front of the machine admit only what is needed (the runbook of one server that exists already names it), then run systemctl disable --now "+unit)
		}
	}
	if !found {
		f.add("firewall", findingOK, "", "", "")
	}
}

func (m *machine) checkPrograms(ctx context.Context, f *findings) {
	var missing []string
	for _, p := range neededPrograms {
		if !m.program(p) {
			missing = append(missing, p)
		}
	}
	if missing != nil {
		f.add("programs", findingRefused, strings.Join(missing, " "), "the machine lacks programs the installation uses", "install them from the packages of the machine's own system")
	} else {
		f.add("programs", findingOK, "", "", "")
	}
	if !m.program("timedatectl") {
		return
	}
	if out, err := m.ask(ctx, "timedatectl", "show", "-p", "NTPSynchronized", "--value"); err != nil || out != "yes" {
		f.add("time", findingRefused, "", "the machine's clock is not kept by a time service, and certificates need the right time", "install and start a time service (chrony) and wait until timedatectl says the clock is synchronized")
	} else {
		f.add("time", findingOK, "", "", "")
	}
}

// inCluster tells whether ip lies in a network of the cluster.
func (p machinePlan) inCluster(ip netip.Addr) bool {
	for _, c := range []string{p.ClusterCIDR, p.ServiceCIDR} {
		if n, err := netip.ParsePrefix(c); err == nil && n.Contains(ip) {
			return true
		}
	}
	return false
}

func (m *machine) checkAddress(f *findings, p machinePlan) {
	host, err := m.hostname()
	if err != nil || !nodeName.MatchString(host) || strings.HasPrefix(host, "localhost") {
		f.add("host-name", findingRefused, host, "it cannot be the name of a node", "give the machine a name of small letters, digits and hyphens: hostnamectl set-hostname <name>")
	} else {
		f.add("host-name", findingOK, host, "", "")
	}
	ip, _ := netip.ParseAddr(p.NodeIP)
	list, err := m.addrs()
	switch {
	case err != nil:
		f.add("address", findingRefused, p.NodeIP, "the addresses of the machine cannot be read: "+err.Error(), "look at the output of ip address")
	case !slices.Contains(list, ip):
		f.add("address", findingRefused, p.NodeIP, "no network card of the machine has this address", "give the address that ip address shows on the machine's own card")
	case p.inCluster(ip):
		f.add("address", findingRefused, p.NodeIP, "it lies inside a network of the cluster", "choose cluster networks that do not meet the machine's network")
	default:
		f.add("address", findingOK, p.NodeIP, "", "")
	}
}

// inUse are the networks the machine reaches or stands in, over all its cards
// and route tables. The way to everywhere is none of them.
func (m *machine) inUse(ctx context.Context) ([]netip.Prefix, error) {
	list, err := m.addrs()
	if err != nil {
		return nil, err
	}
	var out []netip.Prefix
	for _, ip := range list {
		if ip.Is4() {
			out = append(out, netip.PrefixFrom(ip, 32))
		}
	}
	text, err := m.ask(ctx, "ip", "-4", "-o", "route", "show", "table", "all")
	if err != nil {
		return nil, err
	}
	for _, l := range strings.Split(text, "\n") {
		for _, w := range strings.Fields(l)[:min(2, len(strings.Fields(l)))] { // "10.0.0.0/8 via ..." or "local 10.0.0.1 dev ..."
			if ip, err := netip.ParseAddr(w); err == nil {
				out = append(out, netip.PrefixFrom(ip, 32))
				break
			}
			if n, err := netip.ParsePrefix(w); err == nil {
				if n.Bits() > 0 {
					out = append(out, n)
				}
				break
			}
		}
	}
	return out, nil
}

// freeNetworks names two private networks of 16 bits that meet nothing in use.
func freeNetworks(used []netip.Prefix) string {
	var out []string
	try := func(a, b byte) {
		n := netip.PrefixFrom(netip.AddrFrom4([4]byte{a, b, 0, 0}), 16)
		if len(out) < 2 && !slices.ContainsFunc(used, n.Overlaps) {
			out = append(out, n.String())
		}
	}
	for i := 0; i < 256; i++ {
		try(10, byte(i+42)) // 10.42 first, round to 10.41
	}
	for i := 16; i < 32; i++ {
		try(172, byte(i))
	}
	if len(out) < 2 {
		return "two private networks that nothing here uses"
	}
	return "for instance " + out[0] + " for the Pods and " + out[1] + " for the Services, which nothing here uses"
}

// checkNetworks keeps the cluster's networks off everything the machine reaches:
// one that holds the way the owner comes in would cut him off.
func (m *machine) checkNetworks(ctx context.Context, f *findings, p machinePlan, rec *record) {
	const c = "networks"
	if !m.program("ip") || (rec != nil && m.exists("/etc/systemd/system/k3s.service")) {
		return // the programs' check refuses it; or the routes are the installation's own
	}
	used, err := m.inUse(ctx)
	if err != nil {
		f.add(c, findingRefused, "", "the machine's routes cannot be read: "+err.Error(), "look at the output of ip -4 route show table all")
		return
	}
	var met []string
	for _, n := range p.networks() {
		for _, u := range used {
			if n.Overlaps(u) {
				met = append(met, n.String()+" meets "+u.String())
			}
		}
	}
	if met != nil {
		slices.Sort(met)
		f.add(c, findingRefused, strings.Join(slices.Compact(met), ", "), "the machine uses this network already; the cluster would take it over, and perhaps the owner's own way in with it", "choose other networks, "+freeNetworks(used))
		return
	}
	f.add(c, findingOK, "", "", "")
}

// checkCards says what NetworkManager is told, where it runs.
func (m *machine) checkCards(ctx context.Context, f *findings) {
	const c = "network-cards"
	if !m.program("systemctl") || !m.active(ctx, "NetworkManager") {
		return // the programs' check refuses it; or there is nobody to tell
	}
	if m.text(interfacesFile) == interfacesText {
		f.add(c, findingOK, "NetworkManager", "", "")
		return
	}
	f.add(c, findingChange, "NetworkManager", "it is told to leave alone every card whose name begins with cilium or lxc, also one of the owner, as lxcbr0; the cards it leaves alone already stay so", "")
}

// ownServers are the usable name servers the machine has now, behind the
// stand-in of systemd-resolved when that runs.
func (m *machine) ownServers() []string {
	text := m.text("/etc/resolv.conf")
	if link := m.text("/run/systemd/resolve/resolv.conf"); link != "" {
		text = link
	}
	var out []string
	for _, l := range strings.Split(text, "\n") {
		w := strings.Fields(l)
		if len(w) < 2 || w[0] != "nameserver" {
			continue
		}
		if ip, err := netip.ParseAddr(w[1]); err == nil && usableServer(ip) {
			out = append(out, w[1])
		}
	}
	return out[:min(len(out), 3)]
}

func (m *machine) checkNameServers(ctx context.Context, f *findings, p machinePlan) {
	const c = "name-servers"
	servers, state, reason := m.ownServers(), findingOK, ""
	if p.NameServers != nil {
		servers = p.NameServers
		if !slices.Equal(servers, m.ownServers()) {
			state, reason = findingChange, "the machine is given these name servers"
		}
	}
	if len(servers) == 0 {
		f.add(c, findingRefused, "", "the machine has no name server the cluster can use", "name one to three in the plan (nameServers)")
		return
	}
	for _, s := range servers {
		if ip, err := netip.ParseAddr(s); err == nil && p.inCluster(ip) {
			f.add(c, findingRefused, s, "it lies inside a network of the cluster", "choose cluster networks that do not hold it")
			return
		}
		if err := m.answers(ctx, s); err != nil {
			f.add(c, findingRefused, s, "it does not answer", "name one that answers from this machine in the plan (nameServers)")
			return
		}
	}
	f.add(c, state, strings.Join(servers, " "), reason, "")
}

func (m *machine) swapInUse() bool {
	return len(strings.Split(strings.TrimSpace(m.text("/proc/swaps")), "\n")) > 1
}

func (m *machine) checkSwap(f *findings) {
	fstab, err := m.read("/etc/fstab")
	if err != nil {
		f.add("mount-table", findingRefused, "/etc/fstab", "it cannot be read: "+err.Error(), "look for the fault of the system disk; the program adds lines to this file and must see all of it")
		return
	}
	if m.swapInUse() || slices.ContainsFunc(strings.Split(fstab, "\n"), swapLine) {
		f.add("swap", findingChange, "", "it is switched off, now and after a restart", "")
		return
	}
	f.add("swap", findingOK, "", "", "")
}

// ownMount is the identifier of the installation's file system for a data folder,
// "" when no run claimed one, and whether it is the one that shows there. Where
// its disk is gone it counts as shown: the disks' check refuses that.
func (m *machine) ownMount(rec *record, list []mount, dir string) (uuid string, on bool) {
	if rec == nil {
		return "", false
	}
	for _, r := range rec.Disks {
		for j, p := range r.Parts {
			if p.Mount != dir {
				continue
			}
			d, err := m.disk(r.Name)
			if err != nil {
				return p.UUID, true
			}
			dev := m.sysBlock(partitionName(d.kernel, j+1), "dev")
			return p.UUID, dev != "" && dev == shows(list, dir)
		}
	}
	return "", false
}

// checkMounts refuses what the owner mounts at a data folder or below it, now or
// at the next start: the installation puts its own disks there. It is asked
// before a disk is written, because his would be hidden, or mounted for ours.
func (m *machine) checkMounts(f *findings, rec *record) {
	const c = "mount-table"
	list, err := m.mounts()
	if err != nil {
		f.add(c, findingRefused, "", "the machine's mounts cannot be read: "+err.Error(), "look at the output of findmnt")
		return
	}
	n := len(*f)
	fstab := strings.Split(m.text("/etc/fstab"), "\n") // checkSwap refuses one that cannot be read
	for _, dir := range dataDirs {
		at := func(p string) bool { return p == dir || below(p, dir) }
		uuid, on := m.ownMount(rec, list, dir)
		for _, x := range list {
			if on || !at(x.point) { // where ours shows, what is below it is the cluster's
				continue
			}
			f.add(c, findingRefused, x.point, x.source+" is mounted there, and the installation puts a disk of its own at "+dir, "unmount it and take it out of the machine's start, or mount it somewhere else")
		}
		for i, l := range fstab {
			source, point := fstabLine(l)
			if source == "" || !at(point) || (uuid != "" && point == dir && source == "UUID="+uuid) {
				continue
			}
			f.add(c, findingRefused, fmt.Sprintf("line %d of /etc/fstab", i+1), "it mounts "+source+" at "+point+", and the installation puts a disk of its own at "+dir, "take the line out, or give it another folder")
		}
		for _, unit := range m.mountUnits(dir) {
			f.add(c, findingRefused, unit, "it mounts something at "+dir+" or below it, and the installation puts a disk of its own there", "take the unit out, or give it another folder")
		}
	}
	if len(*f) == n {
		f.add(c, findingOK, "", "", "")
	}
}

// shows is the number of the file system that shows at p, the last one mounted
// there; "" is none.
func shows(list []mount, p string) string {
	dev := ""
	for _, x := range list {
		if x.point == p {
			dev = x.dev
		}
	}
	return dev
}

// mountUnits are the units of systemd's own folders that mount something at dir
// or below it. One of them counts before a line of /etc/fstab.
func (m *machine) mountUnits(dir string) []string {
	name := strings.ReplaceAll(strings.ReplaceAll(strings.TrimPrefix(dir, "/"), "-", `\x2d`), "/", "-")
	var out []string
	for _, folder := range []string{"/etc/systemd/system", "/run/systemd/system", "/usr/lib/systemd/system"} {
		list, _ := os.ReadDir(m.path(folder))
		for _, e := range list {
			ext := path.Ext(e.Name())
			base := strings.TrimSuffix(e.Name(), ext)
			if (ext == ".mount" || ext == ".automount") && (base == name || strings.HasPrefix(base, name+"-")) {
				out = append(out, path.Join(folder, e.Name()))
			}
		}
	}
	return out
}

func (m *machine) checkRoom(f *findings, p machinePlan, rec *record) {
	n := len(*f)
	if m.cpus < p.Minimum.CPUs {
		f.add("room", findingRefused, fmt.Sprintf("%d processors", m.cpus), fmt.Sprintf("the installation needs %d", p.Minimum.CPUs), "give a stronger machine")
	}
	kib := 0
	for _, l := range strings.Split(m.text("/proc/meminfo"), "\n") {
		if w := strings.Fields(l); len(w) > 1 && w[0] == "MemTotal:" {
			kib, _ = strconv.Atoi(w[1])
		}
	}
	if kib/1024 < p.Minimum.MemoryMiB {
		f.add("room", findingRefused, fmt.Sprintf("%d MiB of memory", kib/1024), fmt.Sprintf("the installation needs %d MiB", p.Minimum.MemoryMiB), "give a machine with more memory")
	}
	// What the installation itself wrote there is not held against a later run.
	if rec == nil {
		if free, err := m.free(m.path("/var/lib")); err != nil || free < int64(p.Minimum.RootGiB)*gib {
			f.add("room", findingRefused, fmt.Sprintf("%d GiB free on the system disk", free/gib), fmt.Sprintf("the installation needs %d GiB there", p.Minimum.RootGiB), "make room on the file system of /var/lib")
		}
	}
	if len(*f) == n {
		f.add("room", findingOK, "", "", "")
	}
}

func (m *machine) checkPorts(f *findings, rec *record) {
	if rec != nil && m.exists("/etc/systemd/system/k3s.service") {
		return // they are the installation's own
	}
	list := m.taken("0A", clusterPorts, "/proc/net/tcp", "/proc/net/tcp6")
	for _, x := range m.taken("07", clusterPortsUDP, "/proc/net/udp", "/proc/net/udp6") {
		list = append(list, x+"/udp")
	}
	if list != nil {
		f.add("ports", findingRefused, strings.Join(list, " "), "another program listens there, and the cluster needs these ports", "ss -lntup names the program: stop it and take it out of the machine's start")
		return
	}
	f.add("ports", findingOK, "", "", "")
}

// taken are those of ports that a socket in the given state holds.
func (m *machine) taken(state string, ports []int, files ...string) []string {
	resolved := m.text("/run/systemd/resolve/resolv.conf") != ""
	taken := map[int]bool{}
	for _, file := range files {
		for _, l := range strings.Split(m.text(file), "\n") {
			w := strings.Fields(l)
			if len(w) < 4 || w[3] != state {
				continue
			}
			addr, hex, _ := strings.Cut(w[1], ":")
			port, err := strconv.ParseInt(hex, 16, 32)
			if err != nil {
				continue
			}
			// The stand-in of systemd-resolved on 127.0.0.53 and .54: the
			// first boot switches it off.
			if port == 53 && resolved && (addr == "3500007F" || addr == "3600007F") {
				continue
			}
			taken[int(port)] = true
		}
	}
	var list []string
	for _, p := range ports {
		if taken[p] {
			list = append(list, strconv.Itoa(p))
		}
	}
	return list
}

// disk is a whole disk as the kernel shows it.
type disk struct {
	kernel string // its name now, which can change with a restart
	bytes  int64
}

func (m *machine) sysBlock(name, file string) string {
	return strings.TrimSpace(m.text(path.Join("/sys/class/block", name, file)))
}

func (m *machine) disk(name string) (disk, error) {
	real, err := filepath.EvalSymlinks(m.path(name))
	if err != nil {
		return disk{}, errors.New("the machine does not have it")
	}
	d := disk{kernel: filepath.Base(real)}
	n, err := strconv.ParseInt(m.sysBlock(d.kernel, "size"), 10, 64)
	if err != nil {
		return disk{}, errors.New("it is not a disk")
	}
	d.bytes = n * 512
	return d, nil
}

// partitions are the kernel names of a disk's partitions.
func (m *machine) partitions(kernel string) []string {
	list, _ := os.ReadDir(m.path("/sys/class/block/" + kernel))
	var out []string
	for _, e := range list {
		if m.exists(path.Join("/sys/class/block", kernel, e.Name(), "partition")) {
			out = append(out, e.Name())
		}
	}
	return out
}

func partitionName(kernel string, n int) string {
	if last := kernel[len(kernel)-1]; last >= '0' && last <= '9' {
		return fmt.Sprintf("%sp%d", kernel, n)
	}
	return fmt.Sprintf("%s%d", kernel, n)
}

// diskUse says who uses a disk or a partition; "" is nobody.
func (m *machine) diskUse(kernel string) (string, error) {
	if m.filled("/sys/class/block/" + kernel + "/holders") {
		return "another device is built on it", nil
	}
	list, err := m.mounts()
	if err != nil {
		return "", err
	}
	dev := m.sysBlock(kernel, "dev")
	for _, x := range list {
		if x.source == "/dev/"+kernel || (dev != "" && x.dev == dev) {
			return "it is mounted at " + x.point, nil
		}
	}
	for _, l := range strings.Split(m.text("/proc/swaps"), "\n") {
		if w := strings.Fields(l); len(w) > 0 && w[0] == "/dev/"+kernel {
			return "it is swap", nil
		}
	}
	return "", nil
}

// emptyDisk reads the first and last 64 MiB and 64 places between, and tells
// whether all of it is zero. No file system, partition table, volume group or
// array leaves these places untouched. The disk is opened for reading only.
func (m *machine) emptyDisk(p string, size int64) (bool, error) {
	var places []int64
	for i := int64(0); i < 64; i++ {
		places = append(places, i*mib, size-(i+1)*mib, size/mib*(i+1)/65*mib)
	}
	return m.zeros(p, places)
}

const eraseText = "name an empty disk; or, when nothing on this one is needed, erase it yourself: blkdiscard --zeroout "

func (m *machine) checkDisks(f *findings, p machinePlan, rec *record) {
	if rec != nil && rec.Kept {
		return
	}
	if rec != nil && len(rec.Disks) > 0 {
		m.checkClaimed(f, p, rec)
		return
	}
	var total int64
	seen := map[string]bool{}
	refused := false
	for _, name := range p.Disks {
		d, reason, repair := m.unfitDisk(name)
		if reason == "" && seen[d.kernel] {
			reason, repair = "it is named twice", "name each disk once"
		}
		if reason != "" {
			refused = true
			f.add("disk", findingRefused, name, reason, repair)
			continue
		}
		seen[d.kernel] = true
		total += d.bytes
		f.add("disk", findingChange, name, fmt.Sprintf("it is empty (%d GiB) and is given to the installation", d.bytes/gib), "")
	}
	if !refused && total < int64(p.Minimum.DisksGiB)*gib {
		f.add("disk", findingRefused, strings.Join(p.Disks, " "), fmt.Sprintf("the installation needs %d GiB, these have %d", p.Minimum.DisksGiB, total/gib), "name larger disks")
	}
}

// unfitDisk looks at a disk that no run has claimed. An empty reason says that
// it is a whole, unused and empty disk.
func (m *machine) unfitDisk(name string) (disk, string, string) {
	if clean := path.Clean(name); clean != name || (!strings.HasPrefix(name, "/dev/disk/by-id/") && !strings.HasPrefix(name, "/dev/disk/by-path/")) {
		return disk{}, "this name can mean another disk after a restart", "name the disk as ls -l /dev/disk/by-id shows it (or by-path, where it has no identifier)"
	}
	d, err := m.disk(name)
	if err != nil {
		return d, err.Error(), "ls -l /dev/disk/by-id shows the disks of the machine"
	}
	if m.exists("/sys/class/block/"+d.kernel+"/partition") || strings.HasPrefix(d.kernel, "dm-") || strings.HasPrefix(d.kernel, "loop") || strings.HasPrefix(d.kernel, "sr") {
		return d, "it is not a whole disk", "name a whole disk"
	}
	if m.sysBlock(d.kernel, "ro") == "1" {
		return d, "it can only be read", "name a disk that can be written"
	}
	use, err := m.diskUse(d.kernel)
	if err != nil {
		return d, "its use cannot be read: " + err.Error(), "look at the output of lsblk"
	}
	if use != "" {
		return d, "it is in use: " + use, "name a disk that nothing uses"
	}
	if len(m.partitions(d.kernel)) > 0 {
		return d, "it has partitions", eraseText + name
	}
	if d.bytes < 100*gib {
		return d, fmt.Sprintf("it has %d GiB, a disk of the installation needs 100", d.bytes/gib), "name a larger disk"
	}
	empty, err := m.emptyDisk(m.path(name), d.bytes)
	if err != nil {
		return d, "it cannot be read: " + err.Error(), "look for the disk's faults in the kernel's log (dmesg)"
	}
	if !empty {
		return d, "it is not empty", eraseText + name
	}
	return d, "", ""
}

// checkClaimed looks at the disks an earlier run claimed: they must be the
// plan's, and the same ones. What is on them is judged by the step that writes.
func (m *machine) checkClaimed(f *findings, p machinePlan, rec *record) {
	var names []string
	for _, d := range rec.Disks {
		names = append(names, d.Name)
	}
	if !slices.Equal(names, p.Disks) {
		f.add("disk", findingRefused, strings.Join(p.Disks, " "), "the earlier run was made with other disks: "+strings.Join(names, " "), "name those, or run machine-remove first")
		return
	}
	for _, r := range rec.Disks {
		d, err := m.disk(r.Name)
		switch {
		case err != nil:
			f.add("disk", findingRefused, r.Name, "a disk of the installation is gone: "+err.Error(), "bring the disk back; when it is lost, so is what was on it")
		case m.anotherDisk(d, r) != "":
			f.add("disk", findingRefused, r.Name, m.anotherDisk(d, r), "bring the installation's own disk back")
		default:
			f.add("disk", findingOK, r.Name, "it belongs to the installation", "")
		}
	}
}
