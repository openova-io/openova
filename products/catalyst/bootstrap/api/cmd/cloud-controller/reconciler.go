package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

const (
	// statusName is the ConfigMap, in the controller's own namespace, that holds
	// the outcome of the last reconcile of each door.
	statusName = "cloud-controller-status"
	// fieldOwner is the field manager of every write of the controller.
	fieldOwner = "cloud-controller"
	// requestName is the one key every Node event is mapped to: each reconcile
	// lists all member nodes, so one queued key covers any number of events.
	requestName = "front-doors"
)

// The network registry that the parent writes into every region at hand-over
// and repairs after (lifecycle.NetworkRegistry*; the kit's slot 12b reads it
// too): its regions[].nodeCIDR is the node subnet of each region
// (infra/providers/PROVIDER-INTERFACE.md). A test ties these names to the
// writer's.
const (
	registryNamespace = "flux-system"
	registryName      = "sovereign-network-registry"
	registryKey       = "NETWORK_REGISTRY_JSON"
)

// door is one load balancer in front of the nodes, with the host ports its
// pools target on each node. The gateway listens on the node itself (host
// ports of the hostNetwork envoy), so these are never node ports. dnsPort is
// the host port of dnsdist on the edge nodes, which the gateway's two
// name-server pools target (NET-186); 0 for a door without them.
type door struct {
	name      string
	httpsPort int
	httpPort  int
	dnsPort   int
}

// doors are the two front doors of a Sovereign, in the order they reconcile.
var doors = []door{
	{name: "gateway", httpsPort: 443, httpPort: 80, dnsPort: 53},
	{name: "console", httpsPort: 8443, httpPort: 8080},
}

// doorStatus is the JSON value of one key of the status ConfigMap.
type doorStatus struct {
	// Members are the node addresses the reconcile asked the door to hold.
	Members []string `json:"members"`
	// MemberSince holds, for each member, when the door first held it: the
	// ReconciledAt of the first error-free reconcile that asked the door to
	// hold it, carried over while it stays a member. A failed reconcile keeps
	// the time of a member already held and adds none.
	MemberSince map[string]string `json:"memberSince"`
	// ObservedGeneration is the newest resourceVersion of the member nodes
	// the reconcile listed.
	ObservedGeneration string `json:"observedGeneration"`
	// ReconciledAt is when the reconcile ended, RFC 3339 in UTC.
	ReconciledAt string `json:"reconciledAt"`
	// Error is empty when the door holds exactly Members.
	Error string `json:"error"`
}

// Reconciler converges the members of both front doors to the internal
// addresses of the member nodes, on every add, delete or address change of a
// member node. It runs no timer: a failed reconcile is retried by the work
// queue's backoff, nothing else.
type Reconciler struct {
	// Client creates the route Job and writes the status ConfigMap.
	Client client.Client
	// Nodes lists the nodes; in the manager it is the cached client.
	Nodes client.Reader
	// Live reads the status ConfigMap and the route CronJob from the API
	// server, so the controller watches no ConfigMap or CronJob.
	Live client.Reader
	// Doors is the cloud adapter.
	Doors providers.FrontDoorReconciler
	// Selector picks the member nodes; labels.Everything() picks all.
	Selector labels.Selector
	// CredentialsDir holds one file per credential key; it is read on every
	// reconcile, so a rotated key is used from the next one.
	CredentialsDir string
	// InsecureTLS is "true" or "false": whether the cloud API's certificate
	// is checked.
	InsecureTLS   string
	SovereignFQDN string
	CloudRegion   string
	// DeploymentID, RegionKey and PrimaryRegionKey name this region's doors
	// exactly (the adapter's frontDoorNames): the deployment id, this region's
	// key hw-<region code>-rtz-prod and the primary region's key, which the
	// kit carries as SOVEREIGN_DEPLOYMENT_ID, SOVEREIGN_REGION_KEY and
	// SOVEREIGN_PRIMARY_REGION.
	DeploymentID     string
	RegionKey        string
	PrimaryRegionKey string
	// Namespace is the controller's own namespace, the one of the status
	// ConfigMap.
	Namespace string
	// RouteCronJob, when set, is the CronJob of the route reconciler: every
	// reconcile that changes the member set starts one Job of it.
	RouteCronJob *types.NamespacedName
	// SweepPeerRegionMembers, when true, converges each door to exactly this
	// region's member nodes and so removes the members of the other regions.
	// False, the default: the controller owns this region's members only and
	// leaves every member outside this region's node network. It is turned on
	// once every region's own door serves (the runbook's ordered hand-over).
	SweepPeerRegionMembers bool
	Now                    func() time.Time
}

// SetupWithManager watches the Nodes. Every event that passes the predicate
// queues the same key.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	toKey := handler.EnqueueRequestsFromMapFunc(func(context.Context, client.Object) []reconcile.Request {
		return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: requestName}}}
	})
	return ctrl.NewControllerManagedBy(mgr).
		Named("cloud-controller").
		Watches(&corev1.Node{}, toKey, builder.WithPredicates(r.memberChange())).
		Complete(r)
}

// memberChange passes the events that can change the member set: a member
// node added or deleted, a node that starts or stops matching the selector,
// and a member node whose internal addresses change.
func (r *Reconciler) memberChange() predicate.Funcs {
	return predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool { return r.matches(e.Object) },
		DeleteFunc: func(e event.DeleteEvent) bool { return r.matches(e.Object) },
		UpdateFunc: func(e event.UpdateEvent) bool {
			was, is := r.matches(e.ObjectOld), r.matches(e.ObjectNew)
			if was != is {
				return true
			}
			return is && !equalStrings(internalIPs(e.ObjectOld), internalIPs(e.ObjectNew))
		},
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
}

func (r *Reconciler) matches(obj client.Object) bool {
	if obj == nil {
		return false
	}
	return r.Selector.Matches(labels.Set(obj.GetLabels()))
}

// internalIPs returns the trimmed, non-empty InternalIP addresses of a Node,
// sorted and without repeats; nil for an object that is not a Node.
func internalIPs(obj client.Object) []string {
	node, ok := obj.(*corev1.Node)
	if !ok {
		return nil
	}
	var out []string
	for _, a := range node.Status.Addresses {
		if a.Type != corev1.NodeInternalIP {
			continue
		}
		if ip := strings.TrimSpace(a.Address); ip != "" {
			out = append(out, ip)
		}
	}
	return sortedUnique(out)
}

func sortedUnique(in []string) []string {
	sort.Strings(in)
	out := in[:0]
	for i, s := range in {
		if i == 0 || s != in[i-1] {
			out = append(out, s)
		}
	}
	return out
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// newerVersion reports whether resourceVersion a is newer than b. Both are
// numbers on every API server this runs against; a value that is not one is
// ordered by length, then by text.
func newerVersion(a, b string) bool {
	x, errA := strconv.ParseUint(a, 10, 64)
	y, errB := strconv.ParseUint(b, 10, 64)
	if errA == nil && errB == nil {
		return x > y
	}
	if len(a) != len(b) {
		return len(a) > len(b)
	}
	return a > b
}

// Reconcile lists the member nodes, converges both doors to their addresses,
// starts the route Job and writes the status ConfigMap. It returns an error,
// and so is retried, when a door call fails for any reason other than an
// absent load balancer, or when the Job cannot be started. The pass's own
// result decides the retry: a status ConfigMap that cannot be written is
// logged and neither fails the pass nor queues it again.
//
// The controller owns this region's members. By default it passes no peers
// list (nil) and this region's node network from the network registry: the
// sweep leaves every member outside that network (a node of another region)
// and removes a stale member inside it. Without that network (no registry, or
// no valid nodeCIDR for this region) the pass adds this region's member nodes
// and removes no member: it cannot classify one. With SweepPeerRegionMembers the peers
// list passed is empty, never nil, so the sweep removes every member that is
// not a member node of this region, the other regions' too.
func (r *Reconciler) Reconcile(ctx context.Context, _ reconcile.Request) (reconcile.Result, error) {
	var nodes corev1.NodeList
	if err := r.Nodes.List(ctx, &nodes, client.MatchingLabelsSelector{Selector: r.Selector}); err != nil {
		return reconcile.Result{}, fmt.Errorf("list the member nodes: %w", err)
	}
	members := []string{}
	newest := ""
	for i := range nodes.Items {
		members = append(members, internalIPs(&nodes.Items[i])...)
		if v := nodes.Items[i].ResourceVersion; newest == "" || newerVersion(v, newest) {
			newest = v
		}
	}
	members = sortedUnique(members)

	results := map[string]error{}
	var failed []error
	if len(members) == 0 {
		// Converging a door to no member would remove every node from it.
		for _, d := range doors {
			results[d.name] = errors.New("no member node has an internal address; the doors were not called")
		}
	} else {
		creds, err := readCredentials(r.CredentialsDir)
		if err == nil {
			creds[provisioner.CloudAPIInsecureTLSKey] = r.InsecureTLS
		}
		peers, own, sweep := []string{}, "", true
		if !r.SweepPeerRegionMembers {
			peers = nil
			var note string
			if own, note = r.ownNetwork(ctx); note != "" {
				// Without this region's node network a member that is not a
				// member node cannot be told this region's stale one from
				// another region's: this pass removes none.
				sweep = false
				ctrl.LoggerFrom(ctx).Info(note + "; this pass adds this region's members and removes none")
			}
		}
		for _, d := range doors {
			if err != nil {
				results[d.name] = err
				continue
			}
			_, callErr := r.Doors.ReconcileFrontDoor(ctx, providers.FrontDoorInput{
				Creds:            providers.ProviderCreds{Raw: maps.Clone(creds)},
				CloudRegion:      r.CloudRegion,
				SovereignFQDN:    r.SovereignFQDN,
				DeploymentID:     r.DeploymentID,
				RegionKey:        r.RegionKey,
				PrimaryRegionKey: r.PrimaryRegionKey,
				Door:             d.name,
				PrimaryIPs:       members,
				PeerIPs:          peers,
				OwnNetwork:       own,
				HTTPSPort:        d.httpsPort,
				HTTPPort:         d.httpPort,
				DNSPort:          d.dnsPort,
				SweepStale:       sweep,
				Progress:         func(msg string) { ctrl.LoggerFrom(ctx).Info(msg, "door", d.name) },
			})
			results[d.name] = callErr
			if callErr != nil && !errors.Is(callErr, providers.ErrNoFrontDoor) {
				failed = append(failed, fmt.Errorf("door %s: %w", d.name, callErr))
			}
		}
		if err != nil {
			failed = append(failed, err)
		}
		if r.RouteCronJob != nil {
			if err := r.startRouteJob(ctx, members, newest); err != nil {
				failed = append(failed, err)
			}
		}
	}

	if err := r.writeStatus(ctx, members, newest, results); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "the status ConfigMap was not written; the pass's own result decides the retry")
	}
	return reconcile.Result{}, errors.Join(failed...)
}

// ownNetwork returns this region's node network, the nodeCIDR of this
// region's entry of the network registry. It returns "" and a note saying why
// when the registry is absent (a Sovereign before its hand-over) or
// unreadable, or holds no valid network for this region; the pass then removes
// no member. Read on every pass, so a
// registry written after the start is used from the next one.
func (r *Reconciler) ownNetwork(ctx context.Context) (string, string) {
	var cm corev1.ConfigMap
	if err := r.Live.Get(ctx, types.NamespacedName{Namespace: registryNamespace, Name: registryName}, &cm); err != nil {
		return "", fmt.Sprintf("the network registry %s/%s is not readable: %v", registryNamespace, registryName, err)
	}
	var reg struct {
		Regions []struct {
			Code     string `json:"code"`
			NodeCIDR string `json:"nodeCIDR"`
		} `json:"regions"`
	}
	if err := json.Unmarshal([]byte(cm.Data[registryKey]), &reg); err != nil {
		return "", fmt.Sprintf("the network registry's %s is not JSON: %v", registryKey, err)
	}
	code := regionCode(r.RegionKey)
	for _, entry := range reg.Regions {
		if c := strings.TrimSpace(entry.Code); c == "" || (c != code && c != r.RegionKey) {
			continue
		}
		cidr := strings.TrimSpace(entry.NodeCIDR)
		if _, _, err := net.ParseCIDR(cidr); err != nil {
			return "", fmt.Sprintf("the network registry's node network %q of region %q is not a CIDR", cidr, entry.Code)
		}
		return cidr, ""
	}
	return "", fmt.Sprintf("the network registry holds no region %q", code)
}

// regionCode returns the region code of a canonical region key
// "<provider>-<code>-<building block>-<environment type>" (hw-me-east-215-a-rtz-prod
// gives me-east-215-a); a key of another shape is returned as it is.
func regionCode(key string) string {
	parts := strings.Split(strings.TrimSpace(key), "-")
	if len(parts) < 4 {
		return strings.TrimSpace(key)
	}
	return strings.Join(parts[1:len(parts)-2], "-")
}

// readCredentials reads one credential key per file of dir, trimmed. Names
// that start with a dot (the bookkeeping entries of a mounted Secret) and
// directories are skipped. Errors never hold a value.
func readCredentials(dir string) (map[string]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read the credentials directory: %w", err)
	}
	creds := map[string]string{}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".") {
			continue
		}
		path := filepath.Join(dir, e.Name())
		info, err := os.Stat(path)
		if err != nil {
			return nil, fmt.Errorf("read credential %s: %w", e.Name(), err)
		}
		if info.IsDir() {
			continue
		}
		b, err := os.ReadFile(filepath.Clean(path))
		if err != nil {
			return nil, fmt.Errorf("read credential %s: %w", e.Name(), err)
		}
		creds[e.Name()] = strings.TrimSpace(string(b))
	}
	if len(creds) == 0 {
		return nil, fmt.Errorf("the credentials directory %s holds no credential", dir)
	}
	return creds, nil
}

// startRouteJob creates one Job from the route CronJob for this member set.
// The Job name is derived from the members and the newest node version, so a
// retried reconcile of the same observation finds its Job and creates none.
func (r *Reconciler) startRouteJob(ctx context.Context, members []string, newest string) error {
	var cj batchv1.CronJob
	if err := r.Live.Get(ctx, *r.RouteCronJob, &cj); err != nil {
		return fmt.Errorf("read the route CronJob %s: %w", r.RouteCronJob, err)
	}
	sum := sha256.Sum256([]byte(strings.Join(members, ",") + "|" + newest))
	annotations := maps.Clone(cj.Spec.JobTemplate.Annotations)
	if annotations == nil {
		annotations = map[string]string{}
	}
	annotations["cronjob.kubernetes.io/instantiate"] = "manual"
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:            cj.Name + "-" + hex.EncodeToString(sum[:])[:8],
			Namespace:       cj.Namespace,
			Labels:          maps.Clone(cj.Spec.JobTemplate.Labels),
			Annotations:     annotations,
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(&cj, batchv1.SchemeGroupVersion.WithKind("CronJob"))},
		},
		Spec: *cj.Spec.JobTemplate.Spec.DeepCopy(),
	}
	if err := r.Client.Create(ctx, job, client.FieldOwner(fieldOwner)); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("create the route Job %s/%s: %w", job.Namespace, job.Name, err)
	}
	return nil
}

// writeStatus writes one key per door to the status ConfigMap. It reads the
// ConfigMap first: the member times of the last status carry over.
func (r *Reconciler) writeStatus(ctx context.Context, members []string, newest string, results map[string]error) error {
	key := types.NamespacedName{Namespace: r.Namespace, Name: statusName}
	var cm corev1.ConfigMap
	err := r.Live.Get(ctx, key, &cm)
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("write the status ConfigMap %s: %w", key, err)
	}
	found := err == nil
	at := r.Now().UTC().Format(time.RFC3339)
	data := map[string]string{}
	for _, d := range doors {
		s := doorStatus{
			Members:            members,
			MemberSince:        memberSince(cm.Data[d.name], members, results[d.name], at),
			ObservedGeneration: newest,
			ReconciledAt:       at,
		}
		if err := results[d.name]; err != nil {
			s.Error = err.Error()
		}
		b, err := json.Marshal(s)
		if err != nil {
			return err
		}
		data[d.name] = string(b)
	}
	if found {
		if cm.Data == nil {
			cm.Data = map[string]string{}
		}
		maps.Copy(cm.Data, data)
		err = r.Client.Update(ctx, &cm, client.FieldOwner(fieldOwner))
	} else {
		cm = corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name,
				Labels: map[string]string{"app.kubernetes.io/managed-by": fieldOwner}},
			Data: data,
		}
		err = r.Client.Create(ctx, &cm, client.FieldOwner(fieldOwner))
	}
	if err != nil {
		return fmt.Errorf("write the status ConfigMap %s: %w", key, err)
	}
	return nil
}

// memberSince returns, for each member, when the door first held it. A member
// the previous status of the door already dates keeps that time. Any other
// member is dated at, but only when the door call succeeded: a failed call,
// or a door with no load balancer, holds no new member. A previous status that
// is absent or does not decode dates nothing.
func memberSince(previous string, members []string, doorErr error, at string) map[string]string {
	var prev doorStatus
	if previous != "" {
		if err := json.Unmarshal([]byte(previous), &prev); err != nil {
			prev = doorStatus{}
		}
	}
	since := map[string]string{}
	for _, m := range members {
		switch t, ok := prev.MemberSince[m]; {
		case ok && t != "":
			since[m] = t
		case doorErr == nil:
			since[m] = at
		}
	}
	return since
}
