package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// text is a JSON string or number: the descriptions of real clouds use both for one field.
type text string

func (t *text) UnmarshalJSON(raw []byte) error {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		*t = text(s)
		return nil
	}
	if string(raw) == "null" {
		return nil
	}
	var n json.Number
	if err := json.Unmarshal(raw, &n); err != nil {
		return fmt.Errorf("neither a text nor a number: %s", raw)
	}
	*t = text(n.String())
	return nil
}

// description is OpenStack's network_data.json.
type description struct {
	Links    []link `json:"links"`
	Networks []struct {
		Type    string `json:"type"`
		Link    text   `json:"link"`
		Address string `json:"ip_address"`
		Netmask string `json:"netmask"`
		Gateway string `json:"gateway"`
		Routes  []struct {
			Network string `json:"network"`
			Netmask string `json:"netmask"`
			Gateway string `json:"gateway"`
		} `json:"routes"`
		DNS      []string  `json:"dns_nameservers"`
		Services []service `json:"services"`
	} `json:"networks"`
	Services []service `json:"services"`
}

type link struct {
	ID         text   `json:"id"`
	Type       string `json:"type"`
	MAC        string `json:"ethernet_mac_address"`
	MTU        int    `json:"mtu"`
	BondLinks  []text `json:"bond_links"`
	BondMode   text   `json:"bond_mode"`
	BondMiimon text   `json:"bond_miimon"`
	BondHash   string `json:"bond_xmit_hash_policy"`
	VLANLink   text   `json:"vlan_link"`
	VLANID     text   `json:"vlan_id"`
	VLANMAC    string `json:"vlan_mac_address"`
}

type service struct {
	Type    string `json:"type"`
	Address string `json:"address"`
}

// plan is what NetworkManager is told: one file for each connection.
type plan struct {
	Files map[string]string
	Notes []string
}

// Every type of a link that is a network card of the machine. A name that is not here (an
// accelerator card, for example) is no link of the network.
var cardTypes = []string{"", "phy", "ethernet", "vif", "ovs", "bridge", "tap", "hw_veb", "hyperv", "vhostuser"}

var bondModes = []string{"balance-rr", "active-backup", "balance-xor", "broadcast", "802.3ad", "balance-tlb", "balance-alb"}

// one connection while it is put together
type connection struct {
	kind   string   // ethernet, bond or vlan
	parts  []string // the sections after [connection]
	port   string   // the uuid of the bond it belongs to
	v4, v6 family
}

type family struct {
	auto      string // the method when no fixed address is given
	addresses []string
	gateway   string
	routes    []string
	dns       []string
}

func planNetwork(raw []byte) (plan, error) {
	out := plan{Files: map[string]string{}}
	var d description
	if err := json.Unmarshal(raw, &d); err != nil {
		return out, err
	}
	links := map[text]*connection{}
	var order []text
	add := func(id text, c *connection) { links[id] = c; order = append(order, id) }

	for _, l := range d.Links {
		if l.Type == "bond" || l.Type == "vlan" {
			continue
		}
		mac := address(l.MAC)
		if !slices.Contains(cardTypes, l.Type) || mac == "" {
			out.Notes = append(out.Notes, fmt.Sprintf("link %q of type %q with the hardware address %q is not a card for the network: left out", l.ID, l.Type, l.MAC))
			continue
		}
		add(l.ID, &connection{kind: "ethernet", parts: []string{section("ethernet", "mac-address", mac, "mtu", mtu(l.MTU))}})
	}
	for _, l := range d.Links {
		if l.Type != "bond" {
			continue
		}
		mode, err := bondMode(string(l.BondMode))
		if err != nil {
			return out, fmt.Errorf("link %q: %w", l.ID, err)
		}
		ports := 0
		for _, p := range l.BondLinks {
			if c := links[p]; c != nil && c.kind == "ethernet" {
				c.port = uuid(l.ID)
				ports++
			}
		}
		if ports == 0 {
			return out, fmt.Errorf("the bond %q has no card", l.ID)
		}
		hash := l.BondHash
		if !slices.Contains([]string{"balance-xor", "802.3ad", "balance-tlb"}, mode) {
			hash = "" // the other modes know no such policy, and NetworkManager refuses it there
		}
		add(l.ID, &connection{kind: "bond", parts: []string{
			section("ethernet", "cloned-mac-address", address(l.MAC), "mtu", mtu(l.MTU)),
			section("bond", "mode", mode, "miimon", or(string(l.BondMiimon), "100"), "xmit_hash_policy", hash),
		}})
	}
	for _, l := range d.Links {
		if l.Type != "vlan" {
			continue
		}
		if c := links[l.VLANLink]; c == nil || c.port != "" {
			return out, fmt.Errorf("the VLAN %q lies on %q, which carries no network of its own", l.ID, l.VLANLink)
		}
		if n, err := strconv.Atoi(string(l.VLANID)); err != nil || n < 1 || n > 4094 {
			return out, fmt.Errorf("the VLAN %q has the number %q", l.ID, l.VLANID)
		}
		add(l.ID, &connection{kind: "vlan", parts: []string{
			section("ethernet", "cloned-mac-address", or(address(l.VLANMAC), address(l.MAC)), "mtu", mtu(l.MTU)),
			section("vlan", "id", string(l.VLANID), "parent", uuid(l.VLANLink)),
		}})
	}

	for _, n := range d.Networks {
		c := links[n.Link]
		if c == nil {
			out.Notes = append(out.Notes, fmt.Sprintf("a network of type %q lies on the link %q, which is left out", n.Type, n.Link))
			continue
		}
		if c.port != "" {
			return out, fmt.Errorf("a network lies on %q, which belongs to a bond", n.Link)
		}
		f := &c.v4
		if strings.HasPrefix(n.Type, "ipv6") {
			f = &c.v6
		}
		switch n.Type {
		case "ipv4_dhcp", "ipv6_slaac", "ipv6_dhcpv6-stateless", "ipv6_dhcpv6-stateful":
			f.auto = "auto"
		case "ipv6_dhcp":
			f.auto = "dhcp"
		case "ipv4", "ipv6":
			p, err := prefix(n.Address, n.Netmask)
			if err != nil {
				return out, err
			}
			f.addresses = append(f.addresses, p.String())
		default:
			return out, fmt.Errorf("a network of the unknown type %q", n.Type)
		}
		if n.Gateway != "" {
			if err := f.route(netip.Prefix{}, n.Gateway); err != nil {
				return out, err
			}
		}
		for _, r := range n.Routes {
			p, err := prefix(r.Network, r.Netmask)
			if err != nil {
				return out, err
			}
			if err := f.route(p.Masked(), r.Gateway); err != nil {
				return out, err
			}
		}
		for _, a := range append(serviceAddresses(n.Services), n.DNS...) {
			if err := c.nameServer(a); err != nil {
				return out, err
			}
		}
	}
	// Name servers of the whole description belong to the first link that has an address.
	for _, id := range order {
		c := links[id]
		if c.port != "" || (c.v4.method() == "disabled" && c.v6.method() == "disabled") {
			continue
		}
		for _, a := range serviceAddresses(d.Services) {
			if err := c.nameServer(a); err != nil {
				return out, err
			}
		}
		break
	}
	count := map[string]int{}
	for i, id := range order {
		c := links[id]
		out.Files[fmt.Sprintf("cloud-%02d.nmconnection", i)] = c.file(id, count[c.kind])
		count[c.kind]++
	}
	return out, nil
}

// file is the key file of the n-th connection of its kind.
func (c *connection) file(id text, n int) string {
	name := "" // a card keeps the name the system gives it
	if c.kind != "ethernet" {
		name = fmt.Sprintf("%s%d", c.kind, n)
	}
	head := []string{"id", "cloud " + clean(string(id)), "uuid", uuid(id), "type", c.kind, "interface-name", name}
	if c.port != "" {
		head = append(head, "master", c.port, "slave-type", "bond")
	}
	parts := append([]string{section("connection", head...)}, c.parts...)
	if c.port == "" {
		parts = append(parts, c.v4.section("ipv4"), c.v6.section("ipv6"))
	}
	return strings.Join(parts, "\n")
}

func (c *connection) nameServer(address string) error {
	a, err := netip.ParseAddr(address)
	if err != nil {
		return fmt.Errorf("name server: %w", err)
	}
	f := &c.v4
	if a.Is6() {
		f = &c.v6
	}
	if !slices.Contains(f.dns, a.String()) {
		f.dns = append(f.dns, a.String())
	}
	return nil
}

func (f *family) route(to netip.Prefix, via string) error {
	gateway, err := netip.ParseAddr(via)
	if err != nil {
		return fmt.Errorf("gateway: %w", err)
	}
	if !to.IsValid() || to.Bits() == 0 {
		f.gateway = gateway.String()
		return nil
	}
	f.routes = append(f.routes, to.String()+","+gateway.String())
	return nil
}

func (f *family) method() string {
	switch {
	case f.auto != "":
		return f.auto
	case len(f.addresses) > 0:
		return "manual"
	}
	return "disabled"
}

func (f *family) section(name string) string {
	pairs := []string{"method", f.method()}
	if f.method() != "disabled" {
		for i, a := range f.addresses {
			pairs = append(pairs, fmt.Sprintf("address%d", i+1), a)
		}
		pairs = append(pairs, "gateway", f.gateway)
		for i, r := range f.routes {
			pairs = append(pairs, fmt.Sprintf("route%d", i+1), r)
		}
		if len(f.dns) > 0 {
			pairs = append(pairs, "dns", strings.Join(f.dns, ";")+";")
		}
	}
	return section(name, pairs...)
}

// write puts the files where NetworkManager reads them, and tells it to leave alone every card
// that the description does not name.
func (p plan) write(root string) error {
	conf, connections := filepath.Join(root, "conf.d"), filepath.Join(root, "system-connections")
	for _, dir := range []string{conf, connections} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return err
		}
	}
	for name, content := range p.Files {
		// NetworkManager takes a connection only from a file that its owner alone can read.
		if err := os.WriteFile(filepath.Join(connections, name), []byte(content), 0o600); err != nil {
			return err
		}
	}
	return os.WriteFile(filepath.Join(conf, "50-cloud.conf"), []byte(section("main", "no-auto-default", "*")), 0o600)
}

// section writes one part of a key file; a key without a value is left out.
func section(name string, pairs ...string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[%s]\n", name)
	for i := 0; i+1 < len(pairs); i += 2 {
		if v := clean(pairs[i+1]); v != "" {
			fmt.Fprintf(&b, "%s=%s\n", pairs[i], v)
		}
	}
	return b.String()
}

// clean keeps a value of the description on its own line.
func clean(s string) string {
	return strings.Map(func(r rune) rune {
		if r < ' ' || r == 0x7f {
			return -1
		}
		return r
	}, s)
}

func bondMode(s string) (string, error) {
	if n, err := strconv.Atoi(s); err == nil && n >= 0 && n < len(bondModes) {
		return bondModes[n], nil
	}
	if slices.Contains(bondModes, s) {
		return s, nil
	}
	return "", fmt.Errorf("the unknown bond mode %q", s)
}

func prefix(address, mask string) (netip.Prefix, error) {
	if strings.Contains(address, "/") {
		return netip.ParsePrefix(address)
	}
	a, err := netip.ParseAddr(address)
	if err != nil {
		return netip.Prefix{}, err
	}
	bits, err := strconv.Atoi(mask)
	if err != nil {
		m, err := netip.ParseAddr(mask)
		if err != nil {
			return netip.Prefix{}, fmt.Errorf("the address %s has the mask %q", address, mask)
		}
		ones, size := net.IPMask(m.AsSlice()).Size()
		if size == 0 {
			return netip.Prefix{}, fmt.Errorf("the address %s has the mask %q", address, mask)
		}
		bits = ones
	}
	p := netip.PrefixFrom(a, bits)
	if !p.IsValid() {
		return p, fmt.Errorf("the address %s has the mask %q", address, mask)
	}
	return p, nil
}

func serviceAddresses(services []service) (out []string) {
	for _, s := range services {
		if s.Type == "dns" {
			out = append(out, s.Address)
		}
	}
	return out
}

// uuid is the same for a link at every start.
func uuid(id text) string {
	b := sha256.Sum256([]byte("machine-start link " + string(id)))
	b[6], b[8] = b[6]&0x0f|0x80, b[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// address is a hardware address, or nothing when the text is none.
func address(s string) string {
	mac, err := net.ParseMAC(s)
	if err != nil {
		return ""
	}
	return mac.String()
}

func mtu(n int) string {
	if n <= 0 {
		return ""
	}
	return strconv.Itoa(n)
}

func or(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// forThisMachine says whether a card of the description is among the given ones.
func forThisMachine(raw []byte, cards map[string]bool) bool {
	var d description
	if json.Unmarshal(raw, &d) != nil {
		return false
	}
	return slices.ContainsFunc(d.Links, func(l link) bool { return cards[strings.ToLower(l.MAC)] })
}
