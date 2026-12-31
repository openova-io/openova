package openova

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	k8sfake "k8s.io/client-go/kubernetes/fake"

	"github.com/openova-io/openova/products/chargeback/internal/metrics"
	"github.com/openova-io/openova/products/chargeback/internal/store"
)

func orgNamespace(name string) *corev1.Namespace {
	return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name:   name,
		Labels: map[string]string{orgLabel: name},
	}}
}

func testPod(ns, name, uid string, created time.Time, cpu, mem string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:         ns,
			Name:              name,
			UID:               types.UID(uid),
			CreationTimestamp: metav1.Time{Time: created},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name: "app",
			Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse(cpu),
				corev1.ResourceMemory: resource.MustParse(mem),
			}},
		}}},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
}

func testPVC(ns, name, uid string, created time.Time, size string) *corev1.PersistentVolumeClaim {
	return &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:         ns,
			Name:              name,
			UID:               types.UID(uid),
			CreationTimestamp: metav1.Time{Time: created},
		},
		Spec: corev1.PersistentVolumeClaimSpec{Resources: corev1.VolumeResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse(size)},
		}},
	}
}

func recordMap(recs []store.UsageRecord) map[string]store.UsageRecord {
	out := map[string]store.UsageRecord{}
	for _, r := range recs {
		out[r.SKU+"|"+r.WindowStart.UTC().Format("15:04")] = r
	}
	return out
}

// TestPlatformCollectorHourSlices: pods and PVCs turn into k8s.vcpu /
// k8s.mem_gb / k8s.pvc_gb records sliced exactly like the huawei collector
// slices hours: bounded by creation, never crossing a UTC hour boundary,
// quantity = requests × hours.
func TestPlatformCollectorHourSlices(t *testing.T) {
	repo := newFakeRepo()
	cust := repo.addActiveCustomer("acme")
	now := time.Date(2026, 8, 31, 12, 0, 0, 0, time.UTC)
	c := &PlatformCollector{Repo: repo, Metrics: metrics.New(), Now: func() time.Time { return now }}
	c.ObserveNamespace(orgNamespace("acme"))
	c.ObservePod(testPod("acme", "web-0", "pod-uid-1", time.Date(2026, 8, 31, 10, 45, 0, 0, time.UTC), "500m", "1Gi"))
	c.ObservePVC(testPVC("acme", "data-0", "pvc-uid-1", time.Date(2026, 8, 31, 9, 30, 0, 0, time.UTC), "10G"))

	ctx := context.Background()
	n, err := c.EmitOrg(ctx, "acme")
	if err != nil {
		t.Fatal(err)
	}
	srcs := repo.sourcesOf(cust.ID)
	if len(srcs) != 1 || srcs[0].Kind != SourceKindOrg || srcs[0].Status != "verified" {
		t.Fatalf("auto-created platform source = %+v", srcs)
	}
	src := srcs[0]
	if src.LastCollectedAt == nil || !src.LastCollectedAt.Equal(now) {
		t.Fatalf("last_collected_at = %v, want %v", src.LastCollectedAt, now)
	}
	recs := repo.usageRecords(src.ID)
	if n != 7 || len(recs) != 7 {
		t.Fatalf("records = %d (upserted %d), want 7: pod 2 slices × 2 SKUs + pvc 3 slices", len(recs), n)
	}
	m := recordMap(recs)
	want := map[string]string{
		SKUVCPU + "|10:45": "0.125000", // 0.25 h × 0.5 vcpu
		SKUVCPU + "|11:00": "0.500000", // 1 h × 0.5 vcpu
		SKUMem + "|10:45":  "0.250000", // 0.25 h × 1 GiB
		SKUMem + "|11:00":  "1.000000",
		SKUPVC + "|09:30":  "5.000000", // 0.5 h × 10 GB
		SKUPVC + "|10:00":  "10.000000",
		SKUPVC + "|11:00":  "10.000000",
	}
	for k, q := range want {
		r, ok := m[k]
		if !ok {
			t.Fatalf("record %s absent; have %v", k, keysOf(m))
		}
		if string(r.Quantity) != q {
			t.Fatalf("%s quantity = %s, want %s", k, r.Quantity, q)
		}
		if r.CustomerID != cust.ID || r.SourceID != src.ID {
			t.Fatalf("%s attribution = %s/%s", k, r.CustomerID, r.SourceID)
		}
	}
	for _, r := range recs {
		switch r.SKU {
		case SKUVCPU:
			if r.Unit != UnitVCPU {
				t.Fatalf("unit = %s", r.Unit)
			}
		case SKUMem:
			if r.Unit != UnitMem {
				t.Fatalf("unit = %s", r.Unit)
			}
		case SKUPVC:
			if r.Unit != UnitPVC {
				t.Fatalf("unit = %s", r.Unit)
			}
		}
	}
}

func keysOf(m map[string]store.UsageRecord) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

// TestPlatformCollectorDeletionClosesTheWindow: a deleted pod bills to its
// deletion instant and not an hour longer; the next pass emits from the
// previous collection stamp (event-driven correction, D3a).
func TestPlatformCollectorDeletionClosesTheWindow(t *testing.T) {
	repo := newFakeRepo()
	repo.addActiveCustomer("acme")
	now := time.Date(2026, 8, 31, 12, 0, 0, 0, time.UTC)
	c := &PlatformCollector{Repo: repo, Metrics: metrics.New(), Now: func() time.Time { return now }}
	c.ObserveNamespace(orgNamespace("acme"))
	pod := testPod("acme", "web-0", "pod-uid-1", time.Date(2026, 8, 31, 11, 0, 0, 0, time.UTC), "1", "1Gi")
	c.ObservePod(pod)
	ctx := context.Background()
	if _, err := c.EmitOrg(ctx, "acme"); err != nil {
		t.Fatal(err)
	}

	// The pod dies at 12:30; the collector hears about it and re-emits.
	now = time.Date(2026, 8, 31, 13, 0, 0, 0, time.UTC)
	deleted := pod.DeepCopy()
	deleted.DeletionTimestamp = &metav1.Time{Time: time.Date(2026, 8, 31, 12, 30, 0, 0, time.UTC)}
	c.ObservePodDeleted(deleted)
	if _, err := c.EmitOrg(ctx, "acme"); err != nil {
		t.Fatal(err)
	}
	cust, _ := repo.customerBySlug("acme")
	src := repo.sourcesOf(cust.ID)[0]
	m := recordMap(repo.usageRecords(src.ID))
	r, ok := m[SKUVCPU+"|12:00"]
	if !ok {
		t.Fatalf("final slice missing; have %v", keysOf(m))
	}
	if string(r.Quantity) != "0.500000" {
		t.Fatalf("final slice quantity = %s, want 0.500000 (30 min × 1 vcpu)", r.Quantity)
	}
	if !r.WindowEnd.Equal(time.Date(2026, 8, 31, 12, 30, 0, 0, time.UTC)) {
		t.Fatalf("final slice window_end = %v, want the deletion instant", r.WindowEnd)
	}
	if _, leak := m[SKUVCPU+"|12:30"]; leak {
		t.Fatal("billing continued past the deletion")
	}
}

// TestPlatformCollectorInformerWiring: the real informer path against the
// fake clientset — namespace label discovery, pod replay, emission.
func TestPlatformCollectorInformerWiring(t *testing.T) {
	created := time.Now().UTC().Add(-90 * time.Minute).Truncate(time.Second)
	client := k8sfake.NewSimpleClientset(
		orgNamespace("acme"),
		testPod("acme", "web-0", "pod-uid-1", created, "250m", "512Mi"),
		testPVC("acme", "data-0", "pvc-uid-1", created, "5G"),
	)
	repo := newFakeRepo()
	cust := repo.addActiveCustomer("acme")
	c := &PlatformCollector{Client: client, Repo: repo, Metrics: metrics.New(), Debounce: 50 * time.Millisecond}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go c.Run(ctx)

	waitFor(t, 5*time.Second, "usage emitted through the informer path", func() bool {
		srcs := repo.sourcesOf(cust.ID)
		if len(srcs) == 0 {
			return false
		}
		return len(repo.usageRecords(srcs[0].ID)) > 0
	})
	srcs := repo.sourcesOf(cust.ID)
	skus := map[string]bool{}
	for _, r := range repo.usageRecords(srcs[0].ID) {
		skus[r.SKU] = true
	}
	for _, want := range []string{SKUVCPU, SKUMem, SKUPVC} {
		if !skus[want] {
			t.Fatalf("sku %s absent; have %v", want, skus)
		}
	}
}

// TestPlatformCollectorTagsFromLabels: the standard app.kubernetes.io/*
// labels and openova.io/application become labels.tags on every record —
// the platform's cost-allocation tags, which is cost per Application. Only
// the labels present are mapped; an unlabelled pod carries no tags key.
func TestPlatformCollectorTagsFromLabels(t *testing.T) {
	repo := newFakeRepo()
	repo.addActiveCustomer("acme")
	now := time.Date(2026, 9, 7, 12, 0, 0, 0, time.UTC)
	c := &PlatformCollector{Repo: repo, Metrics: metrics.New(), Now: func() time.Time { return now }}
	c.ObserveNamespace(orgNamespace("acme"))
	wp := testPod("acme", "wordpress-0", "pod-wp", now.Add(-2*time.Hour), "500m", "1Gi")
	wp.Labels = map[string]string{"app.kubernetes.io/name": "wordpress", "app.kubernetes.io/instance": "blog", "openova.io/application": "blog", "helm.sh/chart": "wordpress-1.2.3"}
	c.ObservePod(wp)
	plain := testPod("acme", "job-1", "pod-plain", now.Add(-2*time.Hour), "100m", "128Mi")
	c.ObservePod(plain)
	pvc := testPVC("acme", "data-wordpress-0", "pvc-wp", now.Add(-2*time.Hour), "10G")
	pvc.Labels = map[string]string{"app.kubernetes.io/name": "wordpress", "app.kubernetes.io/component": "mariadb"}
	c.ObservePVC(pvc)

	if _, err := c.EmitOrg(context.Background(), "acme"); err != nil {
		t.Fatal(err)
	}
	tagsOf := func(res string) (map[string]any, bool) {
		t.Helper()
		for _, r := range repo.usage {
			if r.ResourceID != res {
				continue
			}
			var m map[string]any
			if err := json.Unmarshal(r.Labels, &m); err != nil {
				t.Fatal(err)
			}
			tags, ok := m["tags"].(map[string]any)
			return tags, ok
		}
		t.Fatalf("no usage for %s", res)
		return nil, false
	}
	tags, ok := tagsOf("pod/pod-wp")
	if !ok || tags["app"] != "wordpress" || tags["instance"] != "blog" || tags["application"] != "blog" || len(tags) != 3 {
		t.Fatalf("pod tags = %v (%v)", tags, ok)
	}
	if _, ok := tagsOf("pod/pod-plain"); ok {
		t.Fatal("unlabelled pod must carry no tags key")
	}
	tags, ok = tagsOf("pvc/pvc-wp")
	if !ok || tags["app"] != "wordpress" || tags["component"] != "mariadb" || len(tags) != 2 {
		t.Fatalf("pvc tags = %v (%v)", tags, ok)
	}
}

// planRecords are the plan.* records on a source, keyed by window start.
func planRecords(repo *fakeRepo, sourceID string) map[string]store.UsageRecord {
	out := map[string]store.UsageRecord{}
	for _, r := range repo.usageRecords(sourceID) {
		if r.ResourceKind == store.PlanKind {
			out[r.WindowStart.UTC().Format("15:04")] = r
		}
	}
	return out
}

// TestPlatformCollectorPlanLine: an active Organization on plan m owes one
// plan.m record per hour from the instant it was synced — with no pod
// running at all — sliced by the same hour math as the k8s.* meters, on the
// same source, idempotent across passes; EmitAll reaches it through its
// namespace alone (DESIGN.md §2.8 "Plan revenue").
func TestPlatformCollectorPlanLine(t *testing.T) {
	repo := newFakeRepo()
	now := time.Date(2026, 9, 7, 12, 0, 0, 0, time.UTC)
	cust := repo.addPlanCustomer("acme", "m", time.Date(2026, 9, 7, 9, 30, 0, 0, time.UTC))
	c := &PlatformCollector{Repo: repo, Metrics: metrics.New(), Now: func() time.Time { return now }}
	c.ObserveNamespace(orgNamespace("acme"))

	ctx := context.Background()
	c.EmitAll(ctx) // no tracked resource: the namespace is enough
	srcs := repo.sourcesOf(cust.ID)
	if len(srcs) != 1 || srcs[0].Kind != SourceKindOrg {
		t.Fatalf("platform source = %+v", srcs)
	}
	src := srcs[0]
	plan := planRecords(repo, src.ID)
	if len(plan) != 3 {
		t.Fatalf("plan records = %d %v, want 3 (09:30 partial, 10:00, 11:00)", len(plan), keysOf(plan))
	}
	want := map[string]string{"09:30": "0.500000", "10:00": "1.000000", "11:00": "1.000000"}
	for k, q := range want {
		r, ok := plan[k]
		if !ok {
			t.Fatalf("plan slice %s absent; have %v", k, keysOf(plan))
		}
		if string(r.Quantity) != q {
			t.Fatalf("%s quantity = %s, want %s", k, r.Quantity, q)
		}
		if r.SKU != "plan.m" || r.Unit != store.PlanUnit || r.ResourceID != "plan/m" || r.ResourceKind != store.PlanKind {
			t.Fatalf("%s record = %+v", k, r)
		}
		if r.CustomerID != cust.ID || r.SourceID != src.ID {
			t.Fatalf("%s attribution = %s/%s", k, r.CustomerID, r.SourceID)
		}
		var lb map[string]any
		if err := json.Unmarshal(r.Labels, &lb); err != nil {
			t.Fatal(err)
		}
		if lb["name"] != "M plan" || lb["plan"] != "m" || len(lb) != 2 {
			t.Fatalf("%s labels = %v", k, lb)
		}
	}
	if len(repo.usageRecords(src.ID)) != 3 {
		t.Fatalf("a namespace with no pod must produce plan lines only: %d records", len(repo.usageRecords(src.ID)))
	}

	// One hour later: the hour that closed is re-emitted at 1.0 (same row),
	// the new hour appears, nothing is duplicated.
	now = now.Add(time.Hour)
	if _, err := c.EmitOrg(ctx, "acme"); err != nil {
		t.Fatal(err)
	}
	plan = planRecords(repo, src.ID)
	if len(plan) != 4 || string(plan["12:00"].Quantity) != "1.000000" || string(plan["09:30"].Quantity) != "0.500000" {
		t.Fatalf("after the second pass: %d records, 12:00=%s 09:30=%s", len(plan), plan["12:00"].Quantity, plan["09:30"].Quantity)
	}
}

// TestPlatformCollectorPlanLineFlexiAndSuspended: flexi is pay per use and
// carries no plan line; a suspended Organization stops accruing plan hours —
// the hours after the suspension never appear, the hours before stay.
func TestPlatformCollectorPlanLineFlexiAndSuspended(t *testing.T) {
	repo := newFakeRepo()
	now := time.Date(2026, 9, 7, 12, 0, 0, 0, time.UTC)
	created := now.Add(-2 * time.Hour)
	flexi := repo.addPlanCustomer("payg", "flexi", created)
	paid := repo.addPlanCustomer("acme", "l", created)
	c := &PlatformCollector{Repo: repo, Metrics: metrics.New(), Now: func() time.Time { return now }}
	c.ObserveNamespace(orgNamespace("payg"))
	c.ObserveNamespace(orgNamespace("acme"))
	c.ObservePod(testPod("payg", "web-0", "pod-payg", created, "1", "1Gi"))
	ctx := context.Background()
	c.EmitAll(ctx)

	flexiSrc := repo.sourcesOf(flexi.ID)[0]
	if n := len(planRecords(repo, flexiSrc.ID)); n != 0 {
		t.Fatalf("flexi produced %d plan records, want none (pay per use)", n)
	}
	if n := len(repo.usageRecords(flexiSrc.ID)); n != 4 {
		t.Fatalf("flexi k8s meters = %d records, want 4 (2 h × vcpu + mem)", n)
	}
	paidSrc := repo.sourcesOf(paid.ID)[0]
	if got := planRecords(repo, paidSrc.ID); len(got) != 2 || got["10:00"].SKU != "plan.l" || got["11:00"].SKU != "plan.l" {
		t.Fatalf("plan l records = %v", keysOf(got))
	}

	// Suspended at 12:xx; the 13:00 pass writes no plan hour for 12:00.
	if err := repo.SetCustomerStatus(ctx, paid.ID, "suspended"); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Hour)
	if _, err := c.EmitOrg(ctx, "acme"); err != nil {
		t.Fatal(err)
	}
	got := planRecords(repo, paidSrc.ID)
	if _, leak := got["12:00"]; leak || len(got) != 2 {
		t.Fatalf("plan accrued while suspended: %v", keysOf(got))
	}
}

// TestPlanStart: the plan starts at the customer's start_date when the
// operator set one, else when its Organization was created, else at the first
// sync.
func TestPlanStart(t *testing.T) {
	created := time.Date(2026, 9, 7, 9, 30, 0, 0, time.UTC)
	since := time.Date(2026, 9, 5, 8, 0, 0, 0, time.UTC)
	if got := planStart(store.Customer{CreatedAt: created, OrgSince: &since}); !got.Equal(since) {
		t.Fatalf("an Organization created before the first sync → %v, want %v", got, since)
	}
	if got := planStart(store.Customer{CreatedAt: created}); !got.Equal(created) {
		t.Fatalf("no start_date → %v, want created_at %v", got, created)
	}
	sd := "2026-09-01"
	if got := planStart(store.Customer{CreatedAt: created, StartDate: &sd}); !got.Equal(time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("start_date → %v", got)
	}
	bad := "not-a-date"
	if got := planStart(store.Customer{CreatedAt: created, StartDate: &bad}); !got.Equal(created) {
		t.Fatalf("unparseable start_date must fall back to created_at, got %v", got)
	}
	if billablePlan(store.Customer{Status: "active", PlanSlug: "xl"}) != "xl" ||
		billablePlan(store.Customer{Status: "active", PlanSlug: "flexi"}) != "" ||
		billablePlan(store.Customer{Status: "active"}) != "" ||
		billablePlan(store.Customer{Status: "pending", PlanSlug: "m"}) != "" {
		t.Fatal("billablePlan: active + a paid plan only")
	}
}
