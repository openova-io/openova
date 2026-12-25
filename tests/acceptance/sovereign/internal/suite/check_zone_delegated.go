package suite

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check SOV-G19, the Sovereign's zone resolves by delegation from outside
// (SOV-310).
//
// The parent writes, in its own zone, the NS set of the Sovereign's zone, one
// name server per region, and the glue of each, the ExternalIP of the region's
// primary control-plane node (products/catalyst/bootstrap/api/internal/
// provisioner/delegation.go); the Sovereign's PowerDNS serves the zone.
// From the gate run's machine, outside every network of the Sovereign:
//
//   - each region's name-server address (the ExternalIP of its control-plane
//     nodes, as check NET-G19 reads them) answers the SOA of the zone and its
//     probe record, console.<zone> A, with authority: the Sovereign's own
//     answer;
//   - the public resolvers 1.1.1.1 and 9.9.9.9 (the two the gate Job's
//     NetworkPolicy admits on port 53, scripts/gate-parent-job.sh) each
//     return, within 60 seconds: the referral as they resolve it, an NS set
//     of one name per region whose addresses are one control-plane ExternalIP
//     of each region; the SOA equal to the Sovereign's own (the serial aside,
//     which a resolver may hold for the SOA's TTL); the probe record equal to
//     the Sovereign's own answer.
//
// In each region the wildcard Certificate of the zone (sovereign-tls,
// *.<zone>) is Ready, and the solver its ClusterIssuer takes for the zone (the
// one whose dnsZones holds it most closely, else the one without a selector,
// as cert-manager picks) writes to the region's own PowerDNS, the Service
// powerdns in namespace powerdns: in one region, the writer of the zones, it is
// the DNS-01 webhook, which writes by the API; in every other region it is
// cert-manager's rfc2136 solver, whose signed update that PowerDNS forwards to
// the writer, because a record written by the API into a copy of the zone is
// in that copy alone. The solver for the names of the Organizations may name
// another. The check creates nothing.
const zoneDelegatedID = "SOV-G19"

const (
	dnsTypeNS          = 2
	zoneDelegatedProbe = "console"
)

// zoneDelegatedPowerDNSHosts are the in-cluster names of the Service of the
// Sovereign's own PowerDNS (kit slot 11): the solver's API host is one of
// them exactly.
var zoneDelegatedPowerDNSHosts = []string{"powerdns.powerdns.svc", "powerdns.powerdns.svc.cluster.local"}

// zoneDelegatedResolvers are the public resolvers the check asks.
var zoneDelegatedResolvers = []string{"1.1.1.1", "9.9.9.9"}

// zoneDelegatedWithin bounds the wait for the resolvers; zoneDelegatedEvery is
// the pause between two rounds. The tests shorten both.
var (
	zoneDelegatedWithin = 60 * time.Second
	zoneDelegatedEvery  = 5 * time.Second
)

// dnsRecord is one resource record of a reply, its data as text: an address
// for A, a name for NS, "mname rname serial refresh retry expire minimum" for
// SOA.
type dnsRecord struct {
	Name, Data string
	Type       uint16
}

type zoneDelegatedCheck struct{}

func init() { RegisterCheck(zoneDelegatedCheck{}) }

func (zoneDelegatedCheck) ID() string { return zoneDelegatedID }

func (zoneDelegatedCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	fqdn := strings.ToLower(strings.TrimSuffix(sovereignFQDN(cc.Prior), "."))
	if fqdn == "" {
		return errors.New("the run did not learn the name of the Sovereign: step D0.1 recorded no sovereignFQDN")
	}
	zone, probe := fqdn+".", zoneDelegatedProbe+"."+fqdn+"."
	rec.Step(zoneDelegatedID+".1", "the public resolvers return the Sovereign's zone by delegation to one name server per region", func(ev Evidence) error {
		regions := map[string][]string{}
		own := map[string]bool{}
		ownProbe := ""
		for _, region := range cc.Regions {
			addresses, err := controlPlaneExternalIPs(ctx, region)
			if err != nil {
				return err
			}
			if len(addresses) == 0 {
				return fmt.Errorf("no control-plane node of region %s has an ExternalIP address: not measured", region.ID)
			}
			regions[region.ID] = addresses
			soa, err := askRecords(ctx, addresses[0], zone, dnsTypeSOA, true)
			if err != nil {
				return fmt.Errorf("region %s: the Sovereign's name server %s: %w", region.ID, addresses[0], err)
			}
			own[soaWithoutSerial(soa)] = true
			got, err := askRecords(ctx, addresses[0], probe, dnsTypeA, true)
			if err != nil {
				return fmt.Errorf("region %s: the Sovereign's name server %s, %s: %w", region.ID, addresses[0], probe, err)
			}
			if ownProbe != "" && got != ownProbe {
				return fmt.Errorf("the Sovereign's name servers disagree on %s: %q and %q", probe, ownProbe, got)
			}
			ownProbe = got
		}
		ev["controlPlaneAddresses"], ev["ownProbe"] = regions, ownProbe
		deadline := time.Now().Add(zoneDelegatedWithin)
		var failures []string
		for {
			failures = nil
			seen := map[string]any{}
			for _, resolver := range zoneDelegatedResolvers {
				view, err := resolverView(ctx, resolver, zone, probe, regions, own, ownProbe)
				seen[resolver] = view
				if err != nil {
					failures = append(failures, resolver+": "+err.Error())
				}
			}
			ev["resolvers"] = seen
			if len(failures) == 0 || !time.Now().Add(zoneDelegatedEvery).Before(deadline) {
				break
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(zoneDelegatedEvery):
			}
		}
		if len(failures) > 0 {
			return fmt.Errorf("within %s: %s", zoneDelegatedWithin, strings.Join(failures, "; "))
		}
		return nil
	})
	writer, updating := "", 0 // the region that writes by the API, and how many send updates
	for i, region := range cc.Regions {
		rec.Step(zoneDelegatedID+"."+strconv.Itoa(i+2), "the wildcard certificate of region "+region.ID+" is Ready and its DNS-01 issuer writes to the Sovereign's own PowerDNS", func(ev Evidence) error {
			certs, err := region.GetList(ctx, "certificates.cert-manager.io", "kube-system")
			if err != nil {
				return err
			}
			issuer := ""
			for _, c := range certs {
				names, _ := c.Get("spec", "dnsNames").([]any)
				for _, name := range names {
					if s, _ := name.(string); strings.EqualFold(s, "*."+fqdn) {
						status, reason, _, _ := c.Condition("Ready")
						ev["certificate"], ev["ready"] = c.Name(), status
						if status != "True" {
							return fmt.Errorf("certificate %s for *.%s is not Ready (%q, %s)", c.Name(), fqdn, status, reason)
						}
						issuer = c.Str("spec", "issuerRef", "name")
					}
				}
			}
			if issuer == "" {
				return fmt.Errorf("no certificate of kube-system names *.%s", fqdn)
			}
			issuers, err := region.GetList(ctx, "clusterissuers.cert-manager.io", "")
			if err != nil {
				return err
			}
			for _, ci := range issuers {
				if ci.Name() != issuer {
					continue
				}
				solver, zone := solverFor(ci.Objects("spec", "acme", "solvers"), fqdn)
				ev["issuer"], ev["solverZone"] = issuer, zone
				if solver == nil {
					return fmt.Errorf("ClusterIssuer %s has no solver for %s", issuer, fqdn)
				}
				if solver.Get("dns01", "rfc2136") != nil {
					if err := ownSignedUpdate(solver, ev); err != nil {
						return fmt.Errorf("ClusterIssuer %s, the solver for %s: %w", issuer, fqdn, err)
					}
					if updating++; updating == len(cc.Regions) {
						return fmt.Errorf("the solver for %s sends updates in every region, so no region writes the zone", fqdn)
					}
					return nil
				}
				if solver.Get("dns01", "webhook") == nil {
					return fmt.Errorf("the solver of ClusterIssuer %s for %s is no DNS-01 webhook and no signed update", issuer, fqdn)
				}
				host := solver.Str("dns01", "webhook", "config", "host")
				ev["webhookHost"] = host
				u, err := url.Parse(host)
				if err != nil || !slices.Contains(zoneDelegatedPowerDNSHosts, u.Hostname()) {
					return fmt.Errorf("ClusterIssuer %s writes the DNS-01 challenges of %s to %q, not to the Sovereign's own PowerDNS (%s)", issuer, fqdn, host, strings.Join(zoneDelegatedPowerDNSHosts, " or "))
				}
				if writer != "" {
					return fmt.Errorf("the solvers for %s write by the API in the regions %s and %s: one region writes the zone, and a record written into the other's copy is in that copy alone", fqdn, writer, region.ID)
				}
				writer = region.ID
				return nil
			}
			return fmt.Errorf("the ClusterIssuer %s of the certificate does not exist", issuer)
		})
	}
	return nil
}

// ownSignedUpdate refuses an rfc2136 solver that does not send a signed update
// to the region's own PowerDNS on port 53, cert-manager's default port.
func ownSignedUpdate(solver kube.Object, ev Evidence) error {
	server := solver.Str("dns01", "rfc2136", "nameserver")
	key := solver.Str("dns01", "rfc2136", "tsigKeyName")
	ev["updateServer"], ev["updateKey"] = server, key
	host, port, err := net.SplitHostPort(server)
	if err != nil {
		host, port = server, "53"
	}
	if port != "53" || !slices.Contains(zoneDelegatedPowerDNSHosts, host) {
		return fmt.Errorf("it sends its updates to %q, not to the Sovereign's own PowerDNS (%s) on 53", server, strings.Join(zoneDelegatedPowerDNSHosts, " or "))
	}
	if key == "" || solver.Str("dns01", "rfc2136", "tsigSecretSecretRef", "name") == "" {
		return errors.New("its updates are not signed: it names no TSIG key or no Secret")
	}
	return nil
}

// controlPlaneExternalIPs are the ExternalIP addresses of the nodes labelled
// as control plane, sorted, each once.
func controlPlaneExternalIPs(ctx context.Context, region kube.Region) ([]string, error) {
	nodes, err := region.GetList(ctx, "nodes", "")
	if err != nil {
		return nil, err
	}
	seen, out := map[string]bool{}, []string{}
	for _, node := range nodes {
		if node.Str("metadata", "labels", peerPortsRoleLabel) != "control-plane" {
			continue
		}
		for _, a := range node.Objects("status", "addresses") {
			if ip := a.Str("address"); a.Str("type") == "ExternalIP" && ip != "" && !seen[ip] {
				seen[ip], out = true, append(out, ip)
			}
		}
	}
	sort.Strings(out)
	return out, nil
}

// resolverView asks one resolver for the zone's NS set and the address of each
// of its names, its SOA and the probe record, and judges them.
func resolverView(ctx context.Context, resolver, zone, probe string, regions map[string][]string, own map[string]bool, ownProbe string) (map[string]any, error) {
	view := map[string]any{}
	soa, err := askRecords(ctx, resolver, zone, dnsTypeSOA, false)
	view["soa"] = soa
	if err != nil {
		return view, fmt.Errorf("SOA of %s: %w", zone, err)
	}
	if !own[soaWithoutSerial(soa)] {
		return view, fmt.Errorf("the SOA of %s is %q, not the Sovereign's own", zone, soa)
	}
	got, err := askRecords(ctx, resolver, probe, dnsTypeA, false)
	view["probe"] = got
	if err != nil {
		return view, fmt.Errorf("%s: %w", probe, err)
	}
	if got != ownProbe {
		return view, fmt.Errorf("%s is %q, the Sovereign's own name servers answer %q", probe, got, ownProbe)
	}
	nsText, err := askRecords(ctx, resolver, zone, dnsTypeNS, false)
	view["ns"] = nsText
	if err != nil {
		return view, fmt.Errorf("NS of %s: %w", zone, err)
	}
	names := strings.Fields(nsText)
	if len(names) != len(regions) {
		return view, fmt.Errorf("the NS set of %s is %v: %d names for %d regions", zone, names, len(names), len(regions))
	}
	glue := map[string]string{}
	owner := map[string]string{}
	for _, name := range names {
		address, err := askRecords(ctx, resolver, name, dnsTypeA, false)
		glue[name] = address
		if err != nil {
			return view, fmt.Errorf("the address of name server %s: %w", name, err)
		}
		if strings.Contains(address, " ") {
			return view, fmt.Errorf("name server %s has more than one address: %s", name, address)
		}
		for id, addresses := range regions {
			for _, a := range addresses {
				if a == address {
					if owner[id] != "" {
						return view, fmt.Errorf("name servers %s and %s are both in region %s (%s)", owner[id], name, id, address)
					}
					owner[id] = name
				}
			}
		}
	}
	view["glue"] = glue
	for id := range regions {
		if owner[id] == "" {
			return view, fmt.Errorf("no name server of %s is at a control-plane address of region %s (%v; the NS set's addresses are %v)", zone, id, regions[id], glue)
		}
	}
	return view, nil
}

// askRecords asks address (port 53, over UDP) for name of type qtype and
// returns the data of the answer records of that type, sorted and joined by
// blanks. authoritative requires the AA bit (the Sovereign's own server).
func askRecords(ctx context.Context, address, name string, qtype uint16, authoritative bool) (string, error) {
	msg, err := dnsQueryMessage(name, qtype)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, nameServersTimeout)
	defer cancel()
	conn, err := nameServersDial(ctx, "udp", net.JoinHostPort(address, strconv.Itoa(nameServersPort)))
	if err != nil {
		return "", err
	}
	defer func() { _ = conn.Close() }()
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	reply, err := exchangeDNS(conn, "udp", msg)
	if err != nil {
		return "", err
	}
	flags := binary.BigEndian.Uint16(reply[2:4])
	if rcode := int(flags & 0x000f); rcode != 0 {
		return "", fmt.Errorf("the answer is %s", dnsRcodeName(rcode))
	}
	if authoritative && flags&0x0400 == 0 {
		return "", errors.New("the answer is not authoritative")
	}
	records, err := dnsAnswers(reply)
	if err != nil {
		return "", err
	}
	data := []string{}
	for _, r := range records {
		if r.Type == qtype && strings.EqualFold(r.Name, name) {
			data = append(data, r.Data)
		}
	}
	if len(data) == 0 {
		return "", fmt.Errorf("no %s record in the answer", map[uint16]string{dnsTypeA: "A", dnsTypeNS: "NS", dnsTypeSOA: "SOA"}[qtype])
	}
	sort.Strings(data)
	return strings.Join(data, " "), nil
}

// soaWithoutSerial is the SOA data without its third field, the serial.
func soaWithoutSerial(soa string) string {
	f := strings.Fields(soa)
	if len(f) != 7 {
		return soa
	}
	return strings.Join(append(f[:2:2], f[3:]...), " ")
}

// dnsAnswers reads the answer section of a reply.
func dnsAnswers(reply []byte) ([]dnsRecord, error) {
	off, err := dnsSkipQuestion(reply)
	if err != nil {
		return nil, err
	}
	out := []dnsRecord{}
	for i := 0; i < int(binary.BigEndian.Uint16(reply[6:8])); i++ {
		name, next, err := dnsReadName(reply, off)
		if err != nil {
			return nil, err
		}
		if next+10 > len(reply) {
			return nil, errors.New("an answer record is cut short")
		}
		rtype, size := binary.BigEndian.Uint16(reply[next:next+2]), int(binary.BigEndian.Uint16(reply[next+8:next+10]))
		data := next + 10
		if data+size > len(reply) {
			return nil, errors.New("the data of an answer record is cut short")
		}
		r := dnsRecord{Name: name, Type: rtype}
		switch rtype {
		case dnsTypeA:
			if size == 4 {
				r.Data = net.IP(reply[data : data+4]).String()
			}
		case dnsTypeNS:
			if r.Data, _, err = dnsReadName(reply, data); err != nil {
				return nil, err
			}
		case dnsTypeSOA:
			mname, at, err := dnsReadName(reply, data)
			if err != nil {
				return nil, err
			}
			rname, at, err := dnsReadName(reply, at)
			if err != nil || at+20 > len(reply) {
				return nil, errors.New("an SOA record is cut short")
			}
			fields := []string{mname, rname}
			for k := 0; k < 5; k++ {
				fields = append(fields, strconv.FormatUint(uint64(binary.BigEndian.Uint32(reply[at+4*k:at+4*k+4])), 10))
			}
			r.Data = strings.Join(fields, " ")
		}
		out = append(out, r)
		off = data + size
	}
	return out, nil
}

func dnsSkipQuestion(reply []byte) (int, error) {
	_, next, err := dnsReadName(reply, 12)
	if err != nil {
		return 0, err
	}
	return next + 4, nil
}

// dnsReadName reads the name at off, following compression pointers, in lower
// case with a trailing dot, and the offset after it in place.
func dnsReadName(msg []byte, off int) (string, int, error) {
	labels, next := []string{}, -1
	for jumps := 0; jumps < 64; {
		if off >= len(msg) {
			return "", 0, errors.New("a name runs past the end of the reply")
		}
		size := int(msg[off])
		switch {
		case size == 0:
			if next < 0 {
				next = off + 1
			}
			return strings.ToLower(strings.Join(labels, ".")) + ".", next, nil
		case size&0xc0 == 0xc0:
			if off+1 >= len(msg) {
				return "", 0, errors.New("a compressed name is cut short")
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
	return "", 0, errors.New("a compressed name loops")
}

// solverFor returns the solver cert-manager takes for the names of fqdn: the
// one whose selector.dnsZones holds the longest zone equal to fqdn or above
// it, else the first one without a selector; and that zone ("" for the
// latter).
func solverFor(solvers []kube.Object, fqdn string) (kube.Object, string) {
	var best, plain kube.Object
	bestZone := ""
	for _, s := range solvers {
		zones, _ := s.Get("selector", "dnsZones").([]any)
		if s.Get("selector") == nil {
			if plain == nil {
				plain = s
			}
			continue
		}
		for _, z := range zones {
			zone, _ := z.(string)
			zone = strings.ToLower(strings.TrimSuffix(zone, "."))
			if (fqdn == zone || strings.HasSuffix(fqdn, "."+zone)) && len(zone) > len(bestZone) {
				best, bestZone = s, zone
			}
		}
	}
	if best != nil {
		return best, bestZone
	}
	return plain, ""
}
