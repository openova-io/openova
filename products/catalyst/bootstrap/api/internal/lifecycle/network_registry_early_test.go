package lifecycle

import (
	"io"
	"log/slog"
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
// ends when the parent stops waiting, and makes no second pass over states
// without a registry.
func TestDeliverRegistryWhile(t *testing.T) {
	old := earlyRegistryRetry
	earlyRegistryRetry = time.Millisecond
	t.Cleanup(func() { earlyRegistryRetry = old })
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	dir := t.TempDir()
	writeGroupState(t, dir, routeDep, `{"mtu":1450,"regions":[{"code":"region-a"}]}`)
	writeGroupState(t, dir, routeDep+"~r1", `{"mtu":1400,"regions":[{"code":"region-b"}]}`)
	const both = `{"mtu":1400,"regions":[{"code":"region-a"},{"code":"region-b"}]}`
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
