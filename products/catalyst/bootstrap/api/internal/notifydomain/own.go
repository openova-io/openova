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

// OwnPublisher keeps the SPF, DKIM and DMARC records of the Sovereign's own
// mail domain equal to what its mail server declares and signs with.
type OwnPublisher struct {
	Log *slog.Logger
	DNS OwnZones
	// Read gives the data of the mail server's records ConfigMap and the JSON
	// document of the network registry.
	Read func(ctx context.Context) (records map[string]string, registry string, err error)
}

// Run publishes the records now and again after each signal of changed.
func (p OwnPublisher) Run(ctx context.Context, domain string, changed <-chan struct{}) {
	keep(ctx, changed, p.Log.With("domain", domain), "mail records of the own domain", func(ctx context.Context) (string, error) {
		return p.Publish(ctx, domain)
	})
}

// Publish compares the public records once with the declared ones and writes the
// sets that differ. It names the zone it wrote into, or "" when all were right.
// While a key or an address is missing it writes nothing: the records that are
// there stay.
func (p OwnPublisher) Publish(ctx context.Context, domain string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, publishTimeout)
	defer cancel()
	domain = strings.TrimSuffix(domain, ".")
	data, registry, err := p.Read(ctx)
	if err != nil {
		return "", err
	}
	want, err := OwnRecords(data, registry, domain)
	if err != nil {
		return "", err
	}
	zone, err := closestZone(ctx, p.DNS, domain)
	if err != nil {
		return "", err
	}
	stale, err := p.stale(ctx, zone, want)
	if err != nil || len(stale) == 0 {
		return "", err
	}
	if err := p.DNS.PatchRRSets(ctx, zone, stale); err != nil {
		return "", err
	}
	if stale, err = p.stale(ctx, zone, want); err != nil {
		return "", err
	}
	if len(stale) > 0 {
		return "", fmt.Errorf("the name server does not give %s back as written", stale[0].Name)
	}
	return zone, nil
}

// stale gives the sets of want that the zone does not hold. A value of another
// kind under the same name stays: only a value of the same version tag (v=spf1,
// v=DKIM1, v=DMARC1) is replaced.
func (p OwnPublisher) stale(ctx context.Context, zone string, want []powerdns.RRSet) ([]powerdns.RRSet, error) {
	var out []powerdns.RRSet
	for _, w := range want {
		have, err := p.DNS.TXTRecords(ctx, zone, strings.TrimSuffix(w.Name, "."))
		if err != nil {
			return nil, err
		}
		value := unquote(w.Records[0].Content)
		merged, right := w.Records, 0
		for _, r := range have {
			switch v := unquote(r.Content); {
			case versionTag(v) != versionTag(value):
				merged = append(merged, r)
			case v == value && !r.Disabled:
				right++
			default:
				right = -len(have) // a stale value of ours: write the set
			}
		}
		if right != 1 {
			w.Records = merged
			out = append(out, w)
		}
	}
	return out, nil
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

// OwnRecords gives the SPF, DMARC and DKIM sets of domain.
func OwnRecords(data map[string]string, registry, domain string) ([]powerdns.RRSet, error) {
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
	spf, err := ownSPF(d.SPF.Value, registry)
	if err != nil {
		return nil, err
	}
	sets := []powerdns.RRSet{
		set(domain, "TXT", quote(spf)),
		set("_dmarc."+domain, "TXT", quote(d.DMARC.Value)),
	}
	if strings.TrimSpace(data[KeyOwnDKIM]) == "" {
		return nil, ErrNotReady
	}
	var k dkimDoc
	if err := json.Unmarshal([]byte(data[KeyOwnDKIM]), &k); err != nil {
		return nil, fmt.Errorf("notifydomain: %s: %w", KeyOwnDKIM, err)
	}
	// The server signs with an RSA and an Ed25519 key, each under its own name.
	if k.Domain != domain || len(k.Records) != 2 || k.Records[0].Selector == k.Records[1].Selector {
		return nil, ErrNotReady
	}
	for _, r := range k.Records {
		if !hostName.MatchString(r.Selector+".x") || !dkimValue.MatchString(r.Value) {
			return nil, fmt.Errorf("notifydomain: %s: selector %q holds no DKIM key record", KeyOwnDKIM, r.Selector)
		}
		sets = append(sets, set(r.Selector+"._domainkey."+domain, "TXT", quote(r.Value)))
	}
	return sets, nil
}

// ownSPF gives the SPF value of the document. Where the chart names no address
// it leaves a text in angle brackets, and the egress addresses of every region
// in the network registry take its place.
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
	var from []string
	for _, r := range reg.Regions {
		for _, a := range r.EgressAddresses {
			addr, err := netip.ParseAddr(strings.TrimSpace(a))
			if err != nil || addr.Zone() != "" {
				return "", fmt.Errorf("notifydomain: network registry: egress address %q is no IP address", a)
			}
			addr = addr.Unmap()
			if addr.Is4() {
				from = append(from, "ip4:"+addr.String())
			} else {
				from = append(from, "ip6:"+addr.String())
			}
		}
	}
	if len(from) == 0 {
		return "", errors.New("notifydomain: the network registry names no egress address")
	}
	slices.Sort(from)
	policy := value[strings.LastIndex(value, " ")+1:]
	return "v=spf1 " + strings.Join(slices.Compact(from), " ") + " " + policy, nil
}
