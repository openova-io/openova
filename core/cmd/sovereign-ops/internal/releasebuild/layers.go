package releasebuild

import (
	"fmt"
	"sort"
	"strings"

	"sigs.k8s.io/yaml"
)

// layer is one entry of a HelmRelease's spec.valuesFrom that brings a whole
// values document (no targetPath): Flux merges it under the release's own
// values after the object it names exists, which may be long after the first
// install, and a document can turn on a part of the chart, and so an image,
// that the release's own values leave off (the mesh layer
// clusters/_template/sovereign-tls/cilium-mesh-values.yaml turns on Cilium's
// mesh API server). An entry with a targetPath sets one value (a credential,
// a bucket, the seal stanza) and is not a layer.
type layer struct{ kind, namespace, name, key string }

func (l layer) String() string { return l.kind + " " + l.namespace + "/" + l.name }

// layered is one rendering of a slot with the documents of its layers that
// the kit holds, read with value set set and merged under the slot's values.
type layered struct {
	set    int
	from   string
	values map[string]interface{}
}

// runtimeLayers are the layers of the kit whose document no file of the kit
// holds: a writer of the Sovereign makes it at run time. The builder cannot
// render with a document it does not have, so each entry names its writer and
// what the document sets; readKit refuses a layer that is neither in the kit
// nor here, so a new one is never missed.
var runtimeLayers = map[string]string{
	"ConfigMap flux-system/platform-placement": "products/catalyst/bootstrap/api/internal/intent/platform.go (slotValues): " +
		"bootstrapOwned.intent, the placement and regions of the Application the chart seeds",
	"ConfigMap flux-system/catalyst-platform-settings": "products/catalyst/bootstrap/api/internal/intent/settings.go (UpdateSetting), " +
		"from the console's marketplace switch: ingress.marketplace.enabled and marketplace.brand; the kit's document " +
		"catalyst-platform-defaults, read before it, already renders the marketplace on, so it turns no image on the build misses",
	"ConfigMap flux-system/bp-cnpg-pair-topology": "core/controllers/pkg/regionfile (TopologyValuesConfigMap), from the region files of the " +
		"application controller: the openova.topology contract and database.topology.promotionToken",
	"ConfigMap flux-system/bp-postgres-shared-b-topology": "core/controllers/pkg/regionfile (TopologyValuesConfigMap), from the region files of the " +
		"application controller: the openova.topology contract and database.topology.promotionToken",
	"ConfigMap flux-system/bp-postgres-shared-c-topology": "core/controllers/pkg/regionfile (TopologyValuesConfigMap), from the region files of the " +
		"application controller: the openova.topology contract and database.topology.promotionToken",
	"ConfigMap flux-system/bp-kured-install-hold": "platform/self-sovereign-cutover (kuredInstallHold of values.yaml): the lock annotation and " +
		"a DaemonSet annotation of kured",
	"ConfigMap flux-system/bp-postgres-shared-retired": "platform/postgres/chart/templates/retire-gate.yaml (HelmRelease bp-postgres-shared-retire of " +
		"slot 16c), once the consumers of the shared databases run on their static roles: rolePasswords.retired, which turns no image on",
	// Written at run time by catalyst-api's capability binding (Project) once an Organization binds the shared object storage.
	"ConfigMap flux-system/bp-object-bucket-organization-contexts": "products/catalyst/bootstrap/api/internal/capability/binding/shared.go " +
		"(Project, ContextsConfigMap of sharedInstance bp-object-bucket in platform/_capabilities/object-storage.yaml), committed into the " +
		"module of every region's folder of the fleet repository and read by slot 63 through an optional valuesFrom: organizationContexts, " +
		"the Organizations' Contexts, each a Job of seaweedfs.image, which the kit's own buckets already render, so it turns no image on the build misses",
}

// layerKey is the key of the kit's documents of a ConfigMap.
func layerKey(namespace, name string) string { return namespace + "/" + name }

// resolveLayers gives every slot one rendering per value set with the
// documents of its layers that the kit holds, merged in the order of
// spec.valuesFrom and under the slot's own values, as Flux merges them. A
// layer whose document the kit does not hold is a problem unless
// runtimeLayers names it; so is a layer the kit holds twice, or without the
// key the slot reads.
func (k *kitSources) resolveLayers() {
	for _, s := range k.slots {
		var held []layer
		for _, l := range s.layers {
			n := len(k.configMaps[0][layerKey(l.namespace, l.name)])
			switch {
			case l.kind == "ConfigMap" && n == 1:
				held = append(held, l)
			case l.kind == "ConfigMap" && n > 1:
				k.layerProblems = append(k.layerProblems, fmt.Sprintf("%s: the kit holds %d documents of %s, which it reads through valuesFrom: the build cannot tell which one it renders with", s.where, n, l))
			case runtimeLayers[l.String()] == "":
				k.layerProblems = append(k.layerProblems, fmt.Sprintf("%s: it reads the values document %s (key %s) through valuesFrom, which no file of the kit holds and runtimeLayers does not name: "+
					"release.yaml would miss every image that document turns on (put the document in the kit, or name its writer in runtimeLayers)", s.where, l, l.key))
			}
		}
		if len(held) == 0 {
			continue
		}
		for si := range s.values {
			merged, names := map[string]interface{}{}, make([]string, 0, len(held))
			for _, l := range held {
				var raw string
				ok := false
				if docs := k.configMaps[si][layerKey(l.namespace, l.name)]; len(docs) == 1 {
					raw, ok = docs[0][l.key]
				}
				var doc map[string]interface{}
				problem := ""
				if !ok {
					problem = fmt.Sprintf("%s: the kit's document of %s holds no key %s with value set %d", s.where, l, l.key, si+1)
				} else if err := yaml.Unmarshal([]byte(raw), &doc); err != nil {
					problem = fmt.Sprintf("%s: the key %s of the kit's document of %s is no values document with value set %d: %v", s.where, l.key, l, si+1, err)
				}
				if problem != "" {
					k.layerProblems = append(k.layerProblems, problem)
					merged = nil
					break
				}
				merged = mergeValues(merged, doc)
				names = append(names, l.String())
			}
			if merged != nil {
				s.layered = append(s.layered, layered{si, strings.Join(names, ", "), mergeValues(merged, s.values[si])})
			}
		}
	}
	sort.Strings(k.layerProblems)
	k.problems = append(k.problems, k.layerProblems...)
}

// mergeValues is Flux's merge of two values maps (MergeMaps of the
// helm-controller): b over a, maps merged key by key, every other value of b
// replacing that of a. Neither map is changed.
func mergeValues(a, b map[string]interface{}) map[string]interface{} {
	out := make(map[string]interface{}, len(a)+len(b))
	for k, v := range a {
		out[k] = v
	}
	for k, v := range b {
		if bm, ok := v.(map[string]interface{}); ok {
			if am, ok := out[k].(map[string]interface{}); ok {
				out[k] = mergeValues(am, bm)
				continue
			}
		}
		out[k] = v
	}
	return out
}
