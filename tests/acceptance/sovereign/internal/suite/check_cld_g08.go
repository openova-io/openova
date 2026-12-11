package suite

// Check CLD-G08: a new node is in both load-balancer pools within 2 minutes,
// with no call from the mothership (CLD-152).
//
// The cloud controller (Deployment kube-system/cloud-controller) converges, on
// every add, delete or address change of a member node, the gateway door (host
// ports 443 and 80) and the console door (8443 and 8080) to the internal
// addresses of the member nodes, and records per door in the ConfigMap
// kube-system/cloud-controller-status the members, when each was first held
// (memberSince), reconciledAt and the door error. The mothership calls no
// door. The check reads, and changes nothing. In the primary region:
//
//  1. the Deployment kube-system/cloud-controller has applied its current
//     generation (status.observedGeneration equals metadata.generation), is
//     Available=True with at least one available replica, and its container
//     cloud-controller passes exactly one --member-selector argument;
//  2. the ConfigMap kube-system/cloud-controller-status exists and every
//     field manager of it is cloud-controller; for each door its members are
//     exactly the sorted internal addresses of the nodes that selector picks
//     (every picked node has one), its error is empty, its reconciledAt is an
//     RFC 3339 time and its memberSince dates every member with one;
//  3. at least one member node was created at or after the ConfigMap, that is
//     joined while the controller ran, and every address of every such node
//     was held by both doors no later than 2 minutes after the node was
//     created. A door that held the address earlier passes: an address that
//     a removed node had can come back with a new one.
//
// A step that cannot read its objects fails, and so do a ConfigMap without
// field managers, a door without an error field or without a time for a
// member, and a Sovereign where no member node joined while the controller
// ran: an absent value is never read as a pass. Step 2 runs only after step 1
// passed, step 3 only after step 2.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

const cldG08ID = "CLD-G08"

const (
	cldG08Namespace  = "kube-system"
	cldG08Deploy     = "cloud-controller"
	cldG08Container  = "cloud-controller"
	cldG08Status     = "cloud-controller-status"
	cldG08Manager    = "cloud-controller"
	cldG08SelectorAt = "--member-selector="
	cldG08Limit      = 2 * time.Minute
)

// cldG08Doors are the keys of the status ConfigMap, one per load balancer.
var cldG08Doors = []string{"gateway", "console"}

var cldG08Steps = [...]string{
	1: "The Deployment kube-system/cloud-controller is Available at its current generation and names its member nodes",
	2: "Both doors hold exactly the internal addresses of the member nodes, without error, as written by the controller alone",
	3: "Every member node that joined while the controller ran was held by both doors within 2 minutes",
}

type cldG08Check struct {
	get func(kube.Region, context.Context, string, string, ...string) ([]kube.Object, error)
}

func init() { RegisterCheck(cldG08Check{get: kube.Region.GetList}) }

func (cldG08Check) ID() string { return cldG08ID }

// cldG08DoorStatus is the JSON value of one key of the status ConfigMap. Error
// is a pointer so that a value without the field is told from an empty one.
type cldG08DoorStatus struct {
	Members      []string          `json:"members"`
	MemberSince  map[string]string `json:"memberSince"`
	ReconciledAt string            `json:"reconciledAt"`
	Error        *string           `json:"error"`
}

// cldG08Node is one member node: its name, when it was created and its
// internal addresses.
type cldG08Node struct {
	name    string
	created time.Time
	ips     []string
}

// cldG08Held is what step 2 read and step 3 judges.
type cldG08Held struct {
	nodes []cldG08Node
	// statusCreated is when the controller first wrote its status.
	statusCreated time.Time
	// since is, by door and address, when the door first held the address.
	since map[string]map[string]time.Time
}

func (c cldG08Check) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	if len(cc.Regions) == 0 {
		return errors.New("the run has no region")
	}
	region := cc.Regions[0]
	skip := func(from int, reason string) {
		for n := from; n < len(cldG08Steps); n++ {
			rec.Skip(fmt.Sprintf("%s.%d", cldG08ID, n), cldG08Steps[n], reason)
		}
	}
	selector := ""
	if !checkStep(rec, cldG08ID, 1, cldG08Steps[1], func(ev Evidence) error {
		deployments, err := c.get(region, ctx, "deployments", cldG08Namespace)
		if err != nil {
			return err
		}
		selector, err = cldG08Deployment(deployments, ev)
		return err
	}) {
		skip(2, "step 1 must pass first")
		return nil
	}
	var held cldG08Held
	if !checkStep(rec, cldG08ID, 2, cldG08Steps[2], func(ev Evidence) error {
		var extra []string
		if selector != "" {
			extra = []string{"-l", selector}
		}
		nodes, err := c.get(region, ctx, "nodes", "", extra...)
		if err != nil {
			return err
		}
		cms, err := c.get(region, ctx, "configmaps", cldG08Namespace,
			"--field-selector", "metadata.name="+cldG08Status, "--show-managed-fields")
		if err != nil {
			return err
		}
		held, err = cldG08Members(nodes, cms, ev)
		return err
	}) {
		skip(3, "step 2 must pass first")
		return nil
	}
	checkStep(rec, cldG08ID, 3, cldG08Steps[3], func(ev Evidence) error { return cldG08Joined(held, ev) })
	return nil
}

// cldG08Deployment judges step 1 on the Deployments of kube-system and
// returns the value of the controller's --member-selector argument; an empty
// value picks every node.
func cldG08Deployment(deployments []kube.Object, ev Evidence) (string, error) {
	var d kube.Object
	for _, o := range deployments {
		if o.Name() == cldG08Deploy {
			d = o
		}
	}
	if d == nil {
		return "", fmt.Errorf("the Deployment %s/%s does not exist", cldG08Namespace, cldG08Deploy)
	}
	var faults []string
	gen, observed := d.Int("metadata", "generation"), d.Int("status", "observedGeneration")
	ev["generation"], ev["observed_generation"] = gen, observed
	if gen == 0 || observed != gen {
		faults = append(faults, fmt.Sprintf("it has applied generation %d of %d", observed, gen))
	}
	status, reason, message, _ := d.Condition("Available")
	available := d.Int("status", "availableReplicas")
	ev["available"], ev["available_replicas"] = status, available
	if status != "True" {
		faults = append(faults, fmt.Sprintf("it is not Available (%q, %s: %s)", status, reason, message))
	}
	if available < 1 {
		faults = append(faults, fmt.Sprintf("it has %d available replicas", available))
	}
	var container kube.Object
	for _, o := range d.Objects("spec", "template", "spec", "containers") {
		if o.Str("name") == cldG08Container {
			container = o
		}
	}
	var selectors []string
	if container == nil {
		faults = append(faults, "it has no container "+cldG08Container)
	} else {
		args, _ := container.Get("args").([]any)
		for _, a := range args {
			if s, _ := a.(string); strings.HasPrefix(s, cldG08SelectorAt) {
				selectors = append(selectors, strings.TrimPrefix(s, cldG08SelectorAt))
			}
		}
		if len(selectors) != 1 {
			faults = append(faults, fmt.Sprintf("its container %s passes %d %s arguments %q; want exactly one", cldG08Container, len(selectors), cldG08SelectorAt, selectors))
		}
	}
	if len(faults) > 0 {
		return "", fmt.Errorf("the Deployment %s/%s: %s", cldG08Namespace, cldG08Deploy, strings.Join(faults, "; "))
	}
	ev["member_selector"] = selectors[0]
	return selectors[0], nil
}

// cldG08Members judges step 2 on the member nodes and the status ConfigMap.
func cldG08Members(nodeObjects, cms []kube.Object, ev Evidence) (cldG08Held, error) {
	held := cldG08Held{since: map[string]map[string]time.Time{}}
	var faults, want []string
	for _, o := range nodeObjects {
		n := cldG08Node{name: o.Name(), ips: cldG08InternalIPs(o)}
		created, err := time.Parse(time.RFC3339, o.Str("metadata", "creationTimestamp"))
		if err != nil {
			faults = append(faults, fmt.Sprintf("the node %s has no creation time: %v", n.name, err))
		}
		n.created = created
		if len(n.ips) == 0 {
			faults = append(faults, fmt.Sprintf("the node %s has no internal address, so no door can hold it", n.name))
		}
		held.nodes = append(held.nodes, n)
		want = append(want, n.ips...)
	}
	slices.Sort(want)
	want = slices.Compact(want)
	ev["member_nodes"], ev["member_addresses"] = len(held.nodes), want
	if len(held.nodes) == 0 {
		return held, errors.New("the selector picks no node: no door has a member to hold")
	}

	// The read selects the ConfigMap by namespace and name: one object or none.
	var cm kube.Object
	if len(cms) > 0 {
		cm = cms[0]
	}
	if cm == nil {
		return held, fmt.Errorf("the ConfigMap %s/%s does not exist: the controller has written no status", cldG08Namespace, cldG08Status)
	}
	created, err := time.Parse(time.RFC3339, cm.Str("metadata", "creationTimestamp"))
	if err != nil {
		faults = append(faults, fmt.Sprintf("the ConfigMap has no creation time: %v", err))
	}
	held.statusCreated = created
	ev["status_created"] = cm.Str("metadata", "creationTimestamp")

	var managers, others []string
	for _, f := range cm.Objects("metadata", "managedFields") {
		m := f.Str("manager")
		managers = append(managers, m)
		if m != cldG08Manager {
			others = append(others, m)
		}
	}
	ev["field_managers"] = managers
	switch {
	case len(managers) == 0:
		faults = append(faults, "the ConfigMap has no field managers: who writes it was not measured")
	case len(others) > 0:
		faults = append(faults, fmt.Sprintf("the ConfigMap is written by %q besides %s", others, cldG08Manager))
	}

	for _, door := range cldG08Doors {
		raw := cm.Str("data", door)
		ev[door] = raw
		if raw == "" {
			faults = append(faults, fmt.Sprintf("the ConfigMap has no key %s", door))
			continue
		}
		var s cldG08DoorStatus
		if err := json.Unmarshal([]byte(raw), &s); err != nil {
			faults = append(faults, fmt.Sprintf("the door %s: the status does not decode: %v", door, err))
			continue
		}
		if !slices.Equal(s.Members, want) {
			faults = append(faults, fmt.Sprintf("the door %s holds %q; the member nodes have %q", door, s.Members, want))
		}
		switch {
		case s.Error == nil:
			faults = append(faults, fmt.Sprintf("the door %s: the status has no error field", door))
		case *s.Error != "":
			faults = append(faults, fmt.Sprintf("the door %s reports: %s", door, *s.Error))
		}
		if _, err := time.Parse(time.RFC3339, s.ReconciledAt); err != nil {
			faults = append(faults, fmt.Sprintf("the door %s: reconciledAt %q is no RFC 3339 time", door, s.ReconciledAt))
		}
		held.since[door] = map[string]time.Time{}
		for _, ip := range want {
			v, ok := s.MemberSince[ip]
			if !ok {
				faults = append(faults, fmt.Sprintf("the door %s gives no time since it holds %s", door, ip))
				continue
			}
			t, err := time.Parse(time.RFC3339, v)
			if err != nil {
				faults = append(faults, fmt.Sprintf("the door %s: the time %q since it holds %s is no RFC 3339 time", door, v, ip))
				continue
			}
			held.since[door][ip] = t
		}
	}
	if len(faults) > 0 {
		return held, errors.New(strings.Join(faults, "; "))
	}
	return held, nil
}

// cldG08Joined judges step 3: every member node created at or after the
// status ConfigMap is held by both doors within cldG08Limit of its creation.
func cldG08Joined(held cldG08Held, ev Evidence) error {
	var faults, joined []string
	var newest *cldG08Node
	for i := range held.nodes {
		n := &held.nodes[i]
		if newest == nil || n.created.After(newest.created) {
			newest = n
		}
		if n.created.Before(held.statusCreated) {
			continue
		}
		joined = append(joined, n.name)
		for _, ip := range n.ips {
			for _, door := range cldG08Doors {
				since := held.since[door][ip]
				ev[fmt.Sprintf("%s %s %s", n.name, ip, door)] = since.Sub(n.created).String()
				if since.After(n.created.Add(cldG08Limit)) {
					faults = append(faults, fmt.Sprintf("the node %s, created at %s, is held by the door %s at %s only since %s, %s later; the limit is %s",
						n.name, n.created.Format(time.RFC3339), door, ip, since.Format(time.RFC3339), since.Sub(n.created), cldG08Limit))
				}
			}
		}
	}
	ev["joined_nodes"] = joined
	if len(joined) == 0 {
		return fmt.Errorf("no member node joined while the controller ran: the newest, %s, was created at %s, before the controller wrote its first status at %s; the check needs a member node added after the controller started",
			newest.name, newest.created.Format(time.RFC3339), held.statusCreated.Format(time.RFC3339))
	}
	if len(faults) > 0 {
		return errors.New(strings.Join(faults, "; "))
	}
	return nil
}

// cldG08InternalIPs returns the trimmed, non-empty InternalIP addresses of a
// node, sorted and without repeats: the addresses the controller makes members.
func cldG08InternalIPs(node kube.Object) []string {
	var out []string
	for _, a := range node.Objects("status", "addresses") {
		if a.Str("type") != "InternalIP" {
			continue
		}
		if ip := strings.TrimSpace(a.Str("address")); ip != "" {
			out = append(out, ip)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}
