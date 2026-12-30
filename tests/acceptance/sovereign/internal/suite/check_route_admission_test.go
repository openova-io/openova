package suite

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// routeFake is the installation for check NET-G11: a console Gateway with the
// apex listener of the console and the listener pairs of the Organizations
// acme and beta, the host namespace acme, a gateway controller that judges
// each parent of a route by its Gateway, the host name and the allowedRoutes
// of its listener, as Gateway API defines them, and an admission that refuses a
// route by the hosts it names, as the policy route-host-ownership does. The
// second region has only the admission.
type routeFake struct {
	t     *testing.T
	admit func(label string) any // the allowedRoutes of the HTTPS listener of label
	plain func(label string) any // the allowedRoutes of the plain listener of label
	fault string
	route map[string]any // the route of the check in the namespace acme; nil when there is none
	asked map[string]bool
	calls []string       // the writes, in order
	tried map[string]int // the routes sent with --dry-run=server, per region and namespace
}

// net191Admits is the allowedRoutes of the HTTPS listener (orglistener.AllowedRoutes).
func net191Admits(label string) any {
	return obj{"kinds": []any{obj{"kind": "HTTPRoute"}}, "namespaces": obj{"from": "Selector", "selector": obj{"matchExpressions": []any{
		obj{"key": "kubernetes.io/metadata.name", "operator": "In", "values": []any{label, "catalyst-system"}}}}}}
}

// redirectOnly is the allowedRoutes of the plain listener (orglistener.RedirectOnlyRoutes).
func redirectOnly(string) any {
	return obj{"kinds": []any{obj{"kind": "HTTPRoute"}}, "namespaces": obj{"from": "Same"}}
}

// allAdmits is the allowedRoutes before NET-191.
func allAdmits(string) any { return obj{"namespaces": obj{"from": "All"}} }

func (f *routeFake) gateway() obj {
	listeners := []any{obj{"name": "console-https", "hostname": "console.t1.omani.works", "allowedRoutes": net191Admits("catalyst-system")}}
	zones := [][2]string{{"acme", "acme.omani.homes"}, {"beta", "beta.omani.rest"}}
	if f.fault == "one-org" {
		zones = zones[:1]
	}
	for _, z := range zones {
		for _, p := range []string{"console-https-", "console-http-"} {
			if f.fault == "half-pair" && z[0] == "beta" && p == "console-http-" {
				continue
			}
			admit := f.admit
			if p == "console-http-" {
				admit = f.plain
			}
			listeners = append(listeners, obj{"name": p + z[0], "hostname": "*." + z[1], "allowedRoutes": admit(z[0])})
		}
	}
	return obj{"metadata": obj{"name": "cilium-gateway-console", "namespace": "kube-system"}, "spec": obj{"listeners": listeners}}
}

// judge is the condition Accepted of the gateway controller for one parent of
// a route in namespace ns.
func (f *routeFake) judge(ns string, hosts []any, ref map[string]any) obj {
	reason := "NoMatchingParent"
	if ref["group"] != "gateway.networking.k8s.io" || ref["kind"] != "Gateway" || ref["namespace"] != "kube-system" || ref["name"] != "cilium-gateway-console" {
		return obj{"type": "Accepted", "status": "False", "reason": reason}
	}
	for _, l := range kube.Object(f.gateway()).Objects("spec", "listeners") {
		if l.Str("name") != ref["sectionName"] {
			continue
		}
		zone := strings.TrimPrefix(l.Str("hostname"), "*")
		ok, from := false, l.Str("allowedRoutes", "namespaces", "from")
		for _, e := range l.Objects("allowedRoutes", "namespaces", "selector", "matchExpressions") {
			values, _ := e.Get("values").([]any)
			ok = e.Str("key") == "kubernetes.io/metadata.name" && e.Str("operator") == "In" && slices.Contains(values, any(ns))
		}
		switch {
		case !slices.ContainsFunc(hosts, func(h any) bool { return strings.HasSuffix(h.(string), zone) }),
			f.fault == "other-reason" && strings.HasPrefix(l.Str("name"), "console-http-"):
			reason = "NoMatchingListenerHostname"
		case from != "All" && (from != "Selector" || !ok):
			reason = routeRefused
		default:
			return obj{"type": "Accepted", "status": "True", "reason": "Accepted"}
		}
	}
	return obj{"type": "Accepted", "status": "False", "reason": reason}
}

// read is the route as the API server returns it, with the status of the gateway controller.
func (f *routeFake) read() []byte {
	spec := f.route["spec"].(map[string]any)
	parents := []any{}
	for _, p := range spec["parentRefs"].([]any) {
		if f.fault != "no-status" {
			parents = append(parents, obj{"parentRef": p, "controllerName": "io.cilium/gateway-controller",
				"conditions": []any{f.judge(kube.Object(f.route).Str("metadata", "namespace"), spec["hostnames"].([]any), p.(map[string]any))}})
		}
	}
	b, _ := json.Marshal(obj{"metadata": f.route["metadata"], "spec": spec, "status": obj{"parents": parents}})
	return b
}

// admission is the answer of region to a route of ns sent by as: of the rule on
// the network agent's label where the route carries it, because the policy
// engine is not asked then, else of the policy route-host-ownership.
func (f *routeFake) admission(region, as, ns string, route kube.Object) error {
	if route.Str("metadata", "labels", "app.kubernetes.io/part-of") == "cilium" {
		if as == "" || f.fault == "no-lock" { // the administrator of the cluster may write the label
			return nil
		}
		return errors.New(`httproutes.gateway.networking.k8s.io "x" is forbidden: ValidatingAdmissionPolicy 'webhook-exemption-label' with binding 'webhook-exemption-label' denied request: app.kubernetes.io/part-of: cilium marks the objects of the network agent. ` + as + ` is refused`)
	}
	hosts, _ := route.Get("spec", "hostnames").([]any)
	owned := len(hosts) > 0
	for _, h := range hosts {
		label, zone, _ := strings.Cut(h.(string), ".")
		owned = owned && label != "console" && label != "*" && zone == ns+".omani.homes"
	}
	switch {
	case owned, f.fault == "no-policy", f.fault == "no-policy-b" && region == "region-b",
		f.fault == "http-only" && route.Str("kind") != "HTTPRoute":
		return nil
	case f.fault == "webhook-down":
		return errors.New(`failed calling webhook "vpol.validate.kyverno.svc-fail": context deadline exceeded`)
	}
	return errors.New(`admission webhook "vpol.validate.kyverno.svc-fail" denied the request: Policy route-host-ownership failed: ` +
		route.Str("kind") + " " + ns + "/" + route.Str("metadata", "name") + " is refused: the namespace " + ns + " does not own the host")
}

// patch is the API server's answer to a merge patch of the route of the check.
func (f *routeFake) patch(as, body string, rest []string) error {
	var p struct {
		Metadata map[string]any
		Spec     map[string]any
	}
	if err := json.Unmarshal([]byte(body), &p); err != nil {
		f.t.Fatalf("the patch %q is not JSON: %v", body, err)
	}
	meta := f.route["metadata"].(map[string]any)
	if p.Spec != nil {
		if !slices.Equal(rest, []string{"--dry-run=server"}) {
			f.t.Errorf("the spec of a route is changed with %q; want a dry run", rest)
		}
		if f.fault == "deleting-not-judged" && meta["deletionTimestamp"] != nil {
			return nil
		}
		return f.admission("region-a", as, "acme", kube.Object{"kind": "HTTPRoute", "metadata": meta, "spec": p.Spec})
	}
	if f.fault == "finalizer-kept" && p.Metadata["finalizers"] == nil {
		return errors.New("admission webhook denied the request: Policy route-host-ownership failed")
	}
	meta["finalizers"] = p.Metadata["finalizers"]
	if meta["finalizers"] == nil && meta["deletionTimestamp"] != nil && f.fault != "stuck" {
		f.route = nil
	}
	return nil
}

func (f *routeFake) kubectl(r kube.Region, _ context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	as := ""
	if user, ok := strings.CutPrefix(args[0], "--as="); ok {
		as, args = user, args[1:]
	}
	call := strings.Join(args, " ")
	if ns := map[string]string{"region-a": "acme", "region-b": "default"}[r.ID]; call == "-n "+ns+" create --dry-run=server -f -" {
		var route kube.Object
		if err := json.NewDecoder(stdin).Decode(&route); err != nil {
			f.t.Fatalf("the route is not JSON: %v", err)
		}
		if route.Str("metadata", "namespace") != ns {
			f.t.Errorf("a route of the namespace %s is sent to %s", route.Str("metadata", "namespace"), ns)
		}
		f.tried[r.ID+"/"+ns]++
		return nil, f.admission(r.ID, as, ns, route)
	}
	f.asked[r.ID] = true
	name := ""
	if f.route != nil {
		name = kube.Object(f.route).Str("metadata", "name")
	}
	switch {
	case r.ID == "region-a" && call == "-n kube-system get gateways.gateway.networking.k8s.io cilium-gateway-console -o json":
		return json.Marshal(f.gateway())
	case r.ID == "region-a" && call == "-n acme create -f -" && f.route == nil && len(f.calls) == 0:
		f.calls = append(f.calls, call)
		var route map[string]any
		if err := json.NewDecoder(stdin).Decode(&route); err != nil {
			f.t.Fatalf("the route is not JSON: %v", err)
		}
		o := kube.Object(route)
		if o.Str("metadata", "namespace") != "acme" || !strings.HasPrefix(o.Str("metadata", "name"), "net-g11-") {
			f.t.Errorf("the route is %s/%s; want net-g11-<tag> in the host namespace acme", o.Str("metadata", "namespace"), o.Str("metadata", "name"))
		}
		if rules := o.Objects("spec", "rules"); len(rules) != 1 || rules[0].Get("backendRefs") != nil {
			f.t.Errorf("the route has the rules %v; want one rule without a backend", rules)
		}
		if f.fault == "refused" {
			return nil, errors.New(`admission webhook "validate.gateway.networking.k8s.io" denied the request`)
		}
		if err := f.admission(r.ID, as, "acme", o); err != nil {
			return nil, err
		}
		f.route = route
		return nil, nil
	case r.ID == "region-a" && strings.HasPrefix(call, "-n acme get httproutes.gateway.networking.k8s.io net-g11-") && strings.HasSuffix(call, " --ignore-not-found -o json"):
		if f.route == nil || call != "-n acme get httproutes.gateway.networking.k8s.io "+name+" --ignore-not-found -o json" {
			return nil, nil
		}
		return f.read(), nil
	case r.ID == "region-a" && f.route != nil && strings.HasPrefix(call, "-n acme patch httproutes.gateway.networking.k8s.io "+name+" --type=merge -p "):
		return nil, f.patch(as, args[7], args[8:])
	case r.ID == "region-a" && f.route != nil && call == "-n acme delete httproutes.gateway.networking.k8s.io "+name+" --wait=false":
		meta := f.route["metadata"].(map[string]any)
		if meta["finalizers"] == nil {
			f.t.Error("the route is deleted without a finalizer: nothing can be measured")
		}
		if f.fault != "not-deleting" {
			meta["deletionTimestamp"] = "2026-12-01T00:00:00Z"
		}
		return nil, nil
	case r.ID == "region-a" && strings.HasPrefix(call, "-n acme delete httproutes.gateway.networking.k8s.io net-g11-") && strings.HasSuffix(call, " --ignore-not-found --wait=false"):
		f.calls = append(f.calls, call)
		if f.route != nil && call == "-n acme delete httproutes.gateway.networking.k8s.io "+name+" --ignore-not-found --wait=false" && f.fault != "stuck" && kube.Object(f.route).Get("metadata", "finalizers") == nil {
			f.route = nil
		}
		return nil, nil
	}
	f.t.Errorf("an unexpected call in %s: %s", r.ID, call)
	return nil, errors.New("unexpected")
}

// TestRouteAdmissionCheck: the route of acme is admitted by the HTTPS listener
// of acme and refused by its plain listener, the listeners of beta do not admit
// acme, and each region refuses the routes on hosts the namespace does not own;
// with a plain listener that admits the Organization, with the listeners before
// NET-191, without the policy, with one that judges HTTPRoutes only, and on
// every other fault, the check fails. Only the first region is read, and the
// route of the check is created in the host namespace acme and deleted there.
func TestRouteAdmissionCheck(t *testing.T) {
	for _, tc := range []struct {
		name, fault, want string
		admit, plain      func(string) any
	}{
		{"the listeners of the platform", "", "", net191Admits, redirectOnly},
		{"the plain listener admits the Organization", "", "console-http-acme has Accepted=True/Accepted", net191Admits, net191Admits},
		{"the listeners before NET-191", "", "console-https-beta admits the namespace acme; console-http-beta admits the namespace acme", allAdmits, allAdmits},
		{"the listeners admit only the console", "", "console-https-acme has Accepted=False/NotAllowedByListeners", func(string) any { return net191Admits("catalyst-system") }, redirectOnly},
		{"refused for another reason", "other-reason", "console-http-acme has Accepted=False/NoMatchingListenerHostname", net191Admits, redirectOnly},
		{"no condition written", "no-status", "console-https-acme wrote no condition Accepted: nothing was measured", net191Admits, redirectOnly},
		{"the route is not created", "refused", `admission webhook "validate.gateway.networking.k8s.io" denied the request`, net191Admits, redirectOnly},
		{"the route is left", "stuck", "the HTTPRoute acme/net-g11-", net191Admits, redirectOnly},
		{"no policy", "no-policy", "an HTTPRoute on the console host of A is admitted; a GRPCRoute on the console host of A is admitted; an HTTPRoute on a host of B is admitted; an HTTPRoute on a host of A and one of B is admitted; an HTTPRoute on every host of the parent domain of A is admitted; an HTTPRoute without a host is admitted", net191Admits, redirectOnly},
		{"a policy that leaves out what is being deleted", "deleting-not-judged", "the console host of A on a route that is being deleted is admitted", net191Admits, redirectOnly},
		{"a policy that holds a finalizer", "finalizer-kept", "the finalizer cannot go", net191Admits, redirectOnly},
		{"the route is not being deleted", "not-deleting", "the route is not being deleted: nothing was measured", net191Admits, redirectOnly},
		{"no rule on the network agent's label", "no-lock", "an HTTPRoute with the label of the network agent on the console host of A is admitted; an HTTPRoute with the label of the network agent and no host is admitted", net191Admits, redirectOnly},
		{"no policy in the second region", "no-policy-b", "an HTTPRoute on the console host of A is admitted", net191Admits, redirectOnly},
		{"a policy for HTTPRoutes only", "http-only", "a GRPCRoute on the console host of A is admitted", net191Admits, redirectOnly},
		{"refused by a webhook that does not answer", "webhook-down", "fails for another reason than the policy route-host-ownership", net191Admits, redirectOnly},
		{"a selector the check does not read", "", "the listener console-https-beta has a selector the check does not read", func(l string) any {
			if l == "acme" {
				return net191Admits(l)
			}
			return obj{"namespaces": obj{"from": "Selector", "selector": obj{"matchLabels": obj{"team": "x"}}}}
		}, redirectOnly},
		{"one Organization",
			"one-org", "the listener pairs of 1 Organizations [acme], and the check needs two", net191Admits, redirectOnly},
		{"a listener without its twin", "half-pair", "the listener pairs of 1 Organizations [acme], and the check needs two", net191Admits, redirectOnly},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &routeFake{t: t, admit: tc.admit, plain: tc.plain, fault: tc.fault, asked: map[string]bool{}, tried: map[string]int{}}
			c := routeAdmissionCheck{kubectl: f.kubectl, waits: routeWaits{status: 50 * time.Millisecond, gone: 50 * time.Millisecond, every: time.Millisecond}}
			r := &runner{out: io.Discard, run: &Run{Mode: "run"}}
			cc := &CheckContext{Regions: []kube.Region{{ID: "region-a", Kubeconfig: "a"}, {ID: "region-b", Kubeconfig: "b"}}}
			r.runChecks(context.Background(), &Manifest{Checks: []ManifestCheck{entry(c.ID(), StateExpectedFail)}}, []Check{c}, cc, true)
			res, failed := r.run.Checks[0], strings.Join(failedSteps(r), "; ")
			if (tc.want == "") != (res.Status == Pass) || !strings.Contains(failed, tc.want) {
				t.Errorf("status %s, failed steps %q; want a failed step that holds %q (empty: PASS)", res.Status, failed, tc.want)
			}
			if f.asked["region-b"] || !f.asked["region-a"] {
				t.Errorf("regions asked %v; want region-a only", f.asked)
			}
			for _, s := range r.run.Steps {
				if tc.fault == "refused" && strings.HasPrefix(s.Name, "the listeners ") {
					t.Errorf("step %s %q after a refused create; want no verdict on a route that does not exist", s.ID, s.Name)
				}
			}
			want, tried := []string{}, 0
			if tc.fault != "one-org" && tc.fault != "half-pair" {
				tried = 8
				want = []string{"-n acme create -f -", "-n acme delete httproutes.gateway.networking.k8s.io "}
			}
			if f.tried["region-a/acme"] != tried || f.tried["region-b/default"] != tried {
				t.Errorf("routes tried %v; want %d in each region", f.tried, tried)
			}
			ok := len(f.calls) == len(want)
			for i := range want {
				ok = ok && strings.HasPrefix(f.calls[i], want[i])
			}
			if !ok || (f.route != nil) != (tc.fault == "stuck" || tc.fault == "finalizer-kept") {
				t.Errorf("writes %q, route left %v; want %q and no route left", f.calls, f.route != nil, want)
			}
		})
	}
}

// TestRouteAdmissionCheck_Registered: the registry holds NET-G11 with the
// kubectl and the waits of a cloud run.
func TestRouteAdmissionCheck_Registered(t *testing.T) {
	c, ok := registry[routeAdmissionID].(routeAdmissionCheck)
	if !ok || routeAdmissionID != "NET-G11" || c.kubectl == nil || c.waits.status != 3*time.Minute || c.waits.gone != 3*time.Minute || c.waits.every != 5*time.Second {
		t.Fatal("the registry must hold NET-G11 with kubectl and the waits of a cloud run")
	}
}
