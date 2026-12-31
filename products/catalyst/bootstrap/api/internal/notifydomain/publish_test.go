package notifydomain

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/notifycallers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/powerdns"
)

type zoneStub struct {
	zones   []string
	zone    string
	records []powerdns.RRSet
}

func (z *zoneStub) ZoneExists(_ context.Context, name string) (bool, error) {
	return slices.Contains(z.zones, name), nil
}

func (z *zoneStub) PatchRRSets(_ context.Context, zone string, records []powerdns.RRSet) error {
	z.zone, z.records = zone, records
	return nil
}

func publisher(dns *zoneStub, read func() (map[string]string, error)) Publisher {
	return Publisher{Log: slog.New(slog.NewTextHandler(io.Discard, nil)), DNS: dns,
		Read: func(context.Context) (map[string]string, error) { return read() }}
}

// TestPublish: the records of the offered sender domain go into the closest
// zone that holds the name; nothing is written for another domain.
func TestPublish(t *testing.T) {
	data := map[string]string{KeyDomain: domainJSON, KeyDKIM: dkimJSON()}
	want, err := Records(data)
	if err != nil {
		t.Fatal(err)
	}
	read := func() (map[string]string, error) { return data, nil }

	dns := &zoneStub{zones: []string{"org", "example.org"}}
	zone, err := publisher(dns, read).Publish(context.Background(), "notify.example.org.")
	if err != nil || zone != "example.org" || dns.zone != "example.org" || !reflect.DeepEqual(dns.records, want) {
		t.Fatalf("zone %q, %v; wrote %d records into %q", zone, err, len(dns.records), dns.zone)
	}

	for name, c := range map[string]struct {
		domain string
		zones  []string
		data   map[string]string
		say    string
	}{
		"another domain is offered": {"other.example.org", []string{"example.org"}, data, "sends from"},
		"no zone holds it":          {"notify.example.org", []string{"example.net"}, data, "no DNS zone"},
		"no key yet":                {"notify.example.org", []string{"example.org"}, map[string]string{KeyDomain: domainJSON}, ErrNotReady.Error()},
	} {
		dns := &zoneStub{zones: c.zones}
		_, err := publisher(dns, func() (map[string]string, error) { return c.data, nil }).Publish(context.Background(), c.domain)
		if err == nil || !strings.Contains(err.Error(), c.say) || dns.zone != "" {
			t.Errorf("%s: err %v, wrote into %q", name, err, dns.zone)
		}
	}
}

// TestRunRepeats: the document comes later than this API, and a run without it
// ends with its context.
func TestRunRepeats(t *testing.T) {
	prev := notifycallers.RetryDelay
	notifycallers.RetryDelay = func(int) time.Duration { return time.Millisecond }
	t.Cleanup(func() { notifycallers.RetryDelay = prev })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	changed := make(chan struct{}, 1)
	tries := 0
	dns := &zoneStub{zones: []string{"example.org"}}
	publisher(dns, func() (map[string]string, error) {
		// Two failures, a success; the change after it is published too.
		switch tries++; tries {
		case 1, 2:
			return nil, errors.New("not found")
		case 3, 4:
			changed <- struct{}{}
		default:
			cancel()
		}
		return map[string]string{KeyDomain: domainJSON, KeyDKIM: dkimJSON()}, nil
	}).Run(ctx, "notify.example.org", changed)
	if tries != 5 || dns.zone != "example.org" {
		t.Errorf("%d tries, wrote into %q", tries, dns.zone)
	}

	ctx, cancel = context.WithCancel(context.Background())
	publisher(&zoneStub{}, func() (map[string]string, error) {
		cancel()
		return nil, errors.New("not found")
	}).Run(ctx, "notify.example.org", nil)
}
