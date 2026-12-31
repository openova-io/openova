package main

import (
	"fmt"
	"strings"
	"testing"
)

// lockOf is the rule of bp-kyverno as its chart renders it, cut to what the
// guard reads; that the chart writes these fields is held by the tests of
// remotekeyscope and by the summary of the kit's own render.
const lockOf = `[{"kind": "ValidatingAdmissionPolicy", "metadata": {"name": "webhook-exemption-label"}, "spec": {
 "matchConstraints": {
  "namespaceSelector": {"matchExpressions": [{"key": "kubernetes.io/metadata.name", "operator": "NotIn", "values": ["kube-system"]}]},
  "objectSelector": {"matchExpressions": [{"key": "app.kubernetes.io/part-of", "operator": "In", "values": ["cilium"]}]}},
 "variables": [{"name": "byInstaller", "expression": "object.metadata.?annotations[?'meta.helm.sh/release-name'].orValue('') == 'cilium' && object.metadata.?annotations[?'meta.helm.sh/release-namespace'].orValue('') == 'kube-system'"}]}}]`

func TestExemptLabels(t *testing.T) {
	const label = `"labels": {"app.kubernetes.io/part-of": "cilium"}`
	object := func(kind, ns, more, spec string) string {
		return fmt.Sprintf(`[{"kind": %q, "metadata": {"name": "x", "namespace": %q, %s}, "spec": %s}]`, kind, ns, more, spec)
	}
	agent, app := release{file: "agent.yaml", helm: "cilium", target: "kube-system"}, release{file: "app.yaml", helm: "app", target: "apps"}
	namesake, neighbour := app, app
	namesake.helm, neighbour.target = "cilium", "kube-system"
	pod := `{"template": {"metadata": {` + label + `}}}`
	for _, c := range []struct {
		name    string
		from    release
		objects string
		want    string // a part of the one finding; "" for none
	}{
		{"the agent's own object without a namespace", agent, object("ClusterRole", "", label, `{}`), ""},
		{"the agent's own object in another namespace", agent, object("Role", "agent-secrets", label, `{}`), ""},
		{"a hook of the agent", agent, object("Job", "agent-secrets", label+`, "annotations": {"helm.sh/hook": "post-install"}`, `{}`), "Job agent-secrets/x of agent.yaml carries"},
		{"an object of another release", app, object("HTTPRoute", "apps", label, `{}`), "HTTPRoute apps/x of app.yaml carries app.kubernetes.io/part-of: cilium"},
		{"an object of another release without a namespace", app, object("ClusterRole", "", label, `{}`), "ClusterRole /x of app.yaml carries"},
		{"a release of the same name elsewhere", namesake, object("HTTPRoute", "apps", label, `{}`), "carries"},
		{"another release of the agent's namespace", neighbour, object("ClusterRole", "", label, `{}`), "carries"},
		{"another release in a namespace that is not judged", app, object("DaemonSet", "kube-system", label, pod), ""},
		{"a Pod template", app, object("Deployment", "apps", `"labels": {}`, pod), "Deployment apps/x of app.yaml gives its Pods"},
		{"a Pod template of the agent outside its namespace", agent, object("Deployment", "agent-secrets", `"labels": {}`, pod), "gives its Pods"},
		{"the Pod template of a CronJob", app, object("CronJob", "apps", `"labels": {}`, `{"jobTemplate": {"spec": `+pod+`}}`), "gives its Pods"},
		{"another value of the label", app, object("HTTPRoute", "apps", `"labels": {"app.kubernetes.io/part-of": "shop"}`, `{}`), ""},
	} {
		c.from.objects = objs(t, c.objects)
		got := checkExemptLabels([]release{{file: "engine.yaml", objects: objs(t, lockOf)}, c.from})
		if (len(got) > 0) != (c.want != "") || len(got) > 1 || !strings.Contains(strings.Join(got, ""), c.want) {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
	labelled := release{file: "app.yaml", objects: objs(t, object("HTTPRoute", "apps", label, `{}`))}
	if got := checkExemptLabels([]release{labelled}); got != nil {
		t.Errorf("without the rule: %q, want nothing", got)
	}
	unread := objs(t, lockOf)
	delete(unread[0]["spec"].(obj), "variables")
	if got := checkExemptLabels([]release{{objects: unread}, labelled}); len(got) != 1 || !strings.Contains(got[0], "no installer") {
		t.Errorf("a rule the guard cannot read: %q, want one finding", got)
	}
}
