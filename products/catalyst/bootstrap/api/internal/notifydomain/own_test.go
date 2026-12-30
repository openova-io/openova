package notifydomain

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/powerdns"
)

const (
	ownDomain = "cloud.example.org"
	ownJSON   = `{"publish":true,"sovereignFQDN":"cloud.example.org",` +
		`"spf":{"value":"v=spf1 <the egress addresses of the network registry> -all"},` +
		`"dmarc":{"value":"v=DMARC1; p=quarantine"}}`
	ownRegistry = `{"regions":[{"code":"a","egressAddresses":["198.51.100.70","2001:db8::7"]},{"code":"b","egressAddresses":["198.51.100.70","198.51.100.71"]}]}`
	ownSPFValue = "v=spf1 ip4:198.51.100.70 ip4:198.51.100.71 ip6:2001:db8::7 -all"
)

func ownDKIM(ed string) string {
	return `{"domain":"cloud.example.org","records":[` +
		`{"selector":"a","value":"v=DKIM1; k=rsa; h=sha256; p=` + rsaKey + `"},` +
		`{"selector":"b","value":"v=DKIM1; k=ed25519; h=sha256; p=` + ed + `"}]}`
}

// nameServer holds TXT sets by name, as the zone would.
type nameServer struct {
	sets   map[string][]powerdns.Record
	writes int
	deaf   bool // accepts a write and does not keep it

	status OwnStatus // the last one reported
}

func (n *nameServer) ZoneExists(_ context.Context, name string) (bool, error) {
	return name == "example.org", nil
}

func (n *nameServer) TXTRecords(_ context.Context, _, name string) ([]powerdns.Record, error) {
	return n.sets[strings.TrimSuffix(name, ".")], nil
}

func (n *nameServer) PatchRRSets(_ context.Context, _ string, sets []powerdns.RRSet) error {
	n.writes++
	for _, s := range sets {
		name := strings.TrimSuffix(s.Name, ".")
		switch {
		case s.ChangeType == "DELETE" && len(s.Records) == 0:
			delete(n.sets, name)
		case s.ChangeType != "REPLACE" || len(s.Records) == 0:
			return errors.New("neither a REPLACE nor a DELETE")
		case !n.deaf:
			n.sets[name] = s.Records
		}
	}
	return nil
}

func (n *nameServer) values(name string) []string {
	var out []string
	for _, r := range n.sets[name] {
		out = append(out, unquote(r.Content))
	}
	slices.Sort(out)
	return out
}

func ownPublisher(n *nameServer, data map[string]string, registry *string) OwnPublisher {
	return OwnPublisher{Log: slog.New(slog.NewTextHandler(io.Discard, nil)), DNS: n,
		Read: func(context.Context) (OwnSources, error) {
			return OwnSources{Records: data, Version: "7", Registry: *registry}, nil
		},
		Report: func(s OwnStatus) { n.status = s }}
}

// TestOwnPublishFollowsItsSources: the records are written once, left alone
// while they are right, and written again after a new egress address, another key
// value and a record somebody removed.
func TestOwnPublishFollowsItsSources(t *testing.T) {
	n := &nameServer{sets: map[string][]powerdns.Record{ownDomain: {
		{Content: `"site-verification=1"`}, {Content: `"v=spf1 ip4:192.0.2.1 -all"`},
	}}}
	data := map[string]string{KeyOwn: ownJSON, KeyOwnDKIM: ownDKIM("b25l")}
	registry := ownRegistry
	p := ownPublisher(n, data, &registry)
	step := func(name string, wantWrites int) {
		t.Helper()
		if _, err := p.Publish(context.Background(), ownDomain); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if n.writes != wantWrites {
			t.Fatalf("%s: %d writes, want %d", name, n.writes, wantWrites)
		}
	}
	step("first", 1)
	if s := n.status; s.State != OwnPublished || s.Version != "7" || s.Zone != "example.org" ||
		!slices.Equal(s.Replaced, []string{ownDomain + ": v=spf1 ip4:192.0.2.1 -all"}) {
		t.Errorf("status after the first write %+v", s)
	}
	if got := n.values(ownDomain); !slices.Equal(got, []string{"site-verification=1", ownSPFValue}) {
		t.Errorf("apex TXT %q", got)
	}
	if got := n.values("_dmarc." + ownDomain); !slices.Equal(got, []string{"v=DMARC1; p=quarantine"}) {
		t.Errorf("DMARC %q", got)
	}
	if got := n.values("a._domainkey." + ownDomain); !slices.Equal(got, []string{"v=DKIM1; k=rsa; h=sha256; p=" + rsaKey}) {
		t.Errorf("RSA key %q", got)
	}
	step("nothing changed", 1)

	registry = `{"regions":[{"egressAddresses":["203.0.113.9"]}]}`
	step("new egress address", 2)
	if got := n.values(ownDomain); !slices.Equal(got, []string{"site-verification=1", "v=spf1 ip4:203.0.113.9 -all"}) {
		t.Errorf("apex TXT after a new address %q", got)
	}

	data[KeyOwnDKIM] = ownDKIM("dHdv")
	step("another value under a selector", 3)
	if got := n.values("b._domainkey." + ownDomain); !slices.Equal(got, []string{"v=DKIM1; k=ed25519; h=sha256; p=dHdv"}) {
		t.Errorf("key after another value %q", got)
	}

	delete(n.sets, "_dmarc."+ownDomain)
	step("removed record", 4)
}

// TestOwnPublishKeyChange (SVC-661): while the key changes, the old and the new
// selectors are both published. An old one goes when its time has come, not
// before, and stays away.
func TestOwnPublishKeyChange(t *testing.T) {
	rsa, ed := "v=DKIM1; k=rsa; h=sha256; p=" + rsaKey, "v=DKIM1; k=ed25519; h=sha256; p="
	record := func(selector, value string, retire int64) string {
		r, err := json.Marshal(map[string]any{"selector": selector, "value": value, "retire": retire})
		if err != nil {
			t.Fatal(err)
		}
		return string(r)
	}
	n := &nameServer{sets: map[string][]powerdns.Record{}}
	registry := ownRegistry
	data := map[string]string{KeyOwn: ownJSON}
	p := ownPublisher(n, data, &registry)
	now := time.Now().Unix()
	for _, step := range []struct {
		name    string
		records []string
		writes  int
		want    string // the selectors the zone holds
	}{
		{"two keys", []string{record("a", rsa, 0), record("b", ed+"b25l", 0)}, 1, "a b"},
		{"the new keys beside them", []string{record("a2", rsa, 0), record("b2", ed+"dHdv", 0), record("a", rsa, 0), record("b", ed+"b25l", 0)}, 2, "a a2 b b2"},
		{"the old ones have a last day", []string{record("a2", rsa, 0), record("b2", ed+"dHdv", 0), record("a", rsa, now+3600), record("b", ed+"b25l", now+3600)}, 2, "a a2 b b2"},
		{"it has passed for one", []string{record("a2", rsa, 0), record("b2", ed+"dHdv", 0), record("a", rsa, now-1), record("b", ed+"b25l", now+3600)}, 3, "a2 b b2"},
		{"nothing changed", []string{record("a2", rsa, 0), record("b2", ed+"dHdv", 0), record("a", rsa, now-1), record("b", ed+"b25l", now+3600)}, 3, "a2 b b2"},
	} {
		data[KeyOwnDKIM] = `{"domain":"` + ownDomain + `","records":[` + strings.Join(step.records, ",") + `]}`
		if _, err := p.Publish(context.Background(), ownDomain); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		var got []string
		for name := range n.sets {
			if selector, ok := strings.CutSuffix(name, "._domainkey."+ownDomain); ok {
				got = append(got, selector)
			}
		}
		slices.Sort(got)
		if strings.Join(got, " ") != step.want || n.writes != step.writes || !n.status.DKIM {
			t.Errorf("%s: selectors %q after %d writes, want %q after %d; status %+v", step.name, got, n.writes, step.want, step.writes, n.status)
		}
	}

	// Two keys that retire are no pair to sign with, and a selector has one value.
	for name, records := range map[string][]string{
		"only retiring keys": {record("a", rsa, now+3600), record("b", ed+"b25l", now+3600)},
		"one selector twice": {record("a", rsa, 0), record("b", ed+"b25l", 0), record("b", ed+"dHdv", 0)},
	} {
		data[KeyOwnDKIM] = `{"domain":"` + ownDomain + `","records":[` + strings.Join(records, ",") + `]}`
		if _, err := p.Publish(context.Background(), ownDomain); err == nil || n.writes != 3 || n.status.DKIM {
			t.Errorf("%s: error %v, %d writes, status %+v", name, err, n.writes, n.status)
		}
	}
}

// TestOwnPublishWritesNothing: records that are there stay while the document
// is an older chart's, another domain's, a person's, or not complete.
func TestOwnPublishWritesNothing(t *testing.T) {
	for name, c := range map[string]struct {
		own, dkim, registry string
		want                error
	}{
		"no document":         {want: ErrOwnNotOffered},
		"older chart":         {own: strings.Replace(ownJSON, `"publish":true,`, "", 1), dkim: ownDKIM("b25l"), registry: ownRegistry, want: ErrOwnNotOffered},
		"a person publishes":  {own: strings.Replace(ownJSON, "true", "false", 1), dkim: ownDKIM("b25l"), registry: ownRegistry, want: ErrOwnNotOffered},
		"another domain":      {own: strings.Replace(ownJSON, ownDomain, "x.example.org", 1), dkim: ownDKIM("b25l"), registry: ownRegistry, want: ErrOwnNotOffered},
		"no keys yet":         {own: ownJSON, registry: ownRegistry, want: ErrNotReady},
		"one key only":        {own: ownJSON, dkim: `{"domain":"cloud.example.org","records":[{"selector":"a","value":"v=DKIM1; k=rsa; h=sha256; p=eA=="}]}`, registry: ownRegistry, want: ErrNotReady},
		"DMARC is not DMARC1": {own: strings.Replace(ownJSON, "v=DMARC1; p=", "p=", 1), dkim: ownDKIM("b25l"), registry: ownRegistry},
	} {
		t.Run(name, func(t *testing.T) {
			n := &nameServer{sets: map[string][]powerdns.Record{}}
			registry := c.registry
			_, err := ownPublisher(n, map[string]string{KeyOwn: c.own, KeyOwnDKIM: c.dkim}, &registry).Publish(context.Background(), ownDomain)
			if err == nil || (c.want != nil && !errors.Is(err, c.want)) {
				t.Errorf("error %v, want %v", err, c.want)
			}
			if n.writes != 0 {
				t.Errorf("%d writes", n.writes)
			}
			if s := n.status; s.State == OwnPublished || s.State == "" || s.Reason == "" || s.DKIM {
				t.Errorf("status %+v", s)
			}
		})
	}
}

// TestOwnPublishWithoutAnAddress: DKIM and DMARC need no network registry and
// are written without it; SPF stays as it is, and the outcome is a failure.
func TestOwnPublishWithoutAnAddress(t *testing.T) {
	for name, registry := range map[string]string{
		"no registry":       "",
		"registry is empty": `{"regions":[]}`,
		"address is no IP":  `{"regions":[{"egressAddresses":["a +all"]}]}`,
		"none is routed":    `{"regions":[{"egressAddresses":["10.0.0.7","fd00::7"]},{"egressAddresses":["100.64.0.7"]}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			const old = "v=spf1 ip4:192.0.2.1 -all"
			n := &nameServer{sets: map[string][]powerdns.Record{ownDomain: {{Content: `"` + old + `"`}}}}
			p := ownPublisher(n, map[string]string{KeyOwn: ownJSON, KeyOwnDKIM: ownDKIM("b25l")}, &registry)
			for range 2 {
				if _, err := p.Publish(context.Background(), ownDomain); err == nil {
					t.Error("no error without an address")
				}
			}
			if n.status.State != OwnWaiting || !n.status.DKIM || !strings.Contains(n.status.Reason, "registry") {
				t.Errorf("status %+v", n.status)
			}
			if name == "none is routed" && !strings.Contains(n.status.Reason, "is routed on the internet: 10.0.0.7, fd00::7, 100.64.0.7") {
				t.Errorf("the reason names no address: %q", n.status.Reason)
			}
			if n.writes != 1 || len(n.values("_dmarc."+ownDomain)) != 1 || len(n.values("b._domainkey."+ownDomain)) != 1 {
				t.Errorf("%d writes, zone %v", n.writes, n.sets)
			}
			if got := n.values(ownDomain); !slices.Equal(got, []string{old}) {
				t.Errorf("apex TXT %q", got)
			}
		})
	}
}

// TestOwnPublishNamesOnlyRoutedAddresses: an address that no receiver can see as
// the sender does not go into the SPF record. The documentation ranges stand for
// the public addresses.
func TestOwnPublishNamesOnlyRoutedAddresses(t *testing.T) {
	for name, tc := range map[string]struct {
		unseen []string
		public string
		want   string
	}{
		"IPv4": {
			unseen: []string{
				"10.0.0.7", "172.16.0.7", "172.31.255.7", "192.168.0.7", // private
				"100.64.0.7", "100.127.255.7", // shared
				"169.254.0.7", // link-local
				"127.0.0.1", "0.0.0.0", "0.0.0.7", "192.0.0.7", "198.18.0.7", "224.0.0.7", "240.0.0.7", "255.255.255.255",
			},
			public: "198.51.100.70",
			want:   "ip4:198.51.100.70",
		},
		"IPv6": {
			unseen: []string{
				"fc00::7", "fd00::7", // private
				"fe80::7", // link-local
				"::1", "::", "ff02::7", "64:ff9b::a00:7",
				"::ffff:10.0.0.7", "::ffff:100.64.0.7", // IPv4 written as IPv6
			},
			public: "2001:db8::7",
			want:   "ip6:2001:db8::7",
		},
		"IPv4 written as IPv6": {public: "::ffff:198.51.100.70", want: "ip4:198.51.100.70"},
	} {
		t.Run(name, func(t *testing.T) {
			registry := `{"regions":[{"egressAddresses":["` + strings.Join(append(tc.unseen, tc.public), `","`) + `"]}]}`
			n := &nameServer{sets: map[string][]powerdns.Record{}}
			if _, err := ownPublisher(n, map[string]string{KeyOwn: ownJSON, KeyOwnDKIM: ownDKIM("b25l")}, &registry).Publish(context.Background(), ownDomain); err != nil {
				t.Fatal(err)
			}
			if got, want := n.values(ownDomain), []string{"v=spf1 " + tc.want + " -all"}; !slices.Equal(got, want) {
				t.Errorf("SPF %q, want %q", got, want)
			}
			if n.status.State != OwnPublished {
				t.Errorf("status %+v", n.status)
			}
		})
	}
}

// TestOwnPublishAloneAtItsNames: beside our DKIM or DMARC value no other one
// stays, and each value that goes is named.
func TestOwnPublishAloneAtItsNames(t *testing.T) {
	n, registry := &nameServer{sets: map[string][]powerdns.Record{
		"_dmarc." + ownDomain:       {{Content: `"v=DMARC1; p=reject"`}, {Content: `"odd"`}},
		"a._domainkey." + ownDomain: {{Content: `"k=rsa; p=b2xk"`}},
	}}, ownRegistry
	if _, err := ownPublisher(n, map[string]string{KeyOwn: ownJSON, KeyOwnDKIM: ownDKIM("b25l")}, &registry).Publish(context.Background(), ownDomain); err != nil {
		t.Fatal(err)
	}
	if got := n.values("_dmarc." + ownDomain); !slices.Equal(got, []string{"v=DMARC1; p=quarantine"}) {
		t.Errorf("DMARC %q", got)
	}
	if got := n.values("a._domainkey." + ownDomain); len(got) != 1 || !strings.Contains(got[0], rsaKey) {
		t.Errorf("DKIM %q", got)
	}
	want := []string{"_dmarc." + ownDomain + ": v=DMARC1; p=reject", "_dmarc." + ownDomain + ": odd", "a._domainkey." + ownDomain + ": k=rsa; p=b2xk"}
	if !slices.Equal(n.status.Replaced, want) {
		t.Errorf("replaced %q", n.status.Replaced)
	}
}

// TestOwnPublishExplicitAddresses: a chart that names its addresses needs no
// network registry.
func TestOwnPublishExplicitAddresses(t *testing.T) {
	const spf = "v=spf1 ip4:192.0.2.25 ip6:2001:db8::25 ~all"
	own := strings.Replace(ownJSON, "v=spf1 <the egress addresses of the network registry> -all", spf, 1)
	n, registry := &nameServer{sets: map[string][]powerdns.Record{}}, ""
	if _, err := ownPublisher(n, map[string]string{KeyOwn: own, KeyOwnDKIM: ownDKIM("b25l")}, &registry).Publish(context.Background(), ownDomain); err != nil {
		t.Fatal(err)
	}
	if got := n.values(ownDomain); !slices.Equal(got, []string{spf}) {
		t.Errorf("SPF %q", got)
	}
}

// TestOwnPublishReadsBack: a write the name server does not keep is an error.
func TestOwnPublishReadsBack(t *testing.T) {
	n, registry := &nameServer{sets: map[string][]powerdns.Record{}, deaf: true}, ownRegistry
	if _, err := ownPublisher(n, map[string]string{KeyOwn: ownJSON, KeyOwnDKIM: ownDKIM("b25l")}, &registry).Publish(context.Background(), ownDomain); err == nil {
		t.Error("a write that was lost passed")
	}
}
