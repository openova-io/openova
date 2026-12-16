package suite

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check SEC-G14, unsigned platform image refused at admission where the
// verifier can reach what it verifies. The legacy ClusterPolicy cosign-verified
// of bp-kyverno-policies verifies the cosign signature of every image whose
// name matches one of its patterns, at the registry that name names. The check
// reads first the consume mode the HelmRelease bp-kyverno-policies sets,
// spec.values.compliancePolicies.sovereignConsume: absent is origin, the
// chart's default; any value but origin and local fails the region. The values
// of the release win over its values documents in the merge, so a mode set only
// in a document reads as origin and fails the region rather than passes it. In
// every region the check records three steps:
//
//  1. the policy is Ready, its rule does not skip the probe namespace default,
//     and it acts as the mode demands: under origin Enforce; under local Audit
//     with the webhook's failurePolicy Ignore, since a Sovereign after its
//     cutover keeps the images' original names and the registry they name is
//     out of its reach. The failureAction of a verifyImages entry wins over the
//     policy's action; the webhookConfiguration's failurePolicy wins over the
//     policy's own, and with neither it is Fail;
//  2. a server-side dry run of a Pod in namespace default whose image is a
//     platform image running in the region, named by its digest
//     (<repo>@sha256:<hex>), is admitted in both modes: the image is signed.
//     The image is kept for the next step only once it is admitted;
//  3. a server-side dry run of the same Pod whose image is the signature
//     artefact of that digest (<repo>:sha256-<hex>.sig). The artefact exists
//     wherever the signed image exists and carries no signature of its own, so
//     it is an unsigned platform image by construction. Under origin it is
//     refused by cosign-verified with "no signatures found" or "no matching
//     signatures"; a refusal for any other reason, a registry error included,
//     is no proof. Under local it is admitted: the rule only reports there,
//     and the step records the limit secImageLimit says.
//
// A platform image is one whose name matches a pattern of the policy. The
// check takes the first in sort order of the digests the kubelets report in
// the pods' container statuses; with none, nothing was measured and step 2
// fails. A dry run stores nothing.
const secImageID = "SEC-G14"

const (
	secImageRule      = "cosign-verify" // the verifyImages rule of the policy
	secImageNamespace = "default"       // the probe namespace; the rule must judge it
	secImageSigned    = "sec-g14-signed"
	secImageUnsigned  = "sec-g14-unsigned"
	secImageOrigin    = "origin" // the images are read from the registry their names name
	secImageLocal     = "local"  // the images are read from the Sovereign's own registry
)

// secImageLimit is the limit the check records where the rule only reports.
const secImageLimit = "On a Sovereign after its cutover the image-signature rule only reports. " +
	"Verifying a platform image there needs the verifier to read the image and its signature from the Sovereign's own registry " +
	"under the image's original name; nothing in the platform does that today (no mirror in the admission controller; " +
	"the rule's alternate repository moves only the signature, not the image lookup). " +
	"The signatures ARE in the own registry (the closure copy brings the .sig tags, same path). " +
	"This needs a design and its own story."

// secImageDigest is a digest-pinned image reference, the shape of a
// container status imageID once its runtime prefix is cut.
var secImageDigest = regexp.MustCompile(`^([a-z0-9][^@\s]*)@sha256:([0-9a-f]{64})$`)

type secImageCheck struct{ kubectl kubectlFunc }

func init() { RegisterCheck(secImageCheck{kubectl: kube.Region.Run}) }

func (secImageCheck) ID() string { return secImageID }

// secImageRegion is what one region's steps hand to the next.
type secImageRegion struct {
	consume  string   // the consume mode of the release; "" until it is read
	patterns []string // the imageReferences of the rule; nil until the policy is read
	repo     string   // the admitted platform image, without digest
	digest   string   // its sha256 hex
}

func (c secImageCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	if len(cc.Regions) == 0 {
		return errors.New("the run has no region")
	}
	n := 0
	step := func(name string, fn func(ev Evidence) error) {
		n++
		checkStep(rec, secImageID, n, name, fn)
	}
	for _, region := range cc.Regions {
		st := &secImageRegion{}
		step("the policy "+engineImageVerifier+" acts as the consume mode of region "+region.ID+" demands, in namespace "+secImageNamespace, func(ev Evidence) error {
			return c.policy(ctx, region, ev, st)
		})
		step("a signed platform image is admitted in namespace "+secImageNamespace+" of region "+region.ID, func(ev Evidence) error {
			return c.signed(ctx, region, ev, st)
		})
		step("an unsigned platform image is refused by "+engineImageVerifier+" under origin, admitted under local, in region "+region.ID, func(ev Evidence) error {
			return c.unsigned(ctx, region, ev, st)
		})
	}
	return nil
}

// consume reads the consume mode the release of the chart sets.
func (c secImageCheck) consume(ctx context.Context, region kube.Region) (string, error) {
	out, err := c.kubectl(region, ctx, nil, "get", hrResource, policyWindowRelease, "-n", policyWindowNamespace, "-o", "json", "--ignore-not-found")
	if err != nil {
		return "", fmt.Errorf("read the HelmRelease %s/%s: %v", policyWindowNamespace, policyWindowRelease, err)
	}
	if strings.TrimSpace(string(out)) == "" {
		return "", fmt.Errorf("region %s has no HelmRelease %s/%s, so its consume mode is unknown", region.ID, policyWindowNamespace, policyWindowRelease)
	}
	var hr kube.Object
	if err := json.Unmarshal(out, &hr); err != nil {
		return "", fmt.Errorf("decode the HelmRelease %s/%s: %v", policyWindowNamespace, policyWindowRelease, err)
	}
	mode := cmp.Or(hr.Str("spec", "values", "compliancePolicies", "sovereignConsume"), secImageOrigin)
	if mode != secImageOrigin && mode != secImageLocal {
		return "", fmt.Errorf("spec.values.compliancePolicies.sovereignConsume is %q, neither %s nor %s", mode, secImageOrigin, secImageLocal)
	}
	return mode, nil
}

// policy reads the consume mode, then the ClusterPolicy, and keeps its
// patterns for the next steps, also when it fails on the action, so the
// admission steps still measure.
func (c secImageCheck) policy(ctx context.Context, region kube.Region, ev Evidence, st *secImageRegion) error {
	mode, err := c.consume(ctx, region)
	if err != nil {
		return err
	}
	st.consume, ev["consume"] = mode, mode
	out, err := c.kubectl(region, ctx, nil, "get", "clusterpolicies.kyverno.io", engineImageVerifier, "-o", "json")
	if err != nil {
		return fmt.Errorf("read the ClusterPolicy %s: %v", engineImageVerifier, err)
	}
	var p kube.Object
	if err := json.Unmarshal(out, &p); err != nil {
		return fmt.Errorf("decode the ClusterPolicy %s: %v", engineImageVerifier, err)
	}
	var excluded []string
	action := p.Str("spec", "validationFailureAction")
	failurePolicy := cmp.Or(p.Str("spec", "webhookConfiguration", "failurePolicy"), p.Str("spec", "failurePolicy"), "Fail")
	for _, rule := range p.Objects("spec", "rules") {
		if rule.Str("name") != secImageRule {
			continue
		}
		for _, v := range rule.Objects("verifyImages") {
			st.patterns = append(st.patterns, secImageStrings(v.Get("imageReferences"))...)
			if a := v.Str("failureAction"); a != "" {
				action = a // a per-entry action overrides the policy's
			}
		}
		for _, join := range []string{"any", "all"} {
			for _, f := range rule.Objects("exclude", join) {
				excluded = append(excluded, secImageStrings(f.Get("resources", "namespaces"))...)
			}
		}
	}
	ev["action"], ev["failure_policy"], ev["patterns"] = action, failurePolicy, st.patterns
	if len(st.patterns) == 0 {
		return fmt.Errorf("the ClusterPolicy %s has no rule %s with image patterns", engineImageVerifier, secImageRule)
	}
	if status, reason, msg, _ := p.Condition("Ready"); status != "True" { // no condition reads as status ""
		return fmt.Errorf("the ClusterPolicy %s is not Ready (%s %s): its webhook may not judge the probe", engineImageVerifier, reason, msg)
	}
	for _, ns := range excluded {
		if ns == secImageNamespace {
			return fmt.Errorf("the rule %s skips namespace %s, so the probe proves nothing", secImageRule, secImageNamespace)
		}
	}
	if mode == secImageLocal {
		if !strings.EqualFold(action, "Audit") {
			return fmt.Errorf("under consume local the ClusterPolicy %s acts as %q, not Audit: it would refuse platform images where the registry their names name is out of reach", engineImageVerifier, action)
		}
		if failurePolicy != "Ignore" {
			return fmt.Errorf("under consume local the webhook of the ClusterPolicy %s fails as %s, not Ignore: a registry out of reach would refuse platform images", engineImageVerifier, failurePolicy)
		}
		return nil
	}
	if !strings.EqualFold(action, "Enforce") {
		return fmt.Errorf("under consume origin the ClusterPolicy %s acts as %q, not Enforce: an unsigned image is only reported", engineImageVerifier, action)
	}
	return nil
}

// signed picks the running platform image and asks for its admission by
// digest; only an admitted image is handed to the next step.
func (c secImageCheck) signed(ctx context.Context, region kube.Region, ev Evidence, st *secImageRegion) error {
	if len(st.patterns) == 0 {
		return errors.New("the image patterns of the policy were not read, so no platform image can be chosen")
	}
	out, err := c.kubectl(region, ctx, nil, "get", "pods", "--all-namespaces", "-o", "json")
	if err != nil {
		return fmt.Errorf("list the pods: %v", err)
	}
	var l kube.List
	if err := json.Unmarshal(out, &l); err != nil {
		return fmt.Errorf("decode the pod list: %v", err)
	}
	seen := map[string]bool{}
	var found []string
	for _, pod := range l.Items {
		for _, cs := range pod.Objects("status", "containerStatuses") {
			id := cs.Str("imageID")
			if i := strings.Index(id, "://"); i >= 0 {
				id = id[i+3:] // docker-pullable:// and the like
			}
			if secImageDigest.MatchString(id) && secImageMatches(st.patterns, id) && !seen[id] {
				seen[id] = true
				found = append(found, id)
			}
		}
	}
	ev["candidates"] = len(found)
	if len(found) == 0 {
		return fmt.Errorf("no running container reports a digest of an image matching %s: nothing was measured", strings.Join(st.patterns, ", "))
	}
	sort.Strings(found)
	ev["image"] = found[0]
	if _, err := c.dryRun(ctx, region, secImageSigned, found[0]); err != nil {
		return fmt.Errorf("the API server refused the running platform image %s: %v", found[0], err)
	}
	m := secImageDigest.FindStringSubmatch(found[0])
	st.repo, st.digest = m[1], m[2]
	return nil
}

// unsigned asks for the admission of the signature artefact of the admitted
// digest. Under origin it passes only on a refusal by the policy for a missing
// signature; under local only on an admission, and it records the limit.
func (c secImageCheck) unsigned(ctx context.Context, region kube.Region, ev Evidence, st *secImageRegion) error {
	if st.repo == "" {
		return errors.New("no signed platform image was admitted, so its unsigned artefact is unknown")
	}
	image := st.repo + ":sha256-" + st.digest + ".sig"
	ev["image"] = image
	if !secImageMatches(st.patterns, image) {
		return fmt.Errorf("the artefact %s matches no pattern of the policy", image)
	}
	_, err := c.dryRun(ctx, region, secImageUnsigned, image)
	if st.consume == secImageLocal {
		ev["limit"] = secImageLimit
		if err != nil {
			return fmt.Errorf("under consume local the rule only reports, yet the API server refused the unsigned image %s: %v", image, err)
		}
		ev["admitted"] = true
		return nil
	}
	if err == nil {
		return fmt.Errorf("the API server admitted the unsigned image %s", image)
	}
	msg := err.Error()
	if !strings.Contains(msg, engineImageVerifier) || (!strings.Contains(msg, "no signatures found") && !strings.Contains(msg, "no matching signatures")) {
		return fmt.Errorf("the dry run failed, but not by %s for a missing signature: %v", engineImageVerifier, err)
	}
	ev["refused_by"] = engineImageVerifier
	return nil
}

func (c secImageCheck) dryRun(ctx context.Context, region kube.Region, name, image string) ([]byte, error) {
	pod, err := secImagePod(name, image)
	if err != nil {
		return nil, err
	}
	return c.kubectl(region, ctx, strings.NewReader(string(pod)), "create", "--dry-run=server", "-f", "-")
}

// secImagePod is the probe Pod: unprivileged and bounded, so that no other
// policy has a reason to refuse it; it is never stored.
func secImagePod(name, image string) ([]byte, error) {
	return json.Marshal(map[string]any{
		"apiVersion": "v1", "kind": "Pod",
		"metadata": map[string]any{"name": name, "namespace": secImageNamespace,
			"labels": map[string]string{"app.kubernetes.io/name": name}},
		"spec": map[string]any{
			"restartPolicy": "Never", "automountServiceAccountToken": false, "enableServiceLinks": false,
			"securityContext": map[string]any{"runAsNonRoot": true, "runAsUser": 65534, "runAsGroup": 65534,
				"seccompProfile": map[string]any{"type": "RuntimeDefault"}},
			"containers": []any{map[string]any{
				"name": "probe", "image": image,
				"securityContext": map[string]any{"allowPrivilegeEscalation": false, "readOnlyRootFilesystem": true,
					"capabilities": map[string]any{"drop": []string{"ALL"}}},
				"resources": map[string]any{"requests": map[string]any{"cpu": "10m", "memory": "16Mi"},
					"limits": map[string]any{"memory": "64Mi"}},
			}},
		},
	})
}

// secImageMatches reports whether ref matches one of the patterns the way
// Kyverno matches imageReferences: * stands for any run of characters, the
// slash included, and ? for one character.
func secImageMatches(patterns []string, ref string) bool {
	for _, p := range patterns {
		expr := strings.NewReplacer(`\*`, `.*`, `\?`, `.`).Replace(regexp.QuoteMeta(p))
		if ok, _ := regexp.MatchString("^"+expr+"$", ref); ok {
			return true
		}
	}
	return false
}

// secImageStrings returns the strings of a JSON list.
func secImageStrings(v any) []string {
	list, _ := v.([]any)
	out := make([]string, 0, len(list))
	for _, x := range list {
		if s, ok := x.(string); ok {
			out = append(out, s)
		}
	}
	return out
}
