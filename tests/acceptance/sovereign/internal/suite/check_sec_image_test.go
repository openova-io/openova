package suite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// imageFake answers kubectl for check SEC-G14. A dry-run Pod is judged the
// way the ClusterPolicy of the fixture would judge it: an image that matches
// a pattern, in a namespace the rule does not skip, is refused when the
// effective action is Enforce unless it is in signed; under Audit it is only
// reported. A Pod without the probe's requests is refused, as the platform's
// resource policy would.
type imageFake struct {
	t           *testing.T
	consume     string // spec.values.compliancePolicies.sovereignConsume of the release; "" for no value
	hrMissing   bool   // the release does not exist
	hrErr       error  // the answer to the release read
	hrBody      string // replaces the release document
	action      string // spec.validationFailureAction
	entryAction string // failureAction of the verifyImages entry; "" for none
	webhookFP   string // spec.webhookConfiguration.failurePolicy; "" for none
	legacyFP    string // spec.failurePolicy; "" for none
	ready       string // status of the Ready condition; "" for no condition
	rule        string // name of the rule
	patterns    []any  // imageReferences
	excludeAny  []any  // namespaces of exclude.any
	excludeAll  []any  // namespaces of exclude.all
	policyErr   error  // the answer to the policy read
	pods        []obj  // pods of the region
	signed      map[string]bool
	refusal     string            // replaces the policy's refusal of an unsigned image
	refuse      map[string]string // image -> a refusal the API server gives whatever the policy says
	created     []string          // name=image of every dry run
	b           *imageFake        // answers for region-b; nil: f answers both regions
}

const (
	imgDigestA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	imgDigestB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	imgDigestC = "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	imgAPI     = "ghcr.io/openova-io/openova/catalyst-api@sha256:" + imgDigestA
	imgMarket  = "ghcr.io/openova-io/openova/marketplace-api@sha256:" + imgDigestB
	imgAPISig  = "ghcr.io/openova-io/openova/catalyst-api:sha256-" + imgDigestA + ".sig"
)

// imagePod is a pod whose containers report the given imageIDs.
func imagePod(ns, name string, ids ...string) obj {
	statuses := []obj{}
	for _, id := range ids {
		statuses = append(statuses, obj{"name": "c", "imageID": id})
	}
	return obj{"metadata": kubeMeta(ns, name), "status": obj{"containerStatuses": statuses}}
}

// goodImage is a region under origin where the policy enforces, with no
// webhookConfiguration as the chart renders it, and the platform images are
// signed. The release sets no consume mode, so it reads as origin.
func goodImage(t *testing.T) *imageFake {
	return &imageFake{t: t, action: "Enforce", ready: "True", rule: "cosign-verify",
		patterns:   []any{"ghcr.io/openova-io/openova/*", "ghcr.io/openova-io/*"},
		excludeAny: []any{"kube-system", "catalyst"},
		pods: []obj{
			imagePod("sme", "marketplace", imgMarket),
			imagePod("kube-system", "coredns", "docker-pullable://registry.k8s.io/coredns/coredns@sha256:"+imgDigestC),
			imagePod("catalyst", "catalyst-api-0", "docker-pullable://"+imgAPI, "ghcr.io/cloudnative-pg/postgresql@sha256:"+imgDigestC),
			imagePod("catalyst", "catalyst-api-1", "docker-pullable://"+imgAPI), // imgAPI only behind a runtime prefix
			imagePod("default", "starting", ""),
			imagePod("sme", "tagged", "ghcr.io/openova-io/openova/aaa-tagged:1.0"), // no digest: never chosen
		},
		signed: map[string]bool{imgAPI: true, imgMarket: true},
	}
}

// goodLocal is a region after its cutover: consume local, the policy audits
// and its webhook ignores its own failures, as the chart renders it.
func goodLocal(t *testing.T) *imageFake {
	f := goodImage(t)
	f.consume, f.action, f.webhookFP = "local", "Audit", "Ignore"
	return f
}

// release is the HelmRelease bp-kyverno-policies of the region.
func (f *imageFake) release() obj {
	cp := obj{"bootstrapMode": false}
	if f.consume != "" {
		cp["sovereignConsume"] = f.consume
	}
	return obj{"metadata": kubeMeta(policyWindowNamespace, policyWindowRelease),
		"spec": obj{"values": obj{"compliancePolicies": cp},
			"valuesFrom": []obj{{"kind": "ConfigMap", "name": "sovereign-values"}}}}
}

func (f *imageFake) policy() obj {
	entry := obj{"imageReferences": f.patterns, "mutateDigest": false}
	if f.entryAction != "" {
		entry["failureAction"] = f.entryAction
	}
	exclude := obj{}
	if f.excludeAny != nil {
		exclude["any"] = []obj{{"resources": obj{"namespaces": f.excludeAny}}}
	}
	if f.excludeAll != nil {
		exclude["all"] = []obj{{"resources": obj{"namespaces": f.excludeAll}}}
	}
	spec := obj{"validationFailureAction": f.action, "rules": []obj{
		{"name": "require-labels", "verifyImages": []obj{{"imageReferences": []any{"docker.io/*"}}}},
		{"name": f.rule, "exclude": exclude, "verifyImages": []obj{entry}},
	}}
	if f.webhookFP != "" {
		spec["webhookConfiguration"] = obj{"failurePolicy": f.webhookFP, "timeoutSeconds": 30}
	}
	if f.legacyFP != "" {
		spec["failurePolicy"] = f.legacyFP
	}
	conditions := []obj{}
	if f.ready != "" {
		conditions = kubeConditions("Ready", f.ready)
	}
	return obj{"metadata": obj{"name": "cosign-verified"}, "spec": spec, "status": obj{"conditions": conditions}}
}

// judge is the policy of the fixture.
func (f *imageFake) judge(ns, name, image string) error {
	if text, ok := f.refuse[image]; ok {
		return errors.New(text)
	}
	if !secImageMatches(secImageStrings(f.patterns), image) || f.signed[image] {
		return nil
	}
	for _, x := range append(append([]any{}, f.excludeAny...), f.excludeAll...) {
		if x == ns {
			return nil
		}
	}
	action := f.action
	if f.entryAction != "" {
		action = f.entryAction // the entry wins over the policy
	}
	if !strings.EqualFold(action, "Enforce") {
		return nil
	}
	if f.refusal != "" {
		return errors.New(f.refusal)
	}
	return errors.New(`Error from server: admission webhook "mutate.kyverno.svc-fail" denied the request: resource Pod/` + ns + `/` + name +
		` was blocked due to the following policies cosign-verified: cosign-verify: 'failed to verify image ` + image +
		`: .attestors[0].entries[0].keys: no signatures found'`)
}

func (f *imageFake) kubectl(r kube.Region, _ context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	if f.b != nil && r.ID == "region-b" {
		f = f.b
	}
	line := strings.Join(args, " ")
	switch line {
	case strings.Join([]string{"get", hrResource, policyWindowRelease, "-n", policyWindowNamespace, "-o", "json", "--ignore-not-found"}, " "):
		switch {
		case f.hrErr != nil:
			return nil, f.hrErr
		case f.hrMissing:
			return []byte("\n"), nil
		case f.hrBody != "":
			return []byte(f.hrBody), nil
		}
		return json.Marshal(f.release())
	case "get clusterpolicies.kyverno.io cosign-verified -o json":
		if f.policyErr != nil {
			return nil, f.policyErr
		}
		return json.Marshal(f.policy())
	case "get pods --all-namespaces -o json":
		return []byte(kubeList(f.pods...)), nil
	case "create --dry-run=server -f -":
		body, _ := io.ReadAll(stdin)
		var o kube.Object
		if err := json.Unmarshal(body, &o); err != nil {
			f.t.Fatalf("dry run of no JSON: %s", body)
		}
		cs := o.Objects("spec", "containers")
		if o.Str("kind") != "Pod" || len(cs) != 1 {
			f.t.Fatalf("the probe is not a Pod with one container: %s", body)
		}
		image := cs[0].Str("image")
		f.created = append(f.created, o.Name()+"="+image)
		if o.Get("spec", "securityContext", "runAsNonRoot") != true || cs[0].Get("securityContext", "allowPrivilegeEscalation") != false {
			return nil, errors.New(`pods "x" is forbidden: violates PodSecurity "restricted:latest"`)
		}
		if cs[0].Str("resources", "requests", "cpu") != "10m" || cs[0].Str("resources", "requests", "memory") != "16Mi" {
			return nil, errors.New(`admission webhook "validate.kyverno.svc-fail" denied the request: require-requests-limits: CPU and memory requests are required`)
		}
		return nil, f.judge(o.Namespace(), o.Name(), image)
	}
	f.t.Fatalf("unexpected kubectl %q", line)
	return nil, nil
}

func runImage(t *testing.T, f *imageFake) *runner {
	t.Helper()
	r := runCheck(t, "sec-image", secImageCheck{kubectl: f.kubectl}, &CheckContext{})
	if n := len(r.run.Steps); n != 6 {
		t.Fatalf("%d steps, want 3 per region for two regions", n)
	}
	return r
}

// failedNumbers is the numbers, 1 to 6, of the failed steps of a run.
func failedNumbers(r *runner) []int {
	out := []int{}
	for i, s := range r.run.Steps {
		if s.Status == Fail {
			out = append(out, i+1)
		}
	}
	return out
}

func TestSecImagePasses(t *testing.T) {
	signedThenSig := "sec-g14-signed=" + imgAPI + " sec-g14-unsigned=" + imgAPISig
	cases := []struct {
		name   string
		a, b   func(t *testing.T) *imageFake
		modes  [2]string // the consume evidence of region-a and region-b
		change func(a, b *imageFake)
	}{
		{"origin with no value and origin set, the action in any case", goodImage, goodImage, [2]string{"origin", "origin"},
			func(_, b *imageFake) { b.consume, b.action = "origin", "enforce" }},
		{"local in both regions", goodLocal, goodLocal, [2]string{"local", "local"}, func(_, _ *imageFake) {}},
		{"origin in region-a, local in region-b", goodImage, goodLocal, [2]string{"origin", "local"}, func(_, _ *imageFake) {}},
		{"the policy audits and its entry enforces, under origin", goodImage, goodImage, [2]string{"origin", "origin"},
			func(a, b *imageFake) {
				a.action, a.entryAction, b.action, b.entryAction = "Audit", "Enforce", "Audit", "Enforce"
			}},
		{"the legacy failurePolicy ignores, under local", goodLocal, goodLocal, [2]string{"local", "local"},
			func(a, b *imageFake) { a.webhookFP, a.legacyFP, b.webhookFP, b.legacyFP = "", "Ignore", "", "Ignore" }},
		{"the webhookConfiguration wins over the legacy failurePolicy, under local", goodLocal, goodLocal, [2]string{"local", "local"},
			func(a, b *imageFake) { a.legacyFP, b.legacyFP = "Fail", "Fail" }},
		{"the refusal says no matching signatures, under origin", goodImage, goodImage, [2]string{"origin", "origin"},
			func(a, b *imageFake) {
				a.refusal = `admission webhook "mutate.kyverno.svc-fail" denied the request: cosign-verified: cosign-verify: failed to verify image: no matching signatures: invalid signature`
				b.refusal = a.refusal
			}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, b := tc.a(t), tc.b(t)
			f.b = b
			tc.change(f, b)
			r := runImage(t, f)
			if failed := failedSteps(r); len(failed) != 0 {
				t.Fatalf("failed %q, want no failed step", failed)
			}
			if got := strings.Join(f.created, " ") + " | " + strings.Join(b.created, " "); got != signedThenSig+" | "+signedThenSig {
				t.Errorf("dry runs %q, want the first platform digest in sort order and its signature artefact in each region", got)
			}
			for i, mode := range tc.modes {
				s := r.run.Steps[3*i : 3*i+3]
				if got := s[0].Evidence["consume"]; got != mode {
					t.Errorf("region %d: consume %v, want %s", i+1, got, mode)
				}
				if got := s[1].Evidence["candidates"]; got != 2 {
					t.Errorf("region %d: candidates %v, want the 2 distinct platform digests", i+1, got)
				}
				ev := s[2].Evidence
				want := Evidence{"image": imgAPISig, "refused_by": "cosign-verified"}
				if mode == "local" {
					want = Evidence{"image": imgAPISig, "limit": secImageLimit, "admitted": true}
				}
				if !reflect.DeepEqual(ev, want) {
					t.Errorf("region %d: evidence of the unsigned step %v, want %v", i+1, ev, want)
				}
			}
		})
	}
}

func TestSecImageFails(t *testing.T) {
	enforceRefusal := `Error from server: admission webhook "mutate.kyverno.svc-fail" denied the request: cosign-verified: cosign-verify: 'no signatures found'`
	cases := []struct {
		name   string
		local  bool // region-b starts from goodLocal, else from goodImage
		change func(f *imageFake)
		failed []int // the failed steps of region-b, 1 to 3
		want   []string
	}{
		{"the release cannot be read", false, func(f *imageFake) { f.hrErr = errors.New("connection refused") }, []int{1, 2, 3},
			[]string{"read the HelmRelease flux-system/bp-kyverno-policies: connection refused", "patterns of the policy were not read", "no signed platform image was admitted"}},
		{"the release is missing", false, func(f *imageFake) { f.hrMissing = true }, []int{1, 2, 3},
			[]string{"region region-b has no HelmRelease flux-system/bp-kyverno-policies, so its consume mode is unknown"}},
		{"the release is no JSON", false, func(f *imageFake) { f.hrBody = "{" }, []int{1, 2, 3},
			[]string{"decode the HelmRelease flux-system/bp-kyverno-policies"}},
		{"the consume mode is neither origin nor local", false, func(f *imageFake) { f.consume = "mirror" }, []int{1, 2, 3},
			[]string{`sovereignConsume is "mirror", neither origin nor local`}},
		{"local, and the policy enforces with the webhook failing closed", true, func(f *imageFake) { f.action, f.webhookFP = "Enforce", "" }, []int{1, 3},
			[]string{`under consume local the ClusterPolicy cosign-verified acts as "Enforce", not Audit`, "under consume local the rule only reports, yet the API server refused the unsigned image " + imgAPISig}},
		{"local, and the entry enforces", true, func(f *imageFake) { f.entryAction = "Enforce" }, []int{1, 3},
			[]string{`acts as "Enforce", not Audit`}},
		{"local, and the webhook fails as Fail", true, func(f *imageFake) { f.webhookFP = "Fail" }, []int{1},
			[]string{"under consume local the webhook of the ClusterPolicy cosign-verified fails as Fail, not Ignore"}},
		{"local, and no failurePolicy is set", true, func(f *imageFake) { f.webhookFP = "" }, []int{1},
			[]string{"fails as Fail, not Ignore"}},
		{"local, and the legacy failurePolicy fails as Fail", true, func(f *imageFake) { f.webhookFP, f.legacyFP = "", "Fail" }, []int{1},
			[]string{"fails as Fail, not Ignore"}},
		{"local, and the signed image is refused", true, func(f *imageFake) {
			f.refuse = map[string]string{imgAPI: `Internal error occurred: failed calling webhook "mutate.kyverno.svc-fail": context deadline exceeded`}
		}, []int{2, 3}, []string{"refused the running platform image " + imgAPI, "no signed platform image was admitted"}},
		{"local, and the unsigned image is refused", true, func(f *imageFake) { f.refuse = map[string]string{imgAPISig: enforceRefusal} }, []int{3},
			[]string{"under consume local the rule only reports, yet the API server refused the unsigned image " + imgAPISig}},
		{"origin, and the policy audits", false, func(f *imageFake) { f.action = "Audit" }, []int{1, 3},
			[]string{`under consume origin the ClusterPolicy cosign-verified acts as "Audit", not Enforce`, "admitted the unsigned image " + imgAPISig}},
		{"origin set, and the entry audits", false, func(f *imageFake) { f.consume, f.entryAction = "origin", "Audit" }, []int{1, 3},
			[]string{`acts as "Audit", not Enforce`, "admitted the unsigned image"}},
		{"the policy is not ready", false, func(f *imageFake) { f.ready = "False" }, []int{1}, []string{"cosign-verified is not Ready"}},
		{"the policy has no Ready condition", true, func(f *imageFake) { f.ready = "" }, []int{1}, []string{"cosign-verified is not Ready"}},
		{"the policy is missing", false, func(f *imageFake) {
			f.policyErr = errors.New(`Error from server (NotFound): clusterpolicies.kyverno.io "cosign-verified" not found`)
		}, []int{1, 2, 3}, []string{"read the ClusterPolicy cosign-verified", "patterns of the policy were not read", "no signed platform image was admitted"}},
		{"another rule", false, func(f *imageFake) { f.rule = "verify-other" }, []int{1, 2, 3},
			[]string{"has no rule cosign-verify with image patterns"}},
		{"default is skipped by exclude.any", false, func(f *imageFake) { f.excludeAny = append(f.excludeAny, "default") }, []int{1, 3},
			[]string{"skips namespace default", "admitted the unsigned image"}},
		{"default is skipped by exclude.all", false, func(f *imageFake) { f.excludeAll = []any{"default"} }, []int{1, 3},
			[]string{"skips namespace default"}},
		{"default is skipped under local", true, func(f *imageFake) { f.excludeAll = []any{"default"} }, []int{1},
			[]string{"skips namespace default"}},
		{"no running platform image", false, func(f *imageFake) { f.pods = f.pods[1:2] }, []int{2, 3},
			[]string{"nothing was measured", "no signed platform image was admitted"}},
		{"the platform image is not signed", false, func(f *imageFake) { f.signed = nil }, []int{2, 3},
			[]string{"refused the running platform image " + imgAPI, "no signed platform image was admitted"}},
		{"the refusal is by another policy", false, func(f *imageFake) {
			f.refusal = `admission webhook "validate.kyverno.svc-fail" denied the request: image-tag-pinned: tag sha256-x.sig is not allowed`
		}, []int{3}, []string{"not by cosign-verified for a missing signature"}},
		{"another policy refuses for a signature", false, func(f *imageFake) {
			f.refusal = `admission webhook "mutate.kyverno.svc-fail" denied the request: verify-third-party: verify: no signatures found`
		}, []int{3}, []string{"not by cosign-verified for a missing signature"}},
		{"the registry is unreachable, so the refusal fails closed", false, func(f *imageFake) {
			f.refusal = `denied the request: cosign-verified: cosign-verify: failed to verify image: GET https://ghcr.io/v2/: dial tcp: i/o timeout`
		}, []int{3}, []string{"not by cosign-verified for a missing signature"}},
		{"the artefact is out of the patterns", false, func(f *imageFake) { f.patterns = []any{"ghcr.io/openova-io/*@sha256:*"} }, []int{3},
			[]string{"the artefact " + imgAPISig + " matches no pattern of the policy"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := goodImage(t)
			f.b = goodImage(t) // only region-b changes: each region is judged on its own answers
			if tc.local {
				f.b = goodLocal(t)
			}
			tc.change(f.b)
			r := runImage(t, f)
			want := []int{}
			for _, n := range tc.failed {
				want = append(want, n+3)
			}
			failed := failedSteps(r)
			if got := failedNumbers(r); !slices.Equal(got, want) {
				t.Fatalf("failed steps %v, want %v of region-b alone; failed: %q", got, want, failed)
			}
			all := strings.Join(failed, "\n")
			for _, w := range tc.want {
				if !strings.Contains(all, w) {
					t.Errorf("no failed step says %q; failed: %q", w, failed)
				}
			}
		})
	}
}

func TestSecImageNoRegion(t *testing.T) {
	f := goodImage(t)
	if err := (secImageCheck{kubectl: f.kubectl}).Run(context.Background(), &CheckContext{}, nil); err == nil || err.Error() != "the run has no region" {
		t.Fatalf("Run with no region = %v; want the run has no region", err)
	}
}

func TestSecImageMatches(t *testing.T) {
	cases := []struct {
		pattern, ref string
		want         bool
	}{
		{"ghcr.io/openova-io/*", imgAPI, true},
		{"ghcr.io/openova-io/openova/*", imgAPISig, true},
		{"ghcr.io/openova-io/openova/catalyst-ap?@*", imgAPI, true},
		{"ghcr.io/openova-io/openova/catalyst-a?@*", imgAPI, false},
		{"ghcr.io/openova-io/openova/*", "ghcrXio/openova-io/openova/catalyst-api@sha256:" + imgDigestA, false},
		{"openova-io/*", imgAPI, false},
		{"ghcr.io/openova-io/openova/catalyst-api", imgAPI, false},
		{"registry.k8s.io/*", imgAPI, false},
	}
	for _, tc := range cases {
		if got := secImageMatches([]string{tc.pattern}, tc.ref); got != tc.want {
			t.Errorf("secImageMatches(%q, %q) = %v, want %v", tc.pattern, tc.ref, got, tc.want)
		}
	}
}

func TestSecImagePod(t *testing.T) {
	b, err := secImagePod("p", imgAPI)
	if err != nil {
		t.Fatal(err)
	}
	var o kube.Object
	if err := json.Unmarshal(b, &o); err != nil {
		t.Fatal(err)
	}
	c := o.Objects("spec", "containers")[0]
	got := fmt.Sprint(o.Namespace(), o.Str("spec", "securityContext", "seccompProfile", "type"), c.Str("image"),
		c.Get("securityContext", "readOnlyRootFilesystem"), o.Get("spec", "automountServiceAccountToken"),
		c.Str("resources", "requests", "cpu"), c.Str("resources", "requests", "memory"), c.Str("resources", "limits", "memory"))
	if want := fmt.Sprint("default", "RuntimeDefault", imgAPI, true, false, "10m", "16Mi", "64Mi"); got != want {
		t.Errorf("the probe Pod is not the restricted, bounded probe: %s", b)
	}
}

func TestSecImageRegistered(t *testing.T) {
	c, ok := registry[secImageID].(secImageCheck)
	if !ok || reflect.ValueOf(c.kubectl).Pointer() != reflect.ValueOf(kube.Region.Run).Pointer() {
		t.Fatalf("SEC-G14 is registered as %#v, want a secImageCheck whose kubectl is kube.Region.Run", registry[secImageID])
	}
}
