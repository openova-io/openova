package suite

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"sort"
	"strings"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// TEMPORARY marks a discovery value read from cluster state instead of from
// the console API. Every such value is named in the step evidence so a record
// shows exactly which inputs were not taken from the API.
const TEMPORARY = "TEMPORARY-fallback"

// notRequestedKey is the key of the record's subject under which a run names
// the discovery steps it left out because it requests no journey.
const notRequestedKey = "discovery_not_requested"

// journeyStep is a discovery step that only the journeys need: the own
// Organization (D0.3), its Environment over both regions (D0.4) and the
// Blueprint (D0.5). A run that requests a journey, and a discover run, run it
// like every other step. A run that requests no journey does not run it. The
// step then gets no entry in the steps of the record, because nothing was
// measured: its identifier is added to the list discovery_not_requested of the
// record's subject, and one line of the output says so. The return value is
// then true, so that the discovery goes on with the steps that every run needs.
func (r *runner) journeyStep(id, name string, fn func(ev Evidence) error) bool {
	if !r.noJourney {
		return r.step("D0", id, name, fn)
	}
	if r.run.Subject == nil {
		r.run.Subject = Evidence{}
	}
	left, _ := r.run.Subject[notRequestedKey].([]string)
	r.run.Subject[notRequestedKey] = append(left, id)
	_, _ = fmt.Fprintf(r.out, "  D0 %-6s not requested: the run requests no journey (%s)\n", id, name)
	return true
}

// discover resolves every reference the journeys use FROM EXISTING OBJECTS —
// the suite never fabricates an Org, Environment or Region id. A run that
// requests no journey leaves out the three steps that only the journeys need
// (journeyStep). Its reads are retried as reach.go says.
func (r *runner) discover(ctx context.Context) (ok bool) {
	r.reaching(func() { ok = r.discoverSteps(ctx) })
	return ok
}

func (r *runner) discoverSteps(ctx context.Context) bool {
	ok := r.step("D0", "D0.1", "session authenticates as owner (GET /api/v1/whoami)", func(ev Evidence) error {
		var who struct {
			Tier          string `json:"tier"`
			DeploymentID  string `json:"deploymentId"`
			SovereignFQDN string `json:"sovereignFQDN"`
			Mode          string `json:"mode"`
		}
		if _, err := r.api.Get(ctx, "/api/v1/whoami", &who); err != nil {
			return err
		}
		ev["tier"], ev["deploymentId"], ev["sovereignFQDN"], ev["mode"] = who.Tier, who.DeploymentID, who.SovereignFQDN, who.Mode
		if who.Tier != "owner" {
			return fmt.Errorf("session tier=%q, need owner (installs and placement edits are owner/sovereign-admin actions)", who.Tier)
		}
		r.dep = nonEmpty(r.cfg.DeploymentID, who.DeploymentID)
		r.fqdn = who.SovereignFQDN
		if r.dep == "" {
			return fmt.Errorf("no deployment id (whoami returned none; pass --deployment)")
		}
		if r.cfg.DeploymentID != "" && who.DeploymentID != "" && r.cfg.DeploymentID != who.DeploymentID {
			return fmt.Errorf("--deployment %s but the console serves deployment %s", r.cfg.DeploymentID, who.DeploymentID)
		}
		r.run.DeploymentID = r.dep
		return nil
	})
	if !ok {
		return false
	}

	// The title counts the regions of the control plane, not the workload region.
	identity := "regions: each kubeconfig IS the region it claims; ids from the region registry"
	if r.single {
		identity = "region: the kubeconfig IS the region it claims; its id from the region registry"
	}
	ok = r.step("D0", "D0.2", identity, func(ev Evidence) error {
		var keys []string
		known, published, unpublished := map[string][]string{}, map[string][]string{}, []string{}
		for _, reg := range r.regions() {
			key, ips, err := regionIdentity(ctx, reg)
			if err != nil {
				return err
			}
			if _, same := known[key]; same {
				return fmt.Errorf("both kubeconfigs report region %s — they point at the same cluster", key)
			}
			keys, known[key] = append(keys, key), ips
			if published[key], err = regionAddresses(ctx, reg); err != nil {
				unpublished = append(unpublished, err.Error())
			}
		}
		if r.cfg.RegionA != "" && r.cfg.RegionA != keys[0] {
			return fmt.Errorf("--region-a %s but kubeconfig-a is region %s", r.cfg.RegionA, keys[0])
		}
		subject := map[string]string{"A": keys[0]}
		r.A.ID, ev["regionA"] = keys[0], keys[0]
		if !r.single {
			if r.cfg.RegionB != "" && r.cfg.RegionB != keys[1] {
				return fmt.Errorf("--region-b %s but kubeconfig-b is region %s", r.cfg.RegionB, keys[1])
			}
			r.B.ID, ev["regionB"], subject["B"] = keys[1], keys[1], keys[1]
		}
		ev["identity_source"] = TEMPORARY + ": SOVEREIGN_REGION_KEY of the bootstrap variables per kubeconfig"

		// D3 target: the Sovereign's region list is the registry.
		res, err := r.api.Do(ctx, "GET", "/api/v1/sovereigns/"+url.PathEscape(r.dep)+"/regions", nil)
		if err != nil {
			return err
		}
		switch {
		case res.Status == 200:
			ids := regionIDsFromRegistry(res.Body)
			ev["registry"] = ids
			for _, k := range keys {
				if !contains(ids, k) {
					return fmt.Errorf("region %s is not in the Sovereign's region registry %v", k, ids)
				}
			}
			if r.workload != nil {
				id := r.workload.Region.ID
				if contains(keys, id) {
					return fmt.Errorf("--workload-region %s is a region of the control plane of this Sovereign", id)
				}
				if !contains(ids, id) {
					return fmt.Errorf("workload region %s is not in the Sovereign's region registry %v", id, ids)
				}
			}
		default:
			return fmt.Errorf("GET regions registry: HTTP %d", res.Status)
		}
		// The console's own topology source must list both regions, or the one
		// region of a one-region run and no other.
		var topo struct {
			Topology struct {
				Regions []struct {
					Name string `json:"name"`
				} `json:"regions"`
			} `json:"topology"`
		}
		if _, err := r.api.Get(ctx, "/api/v1/deployments/"+url.PathEscape(r.dep)+"/infrastructure/topology", &topo); err != nil {
			return err
		}
		all, names := []string{}, []string{}
		for _, x := range topo.Topology.Regions {
			all = append(all, x.Name)
			if r.workload == nil || x.Name != r.workload.Region.ID {
				names = append(names, x.Name)
			}
		}
		ev["console_topology_regions"] = all
		if r.single && len(names) != 1 {
			return fmt.Errorf("console topology lists %d region(s) %v — the capability single-region needs exactly 1", len(names), names)
		}
		if !r.single && len(names) < 2 {
			return fmt.Errorf("console topology lists %d region(s) — an active-hot-standby journey needs 2", len(names))
		}

		m, err := ParseRegionIPs(r.cfg.RegionIPs)
		if err != nil {
			return err
		}
		if len(m) == 0 {
			m, ev["region_ips_source"] = chooseRegionIPs(published, known)
			if len(unpublished) > 0 {
				ev["region_ips_not_published"] = unpublished
			}
		} else {
			ev["region_ips_source"] = "ACCEPT_REGION_IPS"
		}
		if r.single {
			for id := range m {
				if id != r.A.ID && (r.workload == nil || id != r.workload.Region.ID) {
					return fmt.Errorf("--region-ips names region %s, but the one region of this run is %s", id, r.A.ID)
				}
			}
		}
		r.regionIPs = m
		ev["region_ips"] = m
		// The Sovereign's SHARED ingress (the console/gateway load
		// balancers that front every region and forward over the mesh to
		// wherever the app's primary runs). A DNS answer that is one of these
		// serves whichever region holds the primary; J3.6 then proves the
		// routing by reading the content back (Refs #7067).
		if out, err := r.A.Run(ctx, nil, "get", "configmap", "sovereign-fqdn", "-n", "catalyst-system",
			"-o", "jsonpath={.data.lbIP} {.data.consoleLBIP}"); err == nil {
			for _, ip := range strings.Fields(string(out)) {
				r.sharedIngressIPs = append(r.sharedIngressIPs, ip)
			}
		}
		ev["shared_ingress_ips"] = r.sharedIngressIPs
		r.run.Subject["regions"] = subject
		return nil
	})
	if !ok {
		return false
	}

	ok = r.journeyStep("D0.3", "Organization = the Sovereign's own (GET /api/v1/organizations)", func(ev Evidence) error {
		var orgs struct {
			Items []OrgItem `json:"items"`
		}
		if _, err := r.api.Get(ctx, "/api/v1/organizations", &orgs); err != nil {
			return err
		}
		o, err := PickOwnOrg(orgs.Items, r.cfg.Org, strings.ReplaceAll(r.fqdn, ".", "-"))
		if err != nil {
			return err
		}
		r.org = o
		ev["org"], ev["kind"], ev["namespace"], ev["state"] = o.Subdomain, o.Kind, o.TenantNamespace, o.State
		r.run.Subject["org"] = o.Subdomain
		return nil
	})
	if !ok {
		return false
	}

	ok = r.journeyStep("D0.4", r.title("Environment of that Org spanning both regions", "Environment of that Org on the one region"), func(ev Evidence) error {
		envs, src, err := r.listEnvironments(ctx)
		if err != nil {
			return err
		}
		ev["source"] = src
		pick := PickEnvironment
		if r.oneRegionApp() {
			pick = pickOneRegionEnvironment
		}
		e, err := pick(envs, r.org.Subdomain, r.cfg.Environment)
		if err != nil {
			return err
		}
		r.env = e
		ev["environment"], ev["placement"], ev["regions"] = e.Name, e.Placement, e.Regions
		r.run.Subject["environment"] = e.Name
		return nil
	})
	if !ok {
		return false
	}

	okBP := r.journeyStep("D0.5", "Blueprint exists and declares "+r.topology(), func(ev Evidence) error {
		bp := strings.TrimPrefix(r.cfg.Blueprint, "bp-")
		var item struct {
			Name    string `json:"name"`
			Version string `json:"version"`
		}
		if _, err := r.api.Get(ctx, "/api/v1/catalog/"+url.PathEscape(bp), &item); err != nil {
			return err
		}
		var full struct {
			Raw struct {
				Spec struct {
					Topology struct {
						Supported []string `json:"supported"`
					} `json:"topology"`
				} `json:"spec"`
			} `json:"raw"`
		}
		if _, err := r.api.Get(ctx, "/api/v1/catalog/"+url.PathEscape(bp)+"/versions/"+url.PathEscape(item.Version), &full); err != nil {
			return err
		}
		sup := full.Raw.Spec.Topology.Supported
		ev["blueprint"], ev["version"], ev["supported"] = item.Name, item.Version, sup
		r.run.Subject["blueprint"] = item.Name + "@" + item.Version
		if len(sup) > 0 && !contains(sup, r.topology()) {
			return fmt.Errorf("%s@%s supports %v — not %s (the console disables that option)", item.Name, item.Version, sup, r.topology())
		}
		return nil
	})

	// D0.6 runs even when the Blueprint check failed: the record must always
	// say WHICH delivery was measured, pass or fail.
	okImgs := r.step("D0", "D0.6", "delivered control-plane images (what this run certifies)", func(ev Evidence) error {
		imgs := map[string]map[string]string{}
		for _, reg := range r.regions() {
			deps, err := reg.GetList(ctx, "deployments", "catalyst-system")
			if err != nil {
				return err
			}
			m := map[string]string{}
			for _, d := range deps {
				cs, _ := d.Get("spec", "template", "spec", "containers").([]any)
				if len(cs) > 0 {
					c, _ := cs[0].(map[string]any)
					img, _ := c["image"].(string)
					m[d.Name()] = img
				}
			}
			imgs[reg.ID] = m
		}
		ev["images"] = imgs
		r.run.Subject["delivered_images"] = imgs
		return nil
	})
	// One region has no peer: the mesh step is left out of the record.
	if r.single {
		return okBP && okImgs
	}
	// D0.10 — a two-region app is served through the shared ingress in one
	// region and, after a move, by pods in the other. Every Cilium agent must
	// therefore know each peer-region node's gateway source IP as
	// reserved:ingress, or that node's gateway traffic is policy-dropped and
	// ~1 request in N times out (hw307 run 13 J3.7: B's agents had lost A's
	// control-plane node ingress IP after it rebooted). Checked before any
	// journey so a run fails on the cause, not on a flaky 503.
	okMesh := r.step("D0", "D0.10", "mesh: every Cilium agent holds the peer region's gateway (ingress) IPs as reserved:ingress", func(ev Evidence) error {
		missing := map[string][]string{}
		checked := 0
		for _, pair := range [][2]kube.Region{{r.A, r.B}, {r.B, r.A}} {
			src, dst := pair[0], pair[1]
			nodes, err := src.GetList(ctx, "ciliumnodes", "")
			if err != nil {
				return err
			}
			var want []string
			for _, n := range nodes {
				if ip := n.Str("spec", "ingress", "ipv4"); ip != "" {
					want = append(want, ip)
				}
			}
			pods, err := dst.GetList(ctx, "pods", "kube-system", "-l", "k8s-app=cilium")
			if err != nil {
				return err
			}
			for _, p := range pods {
				out, err := dst.Exec(ctx, "kube-system", p.Name(), "cilium-agent", nil, "cilium-dbg", "bpf", "ipcache", "list")
				if err != nil {
					return fmt.Errorf("[%s] %s: ipcache: %w", dst.ID, p.Name(), err)
				}
				have := map[string]bool{}
				for _, line := range strings.Split(string(out), "\n") {
					f := strings.Fields(line)
					if len(f) >= 2 && f[1] == "identity=8" {
						have[strings.TrimSuffix(f[0], "/32")] = true
					}
				}
				for _, ip := range want {
					checked++
					if !have[ip] {
						k := dst.ID + "/" + p.Name()
						missing[k] = append(missing[k], src.ID+" ingress "+ip)
					}
				}
			}
		}
		ev["checked"] = checked
		if len(missing) > 0 {
			ev["missing"] = missing
			return fmt.Errorf("%d agent(s) lack peer gateway identities — that gateway's requests are dropped (restart the stale agents: kubectl -n kube-system rollout restart ds/cilium)", len(missing))
		}
		return nil
	})
	return okBP && okImgs && okMesh
}

// regionIdentity reads the region key + gateway VIPs a cluster was
// bootstrapped with (its bootstrap variables, see sovereignVariables).
func regionIdentity(ctx context.Context, reg kube.Region) (string, []string, error) {
	sub, source, err := sovereignVariables(ctx, reg)
	if err != nil {
		return "", nil, err
	}
	key := sub["SOVEREIGN_REGION_KEY"]
	if key == "" {
		return "", nil, fmt.Errorf("kubeconfig %s: the bootstrap variables (%s) have no SOVEREIGN_REGION_KEY", reg.Kubeconfig, source)
	}
	var ips []string
	cidrs := sub["CILIUM_LB_IPAM_CIDRS"]
	for _, c := range strings.Split(cidrs, ",") {
		if c = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(c), "/32")); c != "" && !strings.Contains(c, "/") {
			ips = append(ips, c)
		}
	}
	return key, ips, nil
}

func regionIDsFromRegistry(b []byte) []string {
	var asList []string
	if json.Unmarshal(b, &asList) == nil && len(asList) > 0 {
		return asList
	}
	var env struct {
		Items []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"items"`
		Regions []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"regions"`
	}
	_ = json.Unmarshal(b, &env)
	var ids []string
	for _, x := range append(env.Items, env.Regions...) {
		ids = append(ids, nonEmpty(x.ID, x.Name))
	}
	sort.Strings(ids)
	return ids
}

// listEnvironments reads the Environments from the console API (ADR-0015 D4).
// Any answer other than 200 is an error: the suite never reads them elsewhere.
func (r *runner) listEnvironments(ctx context.Context) ([]EnvInfo, string, error) {
	res, err := r.api.Do(ctx, "GET", "/api/v1/sovereigns/"+url.PathEscape(r.dep)+"/environments", nil)
	if err != nil {
		return nil, "", err
	}
	if res.Status == 200 {
		var body struct {
			Items []struct {
				Name         string   `json:"name"`
				Organization string   `json:"organization"`
				OrgRef       string   `json:"organizationRef"`
				Placement    string   `json:"placement"`
				Regions      []any    `json:"regions"`
				RegionIDs    []string `json:"regionIds"`
			} `json:"items"`
		}
		if err := res.JSON(&body); err != nil {
			return nil, "", err
		}
		var out []EnvInfo
		for _, e := range body.Items {
			n := len(e.Regions)
			if len(e.RegionIDs) > n {
				n = len(e.RegionIDs)
			}
			out = append(out, EnvInfo{Name: e.Name, Org: nonEmpty(e.Organization, e.OrgRef), Placement: e.Placement, Regions: n})
		}
		return out, "GET /api/v1/sovereigns/{id}/environments", nil
	}
	return nil, "", fmt.Errorf("GET environments: HTTP %d", res.Status)
}

// probeReadOnly checks, without writing anything, that every endpoint the
// journeys call answers in the shape the suite parses. The create/PUT/DELETE
// calls themselves are NOT made; their read-side twins are. Its reads are
// retried as reach.go says.
func (r *runner) probeReadOnly(ctx context.Context) {
	r.reaching(func() { r.probeSteps(ctx) })
}

func (r *runner) probeSteps(ctx context.Context) {
	r.step("D0", "D0.7", "Jobs API answers in the Job shape (GET /deployments/{id}/jobs)", func(ev Evidence) error {
		var jobs struct {
			Jobs []Job `json:"jobs"`
		}
		if _, err := r.api.Get(ctx, "/api/v1/deployments/"+url.PathEscape(r.dep)+"/jobs", &jobs); err != nil {
			return err
		}
		kinds := map[string]int{}
		for _, j := range jobs.Jobs {
			kinds[j.Kind]++
		}
		ev["jobs"], ev["kinds"] = len(jobs.Jobs), kinds
		ev[TransitionKind+"_jobs"] = kinds[TransitionKind]
		return nil
	})
	r.step("D0", "D0.8", r.title("Application list/get/placement answer for an existing multi-region app",
		"Application list/get/placement answer for an existing one-region app"), func(ev Evidence) error {
		var list struct {
			Items []struct {
				Name      string `json:"name"`
				Namespace string `json:"namespace"`
				Placement string `json:"placement"`
			} `json:"items"`
		}
		if _, err := r.api.Get(ctx, "/api/v1/sovereigns/"+url.PathEscape(r.dep)+"/applications", &list); err != nil {
			return err
		}
		ev["applications"] = len(list.Items)
		for _, a := range list.Items {
			if a.Placement != r.topology() {
				continue
			}
			q := "?namespace=" + url.QueryEscape(a.Namespace)
			var got appView
			if _, err := r.api.Get(ctx, r.appPath(a.Name)+q, &got); err != nil {
				return err
			}
			var pl struct {
				Targets []Target `json:"targets"`
			}
			if _, err := r.api.Get(ctx, r.appPath(a.Name)+"/placement"+q, &pl); err != nil {
				return err
			}
			ev["sample"] = a.Namespace + "/" + a.Name
			ev["sample_primary"] = got.primary()
			ev["sample_targets"] = pl.Targets
			return nil
		}
		return fmt.Errorf("no %s Application to sample the get/placement shape from", r.topology())
	})
	r.step("D0", "D0.9", "create rejects an unknown Organization — NOT probed in discover (it is a POST)", func(ev Evidence) error {
		ev["note"] = "J1.0 asserts 422 + no namespace; discover mode never POSTs"
		return nil
	})
}
