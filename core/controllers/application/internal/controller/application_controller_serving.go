// application_controller_serving.go — ADR-0015 D7: the per-region `Serving`
// condition, from a FUNCTIONAL probe.
//
// HelmRelease Ready says Helm applied the manifests. Backing Ready says the
// operator-managed object (CNPG Cluster) reports itself ready. Neither says the
// thing the User bought WORKS: on one installation a wordpress database reported
// Ready=True while every commit blocked, because the primary declares
// `synchronous.dataDurability: required` and its synchronous standby
// has sat in "Setting up primary" for 58 days.
//
// Serving answers "does it work, here, now" with two cheap native probes:
//
//  1. ENDPOINT ANSWERS. For every HTTPRoute the app's HelmRelease installed
//     (label app.kubernetes.io/instance=<hr> or helm.toolkit.fluxcd.io/name=<hr>)
//     the controller GETs the Blueprint's declared healthPath (default "/")
//     THROUGH the region's own gateway (the load balancer addresses of Service
//     `cilium-gateway-<gateway>` in the gateway's namespace, taken from the
//     route's parentRefs[0]) with Host = the route hostname. Status < 500 =
//     serving. 5xx or a failure on the standing connection = not serving; no
//     connection to the gateway = Unknown. The probe goes through the gateway rather than to
//     the pod because tenant namespaces carry NetworkPolicies that admit only
//     same-namespace + gateway traffic (acmewalk307 `allow-same-org`), so a
//     direct controller→pod GET would be a false negative by construction —
//     and the gateway path is the one a User's request actually takes.
//
//  2. DATABASE ACCEPTS A WRITE. For every backing CNPG Cluster that REQUIRES
//     synchronous replication (spec.postgresql.synchronous.dataDurability=
//     required, or legacy spec.minSyncReplicas>0) the controller counts the
//     synchronous standbys that can acknowledge a commit: the cluster's own
//     ready replicas (readyInstances-1, capped by maxStandbyNamesFromCluster)
//     plus every standbyNamesPre/Post entry that resolves to a same-namespace
//     CNPG Cluster whose own Ready condition is True. Fewer than required =
//     every commit blocks = not serving. A named standby that cannot be found
//     from here is UNKNOWN, never assumed present. No SQL, no credentials: the
//     native objects already carry the answer.
//
// Both probes live in core/controllers/pkg/serving.
//
// Region scope. This controller instance probes only its own region's
// cluster. For a plan region whose legs another region's Flux applies, it asks
// that region's Continuum observer (GET /v1/serving on
// continuum-<region-id>:8082, which runs BOTH probes from
// core/controllers/pkg/serving there — after a planned move the new writer's
// synchronous standby is checked in its own region). A region with no leg of
// this Application, or whose observer does not answer, reports Serving=Unknown
// with reason ServingNotObservable — never True. Aggregate Serving: False if
// this region is False, else the Primary region's verdict, so after a planned
// move of the Primary to a peer region the Application follows that region's
// verdict.
//
// An app that declares nothing probe-able (no HTTPRoute, no sync-required
// database) reports Serving=Unknown reason NoFunctionalProbeDeclared. That one
// reason does NOT gate Ready (open item: Blueprints must declare an endpoint or
// a probe-able backing so every app earns Serving) — otherwise every
// probe-less platform app would rotate to Ready=Unknown with nothing anyone
// could do about it from the app side.
package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/core/controllers/internal/placement"
	"github.com/openova-io/openova/core/controllers/pkg/serving"
)

// Serving condition vocabulary.
const (
	ConditionServing = "Serving"

	ReasonServing                      = "Serving"
	ReasonEndpointNotServing           = "EndpointNotServing"
	ReasonSynchronousStandbyMissing    = serving.ReasonSynchronousStandbyMissing
	ReasonSynchronousStandbyUnobserved = serving.ReasonSynchronousStandbyUnobserved
	ReasonServingNotObservable         = "ServingNotObservable"
	ReasonNoFunctionalProbe            = "NoFunctionalProbeDeclared"
	ReasonServingProbeUnverifiable     = "ServingProbeUnverifiable"
	ReasonGatewayUnreachable           = serving.ReasonGatewayUnreachable

	// ReasonProgressing — the HelmRelease(s) have not reported Ready yet.
	// Ready is Unknown in this state (ADR-0015 D7); before D7 it was True.
	ReasonProgressing = "Progressing"
)

var (
	// HTTPRouteGVR — Gateway API HTTPRoute (the app's declared route).
	HTTPRouteGVR = serving.HTTPRouteGVR
	// ServiceGVR — core Service (its status holds the gateway's addresses).
	ServiceGVR = serving.ServiceGVR
)

// condValue is one condition's {status, reason, message}.
type condValue struct {
	Status  string // "True" | "False" | "Unknown"
	Reason  string
	Message string
}

// ServingProbe, ServingProber and the production prober are the shared
// core/controllers/pkg/serving implementation — the Continuum observer runs
// the SAME probe for the regions this controller cannot see.
type (
	ServingProbe      = serving.Probe
	ServingProber     = serving.Prober
	httpServingProber = serving.HTTPProber
)

func (r *Reconciler) prober() ServingProber {
	if r.Prober != nil {
		return r.Prober
	}
	return httpServingProber{}
}

// servingRef is one HelmRelease whose installed objects the Serving probe
// examines: its name (= Helm release = instance label), the namespace its
// objects live in, and the canonical region id (ADR-0015 D3) of the region
// whose Flux applies it ("" for the legacy single-HR host path).
type servingRef struct{ hr, namespace, region string }

// servingResult is the per-region + aggregate Serving verdict.
type servingResult struct {
	aggregate condValue
	byRegion  map[string]condValue
}

// observeServing runs the functional probes for the local region, asks the
// peer regions' Continuum observers for theirs, and returns per-region +
// aggregate verdicts. Read-only (lists + gets + HTTP GETs).
func (r *Reconciler) observeServing(
	ctx context.Context,
	app *unstructured.Unstructured,
	bp *unstructured.Unstructured,
	plan placement.Plan,
	perClusterStatus []map[string]interface{},
) servingResult {
	refs := make([]servingRef, 0, len(perClusterStatus))
	for _, pcs := range perClusterStatus {
		hr, _ := pcs["hr"].(string)
		if hr == "" {
			continue
		}
		ns, _ := pcs["namespace"].(string)
		if ns == "" {
			ns = app.GetNamespace()
		}
		rg, _ := pcs["region"].(string)
		refs = append(refs, servingRef{hr: hr, namespace: ns, region: rg})
	}
	if len(refs) == 0 {
		refs = append(refs, servingRef{hr: app.GetName(), namespace: app.GetNamespace()})
	}

	// Probe every ref that lives in THIS region; a ref fanned out to another
	// region's cluster is not observable from here.
	var probed []condValue
	for _, ref := range refs {
		if ref.region != "" && !r.observesRegion(ref.region) {
			continue
		}
		probed = append(probed, r.probeHTTPRoutes(ctx, bp, ref)...)
		probed = append(probed, r.probeSyncStandbys(ctx, ref)...)
	}
	localVerdict := worstServing(probed)

	localName := r.localPlanRegion(plan)
	path := blueprintHealthPath(bp)
	res := servingResult{byRegion: map[string]condValue{}}
	for _, rp := range plan.Regions {
		if rp.Name == localName {
			res.byRegion[rp.Name] = localVerdict
			continue
		}
		res.byRegion[rp.Name] = r.peerRegionServing(ctx, app, rp.Name, refs, path)
	}

	// Aggregate: this region's False wins; else the Primary region's verdict
	// (a peer region's False reaches the aggregate only as the Primary's).
	if localVerdict.Status == "False" {
		res.aggregate = localVerdict
		return res
	}
	primary := plan.PrimaryRegion
	if primary == "" && len(plan.Regions) > 0 {
		primary = plan.Regions[0].Name
	}
	if v, ok := res.byRegion[primary]; ok {
		res.aggregate = v
	} else {
		res.aggregate = localVerdict
	}
	return res
}

// localPlanRegion picks which plan region this controller instance runs in.
// ADR-0015 D1/D3: the controller knows its own canonical region id
// (Cfg.LocalRegionID = SOVEREIGN_REGION_ID); a plan region is local when the
// region registry resolves it to that same id. No region letter, no
// substring match, no kubeconfig pivot. With no LocalRegionID (single-region
// / unconfigured) the controller observes every leg, so the first plan
// region — the declared Primary — is the one whose verdict it reports.
func (r *Reconciler) localPlanRegion(plan placement.Plan) string {
	if len(plan.Regions) == 0 {
		return ""
	}
	if id := r.Cfg.LocalRegionID; id != "" {
		for _, rp := range plan.Regions {
			if rp.Name == id {
				return rp.Name
			}
			if c, err := r.Cfg.Regions.Canonical(rp.Name); err == nil && c == id {
				return rp.Name
			}
		}
		return ""
	}
	return plan.Regions[0].Name
}

// peerRegionServing is the Serving verdict of plan region name, which this
// controller instance does not run in: the answer of that region's Continuum
// observer for every leg placed there, rolled up by worstServing. Unknown with
// reason ServingNotObservable when the region has no leg of this Application,
// when this instance observes every leg itself (no LocalRegionID), or when the
// observer does not answer for one of the legs.
func (r *Reconciler) peerRegionServing(ctx context.Context, app *unstructured.Unstructured, name string, refs []servingRef, path string) condValue {
	local := r.Cfg.LocalRegionID
	notObservable := condValue{
		Status: "Unknown",
		Reason: ReasonServingNotObservable,
		Message: fmt.Sprintf("region %s is not observable from the application-controller in region %s",
			name, local),
	}
	if local == "" {
		return notObservable
	}
	id := name
	if c, err := r.Cfg.Regions.Canonical(name); err == nil && c != "" {
		id = c
	}
	if id == local {
		return notObservable
	}
	var vs []condValue
	for _, ref := range refs {
		if ref.region != id {
			continue
		}
		v, err := r.askPeerServing(ctx, id, app, ref, path)
		if err != nil {
			notObservable.Message += ": " + err.Error()
			return notObservable
		}
		vs = append(vs, v)
	}
	if len(vs) == 0 {
		return notObservable
	}
	return worstServing(vs)
}

// peerServingAnswer is the Continuum observer's GET /v1/serving body
// (core/controllers/continuum/internal/observe ServingResponse).
type peerServingAnswer struct {
	Region  string `json:"region"`
	Status  string `json:"status"`
	Reason  string `json:"reason"`
	Message string `json:"message"`
}

// askPeerServing asks the Continuum observer of region for the Serving verdict
// of one leg: GET /v1/serving?namespace=<app ns>&app=<app>&helmRelease=<hr ns>/<hr>&path=<health path>.
// An error means no verdict: the observer did not answer, answered with a
// status other than 200, sent a body that does not decode, answered for
// another region, or sent a status outside True, False and Unknown.
func (r *Reconciler) askPeerServing(ctx context.Context, region string, app *unstructured.Unstructured, ref servingRef, path string) (condValue, error) {
	tmpl := strings.TrimSpace(r.Cfg.PeerObserverURLTemplate)
	if tmpl == "" {
		tmpl = DefaultPeerObserverURLTemplate
	}
	q := url.Values{}
	q.Set("namespace", app.GetNamespace())
	q.Set("app", app.GetName())
	q.Set("helmRelease", ref.namespace+"/"+ref.hr)
	q.Set("path", path)
	u := strings.ReplaceAll(tmpl, "{region}", region) + "/v1/serving?" + q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return condValue{}, err
	}
	resp, err := peerObserverHTTP.Do(req)
	if err != nil {
		return condValue{}, fmt.Errorf("GET /v1/serving: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return condValue{}, fmt.Errorf("GET /v1/serving answered HTTP %d", resp.StatusCode)
	}
	var a peerServingAnswer
	if err := json.NewDecoder(resp.Body).Decode(&a); err != nil {
		return condValue{}, fmt.Errorf("GET /v1/serving: %w", err)
	}
	if a.Region != region {
		return condValue{}, fmt.Errorf("GET /v1/serving asked region %s, answered by region %q", region, a.Region)
	}
	switch a.Status {
	case "True", "False", "Unknown":
	default:
		return condValue{}, fmt.Errorf("GET /v1/serving answered status %q", a.Status)
	}
	return condValue{Status: a.Status, Reason: a.Reason, Message: a.Message}, nil
}

// worstServing is serving.Worst over condValues: False > Unknown > True, and
// no probes at all = NoFunctionalProbeDeclared.
func worstServing(vs []condValue) condValue {
	in := make([]serving.Verdict, len(vs))
	for i, v := range vs {
		in[i] = serving.Verdict(v)
	}
	return condValue(serving.Worst(in))
}

// blueprintHealthPath returns the declared health path: the launchDefault
// endpoint's healthPath, else the first non-empty one, else "/".
func blueprintHealthPath(bp *unstructured.Unstructured) string {
	if bp == nil {
		return "/"
	}
	eps, _, _ := unstructured.NestedSlice(bp.Object, "spec", "endpoints")
	first := ""
	for _, e := range eps {
		em, ok := e.(map[string]interface{})
		if !ok {
			continue
		}
		hp, _ := em["healthPath"].(string)
		if hp == "" {
			continue
		}
		if ld, _ := em["launchDefault"].(bool); ld {
			return hp
		}
		if first == "" {
			first = hp
		}
	}
	if first != "" {
		return first
	}
	return "/"
}

// probeHTTPRoutes probes every HTTPRoute the HR installed.
func (r *Reconciler) probeHTTPRoutes(ctx context.Context, bp *unstructured.Unstructured, ref servingRef) []condValue {
	return fromVerdicts(serving.ProbeRoutes(ctx, r.Dynamic, r.prober(), ref.namespace, ref.hr, blueprintHealthPath(bp)))
}

func fromVerdict(v serving.Verdict) condValue {
	return condValue{Status: v.Status, Reason: v.Reason, Message: v.Message}
}

func fromVerdicts(vs []serving.Verdict) []condValue {
	out := make([]condValue, 0, len(vs))
	for _, v := range vs {
		out = append(out, fromVerdict(v))
	}
	return out
}

// probeSyncStandbys checks every backing CNPG Cluster the HR installed that
// requires synchronous replication (the shared serving.SyncStandbys; a
// cross-region standby is looked up at the peer observers' /v1/clusters).
func (r *Reconciler) probeSyncStandbys(ctx context.Context, ref servingRef) []condValue {
	return fromVerdicts(serving.SyncStandbys(ctx, r.Dynamic, ref.namespace, ref.hr, r.standbyInPeers))
}

// standbyInPeers is observeStandbyInPeers as a serving.StandbyLookup.
func (r *Reconciler) standbyInPeers(ctx context.Context, namespace, name string) (serving.Standby, bool) {
	st, ok := r.observeStandbyInPeers(ctx, namespace, name)
	return serving.Standby{Region: st.Region, Ready: st.Ready, Primary: st.Primary, Phase: st.Phase}, ok
}

// withRegionServing stamps each status.regions[] row's `conditions` with its
// region's Serving verdict (lastTransitionTime is reconciled against the prior
// object by preserveRegionTransitions in updateStatus).
func withRegionServing(regions []map[string]interface{}, res servingResult) []map[string]interface{} {
	now := time.Now().UTC().Format(time.RFC3339)
	for _, rs := range regions {
		name, _ := rs["name"].(string)
		v, ok := res.byRegion[name]
		if !ok {
			continue
		}
		rs["conditions"] = []interface{}{map[string]interface{}{
			"type":               ConditionServing,
			"status":             v.Status,
			"reason":             v.Reason,
			"message":            v.Message,
			"lastTransitionTime": now,
		}}
	}
	return regions
}

// preserveConditionTransitions keeps a condition's prior lastTransitionTime
// when its status did not change (ADR-0015 D7: `since` must mean since).
func preserveConditionTransitions(prior interface{}, next []interface{}) []interface{} {
	type seen struct{ status, ltt string }
	prev := map[string]seen{}
	if ps, ok := prior.([]interface{}); ok {
		for _, c := range ps {
			cm, ok := c.(map[string]interface{})
			if !ok {
				continue
			}
			t, _ := cm["type"].(string)
			st, _ := cm["status"].(string)
			ltt, _ := cm["lastTransitionTime"].(string)
			prev[t] = seen{st, ltt}
		}
	}
	for _, c := range next {
		cm, ok := c.(map[string]interface{})
		if !ok {
			continue
		}
		t, _ := cm["type"].(string)
		st, _ := cm["status"].(string)
		if p, ok := prev[t]; ok && p.status == st && p.ltt != "" {
			cm["lastTransitionTime"] = p.ltt
		}
	}
	return next
}

// preserveRegionTransitions keeps each region row's lastTransitionTime unless
// its ready/replicas changed, and each per-region condition's
// lastTransitionTime unless its status changed. Region rows are matched by
// name. A brand-new region row gets `now`.
func preserveRegionTransitions(prior interface{}, next []interface{}, now string) []interface{} {
	prev := map[string]map[string]interface{}{}
	if ps, ok := prior.([]interface{}); ok {
		for _, r := range ps {
			if rm, ok := r.(map[string]interface{}); ok {
				if n, _ := rm["name"].(string); n != "" {
					prev[n] = rm
				}
			}
		}
	}
	for _, r := range next {
		rm, ok := r.(map[string]interface{})
		if !ok {
			continue
		}
		n, _ := rm["name"].(string)
		old, had := prev[n]
		if !had {
			if _, set := rm["lastTransitionTime"]; !set {
				rm["lastTransitionTime"] = now
			}
			continue
		}
		if fmt.Sprint(old["ready"]) == fmt.Sprint(rm["ready"]) &&
			fmt.Sprint(old["replicas"]) == fmt.Sprint(rm["replicas"]) {
			if ltt, _ := old["lastTransitionTime"].(string); ltt != "" {
				rm["lastTransitionTime"] = ltt
			}
		}
		if nc, ok := rm["conditions"].([]interface{}); ok {
			rm["conditions"] = preserveConditionTransitions(old["conditions"], nc)
		}
	}
	return next
}
