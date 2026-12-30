package suite

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check SOV-G11, Kubernetes upgrade: every region runs k3s at the version the
// Sovereign chose, moved there by the system-upgrade-controller of kit slot 04a
// (platform/system-upgrade-controller). The version is the key K3S_VERSION of
// the region's variables document (ConfigMap flux-system/sovereign-variables),
// which the provisioning writes and PUT /api/v1/sovereign/kubernetes/version
// changes. A region fails when:
//
//   - the document is absent or K3S_VERSION is no k3s release;
//   - the Deployment kube-system/system-upgrade-controller is absent or has
//     fewer ready replicas than it asks for;
//   - the cluster does not serve upgrade Plans, or a Plan k3s-server or
//     k3s-agent of kube-system is absent, upgrades to another version, opens
//     its window in another time zone than SOVEREIGN_TIME_ZONE (UTC when the
//     document has none), names no day or no clock times, upgrades more than
//     one control-plane node at once, upgrades another number of agent nodes at
//     once than K3S_UPGRADE_CONCURRENCY (1 when the document has none), selects
//     other nodes than the control plane (k3s-server) or the rest (k3s-agent),
//     does not cordon (k3s-server), does not wait for k3s-server or does not
//     drain (k3s-agent), is not Validated, has not resolved the version, or has
//     not finished. A Plan has finished when it applies to no node
//     (status.applying is empty) and every node it selects runs the version it
//     resolved (status.latestVersion); a node still applying or behind is named.
//     The condition Complete is only evidence: once the window closes the
//     controller writes Complete=False, reason Waiting, all day long, also on a
//     finished Plan (spike INF-030, F2). Both Plans may be absent while every
//     node runs K3S_VERSION: the chart renders none then, because a Plan's
//     first apply drains every node once, even at its own version;
//   - the cluster lists no node, a node is not Ready, or a node runs another
//     kubelet version than K3S_VERSION.
//
// That a window ends before kured's reboot span opens is the rule of INF-G01,
// which reads every Plan. A last step fails when the regions hold different
// versions or one could not be read (never taken as equal). The check only
// runs `kubectl get`.
const kubernetesUpgradeID = "SOV-G11"

const (
	kubernetesUpgradeDocument    = "sovereign-variables"
	kubernetesUpgradeVersion     = "K3S_VERSION"
	kubernetesUpgradeZone        = "SOVEREIGN_TIME_ZONE"
	kubernetesUpgradeConcurrency = "K3S_UPGRADE_CONCURRENCY"
	kubernetesUpgradeNamespace   = "kube-system"
	kubernetesUpgradeController  = "system-upgrade-controller"
	kubernetesUpgradePlanKind    = "plans.upgrade.cattle.io"
	kubernetesUpgradeServerPlan  = "k3s-server"
	kubernetesUpgradeAgentPlan   = "k3s-agent"
)

// kubernetesUpgradeRelease is the form of a k3s release, as the route that
// writes K3S_VERSION accepts it.
var kubernetesUpgradeRelease = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+\+k3s[0-9]+$`)

type kubernetesUpgradeCheck struct{}

func init() { RegisterCheck(kubernetesUpgradeCheck{}) }

func (kubernetesUpgradeCheck) ID() string { return kubernetesUpgradeID }

func (kubernetesUpgradeCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	versions := map[string]string{}
	for i, region := range cc.Regions {
		rec.Step(kubernetesUpgradeID+"."+strconv.Itoa(i+1), "region "+region.ID+" runs k3s at the Sovereign's version, upgraded by its Plans inside the window", func(ev Evidence) error {
			v, err := kubernetesUpgradeRegion(ctx, region, ev)
			if err == nil {
				versions[region.ID] = v
			}
			return err
		})
	}
	rec.Step(kubernetesUpgradeID+"."+strconv.Itoa(len(cc.Regions)+1), "every region runs the same Kubernetes version", func(ev Evidence) error {
		ev["running"] = versions
		var unread []string
		seen := map[string]bool{}
		for _, region := range cc.Regions {
			v, ok := versions[region.ID]
			if !ok {
				unread = append(unread, region.ID)
				continue
			}
			seen[v] = true
		}
		switch {
		case len(cc.Regions) == 0:
			return fmt.Errorf("the run names no region")
		case len(unread) > 0:
			return fmt.Errorf("the Kubernetes version of the regions [%s] was not read, so it is not compared", strings.Join(unread, " "))
		case len(seen) > 1:
			list := make([]string, 0, len(seen))
			for v := range seen {
				list = append(list, v)
			}
			sort.Strings(list)
			return fmt.Errorf("the regions run different Kubernetes versions [%s]", strings.Join(list, " "))
		}
		return nil
	})
	return nil
}

// kubernetesUpgradeRegion checks one region and returns the k3s version all
// its nodes run.
func kubernetesUpgradeRegion(ctx context.Context, region kube.Region, ev Evidence) (string, error) {
	maps, err := region.GetList(ctx, "configmaps", "flux-system")
	if err != nil {
		return "", err
	}
	var data map[string]string
	for _, m := range maps {
		if m.Name() == kubernetesUpgradeDocument {
			data = sovereignObjectStrings(m.Get("data"))
		}
	}
	if data == nil {
		return "", fmt.Errorf("region %s has no ConfigMap flux-system/%s", region.ID, kubernetesUpgradeDocument)
	}
	version := strings.TrimSpace(data[kubernetesUpgradeVersion])
	zone := strings.TrimSpace(data[kubernetesUpgradeZone])
	if zone == "" {
		zone = "UTC"
	}
	agents := 1
	if s := strings.TrimSpace(data[kubernetesUpgradeConcurrency]); s != "" {
		if agents, err = strconv.Atoi(s); err != nil || agents < 1 {
			return "", fmt.Errorf("region %s: %s %q is no number of nodes", region.ID, kubernetesUpgradeConcurrency, s)
		}
	}
	ev["version"], ev["time_zone"], ev["agent_concurrency"] = version, zone, agents
	if !kubernetesUpgradeRelease.MatchString(version) {
		return "", fmt.Errorf("region %s: %s %q is no k3s release (vMAJOR.MINOR.PATCH+k3sN)", region.ID, kubernetesUpgradeVersion, version)
	}

	failures := []string{}
	deployments, err := region.GetList(ctx, "deployments", kubernetesUpgradeNamespace)
	if err != nil {
		return "", err
	}
	found := false
	for _, d := range deployments {
		if d.Name() != kubernetesUpgradeController {
			continue
		}
		found = true
		want := d.Int("spec", "replicas")
		if want < 1 {
			want = 1
		}
		ready := d.Int("status", "readyReplicas")
		ev["controller_ready"] = fmt.Sprintf("%d/%d", ready, want)
		if ready < want {
			failures = append(failures, fmt.Sprintf("%d of %d replicas of the controller are ready", ready, want))
		}
	}
	if !found {
		failures = append(failures, "no Deployment "+kubernetesUpgradeNamespace+"/"+kubernetesUpgradeController)
	}

	plans, planErr := region.GetList(ctx, kubernetesUpgradePlanKind, kubernetesUpgradeNamespace)
	if planErr != nil && !strings.Contains(planErr.Error(), notServed) {
		return "", planErr
	}
	nodes, err := region.GetList(ctx, "nodes", "")
	if err != nil {
		return "", err
	}
	running := map[string]string{}
	var notReady, other []string
	for _, n := range nodes {
		v := n.Str("status", "nodeInfo", "kubeletVersion")
		running[n.Name()] = v
		if status, _, _, _ := n.Condition("Ready"); status != "True" {
			notReady = append(notReady, n.Name())
		}
		if v != version {
			other = append(other, n.Name()+" ("+v+")")
		}
	}
	ev["nodes"] = running

	seen := map[string]any{}
	ev["plans"] = seen
	switch {
	case planErr != nil:
		failures = append(failures, "the cluster does not serve upgrade Plans ("+kubernetesUpgradePlanKind+"): the controller's CRD is not installed")
	case len(nodes) > 0 && len(other) == 0 && !kubernetesUpgradeHasPlan(plans):
		// Every node runs the version and no Plan exists: the chart renders none
		// then, because a Plan's first apply drains every node once, even at its
		// own version.
	default:
		// One control-plane node at a time keeps etcd's quorum; the agents move
		// as many at once as the sovereign-admin chose.
		failures = append(failures, kubernetesUpgradePlan(plans, nodes, kubernetesUpgradeServerPlan, version, zone, 1, seen)...)
		failures = append(failures, kubernetesUpgradePlan(plans, nodes, kubernetesUpgradeAgentPlan, version, zone, agents, seen)...)
	}

	switch {
	case len(nodes) == 0:
		failures = append(failures, "the cluster lists no node, so no version that runs is known")
	case len(notReady) > 0:
		failures = append(failures, fmt.Sprintf("the nodes [%s] are not Ready", strings.Join(notReady, " ")))
	}
	if len(other) > 0 {
		failures = append(failures, fmt.Sprintf("the nodes [%s] run another version than %s %s", strings.Join(other, " "), kubernetesUpgradeVersion, version))
	}
	if len(failures) > 0 {
		return "", fmt.Errorf("region %s: %s", region.ID, strings.Join(failures, "; "))
	}
	return version, nil
}

// kubernetesUpgradeHasPlan reports whether plans holds k3s-server or k3s-agent.
func kubernetesUpgradeHasPlan(plans []kube.Object) bool {
	for _, p := range plans {
		if p.Name() == kubernetesUpgradeServerPlan || p.Name() == kubernetesUpgradeAgentPlan {
			return true
		}
	}
	return false
}

// kubernetesUpgradeShape is how each Plan takes its nodes (model rule 2): the
// nodes it selects, written "key operator [values]", the arguments of its
// prepare step, and whether it cordons or drains a node first.
var kubernetesUpgradeShape = map[string]struct {
	selector, prepare string
	cordon, drain     bool
}{
	kubernetesUpgradeServerPlan: {selector: "node-role.kubernetes.io/control-plane In [true]", prepare: "[]", cordon: true},
	kubernetesUpgradeAgentPlan:  {selector: "node-role.kubernetes.io/control-plane DoesNotExist []", prepare: "[prepare k3s-server]", drain: true},
}

// kubernetesUpgradeSelects reports whether the Plan's spec.nodeSelector
// selects node: every matchLabels pair and every matchExpressions entry holds
// on the node's labels. An expression of a kind other than In, NotIn, Exists
// and DoesNotExist selects no node.
func kubernetesUpgradeSelects(plan, node kube.Object) bool {
	labels, _ := node.Get("metadata", "labels").(map[string]any)
	matchLabels, _ := plan.Get("spec", "nodeSelector", "matchLabels").(map[string]any)
	for key, want := range matchLabels {
		if labels[key] != want {
			return false
		}
	}
	for _, e := range plan.Objects("spec", "nodeSelector", "matchExpressions") {
		// An absent label is nil, which no value of the list equals.
		have, ok := labels[e.Str("key")]
		values, _ := e.Get("values").([]any)
		in := false
		for _, v := range values {
			in = in || v == have
		}
		switch e.Str("operator") {
		case "In":
			if !in {
				return false
			}
		case "NotIn":
			if in {
				return false
			}
		case "Exists":
			if !ok {
				return false
			}
		case "DoesNotExist":
			if ok {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// kubernetesUpgradePlan returns why the Plan name of plans does not upgrade
// the nodes to version, inside a window of the time zone zone, concurrency
// nodes at once, or has not finished on the nodes it selects, and puts what it
// read into seen.
func kubernetesUpgradePlan(plans, nodes []kube.Object, name, version, zone string, concurrency int, seen map[string]any) []string {
	var plan kube.Object
	for _, p := range plans {
		if p.Name() == name {
			plan = p
		}
	}
	if plan == nil {
		return []string{"no Plan " + kubernetesUpgradeNamespace + "/" + name}
	}
	start, end := plan.Str("spec", "window", "startTime"), plan.Str("spec", "window", "endTime")
	dayNames, _ := plan.Get("spec", "window", "days").([]any)
	applying, _ := plan.Get("status", "applying").([]any)
	var selector []string
	for _, e := range plan.Objects("spec", "nodeSelector", "matchExpressions") {
		values, _ := e.Get("values").([]any)
		selector = append(selector, fmt.Sprintf("%s %s %v", e.Str("key"), e.Str("operator"), values))
	}
	prepare, _ := plan.Get("spec", "prepare", "args").([]any)
	latest := plan.Str("status", "latestVersion")
	selected := []string{}
	var behind []string
	for _, n := range nodes {
		if !kubernetesUpgradeSelects(plan, n) {
			continue
		}
		selected = append(selected, n.Name())
		// The controller labels its Jobs with the resolved version, so it writes
		// the + of a k3s release as -.
		if v := n.Str("status", "nodeInfo", "kubeletVersion"); strings.ReplaceAll(v, "+", "-") != strings.ReplaceAll(latest, "+", "-") {
			behind = append(behind, n.Name()+" ("+v+")")
		}
	}
	complete, reason, message, _ := plan.Condition("Complete")
	seen[name] = map[string]any{"version": plan.Str("spec", "version"), "latestVersion": latest,
		"concurrency": plan.Int("spec", "concurrency"), "window": plan.Get("spec", "window"), "applying": applying, "selects": selector,
		"selected": selected, "complete": map[string]string{"status": complete, "reason": reason, "message": message}}
	var out []string
	shape := kubernetesUpgradeShape[name]
	if s := strings.Join(selector, ", "); s != shape.selector {
		out = append(out, fmt.Sprintf("Plan %s selects the nodes [%s], not [%s]", name, s, shape.selector))
	}
	if shape.cordon && plan.Get("spec", "cordon") != true {
		out = append(out, "Plan "+name+" does not cordon a node before it upgrades it")
	}
	if p := fmt.Sprint(prepare); p != shape.prepare {
		out = append(out, fmt.Sprintf("Plan %s prepares with the arguments %s, not %s", name, p, shape.prepare))
	}
	if _, drains := plan.Get("spec", "drain").(map[string]any); shape.drain && !drains {
		out = append(out, "Plan "+name+" does not drain a node before it upgrades it")
	}
	if v := plan.Str("spec", "version"); v != version {
		out = append(out, fmt.Sprintf("Plan %s upgrades to %q, not to %s %q", name, v, kubernetesUpgradeVersion, version))
	}
	if z := plan.Str("spec", "window", "timeZone"); z != zone {
		out = append(out, fmt.Sprintf("Plan %s opens its window in the time zone %q, not in %q (%s)", name, z, zone, kubernetesUpgradeZone))
	}
	if len(dayNames) == 0 {
		out = append(out, "Plan "+name+"'s window names no day, so it never opens")
	}
	_, errStart := time.Parse("15:04", start)
	_, errEnd := time.Parse("15:04", end)
	if errStart != nil || errEnd != nil {
		out = append(out, fmt.Sprintf("Plan %s's window %q to %q is no span of clock times", name, start, end))
	}
	if c := plan.Int("spec", "concurrency"); c != concurrency {
		out = append(out, fmt.Sprintf("Plan %s upgrades %d nodes at once, want %d", name, c, concurrency))
	}
	// Complete is not read here: it says whether the window is open, not
	// whether the nodes were upgraded.
	for _, condition := range []string{"Validated", "LatestResolved"} {
		if status, reason, message, _ := plan.Condition(condition); status != "True" {
			out = append(out, fmt.Sprintf("Plan %s is not %s (status %q, %s: %s)", name, condition, status, reason, message))
		}
	}
	if strings.ReplaceAll(latest, "+", "-") != strings.ReplaceAll(version, "+", "-") {
		out = append(out, fmt.Sprintf("Plan %s resolved the version %q, not %q", name, latest, version))
	}
	if len(behind) > 0 {
		out = append(out, fmt.Sprintf("Plan %s has not finished: the nodes [%s] it selects do not run its version %q", name, strings.Join(behind, " "), latest))
	}
	if len(applying) > 0 {
		out = append(out, fmt.Sprintf("Plan %s still upgrades the nodes %v", name, applying))
	}
	return out
}
