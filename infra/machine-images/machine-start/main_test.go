package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A bare-metal server as a cloud describes it: two cards in a bond, a VLAN on it, and an
// accelerator card that has an address of its own and no hardware address.
const server = `{
 "links": [
  {"id":"eth0","type":"phy","ethernet_mac_address":"52:54:00:00:00:01","mtu":1500},
  {"id":"eth1","type":"phy","ethernet_mac_address":"52:54:00:00:00:02","mtu":null},
  {"id":0,"type":"ascend","pci_address":"0000:c1:00.0","ip_address":"192.0.2.10","mask":"24"},
  {"id":"bond0","type":"bond","ethernet_mac_address":"52:54:00:00:00:01","bond_mode":"4","bond_miimon":100,"bond_xmit_hash_policy":"layer3+4","bond_links":["eth0","eth1"]},
  {"id":"v7","type":"vlan","vlan_link":"bond0","vlan_id":7,"vlan_mac_address":"52:54:00:00:00:03"}],
 "networks": [
  {"id":"n0","type":"ipv4_dhcp","link":"bond0"},
  {"id":"n1","type":"ipv4","link":"v7","ip_address":"198.51.100.5","netmask":"255.255.255.0",
   "routes":[{"network":"0.0.0.0","netmask":"0.0.0.0","gateway":"198.51.100.1"},{"network":"203.0.113.0","netmask":"255.255.255.0","gateway":"198.51.100.2"}]},
  {"id":"n2","type":"ipv6","link":"v7","ip_address":"2001:db8::5/64","gateway":"2001:db8::1"},
  {"id":"n3","type":"ipv4_dhcp","link":0}],
 "services": [{"type":"dns","address":"198.51.100.53"}]}`

func TestPlanOfAServer(t *testing.T) {
	p, err := planNetwork([]byte(server))
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Files) != 4 {
		t.Fatalf("%d files, want one for each card, the bond and the VLAN: %v", len(p.Files), p.Files)
	}
	if notes := strings.Join(p.Notes, "\n"); !strings.Contains(notes, `"ascend"`) || !strings.Contains(notes, `lies on the link "0"`) {
		t.Errorf("the accelerator card is not named as left out: %s", notes)
	}
	for file, wants := range map[string][]string{
		"cloud-00.nmconnection": {"type=ethernet", "mac-address=52:54:00:00:00:01", "mtu=1500", "master=" + uuid("bond0"), "slave-type=bond"},
		"cloud-01.nmconnection": {"mac-address=52:54:00:00:00:02", "master=" + uuid("bond0")},
		"cloud-02.nmconnection": {"interface-name=bond0", "mode=802.3ad", "miimon=100", "xmit_hash_policy=layer3+4", "[ipv4]\nmethod=auto\ndns=198.51.100.53;", "[ipv6]\nmethod=disabled"},
		"cloud-03.nmconnection": {"interface-name=vlan0", "id=7", "parent=" + uuid("bond0"), "cloned-mac-address=52:54:00:00:00:03",
			"method=manual\naddress1=198.51.100.5/24\ngateway=198.51.100.1\nroute1=203.0.113.0/24,198.51.100.2", "address1=2001:db8::5/64\ngateway=2001:db8::1"},
	} {
		for _, want := range wants {
			if !strings.Contains(p.Files[file], want+"\n") {
				t.Errorf("%s has no %q:\n%s", file, want, p.Files[file])
			}
		}
	}
	if strings.Contains(p.Files["cloud-00.nmconnection"], "[ipv4]") {
		t.Error("a card of a bond has an address section of its own")
	}
	if strings.Contains(p.Files["cloud-01.nmconnection"], "mtu") {
		t.Error("an empty mtu is written")
	}
}

func TestPlanRefuses(t *testing.T) {
	for name, raw := range map[string]string{
		"no JSON":         `{`,
		"a wrong gateway": `{"links":[{"id":"a","type":"phy","ethernet_mac_address":"52:54:00:00:00:01"}],"networks":[{"type":"ipv4","link":"a","ip_address":"198.51.100.5","netmask":"255.255.255.0","gateway":"x"}]}`,
		"a wrong mask":    `{"links":[{"id":"a","type":"phy","ethernet_mac_address":"52:54:00:00:00:01"}],"networks":[{"type":"ipv4","link":"a","ip_address":"198.51.100.5","netmask":"255.0.255.0"}]}`,
		"a wrong mode":    `{"links":[{"id":"b","type":"bond","bond_mode":"9","bond_links":[]}]}`,
		"an empty bond":   `{"links":[{"id":"b","type":"bond","bond_mode":"1","bond_links":["x"]}]}`,
		"a VLAN on air":   `{"links":[{"id":"v","type":"vlan","vlan_link":"x","vlan_id":1}]}`,
		"an unknown type": `{"links":[{"id":"a","type":"phy","ethernet_mac_address":"52:54:00:00:00:01"}],"networks":[{"type":"ipv5","link":"a"}]}`,
	} {
		if p, err := planNetwork([]byte(raw)); err == nil {
			t.Errorf("%s: no error, but %v", name, p)
		}
	}
}

// A value of the description never makes a line of its own in the file.
func TestValueStaysOnItsLine(t *testing.T) {
	p, err := planNetwork([]byte(`{"links":[{"id":"a\n[ipv4]\nmethod=auto","type":"phy","ethernet_mac_address":"52:54:00:00:00:01"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(p.Files["cloud-00.nmconnection"], "\n[ipv4]\n"); got != 1 {
		t.Errorf("%d [ipv4] sections:\n%s", got, p.Files["cloud-00.nmconnection"])
	}
}

func TestDescriptionOfAnotherMachine(t *testing.T) {
	here := map[string]bool{"52:54:00:00:00:02": true}
	if !forThisMachine([]byte(server), here) {
		t.Error("the description of this machine is not taken")
	}
	if forThisMachine([]byte(server), map[string]bool{"52:54:00:00:00:99": true}) {
		t.Error("the description of another machine is taken")
	}
}

func TestWrite(t *testing.T) {
	root := t.TempDir()
	if err := (plan{Files: map[string]string{"cloud-00.nmconnection": "x"}}).write(root); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(root, "system-connections/cloud-00.nmconnection"))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("the connection file: %v %v", info, err)
	}
	raw, _ := os.ReadFile(filepath.Join(root, "conf.d/50-cloud.conf")) //nolint:gosec // G304: a file of this test's temporary folder
	if string(raw) != "[main]\nno-auto-default=*\n" {
		t.Errorf("the settings: %q", raw)
	}
}

func TestReport(t *testing.T) {
	root := t.TempDir()
	put := func(name, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(filepath.Join(root, name)), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	put("proc/cmdline", "ro root=UUID=7a4a quiet\n")
	put("proc/sys/kernel/osrelease", "6.6.0\n")
	for slot, class := range map[string]string{"0000:01:00.0": "0x010400", "0000:02:00.0": "0x020000", "0000:03:00.0": "0x030000"} {
		put("sys/bus/pci/devices/"+slot+"/class", class)
		put("sys/bus/pci/devices/"+slot+"/vendor", "0x1000\n")
		put("sys/bus/pci/devices/"+slot+"/device", "0x0411\n")
	}
	if err := os.Symlink("../../drivers/mlx5_core", filepath.Join(root, "sys/bus/pci/devices/0000:02:00.0/driver")); err != nil {
		t.Fatal(err)
	}
	put("sys/block/loop0/size", "0")
	got := look(root).text(5 * time.Minute)
	for _, want := range []string{
		"The root disk UUID=7a4a was NOT FOUND.", "Disks: none\r\n",
		"storage card 0000:01:00.0 [1000:0411] NO DRIVER", "network card 0000:02:00.0 [1000:0411] driver mlx5_core",
		"It starts itself again in 5m0s.",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("the report has no %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "0000:03:00.0") {
		t.Error("a card that is neither storage nor network is in the report")
	}

	put("sys/block/sda/size", "2000000000")
	put("sys/block/sda/device/model", "DISK \n")
	put("dev/disk/by-uuid/7a4a", "")
	got = look(root).text(time.Minute)
	for _, want := range []string{"is there, but the system on it did not start", "Disks: sda 1024.0 GB DISK\r\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("the report has no %q:\n%s", want, got)
		}
	}
}

func TestConsoles(t *testing.T) {
	got := consoles("tty0                 -WU (EC  p )    4:1\nttyAMA0              -W- (E   p a)  204:64\nnetcon0              ---\n")
	if strings.Join(got, " ") != "tty0 ttyAMA0" {
		t.Errorf("consoles: %v", got)
	}
}
