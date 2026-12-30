package main

import "fmt"

// standing are the StatefulSets of the render whose controller does not
// replace their Pods when the template changes: updateStrategy OnDelete, or a
// partition of RollingUpdate. By key, with what a finding says of each.
//
// Such a set carries itself every label that a mutating policy of the kit would
// add to its template. The kit orders no release behind the policies, and
// cannot: the engine waits for the network and the certificates, and many
// releases are installed before it. A set installed first is stamped at its
// next upgrade instead. The template then has a second revision that no Pod
// runs, updatedReplicas stays below replicas until a hand deletes the Pod, and
// the pre-flight of the cutover's harbor-prewarm step, which waits for a
// settled platform, never passes. That pre-flight reads StatefulSets and
// Deployments. A Deployment rolls by itself after the stamp; a DaemonSet that
// updates OnDelete is not judged here.
func standing(releases []release) map[string]string {
	out := map[string]string{}
	for _, r := range releases {
		for _, o := range r.objects {
			if str(o["kind"]) != "StatefulSet" {
				continue
			}
			strategy := str(dig(o, "spec", "updateStrategy", "type"))
			partition := fmt.Sprint(dig(o, "spec", "updateStrategy", "rollingUpdate", "partition"))
			if partition != "<nil>" && partition != "0" {
				strategy = "a partition of " + partition
			} else if strategy != "OnDelete" {
				continue
			}
			ns, name := str(dig(o, "metadata", "namespace")), str(dig(o, "metadata", "name"))
			out[key("StatefulSet", ns, name)] = fmt.Sprintf("StatefulSet %s/%s (%s; %s)", ns, name, strategy, r.file)
		}
	}
	return out
}

// mutation is an object that a MutatingPolicy of the render changed.
type mutation struct{ object, policy string }

// mutation: a MutatingPolicy whose conditions the object does not meet, because
// it carries the label already, gives no result with "pass".
func (ps *policySet) mutation(r result) (mutation, bool) {
	if r.Result != "pass" || r.Source != "KyvernoMutatingPolicy" || !ps.mutators[r.Policy] || len(r.Resources) == 0 {
		return mutation{}, false
	}
	res := r.Resources[0]
	return mutation{key(res.Kind, res.Namespace, res.Name), r.Policy}, true
}

// checkStanding returns one finding for each policy that changes a standing set.
func checkStanding(sets map[string]string, mutations []mutation) []string {
	var out []string
	for _, m := range mutations {
		if set, ok := sets[m.object]; ok {
			out = append(out, fmt.Sprintf("kit-policies: STAMPED LATER %s: %s changes it at admission, and its Pods are never replaced for that; set in the chart what the policy adds to the Pod template", set, m.policy))
		}
	}
	return out
}
