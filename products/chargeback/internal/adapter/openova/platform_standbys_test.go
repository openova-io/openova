package openova

import (
	"context"
	"fmt"
	"reflect"
	"strconv"
	"testing"
	"time"

	"github.com/openova-io/openova/products/chargeback/internal/metrics"
)

// standbyFixture is the shape bp-wordpress-tenant gives a paired website
// database in one region: `instances` CNPG instances, each a pod and a volume.
type standbyFixture struct {
	t       *testing.T
	repo    *fakeRepo
	c       *PlatformCollector
	now     time.Time
	created time.Time
	source  func() string
}

func newStandbyFixture(t *testing.T) *standbyFixture {
	t.Helper()
	f := &standbyFixture{t: t, repo: newFakeRepo(),
		now:     time.Date(2026, 9, 11, 13, 0, 0, 0, time.UTC),
		created: time.Date(2026, 9, 11, 11, 0, 0, 0, time.UTC)}
	cust := f.repo.addActiveCustomer("acme")
	f.c = &PlatformCollector{Repo: f.repo, Metrics: metrics.New(), Now: func() time.Time { return f.now }}
	f.c.ObserveNamespace(orgNamespace("acme"))
	f.source = func() string { return f.repo.sourcesOf(cust.ID)[0].ID }
	return f
}

// observe shows instance n with the given role ("" = CNPG has not said yet);
// marked = the Cluster carries the chart's label for added standbys.
func (f *standbyFixture) observe(n int, role string, marked bool) {
	l := map[string]string{"cnpg.io/cluster": "site-pg", "cnpg.io/podRole": "instance"}
	if role != "" {
		l["cnpg.io/instanceRole"] = role
	}
	if marked {
		l["openova.io/platform-standbys"] = "true"
	}
	id := strconv.Itoa(n)
	f.c.ObservePod(labelled(testPod("acme", "site-pg-"+id, "pod-pg"+id, f.created, "100m", "256Mi"), l))
	f.c.ObservePVC(labelled(testPVC("acme", "site-pg-"+id, "pvc-pg"+id, f.created, "10Gi"), l))
}

// lines emits and returns the ledger as "<resource> <sku> <window> <quantity>".
func (f *standbyFixture) lines() []string {
	f.t.Helper()
	if _, err := f.c.EmitOrg(context.Background(), "acme"); err != nil {
		f.t.Fatal(err)
	}
	var out []string
	for _, r := range sortedRecords(f.repo.usageRecords(f.source())) {
		out = append(out, fmt.Sprintf("%s %s %s %s", r.ResourceID, r.SKU, r.WindowStart.UTC().Format("15:04"), r.Quantity))
	}
	return out
}

func (f *standbyFixture) sum(resource, sku string) float64 {
	f.t.Helper()
	var sum float64
	for _, r := range f.repo.usageRecords(f.source()) {
		if r.ResourceID != resource || r.SKU != sku {
			continue
		}
		q, err := strconv.ParseFloat(string(r.Quantity), 64)
		if err != nil {
			f.t.Fatal(err)
		}
		sum += q
	}
	return sum
}

func near(got, want float64) bool { return got > want-1e-6 && got < want+1e-6 }

// TestAddedStandbysAreNotMetered: a website database with the two local
// standbys the platform adds puts exactly the records of one instance on the
// customer's ledger, volumes and the clone Jobs included.
func TestAddedStandbysAreNotMetered(t *testing.T) {
	one := newStandbyFixture(t)
	one.observe(1, "primary", false)
	want := one.lines()
	if len(want) == 0 {
		t.Fatal("vacuity: one instance produced no usage")
	}

	three := newStandbyFixture(t)
	three.observe(1, "primary", true)
	three.c.ObservePod(labelled(testPod("acme", "site-pg-2-join-x", "pod-join", three.created, "100m", "256Mi"),
		map[string]string{"cnpg.io/cluster": "site-pg", "cnpg.io/jobRole": "join"}))
	three.observe(2, "replica", true)
	three.observe(3, "replica", true)
	if got := three.lines(); !reflect.DeepEqual(got, want) {
		t.Errorf("three instances meter\n%v\nwant the records of one instance\n%v", got, want)
	}
}

// TestSyncedWorkloadCannotClaimToBeAnAddedStandby: whatever a customer writes
// on a pod or volume of his vCluster, it is metered in full, and it does not
// disturb the platform's own standbys beside it.
func TestSyncedWorkloadCannotClaimToBeAnAddedStandby(t *testing.T) {
	const mark = "openova.io/platform-standbys"
	for name, claim := range map[string]map[string]string{
		"replica":                  {"cnpg.io/cluster": "x", mark: "true", "cnpg.io/instanceRole": "replica"},
		"no role":                  {"cnpg.io/cluster": "x", mark: "true"},
		"clone Job of the website": {"cnpg.io/cluster": "site-pg", "cnpg.io/jobRole": "join"},
		"the website's cluster":    {"cnpg.io/cluster": "site-pg"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newStandbyFixture(t)
			f.observe(1, "primary", true)
			f.observe(2, "replica", true)

			l := map[string]string{"vcluster.loft.sh/managed-by": "vcluster", "vcluster.loft.sh/namespace": "shop"}
			for k, v := range claim {
				l[k] = v
			}
			f.c.ObservePod(labelled(testPod("acme", "big-x-shop-x-vcluster", "pod-big", f.created, "4", "8Gi"), l))
			f.c.ObservePVC(labelled(testPVC("acme", "big-x-shop-x-vcluster", "pvc-big", f.created, "100Gi"), l))
			f.c.ObservePod(labelled(testPod("acme", "site-pg-3-join-x", "pod-join", f.created, "100m", "256Mi"),
				map[string]string{"cnpg.io/cluster": "site-pg", "cnpg.io/jobRole": "join"}))
			f.lines()

			for _, w := range []struct {
				resource, sku string
				want          float64
			}{
				{"pod/pod-big", SKUVCPU, 8},
				{"pvc/pvc-big", SKUPVC, 214.7483648},
				{"pod/pod-pg1", SKUVCPU, 0.2},
				{"pod/pod-pg2", SKUVCPU, 0},
				{"pvc/pvc-pg2", SKUPVC, 0},
				{"pod/pod-join", SKUVCPU, 0},
			} {
				if got := f.sum(w.resource, w.sku); !near(got, w.want) {
					t.Errorf("%s %s = %v over two hours, want %v", w.resource, w.sku, got, w.want)
				}
			}
		})
	}
}

// TestUnmarkedDatabaseKeepsEveryInstanceMetered: a database cluster whose
// instances the customer ordered himself is his usage, replicas included.
func TestUnmarkedDatabaseKeepsEveryInstanceMetered(t *testing.T) {
	f := newStandbyFixture(t)
	f.observe(1, "primary", false)
	f.observe(2, "replica", false)
	f.c.ObservePod(labelled(testPod("acme", "site-pg-3-join-x", "pod-join", f.created, "100m", "256Mi"),
		map[string]string{"cnpg.io/cluster": "site-pg", "cnpg.io/jobRole": "join"}))
	f.lines()
	for _, id := range []string{"pod/pod-pg1", "pod/pod-pg2", "pod/pod-join"} {
		if got := f.sum(id, SKUVCPU); !near(got, 0.2) {
			t.Errorf("%s: %v vCPU-hours over two hours, want 0.2", id, got)
		}
	}
	if f.sum("pvc/pvc-pg2", SKUPVC) == 0 {
		t.Error("the replica's volume is not metered")
	}
}

// TestSwitchoverMovesTheMeterToTheNewPrimary: the hour splits where the role
// moves, so the customer pays for one instance throughout.
func TestSwitchoverMovesTheMeterToTheNewPrimary(t *testing.T) {
	f := newStandbyFixture(t)
	f.now = time.Date(2026, 9, 11, 11, 5, 0, 0, time.UTC)
	f.observe(1, "primary", true)
	f.observe(2, "replica", true)
	f.now = time.Date(2026, 9, 11, 11, 30, 0, 0, time.UTC)
	f.observe(1, "replica", true)
	f.observe(2, "primary", true)
	f.now = time.Date(2026, 9, 11, 12, 0, 0, 0, time.UTC)
	f.lines()
	for _, id := range []string{"pod/pod-pg1", "pod/pod-pg2"} {
		if got := f.sum(id, SKUVCPU); !near(got, 0.05) {
			t.Errorf("%s: %v vCPU-hours, want half an hour of 0.1", id, got)
		}
	}
	if a, b := f.sum("pvc/pvc-pg1", SKUPVC), f.sum("pvc/pvc-pg2", SKUPVC); !near(a, b) || a == 0 {
		t.Errorf("volumes: %v and %v GB-hours, want the same half hour each", a, b)
	}
}

// TestPrimaryIsMeteredFromItsCreation: CNPG names the role a little after it
// makes the instance. Until then nothing is decided; the primary's window
// still opens at its creation, in one piece.
func TestPrimaryIsMeteredFromItsCreation(t *testing.T) {
	f := newStandbyFixture(t)
	f.now = f.created.Add(time.Second)
	f.observe(1, "", true)
	f.now = f.created.Add(20 * time.Second)
	f.observe(1, "primary", true)
	f.now = f.created.Add(time.Hour)
	got := f.lines()

	want := newStandbyFixture(t)
	want.now = f.now
	want.observe(1, "primary", false)
	if w := want.lines(); !reflect.DeepEqual(got, w) {
		t.Errorf("a primary with a late role meters\n%v\nwant\n%v", got, w)
	}
}

// TestOverheadLineCountsAddedStandbys: on the Sovereign's own overhead line
// every instance counts, so that line still adds up to what the cluster runs.
func TestOverheadLineCountsAddedStandbys(t *testing.T) {
	f := newStandbyFixture(t)
	f.c.SetOverheadOrg("acme")
	f.source = func() string { // no customer: the overhead line has its own source
		src, ok := f.repo.internalSource("acme")
		if !ok {
			t.Fatal("no internal source for the Sovereign's own Organization")
		}
		return src.ID
	}
	f.observe(1, "primary", true)
	f.observe(2, "replica", true)
	f.lines()
	if got := f.sum("pod/pod-pg2", SKUVCPU); !near(got, 0.2) {
		t.Errorf("the standby counts %v vCPU-hours on the overhead line, want 0.2", got)
	}
}
