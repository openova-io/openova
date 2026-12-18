package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/lifecycle"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// fakeDoors records every call and answers with the error set for its door.
type fakeDoors struct {
	calls []providers.FrontDoorInput
	errs  map[string]error
}

func (f *fakeDoors) ReconcileFrontDoor(_ context.Context, in providers.FrontDoorInput) (int, error) {
	f.calls = append(f.calls, in)
	return len(in.PrimaryIPs), f.errs[in.Door]
}

var testNow = time.Date(2026, 12, 11, 8, 30, 0, 0, time.FixedZone("muscat", 4*3600))

const testNamespace = "kube-system"

func node(name, rv string, lbls map[string]string, addrs ...corev1.NodeAddress) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name, ResourceVersion: rv, Labels: lbls},
		Status:     corev1.NodeStatus{Addresses: addrs},
	}
}

func internal(ip string) corev1.NodeAddress {
	return corev1.NodeAddress{Type: corev1.NodeInternalIP, Address: ip}
}

func external(ip string) corev1.NodeAddress {
	return corev1.NodeAddress{Type: corev1.NodeExternalIP, Address: ip}
}

var gw = map[string]string{"role": "gateway"}

// writeCreds makes a credentials directory laid out as a mounted Secret: each
// key a link into a dated directory reached through ..data.
func writeCreds(t *testing.T, values map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	dated := filepath.Join(dir, "..2026_12_11_08_30_00.000000001")
	if err := os.Mkdir(dated, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Base(dated), filepath.Join(dir, "..data")); err != nil {
		t.Fatal(err)
	}
	for k, v := range values {
		if err := os.WriteFile(filepath.Join(dated, k), []byte(v), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join("..data", k), filepath.Join(dir, k)); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

var testCreds = map[string]string{
	"access_key":       "ak-1\n",
	"secret_key":       " sk-1 ",
	"project_id":       "proj-1",
	"region":           "region-a",
	"cloud_api_domain": "cloud.example.test\n",
}

func newReconciler(t *testing.T, selector string, objs ...client.Object) (*Reconciler, *fakeDoors, client.Client) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).WithReturnManagedFields().Build()
	sel, err := labels.Parse(selector)
	if err != nil {
		t.Fatal(err)
	}
	doors := &fakeDoors{errs: map[string]error{}}
	return &Reconciler{
		Client:           c,
		Nodes:            c,
		Live:             c,
		Doors:            doors,
		Selector:         sel,
		CredentialsDir:   writeCreds(t, testCreds),
		InsecureTLS:      "true",
		SovereignFQDN:    "t1.example.test",
		CloudRegion:      "region-b",
		DeploymentID:     testDeploymentID,
		RegionKey:        testRegionKey,
		PrimaryRegionKey: testPrimaryRegionKey,
		Namespace:        testNamespace,
		Now:              func() time.Time { return testNow },
	}, doors, c
}

// The deployment id and the region keys of a peer region of a two-region
// Sovereign, as the kit carries them.
const (
	testDeploymentID     = "5b413990-1c2d-4e5f-8a9b-0c1d2e3f4a5b"
	testRegionKey        = "hw-me-east-215-b-rtz-prod"
	testPrimaryRegionKey = "hw-me-east-215-a-rtz-prod"
)

func reconcileOnce(t *testing.T, r *Reconciler) error {
	t.Helper()
	_, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Name: requestName}})
	return err
}

func readStatus(t *testing.T, c client.Client) map[string]doorStatus {
	t.Helper()
	var cm corev1.ConfigMap
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: testNamespace, Name: statusName}, &cm); err != nil {
		t.Fatalf("status ConfigMap: %v", err)
	}
	out := map[string]doorStatus{}
	for _, k := range []string{"gateway", "console"} {
		raw, ok := cm.Data[k]
		if !ok {
			t.Fatalf("status key %s missing; data %v", k, cm.Data)
		}
		var s doorStatus
		dec := json.NewDecoder(strings.NewReader(raw))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&s); err != nil {
			t.Fatalf("status key %s %q: %v", k, raw, err)
		}
		out[k] = s
	}
	return out
}

// managers reads obj again and lists the field managers the API server
// recorded for it.
func managers(t *testing.T, c client.Client, obj client.Object) []string {
	t.Helper()
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(obj), obj); err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, f := range obj.GetManagedFields() {
		out = append(out, f.Manager)
	}
	return out
}

// calledMembers returns the PrimaryIPs of each call, by door.
func calledMembers(d *fakeDoors) map[string][]string {
	out := map[string][]string{}
	for _, c := range d.calls {
		out[c.Door] = c.PrimaryIPs
	}
	return out
}

// With SweepPeerRegionMembers on, each door is converged to exactly this
// region's member nodes: the peers list is empty, never nil, and no node
// network is passed.
func TestReconcileConvergesBothDoorsToTheMemberNodes(t *testing.T) {
	r, doors, c := newReconciler(t, "role=gateway",
		node("n1", "95", gw, internal("10.0.0.3"), external("203.0.113.9")),
		node("n2", "1000", gw, internal(" 10.0.0.2 "), internal(""), internal("10.0.0.3")),
		node("n3", "5000", map[string]string{"role": "worker"}, internal("10.0.0.9")),
		registry(t, map[string]string{"me-east-215-b": "10.0.1.0/24"}),
	)
	r.SweepPeerRegionMembers = true
	if err := reconcileOnce(t, r); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	wantCreds := map[string]string{
		"access_key": "ak-1", "secret_key": "sk-1", "project_id": "proj-1", "region": "region-a",
		"cloud_api_domain": "cloud.example.test", provisioner.CloudAPIInsecureTLSKey: "true",
	}
	want := []providers.FrontDoorInput{
		{Creds: providers.ProviderCreds{Raw: wantCreds}, CloudRegion: "region-b", SovereignFQDN: "t1.example.test",
			DeploymentID: testDeploymentID, RegionKey: testRegionKey, PrimaryRegionKey: testPrimaryRegionKey,
			Door: "gateway", PrimaryIPs: []string{"10.0.0.2", "10.0.0.3"}, PeerIPs: []string{}, HTTPSPort: 443, HTTPPort: 80, DNSPort: 53, SweepStale: true},
		{Creds: providers.ProviderCreds{Raw: wantCreds}, CloudRegion: "region-b", SovereignFQDN: "t1.example.test",
			DeploymentID: testDeploymentID, RegionKey: testRegionKey, PrimaryRegionKey: testPrimaryRegionKey,
			Door: "console", PrimaryIPs: []string{"10.0.0.2", "10.0.0.3"}, PeerIPs: []string{}, HTTPSPort: 8443, HTTPPort: 8080, SweepStale: true},
	}
	if len(doors.calls) != len(want) {
		t.Fatalf("calls = %d, want %d: %+v", len(doors.calls), len(want), doors.calls)
	}
	for i, got := range doors.calls {
		if got.Progress == nil {
			t.Errorf("call %d has no progress sink", i)
		}
		got.Progress = nil
		// reflect.DeepEqual tells a nil slice from an empty one; the check
		// is spelled out so its message names the rule.
		if got.PeerIPs == nil || len(got.PeerIPs) != 0 {
			t.Errorf("call %d PeerIPs = %#v, want an empty list (never nil) so the pools end with exactly this region's member nodes", i, got.PeerIPs)
		}
		if !reflect.DeepEqual(got, want[i]) {
			t.Errorf("call %d\n got %+v\nwant %+v", i, got, want[i])
		}
	}
	at := "2026-12-11T04:30:00Z"
	wantStatus := doorStatus{
		Members:            []string{"10.0.0.2", "10.0.0.3"},
		MemberSince:        map[string]string{"10.0.0.2": at, "10.0.0.3": at},
		ObservedGeneration: "1000",
		ReconciledAt:       at,
	}
	for door, s := range readStatus(t, c) {
		if !reflect.DeepEqual(s, wantStatus) {
			t.Errorf("status %s = %+v, want %+v", door, s, wantStatus)
		}
	}
}

// registry is the network registry the parent writes into every region, with
// one region entry per code.
func registry(t *testing.T, nodeCIDRs map[string]string) *corev1.ConfigMap {
	t.Helper()
	type region struct {
		Code     string `json:"code"`
		NodeCIDR string `json:"nodeCIDR"`
		PodCIDR  string `json:"podCIDR"`
	}
	var doc struct {
		PodSupernet string   `json:"podSupernet"`
		Regions     []region `json:"regions"`
	}
	doc.PodSupernet = "10.128.0.0/9"
	for code, cidr := range nodeCIDRs {
		doc.Regions = append(doc.Regions, region{Code: code, NodeCIDR: cidr, PodCIDR: "10.200.0.0/16"})
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: registryNamespace, Name: registryName},
		Data:       map[string]string{registryKey: string(raw), "NETWORK_REGISTRY_REVISION": "r1"},
	}
}

// The names the controller reads are the names the parent writes.
func TestRegistryNamesAreTheWritersNames(t *testing.T) {
	if registryNamespace != lifecycle.NetworkRegistryNamespace || registryName != lifecycle.NetworkRegistryName || registryKey != lifecycle.NetworkRegistryKey {
		t.Fatalf("the controller reads %s/%s key %s; the parent writes %s/%s key %s", registryNamespace, registryName, registryKey,
			lifecycle.NetworkRegistryNamespace, lifecycle.NetworkRegistryName, lifecycle.NetworkRegistryKey)
	}
}

// By default (make before break) the controller owns this region's members
// only: it passes no peers list (nil) and this region's node network from
// the network registry, so the adapter leaves every other region's member.
// Without a registry, or with no valid entry for this region (absent, empty
// or not a CIDR), it cannot tell its own stale member from another region's:
// the pass only adds this region's members and removes none (SweepStale
// false); it never falls back to a sweep.
func TestDefaultLeavesOtherRegionsMembers(t *testing.T) {
	bad := registry(t, nil)
	bad.Data[registryKey] = "{not json"
	for _, tc := range []struct {
		name     string
		registry *corev1.ConfigMap
		want     string
	}{
		{"this region's node network", registry(t, map[string]string{"me-east-215-a": "10.0.0.0/24", "me-east-215-b": "10.0.1.0/24"}), "10.0.1.0/24"},
		{"no registry before the hand-over", nil, ""},
		{"no entry for this region", registry(t, map[string]string{"me-east-215-a": "10.0.0.0/24"}), ""},
		{"an entry that is not a CIDR", registry(t, map[string]string{"me-east-215-b": "10.0.1.0"}), ""},
		{"an empty node network", registry(t, map[string]string{"me-east-215-b": ""}), ""},
		{"a registry that is not JSON", bad, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			objs := []client.Object{node("n1", "1", gw, internal("10.0.1.5"))}
			if tc.registry != nil {
				objs = append(objs, tc.registry)
			}
			r, doors, _ := newReconciler(t, "role=gateway", objs...)
			if err := reconcileOnce(t, r); err != nil {
				t.Fatalf("reconcile: %v", err)
			}
			if len(doors.calls) != 2 {
				t.Fatalf("calls = %d, want 2", len(doors.calls))
			}
			for _, got := range doors.calls {
				if got.PeerIPs != nil {
					t.Errorf("door %s PeerIPs = %#v, want nil: by default the other regions' members are left", got.Door, got.PeerIPs)
				}
				if got.OwnNetwork != tc.want {
					t.Errorf("door %s OwnNetwork = %q, want %q", got.Door, got.OwnNetwork, tc.want)
				}
				if want := tc.want != ""; got.SweepStale != want {
					t.Errorf("door %s SweepStale = %v, want %v: a stale member inside this region's node network is removed, and without that network no member is removed", got.Door, got.SweepStale, want)
				}
			}
		})
	}
}

func TestRegionCode(t *testing.T) {
	for key, want := range map[string]string{
		"hw-me-east-215-a-rtz-prod": "me-east-215-a",
		"hz-fsn-rtz-prod":           "fsn",
		" hw-x-rtz-prod ":           "x",
		"fsn":                       "fsn",
	} {
		if got := regionCode(key); got != want {
			t.Errorf("regionCode(%q) = %q, want %q", key, got, want)
		}
	}
}

func TestEmptySelectorMakesEveryNodeAMember(t *testing.T) {
	r, doors, _ := newReconciler(t, "",
		node("n1", "1", gw, internal("10.0.0.1")),
		node("n2", "2", nil, internal("10.0.0.2")),
	)
	if err := reconcileOnce(t, r); err != nil {
		t.Fatal(err)
	}
	want := map[string][]string{"gateway": {"10.0.0.1", "10.0.0.2"}, "console": {"10.0.0.1", "10.0.0.2"}}
	if got := calledMembers(doors); !reflect.DeepEqual(got, want) {
		t.Fatalf("members = %v, want %v", got, want)
	}
}

// TestMembersFollowNodeEvents walks add, address change and delete through
// the predicate and the reconcile, as the manager would.
func TestMembersFollowNodeEvents(t *testing.T) {
	ctx := context.Background()
	n1 := node("n1", "", gw, internal("10.0.0.1"))
	r, doors, c := newReconciler(t, "role=gateway", n1)
	pred := r.memberChange()
	step := func(name string, passed bool, want []string) {
		t.Helper()
		if !passed {
			t.Fatalf("%s: the predicate dropped the event", name)
		}
		doors.calls = nil
		if err := reconcileOnce(t, r); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		wantCalls := map[string][]string{"gateway": want, "console": want}
		if got := calledMembers(doors); !reflect.DeepEqual(got, wantCalls) {
			t.Fatalf("%s: members = %v, want %v", name, got, wantCalls)
		}
		for door, s := range readStatus(t, c) {
			if !reflect.DeepEqual(s.Members, want) || s.Error != "" {
				t.Fatalf("%s: status %s = %+v, want members %v and no error", name, door, s, want)
			}
		}
	}
	step("start", pred.Create(event.CreateEvent{Object: n1}), []string{"10.0.0.1"})

	n2 := node("n2", "", gw, internal("10.0.0.2"))
	if err := c.Create(ctx, n2); err != nil {
		t.Fatal(err)
	}
	step("add", pred.Create(event.CreateEvent{Object: n2}), []string{"10.0.0.1", "10.0.0.2"})

	old := n2.DeepCopy()
	n2.Status.Addresses = []corev1.NodeAddress{internal("10.0.0.7")}
	if err := c.Status().Update(ctx, n2); err != nil {
		t.Fatal(err)
	}
	step("address change", pred.Update(event.UpdateEvent{ObjectOld: old, ObjectNew: n2}), []string{"10.0.0.1", "10.0.0.7"})

	if err := c.Delete(ctx, n1); err != nil {
		t.Fatal(err)
	}
	step("delete", pred.Delete(event.DeleteEvent{Object: n1}), []string{"10.0.0.7"})

	old = n2.DeepCopy()
	n2.Labels = map[string]string{"role": "worker"}
	if err := c.Update(ctx, n2); err != nil {
		t.Fatal(err)
	}
	if !pred.Update(event.UpdateEvent{ObjectOld: old, ObjectNew: n2}) {
		t.Fatal("leaving the selector: the predicate dropped the event")
	}
	doors.calls = nil
	if err := reconcileOnce(t, r); err != nil {
		t.Fatal(err)
	}
	if len(doors.calls) != 0 {
		t.Fatalf("no member left: the doors were called %+v", doors.calls)
	}
}

func TestPredicatePassesOnlyMemberChanges(t *testing.T) {
	sel, err := labels.Parse("role=gateway")
	if err != nil {
		t.Fatal(err)
	}
	pred := (&Reconciler{Selector: sel}).memberChange()
	member := node("a", "1", gw, internal("10.0.0.1"))
	other := node("b", "1", map[string]string{"role": "worker"}, internal("10.0.0.2"))
	with := func(n *corev1.Node, edit func(*corev1.Node)) *corev1.Node {
		c := n.DeepCopy()
		edit(c)
		return c
	}
	cases := []struct {
		name string
		got  bool
		want bool
	}{
		{"create member", pred.Create(event.CreateEvent{Object: member}), true},
		{"create other", pred.Create(event.CreateEvent{Object: other}), false},
		{"delete member", pred.Delete(event.DeleteEvent{Object: member}), true},
		{"delete other", pred.Delete(event.DeleteEvent{Object: other}), false},
		{"member address change", pred.Update(event.UpdateEvent{ObjectOld: member, ObjectNew: with(member, func(n *corev1.Node) {
			n.Status.Addresses = []corev1.NodeAddress{internal("10.0.0.5")}
		})}), true},
		{"member address added", pred.Update(event.UpdateEvent{ObjectOld: member, ObjectNew: with(member, func(n *corev1.Node) {
			n.Status.Addresses = append(n.Status.Addresses, internal("10.0.1.1"))
		})}), true},
		{"member addresses reordered", pred.Update(event.UpdateEvent{ObjectOld: with(member, func(n *corev1.Node) {
			n.Status.Addresses = []corev1.NodeAddress{internal("10.0.0.1"), internal("10.0.0.4")}
		}), ObjectNew: with(member, func(n *corev1.Node) {
			n.Status.Addresses = []corev1.NodeAddress{internal("10.0.0.4"), internal("10.0.0.1")}
		})}), false},
		{"member external address change", pred.Update(event.UpdateEvent{ObjectOld: member, ObjectNew: with(member, func(n *corev1.Node) {
			n.Status.Addresses = append(n.Status.Addresses, external("203.0.113.1"))
		})}), false},
		{"member condition change", pred.Update(event.UpdateEvent{ObjectOld: member, ObjectNew: with(member, func(n *corev1.Node) {
			n.ResourceVersion = "2"
			n.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionFalse}}
		})}), false},
		{"node joins the selector", pred.Update(event.UpdateEvent{ObjectOld: other, ObjectNew: with(other, func(n *corev1.Node) {
			n.Labels = gw
		})}), true},
		{"node leaves the selector", pred.Update(event.UpdateEvent{ObjectOld: member, ObjectNew: with(member, func(n *corev1.Node) {
			n.Labels = nil
		})}), true},
		{"other address change", pred.Update(event.UpdateEvent{ObjectOld: other, ObjectNew: with(other, func(n *corev1.Node) {
			n.Status.Addresses = []corev1.NodeAddress{internal("10.0.0.6")}
		})}), false},
		{"generic", pred.Generic(event.GenericEvent{Object: member}), false},
	}
	for _, tc := range cases {
		if tc.got != tc.want {
			t.Errorf("%s: passed = %v, want %v", tc.name, tc.got, tc.want)
		}
	}
}

func TestNoMemberNodeCallsNoDoor(t *testing.T) {
	r, doors, c := newReconciler(t, "role=gateway",
		node("n1", "7", map[string]string{"role": "worker"}, internal("10.0.0.1")),
		node("n2", "8", gw, external("203.0.113.2")),
	)
	if err := reconcileOnce(t, r); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if len(doors.calls) != 0 {
		t.Fatalf("doors called with no member: %+v", doors.calls)
	}
	var cm corev1.ConfigMap
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: testNamespace, Name: statusName}, &cm); err != nil {
		t.Fatal(err)
	}
	for door, s := range readStatus(t, c) {
		if !strings.HasPrefix(cm.Data[door], `{"members":[],"memberSince":{},`) {
			t.Errorf("status %s = %s, want empty members and member times, not null", door, cm.Data[door])
		}
		if s.Error != "no member node has an internal address; the doors were not called" || s.ObservedGeneration != "8" {
			t.Errorf("status %s = %+v", door, s)
		}
	}
}

func TestDoorErrors(t *testing.T) {
	absent := fmt.Errorf("load balancer t1-gateway: %w", providers.ErrNoFrontDoor)
	broken := errors.New("pool call failed: 500")
	cases := []struct {
		name      string
		errs      map[string]error
		wantRetry bool
	}{
		{"absent load balancer is not retried", map[string]error{"gateway": absent}, false},
		{"failed call is retried", map[string]error{"console": broken}, true},
		{"both", map[string]error{"gateway": absent, "console": broken}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r, doors, c := newReconciler(t, "", node("n1", "3", nil, internal("10.0.0.1")))
			doors.errs = tc.errs
			err := reconcileOnce(t, r)
			if (err != nil) != tc.wantRetry {
				t.Fatalf("reconcile error = %v, want retry %v", err, tc.wantRetry)
			}
			if len(doors.calls) != 2 {
				t.Fatalf("calls = %d, want both doors called", len(doors.calls))
			}
			for door, s := range readStatus(t, c) {
				want := ""
				if e := tc.errs[door]; e != nil {
					want = e.Error()
				}
				if s.Error != want {
					t.Errorf("status %s error = %q, want %q", door, s.Error, want)
				}
			}
		})
	}
}

// A status ConfigMap that cannot be written neither fails the pass nor queues
// it again; the pass's own result decides the retry.
func TestFailedStatusWriteNeitherFailsThePassNorLoops(t *testing.T) {
	broken := errors.New("pool call failed: 500")
	for _, tc := range []struct {
		name      string
		doorErrs  map[string]error
		wantRetry bool
	}{
		{"doors converged: no retry", map[string]error{}, false},
		{"a door failed: the pass's own failure is retried", map[string]error{"console": broken}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, doors, c := newReconciler(t, "", node("n1", "3", nil, internal("10.0.0.1")))
			doors.errs = tc.doorErrs
			writes := 0
			refuse := func(obj client.Object) error {
				if _, ok := obj.(*corev1.ConfigMap); ok {
					writes++
					return errors.New("the API server refused the write")
				}
				return nil
			}
			r.Client = interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
				Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					if err := refuse(obj); err != nil {
						return err
					}
					return cl.Create(ctx, obj, opts...)
				},
				Update: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					if err := refuse(obj); err != nil {
						return err
					}
					return cl.Update(ctx, obj, opts...)
				},
			})
			res, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Name: requestName}})
			if writes == 0 {
				t.Fatal("the pass never tried to write the status ConfigMap, so its failure was not exercised")
			}
			if len(doors.calls) != 2 {
				t.Fatalf("calls = %d, want both doors called before the status write", len(doors.calls))
			}
			if !reflect.DeepEqual(res, reconcile.Result{}) {
				t.Errorf("result = %+v, want the zero result: a failed status write must not queue the pass again", res)
			}
			if (err != nil) != tc.wantRetry {
				t.Fatalf("reconcile error = %v, want an error only when the pass itself failed (%v)", err, tc.wantRetry)
			}
			if err != nil && strings.Contains(err.Error(), "refused the write") {
				t.Errorf("reconcile error %q carries the status write's failure", err)
			}
		})
	}
}

func TestUnreadableCredentialsCallNoDoor(t *testing.T) {
	r, doors, c := newReconciler(t, "", node("n1", "3", nil, internal("10.0.0.1")))
	r.CredentialsDir = filepath.Join(t.TempDir(), "absent")
	if err := reconcileOnce(t, r); err == nil {
		t.Fatal("reconcile succeeded without a credential")
	}
	if len(doors.calls) != 0 {
		t.Fatalf("doors called without a credential: %+v", doors.calls)
	}
	for door, s := range readStatus(t, c) {
		if !strings.HasPrefix(s.Error, "read the credentials directory: ") {
			t.Errorf("status %s error = %q", door, s.Error)
		}
	}
}

func TestStatusKeepsOtherKeysAndReplacesDoors(t *testing.T) {
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace, Name: statusName},
		Data:       map[string]string{"gateway": `{"members":["10.9.9.9"]}`, "note": "kept"},
	}
	r, _, c := newReconciler(t, "", node("n1", "3", nil, internal("10.0.0.1")), cm)
	if err := reconcileOnce(t, r); err != nil {
		t.Fatal(err)
	}
	var got corev1.ConfigMap
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(cm), &got); err != nil {
		t.Fatal(err)
	}
	if got.Data["note"] != "kept" {
		t.Errorf("key note = %q, want kept", got.Data["note"])
	}
	for door, s := range readStatus(t, c) {
		if !reflect.DeepEqual(s.Members, []string{"10.0.0.1"}) {
			t.Errorf("status %s members = %v", door, s.Members)
		}
	}
}

// TestMemberSinceDatesWhenEachDoorFirstHeldAMember walks reconciles at
// different times: a member keeps the time its door first held it, a failed
// call or a door with no load balancer dates no new member, a member that
// leaves loses its time and is dated again when it comes back, and a previous
// status that does not decode dates every member anew.
func TestMemberSinceDatesWhenEachDoorFirstHeldAMember(t *testing.T) {
	ctx := context.Background()
	r, doors, c := newReconciler(t, "", node("n1", "", nil, internal("10.0.0.1")))
	tick := func(minute int) string {
		now := time.Date(2026, 12, 11, 5, minute, 0, 0, time.UTC)
		r.Now = func() time.Time { return now }
		return now.Format(time.RFC3339)
	}
	step := func(name string, wantRetry bool, gateway, console map[string]string) {
		t.Helper()
		err := reconcileOnce(t, r)
		if (err != nil) != wantRetry {
			t.Fatalf("%s: reconcile error = %v, want retry %v", name, err, wantRetry)
		}
		got := readStatus(t, c)
		for door, want := range map[string]map[string]string{"gateway": gateway, "console": console} {
			if !reflect.DeepEqual(got[door].MemberSince, want) {
				t.Errorf("%s: %s memberSince = %v, want %v", name, door, got[door].MemberSince, want)
			}
		}
	}

	t1 := tick(1)
	step("first pass", false, map[string]string{"10.0.0.1": t1}, map[string]string{"10.0.0.1": t1})

	tick(2)
	step("a pass with no change keeps the times", false, map[string]string{"10.0.0.1": t1}, map[string]string{"10.0.0.1": t1})

	if err := c.Create(ctx, node("n2", "", nil, internal("10.0.0.2"))); err != nil {
		t.Fatal(err)
	}
	doors.errs = map[string]error{"console": errors.New("pool call failed: 500")}
	t3 := tick(3)
	step("a failed console dates no new member", true,
		map[string]string{"10.0.0.1": t1, "10.0.0.2": t3}, map[string]string{"10.0.0.1": t1})

	doors.errs = map[string]error{"console": fmt.Errorf("load balancer t1-console: %w", providers.ErrNoFrontDoor)}
	tick(4)
	step("a console with no load balancer dates no new member", false,
		map[string]string{"10.0.0.1": t1, "10.0.0.2": t3}, map[string]string{"10.0.0.1": t1})

	doors.errs = map[string]error{}
	t5 := tick(5)
	step("the console holds the new member", false,
		map[string]string{"10.0.0.1": t1, "10.0.0.2": t3}, map[string]string{"10.0.0.1": t1, "10.0.0.2": t5})

	n1 := &corev1.Node{}
	if err := c.Get(ctx, types.NamespacedName{Name: "n1"}, n1); err != nil {
		t.Fatal(err)
	}
	if err := c.Delete(ctx, n1); err != nil {
		t.Fatal(err)
	}
	tick(6)
	step("a deleted member loses its time", false, map[string]string{"10.0.0.2": t3}, map[string]string{"10.0.0.2": t5})

	if err := c.Create(ctx, node("n1", "", nil, internal("10.0.0.1"))); err != nil {
		t.Fatal(err)
	}
	t7 := tick(7)
	step("a member that comes back is dated again", false,
		map[string]string{"10.0.0.1": t7, "10.0.0.2": t3}, map[string]string{"10.0.0.1": t7, "10.0.0.2": t5})

	var cm corev1.ConfigMap
	if err := c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: statusName}, &cm); err != nil {
		t.Fatal(err)
	}
	cm.Data["gateway"] = "not json"
	if err := c.Update(ctx, &cm); err != nil {
		t.Fatal(err)
	}
	t8 := tick(8)
	step("an unreadable previous status dates every member anew", false,
		map[string]string{"10.0.0.1": t8, "10.0.0.2": t8}, map[string]string{"10.0.0.1": t7, "10.0.0.2": t5})
}

// TestMemberSince covers the cases of the helper the reconciles above do not
// reach: an empty previous time, and a failed door with no previous status.
func TestMemberSince(t *testing.T) {
	failed := errors.New("pool call failed: 500")
	cases := []struct {
		name     string
		previous string
		members  []string
		doorErr  error
		want     map[string]string
	}{
		{"no previous status", "", []string{"10.0.0.1"}, nil, map[string]string{"10.0.0.1": "T"}},
		{"no previous status, failed door", "", []string{"10.0.0.1"}, failed, map[string]string{}},
		{"an empty previous time is dated anew", `{"memberSince":{"10.0.0.1":""}}`, []string{"10.0.0.1"}, nil, map[string]string{"10.0.0.1": "T"}},
		{"an empty previous time, failed door", `{"memberSince":{"10.0.0.1":""}}`, []string{"10.0.0.1"}, failed, map[string]string{}},
		{"a previous time is kept on a failed door", `{"memberSince":{"10.0.0.1":"P"}}`, []string{"10.0.0.1"}, failed, map[string]string{"10.0.0.1": "P"}},
		{"a previous status without times", `{"members":["10.0.0.1"]}`, []string{"10.0.0.1"}, nil, map[string]string{"10.0.0.1": "T"}},
		{"no member", `{"memberSince":{"10.0.0.1":"P"}}`, []string{}, nil, map[string]string{}},
	}
	for _, tc := range cases {
		if got := memberSince(tc.previous, tc.members, tc.doorErr, "T"); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: memberSince = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func routeCronJob() *batchv1.CronJob {
	return &batchv1.CronJob{
		ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace, Name: "route-reconciler", UID: "cj-uid"},
		Spec: batchv1.CronJobSpec{
			Schedule: "@yearly",
			JobTemplate: batchv1.JobTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "routes"}, Annotations: map[string]string{"note": "x"}},
				Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
					RestartPolicy: corev1.RestartPolicyNever,
					Containers:    []corev1.Container{{Name: "routes", Image: "registry.example.test/routes@sha256:abc"}},
				}}},
			},
		},
	}
}

func TestRouteJobFollowsTheMemberSet(t *testing.T) {
	ctx := context.Background()
	cj := routeCronJob()
	r, _, c := newReconciler(t, "", node("n1", "3", nil, internal("10.0.0.1")), cj)
	r.RouteCronJob = &types.NamespacedName{Namespace: testNamespace, Name: cj.Name}
	jobs := func() []batchv1.Job {
		t.Helper()
		var l batchv1.JobList
		if err := c.List(ctx, &l, client.InNamespace(testNamespace)); err != nil {
			t.Fatal(err)
		}
		return l.Items
	}
	if err := reconcileOnce(t, r); err != nil {
		t.Fatal(err)
	}
	if err := reconcileOnce(t, r); err != nil {
		t.Fatal(err)
	}
	got := jobs()
	if len(got) != 1 {
		t.Fatalf("jobs after two reconciles of one observation = %d, want 1", len(got))
	}
	job := got[0]
	if !strings.HasPrefix(job.Name, "route-reconciler-") || len(job.Name) != len("route-reconciler-")+8 {
		t.Errorf("job name = %q", job.Name)
	}
	if job.Annotations["cronjob.kubernetes.io/instantiate"] != "manual" || job.Annotations["note"] != "x" || job.Labels["app"] != "routes" {
		t.Errorf("job metadata = %v %v", job.Labels, job.Annotations)
	}
	refs := job.OwnerReferences
	if len(refs) != 1 || refs[0].Kind != "CronJob" || refs[0].Name != cj.Name || refs[0].UID != "cj-uid" || refs[0].Controller == nil || !*refs[0].Controller {
		t.Errorf("owner references = %+v", refs)
	}
	if !reflect.DeepEqual(job.Spec.Template.Spec.Containers, cj.Spec.JobTemplate.Spec.Template.Spec.Containers) {
		t.Errorf("job containers = %+v", job.Spec.Template.Spec.Containers)
	}
	status := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace, Name: statusName}}
	own := []string{"cloud-controller"}
	if m := managers(t, c, &job); !reflect.DeepEqual(m, own) {
		t.Errorf("job field managers = %v, want %v", m, own)
	}
	if m := managers(t, c, status); !reflect.DeepEqual(m, own) {
		t.Errorf("status field managers after its create = %v, want %v", m, own)
	}
	if err := c.Create(ctx, node("n2", "", nil, internal("10.0.0.2"))); err != nil {
		t.Fatal(err)
	}
	if err := reconcileOnce(t, r); err != nil {
		t.Fatal(err)
	}
	if n := len(jobs()); n != 2 {
		t.Fatalf("jobs after a new member = %d, want 2", n)
	}
	if m := managers(t, c, status); !reflect.DeepEqual(m, own) {
		t.Errorf("status field managers after its update = %v, want %v", m, own)
	}
}

func TestMissingRouteCronJobIsRetried(t *testing.T) {
	r, doors, c := newReconciler(t, "", node("n1", "3", nil, internal("10.0.0.1")))
	r.RouteCronJob = &types.NamespacedName{Namespace: testNamespace, Name: "absent"}
	err := reconcileOnce(t, r)
	if err == nil || !strings.Contains(err.Error(), "read the route CronJob kube-system/absent") {
		t.Fatalf("reconcile error = %v", err)
	}
	if len(doors.calls) != 2 {
		t.Fatalf("calls = %d, want the doors reconciled before the Job", len(doors.calls))
	}
	for door, s := range readStatus(t, c) {
		if s.Error != "" {
			t.Errorf("status %s error = %q, want the door's own result", door, s.Error)
		}
	}
}

func TestReadCredentials(t *testing.T) {
	dir := writeCreds(t, map[string]string{"access_key": " ak\n", "region": "r1"})
	if err := os.WriteFile(filepath.Join(dir, ".hidden"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0o750); err != nil {
		t.Fatal(err)
	}
	got, err := readCredentials(dir)
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]string{"access_key": "ak", "region": "r1"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("credentials = %v, want %v", got, want)
	}
	if _, err := readCredentials(t.TempDir()); err == nil || !strings.Contains(err.Error(), "holds no credential") {
		t.Fatalf("empty directory: error = %v", err)
	}
	broken := t.TempDir()
	if err := os.Symlink("absent", filepath.Join(broken, "access_key")); err != nil {
		t.Fatal(err)
	}
	if _, err := readCredentials(broken); err == nil || !strings.Contains(err.Error(), "read credential access_key") {
		t.Fatalf("dangling link: error = %v", err)
	}
}

func TestNewerVersion(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		{"1000", "95", true},
		{"95", "1000", false},
		{"7", "7", false},
		{"abc", "ab", true},
		{"ab", "abc", false},
		{"b1", "a1", true},
	}
	for _, tc := range cases {
		if got := newerVersion(tc.a, tc.b); got != tc.want {
			t.Errorf("newerVersion(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
	}
}
