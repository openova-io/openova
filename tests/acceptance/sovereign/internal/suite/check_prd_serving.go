package suite

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/modelcontract"
)

// Checks PRD-G03 and PRD-G04, the model plane of the AI hub.
//
// PRD-G03, Model endpoints private. In every region the check reads every
// Service of namespace model-serving, each with the Helm release that owns it:
// none may be reachable from outside the cluster (spec.type LoadBalancer or
// NodePort, an entry in spec.externalIPs, or an address in
// status.loadBalancer.ingress). It reads every route object of the Gateway API
// (each kind whose name ends in "routes") and every Ingress: none may name a
// Service of model-serving as its backend. In a region with such a Service,
// every TCP port of it is dialed
// from a Pod of namespace default, which must be denied (the dial times out,
// with a ready endpoint), and from a Pod of namespace model-gateway that
// carries the meter's label, which must connect. The dials are the Dialer of
// check NET-G06; its Pods are deleted, and the check waits until they are gone,
// so that no Pod with the meter's label outlives the check. A run in which no
// region has a Service in model-serving measured nothing and fails.
//
// PRD-G04, Embeddings served inside the Sovereign. On the session of the model
// checks (check_aip_model.go: the gateway, every meter pod and the agent token
// of Organization conformance): GET /v1/models lists embed-default with
// owned_by embedding; POST /v1/embeddings on embed-default returns one vector
// of the length that the release of bp-bge declares in its HelmRelease
// (spec.values.embedding.dimensions; a release that declares none fails); and
// exactly one meter pod has the published event of that request, for the
// token's Organization, with resource.id embed-default. The credential is the
// Organization's agent token: model contract section 1.1 names a virtual key
// only once AIP-270 has built them, and the model checks AIP-G02 to AIP-G04
// call the gateway with this token.
const (
	prdG03ID       = "PRD-G03"
	prdG04ID       = "PRD-G04"
	prdServingNS   = "model-serving"
	prdReleaseKey  = "meta.helm.sh/release-name"
	prdEmbedAlias  = "embed-default"
	prdEmbedOwner  = "embedding"
	prdBGEChart    = "bp-bge"
	prdGoneTimeout = "60s"
)

// prdOutside is the source of the dials that must be denied, prdMeter that of the dials that must
// connect: a Pod of model-gateway with the label of the meter pods (modelMeterLabel).
var (
	prdOutside = DialSource{Namespace: "default"}
	prdMeter   = func() DialSource {
		k, v, _ := strings.Cut(modelMeterLabel, "=")
		return DialSource{Namespace: modelNS, Labels: map[string]string{k: v}}
	}()
)

func init() {
	RegisterCheck(prdServingCheck{kubectl: kube.Region.Run})
	RegisterCheck(modelCheck{id: prdG04ID, steps: prdEmbedding{kubectl: kube.Region.Run}.steps})
}

// prdEmbedding holds the steps of PRD-G04 and the kubectl that reads the HelmRelease of bp-bge.
type prdEmbedding struct{ kubectl kubectlFunc }

type prdServingCheck struct{ kubectl kubectlFunc }

func (prdServingCheck) ID() string { return prdG03ID }

// prdService is a Service of model-serving: its name, its release, its TCP ports, and what makes it
// reachable from outside the cluster (empty: nothing).
type prdService struct {
	name, release, exposed string
	ports                  []int
}

func (c prdServingCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	if len(cc.Regions) == 0 {
		return errors.New("the run has no region")
	}
	run, n, judged := strings.ToLower(NewRunID(time.Now())), 0, 0
	step := func(name string, fn func(ev Evidence) error) bool {
		n++
		return checkStep(rec, prdG03ID, n, name, fn)
	}
	for _, region := range cc.Regions {
		var svcs []prdService
		if !step("region "+region.ID+": the Services of namespace model-serving and their releases are read", func(ev Evidence) error {
			var err error
			svcs, err = c.services(ctx, region)
			names := []string{}
			for _, s := range svcs {
				names = append(names, s.name+" (release "+s.release+")")
			}
			ev["region"], ev["services"] = region.ID, names
			return err
		}) {
			continue
		}
		step("region "+region.ID+": no Service of namespace model-serving is reachable from outside the cluster", func(ev Evidence) error {
			exposed := []string{}
			for _, s := range svcs {
				if s.exposed != "" {
					exposed = append(exposed, s.name+" ("+s.exposed+")")
				}
			}
			if ev["exposed"] = exposed; len(exposed) > 0 {
				return fmt.Errorf("%d Services of %s are reachable from outside the cluster: %s", len(exposed), prdServingNS, strings.Join(exposed, "; "))
			}
			return nil
		})
		step("region "+region.ID+": no route object names a Service of namespace model-serving", func(ev Evidence) error {
			refs, kinds, err := c.routeRefs(ctx, region)
			ev["kinds"], ev["selecting"] = kinds, refs
			if err == nil && len(refs) > 0 {
				err = fmt.Errorf("%d route objects name a Service of %s: %s", len(refs), prdServingNS, strings.Join(refs, "; "))
			}
			return err
		})
		if len(svcs) > 0 {
			judged += len(svcs)
			c.dials(ctx, region, run, svcs, step)
		}
	}
	if judged == 0 {
		step("a region has a Service in namespace model-serving", func(Evidence) error {
			return fmt.Errorf("no region has a Service in namespace %s: no release was measured", prdServingNS)
		})
	}
	return nil
}

func (c prdServingCheck) list(ctx context.Context, region kube.Region, args ...string) ([]kube.Object, error) {
	out, err := c.kubectl(region, ctx, nil, append([]string{"get"}, append(args, "-o", "json")...)...)
	if err != nil {
		return nil, err
	}
	var l kube.List
	if err := json.Unmarshal(out, &l); err != nil {
		return nil, fmt.Errorf("[%s] kubectl get %s is not JSON: %v", region.ID, args[0], err)
	}
	return l.Items, nil
}

func (c prdServingCheck) services(ctx context.Context, region kube.Region) ([]prdService, error) {
	items, err := c.list(ctx, region, "services", "-n", prdServingNS)
	if err != nil {
		return nil, err
	}
	out := []prdService{}
	for _, o := range items {
		s := prdService{name: o.Name(), release: o.Str("metadata", "annotations", prdReleaseKey), exposed: prdExposure(o)}
		for _, p := range o.Objects("spec", "ports") {
			if pr := p.Str("protocol"); pr == "" || pr == "TCP" {
				s.ports = append(s.ports, p.Int("port"))
			}
		}
		if len(s.ports) == 0 {
			return nil, fmt.Errorf("the Service %s/%s has no TCP port, so no dial can judge it", prdServingNS, s.name)
		}
		out = append(out, s)
	}
	return out, nil
}

// prdExposure says what makes the Service o reachable from outside the cluster: its type
// LoadBalancer or NodePort, its externalIPs, the addresses of its load balancer status. Empty: none.
func prdExposure(o kube.Object) string {
	why := []string{}
	if t := o.Str("spec", "type"); t == "LoadBalancer" || t == "NodePort" {
		why = append(why, "type "+t)
	}
	if ips, _ := o.Get("spec", "externalIPs").([]any); len(ips) > 0 {
		why = append(why, fmt.Sprintf("externalIPs %v", ips))
	}
	for _, in := range o.Objects("status", "loadBalancer", "ingress") {
		why = append(why, "load balancer address "+in.Str("ip")+in.Str("hostname"))
	}
	return strings.Join(why, ", ")
}

// routeRefs returns "<kind> <namespace>/<name> -> <service>" for every backend of a route object or
// an Ingress that is a Service of model-serving, and the kinds it read. A region that serves no
// HTTPRoute is an error: its routes were not read.
func (c prdServingCheck) routeRefs(ctx context.Context, region kube.Region) (refs, kinds []string, err error) {
	out, err := c.kubectl(region, ctx, nil, "api-resources", "--api-group=gateway.networking.k8s.io", "--verbs=list", "-o", "name")
	if err != nil {
		return nil, nil, err
	}
	for _, k := range strings.Fields(string(out)) {
		if plural, _, _ := strings.Cut(k, "."); strings.HasSuffix(plural, "routes") {
			kinds = append(kinds, k)
		}
	}
	if !slices.Contains(kinds, "httproutes.gateway.networking.k8s.io") {
		return nil, kinds, fmt.Errorf("region %s serves no httproutes.gateway.networking.k8s.io, so its routes were not read", region.ID)
	}
	kinds = append(kinds, "ingresses.networking.k8s.io")
	items, err := c.list(ctx, region, strings.Join(kinds, ","), "-A")
	if err != nil {
		return nil, kinds, err
	}
	refs = []string{}
	for _, o := range items {
		for _, b := range prdBackends(o) {
			ns, kind := b.Str("namespace"), b.Str("kind")
			if ns == "" {
				ns = o.Namespace()
			}
			if ns == prdServingNS && (kind == "" || kind == "Service") && b.Str("group") == "" {
				refs = append(refs, o.Str("kind")+" "+o.Namespace()+"/"+o.Name()+" -> "+b.Str("name"))
			}
		}
	}
	return refs, kinds, nil
}

// prdBackends returns the backends of a route object (rules[].backendRefs and the backend of a
// requestMirror filter of a rule or of a backendRef) or of an Ingress (its default backend and
// every path's backend Service).
func prdBackends(o kube.Object) []kube.Object {
	out := []kube.Object{}
	if o.Str("kind") == "Ingress" {
		add := func(b any) {
			if m, ok := b.(map[string]any); ok {
				out = append(out, kube.Object{"name": m["name"]})
			}
		}
		add(o.Get("spec", "defaultBackend", "service"))
		for _, r := range o.Objects("spec", "rules") {
			for _, p := range r.Objects("http", "paths") {
				add(p.Get("backend", "service"))
			}
		}
		return out
	}
	for _, r := range o.Objects("spec", "rules") {
		refs, filters := r.Objects("backendRefs"), r.Objects("filters")
		out = append(out, refs...)
		for _, b := range refs {
			filters = append(filters, b.Objects("filters")...)
		}
		for _, f := range filters {
			if m, ok := f.Get("requestMirror", "backendRef").(map[string]any); ok {
				out = append(out, m)
			}
		}
	}
	return out
}

// dials dials every port of svcs from outside model-gateway (deny) and as the meter (allow).
func (c prdServingCheck) dials(ctx context.Context, region kube.Region, run string, svcs []prdService, step modelStep) {
	d := &Dialer{Kubectl: c.kubectl, Region: region, Run: run}
	started := step("region "+region.ID+": a dial Pod is Ready in namespace default and one with the meter's label in model-gateway", func(ev Evidence) error {
		err := d.Start(ctx, []DialSource{prdOutside, prdMeter})
		ev["pods"] = d.Pods()
		return err
	})
	for _, s := range svcs {
		for _, port := range s.ports {
			to := DialTarget{Namespace: prdServingNS, Service: s.name, Port: port}
			for _, r := range []DialRow{{Name: "outside", From: prdOutside, To: to, Expect: "deny"}, {Name: "meter", From: prdMeter, To: to, Expect: "allow"}} {
				if !started {
					break // no dial without its Pods; the step above failed
				}
				step(fmt.Sprintf("region %s: a dial of %s (release %s) from %s is %s", region.ID, to, s.release, r.From.key(), r.Expect), func(ev Evidence) error {
					if r.Expect == "deny" {
						ready, err := d.ReadyEndpoints(ctx, to)
						if ev["ready_endpoints"] = ready; err == nil && ready == 0 {
							err = fmt.Errorf("the Service %s/%s has no ready endpoint: a timeout would prove nothing", prdServingNS, s.name)
						}
						if err != nil {
							return err
						}
					}
					res, err := d.Dial(ctx, r.From, to)
					if err != nil {
						return err
					}
					ev["control"], ev["observed"], ev["output"] = res.Control, res.Outcome, res.Output
					return judgeDial(r, res)
				})
			}
		}
	}
	if pods := d.Pods(); len(pods) > 0 {
		step("region "+region.ID+": the dial Pods are deleted and gone", func(ev Evidence) error {
			ev["pods"] = pods
			if err := d.Stop(ctx); err != nil {
				return err
			}
			gone, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
			defer cancel()
			for _, p := range pods {
				ns, name, _ := strings.Cut(p, "/")
				if _, err := c.kubectl(region, gone, nil, "-n", ns, "wait", "--for=delete", "pod/"+name, "--timeout="+prdGoneTimeout); err != nil {
					return fmt.Errorf("the dial Pod %s is not gone: %v", p, err)
				}
			}
			return nil
		})
	}
}

func (p prdEmbedding) steps(ctx context.Context, cc *CheckContext, s *modelSession, step modelStep) {
	step("GET /v1/models lists "+prdEmbedAlias+" with owned_by "+prdEmbedOwner, func(ev Evidence) error {
		owner, err := s.client.ModelOwner(ctx, prdEmbedAlias)
		if ev["owned_by"] = owner; err == nil && owner != prdEmbedOwner {
			err = fmt.Errorf("GET /v1/models lists %s with owned_by %q, want %s", prdEmbedAlias, owner, prdEmbedOwner)
		}
		return err
	})
	var dims int
	if !step("the HelmRelease of bp-bge in namespace model-serving declares embedding.dimensions", func(ev Evidence) error {
		var err error
		dims, err = prdDeclaredDimensions(ctx, prdServingCheck(p), cc.Regions[0])
		ev["region"], ev["dimensions"] = cc.Regions[0].ID, dims
		return err
	}) {
		return
	}
	var id string
	if !step("POST /v1/embeddings on "+prdEmbedAlias+" returns one vector of the declared dimensions", func(ev Evidence) error {
		var n int
		var err error
		id, n, err = prdEmbed(ctx, s.client)
		if ev["request_id"], ev["length"] = id, n; err == nil && n != dims {
			err = fmt.Errorf("the vector has %d numbers, the release declares %d", n, dims)
		}
		return err
	}) {
		return
	}
	step("one meter pod published the event of the request for the token's Organization with resource.id "+prdEmbedAlias, func(ev Evidence) error {
		e, err := s.entry(ctx, id)
		if err != nil {
			return err
		}
		d := e.Event.Data
		ev["status"], ev["published"], ev["organization"], ev["subject"], ev["resource_id"] = e.Status, e.Published, d.Organization, e.Event.Subject, d.Resource.ID
		switch {
		case e.Status != "ok" || !e.Published:
			return fmt.Errorf("the entry has status %q and published %v; want ok and true", e.Status, e.Published)
		case e.Organization != aipG07Org || d.Organization != aipG07Org || e.Event.Subject != aipG07Org:
			return fmt.Errorf("the entry names Organization %q, the event %q, its subject %q; the token's is %s", e.Organization, d.Organization, e.Event.Subject, aipG07Org)
		case e.Alias != prdEmbedAlias || d.Resource.ID != prdEmbedAlias:
			return fmt.Errorf("the entry names alias %q, the event resource.id %q; want %s", e.Alias, d.Resource.ID, prdEmbedAlias)
		}
		return nil
	})
}

// prdDeclaredDimensions returns spec.values.embedding.dimensions of the one HelmRelease of chart
// bp-bge whose target namespace is model-serving.
func prdDeclaredDimensions(ctx context.Context, c prdServingCheck, region kube.Region) (int, error) {
	items, err := c.list(ctx, region, "helmreleases.helm.toolkit.fluxcd.io", "-A")
	if err != nil {
		return 0, err
	}
	found := []kube.Object{}
	for _, o := range items {
		if o.Str("spec", "chart", "spec", "chart") == prdBGEChart && o.Str("spec", "targetNamespace") == prdServingNS {
			found = append(found, o)
		}
	}
	if len(found) != 1 {
		return 0, fmt.Errorf("[%s] %d HelmReleases of %s target namespace %s, want exactly 1", region.ID, len(found), prdBGEChart, prdServingNS)
	}
	v, ok := found[0].Get("spec", "values", "embedding", "dimensions").(float64)
	if !ok || v < 1 || v != float64(int(v)) {
		return 0, fmt.Errorf("the HelmRelease %s/%s declares embedding.dimensions %v, not a whole number", found[0].Namespace(), found[0].Name(), found[0].Get("spec", "values", "embedding", "dimensions"))
	}
	return int(v), nil
}

// prdEmbed posts one input to /embeddings on embed-default and returns the request identifier and
// the length of the one vector of the answer. The answer is 200 and echoes the x-request-id.
func prdEmbed(ctx context.Context, c modelcontract.Client) (string, int, error) {
	id := "prd-g04-" + strings.ToLower(NewRunID(time.Now()))
	body, _ := json.Marshal(map[string]any{"model": prdEmbedAlias, "input": "probe"})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(c.BaseURL, "/")+"/embeddings", bytes.NewReader(body))
	if err != nil {
		return id, 0, err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Request-Id", id)
	res, err := (&http.Client{Timeout: 60 * time.Second}).Do(req)
	if err != nil {
		return id, 0, fmt.Errorf("POST /v1/embeddings got no answer: %v", errors.Unwrap(err))
	}
	defer func() { _ = res.Body.Close() }()
	var doc struct {
		Data []struct {
			Embedding []float64 `json:"embedding"`
		} `json:"data"`
		Error struct{ Code string } `json:"error"`
	}
	derr := json.NewDecoder(io.LimitReader(res.Body, 8<<20)).Decode(&doc)
	switch {
	case res.StatusCode != http.StatusOK:
		return id, 0, fmt.Errorf("POST /v1/embeddings answered %d %q, want 200", res.StatusCode, doc.Error.Code)
	case res.Header.Get("X-Request-Id") != id:
		return id, 0, fmt.Errorf("the answer carries x-request-id %q, the request %s", res.Header.Get("X-Request-Id"), id)
	case derr != nil || len(doc.Data) != 1:
		return id, 0, fmt.Errorf("the answer holds %d vectors, want 1 (%v)", len(doc.Data), derr)
	}
	return id, len(doc.Data[0].Embedding), nil
}
