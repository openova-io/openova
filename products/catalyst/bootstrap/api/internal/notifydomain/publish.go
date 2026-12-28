package notifydomain

import (
	"context"
	"encoding/json"
	"errors"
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

// Run publishes the records of domain now and again after each signal of
// changed: a lost mail volume gives the domain new DKIM keys. The mail server
// installs after this API, so the document may not be there at first.
func (p Publisher) Run(ctx context.Context, domain string, changed <-chan struct{}) {
	keep(ctx, changed, p.Log.With("domain", domain), "notification domain", func(ctx context.Context) (string, error) {
		return p.Publish(ctx, domain)
	})
}

// keep calls publish, repeats a failure until it succeeds, and calls it again
// after each signal, until ctx ends. publish names the zone it wrote into, or
// "" when there was nothing to write.
func keep(ctx context.Context, changed <-chan struct{}, log *slog.Logger, what string, publish func(context.Context) (string, error)) {
	for try := 0; ; try++ {
		zone, err := publish(ctx)
		if err != nil && !errors.Is(err, ErrOwnNotOffered) {
			log.Warn(what+" not published yet", "try", try+1, "err", err)
			if !notifycallers.Pause(ctx, try) {
				return
			}
			continue
		}
		switch {
		case err != nil:
			log.Info(what+" not published by this API", "reason", err)
		case zone != "":
			log.Info(what+" published", "zone", zone)
		}
		try = -1
		select {
		case <-ctx.Done():
			return
		case <-changed:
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
	zone, err := closestZone(ctx, p.DNS, domain)
	if err != nil {
		return "", err
	}
	return zone, p.DNS.PatchRRSets(ctx, zone, records)
}

// closestZone names the zone of this name server that holds domain.
func closestZone(ctx context.Context, dns Zones, domain string) (string, error) {
	for zone := domain; strings.Contains(zone, "."); _, zone, _ = strings.Cut(zone, ".") {
		found, err := dns.ZoneExists(ctx, zone)
		if err != nil {
			return "", err
		}
		if found {
			return zone, nil
		}
	}
	return "", fmt.Errorf("no DNS zone here holds %s", domain)
}
