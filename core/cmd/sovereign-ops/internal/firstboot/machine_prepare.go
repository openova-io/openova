package firstboot

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"
)

const (
	modulesFile    = "/etc/modules-load.d/90-kube.conf"
	sysctlFile     = "/etc/sysctl.d/90-kube.conf"
	interfacesFile = "/etc/NetworkManager/conf.d/90-kube-interfaces.conf"
	resolversFile  = "/etc/NetworkManager/conf.d/90-kube-resolvers.conf"
	resolvedFile   = "/etc/systemd/resolved.conf.d/90-kube.conf"
	mountsFile     = "/etc/systemd/system/k3s.service.d/10-mounts.conf"

	// The three limits of every control-plane node's first boot, and the
	// forwarding Pods need; some systems switch it off.
	sysctlText = `fs.inotify.max_user_instances = 8192
fs.inotify.max_user_watches = 1048576
fs.inotify.max_queued_events = 16384
net.ipv4.ip_forward = 1
`
	interfacesText = `[keyfile]
unmanaged-devices=interface-name:cilium*;interface-name:lxc*
`
	resolversText = `[main]
dns=none
`
	fstabOptions = " ext4 defaults,noatime,nofail,x-systemd.device-timeout=60s 0 2"
)

// prepare makes the machine fit, when the check refuses nothing.
func (m *machine) prepare(ctx context.Context, p machinePlan) ([]string, error) {
	rec, err := m.loadRecord()
	if err != nil {
		return nil, err
	}
	f := m.check(ctx, p, rec)
	if err := f.refusal(); err != nil {
		return f.lines(), err
	}
	if rec == nil {
		rec = &record{NodeIP: p.NodeIP}
		for _, x := range slices.Concat(clusterPlaces, emptiedPlaces) {
			if m.exists(x) {
				rec.Before = append(rec.Before, x)
			}
		}
		if err := m.save(rec); err != nil {
			return f.lines(), err
		}
	}
	for _, s := range []struct {
		name string
		run  func(context.Context, machinePlan, *record) error
	}{
		{"kernel", m.prepareKernel},
		{"name-servers", m.prepareNameServers},
		{"swap", m.prepareSwap},
		{"security-module", m.prepareSecurityModule},
		{"disks", m.prepareDisks},
		{"mounts", m.prepareMounts},
		{"kernel-line", m.prepareKernelLine},
	} {
		m.logf("%s", s.name)
		if err := s.run(ctx, p, rec); err != nil {
			return f.lines(), fmt.Errorf("%s: %w (the next run of machine-prepare continues here)", s.name, err)
		}
	}
	if !m.exists("/sys/fs/cgroup/cgroup.controllers") {
		return append(f.lines(), restartText), nil
	}
	rec.Ready = true
	if err := m.save(rec); err != nil {
		return f.lines(), err
	}
	return append(f.lines(), machineReady+": the first boot can run"), nil
}

func (m *machine) prepareKernel(ctx context.Context, _ machinePlan, rec *record) error {
	if _, err := m.put(rec, modulesFile, strings.Join(kernelModules, "\n")+"\n"); err != nil {
		return err
	}
	if err := m.run(ctx, "modprobe", append([]string{"-a"}, kernelModules...)...); err != nil {
		return err
	}
	if _, err := m.put(rec, sysctlFile, sysctlText); err != nil {
		return err
	}
	if _, err := m.edit("/etc/sysctl.conf", func(l string) string {
		if sysctlUndone.MatchString(l) {
			return muted + l
		}
		return l
	}); err != nil {
		return err
	}
	if err := m.run(ctx, "sysctl", "-q", "-p", m.path(sysctlFile)); err != nil {
		return err
	}
	if !m.active(ctx, "NetworkManager") {
		return nil
	}
	changed, err := m.put(rec, interfacesFile, interfacesText)
	if err != nil || !changed {
		return err
	}
	return m.run(ctx, "systemctl", "reload", "NetworkManager")
}

func (m *machine) prepareNameServers(ctx context.Context, p machinePlan, rec *record) error {
	// The first boot's step resolver writes these two later.
	for _, x := range []string{"/etc/resolv.conf", "/etc/systemd/resolved.conf.d/90-no-stub.conf"} {
		if err := m.keep(rec, x); err != nil {
			return err
		}
	}
	if p.NameServers == nil || slices.Equal(p.NameServers, m.ownServers()) {
		return nil
	}
	if m.active(ctx, "systemd-resolved") {
		if _, err := m.put(rec, resolvedFile, "[Resolve]\nDNS="+strings.Join(p.NameServers, " ")+"\nDomains=~.\n"); err != nil {
			return err
		}
		return m.run(ctx, "systemctl", "restart", "systemd-resolved")
	}
	if m.active(ctx, "NetworkManager") {
		if _, err := m.put(rec, resolversFile, resolversText); err != nil {
			return err
		}
		if err := m.run(ctx, "systemctl", "reload", "NetworkManager"); err != nil {
			return err
		}
	}
	_, err := m.put(rec, "/etc/resolv.conf", "nameserver "+strings.Join(p.NameServers, "\nnameserver ")+"\n")
	return err
}

func (m *machine) prepareSwap(ctx context.Context, _ machinePlan, rec *record) error {
	if m.swapInUse() {
		rec.SwapOff = true
		if err := m.save(rec); err != nil {
			return err
		}
		if err := m.run(ctx, "swapoff", "-a"); err != nil {
			return err
		}
	}
	_, err := m.edit("/etc/fstab", func(l string) string {
		if swapLine(l) {
			return muted + l
		}
		return l
	})
	return err
}

func (m *machine) prepareSecurityModule(_ context.Context, p machinePlan, rec *record) error {
	if !p.SELinuxPermissive {
		return nil
	}
	const config, now = "/etc/selinux/config", "/sys/fs/selinux/enforce"
	if seConfig(m.text(config)) == "enforcing" {
		if err := m.keep(rec, config); err != nil {
			return err
		}
		if _, err := m.edit(config, func(l string) string {
			if strings.HasPrefix(strings.TrimSpace(l), "SELINUX=") {
				return "SELINUX=permissive"
			}
			return l
		}); err != nil {
			return err
		}
	}
	if strings.TrimSpace(m.text(now)) != "1" {
		return nil
	}
	rec.Enforcing = true
	if err := m.save(rec); err != nil {
		return err
	}
	return os.WriteFile(m.path(now), []byte("0"), 0o600)
}

// layout shares the disks out: the control plane's store and the images, the
// Pods' own files, and the rest for the volumes of the Applications. With two
// disks the first is the control plane's alone.
func (m *machine) layout(disks []recordDisk) error {
	first := disks[0].Bytes / gib
	parts := [][]recordPart{{
		{Label: "kube-rancher", Mount: rancherDir, GiB: min(first*2/5, 1024)},
		{Label: "kube-kubelet", Mount: kubeletDir, GiB: min(first/10, 512)},
		{Label: "kube-volumes", Mount: volumesDir},
	}}
	if len(disks) == 2 {
		parts = [][]recordPart{
			{{Label: "kube-rancher", Mount: rancherDir}},
			{{Label: "kube-kubelet", Mount: kubeletDir, GiB: min(disks[1].Bytes/gib/5, 512)}, {Label: "kube-volumes", Mount: volumesDir}},
		}
	}
	for i := range disks {
		for j := range parts[i] {
			id, err := m.uuid()
			if err != nil {
				return err
			}
			parts[i][j].UUID = id
		}
		disks[i].Parts = parts[i]
	}
	return nil
}

// ownParts tells whether the disk carries exactly the partitions of parts,
// by the names in its partition table.
func (m *machine) ownParts(d disk, parts []recordPart) bool {
	if len(m.partitions(d.kernel)) != len(parts) {
		return false
	}
	for i, p := range parts {
		if !slices.Contains(strings.Split(m.sysBlock(partitionName(d.kernel, i+1), "uevent"), "\n"), "PARTNAME="+p.Label) {
			return false
		}
	}
	return true
}

func (m *machine) reread(ctx context.Context, name string) error {
	if err := m.run(ctx, "blockdev", "--rereadpt", name); err != nil {
		return err
	}
	return m.run(ctx, "udevadm", "settle", "--timeout=30")
}

// prepareDisks claims the disks in the record first. A disk is partitioned
// only while it is still empty, and a partition is formatted until the record
// says so; it is mounted only after that, so a second formatting meets no data.
func (m *machine) prepareDisks(ctx context.Context, p machinePlan, rec *record) error {
	if len(rec.Disks) == 0 {
		var disks []recordDisk
		for _, name := range p.Disks {
			d, err := m.disk(name)
			if err != nil {
				return fmt.Errorf("%s: %w", name, err)
			}
			disks = append(disks, recordDisk{Name: name, Bytes: d.bytes})
		}
		if err := m.layout(disks); err != nil {
			return err
		}
		rec.Disks = disks
		if err := m.save(rec); err != nil {
			return err
		}
	}
	for i := range rec.Disks {
		r := &rec.Disks[i]
		if !r.Partitioned {
			if err := m.partition(ctx, r); err != nil {
				return fmt.Errorf("%s: %w", r.Name, err)
			}
			r.Partitioned = true
			if err := m.save(rec); err != nil {
				return err
			}
		}
		d, err := m.disk(r.Name)
		if err != nil {
			return fmt.Errorf("%s: %w", r.Name, err)
		}
		for j := range r.Parts {
			part := &r.Parts[j]
			if part.Formatted {
				continue
			}
			kernel := partitionName(d.kernel, j+1)
			use, err := m.diskUse(kernel)
			if err != nil {
				return err
			}
			if use != "" || !m.ownParts(d, r.Parts) {
				return fmt.Errorf("%s: the partition %s is not as this program left it (%s): it is not formatted", r.Name, kernel, use)
			}
			if err := m.run(ctx, "mkfs.ext4", "-q", "-F", "-m", "1", "-U", part.UUID, "-L", part.Label, m.path("/dev/"+kernel)); err != nil {
				return err
			}
			part.Formatted = true
			if err := m.save(rec); err != nil {
				return err
			}
		}
	}
	return nil
}

func (m *machine) partition(ctx context.Context, r *recordDisk) error {
	name := m.path(r.Name)
	// A run that broke off after the table was written may have left the
	// kernel without it.
	if err := m.reread(ctx, name); err != nil {
		return err
	}
	d, err := m.disk(r.Name)
	if err != nil {
		return err
	}
	if m.ownParts(d, r.Parts) {
		return nil
	}
	if _, reason, repair := m.unfitDisk(r.Name); reason != "" {
		return fmt.Errorf("the disk changed since it was found empty: %s. It was not written. To repair: %s", reason, repair)
	}
	table := "label: gpt\n"
	for _, p := range r.Parts {
		if p.GiB > 0 {
			table += fmt.Sprintf("size=%dGiB, ", p.GiB)
		}
		table += "type=linux, name=" + p.Label + "\n"
	}
	if _, err := m.r.Run(ctx, Cmd{Name: "sfdisk", Args: []string{"-q", "--no-tell-kernel", name}, Stdin: []byte(table)}); err != nil {
		return fmt.Errorf("sfdisk: %w", err)
	}
	if err := m.reread(ctx, name); err != nil {
		return err
	}
	if !m.ownParts(d, r.Parts) {
		return errors.New("the kernel does not show the new partitions")
	}
	return nil
}

// mountedPart tells whether the part is mounted at its place, and refuses
// another file system there.
func (m *machine) mountedPart(kernel string, part recordPart) (bool, error) {
	list, err := m.mounts()
	if err != nil {
		return false, err
	}
	dev, on := m.sysBlock(kernel, "dev"), ""
	for _, x := range list {
		if x.point == part.Mount {
			on = x.dev // the last mount at a place is the one that shows
		}
	}
	if on != "" && on != dev {
		return false, fmt.Errorf("another file system is mounted at %s", part.Mount)
	}
	return on != "", nil
}

func (m *machine) prepareMounts(ctx context.Context, _ machinePlan, rec *record) error {
	var lines string
	var dirs []string
	fstab := m.text("/etc/fstab")
	for _, r := range rec.Disks {
		for _, p := range r.Parts {
			dirs = append(dirs, p.Mount)
			if !strings.Contains(fstab, "UUID="+p.UUID+" ") {
				lines += "UUID=" + p.UUID + " " + p.Mount + fstabOptions + "\n"
			}
		}
	}
	// k3s must never start on the system disk when a data disk is missing.
	unit := "[Unit]\n"
	for _, d := range dirs {
		unit += "RequiresMountsFor=" + d + "\nAssertPathIsMountPoint=" + d + "\n"
	}
	if _, err := m.put(rec, mountsFile, unit); err != nil {
		return err
	}
	if lines != "" {
		if fstab != "" && !strings.HasSuffix(fstab, "\n") {
			fstab += "\n"
		}
		if err := m.rewrite("/etc/fstab", fstab+lines); err != nil {
			return err
		}
	}
	if err := m.run(ctx, "systemctl", "daemon-reload"); err != nil {
		return err
	}
	if err := m.run(ctx, "udevadm", "settle", "--timeout=30"); err != nil {
		return err
	}
	for _, r := range rec.Disks {
		d, err := m.disk(r.Name)
		if err != nil {
			return fmt.Errorf("%s: %w", r.Name, err)
		}
		for j, p := range r.Parts {
			if err := m.mountPart(ctx, partitionName(d.kernel, j+1), p, m.path(p.Mount)); err != nil {
				return err
			}
		}
	}
	return nil
}

// mountPart mounts the part with the arguments args, unless it is mounted, and
// reads back that it is.
func (m *machine) mountPart(ctx context.Context, kernel string, p recordPart, args ...string) error {
	on, err := m.mountedPart(kernel, p)
	if err != nil || on {
		return err
	}
	if m.filled(p.Mount) {
		return fmt.Errorf("%s holds files on the system disk", p.Mount)
	}
	// #nosec G301 -- the mode k3s and the kubelet give these folders
	if err := os.MkdirAll(m.path(p.Mount), 0o755); err != nil {
		return err
	}
	if err := m.run(ctx, "mount", args...); err != nil {
		return err
	}
	if on, err = m.mountedPart(kernel, p); err != nil {
		return err
	}
	if !on {
		return fmt.Errorf("%s is not mounted", p.Mount)
	}
	return nil
}

// menuEntry tells whether the menu text starts the running kernel from the same
// root and with the same consoles as now, with kernelWord or without it.
func (m *machine) menuEntry(text string, word bool) bool {
	release := strings.TrimSpace(m.text("/proc/sys/kernel/osrelease"))
	var want []string
	for _, w := range strings.Fields(m.text("/proc/cmdline")) {
		if strings.HasPrefix(w, "root=") || strings.HasPrefix(w, "console=") {
			want = append(want, w)
		}
	}
	if release == "" || want == nil || !strings.Contains(text, "initrd") {
		return false
	}
	for _, l := range strings.Split(text, "\n") {
		w := strings.Fields(l)
		if len(w) < 2 || !strings.HasPrefix(w[0], "linux") || !strings.HasSuffix(w[1], release) {
			continue
		}
		if slices.Contains(w, kernelWord) != word {
			return false
		}
		return !slices.ContainsFunc(want, func(x string) bool { return !slices.Contains(w, x) })
	}
	return false
}

// writeMenu lets the machine's own program write a new menu beside the old one
// and puts it in place only when the running kernel is in it as expected.
func (m *machine) writeMenu(ctx context.Context, menu string, word bool) error {
	next := menu + ".kube-menu"
	defer func() { _ = os.Remove(m.path(next)) }()
	if err := m.run(ctx, m.menuProgram(), "-o", m.path(next)); err != nil {
		return err
	}
	text := m.text(next)
	if !m.menuEntry(text, word) {
		return errors.New("the new boot menu does not start the running kernel as it runs now: the old menu stays")
	}
	st, err := os.Stat(m.path(menu))
	if err != nil {
		return err
	}
	return replaceFile(m.path(menu), []byte(text), st.Mode().Perm())
}

func (m *machine) prepareKernelLine(ctx context.Context, _ machinePlan, rec *record) error {
	if m.exists("/sys/fs/cgroup/cgroup.controllers") {
		return nil
	}
	menu, err := m.bootMenu()
	if err != nil {
		return err
	}
	if m.menuEntry(m.text(menu), true) {
		return nil
	}
	if !strings.Contains(m.text("/etc/default/grub"), kernelWord) {
		rec.KernelLine = true
	}
	rec.MenuBoot = m.bootID()
	if err := m.save(rec); err != nil {
		return err
	}
	if rec.KernelLine {
		if _, err := m.edit("/etc/default/grub", func(l string) string {
			if x := grubLine.FindStringSubmatch(l); x != nil && !strings.Contains(l, kernelWord) {
				return `GRUB_CMDLINE_LINUX="` + x[1] + " " + kernelWord + `"`
			}
			return l
		}); err != nil {
			return err
		}
	}
	return m.writeMenu(ctx, menu, true)
}

// undoKernelLine takes the word out again and tells whether it did.
func (m *machine) undoKernelLine(ctx context.Context, rec *record) (bool, error) {
	if !rec.KernelLine {
		return false, nil
	}
	if _, err := m.edit("/etc/default/grub", func(l string) string { return strings.Replace(l, " "+kernelWord+`"`, `"`, 1) }); err != nil {
		return false, err
	}
	menu, err := m.bootMenu()
	if err != nil {
		return false, err
	}
	if m.menuEntry(m.text(menu), true) {
		if err := m.writeMenu(ctx, menu, false); err != nil {
			return false, err
		}
	}
	return true, nil
}

// again runs f until it succeeds, five times, two seconds apart.
func (m *machine) again(ctx context.Context, f func() error) error {
	var err error
	for i := 0; i < 5; i++ {
		if err = f(); err == nil {
			return nil
		}
		if serr := m.sleep(ctx, 2*time.Second); serr != nil {
			return serr
		}
	}
	return err
}
