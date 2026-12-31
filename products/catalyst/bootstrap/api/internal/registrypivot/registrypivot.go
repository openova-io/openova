// Package registrypivot reads the per-node acks the registry-pivot DaemonSet
// of the self-sovereign-cutover chart writes into the cutover status
// ConfigMap.
//
// The DaemonSet writes the key `node.<nodeName>.registriesYaml` AFTER it
// swapped the registry files on its node. A Ready DaemonSet only proves its
// pods run, NOT that each pod rewrote the files; the ack closes that gap
// (#3671). The value is "v2" once the node's containerd hosts files name the
// local registry, and "local-only" once, in addition, the node registry file
// lists only the local registry, written when SOVEREIGN_CONSUME is local
// (SOV-250).
//
// In the cutover absence is never an answer (SOV-250): a status ConfigMap,
// key or DaemonSet that does not exist, a read that is refused and a node
// that has not acked are each "not known yet" — the wait retries, and at its
// deadline fails naming the region and what was missing. A probe returns
// what is still missing ("" = proven), or an error for a known wrong state.
package registrypivot

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/helmwatch"
)

const (
	// DaemonSetName is the DaemonSet of the chart's step registry-pivot.
	DaemonSetName = "registry-pivot"

	// FollowerStatusName is the status ConfigMap the copy of the DaemonSet in
	// a follower region acks in (files/follower-registry-pivot.sh).
	FollowerStatusName = "cutover-registry-pivot-follower-status"

	// AckV2 and AckLocalOnly are the values of a node ack.
	AckV2        = "v2"
	AckLocalOnly = "local-only"

	ackPrefix = "node."
	ackSuffix = ".registriesYaml"
)

// Pivoted returns the acks registry-pivot accepts: a re-run after upstream-flip finds
// the nodes already at local-only. A fresh slice each call, so no caller can
// change what another one accepts.
func Pivoted() []string { return []string{AckV2, AckLocalOnly} }

// LocalOnly returns the ack upstream-flip and the end of the cutover wait for:
// the final state of a node.
func LocalOnly() []string { return []string{AckLocalOnly} }

// Count counts the node ack keys in the status map whose value is exactly one
// of accepted.
func Count(status map[string]string, accepted []string) int {
	n := 0
	for k, v := range status {
		if isAck(k) && slices.Contains(accepted, v) {
			n++
		}
	}
	return n
}

// lagging returns the nodes that have not acked one of accepted: those whose
// ack is another value, and those that never answered. Only the given nodes are
// judged, so the ack of a node that is gone counts for nothing.
func lagging(status map[string]string, nodes, accepted []string) (other, silent []string) {
	for _, node := range nodes {
		switch v := status[ackPrefix+node+ackSuffix]; {
		case v == "":
			silent = append(silent, node)
		case !slices.Contains(accepted, v):
			other = append(other, node)
		}
	}
	return other, silent
}

func isAck(key string) bool {
	return strings.HasPrefix(key, ackPrefix) && strings.HasSuffix(key, ackSuffix)
}

// Region is one region whose nodes the registry pivot must prove: its client
// and namespace, its registry-pivot DaemonSet and the status ConfigMap its
// nodes ack in.
type Region struct {
	Name   string
	Client kubernetes.Interface
	NS     string
	DS     string
	Status string
}

// RegionsFunc lists the regions to prove and what is still missing to know
// them. A wait calls it on every poll, so a follower that appears late is read.
type RegionsFunc func(context.Context) ([]Region, []string)

// Topology is what the deployment declares about its followers: whether it
// declares a region count at all, how many followers, and the Secret in the
// primary's namespace that holds their kubeconfigs.
type Topology struct {
	Declared  bool
	Followers int
	Secret    string
}

// The clock of the waits; tests replace it, so no test waits on real time.
var (
	Now          = time.Now
	PollInterval = 5 * time.Second
	Sleep        = func(ctx context.Context, d time.Duration) error {
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
			return nil
		}
	}
)

// AskLocal asks a region's nodes for the registry files of the local registry
// and tells whether it wrote the request. The DaemonSet writes the file that
// registriesYamlActive names; only the nodes' acks prove it.
//
// onlyIfNeverAsked: the step before the request was done in an earlier run. An
// engine that ended between the two left the first value, and nothing else asks
// again. Any other value stays: "rollback" is the operator's own.
func AskLocal(ctx context.Context, r Region, onlyIfNeverAsked bool) (bool, error) {
	maps := r.Client.CoreV1().ConfigMaps(r.NS)
	if onlyIfNeverAsked {
		cm, err := maps.Get(ctx, r.Status, metav1.GetOptions{})
		if err != nil {
			return false, fmt.Errorf("read the status ConfigMap %s/%s: %w", r.NS, r.Status, err)
		}
		if active := cm.Data["registriesYamlActive"]; active != "" && active != "v1" {
			return false, nil
		}
	}
	if _, err := maps.Patch(ctx, r.Status, types.MergePatchType, []byte(`{"data":{"registriesYamlActive":"v2"}}`), metav1.PatchOptions{}); err != nil {
		return false, fmt.Errorf("write the status ConfigMap %s/%s: %w", r.NS, r.Status, err)
	}
	return true, nil
}

// StatusEvidence reads registriesYamlActive in a region's status ConfigMap.
func StatusEvidence(ctx context.Context, r Region) (map[string]string, string, error) {
	cm, err := r.Client.CoreV1().ConfigMaps(r.NS).Get(ctx, r.Status, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, fmt.Sprintf("the status ConfigMap %s/%s does not exist", r.NS, r.Status), nil
	}
	if err != nil {
		return nil, fmt.Sprintf("the status ConfigMap %s/%s cannot be read: %v", r.NS, r.Status, err), nil
	}
	active, ok := cm.Data["registriesYamlActive"]
	if !ok {
		return nil, fmt.Sprintf("the status ConfigMap %s/%s has no registriesYamlActive", r.NS, r.Status), nil
	}
	if active != "v2" {
		return nil, "", fmt.Errorf("the status ConfigMap %s/%s says registriesYamlActive=%q (want v2): the nodes were never told to pivot", r.NS, r.Status, active)
	}
	return cm.Data, "", nil
}

// NodeEvidence proves that every node of the region acked one of the accepted
// values. The nodes are those the API server lists (the DaemonSet tolerates
// every taint and selects no node, so each of them has to answer), never the
// number of acks: a node that was replaced leaves its ack behind, which would
// stand for a new node that never answered. #4674: a bounded number of laggard
// nodes is tolerated (tolerance 0 = every node); they are logged by name.
func NodeEvidence(ctx context.Context, r Region, accepted []string, tolerance int) (string, error) {
	status, missing, err := StatusEvidence(ctx, r)
	if missing != "" || err != nil {
		return missing, err
	}
	ds, err := r.Client.AppsV1().DaemonSets(r.NS).Get(ctx, r.DS, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return fmt.Sprintf("the DaemonSet %s/%s does not exist", r.NS, r.DS), nil
	}
	if err != nil {
		return fmt.Sprintf("the DaemonSet %s/%s cannot be read: %v", r.NS, r.DS, err), nil
	}
	if ds.Status.DesiredNumberScheduled == 0 {
		return fmt.Sprintf("the DaemonSet %s/%s schedules no node yet", r.NS, r.DS), nil
	}
	list, err := r.Client.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Sprintf("the nodes cannot be listed: %v", err), nil
	}
	if len(list.Items) == 0 {
		return "the list of the nodes is empty", nil
	}
	nodes := make([]string, 0, len(list.Items))
	for _, n := range list.Items {
		nodes = append(nodes, n.Name)
	}
	sort.Strings(nodes)
	other, silent := lagging(status, nodes, accepted)
	behind := len(other) + len(silent)
	if behind > tolerance {
		var names []string
		if len(other) > 0 {
			names = append(names, "nodes with another ack: "+strings.Join(other, ","))
		}
		if len(silent) > 0 {
			names = append(names, "nodes that never answered: "+strings.Join(silent, ","))
		}
		return fmt.Sprintf("%d of %d nodes acked %s in %s/%s (%s)",
			len(nodes)-behind, len(nodes), strings.Join(accepted, " or "), r.NS, r.Status, strings.Join(names, "; ")), nil
	}
	if behind > 0 {
		slog.Warn("cutover: proceeding past registry-pivot ack-gate with laggard node(s) within tolerance",
			"region", r.Name, "nodes", len(nodes),
			"accepted", strings.Join(accepted, ","),
			"tolerance", tolerance,
			"otherAck", strings.Join(other, ","),
			"neverAnswered", strings.Join(silent, ","),
		)
	}
	return "", nil
}

// Await probes every region until each is proven, a probe reports a known
// wrong state, or the timeout passes.
func Await(ctx context.Context, timeout time.Duration, regions RegionsFunc, probe func(context.Context, Region) (string, error)) error {
	deadline := Now().Add(timeout)
	for {
		rs, missing := regions(ctx)
		for _, r := range rs {
			m, err := probe(ctx, r)
			if err != nil {
				return fmt.Errorf("region %s: %w", r.Name, err)
			}
			if m != "" {
				missing = append(missing, "region "+r.Name+": "+m)
			}
		}
		if len(missing) == 0 {
			return nil
		}
		if !Now().Before(deadline) {
			return fmt.Errorf("not known after %s: %s", timeout, strings.Join(missing, "; "))
		}
		if err := Sleep(ctx, PollInterval); err != nil {
			return fmt.Errorf("%w while %s", err, strings.Join(missing, "; "))
		}
	}
}

// AwaitAcks waits until every node of every region acked one of accepted.
func AwaitAcks(ctx context.Context, timeout time.Duration, regions RegionsFunc, accepted []string, tolerance int) error {
	return Await(ctx, timeout, regions, func(c context.Context, r Region) (string, error) {
		return NodeEvidence(c, r, accepted, tolerance)
	})
}

// Regions lists the regions whose nodes the registry pivot must prove: the
// primary, and each follower named in the kubeconfig Secret the cutover's
// steps mount (upstream-flip commits SOVEREIGN_CONSUME=local in every region
// it names; harbor-prewarm put a registry-pivot DaemonSet in each follower that acks
// in FollowerStatusName). When the topology declares no region count, the
// Secret names fewer followers than declared, or a kubeconfig gives no
// client, that is reported as missing — never read as a single region.
// newClient builds a follower's client from its kubeconfig; nil means
// helmwatch.NewKubernetesClientFromKubeconfig.
func Regions(ctx context.Context, primary Region, t Topology, newClient func(string) (kubernetes.Interface, error)) ([]Region, []string) {
	regions := []Region{primary}
	if !t.Declared {
		return regions, []string{"region count: neither the deployment record nor CATALYST_CONFIGURED_REGIONS declares how many regions this Sovereign has"}
	}
	sec, err := primary.Client.CoreV1().Secrets(primary.NS).Get(ctx, t.Secret, metav1.GetOptions{})
	if apierrors.IsNotFound(err) && t.Followers == 0 {
		return regions, nil
	}
	if err != nil {
		return regions, []string{fmt.Sprintf("followers: %d declared, the kubeconfig Secret %s/%s cannot be read: %v", t.Followers, primary.NS, t.Secret, err)}
	}
	if newClient == nil {
		newClient = helmwatch.NewKubernetesClientFromKubeconfig
	}
	keys := make([]string, 0, len(sec.Data))
	for k := range sec.Data {
		if strings.HasSuffix(k, ".yaml") {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	var missing []string
	if len(keys) < t.Followers {
		missing = append(missing, fmt.Sprintf("followers: %d declared, the kubeconfig Secret %s/%s names %d", t.Followers, primary.NS, t.Secret, len(keys)))
	}
	for _, k := range keys {
		name := strings.TrimSuffix(k, ".yaml")
		cs, err := newClient(string(sec.Data[k]))
		if err != nil {
			missing = append(missing, fmt.Sprintf("region %s: its kubeconfig in %s/%s gives no client: %v", name, primary.NS, t.Secret, err))
			continue
		}
		regions = append(regions, Region{Name: name, Client: cs, NS: primary.NS, DS: DaemonSetName, Status: FollowerStatusName})
	}
	return regions, missing
}
