package gitops

// The organization-controller sizes an Organization from the committed offer
// (BSS-103): the package its plan slug names in the offer document the
// Reconciler passes as Inputs.Offer, the offer's smallest package for a slug
// the offer does not sell, and the package's grow block for grow mode. Every
// expected figure below is worked out by hand from the document the test
// publishes, never read back from the render.

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/offer"
)

// planQuotaTable, growCeilingPlan and planQuota keep the older tests of this
// package reading the default offer the way they did before the offer became
// an input: the per-slug quota of every default package, the largest default
// package and the cap of a slug in the default offer.
var planQuotaTable = func() map[string]PlanQuota {
	table := map[string]PlanQuota{}
	for _, p := range offer.Default().Packages {
		table[p.Slug] = quotaOf(p)
	}
	return table
}()

const growCeilingPlan = "xl"

func planQuota(planSlug string) PlanQuota { return planQuotaIn(nil, planSlug) }

// publishedOffer is the default offer changed by mutate, hashed again and
// parsed, as the BSS publish step would commit it.
func publishedOffer(t *testing.T, mutate func(doc map[string]any)) *offer.Document {
	t.Helper()
	var doc map[string]any
	dec := json.NewDecoder(bytes.NewReader(offer.Default().Raw))
	dec.UseNumber()
	if err := dec.Decode(&doc); err != nil {
		t.Fatal(err)
	}
	mutate(doc)
	b, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	h, err := offer.Hash(b)
	if err != nil {
		t.Fatal(err)
	}
	doc["content_hash"] = h
	if b, err = json.Marshal(doc); err != nil {
		t.Fatal(err)
	}
	d, err := offer.Parse(b)
	if err != nil {
		t.Fatalf("the published variant does not parse: %v", err)
	}
	return d
}

// offerPkg is the package with the sku in a decoded offer document.
func offerPkg(t *testing.T, doc map[string]any, sku string) map[string]any {
	t.Helper()
	for _, p := range doc["packages"].([]any) {
		if m := p.(map[string]any); m["sku"] == sku {
			return m
		}
	}
	t.Fatalf("no package %s in the offer", sku)
	return nil
}

func setShape(t *testing.T, doc map[string]any, sku, vcpu, mem, disk string) {
	t.Helper()
	offerPkg(t, doc, sku)["shape"] = map[string]any{"vcpu": vcpu, "memory_gb": mem, "disk_gb": disk}
}

func setGrow(t *testing.T, doc map[string]any, sku string, allowed bool, ceiling map[string]any) {
	t.Helper()
	offerPkg(t, doc, sku)["grow"] = map[string]any{"allowed": allowed, "ceiling": ceiling, "overage_rates": []any{}}
}

func renderOffer(t *testing.T, d *offer.Document, plan, mode, cpu, mem, disk string) map[string][]byte {
	t.Helper()
	out, err := Render(Inputs{Slug: "acme", DisplayName: "Acme", Tier: "org", PlanSlug: plan,
		SovereignFQDN: "x.example", HostCluster: "hz", VClusterChartVersion: "0.33.*",
		OverageMode: mode, GrowCeilingCPU: cpu, GrowCeilingMemory: mem, GrowCeilingDisk: disk, Offer: d})
	if err != nil {
		t.Fatalf("Render(plan=%q mode=%q): %v", plan, mode, err)
	}
	return out
}

func storageHard(t *testing.T, out map[string][]byte) string {
	t.Helper()
	var d storageQuotaDoc
	raw, ok := out["vcluster/apps/"+appStorageQuotaDoc]
	if !ok {
		t.Fatalf("no vcluster/apps/%s rendered", appStorageQuotaDoc)
	}
	if err := yaml.Unmarshal(raw, &d); err != nil {
		t.Fatal(err)
	}
	return d.Spec.Hard["requests.storage"]
}

// renderDigest is the sha256 of a render: every file name and its bytes, in
// file-name order, each followed by a NUL.
func renderDigest(out map[string][]byte) string {
	keys := make([]string, 0, len(out))
	for k := range out {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	h := sha256.New()
	for _, k := range keys {
		h.Write([]byte(k))
		h.Write([]byte{0})
		h.Write(out[k])
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// podSecurityLabels are the three lines the Organization namespace gained after
// the digests below were taken (CMP-068).
var podSecurityLabels = []string{
	"    pod-security.kubernetes.io/enforce: baseline\n",
	"    pod-security.kubernetes.io/enforce-version: latest\n",
	"    pod-security.kubernetes.io/warn: restricted\n",
}

// withoutPodSecurityLabels is a copy of a render with each of the three lines
// removed once from vcluster/namespace.yaml. It fails the test when the
// namespace does not carry each line exactly once, so a digest of the copy
// proves the render is the older bytes plus exactly those three lines.
func withoutPodSecurityLabels(t *testing.T, out map[string][]byte) map[string][]byte {
	t.Helper()
	cp := make(map[string][]byte, len(out))
	for k, v := range out {
		cp[k] = v
	}
	ns := string(out["vcluster/namespace.yaml"])
	for _, l := range podSecurityLabels {
		if n := strings.Count(ns, l); n != 1 {
			t.Fatalf("vcluster/namespace.yaml carries %q %d times, want once", strings.TrimSpace(l), n)
		}
		ns = strings.Replace(ns, l, "", 1)
	}
	cp["vcluster/namespace.yaml"] = []byte(ns)
	return cp
}

// TestRender_DefaultOfferIsByteIdentical: a Sovereign with no published offer
// (Inputs.Offer nil) and one whose committed offer is the default document
// render the same bytes for every plan and mode, and those bytes are the ones
// the controller rendered before the offer became an input: each digest below
// was taken from the render at 90b8d922d7, the commit before BSS-103. So moving
// to the committed offer changes nothing until an offer is published. The
// digest is taken without the namespace's three pod security labels, which came
// later (CMP-068); withoutPodSecurityLabels requires each of them once.
func TestRender_DefaultOfferIsByteIdentical(t *testing.T) {
	t.Parallel()
	committed, err := offer.Parse(offer.Default().Raw)
	if err != nil {
		t.Fatal(err)
	}
	if committed == offer.Default() {
		t.Fatal("vacuity: the committed copy is the default pointer itself")
	}
	for _, c := range []struct{ plan, mode, cpu, mem, disk, digest string }{
		{"s", OverageModeCapped, "", "", "", "3b21c9c5b2c2ad90299a5b1ad5297ca4376ab610cacf1a8eda766c50df9ea429"},
		{"s", OverageModeGrow, "", "", "", "87f230d82fcf55aebe2db5921025c0d89bf292519c83b423508969e8dde20d10"},
		{"s", OverageModeGrow, "3", "6Gi", "40Gi", "0e42d334cd0c4892c9170e38ebb8577bb8ad9d9899e3ec95934fcfdd32945242"},
		{"m", OverageModeCapped, "", "", "", "9bef2545c8d25d2c40329425f07d11989a4d28bfcf23e5e05b1a24eb39e58b79"},
		{"m", OverageModeGrow, "", "", "", "875e96a07e574c22ad44855493f519fce8ae2600ce70042ed0d77f03b9738f34"},
		{"m", OverageModeGrow, "3", "6Gi", "40Gi", "d1609a56554cfc686ecd554493805e9cf2e71e9f1ce697593d5a9b80127db3b2"},
		{"l", OverageModeCapped, "", "", "", "19f8ec4e60ed9557ed63c0e4c92e09a45cb67e5a13a157d97fe17fb3989f96b1"},
		{"l", OverageModeGrow, "", "", "", "212fa4190d32312f7acbac1217ec6f865b027390aef2d617901ef7ef5fcde8f8"},
		{"l", OverageModeGrow, "3", "6Gi", "40Gi", "52e10dade7312f18065fd5bda63b5e21e3b600527004abae36e1406737a0ddf0"},
		{"xl", OverageModeCapped, "", "", "", "666812a8bd9646ce3c2a9dd8e1acc0f7e3bc0ecbec6d8069576c849781a3548e"},
		{"xl", OverageModeGrow, "", "", "", "9e6c3c9c5ebeab471bf3eecf0585e43e29ad75879e76b0f1c98bac5ddeb05879"},
		{"xl", OverageModeGrow, "3", "6Gi", "40Gi", "17c8f5318817c78ea2ec1fd2fb6cb25f872c779dc0020aea5e8fa13866e725bd"},
		{"", OverageModeCapped, "", "", "", "c59e3c0473b19327e92a7dcc6cee03e9ce4cb7c97e73d0ab70ed2ac2316ed3d1"},
		{"", OverageModeGrow, "", "", "", "2e390f57467bd7fccd113b40700ea7650fe16521c3557a4700a483499c99838e"},
		{"", OverageModeGrow, "3", "6Gi", "40Gi", "9e84b573172903a35d0abef66591876c5478541f1238526b011ede039da2b039"},
		{"flexi", OverageModeCapped, "", "", "", "61aecb3dc71e36de7c0897a5aa2b32e5da0839a58f114be5db8417954ead3abd"},
		{"flexi", OverageModeGrow, "", "", "", "61aecb3dc71e36de7c0897a5aa2b32e5da0839a58f114be5db8417954ead3abd"},
		{"flexi", OverageModeGrow, "3", "6Gi", "40Gi", "32db99a91882b824d90c7580f39685aa3582857df1b5afcea86b33bffb4d8d79"},
		{"zz", OverageModeCapped, "", "", "", "0fa44bab108cc6fd8e0c4bb031baf31d37847f1e7a3e37d9fdc2102dcf324367"},
		{"zz", OverageModeGrow, "", "", "", "888a016bb97724b27533ac11884e9aa37d6a4c8869fabd7e8950b4a35dd0707b"},
		{"zz", OverageModeGrow, "3", "6Gi", "40Gi", "5d020c44c69bd9de4e9461b8726c5226bc77d9f1d8bd858eaefb242618cc8d45"},
	} {
		a := renderOffer(t, nil, c.plan, c.mode, c.cpu, c.mem, c.disk)
		b := renderOffer(t, committed, c.plan, c.mode, c.cpu, c.mem, c.disk)
		if len(a) == 0 || !reflect.DeepEqual(a, b) {
			t.Errorf("plan %q mode %q ceiling %q: the render with the default document differs from the one without an offer", c.plan, c.mode, c.cpu)
		}
		if got := renderDigest(withoutPodSecurityLabels(t, a)); got != c.digest {
			t.Errorf("plan %q mode %q ceiling %q: render digest %s, want %s (the bytes before BSS-103)", c.plan, c.mode, c.cpu, got, c.digest)
		}
	}
	rq := parseRQ(t, renderOffer(t, nil, "m", OverageModeCapped, "", "", ""))
	if got := rq.Metadata.Annotations["openova.io/plan-cap"]; got != "cpu=2 memory=4Gi" {
		t.Errorf("default m plan-cap = %q, want cpu=2 memory=4Gi (default-offer.json M)", got)
	}
}

// TestRender_PublishedOfferSizesThePlanQuota: a published shape of M (3 vCPU,
// 6 GB, 60 GB) sizes M's plan term, its guaranteed share (3000m/6, 6Gi/3)
// and its app-storage cap; the other packages keep theirs. The quota's
// spec.hard is the plan term (500m / 2048Mi requests, 3000m / 6144Mi limits)
// plus the CoreDNS budget (20m / 64Mi, 1000m / 170Mi) plus the included
// credit of the default classes (449m / 1409Mi, 2625m / 4096Mi). The
// LimitRange default limit is the headline over eight (3000m/8 = 375m,
// 6144Mi/8 = 768Mi) and the default request that over the overcommit ratio,
// rounded up (375m/6 = 63m, 768Mi/3 = 256Mi).
func TestRender_PublishedOfferSizesThePlanQuota(t *testing.T) {
	t.Parallel()
	d := publishedOffer(t, func(doc map[string]any) { setShape(t, doc, "plan.m", "3", "6", "60") })
	out := renderOffer(t, d, "m", OverageModeCapped, "", "", "")
	rq := parseRQ(t, out)
	for k, want := range map[string]string{
		"openova.io/plan-cap":               "cpu=3 memory=6Gi",
		"openova.io/plan-guaranteed-cpu":    "500m",
		"openova.io/plan-guaranteed-memory": "2048Mi",
	} {
		if got := rq.Metadata.Annotations[k]; got != want {
			t.Errorf("published m %s = %q, want %q", k, got, want)
		}
	}
	for k, want := range map[string]string{
		"requests.cpu":    "969m",
		"requests.memory": "3521Mi",
		"limits.cpu":      "6625m",
		"limits.memory":   "10410Mi",
	} {
		if got := rq.Spec.Hard[k]; got != want {
			t.Errorf("published m spec.hard %s = %q, want %q", k, got, want)
		}
	}
	lr := parseLR(t, out)
	if len(lr.Spec.Limits) == 0 {
		t.Fatal("published m: the LimitRange has no limits")
	}
	if got := lr.Spec.Limits[0].DefaultRequest; got["cpu"] != "63m" || got["memory"] != "256Mi" {
		t.Errorf("published m LimitRange defaultRequest = %v, want cpu 63m memory 256Mi", got)
	}
	if got := lr.Spec.Limits[0].Default; got["cpu"] != "375m" || got["memory"] != "768Mi" {
		t.Errorf("published m LimitRange default = %v, want cpu 375m memory 768Mi", got)
	}
	if got := storageHard(t, out); got != "60Gi" {
		t.Errorf("published m requests.storage = %q, want 60Gi", got)
	}
	if got := parseRQ(t, renderOffer(t, d, "l", OverageModeCapped, "", "", "")).Metadata.Annotations["openova.io/plan-cap"]; got != "cpu=4 memory=8Gi" {
		t.Errorf("published l plan-cap = %q, want the unchanged cpu=4 memory=8Gi", got)
	}
}

// TestRender_UnknownSlugTakesTheSmallestPackage: a slug the offer does not
// sell (and an empty one) is sized as the offer's smallest package — the
// cheapest, which a published offer may make L — never a literal "s".
func TestRender_UnknownSlugTakesTheSmallestPackage(t *testing.T) {
	t.Parallel()
	d := publishedOffer(t, func(doc map[string]any) { offerPkg(t, doc, "plan.l")["price_month"] = "0.990" })
	for _, c := range []struct {
		d          *offer.Document
		plan, want string
	}{
		{nil, "zz", "cpu=1 memory=2Gi"},
		{nil, "", "cpu=1 memory=2Gi"},
		{d, "zz", "cpu=4 memory=8Gi"},
		{d, "", "cpu=4 memory=8Gi"},
		{d, "s", "cpu=1 memory=2Gi"},
	} {
		got := parseRQ(t, renderOffer(t, c.d, c.plan, OverageModeCapped, "", "", "")).Metadata.Annotations["openova.io/plan-cap"]
		if got != c.want {
			t.Errorf("offer published=%t plan %q plan-cap = %q, want %q", c.d != nil, c.plan, got, c.want)
		}
	}
}

// TestPlanKnown: the slug is in the offer after EffectivePlan (flexi reads
// as s); empty and unknown slugs are not.
func TestPlanKnown(t *testing.T) {
	t.Parallel()
	// The published offer sells plan.big where the default offer sells plan.l.
	d := publishedOffer(t, func(doc map[string]any) {
		offerPkg(t, doc, "plan.l")["sku"] = "plan.big"
		features, _ := doc["features"].([]any)
		for _, f := range features {
			cells, _ := f.(map[string]any)["cells"].(map[string]any)
			if c, ok := cells["plan.l"]; ok {
				cells["plan.big"] = c
				delete(cells, "plan.l")
			}
		}
	})
	for plan, want := range map[string][2]bool{ // {published, default}
		"m": {true, true}, " M ": {true, true}, "flexi": {true, true}, "xl": {true, true},
		"big": {true, false}, "l": {false, true}, "": {false, false}, "zz": {false, false}, "plan.m": {false, false},
	} {
		if got := PlanKnown(d, plan); got != want[0] {
			t.Errorf("PlanKnown(published, %q) = %t, want %t", plan, got, want[0])
		}
		if got := PlanKnown(nil, plan); got != want[1] {
			t.Errorf("PlanKnown(default, %q) = %t, want %t", plan, got, want[1])
		}
	}
}

// TestPlanForOrganizationIn_InternalTakesTheTopPackage: an internal
// Organization with no plan is sized at the committed offer's top package (the
// highest price), never a literal "xl" the offer may not sell. Under an offer
// that sells plan.big where the default sells plan.xl, it names "big", which
// the offer knows and which renders XL's 8 vCPU / 16 GB; a customer with no
// plan and any Organization with a plan keep their own slug.
func TestPlanForOrganizationIn_InternalTakesTheTopPackage(t *testing.T) {
	t.Parallel()
	d := publishedOffer(t, func(doc map[string]any) {
		offerPkg(t, doc, "plan.xl")["sku"] = "plan.big"
		features, _ := doc["features"].([]any)
		for _, f := range features {
			cells, _ := f.(map[string]any)["cells"].(map[string]any)
			if c, ok := cells["plan.xl"]; ok {
				cells["plan.big"] = c
				delete(cells, "plan.xl")
			}
		}
	})
	if PlanKnown(d, "xl") {
		t.Fatal("vacuity: the published offer still sells xl")
	}
	for _, c := range []struct {
		d                *offer.Document
		kind, plan, want string
	}{
		{d, "internal", "", "big"},
		{d, " Internal ", "  ", "big"},
		{nil, "internal", "", "xl"},
		{d, "customer", "", ""},
		{d, "internal", "m", "m"},
		{d, "customer", "zz", "zz"},
	} {
		if got := PlanForOrganizationIn(c.d, c.kind, c.plan); got != c.want {
			t.Errorf("PlanForOrganizationIn(published=%t, %q, %q) = %q, want %q", c.d != nil, c.kind, c.plan, got, c.want)
		}
	}
	slug := PlanForOrganizationIn(d, "internal", "")
	if !PlanKnown(d, slug) {
		t.Errorf("PlanKnown(published, %q) = false, want true", slug)
	}
	if got := parseRQ(t, renderOffer(t, d, slug, OverageModeCapped, "", "", "")).Metadata.Annotations["openova.io/plan-cap"]; got != "cpu=8 memory=16Gi" {
		t.Errorf("internal Organization plan-cap = %q, want the top package's cpu=8 memory=16Gi", got)
	}
}

// admittedPlanSlugs are slugs the Organization definition admits, among them
// the ones a bare YAML scalar reads as a number, a bool or nothing, and the
// longest one (31 characters).
var admittedPlanSlugs = []string{"s", "xl", "100", "true", "null", "a-b", "a" + strings.Repeat("b-", 14) + "cd", "y", "1e3", "m"}

// crdPlanSlugPattern is the planSlug pattern of every version of the
// Organization definition the chart installs, compiled.
func crdPlanSlugPattern(t *testing.T) []*regexp.Regexp {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "..", "products", "catalyst", "chart", "crds", "organization.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var crd struct {
		Spec struct {
			Versions []struct {
				Name   string `json:"name"`
				Schema struct {
					OpenAPIV3Schema struct {
						Properties struct {
							Spec struct {
								Properties struct {
									PlanSlug struct {
										Pattern string `json:"pattern"`
									} `json:"planSlug"`
								} `json:"properties"`
							} `json:"spec"`
						} `json:"properties"`
					} `json:"openAPIV3Schema"`
				} `json:"schema"`
			} `json:"versions"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal(raw, &crd); err != nil {
		t.Fatal(err)
	}
	var out []*regexp.Regexp
	for _, v := range crd.Spec.Versions {
		p := v.Schema.OpenAPIV3Schema.Properties.Spec.Properties.PlanSlug.Pattern
		if p == "" {
			t.Fatalf("version %s of the Organization definition has no planSlug pattern", v.Name)
		}
		out = append(out, regexp.MustCompile(p))
	}
	if len(out) == 0 {
		t.Fatal("the Organization definition has no version")
	}
	return out
}

// TestCRDPlanSlugPattern_AdmitsOnlyLabelValues: the definition's own planSlug
// pattern refuses a slug that is not a label value — a trailing dash, a
// leading dash, an underscore, 32 characters — and admits every slug of the
// table, each of which is a label value.
func TestCRDPlanSlugPattern_AdmitsOnlyLabelValues(t *testing.T) {
	t.Parallel()
	for _, re := range crdPlanSlugPattern(t) {
		for _, bad := range []string{"zz-", "-zz", "z_z", "Zz", "a" + strings.Repeat("b", 31)} {
			if re.MatchString(bad) {
				t.Errorf("pattern %s admits %q", re, bad)
			}
		}
		for _, ok := range admittedPlanSlugs {
			if !re.MatchString(ok) {
				t.Errorf("pattern %s refuses %q", re, ok)
			}
			if errs := validation.IsValidLabelValue(ok); len(errs) > 0 {
				t.Errorf("admitted slug %q is not a label value: %v", ok, errs)
			}
		}
	}
}

// TestRender_PlanSlugNotALabelValueWritesNothing: Render returns an
// InvalidPlanLabelError naming the slug, and no file, when the label it would
// stamp is not a label value: a slug the Organization named (a resource
// admitted before the definition's pattern was tightened), the offer's
// smallest package an unknown slug falls to, or the top package an internal
// Organization with no plan takes. The same offer renders a package it sells
// whose slug is a label value.
func TestRender_PlanSlugNotALabelValueWritesNothing(t *testing.T) {
	t.Parallel()
	rename := func(from, to string) *offer.Document {
		raw := bytes.ReplaceAll(offer.Default().Raw, []byte(`"`+from+`"`), []byte(`"`+to+`"`))
		return publishedOffer(t, func(doc map[string]any) {
			renamed := map[string]any{}
			dec := json.NewDecoder(bytes.NewReader(raw))
			dec.UseNumber()
			if err := dec.Decode(&renamed); err != nil {
				t.Fatal(err)
			}
			for k, v := range renamed {
				doc[k] = v
			}
		})
	}
	smallestPro, topDash := rename("plan.s", "plan.pro-"), rename("plan.xl", "plan.top-")
	for _, c := range []struct {
		name, slug, want string
		d                *offer.Document
	}{
		{"named_by_the_organization", "zz-", "zz-", nil},
		{"the_smallest_package_an_unknown_slug_falls_to", "zz", "pro-", smallestPro},
		{"the_smallest_package_no_slug_falls_to", "", "pro-", smallestPro},
		{"the_top_package_an_internal_organization_takes", PlanForOrganizationIn(topDash, "internal", ""), "top-", topDash},
	} {
		t.Run(c.name, func(t *testing.T) {
			out, err := Render(Inputs{Slug: "acme", DisplayName: "Acme", Tier: "org", PlanSlug: c.slug,
				SovereignFQDN: "x.example", HostCluster: "hz", VClusterChartVersion: "0.33.*", Offer: c.d})
			var bad *InvalidPlanLabelError
			if !errors.As(err, &bad) || bad.Slug != c.want {
				t.Fatalf("Render(plan=%q) error = %v, want an InvalidPlanLabelError naming %q", c.slug, err, c.want)
			}
			if !strings.Contains(err.Error(), `"`+c.want+`"`) {
				t.Errorf("the error %q does not name the slug %q", err, c.want)
			}
			if out != nil {
				t.Errorf("Render(plan=%q) returned %d files with the error", c.slug, len(out))
			}
		})
	}
	if out := renderOffer(t, smallestPro, "m", OverageModeCapped, "", "", ""); out["vcluster/resourcequota.yaml"] == nil {
		t.Fatal("the offer with plan.pro- does not render plan m: the fixture proves nothing")
	}
}

// TestRender_PlanLabelIsAlwaysAString: the CRD admits slugs such as "100",
// "true" or "null", which a bare YAML scalar reads as a number, a bool or
// nothing. Every rendered openova.io/plan label decodes as the slug string
// itself (a number or a bool fails the decode into a string map) and is a
// label value, and a slug of the default offer stays bare.
func TestRender_PlanLabelIsAlwaysAString(t *testing.T) {
	t.Parallel()
	files := []string{"vcluster/resourcequota.yaml", "vcluster/limitrange.yaml", "vcluster/platformquota.yaml", "vcluster/apps/" + appStorageQuotaDoc}
	for _, slug := range append(admittedPlanSlugs, "") {
		out := renderOffer(t, nil, slug, OverageModeCapped, "", "", "")
		for _, f := range files {
			raw, ok := out[f]
			if !ok {
				t.Fatalf("slug %q: no %s rendered", slug, f)
			}
			j, err := yaml.YAMLToJSON(raw)
			if err != nil {
				t.Fatalf("slug %q %s: %v", slug, f, err)
			}
			var doc struct {
				Metadata struct {
					Labels map[string]string `json:"labels"`
				} `json:"metadata"`
			}
			if err := json.Unmarshal(j, &doc); err != nil {
				t.Errorf("slug %q %s: the labels do not decode as strings: %v", slug, f, err)
				continue
			}
			if got, ok := doc.Metadata.Labels["openova.io/plan"]; !ok || got != slug {
				t.Errorf("slug %q %s: openova.io/plan = %q (present %t), want %q", slug, f, got, ok, slug)
			} else if errs := validation.IsValidLabelValue(got); len(errs) > 0 {
				t.Errorf("slug %q %s: openova.io/plan is not a label value: %v", slug, f, errs)
			}
		}
	}
	if !bytes.Contains(renderOffer(t, nil, "m", OverageModeCapped, "", "", "")["vcluster/resourcequota.yaml"], []byte("\n    openova.io/plan: m\n")) {
		t.Error("the default slug m no longer renders as a bare label")
	}
	if !strings.Contains(string(renderOffer(t, nil, "100", OverageModeCapped, "", "", "")["vcluster/resourcequota.yaml"]), "openova.io/plan: \"100\"") {
		t.Error("the slug 100 does not render quoted")
	}
}

// TestRender_GrowBlockOfTheOffer: grow mode reads the package's grow block.
func TestRender_GrowBlockOfTheOffer(t *testing.T) {
	t.Parallel()
	t.Run("allowed_with_ceilings", func(t *testing.T) {
		d := publishedOffer(t, func(doc map[string]any) {
			setGrow(t, doc, "plan.m", true, map[string]any{"vcpu": "6", "memory_gb": "12", "disk_gb": "120"})
		})
		out := renderOffer(t, d, "m", OverageModeGrow, "", "", "")
		if got := parseRQ(t, out).Metadata.Annotations["openova.io/grow-ceiling"]; got != "cpu=6 memory=12Gi" {
			t.Errorf("grow-ceiling = %q, want the grow block's cpu=6 memory=12Gi", got)
		}
		if got := storageHard(t, out); got != "120Gi" {
			t.Errorf("requests.storage = %q, want the grow block's 120Gi", got)
		}
		cpu, mem, grow := quotaLimitsFor(d, planQuotaIn(d, "m"), OverageModeGrow, "100", "100Gi")
		if cpu != "6" || mem != "12Gi" || !grow {
			t.Errorf("a ceiling above the block = %s %s %t, want 6 12Gi true", cpu, mem, grow)
		}
	})
	t.Run("unset_dimension_is_derived", func(t *testing.T) {
		d := publishedOffer(t, func(doc map[string]any) { setGrow(t, doc, "plan.m", true, map[string]any{"vcpu": "6"}) })
		cpu, mem, _ := quotaLimitsFor(d, planQuotaIn(d, "m"), OverageModeGrow, "", "")
		disk, _ := quotaDiskFor(d, planQuotaIn(d, "m"), OverageModeGrow, "")
		if cpu != "6" || mem != "16Gi" || disk != "250Gi" {
			t.Errorf("m grows to %s %s %s, want 6 (block) 16Gi 250Gi (the XL headline)", cpu, mem, disk)
		}
	})
	t.Run("not_allowed", func(t *testing.T) {
		d := publishedOffer(t, func(doc map[string]any) { setGrow(t, doc, "plan.m", false, map[string]any{}) })
		rq := parseRQ(t, renderOffer(t, d, "m", OverageModeGrow, "", "", ""))
		if got := rq.Metadata.Annotations["openova.io/overage-mode"]; got != OverageModeCapped {
			t.Errorf("overage-mode = %q, want capped (the grow block refuses grow)", got)
		}
		if _, ok := rq.Metadata.Annotations["openova.io/grow-ceiling"]; ok {
			t.Error("a grow-ceiling annotation rendered for a package that may not grow")
		}
		cpu, mem, grow := quotaLimitsFor(d, planQuotaIn(d, "m"), OverageModeGrow, "8", "16Gi")
		disk, growDisk := quotaDiskFor(d, planQuotaIn(d, "m"), OverageModeGrow, "250Gi")
		if cpu != "2" || mem != "4Gi" || grow || disk != "50Gi" || growDisk {
			t.Errorf("not allowed = %s %s %t %s %t, want 2 4Gi false 50Gi false", cpu, mem, grow, disk, growDisk)
		}
		// A spend-limit stop has nothing to hold on a package that may not grow.
		out, err := Render(Inputs{Slug: "acme", DisplayName: "Acme", Tier: "org", PlanSlug: "m",
			SovereignFQDN: "x.example", HostCluster: "hz", VClusterChartVersion: "0.33.*",
			OverageMode: OverageModeGrow, OverageStoppedUntil: "2026-12-31T00:00:00Z", Offer: d})
		if err != nil {
			t.Fatal(err)
		}
		if got, ok := parseRQ(t, out).Metadata.Annotations["openova.io/overage-stopped-until"]; ok {
			t.Errorf("overage-stopped-until = %q rendered for a package that may not grow", got)
		}
	})
	t.Run("top_package_price_tie_goes_to_the_later_sku", func(t *testing.T) {
		d := publishedOffer(t, func(doc map[string]any) { offerPkg(t, doc, "plan.l")["price_month"] = "13.990" })
		xc, xm, _ := quotaLimitsFor(d, planQuotaIn(d, "xl"), OverageModeGrow, "", "")
		if xc != "16" || xm != "32Gi" {
			t.Errorf("xl grows to %s %s; want 16 32Gi (twice XL: on equal prices plan.xl, the later sku, is the top package)", xc, xm)
		}
	})
	t.Run("ceiling_below_the_headline", func(t *testing.T) {
		d := publishedOffer(t, func(doc map[string]any) {
			setGrow(t, doc, "plan.l", true, map[string]any{"vcpu": "2", "memory_gb": "4", "disk_gb": "10"})
		})
		cpu, mem, _ := quotaLimitsFor(d, planQuotaIn(d, "l"), OverageModeGrow, "", "")
		disk, _ := quotaDiskFor(d, planQuotaIn(d, "l"), OverageModeGrow, "")
		if cpu != "4" || mem != "8Gi" || disk != "100Gi" {
			t.Errorf("l grows to %s %s %s, want its own headline 4 8Gi 100Gi", cpu, mem, disk)
		}
	})
	t.Run("top_package_from_the_offer", func(t *testing.T) {
		d := publishedOffer(t, func(doc map[string]any) { offerPkg(t, doc, "plan.l")["price_month"] = "20.000" })
		lc, lm, _ := quotaLimitsFor(d, planQuotaIn(d, "l"), OverageModeGrow, "", "")
		xc, xm, _ := quotaLimitsFor(d, planQuotaIn(d, "xl"), OverageModeGrow, "", "")
		if lc != "8" || lm != "16Gi" || xc != "8" || xm != "16Gi" {
			t.Errorf("l (top) grows to %s %s, xl to %s %s; want 8 16Gi (twice L) and 8 16Gi (XL's own headline over L's)", lc, lm, xc, xm)
		}
	})
}
