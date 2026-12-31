package firstboot

import (
	"fmt"
	"os"
	"strings"
)

// clusterPlaces are what the node content, k3s, the network and the first boot
// put on a machine, beside the files the record keeps. The check refuses a
// machine that has anything there; a folder that was there and empty is empty again.
var clusterPlaces = []string{
	"/etc/rancher", "/etc/cni", "/opt/cni", "/var/lib/cni", "/run/k3s", "/run/flannel", "/run/cilium", "/sys/fs/bpf/cilium",
	"/usr/local/bin/k3s", "/usr/local/bin/kubectl", "/usr/local/bin/crictl", "/usr/local/bin/ctr", "/usr/local/bin/helm",
	"/usr/local/bin/k3s-killall.sh", "/usr/local/bin/k3s-uninstall.sh",
	"/etc/systemd/system/k3s.service", "/etc/systemd/system/k3s.service.env", "/etc/systemd/system/k3s.service.d",
	"/etc/sysctl.d/99-zzz-override_cilium.conf", "/etc/node-content", "/usr/local/share/node-content",
	"/var/log/pods", "/var/log/containers", "/root/.kube", "/root/.config/helm", "/root/.cache/helm", "/root/.local/share/helm",
	// The first boot's document with its tokens, the seal key, a file of its step resolver.
	stagingDir, "/run/node-firstboot", "/etc/resolv.new",
	// The kit's own: the network's filter, and the rules for the owner's updates.
	"/var/lib/openova", updatesFile + ".dpkg-tmp",
	"/etc/apt/apt.conf.d/52unattended-upgrades-catalyst", "/etc/apt/apt.conf.d/52unattended-upgrades-catalyst.dpkg-tmp",
}

// updatesFile is the owner's, and the kit writes over it on a machine with
// apt: so the preparation writes it down, and the removal puts it back.
const updatesFile = "/etc/apt/apt.conf.d/20auto-upgrades"

// emptiedPlaces are folders that go only when nothing is left in them.
var emptiedPlaces = []string{rancherDir, kubeletDir, volumesDir, "/etc/systemd/resolved.conf.d"}

func below(p, dir string) bool { return strings.HasPrefix(p, strings.TrimSuffix(dir, "/")+"/") }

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
