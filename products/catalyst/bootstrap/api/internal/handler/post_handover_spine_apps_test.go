// Unit tests of the platform's own Applications as this API renders them: the
// shape of an entry, the values taken from the Sovereign's record, and one
// entry per member of the roster whose HelmRelease is present. The commit of
// an entry is tested in internal/intent.
package handler

import (
	"regexp"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

func newSpineTestDeployment() *Deployment {
	return &Deployment{
		ID: "dep-spine-1",
		Request: provisioner.Request{
			SovereignFQDN: "t99.omani.works",
			Region:        "me-east-215",
			Regions: []provisioner.RegionSpec{
				{CloudRegion: "me-east-215"},
				{CloudRegion: "eu-west-101"},
			},
		},
	}
}

// TestRenderSpineApplicationCR_ContractShape asserts the produced CR carries
// exactly the fields the application-controller's parseSpec requires
// (environmentRef, organizationRef, blueprintRef.{name,version}, regions[],
// placement) AND the adopt-not-roll labels. On a MULTI-region deployment the
// stamped placement is the Blueprint's topology.defaults.multi-region (here
// active-passive for openbao) — load-bearing so buildContinuumPlan resolves a
// primary+standby plan and mints the Continuum CR (Seam 3).
func TestRenderSpineApplicationCR_ContractShape(t *testing.T) {
	sc := spineComponent{Chart: "openbao", HRName: "bp-openbao", BlueprintName: "bp-openbao", BlueprintVersion: "1.2.25", MultiRegionMode: "active-passive"}
	owner := map[string]string{
		"catalyst.openova.io/organization": "t99.omani.works",
		"catalyst.openova.io/environment":  "t99-omani-works-cp",
	}
	cr := renderSpineApplicationCR(sc, "t99-omani-works-cp", "t99-omani-works", []string{"me-east-215", "eu-west-101"}, owner, "")

	// #6849 — the CR name must NOT carry the Spine portfolio prefix. This
	// assertion caught the rename when it landed, which is the point of
	// pinning the name here; keep it pinned to the new one.
	if got := cr.GetName(); got != "platform-openbao" {
		t.Fatalf("name = %q, want platform-openbao", got)
	}
	if strings.HasPrefix(cr.GetName(), "spine-") {
		t.Fatalf("name %q uses the Spine network-product portfolio name for a platform component (#6849)", cr.GetName())
	}
	if got := cr.GetNamespace(); got != spineApplicationNamespace {
		t.Fatalf("namespace = %q, want %q", got, spineApplicationNamespace)
	}
	if cr.GetAPIVersion() != ApplicationGVR().Group+"/"+ApplicationGVR().Version || cr.GetKind() != "Application" {
		t.Fatalf("apiVersion/kind = %q/%q", cr.GetAPIVersion(), cr.GetKind())
	}

	// parseSpec-required fields.
	env, _, _ := unstructured.NestedString(cr.Object, "spec", "environmentRef")
	if env != "t99-omani-works-cp" {
		t.Fatalf("spec.environmentRef = %q", env)
	}
	org, _, _ := unstructured.NestedString(cr.Object, "spec", "organizationRef")
	if org != "t99-omani-works" {
		t.Fatalf("spec.organizationRef = %q, want t99-omani-works", org)
	}
	bpName, _, _ := unstructured.NestedString(cr.Object, "spec", "blueprintRef", "name")
	bpVer, _, _ := unstructured.NestedString(cr.Object, "spec", "blueprintRef", "version")
	if bpName != "bp-openbao" || bpVer != "1.2.25" {
		t.Fatalf("spec.blueprintRef = %q@%q", bpName, bpVer)
	}
	rgs, _, _ := unstructured.NestedStringSlice(cr.Object, "spec", "regions")
	if len(rgs) != 2 || rgs[0] != "me-east-215" || rgs[1] != "eu-west-101" {
		t.Fatalf("spec.regions = %v", rgs)
	}

	// spec.placement is stamped EXPLICITLY (multi-region → the Blueprint's
	// active-passive default) so placement.Resolve emits a primary+standby
	// plan and buildContinuumPlan mints the Continuum CR (the consumer half).
	// #3969 — stamped as the ONE stored shape, the object `{mode}`.
	pl, found, _ := unstructured.NestedString(cr.Object, "spec", "placement", "mode")
	if !found {
		t.Fatalf("spec.placement.mode must be stamped explicitly; it was omitted (spec.placement=%v)",
			cr.Object["spec"].(map[string]interface{})["placement"])
	}
	if pl != "active-passive" {
		t.Fatalf("spec.placement.mode = %q, want active-passive (multi-region openbao default)", pl)
	}

	// #4416 — ADOPT, never roll (Invariant #3): the CR is bootstrap-owned +
	// names the existing bootstrap HelmRelease so the application-controller
	// takes its adoption path (observe the healthy HR's Ready condition) and
	// NEVER renders a duplicate fan-out HelmRelease.
	boot, found, _ := unstructured.NestedBool(cr.Object, "spec", "bootstrap")
	if !found || !boot {
		t.Fatalf("spec.bootstrap must be true so the controller ADOPTS the existing spine HR (no duplicate render); got found=%v boot=%v", found, boot)
	}
	hrName, _, _ := unstructured.NestedString(cr.Object, "spec", "helmRelease", "name")
	hrNS, _, _ := unstructured.NestedString(cr.Object, "spec", "helmRelease", "namespace")
	if hrName != "bp-openbao" {
		t.Fatalf("spec.helmRelease.name = %q, want bp-openbao", hrName)
	}
	if hrNS != "flux-system" {
		t.Fatalf("spec.helmRelease.namespace = %q, want flux-system", hrNS)
	}

	// Adopt-not-roll contract (Invariant #3): the CR names the EXISTING
	// HelmRelease it enrolls + is marked spine.
	lbls := cr.GetLabels()
	if lbls["catalyst.openova.io/spine"] != "true" {
		t.Fatalf("missing spine marker label: %v", lbls)
	}
	if lbls["catalyst.openova.io/adopts-helmrelease"] != "bp-openbao" {
		t.Fatalf("adopts-helmrelease = %q, want bp-openbao", lbls["catalyst.openova.io/adopts-helmrelease"])
	}
	if lbls["catalyst.openova.io/blueprint"] != "bp-openbao" || lbls["catalyst.openova.io/blueprint-version"] != "1.2.25" {
		t.Fatalf("blueprint labels = %v", lbls)
	}
	// Owner labels mirrored through; org label pinned to the control-plane slug.
	if lbls["catalyst.openova.io/organization"] != "t99-omani-works" {
		t.Fatalf("organization label = %q, want control-plane slug t99-omani-works", lbls["catalyst.openova.io/organization"])
	}
}

// TestRenderSpineApplicationCR_StampsRequiredConfig proves the producer stamps
// the minimal spec.PARAMETERS a Blueprint's configSchema requires (#4402/#4416).
// The live bp-keycloak configSchema is `required: [realmName]`, so a
// spine-keycloak CR with no parameters Fails validation in the
// application-controller (`missing properties: 'realmName'`) BEFORE it can reach
// the Continuum producer. The controller validates `spec.parameters` (the CRD +
// REST install + parseSpec all use that key) — the prior `spec.config` key was
// never read, which is why spine-keycloak Failed despite carrying the value. A
// component whose roster row carries no Config stamps no spec.parameters.
func TestRenderSpineApplicationCR_StampsRequiredConfig(t *testing.T) {
	owner := map[string]string{}

	// keycloak roster row carries Config{realmName} → spec.parameters.realmName set.
	kc := spineComponent{Chart: "keycloak", HRName: "bp-keycloak", BlueprintName: "bp-keycloak", BlueprintVersion: "1.0.0", MultiRegionMode: "active-hot-standby", Config: map[string]interface{}{"realmName": "sovereign"}}
	cr := renderSpineApplicationCR(kc, "t99-omani-works-cp", "t99-omani-works", []string{"me-east-215", "eu-west-101"}, owner, "")
	realm, found, _ := unstructured.NestedString(cr.Object, "spec", "parameters", "realmName")
	if !found {
		t.Fatalf("spec.parameters.realmName must be stamped for the keycloak spine (configSchema required: [realmName]); it was omitted")
	}
	if realm != "sovereign" {
		t.Fatalf("spec.parameters.realmName = %q, want sovereign", realm)
	}
	// Regression pin: the config must NOT land under the never-read spec.config key.
	if _, badFound, _ := unstructured.NestedMap(cr.Object, "spec", "config"); badFound {
		t.Fatalf("spec.config must NOT be set — the controller reads spec.parameters, never spec.config (the #4416 bug)")
	}

	// openbao roster row has no Config → no spec.parameters at all (Blueprint
	// declares no required config; stamping an empty map would be noise).
	ob := spineComponent{Chart: "openbao", HRName: "bp-openbao", BlueprintName: "bp-openbao", BlueprintVersion: "1.2.25", MultiRegionMode: "active-passive"}
	crOB := renderSpineApplicationCR(ob, "t99-omani-works-cp", "t99-omani-works", []string{"me-east-215", "eu-west-101"}, owner, "")
	if _, found, _ := unstructured.NestedMap(crOB.Object, "spec", "parameters"); found {
		t.Fatalf("spec.parameters must be absent for a component with no required config (openbao)")
	}

	// The live keycloak roster row carries the realmName config (regression pin).
	for _, sc := range drCapableSpine {
		if sc.Chart == "keycloak" {
			if sc.Config["realmName"] != "sovereign" {
				t.Fatalf("drCapableSpine keycloak Config.realmName = %v, want sovereign", sc.Config["realmName"])
			}
		}
	}
}

// TestSpinePlacementMode_SingleVsMultiRegion proves the producer stamps
// singleton on a single-region Sovereign and the Blueprint's multi-region
// default on a ≥2-region one — the exact gate buildContinuumPlan reads.
func TestSpinePlacementMode_SingleVsMultiRegion(t *testing.T) {
	sc := spineComponent{Chart: "gitea", MultiRegionMode: "active-hot-standby"}
	if got := spinePlacementMode(sc, 1); got != "singleton" {
		t.Fatalf("single-region placement = %q, want singleton", got)
	}
	if got := spinePlacementMode(sc, 2); got != "active-hot-standby" {
		t.Fatalf("multi-region placement = %q, want active-hot-standby", got)
	}
	// Defensive: a roster row with no MultiRegionMode never stamps an
	// unrenderable mode even when multi-region.
	bare := spineComponent{Chart: "x"}
	if got := spinePlacementMode(bare, 3); got != "singleton" {
		t.Fatalf("bare multi-region placement = %q, want singleton fallback", got)
	}
}

// TestSpineEnvRegionCode_CRDPatternValid proves the derived region code
// satisfies the Environment CRD pattern `^[a-z]{3}[a-z0-9]?$` for the real
// cloud-region shapes the spine env carries.
func TestSpineEnvRegionCode_CRDPatternValid(t *testing.T) {
	re := regexp.MustCompile(`^[a-z]{3}[a-z0-9]?$`)
	cases := map[string]string{
		"me-east-215-a": "meea", // m,e,e + first trailing letter 'a'
		"eu-west-101":   "euwe", // e,u,w + 'e' from "west"
		"fsn1":          "fsn1", // 3 letters + trailing digit (pattern-valid)
		"hel1":          "hel1",
		"":              "reg", // no letters → fallback
		"12":            "reg", // no 3 letters → fallback
	}
	for in, want := range cases {
		got := spineEnvRegionCode(in)
		if got != want {
			t.Errorf("spineEnvRegionCode(%q) = %q, want %q", in, got, want)
		}
		if !re.MatchString(got) {
			t.Errorf("spineEnvRegionCode(%q) = %q does NOT match CRD region pattern", in, got)
		}
	}
}

// TestSpineEnvProvider_FoldsToEnum proves the provider of a region triple is
// the one its own record names, folded to lower case, else the Sovereign's
// provider pack (CLOUD_PROVIDER); with neither, or with a name the CRD
// pattern refuses, there is no triple and no cloud is chosen in its place.
func TestSpineEnvProvider_FoldsToEnum(t *testing.T) {
	for _, c := range []struct {
		region, sovereign, want string
		ok                      bool
	}{
		{"Hetzner", "", "hetzner", true},
		{"oci", "hetzner", "oci", true},
		{"", " OCI ", "oci", true},
		{"", "", "", false},
		{"not a pack", "hetzner", "", false},
		{"", "x", "", false},
	} {
		r, err := spineEnvRegionObject(provisioner.RegionSpec{Provider: c.region, CloudRegion: "fra1"}, c.sovereign)
		got, _ := r["provider"].(string)
		if got != c.want || (err == nil) != c.ok || (err == nil && r["region"] != "fra1") {
			t.Errorf("spineEnvRegionObject(provider %q, CLOUD_PROVIDER %q) = %v, %v; want provider %q, ok %v", c.region, c.sovereign, r, err, c.want, c.ok)
		}
	}
}

func TestSpineEnvironmentRef_SluggedRFC1123(t *testing.T) {
	dep := newSpineTestDeployment()
	got := spineEnvironmentRef(dep)
	// sanitizeEnvironmentRef lowercases + replaces dots with hyphens; the
	// FQDN t99.omani.works → t99-omani-works, plus the -cp suffix.
	if got != "t99-omani-works-cp" {
		t.Fatalf("spineEnvironmentRef = %q, want t99-omani-works-cp", got)
	}
}

func TestSpineRegions_PrefersRegionsThenSingle(t *testing.T) {
	dep := newSpineTestDeployment()
	got := spineRegions(dep)
	if len(got) != 2 || got[0] != "me-east-215" || got[1] != "eu-west-101" {
		t.Fatalf("spineRegions(multi) = %v", got)
	}

	// Single-region fallback.
	single := &Deployment{ID: "x", Request: provisioner.Request{Region: "me-east-215"}}
	if g := spineRegions(single); len(g) != 1 || g[0] != "me-east-215" {
		t.Fatalf("spineRegions(single) = %v", g)
	}

	// No regions at all → empty (producer skips).
	none := &Deployment{ID: "x", Request: provisioner.Request{}}
	if g := spineRegions(none); len(g) != 0 {
		t.Fatalf("spineRegions(none) = %v, want empty", g)
	}
}

// TestPlatformApplicationsOnlyForAPresentRelease: one entry per roster member
// whose HelmRelease is present, with the label that adopts it and no owner
// reference; an absent one is never invented, and a HelmRelease outside the
// roster gives none.
func TestPlatformApplicationsOnlyForAPresentRelease(t *testing.T) {
	for k, v := range map[string]string{
		"SOVEREIGN_FQDN":           "t99.omani.works",
		"SOVEREIGN_REGIONS_JSON":   `[{"provider":"huawei","cloudRegion":"me-east-215-a"}]`,
		"SOVEREIGN_PRIMARY_REGION": "",
		"SOVEREIGN_REPLICA_REGION": "",
	} {
		t.Setenv(k, v)
	}
	apps, err := PlatformApplications(map[string]bool{"bp-openbao": true, "bp-gitea": true, "bp-velero": true})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, a := range apps {
		got[a.GetName()] = a.GetLabels()["catalyst.openova.io/adopts-helmrelease"]
		if len(a.GetOwnerReferences()) != 0 {
			t.Errorf("%s has owner references %v; want none", a.GetName(), a.GetOwnerReferences())
		}
	}
	if len(got) != 2 || got["platform-openbao"] != "bp-openbao" || got["platform-gitea"] != "bp-gitea" {
		t.Fatalf("entries %v; want platform-openbao and platform-gitea only", got)
	}
	t.Setenv("SOVEREIGN_FQDN", "")
	if apps, err := PlatformApplications(map[string]bool{"bp-gitea": true}); err == nil || apps != nil {
		t.Fatalf("without SOVEREIGN_FQDN: %v %v; want an error and no entry", apps, err)
	}
}

// TestSpineControlPlaneObjects_OrgAndMultiRegionEnv proves the control-plane
// objects the application-controller hard-requires: the control-plane
// Organization (existence check) + the control-plane Environment whose
// len(spec.regions) == the deployment's real region count (so the controller
// resolves MULTI-region topology → active-passive → a Continuum CR is
// minted), neither with an owner reference (ADR-0039 E5).
func TestSpineControlPlaneObjects_OrgAndMultiRegionEnv(t *testing.T) {
	dep := newSpineTestDeployment() // 2 regions
	dep.Request.Regions[0].Provider = "huawei"
	dep.Request.Regions[1].Provider = "huawei"

	orgRef := spineOrganizationSlug(dep)
	envRef := spineEnvironmentRef(dep)
	org := spineOrganization(dep, orgRef)
	env, err := spineEnvironment(dep, envRef, orgRef, spineRegions(dep), "")
	if err != nil {
		t.Fatal(err)
	}

	// Organization: the platform-scope marker + the slug the Environment
	// references (so fetchOrganization passes).
	if org.GetKind() != "Organization" || org.GetName() != "t99-omani-works" || len(org.GetOwnerReferences()) != 0 {
		t.Fatalf("Organization %s/%s owners %v; want Organization/t99-omani-works without owner", org.GetKind(), org.GetName(), org.GetOwnerReferences())
	}
	if slug, _, _ := unstructured.NestedString(org.Object, "spec", "slug"); slug != "t99-omani-works" {
		t.Fatalf("Organization spec.slug = %q, want t99-omani-works", slug)
	}
	if org.GetLabels()["openova.io/scope"] != "platform" {
		t.Fatalf("Organization missing platform-scope label: %v", org.GetLabels())
	}
	// #4402 — spec.tier/billingMode/kind MUST be CRD-valid enum values, else
	// the apiserver rejects the Organization (tier∈{org,corporate},
	// billingMode∈{real,chargeback,showback}, kind∈{customer,internal}). An
	// earlier draft stamped tier:"platform"/billingMode:"free" — both rejected
	// live → the control-plane Org never landed → the spine wedged with no
	// Continuum. Pin the valid values so the regression can't return.
	if tier, _, _ := unstructured.NestedString(org.Object, "spec", "tier"); tier != "org" {
		t.Fatalf("Organization spec.tier = %q, want CRD-valid %q", tier, "org")
	}
	if bm, _, _ := unstructured.NestedString(org.Object, "spec", "billingMode"); bm != "showback" {
		t.Fatalf("Organization spec.billingMode = %q, want CRD-valid %q", bm, "showback")
	}
	if kind, _, _ := unstructured.NestedString(org.Object, "spec", "kind"); kind != "internal" {
		t.Fatalf("Organization spec.kind = %q, want CRD-valid %q", kind, "internal")
	}

	// Environment: references the org, and carries the REAL region count (2)
	// so ResolveTopology picks defaults.multi-region.
	if env.GetKind() != "Environment" || env.GetName() != "t99-omani-works-cp" || len(env.GetOwnerReferences()) != 0 {
		t.Fatalf("Environment %s/%s owners %v; want Environment/t99-omani-works-cp without owner", env.GetKind(), env.GetName(), env.GetOwnerReferences())
	}
	if ref, _, _ := unstructured.NestedString(env.Object, "spec", "organizationRef"); ref != "t99-omani-works" {
		t.Fatalf("Environment spec.organizationRef = %q, want t99-omani-works", ref)
	}
	envRegions, _, _ := unstructured.NestedSlice(env.Object, "spec", "regions")
	if len(envRegions) != 2 {
		t.Fatalf("Environment spec.regions count = %d, want 2 (drives multi-region topology)", len(envRegions))
	}
	if pl, _, _ := unstructured.NestedString(env.Object, "spec", "placement"); pl != "multi-region" {
		t.Fatalf("Environment spec.placement = %q, want multi-region", pl)
	}
	// Each region triple carries the provider of its own record and is
	// CRD-schema-valid (provider pack name + region pattern).
	re := regexp.MustCompile(`^[a-z]{3}[a-z0-9]?$`)
	for i, r := range envRegions {
		m := r.(map[string]interface{})
		if p, _ := m["provider"].(string); p != "huawei" {
			t.Fatalf("region[%d] provider %q; want huawei, the provider of its record", i, m["provider"])
		}
		if !re.MatchString(m["region"].(string)) {
			t.Fatalf("region[%d] region %q does not match CRD pattern", i, m["region"])
		}
	}
}

// newSpineAdjacentRegionDeployment builds a 2-region deployment whose cloud
// regions are ADJACENT (me-east-215-a / me-east-215-b) — the exact shape that
// pre-#5476 collapsed to a single "meea" region code twice, so the -cp
// Environment carried two IDENTICAL region triples (issue Part 2).
func newSpineAdjacentRegionDeployment() *Deployment {
	return &Deployment{
		ID: "dep-spine-adj",
		Request: provisioner.Request{
			SovereignFQDN: "hw291.omantel.biz",
			Regions: []provisioner.RegionSpec{
				{Provider: "huawei", CloudRegion: "me-east-215-a"},
				{Provider: "huawei", CloudRegion: "me-east-215-b"},
			},
		},
	}
}

// TestSpineEnvRegionCode_AdjacentRegionsCollide documents the raw producer
// defect: spineEnvRegionCode derives its code from the first three letters +
// the first trailing alnum, which never reaches the -a/-b discriminator, so
// two adjacent cloud regions collapse to the SAME base code. The Environment
// render MUST de-dupe this (asserted separately below).
func TestSpineEnvRegionCode_AdjacentRegionsCollide(t *testing.T) {
	a := spineEnvRegionCode("me-east-215-a")
	b := spineEnvRegionCode("me-east-215-b")
	if a != b {
		t.Fatalf("expected the raw region-code deriver to collide on adjacent regions "+
			"(this is the #5476 root cause); got %q and %q", a, b)
	}
	if a != "meea" {
		t.Fatalf("spineEnvRegionCode(me-east-215-a) = %q, want meea", a)
	}
}

// TestSpineEnvironment_DistinctRegionCodes is the region-dedup contract,
// exercised BOTH directions (#5476, issue Part 2).
//
//   - Direction 1 (fails pre-fix): a 2-region Sovereign whose cloud regions
//     collapse to the same base code (me-east-215-a / me-east-215-b → "meea")
//     must carry TWO DISTINCT, CRD-pattern-valid region codes on the -cp
//     Environment. Pre-fix wrote "meea" twice; the assertion below fails then.
//   - Direction 2 (no-op): a 2-region Sovereign whose codes are already
//     distinct (me-east-215 / eu-west-101 → meea / euwe) is passed through
//     unchanged — the de-dupe never rewrites a code that does not collide.
func TestSpineEnvironment_DistinctRegionCodes(t *testing.T) {
	re := regexp.MustCompile(`^[a-z]{3}[a-z0-9]?$`)

	readEnvRegionCodes := func(t *testing.T, dep *Deployment) []string {
		t.Helper()
		env, err := spineEnvironment(dep, spineEnvironmentRef(dep), spineOrganizationSlug(dep), spineRegions(dep), "oci")
		if err != nil {
			t.Fatal(err)
		}
		raw, _, _ := unstructured.NestedSlice(env.Object, "spec", "regions")
		codes := make([]string, 0, len(raw))
		for i, r := range raw {
			m, ok := r.(map[string]interface{})
			if !ok {
				t.Fatalf("region[%d] not a map: %T", i, r)
			}
			code, _ := m["region"].(string)
			if !re.MatchString(code) {
				t.Fatalf("region[%d] code %q does not match CRD pattern", i, code)
			}
			codes = append(codes, code)
		}
		return codes
	}

	// Direction 1 — colliding adjacent regions are de-duped to distinct codes.
	adj := readEnvRegionCodes(t, newSpineAdjacentRegionDeployment())
	if len(adj) != 2 {
		t.Fatalf("adjacent-region env: got %d region codes, want 2", len(adj))
	}
	if adj[0] == adj[1] {
		t.Fatalf("adjacent-region env carries DUPLICATE region codes %v — the #5476 defect; "+
			"the -cp Environment cannot tell its two regions apart", adj)
	}

	// Direction 2 — already-distinct regions pass through unchanged (no-op).
	dis := readEnvRegionCodes(t, newSpineTestDeployment())
	if len(dis) != 2 || dis[0] != "meea" || dis[1] != "euwe" {
		t.Fatalf("already-distinct env codes = %v, want [meea euwe] unchanged", dis)
	}
}

// TestRenderSpineApplicationCR_EnvOwnerRefWiredOnlyWhenUIDKnown covers the pure
// render both directions (#5476, issue Part 3):
//   - envUID known  → the Application carries an ownerReference to its
//     Environment (Kubernetes-native cascade), fails pre-fix (no owner refs
//     existed at all).
//   - envUID empty  → NO ownerReference is written; a dangling ref with an
//     empty UID would be worse than none, so the producer skips it.
func TestRenderSpineApplicationCR_EnvOwnerRefWiredOnlyWhenUIDKnown(t *testing.T) {
	sc := spineComponent{Chart: "harbor", HRName: "bp-harbor", BlueprintName: "bp-harbor", BlueprintVersion: "1.2.26", MultiRegionMode: "active-hot-standby"}

	// Direction 1 — UID known.
	cr := renderSpineApplicationCR(sc, "hw291-omantel-biz-cp", "hw291-omantel-biz", []string{"me-east-215-a", "me-east-215-b"}, map[string]string{}, "env-uid-123")
	refs := cr.GetOwnerReferences()
	if len(refs) != 1 {
		t.Fatalf("want exactly one ownerReference (Application → Environment); got %d", len(refs))
	}
	or := refs[0]
	if or.Kind != "Environment" || or.Name != "hw291-omantel-biz-cp" || string(or.UID) != "env-uid-123" {
		t.Fatalf("ownerReference = %+v, want Environment/hw291-omantel-biz-cp uid env-uid-123", or)
	}
	if or.APIVersion != EnvironmentGVR().Group+"/"+EnvironmentGVR().Version {
		t.Fatalf("ownerReference APIVersion = %q, want %q", or.APIVersion, EnvironmentGVR().Group+"/"+EnvironmentGVR().Version)
	}

	// Direction 2 — UID unknown → no owner ref (graceful skip, no regression).
	crNoUID := renderSpineApplicationCR(sc, "hw291-omantel-biz-cp", "hw291-omantel-biz", []string{"me-east-215-a"}, map[string]string{}, "")
	if len(crNoUID.GetOwnerReferences()) != 0 {
		t.Fatalf("no ownerReference must be written when the Environment UID is unknown; got %v", crNoUID.GetOwnerReferences())
	}
}

// TestControlPlaneIntent_FromTheSovereignsOwnRecord: the Sovereign's own API
// computes its control-plane Organization and Environment from the record its
// environment gives, with the names and spec fields of the spine producer
// and no owner reference; without SOVEREIGN_FQDN or without any region it
// computes nothing. The provider of a region is the one its record names,
// else CLOUD_PROVIDER; with neither, the Organization is computed and the
// Environment is not.
func TestControlPlaneIntent_FromTheSovereignsOwnRecord(t *testing.T) {
	for k, v := range map[string]string{
		"SOVEREIGN_FQDN":               "hw291.omantel.biz",
		"SOVEREIGN_REGIONS_JSON":       `[{"provider":"huawei","cloudRegion":"me-east-215-a"},{"provider":"huawei","cloudRegion":"me-east-215-b"}]`,
		"SOVEREIGN_PRIMARY_REGION":     "",
		"SOVEREIGN_REPLICA_REGION":     "",
		"SOVEREIGN_ENABLE_HOT_STANDBY": "",
		"OPERATOR_EMAIL":               "owner@example.org",
		"ORG_NAME":                     "Example Sovereign",
		"CLOUD_PROVIDER":               "oci",
	} {
		t.Setenv(k, v)
	}
	org, env, err := ControlPlaneIntent()
	if err != nil {
		t.Fatal(err)
	}
	if org.GetName() != "hw291-omantel-biz" || org.GetLabels()["openova.io/scope"] != "platform" || len(org.GetOwnerReferences()) != 0 {
		t.Fatalf("Organization %s labels %v owners %v; want hw291-omantel-biz, scope platform, no owner", org.GetName(), org.GetLabels(), org.GetOwnerReferences())
	}
	spec, _, _ := unstructured.NestedMap(org.Object, "spec")
	owners, _ := spec["owners"].([]interface{})
	if spec["slug"] != "hw291-omantel-biz" || spec["displayName"] != "Example Sovereign" || spec["sovereignRef"] != "hw291.omantel.biz" ||
		len(owners) != 1 || owners[0].(map[string]interface{})["email"] != "owner@example.org" {
		t.Fatalf("Organization spec %v; want slug hw291-omantel-biz, displayName Example Sovereign, sovereignRef hw291.omantel.biz, owner owner@example.org", spec)
	}
	if env.GetName() != "hw291-omantel-biz-cp" || len(env.GetOwnerReferences()) != 0 {
		t.Fatalf("Environment %s owners %v; want hw291-omantel-biz-cp without owner", env.GetName(), env.GetOwnerReferences())
	}
	envSpec, _, _ := unstructured.NestedMap(env.Object, "spec")
	regions, _ := envSpec["regions"].([]interface{})
	if envSpec["organizationRef"] != "hw291-omantel-biz" || envSpec["envType"] != "prod" || envSpec["placement"] != "multi-region" || len(regions) != 2 ||
		regions[0].(map[string]interface{})["region"] != "meea" || regions[1].(map[string]interface{})["region"] != "meeb" {
		t.Fatalf("Environment spec %v; want organizationRef hw291-omantel-biz, prod, multi-region, regions meea and meeb", envSpec)
	}
	for i, r := range regions {
		if p := r.(map[string]interface{})["provider"]; p != "huawei" {
			t.Fatalf("region %d provider %v; want huawei, the one its record names over CLOUD_PROVIDER oci", i, p)
		}
	}

	// A region whose record names no provider takes CLOUD_PROVIDER.
	t.Setenv("SOVEREIGN_REGIONS_JSON", `[{"cloudRegion":"me-east-215-a"}]`)
	_, env, err = ControlPlaneIntent()
	if err != nil {
		t.Fatal(err)
	}
	regions, _, _ = unstructured.NestedSlice(env.Object, "spec", "regions")
	if len(regions) != 1 || regions[0].(map[string]interface{})["provider"] != "oci" {
		t.Fatalf("regions %v; want one, provider oci (CLOUD_PROVIDER)", regions)
	}
	// With neither, the Organization is computed and the Environment is not.
	t.Setenv("CLOUD_PROVIDER", "")
	org, env, err = ControlPlaneIntent()
	if err == nil || org == nil || env != nil || !strings.Contains(err.Error(), "CLOUD_PROVIDER is empty") {
		t.Fatalf("without a provider: %v %v %v; want the Organization, no Environment and an error naming CLOUD_PROVIDER", org, env, err)
	}

	t.Setenv("SOVEREIGN_REGIONS_JSON", "")
	if org, env, err := ControlPlaneIntent(); err == nil || org != nil || env != nil {
		t.Fatalf("without a region: %v %v %v; want an error and no object", org, env, err)
	}
	t.Setenv("SOVEREIGN_PRIMARY_REGION", "me-east-215-a")
	t.Setenv("SOVEREIGN_FQDN", "")
	if org, env, err := ControlPlaneIntent(); err == nil || org != nil || env != nil {
		t.Fatalf("without SOVEREIGN_FQDN: %v %v %v; want an error and no object", org, env, err)
	}
}

// TestDRCapableSpineRoster_MatchesEPICSet pins the spine roster to the exact
// four DR-capable components EPIC #4212's acceptance walk asserts.
func TestDRCapableSpineRoster_MatchesEPICSet(t *testing.T) {
	want := map[string]string{
		"openbao":  "bp-openbao",
		"keycloak": "bp-keycloak",
		"harbor":   "bp-harbor",
		"gitea":    "bp-gitea",
	}
	if len(drCapableSpine) != len(want) {
		t.Fatalf("roster size = %d, want %d", len(drCapableSpine), len(want))
	}
	for _, sc := range drCapableSpine {
		hr, ok := want[sc.Chart]
		if !ok {
			t.Fatalf("unexpected spine chart %q in roster", sc.Chart)
		}
		if sc.HRName != hr {
			t.Fatalf("chart %q HRName = %q, want %q", sc.Chart, sc.HRName, hr)
		}
		if sc.BlueprintName == "" || sc.BlueprintVersion == "" {
			t.Fatalf("chart %q missing Blueprint pin: %+v", sc.Chart, sc)
		}
		// Every DR-capable spine row must carry a multi-region placement
		// mode mirroring its Blueprint's topology.defaults.multi-region —
		// without it the producer stamps singleton on a multi-region
		// Sovereign and no Continuum CR is ever minted.
		switch sc.MultiRegionMode {
		case "active-passive", "active-hot-standby":
		default:
			t.Fatalf("chart %q MultiRegionMode = %q, want a DR-capable multi-region mode", sc.Chart, sc.MultiRegionMode)
		}
	}
}
