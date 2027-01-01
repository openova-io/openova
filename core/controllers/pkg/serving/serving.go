// Package serving is the ONE functional "does it work, here, now" probe
// (ADR-0015 D7), shared by the application-controller (its own region) and
// the Continuum observer (every region, served to the others). It has two
// parts: the endpoint answers (ProbeRoutes) and the database accepts a write
// (SyncStandbys). A region's verdict needs both, wherever it is computed.
//
// For every HTTPRoute a HelmRelease installed (label
// app.kubernetes.io/instance=<release> or helm.toolkit.fluxcd.io/name=<release>)
// it GETs the Blueprint's declared health path THROUGH the region's own gateway
// (the load balancer addresses of Service `cilium-gateway-<gateway>` in the
// gateway's namespace, from the route's parentRefs[0]; GatewayInsideAddresses)
// with Host = the route hostname. Status < 500 = serving; 5xx or a failure on
// the standing connection = not serving; no connection to the gateway =
// Unknown/GatewayUnreachable, a finding about the gateway and not about the
// application. The probe goes through
// the gateway, not to the pod, because tenant namespaces admit only same-namespace
// + gateway traffic, and the gateway path is the one a User's request takes.
//
// Why it is shared: only the writer region holds the Application, so before
// this package a peer region's leg was "not observable" by construction. After
// a primary move to that region the Application could never become Ready again
// (measured 2026-11-12). The Continuum in each region now runs this same probe
// for its own legs and serves the verdict to the others.
package serving

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync/atomic"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
)

// Condition vocabulary (the application-controller's Serving condition).
const (
	ReasonServing                  = "Serving"
	ReasonEndpointNotServing       = "EndpointNotServing"
	ReasonNoFunctionalProbe        = "NoFunctionalProbeDeclared"
	ReasonServingProbeUnverifiable = "ServingProbeUnverifiable"
	// ReasonGatewayUnreachable: the check ran and got no connection to the
	// region's gateway. The application is not judged (Unknown), but the region
	// takes no traffic as far as the check can tell: Continuum's traffic-on
	// phase waits on this reason and on no other Unknown.
	ReasonGatewayUnreachable = "GatewayUnreachable"

	ReasonSynchronousStandbyMissing    = "SynchronousStandbyNotStreaming"
	ReasonSynchronousStandbyUnobserved = "SynchronousStandbyUnobservable"
)

// InstanceLabel is Helm's release label on every rendered object.
const InstanceLabel = "app.kubernetes.io/instance"

var (
	// HTTPRouteGVR — Gateway API HTTPRoute (the app's declared route).
	HTTPRouteGVR = schema.GroupVersionResource{Group: "gateway.networking.k8s.io", Version: "v1", Resource: "httproutes"}
	// ServiceGVR — core Service (its status holds the gateway's addresses).
	ServiceGVR = schema.GroupVersionResource{Group: "", Version: "v1", Resource: "services"}
	// CNPGClusterGVR — CloudNativePG Cluster (a backing database).
	CNPGClusterGVR = schema.GroupVersionResource{Group: "postgresql.cnpg.io", Version: "v1", Resource: "clusters"}
)

// Verdict is one condition's {status, reason, message}.
type Verdict struct {
	Status  string `json:"status"` // "True" | "False" | "Unknown"
	Reason  string `json:"reason"`
	Message string `json:"message"`
}

// Probe is one HTTP probe target.
type Probe struct {
	// Addr — host:port to dial (one address of the region's gateway).
	Addr string
	// Host — the route hostname (Host header + TLS SNI).
	Host string
	// Path — the declared health path.
	Path string
	// TLS — dial with TLS (ServerName=Host).
	TLS bool
}

// Prober performs one HTTP probe and returns the response status code. It
// returns an UnreachableError when it got no connection to p.Addr.
// Injectable so tests never open sockets.
type Prober interface {
	Probe(ctx context.Context, p Probe) (int, error)
}

// HTTPProber is the production prober: dial the gateway's address,
// send Host = route hostname, never follow redirects, 5s budget.
type HTTPProber struct{}

// Probe implements Prober.
func (HTTPProber) Probe(ctx context.Context, p Probe) (int, error) {
	dialer := &net.Dialer{Timeout: dialBudget}
	var connected atomic.Bool
	tr := &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			conn, err := dialer.DialContext(ctx, network, p.Addr)
			if err == nil {
				connected.Store(true)
			}
			return conn, err
		},
		// We are testing ROUTING (gateway → route → backend), not the
		// certificate chain; cert validity is cert-manager's Ready condition.
		TLSClientConfig:   &tls.Config{ServerName: p.Host, InsecureSkipVerify: true}, //nolint:gosec
		DisableKeepAlives: true,
	}
	client := &http.Client{
		Transport: tr,
		Timeout:   probeBudget,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	scheme := "http"
	if p.TLS {
		scheme = "https"
	}
	path := p.Path
	if path == "" {
		path = "/"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, scheme+"://"+p.Host+path, nil)
	if err != nil {
		return 0, err
	}
	resp, err := client.Do(req)
	if err != nil {
		if !connected.Load() {
			return 0, &UnreachableError{Addr: p.Addr, Err: err}
		}
		return 0, err
	}
	_ = resp.Body.Close()
	return resp.StatusCode, nil
}

// kindAbsent: the resource kind is not installed (no Gateway API here).
func kindAbsent(err error) bool {
	if err == nil {
		return false
	}
	return apierrors.IsNotFound(err) || meta.IsNoMatchError(err) || runtime.IsNotRegisteredError(err)
}

// ProbeRoutes probes every HTTPRoute the release installed in namespace.
// No routes = no verdicts (the caller decides what "nothing declared" means).
func ProbeRoutes(ctx context.Context, dyn dynamic.Interface, prober Prober, namespace, release, path string) []Verdict {
	seen := map[string]bool{}
	var routes []unstructured.Unstructured
	for _, sel := range []string{InstanceLabel + "=" + release, "helm.toolkit.fluxcd.io/name=" + release} {
		list, err := dyn.Resource(HTTPRouteGVR).Namespace(namespace).List(ctx, metav1.ListOptions{LabelSelector: sel})
		if err != nil {
			if kindAbsent(err) {
				continue
			}
			return []Verdict{{
				Status:  "Unknown",
				Reason:  ReasonServingProbeUnverifiable,
				Message: fmt.Sprintf("could not list HTTPRoutes in %s for %s: %v", namespace, release, err),
			}}
		}
		for _, it := range list.Items {
			if !seen[it.GetName()] {
				seen[it.GetName()] = true
				routes = append(routes, it)
			}
		}
	}
	out := make([]Verdict, 0, len(routes))
	for i := range routes {
		if ctx.Err() != nil {
			return append(out, notChecked(ctx, routes[i:]...))
		}
		v := ProbeRoute(ctx, dyn, prober, &routes[i], path)
		if ctx.Err() != nil && v.Reason == ReasonServingProbeUnverifiable {
			// Cut off inside this route: one verdict names it with all later ones.
			return append(out, notChecked(ctx, routes[i:]...))
		}
		out = append(out, v)
	}
	return out
}

// notChecked is the verdict on routes the caller's time did not suffice for. It
// judges neither the application nor the gateway: a probe that was cut off has
// seen neither of them fail.
func notChecked(ctx context.Context, routes ...unstructured.Unstructured) Verdict {
	ids := make([]string, len(routes))
	for i := range routes {
		ids[i] = routes[i].GetNamespace() + "/" + routes[i].GetName()
	}
	return Verdict{Status: "Unknown", Reason: ReasonServingProbeUnverifiable,
		Message: fmt.Sprintf("HTTPRoute %s not checked: the time for this answer ran out (%v)", strings.Join(ids, ", "), ctx.Err())}
}

// ProbeRoute probes one HTTPRoute through its parent gateway.
func ProbeRoute(ctx context.Context, dyn dynamic.Interface, prober Prober, rt *unstructured.Unstructured, path string) Verdict {
	id := rt.GetNamespace() + "/" + rt.GetName()
	hosts, _, _ := unstructured.NestedStringSlice(rt.Object, "spec", "hostnames")
	parents, _, _ := unstructured.NestedSlice(rt.Object, "spec", "parentRefs")
	if len(hosts) == 0 || hosts[0] == "" || len(parents) == 0 {
		return Verdict{Status: "Unknown", Reason: ReasonServingProbeUnverifiable,
			Message: fmt.Sprintf("HTTPRoute %s declares no hostname or no parent Gateway; nothing to probe", id)}
	}
	pm, _ := parents[0].(map[string]interface{})
	gw, _ := pm["name"].(string)
	gwNS, _ := pm["namespace"].(string)
	if gwNS == "" {
		gwNS = rt.GetNamespace()
	}
	if gw == "" {
		return Verdict{Status: "Unknown", Reason: ReasonServingProbeUnverifiable,
			Message: fmt.Sprintf("HTTPRoute %s parentRefs[0] names no Gateway", id)}
	}
	svcName := "cilium-gateway-" + gw
	svc, err := dyn.Resource(ServiceGVR).Namespace(gwNS).Get(ctx, svcName, metav1.GetOptions{})
	if err != nil {
		return Verdict{Status: "Unknown", Reason: ReasonServingProbeUnverifiable,
			Message: fmt.Sprintf("gateway Service %s/%s for HTTPRoute %s not readable: %v", gwNS, svcName, id, err)}
	}
	port, useTLS, ok := GatewayProbePort(svc)
	if !ok {
		return Verdict{Status: "Unknown", Reason: ReasonServingProbeUnverifiable,
			Message: fmt.Sprintf("gateway Service %s/%s exposes no 443/8443/%d/80/8080/%d port", gwNS, svcName, innerHTTPSPort, innerHTTPPort)}
	}
	addrs, err := GatewayInsideAddresses(svc)
	if err != nil {
		return Verdict{Status: "Unknown", Reason: ReasonGatewayUnreachable, Message: notReachedFromInside + err.Error()}
	}
	p := Probe{
		Host: hosts[0],
		Path: path,
		TLS:  useTLS,
	}
	scheme := "http"
	if useTLS {
		scheme = "https"
	}
	target := fmt.Sprintf("%s://%s%s via gateway %s/%s", scheme, p.Host, p.Path, gwNS, gw)
	code, err := probeGateway(ctx, prober, addrs, port, p)
	if err != nil && ctx.Err() != nil {
		return notChecked(ctx, *rt)
	}
	var unreachable *UnreachableError
	if errors.As(err, &unreachable) {
		return Verdict{Status: "Unknown", Reason: ReasonGatewayUnreachable,
			Message: fmt.Sprintf("%s%v (GET %s)", notReachedFromInside, unreachable, target)}
	}
	if err != nil {
		return Verdict{Status: "False", Reason: ReasonEndpointNotServing,
			Message: fmt.Sprintf("GET %s failed: %v", target, err)}
	}
	if code >= 500 {
		return Verdict{Status: "False", Reason: ReasonEndpointNotServing,
			Message: fmt.Sprintf("GET %s answered HTTP %d", target, code)}
	}
	return Verdict{Status: "True", Reason: ReasonServing,
		Message: fmt.Sprintf("GET %s answered HTTP %d", target, code)}
}

// The inner ports of a Gateway behind the firewall waf-coraza (ADR-0038 WF6,
// ADR-0050; README of platform/sovereign-tls-vars): its front takes the public
// ports of the same nodes. Cilium names the ports of a gateway Service port-<n>,
// so nothing but the number says which one speaks TLS.
const (
	innerHTTPSPort        = 8444 // the shared Gateway
	innerHTTPPort         = 8081
	consoleInnerHTTPSPort = 8445 // the console's own Gateway
	consoleInnerHTTPPort  = 8082
)

// GatewayProbePort picks the TLS listener (443/8443, the inner 8444/8445 or a
// port named https*), else the plain one (80/8080, the inner 8081/8082).
func GatewayProbePort(svc *unstructured.Unstructured) (int64, bool, bool) {
	ports, _, _ := unstructured.NestedSlice(svc.Object, "spec", "ports")
	var plain int64
	for _, p := range ports {
		pm, ok := p.(map[string]interface{})
		if !ok {
			continue
		}
		n, _ := pm["port"].(int64)
		name, _ := pm["name"].(string)
		if n == 443 || n == 8443 || n == innerHTTPSPort || n == consoleInnerHTTPSPort || strings.HasPrefix(name, "https") {
			return n, true, true
		}
		if plain == 0 && (n == 80 || n == 8080 || n == innerHTTPPort || n == consoleInnerHTTPPort) {
			plain = n
		}
	}
	if plain != 0 {
		return plain, false, true
	}
	return 0, false, false
}

// Worst rolls verdicts up: False > Unknown > True. Among Unknowns
// GatewayUnreachable comes first, because a move waits on it. No verdicts at
// all = NoFunctionalProbeDeclared.
func Worst(vs []Verdict) Verdict {
	if len(vs) == 0 {
		return Verdict{
			Status:  "Unknown",
			Reason:  ReasonNoFunctionalProbe,
			Message: "no functional probe declared: the app installed no HTTPRoute and no database that requires synchronous replication",
		}
	}
	var unknown *Verdict
	var msgs []string
	for i := range vs {
		switch vs[i].Status {
		case "False":
			return vs[i]
		case "Unknown":
			if unknown == nil || (vs[i].Reason == ReasonGatewayUnreachable && unknown.Reason != ReasonGatewayUnreachable) {
				unknown = &vs[i]
			}
		default:
			msgs = append(msgs, vs[i].Message)
		}
	}
	if unknown != nil {
		return *unknown
	}
	sort.Strings(msgs)
	return Verdict{Status: "True", Reason: ReasonServing, Message: strings.Join(msgs, "; ")}
}

// Standby is another region's view of a named synchronous standby (the
// Continuum observer's GET /v1/clusters answer).
type Standby struct {
	Region  string
	Ready   bool
	Primary bool
	Phase   string
}

func (s Standby) String() string {
	return fmt.Sprintf("%s (region %s, ready=%v, primary=%v)", s.Phase, s.Region, s.Ready, s.Primary)
}

// StandbyLookup finds a named CNPG Cluster in another region; ok=false when
// no region answered with it. A synchronous standby of a two-region pair
// lives in the OTHER region, which this region's API server cannot see.
type StandbyLookup func(ctx context.Context, namespace, name string) (Standby, bool)

// SyncStandbys checks every CNPG Cluster the release installed in namespace
// that requires synchronous replication. No such Cluster = no verdicts.
// peers may be nil: a standby outside this region is then unobservable.
func SyncStandbys(ctx context.Context, dyn dynamic.Interface, namespace, release string, peers StandbyLookup) []Verdict {
	list, err := dyn.Resource(CNPGClusterGVR).Namespace(namespace).List(ctx, metav1.ListOptions{
		LabelSelector: InstanceLabel + "=" + release,
	})
	if err != nil {
		if kindAbsent(err) {
			return nil
		}
		return []Verdict{{Status: "Unknown", Reason: ReasonServingProbeUnverifiable,
			Message: fmt.Sprintf("could not list CNPG Clusters in %s for %s: %v", namespace, release, err)}}
	}
	var out []Verdict
	for i := range list.Items {
		if v, ok := SyncStandby(ctx, dyn, &list.Items[i], peers); ok {
			out = append(out, v)
		}
	}
	return out
}

// SyncStandby returns (verdict, true) for a Cluster that requires synchronous
// replication, (_, false) for one that does not (no claim). It counts the
// synchronous standbys that can acknowledge a commit: the cluster's own ready
// replicas (readyInstances-1, capped by maxStandbyNamesFromCluster) plus every
// standbyNamesPre/Post entry that is a ready CNPG Cluster in the same
// namespace, or a ready non-primary one in another region (peers). Fewer than
// required = every commit blocks = not serving. A named standby found nowhere
// is UNKNOWN, never assumed present.
func SyncStandby(ctx context.Context, dyn dynamic.Interface, c *unstructured.Unstructured, peers StandbyLookup) (Verdict, bool) {
	id := c.GetNamespace() + "/" + c.GetName()
	// A replica cluster (spec.replica.enabled) is not the writer.
	if en, _, _ := unstructured.NestedBool(c.Object, "spec", "replica", "enabled"); en {
		return Verdict{}, false
	}
	required := int64(0)
	durability, _, _ := unstructured.NestedString(c.Object, "spec", "postgresql", "synchronous", "dataDurability")
	if sync, ok, _ := unstructured.NestedMap(c.Object, "spec", "postgresql", "synchronous"); ok && sync != nil {
		// CNPG default dataDurability is "required" when synchronous is set.
		if durability == "" || durability == "required" {
			if n, ok := sync["number"].(int64); ok {
				required = n
			} else {
				required = 1
			}
		}
	}
	legacy := ""
	if required == 0 {
		if m, ok, _ := unstructured.NestedInt64(c.Object, "spec", "minSyncReplicas"); ok && m > 0 {
			required = m
			legacy = " (spec.minSyncReplicas)"
		}
	}
	if required == 0 {
		return Verdict{}, false
	}
	if durability == "" {
		durability = "required"
	}

	available := int64(0)
	// In-cluster replicas.
	instances, _, _ := unstructured.NestedInt64(c.Object, "spec", "instances")
	readyInst, hasReady, _ := unstructured.NestedInt64(c.Object, "status", "readyInstances")
	if hasReady && readyInst > 1 && instances > 1 {
		inCluster := readyInst - 1
		if max, ok, _ := unstructured.NestedInt64(c.Object, "spec", "postgresql", "synchronous", "maxStandbyNamesFromCluster"); ok && max < inCluster {
			inCluster = max
		}
		if inCluster > 0 {
			available += inCluster
		}
	}
	// Named external standbys.
	var named []string
	for _, k := range []string{"standbyNamesPre", "standbyNamesPost"} {
		if ss, ok, _ := unstructured.NestedStringSlice(c.Object, "spec", "postgresql", "synchronous", k); ok {
			named = append(named, ss...)
		}
	}
	var problems []string
	unobserved := ""
	for _, n := range named {
		sb, err := dyn.Resource(CNPGClusterGVR).Namespace(c.GetNamespace()).Get(ctx, n, metav1.GetOptions{})
		if err != nil {
			// Not in this region: a cross-region standby. Ask the peer
			// regions' Continuum observers (ADR-0015 D8) instead of
			// reporting it unobservable forever (Refs #7067).
			if peers != nil {
				if st, ok := peers(ctx, c.GetNamespace(), n); ok {
					if st.Ready && !st.Primary {
						available++
					} else {
						problems = append(problems, fmt.Sprintf("standby %s is not ready: %s", n, st))
					}
					continue
				}
			}
			if unobserved == "" {
				unobserved = n
			}
			continue
		}
		st, rsn, msg := readyOf(sb)
		if st == "True" {
			available++
			continue
		}
		if st == "" {
			st = "absent"
		}
		detail := fmt.Sprintf("standby %s is not ready (Ready=%s", n, st)
		if msg != "" {
			detail += ": " + msg
		} else if rsn != "" {
			detail += ": " + rsn
		}
		problems = append(problems, detail+")")
	}
	if available >= required {
		return Verdict{Status: "True", Reason: ReasonServing,
			Message: fmt.Sprintf("primary %s has %d of %d required synchronous standby(s)", id, available, required)}, true
	}
	head := fmt.Sprintf("primary %s requires %d synchronous standby(s) (dataDurability=%s)%s", id, required, durability, legacy)
	if len(problems) > 0 {
		return Verdict{Status: "False", Reason: ReasonSynchronousStandbyMissing,
			Message: head + "; " + strings.Join(problems, "; ") + " — every commit blocks"}, true
	}
	if unobserved != "" {
		return Verdict{Status: "Unknown", Reason: ReasonSynchronousStandbyUnobserved,
			Message: fmt.Sprintf("%s; standby %s is not observable from this region", head, unobserved)}, true
	}
	return Verdict{Status: "False", Reason: ReasonSynchronousStandbyMissing,
		Message: fmt.Sprintf("%s; %d available — every commit blocks", head, available)}, true
}

// readyOf is the object's own Ready condition ("" when it has none).
func readyOf(obj *unstructured.Unstructured) (status, reason, message string) {
	conds, _, _ := unstructured.NestedSlice(obj.Object, "status", "conditions")
	for _, c := range conds {
		cm, ok := c.(map[string]interface{})
		if !ok {
			continue
		}
		if t, _ := cm["type"].(string); t != "Ready" {
			continue
		}
		s, _ := cm["status"].(string)
		rsn, _ := cm["reason"].(string)
		msg, _ := cm["message"].(string)
		return s, rsn, msg
	}
	return "", "", ""
}
