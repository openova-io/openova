package notifydomain

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/powerdns"
)

// The records of the Sovereign's own mail domain (SVC-623). The mail server's
// chart declares SPF and DMARC under KeyOwn, its setup Job writes the public
// DKIM keys of the running server under KeyOwnDKIM. The addresses the
// installation sends from are the network registry's.
const (
	KeyOwn     = "records.json"
	KeyOwnDKIM = "dkim.json"
)

// ErrOwnNotOffered: the document does not hand these records to this API (an
// older chart, or a person publishes them), or it describes another domain.
var ErrOwnNotOffered = errors.New("notifydomain: the records ConfigMap does not hand the records of the own domain to this API")

// OwnZones is the DNS client of the own domain: the apex TXT set also holds
// values of others, so it is read before it is written.
type OwnZones interface {
	Zones
	TXTRecords(ctx context.Context, zone, name string) ([]powerdns.Record, error)
}

// OwnSources is what the publisher reads: the data and the version of the mail
// server's records ConfigMap (no version: there is none) and the JSON document
// of the network registry.
type OwnSources struct {
	Records  map[string]string
	Version  string
	Registry string
}

// The states of OwnStatus.
const (
	OwnPublished  = "Published"
	OwnWaiting    = "Waiting"
	OwnNotOffered = "NotOffered"
)

// OwnStatus is the outcome of one comparison, for a person and for the mail
// server's setup Job.
type OwnStatus struct {
	State  string
	Reason string
	Zone   string
	// DKIM: the zone holds every DKIM key of this version, also where State is
	// Waiting for another record. The mail server may sign with them.
	DKIM bool
	// Version is the version of the records ConfigMap this outcome belongs to.
	Version string
	// Replaced names each value someone else had published and this one took
	// the place of.
	Replaced []string
}

// OwnPublisher keeps the SPF, DKIM and DMARC records of the Sovereign's own
// mail domain equal to what its mail server declares and signs with.
type OwnPublisher struct {
	Log  *slog.Logger
	DNS  OwnZones
	Read func(ctx context.Context) (OwnSources, error)
	// Report leaves the outcome where others can read it.
	Report func(OwnStatus)
}

// Run publishes the records now and again after each signal of changed.
func (p OwnPublisher) Run(ctx context.Context, domain string, changed <-chan struct{}) {
	keep(ctx, changed, p.Log.With("domain", domain), "mail records of the own domain", func(ctx context.Context) (string, error) {
		return p.Publish(ctx, domain)
	})
}

// Publish compares the public records once with the declared ones, writes the
// sets that differ and reports the outcome. It names the zone it wrote into, or
// "" when all were right. While a DKIM key is missing it writes nothing: the
// records that are there stay. Without an address of the network registry it
// writes DKIM and DMARC and still fails, so that SPF is tried again.
func (p OwnPublisher) Publish(ctx context.Context, domain string) (string, error) {
	domain = strings.TrimSuffix(domain, ".")
	bounded, cancel := context.WithTimeout(ctx, publishTimeout)
	defer cancel()
	src, err := p.Read(bounded)
	st := OwnStatus{State: OwnPublished, Version: src.Version}
	wrote := false
	if err == nil {
		wrote, err = p.publish(bounded, src, domain, &st)
	}
	for _, r := range st.Replaced {
		p.Log.Warn("a mail record of someone else was replaced", "domain", domain, "record", r)
	}
	switch {
	case errors.Is(err, ErrOwnNotOffered):
		st.State, st.Reason = OwnNotOffered, err.Error()
	case err != nil:
		st.State, st.Reason = OwnWaiting, err.Error()
	}
	if src.Version != "" {
		p.Report(st)
	}
	if err != nil || !wrote {
		return "", err
	}
	return st.Zone, nil
}

// publish does the comparison and fills in Zone, DKIM and Replaced of st.
func (p OwnPublisher) publish(ctx context.Context, src OwnSources, domain string, st *OwnStatus) (wrote bool, err error) {
	want, missing := OwnRecords(src.Records, src.Registry, domain, time.Now())
	if len(want) == 0 {
		return false, missing
	}
	if st.Zone, err = closestZone(ctx, p.DNS, domain); err != nil {
		return false, err
	}
	stale, lost, err := p.stale(ctx, st.Zone, domain, want)
	if err == nil && len(stale) > 0 {
		if err := p.DNS.PatchRRSets(ctx, st.Zone, stale); err != nil {
			return false, err
		}
		wrote, st.Replaced = true, lost
		if stale, _, err = p.stale(ctx, st.Zone, domain, want); err == nil && len(stale) > 0 {
			err = fmt.Errorf("the name server does not give %s back as written", stale[0].Name)
		}
	}
	st.DKIM = err == nil
	return wrote, errors.Join(err, missing)
}

// stale gives the sets of want that the zone does not hold, and the values that
// writing them removes. At the domain itself a value of another kind stays: only
// one of the same version tag (v=spf1) is replaced. The names of DKIM and DMARC
// hold our value alone, because a receiver ignores a name that holds two. A name
// to delete is stale while it holds anything.
func (p OwnPublisher) stale(ctx context.Context, zone, domain string, want []powerdns.RRSet) (out []powerdns.RRSet, lost []string, err error) {
	for _, w := range want {
		name := strings.TrimSuffix(w.Name, ".")
		have, err := p.DNS.TXTRecords(ctx, zone, name)
		if err != nil {
			return nil, nil, err
		}
		if w.ChangeType == "DELETE" {
			if len(have) > 0 {
				out = append(out, w)
			}
			continue
		}
		value := unquote(w.Records[0].Content)
		merged, right := w.Records, 0
		for _, r := range have {
			switch v := unquote(r.Content); {
			case name == domain && versionTag(v) != versionTag(value):
				merged = append(merged, r)
			case v == value && !r.Disabled:
				right++
			default:
				right = -len(have) // a stale value: write the set
				if v != value {
					lost = append(lost, name+": "+v)
				}
			}
		}
		if right != 1 {
			w.Records = merged
			out = append(out, w)
		}
	}
	return out, lost, nil
}

func versionTag(v string) string {
	tag, _, _ := strings.Cut(strings.TrimSpace(v), ";")
	tag, _, _ = strings.Cut(tag, " ")
	return strings.ToLower(tag)
}

// unquote joins the character-strings of a TXT value in zone-file form.
func unquote(content string) string {
	return strings.Trim(strings.ReplaceAll(content, `" "`, ""), `"`)
}

type ownDoc struct {
	Publish       bool   `json:"publish"`
	SovereignFQDN string `json:"sovereignFQDN"`
	SPF           struct {
		Value string `json:"value"`
	} `json:"spf"`
	DMARC struct {
		Value string `json:"value"`
	} `json:"dmarc"`
}

// OwnRecords gives the DMARC, DKIM and SPF sets of domain. Where only the address
// for SPF is missing it gives the others together with the error. While the key
// changes, the document names the old and the new selectors: all are published,
// and an old one is deleted when its time of retirement has come.
func OwnRecords(data map[string]string, registry, domain string, now time.Time) ([]powerdns.RRSet, error) {
	if strings.TrimSpace(data[KeyOwn]) == "" {
		return nil, ErrOwnNotOffered
	}
	var d ownDoc
	if err := json.Unmarshal([]byte(data[KeyOwn]), &d); err != nil {
		return nil, fmt.Errorf("notifydomain: %s: %w", KeyOwn, err)
	}
	if !d.Publish || d.SovereignFQDN != domain {
		return nil, ErrOwnNotOffered
	}
	if !hostName.MatchString(domain) {
		return nil, fmt.Errorf("notifydomain: domain %q is no domain name", domain)
	}
	if !txtValue.MatchString(d.DMARC.Value) || !strings.HasPrefix(d.DMARC.Value, "v=DMARC1; p=") {
		return nil, fmt.Errorf("notifydomain: %s: dmarc is not a v=DMARC1 record", KeyOwn)
	}
	sets := []powerdns.RRSet{set("_dmarc."+domain, "TXT", quote(d.DMARC.Value))}
	if strings.TrimSpace(data[KeyOwnDKIM]) == "" {
		return nil, ErrNotReady
	}
	var k dkimDoc
	if err := json.Unmarshal([]byte(data[KeyOwnDKIM]), &k); err != nil {
		return nil, fmt.Errorf("notifydomain: %s: %w", KeyOwnDKIM, err)
	}
	if k.Domain != domain {
		return nil, ErrNotReady
	}
	seen := map[string]bool{}
	var rsa, ed25519 bool
	for _, r := range k.Records {
		if seen[r.Selector] {
			return nil, fmt.Errorf("notifydomain: %s: selector %q stands there twice", KeyOwnDKIM, r.Selector)
		}
		seen[r.Selector] = true
		if !hostName.MatchString(r.Selector+".x") || !dkimValue.MatchString(r.Value) {
			return nil, fmt.Errorf("notifydomain: %s: selector %q holds no DKIM key record", KeyOwnDKIM, r.Selector)
		}
		s := set(r.Selector+"._domainkey."+domain, "TXT", quote(r.Value))
		if r.Retire != 0 && r.Retire <= now.Unix() {
			s.ChangeType, s.Records = "DELETE", nil
		}
		sets = append(sets, s)
		rsa = rsa || r.Retire == 0 && strings.Contains(r.Value, " k=rsa;")
		ed25519 = ed25519 || r.Retire == 0 && strings.Contains(r.Value, " k=ed25519;")
	}
	// The server signs with an RSA and an Ed25519 key, each under its own name.
	if !rsa || !ed25519 {
		return nil, ErrNotReady
	}
	spf, err := ownSPF(d.SPF.Value, registry)
	if err != nil {
		return sets, err
	}
	return append(sets, set(domain, "TXT", quote(spf))), nil
}

// ownSPF gives the SPF value of the document. Where the chart names no address
// it leaves a text in angle brackets, and the egress addresses of every region
// in the network registry take its place, as far as they are routed on the
// internet: a receiver never sees any other address as the sender of a mail.
func ownSPF(value, registry string) (string, error) {
	if !txtValue.MatchString(value) || !strings.HasPrefix(value, "v=spf1 ") {
		return "", fmt.Errorf("notifydomain: %s: spf is not a v=spf1 record", KeyOwn)
	}
	if !strings.Contains(value, "<") {
		return value, nil
	}
	var reg struct {
		Regions []struct {
			EgressAddresses []string `json:"egressAddresses"`
		} `json:"regions"`
	}
	if err := json.Unmarshal([]byte(registry), &reg); err != nil {
		return "", fmt.Errorf("notifydomain: network registry: %w", err)
	}
	var from, unseen []string
	for _, r := range reg.Regions {
		for _, a := range r.EgressAddresses {
			addr, err := netip.ParseAddr(strings.TrimSpace(a))
			if err != nil || addr.Zone() != "" {
				return "", fmt.Errorf("notifydomain: network registry: egress address %q is no IP address", a)
			}
			addr = addr.Unmap()
			switch {
			case !routed(addr):
				unseen = append(unseen, addr.String())
			case addr.Is4():
				from = append(from, "ip4:"+addr.String())
			default:
				from = append(from, "ip6:"+addr.String())
			}
		}
	}
	if len(from) == 0 && len(unseen) > 0 {
		return "", fmt.Errorf("notifydomain: no egress address in the network registry is routed on the internet: %s", strings.Join(unseen, ", "))
	}
	if len(from) == 0 {
		return "", errors.New("notifydomain: the network registry names no egress address")
	}
	slices.Sort(from)
	policy := value[strings.LastIndex(value, " ")+1:]
	return "v=spf1 " + strings.Join(slices.Compact(from), " ") + " " + policy, nil
}

// ipv6Global is the only part of IPv6 that is given out for the internet.
var ipv6Global = netip.MustParsePrefix("2000::/3")

// ipv4Unrouted lists the IPv4 ranges that no network on the internet routes and
// that netip has no question for (RFC 6890).
var ipv4Unrouted = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"), // shared by the customers of a provider
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("240.0.0.0/4"),
}

// routed says whether addr can be the source of a connection on the internet.
// The documentation ranges count as routed: no machine has such an address, and
// the examples and tests use them in the place of a public one.
func routed(addr netip.Addr) bool {
	if addr.Is6() {
		return ipv6Global.Contains(addr)
	}
	return addr.IsGlobalUnicast() && !addr.IsPrivate() &&
		!slices.ContainsFunc(ipv4Unrouted, func(p netip.Prefix) bool { return p.Contains(addr) })
}
