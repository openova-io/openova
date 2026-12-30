package lifecycle

import (
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// lateRegions is a cluster cache to which the last id comes at the n-th read.
type lateRegions struct {
	*regions
	mu    sync.Mutex
	reads int
	late  string
	n     int
}

func (l *lateRegions) Clusters() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.reads++
	var out []string
	for _, id := range l.regions.Clusters() {
		if id != l.late || l.reads >= l.n {
			out = append(out, id)
		}
	}
	return out
}

func (l *lateRegions) DynamicClientFor(id string) (dynamic.Interface, error) {
	return l.regions.DynamicClientFor(id)
}

// TestDeliverRegistryWhile: while the parent waits for the mesh every region
// of a pair gets the registry of both provider groups; a region whose cluster
// is not in the cache yet is waited for, and the step then ends by itself. It
// ends when the parent stops waiting.
func TestDeliverRegistryWhile(t *testing.T) {
	old := earlyRegistryRetry
	earlyRegistryRetry = time.Millisecond
	t.Cleanup(func() { earlyRegistryRetry = old })
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	dir := t.TempDir()
	writeGroupState(t, dir, routeDep, `{"mtu":1450,"regionSeparation":"none","regions":[{"cloudRegion":"region-1","code":"region-a","edgeAddress":"192.0.2.20"}]}`)
	writeGroupState(t, dir, routeDep+"~r1", `{"mtu":1400,"regionSeparation":"none","regions":[{"cloudRegion":"region-2","code":"region-b","edgeAddress":"192.0.2.30"}]}`)
	const both = `{"mtu":1400,"regionSeparation":"site","regions":[{"cloudRegion":"region-1","code":"region-a","edgeAddress":"192.0.2.20"},{"cloudRegion":"region-2","code":"region-b","edgeAddress":"192.0.2.30"}]}`
	// The status is the one of a deployment before the hand-over; the step does not read it.
	rec := DeploymentRecord{ID: routeDep, Status: "phase1-watching", Request: provisioner.Request{Regions: []provisioner.RegionSpec{
		{Provider: "huawei", CloudRegion: "region-1"}, {Provider: "aws", CloudRegion: "region-2"}}}}
	pair := func() *regions {
		return &regions{clients: map[string]*dynamicfake.FakeDynamicClient{routeDep: applyingClient(), routeDep + "-region-b-1": applyingClient()}}
	}

	cache := &lateRegions{regions: pair(), late: routeDep + "-region-b-1", n: 3}
	deadline := time.Now().Add(10 * time.Second)
	DeliverRegistryWhile(log, dir, rec, cache, func() bool { return time.Now().Before(deadline) })()
	for id, c := range cache.clients {
		if d, _ := held(t, c); d != both {
			t.Errorf("%s holds %s, want %s", id, d, both)
		}
	}
	if cache.reads != 3 {
		t.Errorf("%d passes, want 3: the step ends once every region holds the registry", cache.reads)
	}
	if got := calls(cache.clients[routeDep]); !reflect.DeepEqual(got, []string{getCall, patchCall, getCall, getCall}) {
		t.Errorf("the primary region got %q: a pass that finds the registry writes nothing", got)
	}

	none := pair()
	DeliverRegistryWhile(log, dir, rec, none, func() bool { return false })()
	for id, c := range none.clients {
		if got := calls(c); len(got) != 0 {
			t.Errorf("the parent does not wait, %s: calls %q", id, got)
		}
	}
}

// TestDeliverRegistryWhileAnApplyRuns: the step starts with phase 1, when the
// apply of the second provider group may still run: its state is absent, then
// present without the output, then names its region without an edge address. No
// region gets a registry that lacks a region or an edge address, and the whole
// one is delivered once it is there.
func TestDeliverRegistryWhileAnApplyRuns(t *testing.T) {
	old := earlyRegistryRetry
	earlyRegistryRetry = time.Millisecond
	t.Cleanup(func() { earlyRegistryRetry = old })
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	dir := t.TempDir()
	rec := DeploymentRecord{ID: routeDep, Status: "phase1-watching", Request: provisioner.Request{Regions: []provisioner.RegionSpec{
		{Provider: "huawei", CloudRegion: "region-1"}, {Provider: "aws", CloudRegion: "region-2"}}}}
	cache := &regions{clients: map[string]*dynamicfake.FakeDynamicClient{routeDep: applyingClient(), routeDep + "-region-b-1": applyingClient()}}
	untouched := func(when string) {
		for id, c := range cache.clients {
			if got := calls(c); len(got) != 0 {
				t.Errorf("%s, %s: calls %q", when, id, got)
			}
		}
	}
	pass := 0
	DeliverRegistryWhile(log, dir, rec, cache, func() bool {
		pass++
		switch pass {
		case 3:
			untouched("no state")
			writeGroupState(t, dir, routeDep, `{"mtu":1450,"regionSeparation":"none","regions":[{"cloudRegion":"region-1","code":"region-a","edgeAddress":"192.0.2.20"}]}`)
		case 5:
			untouched("the second state is absent")
			if err := os.MkdirAll(filepath.Join(dir, routeDep+"~r1"), 0o750); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, routeDep+"~r1", "terraform.tfstate"), state(t, ""), 0o600); err != nil {
				t.Fatal(err)
			}
		case 7:
			untouched("the second state has no output")
			writeGroupState(t, dir, routeDep+"~r1", `{"mtu":1400,"regionSeparation":"none","regions":[{"cloudRegion":"region-2","code":"region-b"}]}`)
		case 9:
			untouched("the second region has no edge address")
			writeGroupState(t, dir, routeDep+"~r1", `{"mtu":1400,"regionSeparation":"none","regions":[{"cloudRegion":"region-2","code":"region-b","edgeAddress":""}]}`)
		case 11:
			untouched("the edge address of the second region is empty")
			writeGroupState(t, dir, routeDep+"~r1", `{"mtu":1400,"regionSeparation":"none","regions":[{"cloudRegion":"region-2","code":"region-b","edgeAddress":"192.0.2.30"}]}`)
		}
		return pass < 100
	})()
	for id, c := range cache.clients {
		if d, _ := held(t, c); d != `{"mtu":1400,"regionSeparation":"site","regions":[{"cloudRegion":"region-1","code":"region-a","edgeAddress":"192.0.2.20"},{"cloudRegion":"region-2","code":"region-b","edgeAddress":"192.0.2.30"}]}` {
			t.Errorf("%s holds %q after %d passes", id, d, pass)
		}
	}
}

// TestDeliverRegistryOnce: an attempt to link the regions delivers the whole
// registry over its own clients. A region it cannot reach does not stop the
// other, the next pass writes only what is missing, and a registry that lacks a
// region reaches nobody.
func TestDeliverRegistryOnce(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	dir := t.TempDir()
	rec := DeploymentRecord{ID: routeDep, Status: "failed", Request: provisioner.Request{Regions: []provisioner.RegionSpec{
		{Provider: "huawei", CloudRegion: "region-1"}, {Provider: "aws", CloudRegion: "region-2"}}}}
	primary, peer := applyingClient(), applyingClient()
	reached := func(primaryErr error) RegionClusters {
		return RegionClusters{}.
			With(routeDep, "region-b-1", nil, func() (dynamic.Interface, error) { return peer, nil }).
			With(routeDep, "", primaryErr, func() (dynamic.Interface, error) { return primary, nil })
	}

	writeGroupState(t, dir, routeDep, `{"mtu":1450,"regionSeparation":"none","regions":[{"cloudRegion":"region-1","code":"region-a","edgeAddress":"192.0.2.20"}]}`)
	DeliverRegistryOnce(t.Context(), log, dir, rec, reached(nil))
	if a, b := calls(primary), calls(peer); len(a)+len(b) != 0 {
		t.Fatalf("the second provider group has no state: calls %q and %q, want none", a, b)
	}

	writeGroupState(t, dir, routeDep+"~r1", `{"mtu":1400,"regionSeparation":"none","regions":[{"cloudRegion":"region-2","code":"region-b","edgeAddress":"192.0.2.30"}]}`)
	DeliverRegistryOnce(t.Context(), log, dir, rec, reached(os.ErrDeadlineExceeded))
	if got := calls(primary); len(got) != 0 {
		t.Errorf("the primary cannot be reached: calls %q, want none", got)
	}
	DeliverRegistryOnce(t.Context(), log, dir, rec, reached(nil))
	const both = `{"mtu":1400,"regionSeparation":"site","regions":[{"cloudRegion":"region-1","code":"region-a","edgeAddress":"192.0.2.20"},{"cloudRegion":"region-2","code":"region-b","edgeAddress":"192.0.2.30"}]}`
	for name, c := range map[string]*dynamicfake.FakeDynamicClient{"primary": primary, "peer": peer} {
		if d, _ := held(t, c); d != both {
			t.Errorf("%s holds %s, want %s", name, d, both)
		}
	}
	if got := calls(peer); !reflect.DeepEqual(got, []string{getCall, patchCall, getCall}) {
		t.Errorf("the peer got %q: a region that holds the registry is only read", got)
	}
}
