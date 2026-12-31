package suite

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check NET-G11, route admission by owner (NET-191). For every Organization
// with a public parent domain, the organization controller writes a listener
// pair on the console Gateway kube-system/cilium-gateway-console:
// console-https-<label> and console-http-<label>, host name
// *.<label>.<parent>. The HTTPS listener admits HTTPRoutes only from the
// Organization's namespace <label> and from catalyst-system, where the
// console's route of console.<label>.<parent> is written; the plain listener
// admits only the redirect to https in the Gateway's own namespace
// (core/controllers/pkg/orglistener). The namespaces of a listener cannot say
// which hosts a route may name; the admission policy route-host-ownership does
// (SEC-648): a route is admitted only when its namespace owns every host it
// names, and the console host of an Organization belongs to the platform. The
// check proves both with an Organization A and a second Organization B: the
// listeners of B do not admit the namespace of A, the HTTPS listener of A admits
// a route of A on a host of A, the plain listener of A refuses it, and a route
// of A that names a host it does not own is not created at all.
//
// The regions. The listeners are read and the route is created in the first
// region of the run, the region the API runs in (as CLD-G07 and CMP-G02 read
// it). Every region is asked to admit routes that must be refused, because each
// has a Gateway and an admission controller of its own.
//
// The Organizations. A and B are the first two labels, in sort order, of the
// listener pairs on that Gateway: a listener console-https-<label> whose host
// name is *.<label>.<parent>, and console-http-<label> with the same host
// name. With fewer than two pairs nothing can be measured, and the check
// fails.
//
// The route. The check creates the HTTPRoute net-g11-<tag> in the host
// namespace A. No Service of any type is created. Its parentRefs name the two
// listeners of A by sectionName, and its host name is net-g11-<tag>.<label>.<parent>
// of A, so both listeners match it by host name and only the namespace
// decides. Its one rule has no backend: the route serves nothing even where it
// is admitted. It names no host of B, because admission refuses such a route;
// what the listeners of B admit is therefore read from the Gateway.
//
// The assertions on that route, once the gateway controller has written a
// condition Accepted for both listeners (or the wait ended): the HTTPS listener
// has Accepted=True with the reason Accepted, and the plain listener has
// Accepted=False with the reason NotAllowedByListeners. Any other reason fails:
// such a route was refused for its host name or its section, not for its owner.
// A listener without a condition Accepted fails: nothing was measured.
//
// The routes that must be refused (refusedRoutes) are sent with
// --dry-run=server: admission judges them and nothing is stored, whatever it
// answers. Each must be refused by its policy by name; any other error fails.
// A route with the label of the network agent is not sent to the policy engine,
// so the API server's own rule webhook-exemption-label refuses the label. That
// rule admits a cluster's administrator, and the check may run as one: these
// routes are sent as Flux's kustomize-controller, which may write every route
// and is not one of the label's writers.
// The first region is asked from the namespace A; every other region from the
// namespace default, which each has and no Organization owns.
//
// A route that is being deleted is served until its last finalizer goes. The
// check puts a finalizer on its own route, deletes it, and asks with
// --dry-run=server for the console host of A: the policy must refuse it. The
// finalizer must then go, because that update leaves the spec as it is.
//
// Before it ends, also when a step failed, the check takes its finalizer off,
// deletes its route from the host namespace A and waits until it is gone; it fails naming the route
// that is left.
const (
	routeAdmissionID = "NET-G11"
	routeGateway     = "cilium-gateway-console"
	routeGatewayNS   = "kube-system"
	// routeRefused is the reason of Gateway API for a route whose namespace
	// the allowedRoutes of the listener do not admit.
	routeRefused = "NotAllowedByListeners"
	// routePolicy is the admission policy that reads the owner of a host
	// (platform/kyverno-policies, templates/baseline/28-route-host-ownership.yaml).
	routePolicy = "route-host-ownership"
	// routeLabelPolicy is the admission rule that binds the label of the
	// network agent (platform/kyverno, templates/webhook-exemption-label.yaml).
	routeLabelPolicy = "webhook-exemption-label"
	// routeHold is the finalizer that keeps the route of the check while it is
	// being deleted.
	routeHold = "acceptance.openova.io/net-g11"
)

// routeWaits are the longest waits of the check and the pause between two reads.
type routeWaits struct{ status, gone, every time.Duration }

type routeAdmissionCheck struct {
	kubectl kubectlFunc
	waits   routeWaits
}

func init() {
	RegisterCheck(routeAdmissionCheck{kubectl: kube.Region.Run,
		waits: routeWaits{status: 3 * time.Minute, gone: 3 * time.Minute, every: 5 * time.Second}})
}

func (routeAdmissionCheck) ID() string { return routeAdmissionID }

// routeOrg is an Organization with a listener pair: its label (and host
// namespace) and its zone <label>.<parent>.
type routeOrg struct{ label, zone string }

func (o routeOrg) https() string { return "console-https-" + o.label }
func (o routeOrg) plain() string { return "console-http-" + o.label }

func (o routeOrg) listeners() []string { return []string{o.https(), o.plain()} }

// routeOrgs returns the Organizations with a listener pair on gw, sorted by label.
func routeOrgs(gw kube.Object) []routeOrg {
	hosts := map[string]string{}
	for _, l := range gw.Objects("spec", "listeners") {
		hosts[l.Str("name")] = l.Str("hostname")
	}
	out := []routeOrg{}
	for name, host := range hosts {
		label, pair := strings.CutPrefix(name, "console-https-")
		zone, wild := strings.CutPrefix(host, "*.")
		if pair && label != "" && wild && strings.HasPrefix(zone, label+".") && hosts["console-http-"+label] == host {
			out = append(out, routeOrg{label: label, zone: zone})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].label < out[j].label })
	return out
}

// listenerAdmits says whether the allowedRoutes of listener l admit the
// namespace ns of the label kubernetes.io/metadata.name. A selector the check
// does not read is an error, not a refusal.
func listenerAdmits(l kube.Object, ns string) (bool, error) {
	switch from := l.Str("allowedRoutes", "namespaces", "from"); from {
	case "All":
		return true, nil
	case "", "Same":
		return ns == routeGatewayNS, nil
	case "Selector":
		selector, _ := l.Get("allowedRoutes", "namespaces", "selector").(map[string]any)
		terms := l.Objects("allowedRoutes", "namespaces", "selector", "matchExpressions")
		if len(selector) != 1 || len(terms) != 1 || terms[0].Str("key") != "kubernetes.io/metadata.name" || terms[0].Str("operator") != "In" {
			return false, fmt.Errorf("the listener %s has a selector the check does not read: %v", l.Str("name"), selector)
		}
		values, _ := terms[0].Get("values").([]any)
		return slices.Contains(values, any(ns)), nil
	default:
		return false, fmt.Errorf("the listener %s has allowedRoutes.namespaces.from %q", l.Str("name"), from)
	}
}

// admissionRoute is the route name in ns with the hosts, attached to every
// listener of o. Without a host it has no field hostnames.
func admissionRoute(kind, name, ns string, o routeOrg, hosts ...any) map[string]any {
	parents := []any{}
	for _, l := range o.listeners() {
		parents = append(parents, map[string]any{"group": "gateway.networking.k8s.io", "kind": "Gateway",
			"namespace": routeGatewayNS, "name": routeGateway, "sectionName": l})
	}
	spec := map[string]any{"parentRefs": parents, "rules": []any{map[string]any{}}}
	if len(hosts) > 0 {
		spec["hostnames"] = hosts
	}
	return map[string]any{"apiVersion": "gateway.networking.k8s.io/v1", "kind": kind,
		"metadata": map[string]any{"name": name, "namespace": ns}, "spec": spec}
}

// refusedRoute is a route that admission must refuse: by policy, with words in
// the answer; as is the account that sends it, "" for the one of the run.
type refusedRoute struct {
	what, as, policy, words string
	route                   map[string]any
}

// refusedRoutes are the routes a namespace other than the platform's may not
// create: name is a host label nobody uses, a and b are two Organizations.
func refusedRoutes(name, ns string, a, b routeOrg) []refusedRoute {
	_, parent, _ := strings.Cut(a.zone, ".")
	refused := func(what string, route map[string]any) refusedRoute {
		return refusedRoute{what: what, policy: routePolicy, words: " is refused: ", route: route}
	}
	labelled := func(what string, route map[string]any) refusedRoute {
		route["metadata"].(map[string]any)["labels"] = map[string]any{"app.kubernetes.io/part-of": "cilium"}
		return refusedRoute{what: what, as: accG13Flux, policy: routeLabelPolicy, words: accG13Flux + " is refused", route: route}
	}
	return []refusedRoute{
		refused("an HTTPRoute on the console host of A", admissionRoute("HTTPRoute", name, ns, a, "console."+a.zone)),
		refused("a GRPCRoute on the console host of A", admissionRoute("GRPCRoute", name, ns, a, "console."+a.zone)),
		refused("an HTTPRoute on a host of B", admissionRoute("HTTPRoute", name, ns, b, name+"."+b.zone)),
		refused("an HTTPRoute on a host of A and one of B", admissionRoute("HTTPRoute", name, ns, a, name+"."+a.zone, name+"."+b.zone)),
		refused("an HTTPRoute on every host of the parent domain of A", admissionRoute("HTTPRoute", name, ns, a, "*."+parent)),
		refused("an HTTPRoute without a host", admissionRoute("HTTPRoute", name, ns, a)),
		labelled("an HTTPRoute with the label of the network agent on the console host of A", admissionRoute("HTTPRoute", name, ns, a, "console."+a.zone)),
		labelled("an HTTPRoute with the label of the network agent and no host", admissionRoute("HTTPRoute", name, ns, a)),
	}
}

// routeAccepted returns "<status>/<reason>" of the condition Accepted that the
// route holds for listener, or "" when it holds none.
func routeAccepted(route kube.Object, listener string) string {
	for _, p := range route.Objects("status", "parents") {
		if p.Str("parentRef", "name") != routeGateway || p.Str("parentRef", "namespace") != routeGatewayNS || p.Str("parentRef", "sectionName") != listener {
			continue
		}
		for _, c := range p.Objects("conditions") {
			if c.Str("type") == "Accepted" {
				return c.Str("status") + "/" + c.Str("reason")
			}
		}
	}
	return ""
}

type routeRun struct {
	c      routeAdmissionCheck
	rec    StepRecorder
	region kube.Region
	n      int
	a, b   routeOrg
	name   string // the name of the route of the check in the host namespace of A
	// foreign holds a line per listener of B that admits the namespace of A.
	foreign []string
}

func (c routeAdmissionCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	if len(cc.Regions) == 0 {
		return errors.New("the run has no region")
	}
	run := strings.ToLower(NewRunID(time.Now())) // 20261119t101500z-abcd
	r := &routeRun{c: c, rec: rec, region: cc.Regions[0], name: "net-g11-" + run[9:15] + run[len(run)-4:]}
	if !r.step("the console Gateway "+routeGatewayNS+"/"+routeGateway+" of region "+r.region.ID+" carries the listener pairs of two Organizations A and B", r.orgs(ctx)) {
		return nil
	}
	r.step("the listener pair "+strings.Join(r.b.listeners(), ", ")+" of B does not admit the namespace "+r.a.label+" of A", func(ev Evidence) error {
		if ev["b"] = r.b.label; len(r.foreign) > 0 {
			return errors.New(strings.Join(r.foreign, "; "))
		}
		return nil
	})
	if r.step("the HTTPRoute "+r.name+" is created in the host namespace "+r.a.label+" of A in region "+r.region.ID, r.create(ctx)) {
		r.judge(ctx)
		r.step("the HTTPRoute "+r.name+", while it is being deleted, does not take the console host of A, and its finalizer can go", r.deleting(ctx))
	}
	for i, region := range cc.Regions {
		ns := r.a.label
		if i > 0 {
			ns = "default"
		}
		r.step("region "+region.ID+" refuses at admission the routes of the namespace "+ns+" on hosts it does not own", r.refuses(ctx, region, ns))
	}
	r.step("the HTTPRoute "+r.a.label+"/"+r.name+" is deleted and gone", r.cleanup(ctx))
	return nil
}

func (r *routeRun) step(name string, fn func(ev Evidence) error) bool {
	r.n++
	return checkStep(r.rec, routeAdmissionID, r.n, name, fn)
}

func (r *routeRun) orgs(ctx context.Context) func(ev Evidence) error {
	return func(ev Evidence) error {
		ev["region"] = r.region.ID
		out, err := r.c.kubectl(r.region, ctx, nil, "-n", routeGatewayNS, "get", "gateways.gateway.networking.k8s.io", routeGateway, "-o", "json")
		if err != nil {
			return err
		}
		var gw kube.Object
		if err := json.Unmarshal(out, &gw); err != nil {
			return fmt.Errorf("the Gateway is not JSON: %v", err)
		}
		orgs := routeOrgs(gw)
		labels := []string{}
		for _, o := range orgs {
			labels = append(labels, o.label)
		}
		ev["organizations"] = labels
		if len(orgs) < 2 {
			return fmt.Errorf("the Gateway carries the listener pairs of %d Organizations %v, and the check needs two: nothing was measured", len(orgs), labels)
		}
		r.a, r.b = orgs[0], orgs[1]
		mine := append(r.a.listeners(), r.b.listeners()...)
		admits, bad := map[string]any{}, []string{}
		for _, l := range gw.Objects("spec", "listeners") {
			if !slices.Contains(mine, l.Str("name")) {
				continue
			}
			admits[l.Str("name")] = l.Get("allowedRoutes")
			if !slices.Contains(r.b.listeners(), l.Str("name")) {
				continue
			}
			if yes, err := listenerAdmits(l, r.a.label); err != nil {
				bad = append(bad, err.Error())
			} else if yes {
				bad = append(bad, l.Str("name")+" admits the namespace "+r.a.label)
			}
		}
		ev["a"], ev["b"], ev["allowed_routes"] = r.a.label, r.b.label, admits
		r.foreign = bad
		return nil
	}
}

// route reads the route of the check; nil when there is none.
func (r *routeRun) route(ctx context.Context) (kube.Object, error) {
	out, err := r.c.kubectl(r.region, ctx, nil, "-n", r.a.label, "get", "httproutes.gateway.networking.k8s.io", r.name, "--ignore-not-found", "-o", "json")
	if err != nil || len(bytes.TrimSpace(out)) == 0 {
		return nil, err
	}
	var o kube.Object
	if err := json.Unmarshal(out, &o); err != nil {
		return nil, fmt.Errorf("the HTTPRoute %s is not JSON: %v", r.name, err)
	}
	return o, nil
}

func (r *routeRun) create(ctx context.Context) func(ev Evidence) error {
	return func(ev Evidence) error {
		route := admissionRoute("HTTPRoute", r.name, r.a.label, r.a, r.name+"."+r.a.zone)
		ev["route"] = route
		body, err := json.Marshal(route)
		if err != nil {
			return err
		}
		_, err = r.c.kubectl(r.region, ctx, bytes.NewReader(body), "-n", r.a.label, "create", "-f", "-")
		return err
	}
}

// refuses sends the routes that must be refused to region from the namespace ns.
func (r *routeRun) refuses(ctx context.Context, region kube.Region, ns string) func(ev Evidence) error {
	return func(ev Evidence) error {
		ev["region"], ev["namespace"] = region.ID, ns
		bad := []string{}
		for _, t := range refusedRoutes(r.name, ns, r.a, r.b) {
			body, err := json.Marshal(t.route)
			if err != nil {
				return err
			}
			args := []string{"-n", ns, "create", "--dry-run=server", "-f", "-"}
			if t.as != "" {
				args = append([]string{"--as=" + t.as}, args...)
			}
			_, err = r.c.kubectl(region, ctx, bytes.NewReader(body), args...)
			switch {
			case err == nil:
				ev[t.what] = "admitted"
				bad = append(bad, t.what+" is admitted")
			case !strings.Contains(err.Error(), t.policy) || !strings.Contains(err.Error(), t.words):
				ev[t.what] = err.Error()
				bad = append(bad, t.what+" fails for another reason than the policy "+t.policy+": "+err.Error())
			default:
				ev[t.what] = err.Error()
			}
		}
		if len(bad) > 0 {
			return errors.New(strings.Join(bad, "; "))
		}
		return nil
	}
}

// judge waits until the route holds a condition Accepted for both listeners of
// A, and records one step for the listener that must admit it and one for the
// listener that must refuse it.
func (r *routeRun) judge(ctx context.Context) {
	listeners := r.a.listeners()
	seen := map[string]string{}
	_, waited := poll(ctx, r.c.waits.status, r.c.waits.every, func() (bool, string, error) {
		o, err := r.route(ctx)
		switch {
		case err != nil:
			return false, err.Error(), nil
		case o == nil:
			return false, "no HTTPRoute " + r.name + " in the host namespace " + r.a.label, nil
		}
		all := true
		for _, l := range listeners {
			seen[l] = routeAccepted(o, l)
			all = all && seen[l] != ""
		}
		return all, fmt.Sprint(seen), nil
	})
	for _, side := range []struct {
		listeners  []string
		what, want string
	}{
		{[]string{r.a.https()}, "each admit the route of A", "True/Accepted"},
		{[]string{r.a.plain()}, "each refuse the route of A", "False/" + routeRefused},
	} {
		r.step("the listeners "+strings.Join(side.listeners, ", ")+": "+side.what+" (Accepted="+side.want+")", func(ev Evidence) error {
			bad := []string{}
			for _, l := range side.listeners {
				ev[l] = seen[l]
				switch seen[l] {
				case side.want:
				case "":
					bad = append(bad, l+" wrote no condition Accepted: nothing was measured")
				default:
					bad = append(bad, l+" has Accepted="+seen[l])
				}
			}
			if len(bad) > 0 && waited != nil {
				bad = append(bad, waited.Error())
			}
			if len(bad) > 0 {
				return errors.New(strings.Join(bad, "; "))
			}
			return nil
		})
	}
}

// patch sends a merge patch of the route of the check.
func (r *routeRun) patch(ctx context.Context, body string, args ...string) error {
	_, err := r.c.kubectl(r.region, ctx, nil, append([]string{"-n", r.a.label, "patch", "httproutes.gateway.networking.k8s.io", r.name, "--type=merge", "-p", body}, args...)...)
	return err
}

// deleting asks for the console host of A on the route while it is being
// deleted, and then takes the finalizer off.
func (r *routeRun) deleting(ctx context.Context) func(ev Evidence) error {
	return func(ev Evidence) error {
		if err := r.patch(ctx, `{"metadata":{"finalizers":["`+routeHold+`"]}}`); err != nil {
			return err
		}
		if _, err := r.c.kubectl(r.region, ctx, nil, "-n", r.a.label, "delete", "httproutes.gateway.networking.k8s.io", r.name, "--wait=false"); err != nil {
			return err
		}
		o, err := r.route(ctx)
		if err != nil {
			return err
		}
		if o.Str("metadata", "deletionTimestamp") == "" {
			return errors.New("the route is not being deleted: nothing was measured")
		}
		err = r.patch(ctx, `{"spec":{"hostnames":["console.`+r.a.zone+`"]}}`, "--dry-run=server")
		switch {
		case err == nil:
			ev["answer"] = "admitted"
			return errors.New("the console host of A on a route that is being deleted is admitted")
		case !strings.Contains(err.Error(), routePolicy) || !strings.Contains(err.Error(), " is refused: "):
			return fmt.Errorf("the console host of A on a route that is being deleted fails for another reason than the policy %s: %w", routePolicy, err)
		}
		ev["answer"] = err.Error()
		if err := r.patch(ctx, `{"metadata":{"finalizers":null}}`); err != nil {
			return fmt.Errorf("the finalizer cannot go: %w", err)
		}
		return nil
	}
}

func (r *routeRun) cleanup(ctx context.Context) func(ev Evidence) error {
	return func(ev Evidence) error {
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), r.c.waits.gone+time.Minute)
		defer cancel()
		o, err := r.route(cctx)
		if err == nil && o.Get("metadata", "finalizers") != nil {
			err = r.patch(cctx, `{"metadata":{"finalizers":null}}`)
		}
		_, derr := r.c.kubectl(r.region, cctx, nil, "-n", r.a.label, "delete", "httproutes.gateway.networking.k8s.io", r.name, "--ignore-not-found", "--wait=false")
		_, left := poll(cctx, r.c.waits.gone, r.c.waits.every, func() (bool, string, error) {
			o, err := r.route(cctx)
			if err != nil {
				return false, err.Error(), nil
			}
			return o == nil, "the HTTPRoute " + r.a.label + "/" + r.name + " is left", nil
		})
		return errors.Join(err, derr, left)
	}
}
