package provisioner

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/powerdns"
)

// delegation.go — SOV-310, NET-200: the Sovereign's zone is delegated to its
// own PowerDNS, one name server per region.
//
// The parent decides it once, when the deployment is created
// (DecideZoneDelegation, kept in Request.ZoneDelegation, so a retry keeps
// the decision of the first provisioning): the zone is delegated when the
// variables document's DNS_MODE is delegated (contract C5), whatever the
// number of regions; with upstream-managed the parent writes no delegation.
// On a Sovereign of two or more regions every region's PowerDNS serves the
// same zone: the first region's is the writer and the others are secondaries
// that transfer the zone from it (NOTIFY and AXFR over port 53, signed with a
// TSIG key) and forward the signed dynamic updates written into them to it
// (the zone-bootstrap Job of bp-powerdns, NET-200). A deployment decided
// before NET-200 keeps the decision it was given: a Sovereign of two regions
// decided then is not delegated. The child does not decide at all (SOV-311):
// it holds no key to the parent's PowerDNS, the provider modules get no input
// for the decision, and the kit key WILDCARD_CERT_ISSUER is always the issuer
// pair of the Sovereign's own zone, which kit slot 11 creates. A deployment
// created before the decision existed has none, and the parent writes no
// delegation for it. Without a delegation no referral comes and that issuer
// never gets a certificate, so StartDelegation reports every decision that is
// not to delegate as an error. The decision also keeps the zone the
// delegation was written into (WrittenInto) and the glue it carried
// (WrittenAddresses): at its start the parent takes up every delegation
// decided and not completed, and every completed one whose name servers now
// stand at other addresses (DelegationOwed, NET-186), and the wipe deletes
// what was written (RemoveDelegation).
//
// The zone's name servers are ns<i>.<fqdn>, one per region in the order of the
// regions, each at the public address of the region's primary control-plane
// node: the contract output
// control_plane_ips_per_region, which the node registers as its ExternalIP and
// where check NET-G19 proves that port 53 answers. The parent writes, in the
// zone of its own PowerDNS that encloses the Sovereign's FQDN, the NS set of
// the Sovereign's zone and the glue address of each name server, and nothing
// else under that name. It writes only after every name server has answered
// an authoritative SOA query for the zone over UDP and over TCP; until then it
// writes nothing, says so on the deployment, and asks again. A copy of the
// Sovereign's zone that the parent's PowerDNS hosts itself (the child zone the
// pool-domain manager creates) is deleted after the write: the parent's
// servers answer from such a copy instead of returning the referral.
//
// The child waits for this write before it asks for its certificate: the
// zone-bootstrap Job of bp-powerdns (kit slot 11) of the writer waits for the
// referral and copies the glue into the zone (a secondary transfers it), and
// the certificate webhook (kit slot 49)
// depends on that release.

// ZoneDelegation is the parent's kept decision on the zone of a Sovereign,
// made once when the deployment is created, and the zone the delegation was
// written into once it is completed. The zero value is a deployment created
// before SOV-310: no decision, never delegated, so no certificate (SOV-311).
type ZoneDelegation struct {
	// Decision is ZoneDelegated, or why the zone is not delegated.
	Decision string `json:"decision,omitempty"`
	// WrittenInto is the zone of the parent's PowerDNS that holds the NS set
	// and the glue the parent wrote; empty until the delegation is completed.
	WrittenInto string `json:"writtenInto,omitempty"`
	// WrittenAddresses is the glue the last write carried (GlueOf). A
	// delegation completed before NET-186 has none and is owed once: the same
	// glue written again.
	WrittenAddresses string `json:"writtenAddresses,omitempty"`
}

// GlueOf is the glue of servers as WrittenAddresses keeps it: name=address of
// each name server, sorted, joined by commas.
func GlueOf(servers []NameServer) string {
	glue := make([]string, 0, len(servers))
	for _, s := range servers {
		glue = append(glue, s.Name+"="+s.Address)
	}
	sort.Strings(glue)
	return strings.Join(glue, ",")
}

// MarkWritten keeps the zone a completed write went into and the glue it
// carried (NET-186: a later result naming other addresses owes the
// delegation again, DelegationOwed).
func (z *ZoneDelegation) MarkWritten(zone string, servers []NameServer) {
	z.WrittenInto = zone
	z.WrittenAddresses = GlueOf(servers)
}

// ZoneDelegated is the decision to delegate the zone to its own name servers.
const ZoneDelegated = "delegated"

// Delegated reports the decision to delegate the zone.
func (z ZoneDelegation) Delegated() bool { return z.Decision == ZoneDelegated }

// Completed reports a delegation the parent has written.
func (z ZoneDelegation) Completed() bool { return z.WrittenInto != "" }

// DecideZoneDelegation decides for the Sovereign of req: from the DNS_MODE of
// its variables document and its number of regions (zoneDelegationOf). The
// parent's own document is req.OwnDoc, the one read of the create (SOV-810);
// a req without it is refused, never read again here.
func DecideZoneDelegation(req Request) (ZoneDelegation, error) {
	if req.OwnDoc == nil {
		return ZoneDelegation{}, errors.New("the parent's variables document was not read for this create (Request.OwnDoc)")
	}
	doc, err := childVariables(req, parentAPIURL())
	if err != nil {
		return ZoneDelegation{}, fmt.Errorf("the variables document cannot be built: %w", err)
	}
	mode := doc["DNS_MODE"]
	if DNSModeOf != nil {
		mode = DNSModeOf(req)
	}
	return ZoneDelegation{Decision: zoneDelegationOf(mode, len(moduleRegions(req)))}, nil
}

// DNSModeOf, when set, is the DNS_MODE DecideZoneDelegation reads in place of
// the variables document's own; nil reads the document. No create request
// sets the key (contract C5), so the tests of the handler replace it to create
// a Sovereign whose zone the parent's DNS keeps.
var DNSModeOf func(Request) string

func zoneDelegationOf(dnsMode string, regions int) string {
	switch {
	case dnsMode != "delegated":
		return fmt.Sprintf("DNS_MODE is %q: the parent's DNS keeps the zone (contract C5)", dnsMode)
	case regions < 1:
		return fmt.Sprintf("the Sovereign has %d regions: a zone is delegated to the name server of a region", regions)
	}
	return ZoneDelegated
}

// DelegationOwed reports a delegation the parent takes up again at its start
// (handler restoreFromStore), with the same idempotent write, while the
// result names its name servers: one decided and not completed, and one
// completed whose glue differs from the name servers' addresses now (NET-186:
// the glue follows the name servers from the control-plane nodes to the edge
// balancer).
func DelegationOwed(decision ZoneDelegation, result *Result) bool {
	return decision.Delegated() && result != nil && len(result.NameServers) > 0 &&
		(!decision.Completed() || decision.WrittenAddresses != GlueOf(result.NameServers))
}

// moduleRegions is the regions of req as the provider module gets them
// (contractRegions): req.Regions, or the one region of the legacy fields.
func moduleRegions(req Request) []RegionSpec {
	if len(req.Regions) > 0 {
		return req.Regions
	}
	return []RegionSpec{{CloudRegion: req.Region}}
}

// DelegationTTL is the TTL, in seconds, of the NS set and the glue the parent
// writes.
const DelegationTTL = 300

// NameServer is one name server of the Sovereign's zone.
type NameServer struct {
	Name    string `json:"name"`    // ns<i>.<fqdn>., i counting the regions from 1
	Address string `json:"address"` // public IPv4 address of the region's name server (nameServerAddresses)
	Region  string `json:"region"`  // region code (regionCode)
}

// nameServerAddresses is the public address, per region code, at which the
// name server of each region answers. A module that emits edge_addresses has
// a balancer per region whose listeners on 53/UDP and 53/TCP lead to dnsdist
// on the edge nodes: the glue is the edge address, and port 53 of the
// control-plane nodes closes once the module's dns_edge_only is set (the old
// path keeps answering until then). A module without that output serves port 53 on the
// region's primary control-plane node (control_plane_ips_per_region). The two
// are never mixed: the output decides (edge != nil), an edge address left
// empty is an error, and a region the edge addresses leave out fails the
// delegation (DelegationNameServers) rather than taking a control-plane
// address.
func nameServerAddresses(edge, controlPlane map[string]string) (map[string]string, error) {
	if edge == nil {
		return controlPlane, nil
	}
	regions := make([]string, 0, len(edge))
	for region, address := range edge {
		if address == "" {
			regions = append(regions, region)
		}
	}
	if len(regions) > 0 {
		sort.Strings(regions)
		return nil, fmt.Errorf("name servers: the module's edge_addresses has no address for region %q: the glue never falls back to a control-plane address", strings.Join(regions, `", "`))
	}
	return edge, nil
}

// DelegationNameServers returns one name server per region of regions, in
// that order: ns<i>.<zone>. at the address perRegion holds for the region's
// code. It fails when a region has no IPv4 address there: a delegation that
// leaves a region out is never written.
func DelegationNameServers(zone string, regions []RegionSpec, perRegion map[string]string) ([]NameServer, error) {
	zone = canonicalZone(zone)
	if zone == "." {
		return nil, errors.New("name servers: the Sovereign has no FQDN")
	}
	if len(regions) == 0 {
		return nil, errors.New("name servers: the Sovereign has no region")
	}
	out := make([]NameServer, 0, len(regions))
	for i, r := range regions {
		code := strings.TrimSpace(regionCode(r))
		address := strings.TrimSpace(perRegion[code])
		if ip := net.ParseIP(address); ip == nil || ip.To4() == nil {
			return nil, fmt.Errorf("name servers: region %q has no public IPv4 address for its name server (got %q)", code, address)
		}
		out = append(out, NameServer{Name: "ns" + strconv.Itoa(i+1) + "." + zone, Address: address, Region: code})
	}
	return out, nil
}

// DelegationRRSets returns the records the parent writes in its own zone: the
// NS set of zone and one glue A record per name server, each REPLACE (a
// rewrite of the same set is a no-op).
func DelegationRRSets(zone string, servers []NameServer) []powerdns.RRSet {
	zone = canonicalZone(zone)
	ns := powerdns.RRSet{Name: zone, Type: "NS", TTL: DelegationTTL, ChangeType: "REPLACE"}
	out := []powerdns.RRSet{}
	for _, s := range servers {
		ns.Records = append(ns.Records, powerdns.Record{Content: canonicalZone(s.Name)})
		out = append(out, powerdns.RRSet{
			Name: canonicalZone(s.Name), Type: "A", TTL: DelegationTTL, ChangeType: "REPLACE",
			Records: []powerdns.Record{{Content: s.Address}},
		})
	}
	return append([]powerdns.RRSet{ns}, out...)
}

// DelegationZones is what the delegation needs of the parent's PowerDNS
// (internal/powerdns.Client).
type DelegationZones interface {
	ZoneExists(ctx context.Context, name string) (bool, error)
	DeleteZone(ctx context.Context, name string) error
	PatchRRSets(ctx context.Context, zone string, rrsets []powerdns.RRSet) error
}

// DelegationZonesOf is client as the delegation needs it: nil when client is
// nil or cannot delete a zone, which StartDelegation reports as an error Event.
func DelegationZonesOf(client any) DelegationZones {
	z, _ := client.(DelegationZones)
	return z
}

// NameServerProbe asks address for the SOA of zone over network ("udp" or
// "tcp"); nil means an authoritative answer.
type NameServerProbe func(ctx context.Context, network, address, zone string) error

// Delegator writes the delegation of one Sovereign's zone.
type Delegator struct {
	Zones DelegationZones
	Probe NameServerProbe             // nil: ProbeNameServer
	Every time.Duration               // pause between two rounds; 0: 15 s
	Emit  func(level, message string) // nil: discarded
}

// ParentZone returns the closest zone of the parent's PowerDNS that strictly
// encloses zone ("" when the parent hosts none: the owner's registrar
// delegates such a Sovereign).
func (d Delegator) ParentZone(ctx context.Context, zone string) (string, error) {
	labels := strings.Split(strings.TrimSuffix(canonicalZone(zone), "."), ".")
	for i := 1; i < len(labels)-1; i++ {
		candidate := strings.Join(labels[i:], ".") + "."
		hosted, err := d.Zones.ZoneExists(ctx, candidate)
		if err != nil {
			return "", fmt.Errorf("the parent's zone %s: %w", candidate, err)
		}
		if hosted {
			return candidate, nil
		}
	}
	return "", nil
}

// Delegate waits until every name server answers for zone over UDP and TCP,
// then writes the NS set and the glue into parentZone and deletes the
// parent's own copy of zone. A round that finds a name server silent, or a
// write that fails, is reported and repeated after Every; ctx ends the wait.
func (d Delegator) Delegate(ctx context.Context, parentZone, zone string, servers []NameServer) error {
	parentZone, zone = canonicalZone(parentZone), canonicalZone(zone)
	if parentZone == "." || !strings.HasSuffix(zone, "."+parentZone) {
		return fmt.Errorf("the delegation of %s: %s is no zone that encloses it", zone, parentZone)
	}
	if len(servers) == 0 {
		return fmt.Errorf("the delegation of %s: no name server", zone)
	}
	return d.whenAnswering(ctx, zone, servers, func(emit func(string, string)) error {
		return d.write(ctx, parentZone, zone, servers, emit)
	})
}

// whenAnswering runs write once every server answers for zone over UDP and
// TCP: a round that finds a server silent, or a write that fails, is reported
// and repeated after Every; ctx ends the wait (also for the pool zones, SOV-330).
func (d Delegator) whenAnswering(ctx context.Context, zone string, servers []NameServer, write func(emit func(string, string)) error) error {
	probe, every, emit := d.Probe, d.Every, d.Emit
	if probe == nil {
		probe = ProbeNameServer
	}
	if every <= 0 {
		every = 15 * time.Second
	}
	if emit == nil {
		emit = func(string, string) {}
	}
	said := ""
	for {
		waits := []string{}
		for _, s := range servers {
			for _, network := range []string{"udp", "tcp"} {
				if err := probe(ctx, network, s.Address, zone); err != nil {
					waits = append(waits, fmt.Sprintf("%s (region %s, %s) over %s: %v", s.Name, s.Region, s.Address, network, err))
				}
			}
		}
		var err error
		if len(waits) == 0 {
			if err = write(emit); err == nil {
				return nil
			}
		}
		text := fmt.Sprintf("the delegation of %s waits: the parent writes it only when every name server answers for the zone over UDP and TCP: %s", zone, strings.Join(waits, "; "))
		if err != nil {
			text = fmt.Sprintf("the delegation of %s was not written, it is written again: %v", zone, err)
		}
		if text != said && (ctx.Err() == nil || said == "") { // an answer cut by the end of ctx is no answer
			emit("warn", text)
			said = text
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("the delegation of %s was not written before the deadline: %s", zone, said)
		case <-time.After(every):
		}
	}
}

func (d Delegator) write(ctx context.Context, parentZone, zone string, servers []NameServer, emit func(string, string)) error {
	if err := d.Zones.PatchRRSets(ctx, parentZone, DelegationRRSets(zone, servers)); err != nil {
		return fmt.Errorf("write the NS set and the glue into %s: %w", parentZone, err)
	}
	names := []string{}
	for _, s := range servers {
		names = append(names, s.Name+" "+s.Address)
	}
	emit("info", fmt.Sprintf("the parent delegates %s to its own name servers (%s): NS set and glue written into %s", zone, strings.Join(names, ", "), parentZone))
	hosted, err := d.Zones.ZoneExists(ctx, zone)
	if err != nil {
		return fmt.Errorf("read the parent's copy of %s: %w", zone, err)
	}
	if hosted {
		if err := d.Zones.DeleteZone(ctx, zone); err != nil {
			return fmt.Errorf("delete the parent's copy of %s: %w", zone, err)
		}
		emit("info", fmt.Sprintf("the parent's own copy of %s is deleted: its name servers now answer with the referral", zone))
	}
	return nil
}

// probeTimeout bounds one probe, the dial included.
var probeTimeout = 5 * time.Second

// probeDial opens the connection of one probe. The tests replace it.
var probeDial = func(ctx context.Context, network, address string) (net.Conn, error) {
	return (&net.Dialer{}).DialContext(ctx, network, address)
}

// ProbeNameServer asks address, port 53, for the SOA of zone over network,
// without recursion. It returns nil only for an authoritative answer (AA set,
// NOERROR) that holds an SOA record of zone.
func ProbeNameServer(ctx context.Context, network, address, zone string) error {
	zone = canonicalZone(zone)
	msg, err := dnsQuery(zone, 6)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	conn, err := probeDial(ctx, network, net.JoinHostPort(address, "53"))
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	reply, err := dnsExchange(conn, network, msg)
	if err != nil {
		return err
	}
	return soaAnswer(reply, zone)
}

// dnsQuery is a query for name of type qtype, class IN, with a random ID and
// RD clear: a name server is asked for what it holds itself.
func dnsQuery(name string, qtype uint16) ([]byte, error) {
	var id [2]byte
	if _, err := rand.Read(id[:]); err != nil {
		return nil, err
	}
	msg := []byte{id[0], id[1], 0, 0, 0, 1, 0, 0, 0, 0, 0, 0}
	for _, label := range strings.Split(strings.TrimSuffix(name, "."), ".") {
		if label == "" || len(label) > 63 {
			return nil, fmt.Errorf("%q is no DNS name", name)
		}
		msg = append(append(msg, byte(len(label))), label...)
	}
	msg = append(msg, 0)
	msg = binary.BigEndian.AppendUint16(msg, qtype)
	return binary.BigEndian.AppendUint16(msg, 1), nil
}

// dnsExchange writes msg on conn and returns the first reply to it: the same
// ID, the QR bit and the same question. Over TCP each message carries its
// two-byte length; over UDP a datagram that is no reply is skipped.
func dnsExchange(conn net.Conn, network string, msg []byte) ([]byte, error) {
	if network == "tcp" {
		n := len(msg)
		if n > math.MaxUint16 {
			return nil, fmt.Errorf("a DNS message of %d bytes is too long", n)
		}
		if _, err := conn.Write(append(binary.BigEndian.AppendUint16(nil, uint16(n)), msg...)); err != nil {
			return nil, err
		}
		var size [2]byte
		if _, err := io.ReadFull(conn, size[:]); err != nil {
			return nil, err
		}
		reply := make([]byte, binary.BigEndian.Uint16(size[:]))
		if _, err := io.ReadFull(conn, reply); err != nil {
			return nil, err
		}
		return reply, isReply(reply, msg)
	}
	if _, err := conn.Write(msg); err != nil {
		return nil, err
	}
	buf := make([]byte, 65535)
	for {
		n, err := conn.Read(buf)
		if err != nil {
			return nil, err
		}
		if isReply(buf[:n], msg) == nil {
			return buf[:n], nil
		}
	}
}

func isReply(reply, msg []byte) error {
	question := msg[12:]
	switch {
	case len(reply) < 12+len(question):
		return fmt.Errorf("a reply of %d bytes is too short", len(reply))
	case !bytes.Equal(reply[0:2], msg[0:2]):
		return errors.New("the reply carries another ID")
	case reply[2]&0x80 == 0:
		return errors.New("the reply has no QR bit")
	case binary.BigEndian.Uint16(reply[4:6]) != 1 || !bytes.EqualFold(reply[12:12+len(question)], question):
		return errors.New("the reply answers another question")
	}
	return nil
}

// soaAnswer judges a reply to the SOA query for zone.
func soaAnswer(reply []byte, zone string) error {
	rcode := int(reply[3] & 0x0f)
	if rcode != 0 {
		names := []string{"NOERROR", "FORMERR", "SERVFAIL", "NXDOMAIN", "NOTIMP", "REFUSED"}
		if rcode < len(names) {
			return fmt.Errorf("the answer is %s", names[rcode])
		}
		return fmt.Errorf("the answer has rcode %d", rcode)
	}
	if reply[2]&0x04 == 0 {
		return errors.New("the answer is not authoritative (AA clear): the server does not hold the zone")
	}
	off, err := skipName(reply, 12)
	if err != nil {
		return err
	}
	off += 4
	for i := 0; i < int(binary.BigEndian.Uint16(reply[6:8])); i++ {
		owner, next, err := readName(reply, off)
		if err != nil {
			return err
		}
		if next+10 > len(reply) {
			return errors.New("an answer record is cut short")
		}
		rtype, size := binary.BigEndian.Uint16(reply[next:next+2]), int(binary.BigEndian.Uint16(reply[next+8:next+10]))
		if rtype == 6 && strings.EqualFold(owner, zone) {
			return nil
		}
		off = next + 10 + size
	}
	return fmt.Errorf("the authoritative answer holds no SOA record of %s", zone)
}

func skipName(msg []byte, off int) (int, error) {
	_, next, err := readName(msg, off)
	return next, err
}

// readName reads the name at off, following compression pointers, and
// returns it with a trailing dot and the offset after it in place.
func readName(msg []byte, off int) (string, int, error) {
	labels, next, jumps := []string{}, -1, 0
	for {
		if off >= len(msg) {
			return "", 0, errors.New("a name runs past the end of the reply")
		}
		size := int(msg[off])
		switch {
		case size == 0:
			if next < 0 {
				next = off + 1
			}
			return strings.Join(labels, ".") + ".", next, nil
		case size&0xc0 == 0xc0:
			if off+1 >= len(msg) || jumps > 32 {
				return "", 0, errors.New("a compressed name is broken")
			}
			if next < 0 {
				next = off + 2
			}
			off, jumps = int(binary.BigEndian.Uint16(msg[off:off+2])&0x3fff), jumps+1
		default:
			if off+1+size > len(msg) {
				return "", 0, errors.New("a label runs past the end of the reply")
			}
			labels = append(labels, string(msg[off+1:off+1+size]))
			off += 1 + size
		}
	}
}

// canonicalZone is name in lower case with one trailing dot.
func canonicalZone(name string) string {
	return strings.ToLower(strings.TrimSuffix(strings.TrimSpace(name), ".")) + "."
}

// DelegationDeadline is how long a delegation waits for the Sovereign's name
// servers after its deployment was last being installed: the child creates its
// zone late in the install of its kit, so the wait has no end during it
// (DelegationHolder.Installing).
var DelegationDeadline = 2 * time.Hour

// DelegationEvery is the pause between two rounds of a delegation that runs in
// the background; 0 is 15 s. The tests shorten it.
var DelegationEvery time.Duration

// DelegationProbe asks a name server for the zone; nil is ProbeNameServer.
// The tests of this package and of the handler replace it.
var DelegationProbe NameServerProbe

// delegationRun is one running delegation of a zone, until its goroutine ends.
type delegationRun struct {
	cancel func()
	done   chan struct{}
}

var (
	delegationRunsMu sync.Mutex
	delegationRuns   = map[string]*delegationRun{}
	// parkedDelegations: the starts made before a client was wired, by zone.
	parkedDelegations = map[string]func(DelegationZones){}
)

// StartDelegation delegates the zone of a new Sovereign (result) to its own
// name servers in the background (handler: after the Phase-0 records, on a
// first run, on a retry, and at the parent's start for a delegation decided
// and not completed) when decision, the deployment's Request.ZoneDelegation,
// is to delegate: it ends a run of the same zone, finds the zone of the
// parent's PowerDNS that encloses the Sovereign's FQDN, runs Delegate there
// and gives that zone to written (nil: not kept). It goes on while holder is
// being installed and for DelegationDeadline after that; when it then stops,
// the reason is kept by holder and is an error Event.
// Every wait, write and failure is an Event of phase dns-delegation given to
// emit (nil: discarded). A parent that hosts no enclosing zone writes nothing
// and warns with the name servers and addresses its owner must delegate to.
// Otherwise it says why it does not delegate: error for a decision that is not
// to delegate (none, as for a deployment created before the decision existed,
// or one kept for two regions before NET-200), for no result and for no name
// server: no referral will come, so the child's install waits for a
// delegation that never comes and the Sovereign gets no certificate; and warn
// without a client of the parent's PowerDNS (zones nil): that start is parked
// until WireDelegationZones.
func StartDelegation(zones DelegationZones, decision ZoneDelegation, result *Result, holder DelegationHolder, emit func(Event), written func(zone string)) {
	if emit == nil {
		emit = func(Event) {} // the events are discarded; the delegation still runs
	}
	say := func(level, message string) {
		emit(Event{Time: time.Now().UTC().Format(time.RFC3339), Phase: "dns-delegation", Level: level, Message: message})
	}
	if result == nil {
		say("error", "the delegation is not written: the provisioning gave no result")
		return
	}
	fqdn, servers := result.SovereignFQDN, append([]NameServer(nil), result.NameServers...)
	switch {
	case decision.Decision == "":
		say("error", "the zone of "+fqdn+" is not delegated: the deployment was created before the parent delegated zones, so no referral will come and the Sovereign gets no certificate")
		return
	case !decision.Delegated():
		say("error", "the zone of "+fqdn+" is not delegated: "+decision.Decision+"; no referral will come and the Sovereign gets no certificate")
		return
	case len(servers) == 0:
		say("error", "the delegation of "+fqdn+" is not written: the provisioning result names no name server")
		return
	case zones == nil:
		say("warn", "the delegation of "+fqdn+" waits: no client of the parent's PowerDNS that writes and deletes zones is wired yet; it starts when one is (WireDelegationZones)")
		delegationRunsMu.Lock()
		parkedDelegations[canonicalZone(fqdn)] = func(z DelegationZones) { StartDelegation(z, decision, result, holder, emit, written) }
		delegationRunsMu.Unlock()
		return
	}
	key := canonicalZone(fqdn)
	// Read before the run, so a test that replaces them never races the run.
	d := Delegator{Zones: zones, Probe: DelegationProbe, Every: DelegationEvery, Emit: say}
	startDelegationRun(key, holder, func(ctx context.Context) {
		parent, err := d.parentZoneAnswering(ctx, fqdn)
		switch {
		case err != nil:
			holder.ended(ctx, fqdn, err, say)
		case parent == "":
			say("warn", "the parent's PowerDNS holds no zone that encloses "+fqdn+": nothing is written, its owner must delegate "+key+" to "+nameServerList(servers)+" (the NS set and the glue in the zone above it), or the Sovereign's install waits for that delegation and fails at its deadline")
		default:
			if err := d.Delegate(ctx, parent, fqdn, servers); holder.ended(ctx, fqdn, err, say) && written != nil {
				written(parent)
			}
		}
	})
}

// startDelegationRun runs body in the background as the one run of key until
// holder has not been installing for DelegationDeadline: a run of the same key
// ends first, StopDelegation(key) ends this one.
func startDelegationRun(key string, holder DelegationHolder, body func(ctx context.Context)) {
	ctx, cancel := context.WithCancelCause(context.Background())
	deadline := DelegationDeadline
	run := &delegationRun{cancel: func() { cancel(nil) }, done: make(chan struct{})}
	delegationRunsMu.Lock()
	previous := delegationRuns[key]
	delegationRuns[key] = run
	delegationRunsMu.Unlock()
	previous.end() // a run of the same zone ends before this one starts
	go holder.watch(ctx, cancel, deadline)
	go func() {
		defer func() {
			delegationRunsMu.Lock()
			if delegationRuns[key] == run {
				delete(delegationRuns, key)
			}
			delegationRunsMu.Unlock()
			cancel(nil)
			close(run.done)
		}()
		body(ctx)
	}()
}

// StopDelegation ends a delegation of the zone fqdn that StartDelegation runs
// and waits until it has ended (at most 30 s), so it writes nothing after the
// call. A zone with no delegation running is no error.
func StopDelegation(fqdn string) {
	key := canonicalZone(fqdn)
	delegationRunsMu.Lock()
	run := delegationRuns[key]
	delete(delegationRuns, key)
	delete(parkedDelegations, key)
	delegationRunsMu.Unlock()
	run.end()
}

// end cancels the run and waits until its goroutine has ended (at most 30 s).
// A nil run is no run.
func (r *delegationRun) end() {
	if r == nil {
		return
	}
	r.cancel()
	select {
	case <-r.done:
	case <-time.After(30 * time.Second):
	}
}

// RemoveDelegation deletes, for the wipe of the Sovereign fqdn, what
// Delegator.write wrote: it ends a running delegation first (StopDelegation),
// then deletes the NS set and the glue of result's name servers from
// decision.WrittenInto or, decided and not completed (the write may have
// landed before a restart), from the zone ParentZone finds. Never decided for
// delegation, or no name server: no request. A zone that is gone holds no
// delegation: that is no failure. A failure is returned and emitted.
func RemoveDelegation(ctx context.Context, zones DelegationZones, fqdn string, decision ZoneDelegation, result *Result, emit func(level, message string)) error {
	StopDelegation(fqdn)
	if !decision.Delegated() || result == nil || len(result.NameServers) == 0 {
		return nil
	}
	if emit == nil {
		emit = func(string, string) {}
	}
	fail := func(err error) error {
		emit("error", err.Error()+"; the wipe may run again (idempotent), or delete them by hand")
		return err
	}
	if zones == nil {
		return fail(fmt.Errorf("the delegation of %s is not deleted: no client of the parent's PowerDNS that writes and deletes zones is wired", fqdn))
	}
	parent := decision.WrittenInto
	if parent == "" {
		found, err := Delegator{Zones: zones}.ParentZone(ctx, fqdn)
		if err != nil {
			return fail(fmt.Errorf("the delegation of %s is not deleted: %w", fqdn, err))
		}
		if found == "" {
			emit("info", "the parent's PowerDNS holds no zone that encloses "+fqdn+": it holds no delegation of it to delete")
			return nil
		}
		parent = found
	}
	rrsets := DelegationRRSets(fqdn, result.NameServers)
	for i := range rrsets {
		rrsets[i] = powerdns.RRSet{Name: rrsets[i].Name, Type: rrsets[i].Type, ChangeType: "DELETE"}
	}
	err := powerdns.DeleteRRSets(ctx, zones, parent, rrsets)
	if errors.Is(err, powerdns.ErrZoneGone) {
		emit("info", "the zone "+parent+" is gone from the parent's PowerDNS: it holds no delegation of "+fqdn+" to delete")
		return nil
	}
	if err != nil {
		return fail(fmt.Errorf("the delegation of %s is not deleted from %s: %w", fqdn, parent, err))
	}
	emit("info", "the delegation of "+canonicalZone(fqdn)+" is deleted from "+parent+": its NS set and the glue of "+nameServerList(result.NameServers))
	return nil
}

// nameServerList is "ns1.<zone>. at <address>" for each server, comma-separated.
func nameServerList(servers []NameServer) string {
	out := make([]string, 0, len(servers))
	for _, s := range servers {
		out = append(out, canonicalZone(s.Name)+" at "+s.Address)
	}
	return strings.Join(out, ", ")
}

// WireDelegationZones starts, with zones, every delegation StartDelegation
// parked because no client of the parent's PowerDNS was wired yet: the handler
// calls it when it wires that client.
func WireDelegationZones(zones DelegationZones) {
	delegationRunsMu.Lock()
	parked := parkedDelegations
	parkedDelegations = map[string]func(DelegationZones){}
	delegationRunsMu.Unlock()
	for _, start := range parked {
		start(zones)
	}
}
