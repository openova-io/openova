// Package imagehosts checks, before the deny-egress hold of the step
// egress-block-test, where the images of every region come from.
//
// The image of a Pod is pulled by the node, outside every network policy, so
// the hold cannot show a Pod whose image host is an origin. In every region
// the subcommand reads the image references of all Deployments, DaemonSets and
// StatefulSets and of all Pods that have not ended, those on the host network
// included, and fails with each one whose host is neither
//
//   - the Sovereign's own registry (LOCAL_REGISTRY_HOST), nor
//   - a host the nodes answer from it (HOST_PROJECT_MAP, the redirects the step
//     registry-pivot writes on every node), nor
//   - a declared exception (EXCLUDED_HOSTS, EXCLUDED_SUBSTRINGS,
//     FRESH_PULL_EXCLUDE_WORKLOADS).
//
// A reference without a host (nginx:1.27) is Docker Hub's, which the redirects
// cover. The redirects count only where they are in place: every node of the
// region has acknowledged that its registry file lists the Sovereign's registry
// alone (local-only, written by registry-pivot on the region's status
// ConfigMap). A region that cannot be read fails.
//
// The evidence also names, by region, the Pods on the host network. They have
// the identity of their node, so no part of the hold selects them; the two
// checks above are what is known of them, and their own connections are not
// proven closed.
package imagehosts

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/proof"
)

const (
	// followerStatus is the status ConfigMap of a secondary region
	// (registrypivot.FollowerStatusName of the bootstrap API).
	followerStatus = "cutover-registry-pivot-follower-status"
	localOnly      = "local-only"
)

// images is one field with the images of a Pod spec: <container>=<reference>.
const images = `{range %[1]s.initContainers[*]}{.name}={.image}{" "}{end}{range %[1]s.containers[*]}{.name}={.image}{" "}{end}`

// One line for each item, its fields separated by "|", which no name holds.
var (
	workload = `{range .items[*]}{.metadata.namespace}|{.metadata.name}|{.spec.template.spec.hostNetwork}|` + fmt.Sprintf(images, ".spec.template.spec") + `{"\n"}{end}`
	pod      = `{range .items[*]}{.metadata.namespace}|{.metadata.name}|{.spec.hostNetwork}|` + fmt.Sprintf(images, ".spec") + `|{.metadata.ownerReferences[*].kind}|{.metadata.ownerReferences[*].name}{"\n"}{end}`
)

type config struct {
	local, statusNamespace, statusName, secondaries string
	// covered are the hosts of HOST_PROJECT_MAP and the declared exceptions.
	covered, substrings, workloads []string
}

const usage = "usage: image-hosts [--secondary-kubeconfigs <dir>]; the environment names LOCAL_REGISTRY_HOST, CUTOVER_NAMESPACE and STATUS_CONFIGMAP"

// Main is the subcommand image-hosts.
func Main(ctx context.Context, args []string, stderr io.Writer) ([]string, error) {
	c := config{
		local: os.Getenv("LOCAL_REGISTRY_HOST"), statusNamespace: os.Getenv("CUTOVER_NAMESPACE"), statusName: os.Getenv("STATUS_CONFIGMAP"),
		covered:    strings.Fields(os.Getenv("EXCLUDED_HOSTS")),
		substrings: strings.Fields(os.Getenv("EXCLUDED_SUBSTRINGS")),
		workloads:  strings.Fields(os.Getenv("FRESH_PULL_EXCLUDE_WORKLOADS")),
	}
	for _, m := range strings.Fields(os.Getenv("HOST_PROJECT_MAP")) {
		host, _, _ := strings.Cut(m, ":")
		c.covered = append(c.covered, host)
	}
	fs := flag.NewFlagSet("image-hosts", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&c.secondaries, "secondary-kubeconfigs", "/secondary-kubeconfigs", "")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 || c.local == "" || c.statusNamespace == "" || c.statusName == "" {
		return nil, errors.New(usage)
	}
	return run(ctx, c, proof.ExecKubectl)
}

// run checks every region, also after one failed: one run names every offender.
func run(ctx context.Context, c config, kubectl proof.Kubectl) ([]string, error) {
	var evidence []string
	var bad []error
	for _, r := range proof.Regions(c.secondaries) {
		ev, err := c.region(ctx, r, kubectl)
		evidence = append(evidence, ev...)
		if err != nil {
			bad = append(bad, fmt.Errorf("region %s: %w", r.Name, err))
		}
	}
	return evidence, errors.Join(bad...)
}

func (c config) region(ctx context.Context, r proof.Region, kubectl proof.Kubectl) ([]string, error) {
	var bad []error
	var hostNetwork []string
	read := 0
	for _, kind := range []string{"deployments.apps", "daemonsets.apps", "statefulsets.apps", "pods"} {
		args := []string{"get", kind, "-A", "-o", "jsonpath=" + workload}
		if kind == "pods" {
			args = []string{"get", kind, "-A", "--field-selector=status.phase!=Succeeded,status.phase!=Failed", "-o", "jsonpath=" + pod}
		}
		out, err := kubectl(ctx, r.Kubeconfig, nil, args...)
		if err != nil {
			bad = append(bad, fmt.Errorf("its %s cannot be read: %w", kind, err))
			continue
		}
		for _, line := range strings.Split(string(out), "\n") {
			f := strings.Split(line, "|")
			if len(f) < 4 {
				continue
			}
			id, owned := f[0]+"/"+f[1], false
			if kind == "pods" {
				if len(f) < 6 {
					continue
				}
				owned = slices.Contains([]string{"ReplicaSet", "DaemonSet", "StatefulSet"}, f[4])
				if f[2] == "true" {
					name := id
					if f[4] == "DaemonSet" {
						name = f[0] + "/" + f[5]
					}
					hostNetwork = append(hostNetwork, name)
				}
			}
			// The Pod of a workload has the workload's images.
			if owned || slices.Contains(c.workloads, id) {
				continue
			}
			for _, x := range strings.Fields(f[3]) {
				container, ref, _ := strings.Cut(x, "=")
				read++
				if host := c.offends(ref); host != "" {
					bad = append(bad, fmt.Errorf("UNCOVERED %s [%s] %s (host:%s)", id, container, ref, host))
				}
			}
		}
	}
	if read == 0 && len(bad) == 0 {
		bad = append(bad, errors.New("no workload was read"))
	}
	nodes, err := c.nodes(ctx, r, kubectl)
	if err != nil {
		bad = append(bad, err)
	}
	slices.Sort(hostNetwork)
	return []string{
		fmt.Sprintf("region %s: %d image references read, %d nodes pull from the Sovereign's registry alone", r.Name, read, nodes),
		// The step records the list after the colon as the region's hostNetwork.
		fmt.Sprintf("region %s: on the host network, not selected by the hold: %s", r.Name, strings.Join(slices.Compact(hostNetwork), " ")),
	}, errors.Join(bad...)
}

// offends returns the host of a reference that leads to an origin, "" for one
// the Sovereign answers itself.
func (c config) offends(ref string) string {
	host, _, ok := strings.Cut(ref, "/")
	if !ok || (!strings.ContainsAny(host, ".:") && host != "localhost") {
		return ""
	}
	if host == c.local || slices.Contains(c.covered, host) ||
		slices.ContainsFunc(c.substrings, func(s string) bool { return strings.Contains(ref, s) }) {
		return ""
	}
	return host
}

// nodes counts the nodes of a region, each of which must have acknowledged
// that its registry file lists the Sovereign's registry alone.
func (c config) nodes(ctx context.Context, r proof.Region, kubectl proof.Kubectl) (int, error) {
	out, err := kubectl(ctx, r.Kubeconfig, nil, "get", "nodes", "-o", "name")
	if err != nil {
		return 0, fmt.Errorf("its nodes cannot be read: %w", err)
	}
	name := c.statusName
	if r.Kubeconfig != "" {
		name = followerStatus
	}
	raw, err := kubectl(ctx, r.Kubeconfig, nil, "-n", c.statusNamespace, "get", "configmap", name, "-o", "json")
	if err != nil {
		return 0, fmt.Errorf("the state of its nodes cannot be read: %w", err)
	}
	var cm struct {
		Data map[string]string `json:"data"`
	}
	if err := json.Unmarshal(raw, &cm); err != nil {
		return 0, fmt.Errorf("the state of its nodes: %w", err)
	}
	n := 0
	var other []string
	for _, l := range strings.Fields(string(out)) {
		node := strings.TrimPrefix(l, "node/")
		if got := cm.Data["node."+node+".registriesYaml"]; got != localOnly {
			other = append(other, fmt.Sprintf("%s (%q)", node, got))
			continue
		}
		n++
	}
	if len(other) > 0 || n == 0 {
		return n, fmt.Errorf("not every node has acknowledged a registry file with the Sovereign's registry alone (%s): %s", localOnly, strings.Join(other, " "))
	}
	return n, nil
}
