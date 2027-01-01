package handler

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

func stubSweepAnswers(t *testing.T, remaining map[string][]string, err error) {
	t.Helper()
	set := func(r map[string][]string, e error) {
		stubJanitorMu.Lock()
		defer stubJanitorMu.Unlock()
		stubJanitorRemaining, stubJanitorErr = r, e
	}
	set(remaining, err)
	t.Cleanup(func() { set(nil, nil) })
}

// TestJanitorPass_KeepsTheProofOfAnEndUntilNothingIsLeft: a wiped record is
// reaped after the sweep, and only when the sweep found nothing more of it.
func TestJanitorPass_KeepsTheProofOfAnEndUntilNothingIsLeft(t *testing.T) {
	const id = "ended008cafe0000"
	cases := []struct {
		name      string
		remaining map[string][]string
		err       error
		kept      bool
	}{
		{"nothing is left", map[string][]string{id: nil}, nil, false},
		{"something of another one is left", map[string][]string{"ended009cafe0000": {"volume a"}}, nil, false},
		{"something is left", map[string][]string{id: {"volume a"}}, nil, true},
		{"the sweep failed", nil, errors.New("not reachable"), true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := makeFailedReapFixture(t, id, "wiped")
			if err := os.WriteFile(filepath.Join(f.work, id, "terraform.tfstate"), []byte(`{"resources":[]}`), 0o600); err != nil {
				t.Fatal(err)
			}
			v, _ := f.h.deployments.Load(id)
			req := provisioner.Request{Provider: stubJanitorName, Region: "second-1", Credentials: map[string]string{"token": "t"}}
			v.(*Deployment).Request = req
			stubSweepAnswers(t, c.remaining, c.err)
			f.runPass()

			in := lastStubSweep(t)
			if len(in.Ended) != 1 || in.Ended[0].ID != id || !reflect.DeepEqual(in.Ended[0].CloudRegions, []string{"second-1"}) {
				t.Fatalf("the sweep was asked for %+v, want the wiped record", in.Ended)
			}
			if f.recordPresent() != c.kept {
				t.Errorf("record kept = %v, want %v", f.recordPresent(), c.kept)
			}
		})
	}
}

// unsearchedJanitorName is a provider whose adapter has no search.
const unsearchedJanitorName = "stub-sov634-no-search"

type unsearchedProvider struct{ providers.CloudProvider }

func (unsearchedProvider) Name() string { return unsearchedJanitorName }

func init() { providers.RegisterProvider(unsearchedJanitorName, unsearchedProvider{}) }

// TestJanitorPass_KeepsTheProofOfAnEndNobodyLookedFor: a wiped record stays
// when one of its providers was not searched, and goes 30 days after the wipe
// although nobody could look.
func TestJanitorPass_KeepsTheProofOfAnEndNobodyLookedFor(t *testing.T) {
	const id = "ended010cafe0000"
	withKey := map[string]string{"token": "t"}
	searched := provisioner.RegionSpec{Provider: stubJanitorName, CloudRegion: "second-1"}
	cases := []struct {
		name      string
		req       provisioner.Request
		protected string
		age       time.Duration
		kept      bool
	}{
		{"every provider was searched", provisioner.Request{Provider: stubJanitorName, Region: "second-1", Credentials: withKey}, "", 25 * time.Hour, false},
		{"no credentials", provisioner.Request{Provider: "hetzner"}, "", 25 * time.Hour, true},
		{"no search", provisioner.Request{Provider: unsearchedJanitorName}, "", 25 * time.Hour, true},
		{"the search passed it over", provisioner.Request{Provider: stubJanitorName, Credentials: withKey}, "", 25 * time.Hour, true},
		{"no provider", provisioner.Request{}, "", 25 * time.Hour, true},
		{"one of two providers was not searched", provisioner.Request{Credentials: withKey,
			Regions: []provisioner.RegionSpec{searched, {Provider: unsearchedJanitorName, CloudRegion: "third-1"}}}, "", 25 * time.Hour, true},
		{"protected by name", provisioner.Request{Provider: stubJanitorName, Region: "second-1", Credentials: withKey}, id, 25 * time.Hour, true},
		{"no credentials for 31 days", provisioner.Request{Provider: "hetzner"}, "", 31 * 24 * time.Hour, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("CATALYST_JANITOR_ACTIVE_DEPLOYMENT_IDS", c.protected)
			f := makeFailedReapFixture(t, id, "wiped")
			operatorCredentialFiles(t, "hetzner", nil)
			if err := os.WriteFile(filepath.Join(f.work, id, "terraform.tfstate"), []byte(`{"resources":[]}`), 0o600); err != nil {
				t.Fatal(err)
			}
			v, _ := f.h.deployments.Load(id)
			v.(*Deployment).Request = c.req
			v.(*Deployment).FinishedAt = time.Now().Add(-c.age)
			f.runPass()
			if f.recordPresent() != c.kept {
				t.Errorf("record kept = %v, want %v", f.recordPresent(), c.kept)
			}
		})
	}
}
