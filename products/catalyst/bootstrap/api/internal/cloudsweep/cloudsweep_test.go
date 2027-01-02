package cloudsweep

import (
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

const secondCloud = "second-cloud"

func twoCloudRequest(fqdn string) provisioner.Request {
	return provisioner.Request{SovereignFQDN: fqdn, Regions: []provisioner.RegionSpec{
		{Provider: "home-cloud", CloudRegion: "home-1"},
		{Provider: secondCloud, CloudRegion: "second-1"},
		{Provider: secondCloud, CloudRegion: "second-2"},
		{Provider: secondCloud, CloudRegion: "second-1"},
	}}
}

// TestEnded_AreTheWipedOnesOfTheProvider: an ended installation is known from
// the store also when the memory has dropped it, is asked for at its further
// provider in the regions it had there, and its domain counts only while no
// other installation has it.
func TestEnded_AreTheWipedOnesOfTheProvider(t *testing.T) {
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	p := Pass{
		Log:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		Store: st,
		// The memory wins: this one is being wiped again.
		InMemory: func(add func(Record)) {
			add(Record{ID: "again003cafe0000", Status: "wiping", Request: twoCloudRequest("three.example.test")})
		},
	}
	end := time.Date(2026, 3, 2, 8, 0, 0, 0, time.UTC)
	save := func(id, status string, req provisioner.Request) {
		t.Helper()
		if err := st.Save(store.Record{ID: id, Status: status, FinishedAt: end, Request: store.Redact(req)}); err != nil {
			t.Fatal(err)
		}
	}
	save("ended001cafe0000", "wiped", twoCloudRequest("one.example.test"))
	save("ended002cafe0000", "wiped", twoCloudRequest("two.example.test"))
	save("again003cafe0000", "wiped", twoCloudRequest("three.example.test"))
	save("guard004cafe0000", "wiped", twoCloudRequest("four.example.test"))
	save("other005cafe0000", "wiped", provisioner.Request{Provider: "home-cloud", SovereignFQDN: "five.example.test"})
	save("ready006cafe0000", "ready", twoCloudRequest("Two.example.test."))

	protected := map[string]struct{}{"guard004": {}}
	regions := []string{"second-1", "second-2"}
	want := []providers.EndedInstallation{
		{ID: "ended001cafe0000", FQDN: "one.example.test", FQDNIsOwn: true, EndedAt: end, CloudRegions: regions},
		{ID: "ended002cafe0000", FQDN: "two.example.test", EndedAt: end, CloudRegions: regions},
	}
	if got := p.ended(secondCloud, "", protected); !reflect.DeepEqual(got, want) {
		t.Errorf("ended = %+v\nwant    %+v", got, want)
	}

	// A record that cannot be read could have any domain.
	if err := os.WriteFile(filepath.Join(st.Dir(), "broken07cafe0000.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	want[0].FQDNIsOwn = false
	if got := p.ended(secondCloud, "", protected); !reflect.DeepEqual(got, want) {
		t.Errorf("with an unreadable record: ended = %+v\nwant    %+v", got, want)
	}
}

func TestStanding_Keeps(t *testing.T) {
	s := Standing{}
	s.add("unsearched", "one: no credentials", false)
	s.add("seen", "one: no credentials", false)
	s.add("seen", "two: volume a", true)
	for _, c := range []struct {
		id   string
		age  time.Duration
		why  string
		keep bool
	}{
		{"not-named", time.Hour, "", false},
		{"unsearched", keepUnsearched - time.Second, "one: no credentials", true},
		{"unsearched", keepUnsearched, "one: no credentials", false},
		{"seen", 100 * keepUnsearched, "one: no credentials; two: volume a", true},
	} {
		if why, keep := s.Keeps(c.id, c.age); why != c.why || keep != c.keep {
			t.Errorf("%s after %s: %q, %v, want %q, %v", c.id, c.age, why, keep, c.why, c.keep)
		}
	}
}

func TestSwept_LogKey(t *testing.T) {
	for kind, want := range map[string]string{"EIPs": "orphanEIPs", "load_balancers": "orphanLoadBalancers"} {
		if got := (Swept{Kind: kind}).LogKey(false); got != want+"WouldReap" {
			t.Errorf("%s log-only: %s", kind, got)
		}
		if got := (Swept{Kind: kind}).LogKey(true); got != want+"Deleted" {
			t.Errorf("%s destructive: %s", kind, got)
		}
	}
}
