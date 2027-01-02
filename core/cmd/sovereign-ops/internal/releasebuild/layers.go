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
// a bucket, the seal stanza) and is not a layer (targets.go).
type layer struct{ kind, namespace, name, key string }

func (l layer) String() string { return l.kind + " " + l.namespace + "/" + l.name }

// layered is one rendering of a slot with the documents of its layers that
// the kit holds, read with value set set and merged under the slot's values,
// or with the values of a patch of its release over them (patches.go).
type layered struct {
	set    int
	from   string
	values map[string]interface{}
}

// runtimeLayers are the layers of the kit whose document no shared file of the
// kit holds: a writer of the Sovereign makes it at run time, or only the
// provider packs hold it, one per Sovereign of that pack, and the build makes
// one release for every pack. The builder cannot render with a document it
// does not have or cannot choose, so each entry names its writer, or the
// folder clusters/_template/providers/<pack>/ of every pack that holds it (or
// clusters/_template/providers/*/ when what the document sets holds for any
// pack, since shared code names no provider), and what the document sets;
// readKit refuses a layer that is neither in the kit nor here, so a new one is
// never missed.
var runtimeLayers = map[string]string{
	"ConfigMap flux-system/provider-values-bp-machine-operations": "the provider packs, clusters/_template/providers/*/ " +
		"(values/provider-values-bp-machine-operations.yaml, one per pack), applied by the Flux Kustomization " +
		"provider-pack and read by slot 64 through an optional valuesFrom: provider.inventory, sources.cloudAccount.provider and " +
		"cloudRegion, which turn no image on: the source cloud-account stays off until sources.cloudAccount.enabled, which no pack sets",
	"ConfigMap flux-system/provider-values-bp-system-upgrade-controller": "the provider packs, clusters/_template/providers/*/ " +
		"(values/provider-values-bp-system-upgrade-controller.yaml, one per pack whose object storage signs with a key pair), " +
		"applied by the Flux Kustomization provider-pack and read by slot 04a through an optional valuesFrom: etcdSnapshotKey.enabled, a Plan " +
		"with the image of the Plan node-ssh-trust (nodeSSHTrust.image), which the chart always renders, so it turns no image on",
	"ConfigMap flux-system/compliance-policy-values": "the provider pack clusters/_template/providers/local/ (kit/policy-values.yaml, " +
		"the reduced kit of the local pack), and on every Sovereign products/catalyst/bootstrap/api/internal/compliance (EnsurePolicyFiles) " +
		"at run time, read by slot 27a through an optional valuesFrom: the actions of the policies and their bootstrap window, which turn no image on",
	"ConfigMap flux-system/platform-placement": "products/catalyst/bootstrap/api/internal/intent/platform.go (slotValues): " +
		"bootstrapOwned.intent, the placement and regions of the Application the chart seeds",
	"ConfigMap flux-system/catalyst-platform-settings": "products/catalyst/bootstrap/api/internal/intent/settings.go (UpdateSetting), " +
		"from the console's marketplace switch: ingress.marketplace.enabled and marketplace.brand; the kit's document " +
		"catalyst-platform-defaults, read before it, already renders the marketplace on, so it turns no image on the build misses",
	"ConfigMap flux-system/bp-cnpg-pair-topology": "core/controllers/pkg/regionfile (TopologyValuesConfigMap), from the region files of the " +
		"application controller: the openova.topology contract and database.topology.promotionToken",
	"ConfigMap flux-system/powerdns-dns-items": "core/controllers/application/internal/controller/dns_items.go (dnsItemsConfigMap), " +
		"the per-Application DNS items of ADR-0027 R9: geoFailover.records, hostnames and regions only, so it turns no image on the build misses",
	"ConfigMap flux-system/bp-postgres-shared-topology": "core/controllers/pkg/regionfile (TopologyValuesConfigMap), from the region files of the " +
		"application controller: the openova.topology contract and database.topology.promotionToken",
	"ConfigMap flux-system/bp-postgres-shared-b-topology": "core/controllers/pkg/regionfile (TopologyValuesConfigMap), from the region files of the " +
		"application controller: the openova.topology contract and database.topology.promotionToken",
	"ConfigMap flux-system/bp-postgres-shared-c-topology": "core/controllers/pkg/regionfile (TopologyValuesConfigMap), from the region files of the " +
		"application controller: the openova.topology contract and database.topology.promotionToken",
	"ConfigMap flux-system/bp-kured-install-hold": "platform/self-sovereign-cutover (kuredInstallHold of values.yaml): the lock annotation and " +
		"a DaemonSet annotation of kured",
	"ConfigMap flux-system/bp-postgres-shared-retired": "platform/postgres/chart/templates/retire-gate.yaml (HelmRelease bp-postgres-shared-retire of " +
		"slot 16c), once the consumers of the shared databases run on their static roles: rolePasswords.retired, which turns no image on",
	"ConfigMap flux-system/sovereign-firewall-ports": "the Flux Kustomization sovereign-firewall-ports " +
		"(platform/sovereign-tls-vars/chart/templates/firewall-kustomizations.yaml), from clusters/_template/sovereign-firewall/ports/, once the " +
		"shared Gateway's firewall answers on every edge node, read by slot 12a through an optional valuesFrom: sharedGateway.frontReady, " +
		"the ports of that Gateway, which turns no image on",
	"ConfigMap flux-system/sovereign-console-firewall-ports": "the Flux Kustomization sovereign-console-firewall-ports " +
		"(platform/sovereign-tls-vars/chart/templates/firewall-kustomizations.yaml), from clusters/_template/sovereign-firewall/ports/, once the " +
		"console Gateway's firewall answers on every edge node, read by slot 12a through an optional valuesFrom: consoleGateway.frontReady, " +
		"the ports of that Gateway, which turns no image on",
	// Written at run time in a region added after the hand-over (ADR-0086).
	"ConfigMap flux-system/registry-filled": "core/cmd/sovereign-ops/internal/releasesync/fill.go (MarkFilled), once the region's own registry " +
		"holds the running release, read by slot 19 through an optional valuesFrom: crossRegion.filled, which lets the two pins of the registry's " +
		"name render; the one image of both is releaseSyncLogin.image, which the chart's login Job already renders, so it turns no image on the build misses",
	// Written at run time by catalyst-api's capability binding (Project) once an Organization binds the shared object storage.
	"ConfigMap flux-system/bp-object-bucket-organization-contexts": "products/catalyst/bootstrap/api/internal/capability/binding/shared.go " +
		"(Project, ContextsConfigMap of sharedInstance bp-object-bucket in platform/_capabilities/object-storage.yaml), committed into the " +
		"module of every region's folder of the fleet repository and read by slot 63 through an optional valuesFrom: organizationContexts, " +
		"the Organizations' Contexts, each a Job of seaweedfs.image, which the kit's own buckets already render, so it turns no image on the build misses",
	// Written at run time by the sovereign-admin; no file of the tree writes it, and a fresh Sovereign has none.
	"ConfigMap flux-system/bp-guacamole-rdp-accounts": "the sovereign-admin at run time (platform/guacamole/chart/README.md, access.rdp.accounts), " +
		"read by slot 52 through an optional valuesFrom: access.rdp.accounts, the names of the directory accounts each namespace may lend to its " +
		"targets of kind rdp, which the chart writes into its ConfigMap access-rdp-accounts and no template reads for an image, so it turns no image on; " +
		"absent, the list is empty and fails closed",
}

// layerKey is the key of the kit's documents of a ConfigMap.
func layerKey(namespace, name string) string { return namespace + "/" + name }

// resolveLayers gives every slot one rendering per value set with the
// documents of its layers that the shared kit holds, merged in the order of
// spec.valuesFrom and under the slot's own values, as Flux merges them. A
// layer whose document the shared kit does not hold is a problem unless
// runtimeLayers names it, and names the folder of every provider pack that
// holds it; so is a layer the kit holds twice, a pack holds twice, both the
// shared kit and a pack hold, or that is held without the key the slot reads.
func (k *kitSources) resolveLayers() {
	for _, s := range k.slots {
		var held []layer
		for _, l := range s.layers {
			n := len(k.configMaps[0][layerKey(l.namespace, l.name)])
			var packs, unnamed []string
			if l.kind == "ConfigMap" {
				for pack, docs := range k.packDocs[layerKey(l.namespace, l.name)] {
					packs = append(packs, pack)
					if docs > 1 {
						k.layerProblems = append(k.layerProblems, fmt.Sprintf("%s: the provider pack %s holds %d documents of %s, which it reads through valuesFrom: a Sovereign of that pack applies them all", s.where, pack, docs, l))
					}
					if entry := runtimeLayers[l.String()]; !strings.Contains(entry, kitDir+"/providers/"+pack+"/") && !strings.Contains(entry, kitDir+"/providers/*/") {
						unnamed = append(unnamed, pack)
					}
				}
				sort.Strings(packs)
				sort.Strings(unnamed)
			}
			switch {
			case n > 0 && len(packs) > 0:
				k.layerProblems = append(k.layerProblems, fmt.Sprintf("%s: it reads %s through valuesFrom, which the shared kit holds and the provider packs %v hold too: a Sovereign of those packs applies both", s.where, l, packs))
			case l.kind == "ConfigMap" && n == 1:
				held = append(held, l)
			case l.kind == "ConfigMap" && n > 1:
				k.layerProblems = append(k.layerProblems, fmt.Sprintf("%s: the kit holds %d documents of %s, which it reads through valuesFrom: the build cannot tell which one it renders with", s.where, n, l))
			case len(unnamed) > 0:
				k.layerProblems = append(k.layerProblems, fmt.Sprintf("%s: it reads the values document %s (key %s) through valuesFrom, which only the provider packs %v hold, and runtimeLayers does not name the folder of %v: "+
					"the build makes one release for every pack and renders with no pack's document, so release.yaml would miss every image it turns on (name it in runtimeLayers with the folder of each pack that holds it)", s.where, l, l.key, packs, unnamed))
			case len(packs) > 0:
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
