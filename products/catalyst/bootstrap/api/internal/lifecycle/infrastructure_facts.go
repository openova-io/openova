// The facts of a Sovereign reach the cluster of every region (CLD-173).
//
// The output day2_facts of the provider module exists only in the OpenTofu
// state of the deployment, on the parent. When a deployment is handed over,
// the step that applies the adoption claims from that state (handler file
// post_handover_adoption_apply.go) calls DeliverInfrastructureFacts, which
// writes ConfigMap catalyst-infra/infrastructure-facts into each cluster of
// the deployment that the parent's cluster cache holds, as the network
// registry is delivered (network_registry.go). Its key facts.auto.tfvars.json
// is the variables file every unit Workspace reads (contract C6,
// docs/contracts/c6-crossplane-conventions.md): the keys of day2_facts plus
// region_code, sovereign_fqdn and deployment_id.
//
// Each value has one source:
//   - the keys of day2_facts: the module, read from the state. A per-region
//     fact is a JSON object from the region code to the value of that region.
//   - region_code: the cluster itself. Its ConfigMap
//     flux-system/sovereign-variables holds CLUSTER_MESH_NAME and
//     CLUSTER_MESH_ID, which its first boot wrote from the module values that
//     are also the clusterName and clusterID of its region in the output
//     network_registry. The code is that of the one region of the registry
//     with both. No code is defaulted, and none is taken from another region.
//   - sovereign_fqdn: the same ConfigMap of the cluster, key SOVEREIGN_FQDN.
//   - deployment_id: the deployment whose state is delivered; the cluster's
//     SOVEREIGN_DEPLOYMENT_ID must name it.
//
// A cluster whose facts are refused gets no ConfigMap and a line that says
// why; the other clusters are not held up. The writer is this step until the
// hand-over writes the ConfigMap (SOV-420); nothing else writes it.
package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
)

// The ConfigMap of the facts, its key, and the ConfigMap of a region's
// variables (contract C5) that names the region.
const (
	InfrastructureFactsNamespace = "catalyst-infra"
	InfrastructureFactsName      = "infrastructure-facts"
	InfrastructureFactsKey       = "facts.auto.tfvars.json"
	infrastructureFactsManager   = "catalyst-api/infrastructure-facts"
	regionVariablesNamespace     = "flux-system"
	regionVariablesName          = "sovereign-variables"
)

// ErrNoInfrastructureFacts: the state was written by a module without the output.
var ErrNoInfrastructureFacts = errors.New("the OpenTofu state holds no output day2_facts")

// factRule says how the post-hand-over step judges one key of day2_facts:
// perRegion when the value is a JSON object from the region code to the
// value of that region, mayBeEmpty when an empty value means that the pack's
// cloud has no such object (the local pack has no security groups and no key
// pairs).
type factRule struct{ perRegion, mayBeEmpty bool }

// factRules are the keys every module's output day2_facts carries
// (infra/providers/PROVIDER-INTERFACE.md section 2). A module may add keys;
// they are delivered as they are.
var factRules = map[string]factRule{
	"network_ids_json":        {perRegion: true},
	"subnet_ids_json":         {perRegion: true},
	"security_group_ids_json": {perRegion: true, mayBeEmpty: true},
	"k3s_server_url":          {perRegion: true},
	"keypair_name":            {mayBeEmpty: true},
	"image_ref":               {},
	"name_prefix":             {},
}

// InfrastructureFactKeys returns the keys every module's output day2_facts
// carries, sorted. The conformance test holds every provider pack to them.
func InfrastructureFactKeys() []string {
	keys := make([]string, 0, len(factRules))
	for k := range factRules {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// InfrastructureFactsFromState returns the value of the output day2_facts of
// an OpenTofu state file. It is refused when a key of factRules is absent,
// when a plain key that may not be empty is empty, or when a per-region key
// is not a JSON object of strings.
func InfrastructureFactsFromState(state []byte) (map[string]string, error) {
	var st struct {
		Outputs map[string]struct {
			Value json.RawMessage `json:"value"`
		} `json:"outputs"`
	}
	if err := json.Unmarshal(state, &st); err != nil {
		return nil, fmt.Errorf("read the OpenTofu state: %w", err)
	}
	out, ok := st.Outputs["day2_facts"]
	if !ok {
		return nil, ErrNoInfrastructureFacts
	}
	var facts map[string]string
	if err := json.Unmarshal(out.Value, &facts); err != nil || facts == nil {
		return nil, fmt.Errorf("output day2_facts is not a map of strings")
	}
	for _, key := range []string{"deployment_id", "region_code", "sovereign_fqdn"} {
		if _, ok := facts[key]; ok {
			return nil, fmt.Errorf("output day2_facts has key %s, which the post-hand-over step writes", key)
		}
	}
	for _, key := range InfrastructureFactKeys() {
		value, ok := facts[key]
		rule := factRules[key]
		switch {
		case !ok:
			return nil, fmt.Errorf("output day2_facts has no key %s", key)
		case rule.perRegion:
			if _, err := regionFacts(key, value); err != nil {
				return nil, err
			}
		case value == "" && !rule.mayBeEmpty:
			return nil, fmt.Errorf("key %s of output day2_facts is empty", key)
		}
	}
	return facts, nil
}

// regionFacts decodes the per-region fact key.
func regionFacts(key, value string) (map[string]string, error) {
	var byRegion map[string]string
	if err := json.Unmarshal([]byte(value), &byRegion); err != nil || byRegion == nil {
		return nil, fmt.Errorf("key %s of output day2_facts is not a JSON object from region code to string", key)
	}
	return byRegion, nil
}

// registryRegion is what the facts read of one region of the network registry.
type registryRegion struct {
	Code        string      `json:"code"`
	ClusterName string      `json:"clusterName"`
	ClusterID   json.Number `json:"clusterID"`
}

// registryRegions returns the regions of a network registry document.
func registryRegions(registry string) ([]registryRegion, error) {
	var doc struct {
		Regions []registryRegion `json:"regions"`
	}
	if err := json.Unmarshal([]byte(registry), &doc); err != nil {
		return nil, fmt.Errorf("output network_registry: %w", err)
	}
	return doc.Regions, nil
}

// regionCode returns the code of the one region of the registry whose
// clusterName and clusterID are the cluster's CLUSTER_MESH_NAME and
// CLUSTER_MESH_ID, or why there is none.
func regionCode(regions []registryRegion, meshName, meshID string) (string, error) {
	var codes []string
	for _, r := range regions {
		if r.ClusterName == meshName && r.ClusterID.String() == meshID {
			codes = append(codes, r.Code)
		}
	}
	switch {
	case len(codes) == 1 && codes[0] != "":
		return codes[0], nil
	case len(codes) == 0:
		return "", fmt.Errorf("no region of the network registry has cluster name %q and cluster identifier %q", meshName, meshID)
	case len(codes) == 1:
		return "", fmt.Errorf("the region of the network registry with cluster name %q has no code", meshName)
	default:
		return "", fmt.Errorf("%d regions of the network registry have cluster name %q and cluster identifier %q", len(codes), meshName, meshID)
	}
}

// infrastructureFactsDocument returns the facts of one cluster: facts, with
// each per-region fact checked for region, plus region_code, sovereign_fqdn
// and deployment_id, and the region code. vars is the data of the cluster's
// sovereign-variables.
func infrastructureFactsDocument(facts map[string]string, regions []registryRegion, vars map[string]string, deploymentID string) (document, code string, err error) {
	if got := vars["SOVEREIGN_DEPLOYMENT_ID"]; got != deploymentID {
		return "", "", fmt.Errorf("the cluster names deployment %q in SOVEREIGN_DEPLOYMENT_ID, not %q", got, deploymentID)
	}
	fqdn := vars["SOVEREIGN_FQDN"]
	if fqdn == "" {
		return "", "", fmt.Errorf("the cluster's %s/%s has no SOVEREIGN_FQDN", regionVariablesNamespace, regionVariablesName)
	}
	meshName, hasName := vars["CLUSTER_MESH_NAME"]
	meshID, hasID := vars["CLUSTER_MESH_ID"]
	if !hasName || !hasID {
		return "", "", fmt.Errorf("the cluster's %s/%s has no CLUSTER_MESH_NAME or CLUSTER_MESH_ID", regionVariablesNamespace, regionVariablesName)
	}
	if code, err = regionCode(regions, meshName, meshID); err != nil {
		return "", "", err
	}
	for _, key := range InfrastructureFactKeys() {
		if !factRules[key].perRegion {
			continue
		}
		byRegion, err := regionFacts(key, facts[key])
		if err != nil {
			return "", "", err
		}
		value, ok := byRegion[code]
		switch {
		case !ok:
			return "", "", fmt.Errorf("key %s of output day2_facts has no entry for region %s", key, code)
		case value == "" && !factRules[key].mayBeEmpty:
			return "", "", fmt.Errorf("key %s of output day2_facts is empty for region %s", key, code)
		}
	}
	doc := map[string]string{"region_code": code, "sovereign_fqdn": fqdn, "deployment_id": deploymentID}
	for key, value := range facts {
		doc[key] = value
	}
	body, err := json.Marshal(doc)
	if err != nil {
		return "", "", err
	}
	return string(body), code, nil
}

// InfrastructureFactsConfigMap returns the ConfigMap that carries document.
func InfrastructureFactsConfigMap(document string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata": map[string]any{
			"name":      InfrastructureFactsName,
			"namespace": InfrastructureFactsNamespace,
			"labels":    map[string]any{"app.kubernetes.io/managed-by": "catalyst-api"},
		},
		"data": map[string]any{InfrastructureFactsKey: document},
	}}
}

// DeliverInfrastructureFacts reads the facts and the network registry from
// state and writes the facts ConfigMap of each cluster of the deployment that
// clusters holds, with apply. It returns one line per cluster, "<cluster id>:
// <result>", for the log. A cluster that fails or is refused does not stop
// the others.
func DeliverInfrastructureFacts(ctx context.Context, state []byte, deploymentID string, clusters Clusters, apply ApplyFunc) []string {
	facts, err := InfrastructureFactsFromState(state)
	if err != nil {
		return []string{"not delivered: " + err.Error()}
	}
	registry, err := NetworkRegistryFromState(state)
	if err != nil {
		return []string{"not delivered: " + err.Error()}
	}
	regions, err := registryRegions(registry)
	if err != nil {
		return []string{"not delivered: " + err.Error()}
	}
	ids, err := deploymentClusters(clusters, deploymentID)
	if err != nil {
		return []string{"not delivered: " + err.Error()}
	}
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		regionCtx, cancel := context.WithTimeout(ctx, networkRegistryRegionTimeout)
		code, err := deliverFacts(regionCtx, clusters, id, facts, regions, deploymentID, apply)
		cancel()
		if err != nil {
			out = append(out, fmt.Sprintf("%s: %v", id, err))
			continue
		}
		out = append(out, fmt.Sprintf("%s: region %s", id, code))
	}
	return out
}

// deliverFacts writes the facts ConfigMap of one cluster and returns its region code.
func deliverFacts(ctx context.Context, clusters Clusters, id string, facts map[string]string, regions []registryRegion, deploymentID string, apply ApplyFunc) (string, error) {
	dyn, err := clusters.DynamicClientFor(id)
	if err != nil {
		return "", err
	}
	live, err := dyn.Resource(configMapsGVR).Namespace(regionVariablesNamespace).Get(ctx, regionVariablesName, metav1.GetOptions{})
	if err != nil {
		return "", fmt.Errorf("read %s/%s: %w", regionVariablesNamespace, regionVariablesName, err)
	}
	vars, _, err := unstructured.NestedStringMap(live.Object, "data")
	if err != nil {
		return "", fmt.Errorf("read %s/%s: %w", regionVariablesNamespace, regionVariablesName, err)
	}
	document, code, err := infrastructureFactsDocument(facts, regions, vars, deploymentID)
	if err != nil {
		return "", err
	}
	return code, apply(ctx, dyn, InfrastructureFactsConfigMap(document))
}

// ApplyInfrastructureFacts server-side-applies cm with dyn under the field
// manager of the facts.
func ApplyInfrastructureFacts(ctx context.Context, dyn dynamic.Interface, cm *unstructured.Unstructured) error {
	body, err := cm.MarshalJSON()
	if err != nil {
		return err
	}
	force := true
	_, err = dyn.Resource(configMapsGVR).Namespace(cm.GetNamespace()).
		Patch(ctx, cm.GetName(), types.ApplyPatchType, body, metav1.PatchOptions{FieldManager: infrastructureFactsManager, Force: &force})
	return err
}
