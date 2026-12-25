package notifydomain

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/notifycallers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/powerdns"
)

const publishTimeout = time.Minute

// Zones is the part of the DNS client the publisher uses.
type Zones interface {
	ZoneExists(ctx context.Context, name string) (bool, error)
	PatchRRSets(ctx context.Context, zone string, rrsets []powerdns.RRSet) error
}

// Publisher writes the records of the sender domain this Sovereign offers to
// its children into the zone that holds the domain.
type Publisher struct {
	Log *slog.Logger
	DNS Zones
	// Read gives the data of the mail server's records ConfigMap.
	Read func(ctx context.Context) (map[string]string, error)
}

// Run publishes the records of domain and repeats a failure until it succeeds
// or ctx ends. The mail server installs after this API, so the document may not
// be there at first.
func (p Publisher) Run(ctx context.Context, domain string) {
	for try := 0; ; try++ {
		zone, err := p.Publish(ctx, domain)
		if err == nil {
			p.Log.Info("notification domain published", "domain", domain, "zone", zone)
			return
		}
		p.Log.Warn("notification domain not published yet", "domain", domain, "try", try+1, "err", err)
		if !notifycallers.Pause(ctx, try) {
			return
		}
	}
}

// Publish writes the records once, into the closest zone that holds domain, and
// names that zone.
func (p Publisher) Publish(ctx context.Context, domain string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, publishTimeout)
	defer cancel()
	domain = strings.TrimSuffix(domain, ".")
	data, err := p.Read(ctx)
	if err != nil {
		return "", err
	}
	records, err := Records(data)
	if err != nil {
		return "", err
	}
	// Records has read the document, so it is JSON here.
	var d domainDoc
	if err := json.Unmarshal([]byte(data[KeyDomain]), &d); err != nil {
		return "", err
	}
	if d.Domain != domain {
		return "", fmt.Errorf("the mail server sends from %s, this Sovereign offers %s", d.Domain, domain)
	}
	for zone := domain; strings.Contains(zone, "."); _, zone, _ = strings.Cut(zone, ".") {
		found, err := p.DNS.ZoneExists(ctx, zone)
		if err != nil {
			return "", err
		}
		if found {
			return zone, p.DNS.PatchRRSets(ctx, zone, records)
		}
	}
	return "", fmt.Errorf("no DNS zone here holds %s", domain)
}
