package main

import (
	"fmt"
	"strings"
)

// exemptionLock is the admission rule of bp-kyverno that binds the label which
// takes an object out of the engine's webhooks to the network agent's
// installation (platform/kyverno/chart/templates/webhook-exemption-label.yaml).
const exemptionLock = "webhook-exemption-label"

// says: the expression of the rule asks for this value of a release annotation.
func says(expression, annotation, value string) bool {
	return strings.Contains(expression, "annotations[?'meta.helm.sh/"+annotation+"'].orValue('') == '"+value+"'")
}

// checkExemptLabels returns one finding for each object of the kit that the
// lock would refuse to its installer. The label, the namespaces that are not
// judged and the release that may write the label are read from the rendered
// rule. Flux writes every object of the render; a Pod is written by the
// controller of its template, which the rule never admits. A render without the
// rule has nothing to hold.
func checkExemptLabels(releases []release) []string {
	var lock obj
	for _, r := range releases {
		for _, o := range r.objects {
			if str(o["kind"]) == "ValidatingAdmissionPolicy" && str(dig(o, "metadata", "name")) == exemptionLock {
				lock = o
			}
		}
	}
	if lock == nil {
		return nil
	}
	unjudged, exempt, writer := map[any]bool{}, map[string][]any{}, ""
	for _, e := range list(dig(lock, "spec", "matchConstraints", "namespaceSelector", "matchExpressions")) {
		if str(dig(e, "key")) == "kubernetes.io/metadata.name" && str(dig(e, "operator")) == "NotIn" {
			for _, ns := range list(dig(e, "values")) {
				unjudged[ns] = true
			}
		}
	}
	for _, e := range list(dig(lock, "spec", "matchConstraints", "objectSelector", "matchExpressions")) {
		exempt[str(dig(e, "key"))] = list(dig(e, "values"))
	}
	for _, v := range list(dig(lock, "spec", "variables")) {
		if str(dig(v, "name")) == "byInstaller" {
			writer = str(dig(v, "expression"))
		}
	}
	if len(exempt) == 0 || writer == "" {
		return []string{"kit-policies: EXEMPT LABEL " + exemptionLock + " names no label or no installer that this guard can read"}
	}
	carries := func(labels any) string {
		for key, values := range exempt {
			for _, v := range values {
				if got := str(dig(labels, key)); got != "" && got == v {
					return key + ": " + got
				}
			}
		}
		return ""
	}
	var out []string
	for _, r := range releases {
		admitted := says(writer, "release-name", r.helm) && says(writer, "release-namespace", r.target)
		for _, o := range r.objects {
			ns := str(dig(o, "metadata", "namespace"))
			if ns != "" && unjudged[ns] {
				continue
			}
			where := fmt.Sprintf("%s %s/%s of %s", str(o["kind"]), ns, str(dig(o, "metadata", "name")), r.file)
			hook := dig(o, "metadata", "annotations", "helm.sh/hook") != nil
			if l := carries(dig(o, "metadata", "labels")); l != "" && (!admitted || hook) {
				out = append(out, "kit-policies: EXEMPT LABEL "+where+" carries "+l+" and is no object of the network agent's release: "+exemptionLock+" refuses it; take the label off")
			}
			for _, template := range []any{dig(o, "spec", "template"), dig(o, "spec", "jobTemplate", "spec", "template")} {
				if l := carries(dig(template, "metadata", "labels")); l != "" {
					out = append(out, "kit-policies: EXEMPT LABEL "+where+" gives its Pods "+l+": "+exemptionLock+" refuses them; take the label off the Pod template")
				}
			}
		}
	}
	return out
}
