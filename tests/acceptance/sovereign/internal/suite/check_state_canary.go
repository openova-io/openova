package suite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check CLD-G05, unit Workspace state is in the bucket and is ciphertext; no
// state Secret exists (CLD-171; contract C6, docs/contracts/
// c6-crossplane-conventions.md, sections State, State protection and Canary).
//
// The Workspaces of the ClusterProviderConfig cloud live in the primary
// region only: the Flux Kustomization infrastructure-config that applies
// them, with the canary, is the primary's
// (clusters/_template/root/base-primary/infrastructure-providers.yaml). So, in
// the primary region, the first of the run:
//
//  1. ClusterProviderConfig cloud keeps state in the s3 back end, key
//     terraform.tfstate under workspace_key_prefix tofu-state, with a bucket,
//     a region and an endpoint;
//  2. the canary Workspace catalyst-infra/state-canary names that
//     ClusterProviderConfig and is Synced=True and Ready=True;
//  3. the canary's state object tofu-state/<external name>/terraform.tfstate,
//     read through the S3 API from inside the provider pod (the pod that
//     writes it, with the bucket's key pair it holds), is OpenTofu's encrypted
//     form: encrypted_data, the data key wrapped under the key provider
//     key_provider.openbao.sovereign, no resources, and not the canary's
//     marker in the clear;
//  4. no Secret is named as the kubernetes back end names a state
//     (tfstate-<external name>-<suffix>) for any Workspace of that
//     ClusterProviderConfig.
//
// The check reads with kubectl get, and runs one read of the bucket (curl
// with the S3 signature) in the provider pod with kubectl exec. It writes
// nothing.
const stateCanaryID = "CLD-G05"

const (
	stateConfig        = "cloud"
	stateCanaryNS      = "catalyst-infra"
	stateCanaryName    = "state-canary"
	stateCanaryMarker  = "cld-g05-plaintext-marker" // the canary's input (clusters/_template/infrastructure/base/state-canary.yaml)
	stateKeyMeta       = "key_provider.openbao.sovereign"
	stateProviderNS    = "crossplane-system"
	stateProviderPods  = "pkg.crossplane.io/provider=provider-opentofu"
	stateContainer     = "package-runtime"
	stateWorkspaces    = "workspaces.opentofu.m.upbound.io"
	stateConfigs       = "clusterproviderconfigs.opentofu.m.upbound.io"
	stateExternalName  = "crossplane.io/external-name"
	stateObjectPrefix  = "tofu-state"
	stateObjectKey     = "terraform.tfstate"
	stateSecretPrefix  = "tfstate-"
	stateReadScript    = `curl -sS --fail --max-time 30 --aws-sigv4 "aws:amz:$1:s3" --user "$AWS_ACCESS_KEY_ID:$AWS_SECRET_ACCESS_KEY" "$2"`
	stateBackendNeeded = `backend "s3"`
)

var (
	stateSetting  = regexp.MustCompile(`(?m)^\s*([a-z_]+)\s*=\s*"([^"]*)"\s*$`)
	stateEndpoint = regexp.MustCompile(`(?m)^\s*endpoints\s*=\s*\{\s*s3\s*=\s*"([^"]+)"\s*\}\s*$`)
)

type stateCanaryCheck struct{ kubectl kubectlFunc }

func init() { RegisterCheck(stateCanaryCheck{kubectl: kube.Region.Run}) }

func (stateCanaryCheck) ID() string { return stateCanaryID }

// stateBucket is the back end of ClusterProviderConfig cloud as step 1 read it.
type stateBucket struct{ bucket, region, endpoint string }

func (c stateCanaryCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	if len(cc.Regions) == 0 {
		return errors.New("the run has no region")
	}
	region := cc.Regions[0]
	var bucket stateBucket
	var external string
	okBucket := checkStep(rec, stateCanaryID, 1, "ClusterProviderConfig "+stateConfig+" keeps Workspace state in the s3 back end under "+stateObjectPrefix+"/ in the primary region "+region.ID,
		func(ev Evidence) (err error) { bucket, err = c.backend(ctx, region, ev); return err })
	okCanary := checkStep(rec, stateCanaryID, 2, "the canary Workspace "+stateCanaryNS+"/"+stateCanaryName+" of ClusterProviderConfig "+stateConfig+" is Synced and Ready",
		func(ev Evidence) (err error) { external, err = c.canary(ctx, region, ev); return err })
	if okBucket && okCanary {
		checkStep(rec, stateCanaryID, 3, "the canary's state object in the bucket is ciphertext of the key provider openbao",
			func(ev Evidence) error { return c.object(ctx, region, bucket, external, ev) })
	} else {
		rec.Skip(fmt.Sprintf("%s.%d", stateCanaryID, 3), "the canary's state object in the bucket is ciphertext of the key provider openbao",
			"steps 1 and 2 must pass first: without the bucket and the canary's external name there is no object to read")
	}
	checkStep(rec, stateCanaryID, 4, "no Secret holds the state of a Workspace of ClusterProviderConfig "+stateConfig,
		func(ev Evidence) error { return c.noStateSecret(ctx, region, ev) })
	return nil
}

func (c stateCanaryCheck) get(ctx context.Context, region kube.Region, args ...string) (kube.Object, error) {
	out, err := c.kubectl(region, ctx, nil, args...)
	if err != nil {
		return nil, err
	}
	var o kube.Object
	if err := json.Unmarshal(out, &o); err != nil {
		return nil, fmt.Errorf("kubectl %s did not print JSON: %v", strings.Join(args, " "), err)
	}
	return o, nil
}

func (c stateCanaryCheck) backend(ctx context.Context, region kube.Region, ev Evidence) (stateBucket, error) {
	cpc, err := c.get(ctx, region, "get", stateConfigs, stateConfig, "-o", "json")
	if err != nil {
		return stateBucket{}, err
	}
	conf := cpc.Str("spec", "configuration")
	set := map[string]string{}
	for _, m := range stateSetting.FindAllStringSubmatch(conf, -1) {
		set[m[1]] = m[2]
	}
	b := stateBucket{bucket: set["bucket"], region: set["region"]}
	if m := stateEndpoint.FindStringSubmatch(conf); m != nil {
		b.endpoint = m[1]
	}
	ev["bucket"], ev["bucket_region"], ev["endpoint"], ev["workspace_key_prefix"] = b.bucket, b.region, b.endpoint, set["workspace_key_prefix"]
	var faults []string
	if strings.Count(conf, "backend \"") != 1 || !strings.Contains(conf, stateBackendNeeded) {
		faults = append(faults, "its configuration declares no single back end "+stateBackendNeeded)
	}
	if set["workspace_key_prefix"] != stateObjectPrefix || set["key"] != stateObjectKey {
		faults = append(faults, fmt.Sprintf("its state key is %q under workspace_key_prefix %q, want %q under %q", set["key"], set["workspace_key_prefix"], stateObjectKey, stateObjectPrefix))
	}
	if b.bucket == "" || b.region == "" || !strings.HasPrefix(b.endpoint, "http") || strings.Contains(conf, "${") {
		faults = append(faults, fmt.Sprintf("its bucket %q, region %q or endpoint %q is empty or not substituted", b.bucket, b.region, b.endpoint))
	}
	if len(faults) > 0 {
		return b, errors.New("ClusterProviderConfig " + stateConfig + ": " + strings.Join(faults, "; "))
	}
	return b, nil
}

func (c stateCanaryCheck) canary(ctx context.Context, region kube.Region, ev Evidence) (string, error) {
	w, err := c.get(ctx, region, "-n", stateCanaryNS, "get", stateWorkspaces, stateCanaryName, "-o", "json")
	if err != nil {
		return "", err
	}
	external := w.Str("metadata", "annotations", stateExternalName)
	ref := w.Str("spec", "providerConfigRef", "kind") + "/" + w.Str("spec", "providerConfigRef", "name")
	ev["external_name"], ev["provider_config"] = external, ref
	var faults []string
	if ref != "ClusterProviderConfig/"+stateConfig {
		faults = append(faults, "it names "+ref+", not ClusterProviderConfig/"+stateConfig)
	}
	if external == "" {
		faults = append(faults, "it has no annotation "+stateExternalName)
	}
	if why := crossplaneSyncedReady(w); why != "" {
		faults = append(faults, "it "+why)
	}
	if len(faults) > 0 {
		return external, errors.New("Workspace " + stateCanaryNS + "/" + stateCanaryName + ": " + strings.Join(faults, "; "))
	}
	return external, nil
}

// object reads the canary's state object from inside the provider pod.
func (c stateCanaryCheck) object(ctx context.Context, region kube.Region, b stateBucket, external string, ev Evidence) error {
	pods, err := c.get(ctx, region, "-n", stateProviderNS, "get", "pods", "-l", stateProviderPods, "--field-selector", "status.phase=Running", "-o", "json")
	if err != nil {
		return err
	}
	var running []string
	for _, p := range pods.Objects("items") {
		running = append(running, p.Name())
	}
	sort.Strings(running)
	if len(running) == 0 {
		return fmt.Errorf("namespace %s has no Running pod with the label %s: nothing could read the bucket", stateProviderNS, stateProviderPods)
	}
	object := stateObjectPrefix + "/" + external + "/" + stateObjectKey
	url := strings.TrimSuffix(b.endpoint, "/") + "/" + b.bucket + "/" + object
	ev["pod"], ev["object"] = running[0], object
	out, err := c.kubectl(region, ctx, nil, "-n", stateProviderNS, "exec", running[0], "-c", stateContainer, "--", "sh", "-c", stateReadScript, "sh", b.region, url)
	if err != nil {
		return fmt.Errorf("the object %s of bucket %s could not be read from pod %s: %v", object, b.bucket, running[0], err)
	}
	ev["object_bytes"] = len(out)
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(out, &doc); err != nil {
		return fmt.Errorf("the object %s is not JSON (%v), so it is no OpenTofu state at all", object, err)
	}
	var meta map[string]json.RawMessage
	_ = json.Unmarshal(doc["meta"], &meta)
	keys := make([]string, 0, len(doc))
	for k := range doc {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	ev["object_keys"] = keys
	var faults []string
	if _, ok := doc["encrypted_data"]; !ok {
		faults = append(faults, "it has no encrypted_data")
	}
	if meta[stateKeyMeta] == nil {
		faults = append(faults, "its meta wraps no data key under "+stateKeyMeta)
	}
	if doc["resources"] != nil {
		faults = append(faults, "it lists resources in the clear")
	}
	if strings.Contains(string(out), stateCanaryMarker) {
		faults = append(faults, "it holds the canary's marker "+stateCanaryMarker+" in the clear")
	}
	if len(faults) > 0 {
		return fmt.Errorf("the state object %s is not ciphertext: %s", object, strings.Join(faults, "; "))
	}
	return nil
}

func (c stateCanaryCheck) noStateSecret(ctx context.Context, region kube.Region, ev Evidence) error {
	list, err := c.get(ctx, region, "get", stateWorkspaces, "-A", "-o", "json")
	if err != nil {
		return err
	}
	var externals []string
	for _, w := range list.Objects("items") {
		if w.Str("spec", "providerConfigRef", "kind") == "ClusterProviderConfig" && w.Str("spec", "providerConfigRef", "name") == stateConfig {
			externals = append(externals, w.Str("metadata", "annotations", stateExternalName))
		}
	}
	sort.Strings(externals)
	ev["workspaces"] = externals
	if len(externals) == 0 {
		return errors.New("no Workspace names ClusterProviderConfig " + stateConfig + ": nothing was measured")
	}
	out, err := c.kubectl(region, ctx, nil, "get", "secrets", "-A", "--no-headers", "-o", "custom-columns=NAMESPACE:.metadata.namespace,NAME:.metadata.name")
	if err != nil {
		return err
	}
	var found []string
	for _, l := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		f := strings.Fields(l)
		if len(f) != 2 || !strings.HasPrefix(f[1], stateSecretPrefix) {
			continue
		}
		for _, x := range externals {
			if x != "" && (f[1] == stateSecretPrefix+x || strings.HasPrefix(f[1], stateSecretPrefix+x+"-")) {
				found = append(found, f[0]+"/"+f[1])
			}
		}
	}
	ev["state_secrets"] = found
	if len(found) > 0 {
		return fmt.Errorf("%d Secrets hold the state of a Workspace of ClusterProviderConfig %s: %s", len(found), stateConfig, strings.Join(found, ", "))
	}
	return nil
}
