// G117.6 (W2.C1) per-cluster HelmRelease fan-out tests.
//
// Brief acceptance §"File-touch matrix": fanout_test.go must cover
// HR-name truncation, label population, kubeConfig.secretRef shape.

package render

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/core/controllers/internal/clusterregistry"
	bpv1alpha1 "github.com/openova-io/openova/core/controllers/pkg/apis/blueprint/v1alpha1"
	"github.com/openova-io/openova/core/controllers/pkg/releasename"
)

func TestFanoutHRs_ActiveHotStandby_TwoClusters(t *testing.T) {
	bp := fixtureGrafanaTopology()
	variant := bp.PerTopology[bpv1alpha1.BcpActiveHotStandby]

	hrs, err := FanoutHRs(FanoutInputs{
		RegionFor:     testRegionFor,
		AppName:       "obs-prod",
		AppNamespace:  "acme",
		Topology:      bpv1alpha1.BcpActiveHotStandby,
		Variant:       &variant,
		Chart:         "grafana",
		ChartVersion:  "1.0.5",
		SourceRefName: "openova-catalog",
		SourceRefKind: "HelmRepository",
		KubeConfigSecretFor: func(cluster string) (string, string) {
			return "vc-" + cluster, ""
		},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(hrs) != 2 {
		t.Fatalf("active-hot-standby should fan out 2 HRs; got %d", len(hrs))
	}

	// First HR: mgmt-A active.
	if got := hrs[0].GetName(); got != "obs-prod-mgmt-a" {
		t.Fatalf("hr[0].name = %q, want obs-prod-mgmt-a", got)
	}
	if got := hrs[0].GetLabels()[LabelRole]; got != RoleActive {
		t.Fatalf("hr[0].role = %q, want active", got)
	}
	if got := hrs[0].GetLabels()[LabelTopology]; got != "active-hot-standby" {
		t.Fatalf("hr[0].topology = %q, want active-hot-standby", got)
	}
	if got := hrs[0].GetLabels()[LabelCluster]; got != "mgmt-A" {
		t.Fatalf("hr[0].cluster = %q, want mgmt-A", got)
	}
	if got := hrs[0].GetLabels()[LabelApp]; got != "obs-prod" {
		t.Fatalf("hr[0].app = %q, want obs-prod", got)
	}

	// Second HR: mgmt-B passive.
	if got := hrs[1].GetName(); got != "obs-prod-mgmt-b" {
		t.Fatalf("hr[1].name = %q, want obs-prod-mgmt-b", got)
	}
	if got := hrs[1].GetLabels()[LabelRole]; got != RolePassive {
		t.Fatalf("hr[1].role = %q, want passive", got)
	}
}

func TestFanoutHRs_Singleton(t *testing.T) {
	bp := fixtureGrafanaTopology()
	variant := bp.PerTopology[bpv1alpha1.BcpSingleton]
	hrs, err := FanoutHRs(FanoutInputs{
		RegionFor:    testRegionFor,
		AppName:      "obs-prod",
		AppNamespace: "acme",
		Topology:     bpv1alpha1.BcpSingleton,
		Variant:      &variant,
		Chart:        "grafana",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(hrs) != 1 {
		t.Fatalf("singleton should fan out 1 HR; got %d", len(hrs))
	}
	if got := hrs[0].GetLabels()[LabelRole]; got != RoleSingleton {
		t.Fatalf("hr[0].role = %q, want singleton", got)
	}
	if got := hrs[0].GetLabels()[LabelTopology]; got != "singleton" {
		t.Fatalf("hr[0].topology = %q, want singleton", got)
	}
}

func TestFanoutHRs_KubeConfigSecretRefStamped(t *testing.T) {
	bp := fixtureGrafanaTopology()
	variant := bp.PerTopology[bpv1alpha1.BcpActiveHotStandby]
	hrs, err := FanoutHRs(FanoutInputs{
		RegionFor:      testRegionFor,
		AppName:        "obs",
		AppNamespace:   "acme",
		WriteNamespace: "mgmt", // G92.1 vCluster-pivot pattern (PR #2674)
		Topology:       bpv1alpha1.BcpActiveHotStandby,
		Variant:        &variant,
		Chart:          "grafana",
		KubeConfigSecretFor: func(cluster string) (string, string) {
			return "vc-" + strings.ToLower(cluster), ""
		},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	for _, hr := range hrs {
		if hr.GetNamespace() != "mgmt" {
			t.Fatalf("hr.namespace = %q, want mgmt (WriteNamespace override)", hr.GetNamespace())
		}
		spec, ok := hr.Object["spec"].(map[string]interface{})
		if !ok {
			t.Fatalf("hr.spec is not a map")
		}
		kc, ok := spec["kubeConfig"].(map[string]interface{})
		if !ok {
			t.Fatalf("hr.spec.kubeConfig is missing on a vCluster-pivoted HR")
		}
		ref, ok := kc["secretRef"].(map[string]interface{})
		if !ok {
			t.Fatalf("hr.spec.kubeConfig.secretRef is missing")
		}
		name, _ := ref["name"].(string)
		if !strings.HasPrefix(name, "vc-") {
			t.Fatalf("hr.spec.kubeConfig.secretRef.name = %q, want vc-* prefix", name)
		}
	}
}

// #3373 — when the caller declares the Secret data key (the loft-sh
// vcluster exportKubeConfig convention "config"), the renderer stamps
// spec.kubeConfig.secretRef.key. Without the key Flux looks up its
// default key name and the pivot silently fails against vc-* Secrets
// (the hand-proven bootstrap-kit slots 22/23/24/35/19a all pin
// `key: config`).
func TestFanoutHRs_KubeConfigSecretKeyStamped(t *testing.T) {
	bp := fixtureGrafanaTopology()
	variant := bp.PerTopology[bpv1alpha1.BcpActiveHotStandby]
	hrs, err := FanoutHRs(FanoutInputs{
		RegionFor:      testRegionFor,
		AppName:        "obs",
		AppNamespace:   "acme",
		WriteNamespace: "mgmt",
		Topology:       bpv1alpha1.BcpActiveHotStandby,
		Variant:        &variant,
		Chart:          "grafana",
		KubeConfigSecretFor: func(cluster string) (string, string) {
			return "vc-" + strings.ToLower(cluster), ""
		},
		KubeConfigSecretKey: "config",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	for _, hr := range hrs {
		spec := hr.Object["spec"].(map[string]interface{})
		kc, ok := spec["kubeConfig"].(map[string]interface{})
		if !ok {
			t.Fatalf("hr.spec.kubeConfig is missing on a vCluster-pivoted HR")
		}
		ref := kc["secretRef"].(map[string]interface{})
		if key, _ := ref["key"].(string); key != "config" {
			t.Fatalf("hr.spec.kubeConfig.secretRef.key = %q, want config", key)
		}
	}
}

// #3373 — backwards-compat: no KubeConfigSecretKey declared → no `key`
// field stamped (byte-identical legacy render).
func TestFanoutHRs_NoKubeConfigSecretKey_OmitsKey(t *testing.T) {
	bp := fixtureGrafanaTopology()
	variant := bp.PerTopology[bpv1alpha1.BcpActiveHotStandby]
	hrs, err := FanoutHRs(FanoutInputs{
		RegionFor:      testRegionFor,
		AppName:        "obs",
		AppNamespace:   "acme",
		WriteNamespace: "mgmt",
		Topology:       bpv1alpha1.BcpActiveHotStandby,
		Variant:        &variant,
		Chart:          "grafana",
		KubeConfigSecretFor: func(cluster string) (string, string) {
			return "vc-" + strings.ToLower(cluster), ""
		},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	for _, hr := range hrs {
		spec := hr.Object["spec"].(map[string]interface{})
		kc := spec["kubeConfig"].(map[string]interface{})
		ref := kc["secretRef"].(map[string]interface{})
		if _, present := ref["key"]; present {
			t.Fatalf("hr.spec.kubeConfig.secretRef.key must be omitted when KubeConfigSecretKey is empty")
		}
	}
}

func TestFanoutHRs_NoKubeConfigSecretFor_OmitsBlock(t *testing.T) {
	// Legacy / mgmt-cluster-local HRs (substrate Blueprints per G92.6)
	// MUST NOT carry a spec.kubeConfig block — Flux v2 interprets the
	// absence as "install onto the local cluster".
	bp := fixtureCiliumTopology()
	variant := bp.PerTopology[bpv1alpha1.BcpSingleton]
	hrs, err := FanoutHRs(FanoutInputs{
		RegionFor:    testRegionFor,
		AppName:      "cilium",
		AppNamespace: "kube-system",
		Topology:     bpv1alpha1.BcpSingleton,
		Variant:      &variant,
		Chart:        "cilium",
		// KubeConfigSecretFor intentionally nil.
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	for _, hr := range hrs {
		spec, ok := hr.Object["spec"].(map[string]interface{})
		if !ok {
			t.Fatalf("hr.spec missing")
		}
		if _, has := spec["kubeConfig"]; has {
			t.Fatalf("hr.spec.kubeConfig should be absent for substrate Blueprint")
		}
	}
}

// #3375 DoD-2 — the SOLE topology fan-out carries the standby
// scale-down. The fanned-out PASSIVE HR (mgmt-B) must render
// `replicas:0` + the `_openova_standby:true` marker in its
// spec.values; the ACTIVE HR (mgmt-A) must NOT. Before this fix the
// two HRs were byte-identical (differing only by the role label) and a
// separate parallel render path computed the scale-down — the latent
// divergence #3375 §3(b) catalogued.
func TestFanoutHRs_PassiveHRCarriesReplicasZero(t *testing.T) {
	bp := fixtureGrafanaTopology()
	variant := bp.PerTopology[bpv1alpha1.BcpActiveHotStandby]
	hrs, err := FanoutHRs(FanoutInputs{
		RegionFor:    testRegionFor,
		AppName:      "obs-prod",
		AppNamespace: "acme",
		// Cold standby (active-passive): the posture whose standby is
		// scaled to 0. A HOT standby keeps its replicas (ADR-0015 D1 — it
		// streams in its own region; see fanout_region_adr0015_test.go).
		Topology: bpv1alpha1.BcpActivePassive,
		Variant:  &variant,
		Chart:    "grafana",
		// The Blueprint declares a real replica count; standby must
		// override it to 0.
		Values: map[string]interface{}{
			"replicas": 3,
			"image":    map[string]interface{}{"tag": "11.0.0"},
		},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(hrs) != 2 {
		t.Fatalf("active-hot-standby should fan out 2 HRs; got %d", len(hrs))
	}

	active, passive := hrs[0], hrs[1]
	if active.GetLabels()[LabelRole] != RoleActive {
		t.Fatalf("hr[0] should be active; role=%q", active.GetLabels()[LabelRole])
	}
	if passive.GetLabels()[LabelRole] != RolePassive {
		t.Fatalf("hr[1] should be passive; role=%q", passive.GetLabels()[LabelRole])
	}

	// ACTIVE keeps the declared replicas (3) and has NO standby marker.
	av := active.Object["spec"].(map[string]interface{})["values"].(map[string]interface{})
	if got := av["replicas"]; got != 3 {
		t.Fatalf("active HR replicas = %v, want 3 (declared count preserved)", got)
	}
	if _, present := av[StandbyMarker]; present {
		t.Fatalf("active HR must NOT carry the %s marker", StandbyMarker)
	}

	// PASSIVE is scaled to 0 and carries the standby marker. The value
	// is int64 (JSON-deep-copyable for the unstructured write path).
	pv := passive.Object["spec"].(map[string]interface{})["values"].(map[string]interface{})
	if got := pv["replicas"]; got != int64(0) {
		t.Fatalf("passive HR replicas = %v (%T), want int64(0) (standby scale-down)", got, got)
	}
	if got, _ := pv[StandbyMarker].(bool); !got {
		t.Fatalf("passive HR must carry %s=true", StandbyMarker)
	}
	// Unrelated values survive the overlay on the passive side.
	if _, ok := pv["image"].(map[string]interface{}); !ok {
		t.Fatalf("passive HR must preserve non-replicas values (image)")
	}

	// The input Values map must NOT have been mutated by the overlay
	// (it is shared Blueprint-derived state).
	// hrs[0] (active) still reads replicas=3 above, which would fail if
	// withStandbyOverlay had mutated the shared map — so this is
	// implicitly covered, but assert the marker absence on input too.
}

// #3375 DoD-2 — a SINGLETON variant is never scaled down: a singleton
// is the sole copy and must run. Guards against the overlay leaking
// onto non-passive roles.
func TestFanoutHRs_SingletonNotScaledDown(t *testing.T) {
	bp := fixtureGrafanaTopology()
	variant := bp.PerTopology[bpv1alpha1.BcpSingleton]
	hrs, err := FanoutHRs(FanoutInputs{
		RegionFor:    testRegionFor,
		AppName:      "obs-prod",
		AppNamespace: "acme",
		Topology:     bpv1alpha1.BcpSingleton,
		Variant:      &variant,
		Chart:        "grafana",
		Values:       map[string]interface{}{"replicas": 2},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	v := hrs[0].Object["spec"].(map[string]interface{})["values"].(map[string]interface{})
	if got := v["replicas"]; got != 2 {
		t.Fatalf("singleton HR replicas = %v, want 2 (never scaled down)", got)
	}
	if _, present := v[StandbyMarker]; present {
		t.Fatalf("singleton HR must NOT carry the %s marker", StandbyMarker)
	}
}

func TestFanoutHRs_OwnerLabelsMerged_ButCanonicalLabelsWin(t *testing.T) {
	bp := fixtureGrafanaTopology()
	variant := bp.PerTopology[bpv1alpha1.BcpActiveHotStandby]
	hrs, err := FanoutHRs(FanoutInputs{
		RegionFor:    testRegionFor,
		AppName:      "obs",
		AppNamespace: "acme",
		Topology:     bpv1alpha1.BcpActiveHotStandby,
		Variant:      &variant,
		Chart:        "grafana",
		OwnerLabels: map[string]string{
			"app.kubernetes.io/managed-by":     "application-controller",
			"catalyst.openova.io/organization": "acme",
			// Adversarial: try to override the canonical labels.
			LabelRole:     "owner-override-attempt",
			LabelTopology: "evil",
		},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	for _, hr := range hrs {
		labels := hr.GetLabels()
		if labels["app.kubernetes.io/managed-by"] != "application-controller" {
			t.Fatalf("owner label dropped")
		}
		// Canonical labels overlay owner-supplied versions.
		if labels[LabelTopology] != "active-hot-standby" {
			t.Fatalf("LabelTopology = %q, want canonical 'active-hot-standby'", labels[LabelTopology])
		}
		if labels[LabelRole] == "owner-override-attempt" {
			t.Fatalf("LabelRole should not be overrideable from OwnerLabels")
		}
	}
}

func TestFanoutHRs_Errors(t *testing.T) {
	bp := fixtureGrafanaTopology()
	variant := bp.PerTopology[bpv1alpha1.BcpActiveHotStandby]

	type row struct {
		name string
		in   FanoutInputs
	}
	rows := []row{
		{"empty-app-name", FanoutInputs{AppName: "", Variant: &variant}},
		{"nil-variant", FanoutInputs{AppName: "x", Variant: nil}},
		{"nil-placement", FanoutInputs{AppName: "x", Variant: &bpv1alpha1.TopologyVariant{}}},
		{"empty-clusters", FanoutInputs{AppName: "x", Variant: &bpv1alpha1.TopologyVariant{
			Placement: &bpv1alpha1.PlacementSpec{Clusters: nil},
		}}},
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			_, err := FanoutHRs(r.in)
			if err == nil {
				t.Fatalf("expected error")
			}
		})
	}
}

func TestHRNameFor_NoTruncationUnder63(t *testing.T) {
	got := HRNameFor("obs-prod", "mgmt-A")
	want := "obs-prod-mgmt-a"
	if got != want {
		t.Fatalf("HRNameFor = %q, want %q", got, want)
	}
	if len(got) > HRName63 {
		t.Fatalf("HRNameFor produced %d chars (cap %d)", len(got), HRName63)
	}
}

func TestHRNameFor_TruncatesOver63WithStableHashSuffix(t *testing.T) {
	app := strings.Repeat("a", 40)
	cluster := strings.Repeat("c", 40)
	got := HRNameFor(app, cluster)
	if len(got) > HRName63 {
		t.Fatalf("HRNameFor produced %d chars (cap %d): %q", len(got), HRName63, got)
	}
	// Stable: same input → same output.
	got2 := HRNameFor(app, cluster)
	if got != got2 {
		t.Fatalf("HRNameFor not stable: %q vs %q", got, got2)
	}
	// 5-char hex suffix: name MUST end with "-<5 hex>".
	if len(got) < 6 || got[len(got)-6] != '-' {
		t.Fatalf("HRNameFor result lacks '-<5 hex>' suffix: %q", got)
	}
}

func TestHRNameFor_DistinctInputsProduceDistinctNames(t *testing.T) {
	app := strings.Repeat("a", 40)
	a := HRNameFor(app, strings.Repeat("b", 40))
	b := HRNameFor(app, strings.Repeat("c", 40))
	if a == b {
		t.Fatalf("HRNameFor collision: %q == %q", a, b)
	}
}

func TestPerClusterStatusesFor_TemplateShape(t *testing.T) {
	bp := fixtureGrafanaTopology()
	variant := bp.PerTopology[bpv1alpha1.BcpActiveHotStandby]
	hrs, err := FanoutHRs(FanoutInputs{
		RegionFor:    testRegionFor,
		AppName:      "obs",
		AppNamespace: "acme",
		Topology:     bpv1alpha1.BcpActiveHotStandby,
		Variant:      &variant,
		Chart:        "grafana",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	statuses := PerClusterStatusesFor(hrs)
	if len(statuses) != 2 {
		t.Fatalf("PerClusterStatusesFor returned %d entries; want 2", len(statuses))
	}
	// Brief example mapping: {mgmt-A active, mgmt-B passive}.
	if statuses[0].Cluster != "mgmt-A" || statuses[0].Role != RoleActive {
		t.Fatalf("status[0] = %+v, want {mgmt-A,active}", statuses[0])
	}
	if statuses[1].Cluster != "mgmt-B" || statuses[1].Role != RolePassive {
		t.Fatalf("status[1] = %+v, want {mgmt-B,passive}", statuses[1])
	}
	if statuses[0].HR != "obs-mgmt-a" {
		t.Fatalf("status[0].HR = %q, want obs-mgmt-a", statuses[0].HR)
	}
}

func TestSortHRsForReconcile_ActiveBeforePassiveBeforeSingleton(t *testing.T) {
	bp := fixtureGrafanaTopology()
	variant := bp.PerTopology[bpv1alpha1.BcpActiveHotStandby]
	hrs, err := FanoutHRs(FanoutInputs{
		RegionFor:    testRegionFor,
		AppName:      "obs",
		AppNamespace: "acme",
		Topology:     bpv1alpha1.BcpActiveHotStandby,
		Variant:      &variant,
		Chart:        "grafana",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// Reverse so that we know SortHRsForReconcile actually reorders.
	hrs[0], hrs[1] = hrs[1], hrs[0]
	SortHRsForReconcile(hrs)
	if hrs[0].GetLabels()[LabelRole] != RoleActive {
		t.Fatalf("sort: first should be active; got %q",
			hrs[0].GetLabels()[LabelRole])
	}
	if hrs[1].GetLabels()[LabelRole] != RolePassive {
		t.Fatalf("sort: second should be passive; got %q",
			hrs[1].GetLabels()[LabelRole])
	}
}

func TestFanoutHRs_ChartAndValuesPassedThrough(t *testing.T) {
	bp := fixtureGrafanaTopology()
	variant := bp.PerTopology[bpv1alpha1.BcpSingleton]
	values := map[string]interface{}{
		"replicas": int64(3),
		"image": map[string]interface{}{
			"tag": "1.2.3",
		},
	}
	hrs, err := FanoutHRs(FanoutInputs{
		RegionFor:          testRegionFor,
		AppName:            "obs",
		AppNamespace:       "acme",
		Topology:           bpv1alpha1.BcpSingleton,
		Variant:            &variant,
		Chart:              "grafana",
		ChartVersion:       "1.0.5",
		SourceRefName:      "openova-catalog",
		SourceRefKind:      "HelmRepository",
		SourceRefNamespace: "flux-system",
		Values:             values,
		IntervalSeconds:    600,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(hrs) != 1 {
		t.Fatalf("singleton should produce 1 HR; got %d", len(hrs))
	}
	spec := hrs[0].Object["spec"].(map[string]interface{})

	// chart block.
	chart := spec["chart"].(map[string]interface{})
	chartSpec := chart["spec"].(map[string]interface{})
	if chartSpec["chart"] != "grafana" {
		t.Fatalf("chart.spec.chart = %v, want grafana", chartSpec["chart"])
	}
	if chartSpec["version"] != "1.0.5" {
		t.Fatalf("chart.spec.version = %v, want 1.0.5", chartSpec["version"])
	}
	srcRef := chartSpec["sourceRef"].(map[string]interface{})
	if srcRef["name"] != "openova-catalog" || srcRef["kind"] != "HelmRepository" || srcRef["namespace"] != "flux-system" {
		t.Fatalf("chart.spec.sourceRef = %+v", srcRef)
	}

	// interval.
	if spec["interval"] != "600s" {
		t.Fatalf("spec.interval = %v, want 600s", spec["interval"])
	}

	// values pass-through.
	gotValues, ok := spec["values"].(map[string]interface{})
	if !ok {
		t.Fatalf("spec.values is not a map")
	}
	if gotValues["replicas"] != int64(3) {
		t.Fatalf("spec.values.replicas = %v, want 3", gotValues["replicas"])
	}
}

func TestFanoutHRs_ThreeClusterActiveActiveAllActive(t *testing.T) {
	// A hypothetical bp-strimzi-style active-active across 3 clusters.
	// Validates the resolver/fan-out chain doesn't assume 2-cluster.
	variant := bpv1alpha1.TopologyVariant{
		Placement: &bpv1alpha1.PlacementSpec{
			Clusters: []string{"dmz-A", "dmz-B", "dmz-C"},
			Roles: map[string]string{
				"dmz-A": "active",
				"dmz-B": "active",
				"dmz-C": "active",
			},
		},
	}
	hrs, err := FanoutHRs(FanoutInputs{
		RegionFor:    testRegionFor,
		AppName:      "kafka-bus",
		AppNamespace: "acme",
		Topology:     bpv1alpha1.BcpActiveActive,
		Variant:      &variant,
		Chart:        "strimzi",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(hrs) != 3 {
		t.Fatalf("want 3 HRs; got %d", len(hrs))
	}
	for i, hr := range hrs {
		if hr.GetLabels()[LabelRole] != RoleActive {
			t.Fatalf("hr[%d].role = %q, want active", i, hr.GetLabels()[LabelRole])
		}
	}
}

// #6268 — a multi-cluster variant with NO Roles map derives each role
// from the declared topology, and in particular still produces exactly
// one ACTIVE member.
//
// This test replaces TestFanoutHRs_PassiveDefaultsForMultiClusterMissing
// RolesMap, which asserted the opposite (every cluster passive). That
// assertion encoded the defect rather than a requirement: "everything
// passive" reads as conservative but passive is the role that triggers
// the standby overlay, so the fallback produced an Application with two
// standbys and nothing serving. The old test would have had to be
// deleted to fix the bug, which is the signal that it was pinning the
// bug in place.
func TestFanoutHRs_6268_MissingRolesMapDerivesRolesFromDeclaredMode(t *testing.T) {
	cases := []struct {
		name     string
		topology bpv1alpha1.BcpTopology
		want     []string // per declared cluster order
	}{
		{
			name:     "active-hot-standby: first declared cluster leads",
			topology: bpv1alpha1.BcpActiveHotStandby,
			want:     []string{RoleActive, RolePassive},
		},
		{
			name:     "active-passive: first declared cluster leads",
			topology: bpv1alpha1.BcpActivePassive,
			want:     []string{RoleActive, RolePassive},
		},
		{
			name:     "active-active: every cluster serves",
			topology: bpv1alpha1.BcpActiveActive,
			want:     []string{RoleActive, RoleActive},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			variant := bpv1alpha1.TopologyVariant{
				Placement: &bpv1alpha1.PlacementSpec{
					Clusters: []string{"mgmt-A", "mgmt-B"},
					// Roles intentionally nil — the fallback path.
				},
			}
			hrs, err := FanoutHRs(FanoutInputs{
				RegionFor:    testRegionFor,
				AppName:      "x",
				AppNamespace: "ns",
				Topology:     tc.topology,
				Variant:      &variant,
				Chart:        "x",
			})
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(hrs) != len(tc.want) {
				t.Fatalf("want %d HRs; got %d", len(tc.want), len(hrs))
			}
			// FanoutHRs preserves the declared cluster order (it is not
			// sorted until SortHRsForReconcile), so index maps to
			// Clusters[i].
			actives := 0
			for i, hr := range hrs {
				got := hr.GetLabels()[LabelRole]
				if got != tc.want[i] {
					t.Fatalf("hr[%d] (cluster %q) role = %q, want %q",
						i, hr.GetLabels()[LabelCluster], got, tc.want[i])
				}
				if got == RoleActive {
					actives++
				}
			}
			// The property that actually matters, stated independently
			// of the table: a derived placement always has something
			// serving. This is what the previous fallback violated.
			if actives == 0 {
				t.Fatalf("derived placement has NO active member — %d clusters, all passive", len(hrs))
			}
		})
	}
}

// Sanity-check that the per-cluster names produced match the brief's
// "obs-prod-mgmt-a" example exactly.
func TestFanoutHRs_BriefExampleMapping(t *testing.T) {
	bp := fixtureGrafanaTopology()
	variant := bp.PerTopology[bpv1alpha1.BcpActiveHotStandby]
	hrs, err := FanoutHRs(FanoutInputs{
		RegionFor:    testRegionFor,
		AppName:      "obs-prod",
		AppNamespace: "acme",
		Topology:     bpv1alpha1.BcpActiveHotStandby,
		Variant:      &variant,
		Chart:        "grafana",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	got := []string{hrs[0].GetName(), hrs[1].GetName()}
	want := []string{"obs-prod-mgmt-a", "obs-prod-mgmt-b"}
	for i := range got {
		if got[i] != want[i] {
			t.Fatalf("hr[%d].name = %q, want %q", i, got[i], want[i])
		}
	}
}

// Property: the suffix-hash truncation rule produces names ≤ 63 chars
// for ANY input pair, including absurdly long ones.
func TestHRNameFor_AlwaysUnder63(t *testing.T) {
	for app := 1; app < 200; app += 17 {
		for cluster := 1; cluster < 200; cluster += 23 {
			a := strings.Repeat("a", app)
			c := strings.Repeat("c", cluster)
			got := HRNameFor(a, c)
			if len(got) > HRName63 {
				t.Fatalf("len(%d/%d) = %d > %d for %q",
					app, cluster, len(got), HRName63, got)
			}
		}
	}
}

// Just to keep the fmt import live when nothing uses it (defensive
// — remove if the test grows a real consumer).
var _ = fmt.Sprintf

// #3370 — Flux dependsOn wiring to backing instances.
func TestFanoutHRs_DependsOnStamped(t *testing.T) {
	bp := fixtureGrafanaTopology()
	variant := bp.PerTopology[bpv1alpha1.BcpActiveHotStandby]

	hrs, err := FanoutHRs(FanoutInputs{
		RegionFor:    testRegionFor,
		AppName:      "wiki",
		AppNamespace: "acme",
		Topology:     bpv1alpha1.BcpActiveHotStandby,
		Variant:      &variant,
		Chart:        "bp-wordpress",
		DependsOnFor: func(cluster string) []HRDependsOn {
			return []HRDependsOn{
				// Bootstrap-owned backing instance → its slot HR.
				{Name: "bp-postgres-shared", Namespace: "flux-system"},
				// Controller-managed backing instance → per-cluster HR.
				{Name: HRNameFor("demo-pg", cluster), Namespace: "acme"},
			}
		},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(hrs) != 2 {
		t.Fatalf("expected 2 HRs, got %d", len(hrs))
	}
	for i, hr := range hrs {
		deps, found, _ := nestedSliceHelper(hr.Object, "spec", "dependsOn")
		if !found || len(deps) != 2 {
			t.Fatalf("hr[%d] spec.dependsOn missing or wrong length: found=%v len=%d", i, found, len(deps))
		}
		first := deps[0].(map[string]interface{})
		if first["name"] != "bp-postgres-shared" || first["namespace"] != "flux-system" {
			t.Errorf("hr[%d] dependsOn[0] = %v, want bp-postgres-shared/flux-system", i, first)
		}
		cluster := hr.GetLabels()[LabelCluster]
		second := deps[1].(map[string]interface{})
		if second["name"] != HRNameFor("demo-pg", cluster) {
			t.Errorf("hr[%d] dependsOn[1].name = %v, want per-cluster %q", i, second["name"], HRNameFor("demo-pg", cluster))
		}
	}
}

// #3370 — nil DependsOnFor keeps the legacy byte-identical shape (no
// spec.dependsOn block at all).
func TestFanoutHRs_NoDependsOnFor_OmitsBlock(t *testing.T) {
	bp := fixtureGrafanaTopology()
	variant := bp.PerTopology[bpv1alpha1.BcpSingleton]
	hrs, err := FanoutHRs(FanoutInputs{
		RegionFor:    testRegionFor,
		AppName:      "obs-prod",
		AppNamespace: "acme",
		Topology:     bpv1alpha1.BcpSingleton,
		Variant:      &variant,
		Chart:        "grafana",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if _, found, _ := nestedSliceHelper(hrs[0].Object, "spec", "dependsOn"); found {
		t.Fatalf("spec.dependsOn must be absent when DependsOnFor is nil")
	}
}

// #3370 — empty resolution result omits the block too (no empty array
// noise on the wire).
func TestFanoutHRs_EmptyDependsOn_OmitsBlock(t *testing.T) {
	bp := fixtureGrafanaTopology()
	variant := bp.PerTopology[bpv1alpha1.BcpSingleton]
	hrs, err := FanoutHRs(FanoutInputs{
		RegionFor:    testRegionFor,
		AppName:      "obs-prod",
		AppNamespace: "acme",
		Topology:     bpv1alpha1.BcpSingleton,
		Variant:      &variant,
		Chart:        "grafana",
		DependsOnFor: func(string) []HRDependsOn { return nil },
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if _, found, _ := nestedSliceHelper(hrs[0].Object, "spec", "dependsOn"); found {
		t.Fatalf("spec.dependsOn must be absent when the resolver returns nothing")
	}
}

// nestedSliceHelper mirrors unstructured.NestedSlice without importing
// the helper package twice in this test file.
func nestedSliceHelper(obj map[string]interface{}, fields ...string) ([]interface{}, bool, error) {
	cur := obj
	for i, f := range fields {
		v, ok := cur[f]
		if !ok {
			return nil, false, nil
		}
		if i == len(fields)-1 {
			s, ok := v.([]interface{})
			return s, ok, nil
		}
		next, ok := v.(map[string]interface{})
		if !ok {
			return nil, false, fmt.Errorf("field %q is not a map", f)
		}
		cur = next
	}
	return nil, false, nil
}

// ── #3988 (UAT row 222) — install deadline + remediation ──────────────────
//
// The fan-out renderer is the path a User's (or the Agenity agent's)
// `create_application` lands on. Before #3988 it emitted no `spec.timeout`
// and no `spec.install` block at all, so every per-Org HelmRelease inherited
// helm-controller's 5m timeout and retries=0. Measured on hw296 2026-08-14,
// ns walkthree: `uat-agent-wp-rtz-a` lastDeployed 00:24:21Z → InstallFailed
// 00:29:21Z (exactly 300s) `context deadline exceeded`, then
// `Stalled=True reason=RetriesExceeded "Failed to install after 1
// attempt(s)"` — permanently, with no self-heal. The Org's pre-existing
// platform-installed bp-wordpress-tenant carried the identical error, so the
// defect is in this renderer and not in anything the caller did.

func TestFanoutHRs_StampsTimeoutAndRemediation(t *testing.T) {
	bp := fixtureGrafanaTopology()
	variant := bp.PerTopology[bpv1alpha1.BcpSingleton]
	installRetries := 3
	upgradeRetries := 3
	hrs, err := FanoutHRs(FanoutInputs{
		RegionFor:      testRegionFor,
		AppName:        "obs-prod",
		AppNamespace:   "acme",
		Topology:       bpv1alpha1.BcpSingleton,
		Variant:        &variant,
		Chart:          "grafana",
		TimeoutSeconds: 900,
		InstallRetries: &installRetries,
		UpgradeRetries: &upgradeRetries,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(hrs) != 1 {
		t.Fatalf("singleton should fan out 1 HR; got %d", len(hrs))
	}
	spec, ok := hrs[0].Object["spec"].(map[string]interface{})
	if !ok {
		t.Fatalf("hr has no spec map")
	}

	// spec.timeout — without it Flux uses 5m and bp-wordpress-tenant dies
	// at exactly 300s.
	if got := spec["timeout"]; got != "900s" {
		t.Fatalf("spec.timeout = %v, want \"900s\" — an unset timeout is "+
			"helm-controller's 5m default, which is the #3988 wound", got)
	}

	// install/upgrade remediation.retries — without it Flux stalls the
	// release permanently on the FIRST failure.
	for _, action := range []string{"install", "upgrade"} {
		block, ok := spec[action].(map[string]interface{})
		if !ok {
			t.Fatalf("spec.%s absent — retries default to 0 and the first "+
				"failed %s stalls the release forever (RetriesExceeded)", action, action)
		}
		rem, ok := block["remediation"].(map[string]interface{})
		if !ok {
			t.Fatalf("spec.%s.remediation absent", action)
		}
		// int64 specifically: `unstructured` DeepCopy panics on a bare int,
		// so a renderer that stamped `int` would pass a loose assertion here
		// and then panic at upsert time against a live cluster.
		got, ok := rem["retries"].(int64)
		if !ok {
			t.Fatalf("spec.%s.remediation.retries is %T, want int64 — "+
				"unstructured.DeepCopy panics on a bare int", action, rem["retries"])
		}
		if got != 3 {
			t.Fatalf("spec.%s.remediation.retries = %d, want 3", action, got)
		}
	}
}

// #4246 disableWait was honoured only by the legacy per-region generator,
// which `fanoutOwnsInstall` suppresses — so on the fan-out path a Blueprint
// declaring it (bp-agenity does, live on hw296) had it silently dropped.
func TestFanoutHRs_DisableWaitStampedOnBothActions(t *testing.T) {
	bp := fixtureGrafanaTopology()
	variant := bp.PerTopology[bpv1alpha1.BcpSingleton]
	hrs, err := FanoutHRs(FanoutInputs{
		RegionFor:    testRegionFor,
		AppName:      "obs-prod",
		AppNamespace: "acme",
		Topology:     bpv1alpha1.BcpSingleton,
		Variant:      &variant,
		Chart:        "grafana",
		DisableWait:  true,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	spec := hrs[0].Object["spec"].(map[string]interface{})
	for _, action := range []string{"install", "upgrade"} {
		block, ok := spec[action].(map[string]interface{})
		if !ok {
			t.Fatalf("spec.%s absent — DisableWait was dropped", action)
		}
		if block["disableWait"] != true {
			t.Fatalf("spec.%s.disableWait = %v, want true", action, block["disableWait"])
		}
	}
}

// CONTROL — a caller that passes none of the #3988 knobs must get none of
// the #3988 blocks. Without this, the two assertions above
// could be satisfied by a renderer that unconditionally stamps the blocks,
// which would silently change every other caller's output.
func TestFanoutHRs_NoTimeoutKnobs_OmitsBlocksEntirely(t *testing.T) {
	bp := fixtureGrafanaTopology()
	variant := bp.PerTopology[bpv1alpha1.BcpSingleton]
	hrs, err := FanoutHRs(FanoutInputs{
		RegionFor:    testRegionFor,
		AppName:      "obs-prod",
		AppNamespace: "acme",
		Topology:     bpv1alpha1.BcpSingleton,
		Variant:      &variant,
		Chart:        "grafana",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	spec := hrs[0].Object["spec"].(map[string]interface{})
	for _, field := range []string{"timeout", "install", "upgrade"} {
		if _, present := spec[field]; present {
			t.Fatalf("spec.%s stamped with no knob set: %v", field, spec[field])
		}
	}
}

// ── SVC-140 (ADR-0020) — every Application HelmRelease runs its function test ──
//
// The kit slots' stanza (clusters/_template/bootstrap-kit): the HelmRelease carries exactly
// `spec.test: {enable: true, ignoreFailures: true}`. The fan-out is the one
// place the application controller builds a HelmRelease, so the stanza must
// be on EVERY leg it renders — active, passive and singleton, pivoted or not,
// with or without the #3988 knobs — and must survive into the region file
// that the region's Flux applies.
func TestFanoutHRs_SVC140_EveryHRCarriesTheTestStanza(t *testing.T) {
	// The expected value is the kit slots' literal, not a render.
	want := map[string]interface{}{"enable": true, "ignoreFailures": true}

	bp := fixtureGrafanaTopology()
	singleton := bp.PerTopology[bpv1alpha1.BcpSingleton]
	hotStandby := bp.PerTopology[bpv1alpha1.BcpActiveHotStandby]
	activeActive := bpv1alpha1.TopologyVariant{
		Placement: &bpv1alpha1.PlacementSpec{
			Clusters: []string{"dmz-A", "dmz-B", "dmz-C"},
			Roles:    map[string]string{"dmz-A": "active", "dmz-B": "active", "dmz-C": "active"},
		},
	}
	retries := 3
	cases := []struct {
		name      string
		in        FanoutInputs
		wantRoles []string
	}{
		{
			name: "singleton, no optional input",
			in: FanoutInputs{
				RegionFor: testRegionFor, AppName: "obs-prod", AppNamespace: "acme",
				Topology: bpv1alpha1.BcpSingleton, Variant: &singleton, Chart: "grafana",
			},
			wantRoles: []string{RoleSingleton},
		},
		{
			name: "active-hot-standby, pivoted, every #3988 knob set",
			in: FanoutInputs{
				RegionFor: testRegionFor, AppName: "obs-prod", AppNamespace: "acme",
				Topology: bpv1alpha1.BcpActiveHotStandby, Variant: &hotStandby, Chart: "grafana",
				KubeConfigSecretFor: func(cluster string) (string, string) { return "vc-" + cluster, "" },
				TimeoutSeconds:      900, InstallRetries: &retries, UpgradeRetries: &retries, DisableWait: true,
			},
			wantRoles: []string{RoleActive, RolePassive},
		},
		{
			name: "active-active, three regions",
			in: FanoutInputs{
				RegionFor: testRegionFor, AppName: "kafka-bus", AppNamespace: "acme",
				Topology: bpv1alpha1.BcpActiveActive, Variant: &activeActive, Chart: "strimzi",
			},
			wantRoles: []string{RoleActive, RoleActive, RoleActive},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hrs, err := FanoutHRs(tc.in)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(hrs) != len(tc.wantRoles) {
				t.Fatalf("fan-out rendered %d HRs, want %d", len(hrs), len(tc.wantRoles))
			}
			for i, hr := range hrs {
				if got := hr.GetLabels()[LabelRole]; got != tc.wantRoles[i] {
					t.Fatalf("hr[%d].role = %q, want %q", i, got, tc.wantRoles[i])
				}
				// DeepCopy is what the dynamic client does on upsert; it
				// panics on a value type unstructured does not accept.
				spec, _ := hr.DeepCopy().Object["spec"].(map[string]interface{})
				if got := spec["test"]; !reflect.DeepEqual(got, want) {
					t.Fatalf("hr[%d] %s: spec.test = %#v, want %#v", i, hr.GetName(), got, want)
				}
			}

			// The region file is what each region's Flux applies.
			files, err := RegionFiles(hrs)
			if err != nil {
				t.Fatalf("RegionFiles: %v", err)
			}
			if len(files) != len(hrs) {
				t.Fatalf("region files = %d, want one per HR (%d)", len(files), len(hrs))
			}
			for region, b := range files {
				objs, err := ParseRegionFile(b)
				if err != nil {
					t.Fatalf("%s: %v", region, err)
				}
				if len(objs) != 1 {
					t.Fatalf("%s: region file holds %d objects, want 1", region, len(objs))
				}
				got, found, err := unstructured.NestedMap(objs[0].Object, "spec", "test")
				if err != nil || !found || !reflect.DeepEqual(got, want) {
					t.Fatalf("%s: region file spec.test = %#v (found=%v err=%v), want %#v", region, got, found, err, want)
				}
			}
		})
	}
}

// NET-227 — the name of a FIRST install. The names below are written as
// literals, not derived from the code under test: a region given in the bare
// form (the form of the Blueprint data since NET-227) and in the old form
// `rtz-<x>` names `<app>-rtz-<x>`, on the short path and on the
// truncate-and-hash path alike; an identifier stored with another retired
// prefix keeps its own name. HRNameFor knows no Blueprint.
func TestHRNameFor_FirstInstallNames(t *testing.T) {
	for _, c := range []struct{ app, old, bare, want string }{
		{"demo-pg", "rtz-A", "A", "demo-pg-rtz-a"},
		{"demo-pg", "rtz-B", "B", "demo-pg-rtz-b"},
		{"agenity", "rtz-A", "A", "agenity-rtz-a"},
		{"newapi", "rtz-A", "A", "newapi-rtz-a"},
		// over 63 characters: the hashed name pinned by the policy suite
		{seedCleanupLongApp, "rtz-A", "A", "marketing-site-of-the-acme-trading-company-in-muscat-oman-7a7c1"},
	} {
		if got := HRNameFor(c.app, c.old); got != c.want {
			t.Errorf("HRNameFor(%q, %q) = %q, want %q", c.app, c.old, got, c.want)
		}
		if got := HRNameFor(c.app, c.bare); got != c.want {
			t.Errorf("HRNameFor(%q, %q) = %q, want %q", c.app, c.bare, got, c.want)
		}
	}
	for _, c := range []struct {
		r    clusterregistry.Region
		want string
	}{{clusterregistry.RegionA, "demo-pg-rtz-a"}, {clusterregistry.RegionB, "demo-pg-rtz-b"}} {
		id := clusterregistry.ClusterID{Region: c.r}.String()
		if got := HRNameFor("demo-pg", id); got != c.want {
			t.Errorf("HRNameFor(demo-pg, %q) = %q, want %q", id, got, c.want)
		}
	}
	for _, c := range []struct{ cluster, want string }{{"mgmt-B", "obs-prod-mgmt-b"}, {"dmz-A", "obs-prod-dmz-a"}, {"x", "obs-prod-x"}} {
		if got := HRNameFor("obs-prod", c.cluster); got != c.want {
			t.Errorf("HRNameFor(obs-prod, %q) = %q, want %q", c.cluster, got, c.want)
		}
	}
	// catalyst-api asks releasename.All whether a new Application would take
	// a sibling's release: every name the fan-out gives is in it.
	for _, app := range []string{"obs-prod", seedCleanupLongApp} {
		all := releasename.All(app)
		for _, cluster := range []string{"A", "B", "Z", "rtz-A", "mgmt-B", "dmz-Z"} {
			if got := HRNameFor(app, cluster); !slices.Contains(all, got) {
				t.Errorf("releasename.All(%q) lacks %q", app, got)
			}
		}
		if all[0] != app || len(all) != 1+3*26 {
			t.Errorf("releasename.All(%q): %d names, the first %q; want 79, first the Application's own", app, len(all), all[0])
		}
	}
}

// NET-227 — a release keeps the name it HAS. FanoutInputs.Existing holds the
// names the Application recorded per region; the fan-out keeps a recorded
// name of THIS Application in THIS cluster's letter (`<app>-(rtz|mgmt|dmz)-
// <letter>`, short or hashed), and only a first install gets `<app>-rtz-<x>`.
// The dependsOn edge keeps the consumer's token (HRNameFor of the backing).
func TestFanoutHRs_ExistingReleaseKeepsItsName(t *testing.T) {
	regionFor := func(cluster string) string {
		k, ok := clusterregistry.Position(cluster)
		if !ok || k > 1 {
			return ""
		}
		return []string{testRegionA, testRegionB}[k]
	}
	long := seedCleanupLongApp
	longMgmtA := HRNameFor(long, "mgmt-A")
	if len(longMgmtA) != HRName63 || longMgmtA == HRNameFor(long, "A") {
		t.Fatalf("fixture: %q must be a hashed name other than the first-install name", longMgmtA)
	}
	for _, c := range []struct {
		why      string
		app      string
		clusters []string
		existing map[string][]string
		want     []string
	}{
		{"first install: nothing recorded", "newapi", []string{"A", "B"}, nil,
			[]string{"newapi-rtz-a", "newapi-rtz-b"}},
		{"a recorded mgmt- name is kept in each region", "newapi", []string{"A", "B"},
			map[string][]string{testRegionA: {"newapi-mgmt-a"}, testRegionB: {"newapi-mgmt-b"}},
			[]string{"newapi-mgmt-a", "newapi-mgmt-b"}},
		{"a region with no recorded release is a first install", "newapi", []string{"A", "B"},
			map[string][]string{testRegionA: {"newapi-mgmt-a"}},
			[]string{"newapi-mgmt-a", "newapi-rtz-b"}},
		{"rule (i): several recorded tiers of one region keep the rtz- one", "cilium", []string{"A", "B"},
			map[string][]string{testRegionA: {"cilium-mgmt-a", "cilium-dmz-a", "cilium-rtz-a"}, testRegionB: {"cilium-dmz-b", "cilium-mgmt-b", "cilium-rtz-b"}},
			[]string{"cilium-rtz-a", "cilium-rtz-b"}},
		{"rule (i) without an rtz- name: mgmt- before dmz-", "cilium", []string{"A"},
			map[string][]string{testRegionA: {"cilium-dmz-a", "cilium-mgmt-a"}},
			[]string{"cilium-mgmt-a"}},
		{"rule (ii): another Application's name is not kept", "newapi", []string{"A"},
			map[string][]string{testRegionA: {"newapi2-mgmt-a", "other-mgmt-a"}},
			[]string{"newapi-rtz-a"}},
		{"rule (ii): another letter is not kept", "newapi", []string{"A", "B"},
			map[string][]string{testRegionA: {"newapi-mgmt-b"}, testRegionB: {"newapi-mgmt-a"}},
			[]string{"newapi-rtz-a", "newapi-rtz-b"}},
		{"rule (ii): an arbitrary name is not kept", "newapi", []string{"A"},
			map[string][]string{testRegionA: {"newapi", "newapi-a", "newapi-x-a", "newapi-mgmt-a-1"}},
			[]string{"newapi-rtz-a"}},
		{"rule (ii): a name recorded for the other region is not kept", "newapi", []string{"A"},
			map[string][]string{testRegionB: {"newapi-mgmt-a"}},
			[]string{"newapi-rtz-a"}},
		{"a hashed recorded name is kept", long, []string{"A"},
			map[string][]string{testRegionA: {longMgmtA}},
			[]string{longMgmtA}},
		{"an old-form list keeps each own name, never one name twice", "cilium", []string{"mgmt-A", "dmz-A", "rtz-A"},
			map[string][]string{testRegionA: {"cilium-mgmt-a", "cilium-dmz-a", "cilium-rtz-a"}},
			[]string{"cilium-mgmt-a", "cilium-dmz-a", "cilium-rtz-a"}},
		{"an old-form list with one recorded name gives it to its own cluster only", "cilium", []string{"rtz-A", "mgmt-A"},
			map[string][]string{testRegionA: {"cilium-mgmt-a"}},
			[]string{"cilium-rtz-a", "cilium-mgmt-a"}},
	} {
		roles := map[string]string{}
		for i, cl := range c.clusters {
			roles[cl] = RolePassive
			if i == 0 {
				roles[cl] = RoleActive
			}
		}
		hrs, err := FanoutHRs(FanoutInputs{
			RegionFor:    regionFor,
			AppName:      c.app,
			AppNamespace: "acme",
			Topology:     bpv1alpha1.BcpActiveHotStandby,
			Variant:      &bpv1alpha1.TopologyVariant{Placement: &bpv1alpha1.PlacementSpec{Clusters: c.clusters, Roles: roles}},
			Chart:        "chart",
			Existing:     c.existing,
			DependsOnFor: func(cluster string) []HRDependsOn {
				return []HRDependsOn{{Name: HRNameFor("shared-pg", cluster), Namespace: "acme"}}
			},
		})
		if err != nil {
			t.Fatalf("%s: FanoutHRs: %v", c.why, err)
		}
		if len(hrs) != len(c.want) {
			t.Fatalf("%s: %d releases, want %d", c.why, len(hrs), len(c.want))
		}
		for i, w := range c.want {
			if got := hrs[i].GetName(); got != w {
				t.Errorf("%s: release of %s = %q, want %q", c.why, c.clusters[i], got, w)
			}
			deps, _, _ := unstructured.NestedSlice(hrs[i].Object, "spec", "dependsOn")
			if len(deps) != 1 || deps[0].(map[string]interface{})["name"] != HRNameFor("shared-pg", c.clusters[i]) {
				t.Errorf("%s: dependsOn of %s = %v, want the consumer's token %q", c.why, c.clusters[i], deps, HRNameFor("shared-pg", c.clusters[i]))
			}
		}
	}
}
