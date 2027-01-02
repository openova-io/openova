package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// maxRestarts is the bound of check FND-G04: a container restarted more often
// is bad, after the restart only while it is still restarting. TestMaxRestartsIsTheBoundOfFNDG04 holds the two equal.
const maxRestarts = 3

const hrResource = "helmreleases.helm.toolkit.fluxcd.io"

type container struct {
	Name         string `json:"name"`
	Restarts     int    `json:"restarts"`
	CrashLooping bool   `json:"crash_looping"`
}

type pod struct {
	Owner      string      `json:"owner"` // <namespace>/<kind>/<name>
	Kind       string      `json:"kind"`  // kind of the owner
	Name       string      `json:"name"`  // <namespace>/<name>
	UID        string      `json:"uid"`
	Node       string      `json:"node"`
	Phase      string      `json:"phase"`
	Ready      bool        `json:"ready"`       // the Ready condition of the pod is True
	ReadySince string      `json:"ready_since"` // when that condition last changed
	Deleting   bool        `json:"deleting"`
	Containers []container `json:"containers"`
}

type snapshot struct {
	Pods []pod `json:"pods"`
}

// kubectl runs kubectl on the region of kc and returns what it printed.
func (t *tool) kubectl(ctx context.Context, kc string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, readLimit)
	defer cancel()
	return t.r.run(ctx, command{name: "kubectl", args: append([]string{"--kubeconfig", kc}, args...)})
}

// list reads every object of resource in every namespace.
func (t *tool) list(ctx context.Context, kc, resource string, extra ...string) ([]kube.Object, error) {
	out, err := t.kubectl(ctx, kc, append([]string{"get", resource, "-o", "json", "-A"}, extra...)...)
	if err != nil {
		return nil, err
	}
	var l kube.List
	if err := json.Unmarshal(out, &l); err != nil {
		return nil, fmt.Errorf("%s: %w", resource, err)
	}
	return l.Items, nil
}

// readPods reads the pods of the platform namespaces: every namespace but
// those of an Organization, which carry the label kube.OrganizationLabel.
func (t *tool) readPods(ctx context.Context, kc string) (snapshot, error) {
	orgs, err := t.list(ctx, kc, "namespaces", "-l", kube.OrganizationLabel)
	if err != nil {
		return snapshot{}, err
	}
	skip := map[string]bool{}
	for _, ns := range orgs {
		skip[ns.Name()] = true
	}
	objs, err := t.list(ctx, kc, "pods")
	if err != nil {
		return snapshot{}, err
	}
	s := snapshot{Pods: []pod{}}
	for _, o := range objs {
		if !skip[o.Namespace()] {
			s.Pods = append(s.Pods, podOf(o))
		}
	}
	sort.Slice(s.Pods, func(i, j int) bool { return s.Pods[i].Name < s.Pods[j].Name })
	return s, nil
}

func writeSnapshot(path string, s snapshot) error {
	b, err := json.MarshalIndent(s, "", "  ")
	if err == nil {
		err = os.WriteFile(filepath.Clean(path), append(b, '\n'), 0o600)
	}
	return err
}

// ownerOf returns the kind and the name of the owner of a pod: its controller
// reference, else its first reference. A ReplicaSet of a Deployment is folded
// into the Deployment, so a pod is counted under the same owner when the
// Deployment rolls to a new ReplicaSet. A pod without a reference is its own
// owner, of kind Pod.
func ownerOf(o kube.Object) (kind, owner string) {
	refs := o.Objects("metadata", "ownerReferences")
	if len(refs) == 0 {
		return "Pod", o.Namespace() + "/Pod/" + o.Name()
	}
	ref := refs[0]
	for _, r := range refs {
		if controller, _ := r.Get("controller").(bool); controller {
			ref = r
			break
		}
	}
	kind, name := ref.Str("kind"), ref.Str("name")
	if hash := o.Str("metadata", "labels", "pod-template-hash"); kind == "ReplicaSet" && hash != "" && strings.HasSuffix(name, "-"+hash) {
		kind, name = "Deployment", strings.TrimSuffix(name, "-"+hash)
	}
	return kind, o.Namespace() + "/" + kind + "/" + name
}

// condition returns the condition of type ct of o, or nil.
func condition(o kube.Object, ct string) kube.Object {
	for _, c := range o.Objects("status", "conditions") {
		if c.Str("type") == ct {
			return c
		}
	}
	return nil
}

func podOf(o kube.Object) pod {
	kind, owner := ownerOf(o)
	ready := condition(o, "Ready")
	p := pod{
		Owner:      owner,
		Kind:       kind,
		Name:       o.Namespace() + "/" + o.Name(),
		UID:        o.Str("metadata", "uid"),
		Node:       o.Str("spec", "nodeName"),
		Phase:      o.Str("status", "phase"),
		Ready:      ready.Str("status") == "True",
		ReadySince: ready.Str("lastTransitionTime"),
		Deleting:   o.Str("metadata", "deletionTimestamp") != "",
	}
	statuses := append(o.Objects("status", "initContainerStatuses"), o.Objects("status", "containerStatuses")...)
	for _, c := range statuses {
		p.Containers = append(p.Containers, container{
			Name:         c.Str("name"),
			Restarts:     c.Int("restartCount"),
			CrashLooping: c.Str("state", "waiting", "reason") == "CrashLoopBackOff",
		})
	}
	return p
}

// readyAfter reports whether p is ready by a reading made after the restart of
// node at since: a pod on node is ready only when its Ready condition turned
// True at or after since, to the second. With node empty, Ready is enough.
func readyAfter(p pod, node string, since time.Time) bool {
	if !p.Ready {
		return false
	}
	if node == "" || p.Node != node {
		return true
	}
	at, err := time.Parse(time.RFC3339, p.ReadySince)
	return err == nil && !at.Before(since.Truncate(time.Second))
}

// running counts, per owner, the pods that run, are ready (by readyAfter) and
// are not being deleted. Pods of a Job and pods without an owner are left
// out: a drain removes them for good.
func running(s snapshot, node string, since time.Time) map[string]int {
	out := map[string]int{}
	for _, p := range s.Pods {
		if p.Kind == "Job" || p.Kind == "Pod" || p.Phase != "Running" || !readyAfter(p, node, since) || p.Deleting {
			continue
		}
		out[p.Owner]++
	}
	return out
}

// fewer returns, sorted, a line for every owner of want that has fewer ready
// pods in have.
func fewer(want, have map[string]int) []string {
	var lines []string
	for owner, n := range want {
		if have[owner] < n {
			lines = append(lines, fmt.Sprintf("%s runs %d of %d ready pods", owner, have[owner], n))
		}
	}
	sort.Strings(lines)
	return lines
}

// notBack reads the region once and returns what is not back yet; an empty
// list means the region is back. A read that fails is not back. The node is
// back only by a heartbeat at or after since, to the second, and a pod on it
// only by readyAfter.
func (t *tool) notBack(ctx context.Context, kc, node string, since time.Time, want map[string]int) []string {
	var left []string
	if out, err := t.kubectl(ctx, kc, "get", "node", node, "-o", "json"); err != nil {
		left = append(left, err.Error())
	} else {
		var n kube.Object
		if err := json.Unmarshal(out, &n); err != nil {
			left = append(left, "node "+node+": "+err.Error())
		}
		ready := condition(n, "Ready")
		beat := ready.Str("lastHeartbeatTime")
		at, err := time.Parse(time.RFC3339, beat)
		switch {
		case ready.Str("status") != "True":
			left = append(left, "node "+node+" is not Ready")
		case err != nil || at.Before(since.Truncate(time.Second)):
			left = append(left, fmt.Sprintf("node %s has not reported since the restart: its last heartbeat is %q", node, beat))
		}
		if cordoned, _ := n.Get("spec", "unschedulable").(bool); cordoned {
			left = append(left, "node "+node+" is cordoned")
		}
	}
	releases, err := t.list(ctx, kc, hrResource)
	switch {
	case err != nil:
		left = append(left, err.Error())
	case len(releases) == 0:
		left = append(left, "no HelmRelease was found: nothing was measured")
	}
	for _, hr := range releases {
		if suspend, _ := hr.Get("spec", "suspend").(bool); suspend {
			continue
		}
		name := "HelmRelease " + hr.Namespace() + "/" + hr.Name()
		status, reason, _, found := hr.Condition("Ready")
		stalled, _, _, _ := hr.Condition("Stalled")
		switch {
		case stalled == "True":
			left = append(left, name+" is stalled")
		case !found:
			left = append(left, name+" has no Ready condition")
		case status != "True":
			left = append(left, name+" is Ready="+status+" ("+reason+")")
		}
	}
	if cur, err := t.readPods(ctx, kc); err != nil {
		left = append(left, err.Error())
	} else {
		left = append(left, fewer(want, running(cur, node, since))...)
	}
	sort.Strings(left)
	return left
}

// counts returns the restarts of every container of s, by countKey.
func counts(s snapshot) map[string]int {
	out := map[string]int{}
	for _, p := range s.Pods {
		for _, c := range p.Containers {
			out[countKey(p, c)] = c.Restarts
		}
	}
	return out
}

// countKey names a container of one pod: a pod made again is another pod.
func countKey(p pod, c container) string { return p.UID + "/" + c.Name }

// badPods counts, per owner and container, the pods whose container is bad: in
// CrashLoopBackOff, or above maxRestarts restarts, as restarts counts them,
// and restarting, as rising reports it.
func badPods(s snapshot, restarts func(pod, container) int, rising func(pod, container) bool) map[string][]string {
	bad := map[string][]string{}
	for _, p := range s.Pods {
		for _, c := range p.Containers {
			n := restarts(p, c)
			if !c.CrashLooping && (n <= maxRestarts || !rising(p, c)) {
				continue
			}
			line := fmt.Sprintf("%s on %s, %d restarts", p.Name, p.Node, n)
			if n != c.Restarts {
				line += " (one more was the node restart)"
			}
			if c.CrashLooping {
				line += ", CrashLoopBackOff"
			}
			key := p.Owner + "/" + c.Name
			bad[key] = append(bad[key], line)
		}
	}
	return bad
}

// judge compares the pods after the restart of node at since with those
// before. back is the reading made when the region was back: a container above
// maxRestarts is bad after the restart only when its count rose since back (a
// pod that back does not hold rose from 0). It fails when an owner and
// container holds more bad pods after than before, or when an owner runs fewer
// ready pods after than before; a pod on node is ready only by readyAfter.
// Every line names its owner.
func judge(before, back, after snapshot, node string, since time.Time) (lines []string, pass bool) {
	prior, atBack := counts(before), counts(back)
	was := badPods(before, func(_ pod, c container) int { return c.Restarts }, func(pod, container) bool { return true })
	is := badPods(after, func(p pod, c container) int {
		// The node restart restarts every container of a pod that stays on
		// the node once: that one is not counted against it.
		if n, ok := prior[countKey(p, c)]; ok && p.Node == node && c.Restarts > n {
			return c.Restarts - 1
		}
		return c.Restarts
	}, func(p pod, c container) bool { return c.Restarts > atBack[countKey(p, c)] })
	keys := make([]string, 0, len(is))
	for k := range is {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	pass = true
	for _, k := range keys {
		if len(is[k]) > len(was[k]) {
			pass = false
			lines = append(lines, fmt.Sprintf("FAIL %s: %d bad pods after the restart, %d before: %s",
				k, len(is[k]), len(was[k]), strings.Join(is[k], "; ")))
			continue
		}
		lines = append(lines, fmt.Sprintf("known %s: %d bad pods, %d before the restart: %s",
			k, len(is[k]), len(was[k]), strings.Join(is[k], "; ")))
	}
	for _, l := range fewer(running(before, "", time.Time{}), running(after, node, since)) {
		pass = false
		lines = append(lines, "FAIL "+l+" after the restart")
	}
	return lines, pass
}

// errNothing is returned when a read finds no pod: nothing was measured.
var errNothing = errors.New("no pod was found in the platform namespaces: nothing was measured")
