package controller

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"maps"
	"math/big"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/log"

	accessv1 "github.com/openova-io/openova/core/controllers/access/api/v1alpha1"
	"github.com/openova-io/openova/core/controllers/access/internal/broker"
	"github.com/openova-io/openova/core/controllers/access/internal/events"
	"github.com/openova-io/openova/core/controllers/access/internal/kinds"
)

var (
	sessKey = types.NamespacedName{Namespace: "acme", Name: "s-1"}
	podKey  = types.NamespacedName{Namespace: "guacamole", Name: "access-5b0f6f0e-6f1e-4c58-9d0c-0d6b1f1f3a11"} // access-<session UID>
	// proxyCA stands for the public certificate of the exec proxy's own authority.
	proxyCA = sync.OnceValue(func() []byte {
		key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "ca.k8s-ws-proxy.catalyst-system"}, NotBefore: t0.Add(-time.Hour),
			NotAfter: t0.Add(24 * time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
		der, _ := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
		return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	})
	gvs  = map[string]schema.GroupVersion{"CiliumNetworkPolicy": {Group: "cilium.io", Version: "v2"}, "SecretProviderClass": {Group: "secrets-store.csi.x-k8s.io", Version: "v1"}}
	all3 = []string{"CiliumNetworkPolicy", "SecretProviderClass", "Pod"}
)

// sessRig records the kinds created and deleted, in order; it can refuse a
// create (failCreate) or hide a stored object from the reader (hideGet).
type sessRig struct {
	c                   client.WithWatch
	r                   *SessionReconciler
	now                 time.Time
	creates, deletes    []string
	failCreate, hideGet string
	ev                  *sender // session_closed (ACC-107)
}

func kindOf(o client.Object) string {
	switch x := o.(type) {
	case *unstructured.Unstructured:
		return x.GetKind()
	case *corev1.Pod:
		return "Pod"
	}
	return "Other"
}

func newSessRig(t *testing.T, objs ...client.Object) *sessRig {
	t.Helper()
	s := testScheme(t)
	for kind, gv := range gvs {
		s.AddKnownTypeWithName(gv.WithKind(kind), &unstructured.Unstructured{})
		s.AddKnownTypeWithName(gv.WithKind(kind+"List"), &unstructured.UnstructuredList{})
	}
	g := &sessRig{now: t0, ev: &sender{}}
	g.c = fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).
		WithStatusSubresource(&accessv1.AccessSession{}, &accessv1.AccessGrant{}, &accessv1.AccessTarget{}).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.CreateOption) error {
				if kindOf(o) == g.failCreate {
					return errors.New("refused")
				}
				g.creates = append(g.creates, kindOf(o))
				return c.Create(ctx, o, opts...)
			},
			Delete: func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.DeleteOption) error {
				kind := kindOf(o)
				if do := (&client.DeleteOptions{}).ApplyOptions(opts); do.GracePeriodSeconds != nil && *do.GracePeriodSeconds == 0 {
					kind += " at once"
				}
				g.deletes = append(g.deletes, kind)
				return c.Delete(ctx, o, opts...)
			},
		}).Build()
	reader := interceptor.NewClient(g.c, interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, o client.Object, opts ...client.GetOption) error {
		if kindOf(o) == g.hideGet {
			return apierrors.NewNotFound(schema.GroupResource{}, key.Name)
		}
		return c.Get(ctx, key, o, opts...)
	}})
	ca := filepath.Join(t.TempDir(), "ca.crt") // the mount of the proxy's authority
	if err := os.WriteFile(ca, proxyCA(), 0o600); err != nil {
		t.Fatal(err)
	}
	g.r = &SessionReconciler{Client: g.c, Reader: reader, Signals: broker.NewSignals(), TTL: 30 * 24 * time.Hour, Now: func() time.Time { return g.now }, ProxyCAFile: ca,
		Events: g.ev, Source: "access-controller/t1.omani.works/region-a",
		Env: kinds.Env{AccessNamespace: "guacamole", ProxyHost: "k8s-ws-proxy.catalyst-system.svc.cluster.local", ProxyPort: 8443, RecordingLimit: resource.MustParse("2Gi"),
			Images: map[string]string{"guacd": "r/guacd@sha256:aa", "agent": "r/agent@sha256:bb"}, Ingest: "http://access-controller.guacamole.svc.cluster.local:8081"}}
	return g
}

func (g *sessRig) reconcile(t *testing.T) ctrl.Result {
	t.Helper()
	res, err := g.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: sessKey})
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	return res
}

func (g *sessRig) session(t *testing.T) *accessv1.AccessSession {
	t.Helper()
	var s accessv1.AccessSession
	if err := g.c.Get(context.Background(), sessKey, &s); err != nil {
		t.Fatal(err)
	}
	return &s
}

// exists lists which of the session's three objects the cluster holds.
func (g *sessRig) exists() []string {
	out := []string{}
	for _, kind := range all3 {
		var o client.Object = &corev1.Pod{}
		if kind != "Pod" {
			u := &unstructured.Unstructured{}
			u.SetGroupVersionKind(gvs[kind].WithKind(kind))
			o = u
		}
		if g.c.Get(context.Background(), podKey, o) == nil {
			out = append(out, kind)
		}
	}
	return out
}

// objects: the target and the host pod (Ready or not), an Active grant, a session.
func objects(targetReady, podReady bool) (*accessv1.AccessTarget, *accessv1.AccessGrant, *corev1.Pod, *accessv1.AccessSession) {
	t := target(true, 1, "1h")
	t.Status.Conditions = []metav1.Condition{{Type: accessv1.ConditionReady, Status: map[bool]metav1.ConditionStatus{true: "True", false: "False"}[targetReady]}}
	g := grant("g", t0.Add(-time.Minute), t0.Add(45*time.Minute), approver)
	g.Status.Phase = accessv1.PhaseActive
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "api-7d9f", Namespace: "acme", Labels: map[string]string{"app": "api"}},
		Spec:   corev1.PodSpec{Containers: []corev1.Container{{Name: "main"}}},
		Status: corev1.PodStatus{Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: map[bool]corev1.ConditionStatus{true: "True", false: "False"}[podReady]}}}}
	s := &accessv1.AccessSession{ObjectMeta: metav1.ObjectMeta{Name: "s-1", Namespace: "acme", UID: "5b0f6f0e-6f1e-4c58-9d0c-0d6b1f1f3a11"},
		Spec: accessv1.AccessSessionSpec{TargetRef: accessv1.LocalRef{Name: "shell"}, GrantRef: &accessv1.LocalRef{Name: "g"},
			Subject: accessv1.Subject{Email: subject}, NotAfter: metav1.NewTime(t0.Add(30 * time.Minute))}}
	return t, g, pod, s
}

// TestSessionStart_EveryCombination: the conditions of a start, each held or
// not, the target's and the grant's existence, the kind's own and the proxy's
// authority among them. Only the cell where all hold records the pod the
// session enters and creates the policy, the mount class and the pod, in that
// order; every other cell records and creates nothing and ends the session
// with start-failed, refused with a sentence: for a cell of one condition
// unheld, that condition's own.
func TestSessionStart_EveryCombination(t *testing.T) {
	names := []string{"target Ready", "grant named", "grant Active", "grant's target", "grant's subject", "grant's account", "within the grant", "host pod Ready",
		"target exists", "grant exists", "kind known", "target valid", "proxy authority mounted"}
	whys := []string{"the target is not Ready", "the session names no grant", "the grant is Suspended, not Active",
		"the grant names another target, subject or account", "the grant names another target, subject or account", "the grant names another target, subject or account",
		"the session outlasts the grant", "no Ready pod matches the target", "the target shell does not exist", "the grant g does not exist",
		"kind telnet is unknown or its target is not valid", "kind pod is unknown or its target is not valid",
		"the exec proxy's authority: its file is not mounted or holds no certificate"}
	all, singles := 1<<len(names)-1, []int{}
	for i := range names {
		singles = append(singles, 1<<i)
	}
	for cell := range all + 1 {
		on := func(i int) bool { return cell&(1<<i) != 0 }
		tg, g, pod, s := objects(on(0), on(7))
		for i, unset := range []func(){1: func() { s.Spec.GrantRef = nil }, 2: func() { g.Status.Phase = accessv1.PhaseSuspended }, 3: func() { g.Spec.TargetRef.Name = "other" },
			4: func() { g.Spec.Subject.Email = "someone.else@example.org" }, 5: func() { g.Spec.Account = "ro" }, 6: func() { s.Spec.NotAfter = metav1.NewTime(g.Spec.Window.NotAfter.Add(time.Minute)) },
			8: func() { tg.Name = "gone" }, 9: func() { g.Name = "gone" }, 10: func() { tg.Spec.Kind = "telnet" }, 11: func() { tg.Spec.Pod = nil }} {
			if unset != nil && !on(i) {
				unset()
			}
		}
		rig := newSessRig(t, tg, g, pod, s)
		if !on(12) {
			rig.r.ProxyCAFile += ".absent"
		}
		logged := []string{}
		ctx := log.IntoContext(context.Background(), funcr.New(func(_, args string) { logged = append(logged, args) }, funcr.Options{}))
		if _, err := rig.r.Reconcile(ctx, ctrl.Request{NamespacedName: sessKey}); err != nil {
			t.Fatalf("cell %013b: %v", cell, err)
		}
		got, want := rig.session(t).Status, accessv1.AccessSessionStatus{Phase: accessv1.PhaseClosing, EndReason: accessv1.EndStartFailed}
		created, why := []string{}, "\"why\"=\""
		if cell == all {
			want, created, why = accessv1.AccessSessionStatus{Phase: accessv1.PhaseStarting, TargetPod: &accessv1.TargetPod{Name: "api-7d9f", Container: "main"}}, all3, ""
		} else if i := slices.Index(singles, all&^cell); i >= 0 { // one condition unheld
			why += whys[i] + "\""
		}
		refused := slices.ContainsFunc(logged, func(l string) bool {
			return strings.Contains(l, "the session cannot start") && strings.Contains(l, why)
		})
		if got.Phase != want.Phase || got.EndReason != want.EndReason || !reflect.DeepEqual(got.TargetPod, want.TargetPod) || !slices.Equal(rig.creates, created) || refused != (why != "") {
			t.Errorf("cell %013b of %v: phase %q, reason %q, target pod %v, created %v, logged %v; want %q, %q, %v, %v, %s", cell, names, got.Phase, got.EndReason,
				got.TargetPod, rig.creates, logged, want.Phase, want.EndReason, want.TargetPod, created, why)
		}
	}
}

// TestSessionStart_RetryEntersTheRecordedPod: the pod a session enters is
// recorded before its first object. A start that stored the policy and the
// mount class and failed before the pod builds the pod, on its retry, for the
// recorded pod, though a newer Ready pod appeared since: the mount class and
// the pod name one pod. When the recorded pod is no longer Ready the retry
// ends the session start-failed, and its objects go.
func TestSessionStart_RetryEntersTheRecordedPod(t *testing.T) {
	ctx, recorded := context.Background(), accessv1.TargetPod{Name: "api-7d9f", Container: "main"}
	for _, gone := range []bool{false, true} {
		tg, g, pod, s := objects(true, true)
		rig := newSessRig(t, tg, g, pod, s)
		rig.failCreate = "Pod"
		if _, err := rig.r.Reconcile(ctx, ctrl.Request{NamespacedName: sessKey}); err == nil || !slices.Equal(rig.exists(), all3[:2]) {
			t.Fatalf("the first pass: %v, holds %v", err, rig.exists())
		}
		if tp := rig.session(t).Status.TargetPod; tp == nil || *tp != recorded {
			t.Fatalf("the first pass recorded %v", tp)
		}
		rig.failCreate = ""
		newer := pod.DeepCopy()
		newer.Name, newer.ResourceVersion, newer.CreationTimestamp = "api-8e0a", "", metav1.NewTime(t0)
		if err := rig.c.Create(ctx, newer); err != nil {
			t.Fatal(err)
		}
		if gone {
			rig.update(t, &corev1.Pod{}, types.NamespacedName{Namespace: "acme", Name: "api-7d9f"}, func(o client.Object) {
				o.(*corev1.Pod).Status.Conditions[0].Status = corev1.ConditionFalse
			})
		}
		rig.reconcile(t)
		st := rig.session(t).Status
		if gone {
			rig.reconcile(t)
			if st.Phase != accessv1.PhaseClosing || st.EndReason != accessv1.EndStartFailed || len(rig.exists()) != 0 {
				t.Fatalf("the recorded pod is not Ready: phase %q, reason %q, then holds %v", st.Phase, st.EndReason, rig.exists())
			}
			continue
		}
		var sp corev1.Pod
		class := &unstructured.Unstructured{}
		class.SetGroupVersionKind(gvs["SecretProviderClass"].WithKind("SecretProviderClass"))
		_ = rig.c.Get(ctx, podKey, &sp)
		_ = rig.c.Get(ctx, podKey, class)
		objects, _, _ := unstructured.NestedString(class.Object, "spec", "parameters", "objects")
		var cfg kinds.Config
		_ = json.Unmarshal([]byte(sp.Annotations[kinds.AnnotationConfig]), &cfg)
		if st.Phase != accessv1.PhaseStarting || cfg.Params["pod"] != recorded.Name || !strings.Contains(objects, ":acme:api-7d9f:main") || *st.TargetPod != recorded {
			t.Fatalf("the retry: phase %q, the pod enters %q, the mount class asks for %s", st.Phase, cfg.Params["pod"], objects)
		}
	}
}

// TestSessionActive_StartedAtOnce: status.startedAt is the instant the session
// became Active, written once: a later pass, a repeated ready report and the
// end keep it.
func TestSessionActive_StartedAtOnce(t *testing.T) {
	rig := started(t)
	if rig.session(t).Status.StartedAt != nil {
		t.Fatal("a Starting session has a start time")
	}
	ready := func() {
		rig.r.Signals.Post(rig.session(t), func(s *broker.Signal) { s.Ready, s.CredentialID = true, "1a:2b" })
	}
	rig.now = t0.Add(time.Minute)
	ready()
	for i, step := range []struct {
		act   func()
		phase string
	}{
		{func() {}, accessv1.PhaseActive},
		{func() { rig.now = t0.Add(5 * time.Minute) }, accessv1.PhaseActive},
		{ready, accessv1.PhaseActive},
		{func() {
			rig.r.Signals.Post(rig.session(t), func(s *broker.Signal) { s.Closed, s.Reason = true, "user" })
		}, accessv1.PhaseClosing},
	} {
		step.act()
		rig.reconcile(t)
		if s := rig.session(t).Status; s.Phase != step.phase || s.StartedAt == nil || !s.StartedAt.Time.Equal(t0.Add(time.Minute)) {
			t.Fatalf("step %d: phase %q, startedAt %v; want %q, %v", i, s.Phase, s.StartedAt, step.phase, t0.Add(time.Minute))
		}
	}
}

// TestSessionStart_PolicyBeforeMountClassBeforePod: an object is created only
// once the one before it is stored; a refused or not yet stored policy holds
// back the mount class and the pod.
func TestSessionStart_PolicyBeforeMountClassBeforePod(t *testing.T) {
	for _, c := range []struct {
		name, failCreate, hideGet string
		created                   []string
	}{
		{"the policy is refused", "CiliumNetworkPolicy", "", nil},
		{"the policy is not stored yet", "", "CiliumNetworkPolicy", all3[:1]},
		{"the mount class is refused", "SecretProviderClass", "", all3[:1]},
		{"the mount class is not stored yet", "", "SecretProviderClass", all3[:2]},
	} {
		tg, g, pod, s := objects(true, true)
		rig := newSessRig(t, tg, g, pod, s)
		rig.failCreate, rig.hideGet = c.failCreate, c.hideGet
		_, err := rig.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: sessKey})
		if err == nil || !slices.Equal(rig.creates, c.created) || slices.Contains(rig.exists(), "Pod") || rig.session(t).Status.Phase != "" {
			t.Errorf("%s: error %v, created %v, holds %v, phase %q", c.name, err, rig.creates, rig.exists(), rig.session(t).Status.Phase)
		}
		rig.failCreate, rig.hideGet = "", ""
		rig.reconcile(t)
		if !slices.Equal(rig.exists(), all3) || rig.session(t).Status.Phase != accessv1.PhaseStarting {
			t.Errorf("%s, then repaired: holds %v, phase %q", c.name, rig.exists(), rig.session(t).Status.Phase)
		}
	}
}

// started is a rig with a Starting session whose pod runs at 10.0.0.7.
func started(t *testing.T) *sessRig {
	t.Helper()
	tg, g, pod, s := objects(true, true)
	rig := newSessRig(t, tg, g, pod, s)
	rig.reconcile(t)
	rig.update(t, &corev1.Pod{}, podKey, func(o client.Object) {
		p := o.(*corev1.Pod)
		p.Status.Phase, p.Status.PodIP = corev1.PodRunning, "10.0.0.7"
	})
	rig.reconcile(t)
	rig.creates = nil
	return rig
}

// update changes the object at key and its status.
func (g *sessRig) update(t *testing.T, o client.Object, key types.NamespacedName, change func(client.Object)) {
	t.Helper()
	ctx := context.Background()
	for _, status := range []bool{false, true} { // the object, then its status; an object it deleted is done
		if err := g.c.Get(ctx, key, o); apierrors.IsNotFound(err) {
			return
		}
		change(o)
		var err error
		if status {
			err = g.c.Status().Update(ctx, o)
		} else {
			err = g.c.Update(ctx, o)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
}

// rereads are the ends the target and the grant, read again at each
// reconcile, decide: the target deleted, break-glass withdrawn from it while
// a session without a grant runs, the grant no longer naming the target.
func rereads(t *testing.T) map[string]func(*sessRig) {
	return map[string]func(*sessRig){
		accessv1.EndTargetDeleted: func(g *sessRig) { _ = g.c.Delete(context.Background(), target(true, 1, "1h")) },
		accessv1.EndBreakGlassWithdrawn: func(g *sessRig) {
			g.update(t, &accessv1.AccessSession{}, sessKey, func(o client.Object) {
				s := o.(*accessv1.AccessSession)
				s.Spec.GrantRef, s.Spec.BreakGlass = nil, &accessv1.BreakGlass{Reason: "the database is down"}
			})
			g.update(t, &accessv1.AccessTarget{}, types.NamespacedName{Namespace: "acme", Name: "shell"}, func(o client.Object) {
				no := false
				o.(*accessv1.AccessTarget).Spec.Policy.BreakGlass.Allowed = &no
			})
		},
		accessv1.EndNotInGrant: func(g *sessRig) {
			g.update(t, &accessv1.AccessGrant{}, types.NamespacedName{Namespace: "acme", Name: "g"}, func(o client.Object) { o.(*accessv1.AccessGrant).Spec.TargetRef.Name = "db" })
		},
	}
}

// TestSessionEnd_Conditions: each end condition of a running session puts it
// in Closing with its reason; the agent's ready makes it Active.
func TestSessionEnd_Conditions(t *testing.T) {
	re := rereads(t)
	ctx, grantKey := context.Background(), types.NamespacedName{Namespace: "acme", Name: "g"}
	grantPhase := func(phase string) func(*sessRig) {
		return func(g *sessRig) {
			g.update(t, &accessv1.AccessGrant{}, grantKey, func(o client.Object) { o.(*accessv1.AccessGrant).Status.Phase = phase })
		}
	}
	report := func(fill func(*broker.Signal)) func(*sessRig) {
		return func(g *sessRig) { g.r.Signals.Post(g.session(t), fill) }
	}
	for _, c := range []struct {
		name          string
		act           func(*sessRig)
		phase, reason string
	}{
		{"nothing", func(*sessRig) {}, accessv1.PhaseStarting, ""},
		{"the agent is ready", report(func(s *broker.Signal) { s.Ready, s.CredentialID = true, "1a:2b" }), accessv1.PhaseActive, ""},
		{"the agent closed", report(func(s *broker.Signal) { s.Closed, s.Reason = true, "user" }), accessv1.PhaseClosing, "user"},
		{"notAfter passed", func(g *sessRig) { g.now = t0.Add(30 * time.Minute) }, accessv1.PhaseClosing, "expired"},
		{"the grant was suspended", grantPhase(accessv1.PhaseSuspended), accessv1.PhaseClosing, "grant-suspended"},
		{"the grant expired", grantPhase(accessv1.PhaseExpired), accessv1.PhaseClosing, "expired"},
		{"the grant was deleted", func(g *sessRig) {
			_ = g.c.Delete(ctx, &accessv1.AccessGrant{ObjectMeta: metav1.ObjectMeta{Name: "g", Namespace: "acme"}})
		}, accessv1.PhaseClosing, "grant-deleted"},
		{"the pod failed", func(g *sessRig) {
			g.update(t, &corev1.Pod{}, podKey, func(o client.Object) { o.(*corev1.Pod).Status.Phase = corev1.PodFailed })
		}, accessv1.PhaseClosing, "pod-failed"},
		{"the pod is gone", func(g *sessRig) {
			_ = g.c.Delete(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: podKey.Name, Namespace: podKey.Namespace}})
		}, accessv1.PhaseClosing, "pod-failed"},
		{"the target was deleted", re[accessv1.EndTargetDeleted], accessv1.PhaseClosing, "target-deleted"},
		{"break-glass withdrawn from the target of a session without a grant", re[accessv1.EndBreakGlassWithdrawn], accessv1.PhaseClosing, "break-glass-withdrawn"},
		{"the grant no longer names the target", re[accessv1.EndNotInGrant], accessv1.PhaseClosing, "not-in-grant"},
	} {
		rig := started(t)
		c.act(rig)
		rig.reconcile(t)
		s := rig.session(t).Status
		if s.Phase != c.phase || s.EndReason != c.reason || s.PodIP != "10.0.0.7" || (c.phase == accessv1.PhaseActive) != (s.CredentialID == "1a:2b") {
			t.Errorf("%s: phase %q, reason %q, podIP %q, credential %q; want %q, %q", c.name, s.Phase, s.EndReason, s.PodIP, s.CredentialID, c.phase, c.reason)
		}
	}
}

// TestSessionClose_PodFirstPolicyLast: a deleted session removes its pod
// first; while the pod still ends nothing else is removed; after 20 seconds
// the pod is deleted at once; once it is gone the mount class goes, then the
// policy, and the session is released.
func TestSessionClose_PodFirstPolicyLast(t *testing.T) {
	ctx := context.Background()
	rig := started(t)
	rig.update(t, &corev1.Pod{}, podKey, func(o client.Object) { o.SetFinalizers([]string{"test/hold"}) }) // the pod ends when the test says so
	if err := rig.c.Delete(ctx, rig.session(t)); err != nil {
		t.Fatal(err)
	}
	rig.deletes = nil
	rig.reconcile(t)
	if s := rig.session(t).Status; s.Phase != accessv1.PhaseClosing || s.EndReason != accessv1.EndOperator {
		t.Fatalf("a deleted session is %q, %q", s.Phase, s.EndReason)
	}
	res := rig.reconcile(t)
	rig.now = rig.now.Add(10 * time.Second)
	rig.reconcile(t)
	if !slices.Equal(rig.deletes, []string{"Pod"}) || res.RequeueAfter != closeWait || len(rig.exists()) != 3 {
		t.Fatalf("while the pod ends: deleted %v, holds %v, requeue %v", rig.deletes, rig.exists(), res.RequeueAfter)
	}
	rig.now = rig.now.Add(closeWait)
	rig.reconcile(t)
	rig.update(t, &corev1.Pod{}, podKey, func(o client.Object) { o.SetFinalizers(nil) })
	rig.reconcile(t)
	if !slices.Equal(rig.deletes, []string{"Pod", "Pod at once", "SecretProviderClass", "CiliumNetworkPolicy"}) || len(rig.exists()) != 0 {
		t.Fatalf("after the pod: deleted %v, holds %v", rig.deletes, rig.exists())
	}
	if err := rig.c.Get(ctx, sessKey, &accessv1.AccessSession{}); !apierrors.IsNotFound(err) {
		t.Fatalf("the closed session was not released: %v", err)
	}
}

// TestSessionClose_DeletedHalfway: a session deleted after its policy was
// created and before its mount class leaves nothing behind.
func TestSessionClose_DeletedHalfway(t *testing.T) {
	tg, g, pod, s := objects(true, true)
	rig := newSessRig(t, tg, g, pod, s)
	rig.failCreate = "SecretProviderClass"
	if _, err := rig.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: sessKey}); err == nil || !slices.Equal(rig.exists(), all3[:1]) {
		t.Fatalf("the half start: %v, holds %v", err, rig.exists())
	}
	if err := rig.c.Delete(context.Background(), rig.session(t)); err != nil {
		t.Fatal(err)
	}
	rig.reconcile(t)
	rig.reconcile(t)
	if err := rig.c.Get(context.Background(), sessKey, &accessv1.AccessSession{}); len(rig.exists()) != 0 || !apierrors.IsNotFound(err) {
		t.Fatalf("the deleted session left %v, and is released: %v", rig.exists(), err)
	}
}

// TestSessionClose_FailedAndExpiry: a start-failed session ends Failed; a
// Closed or Failed session is deleted once older than the TTL, not before.
func TestSessionClose_FailedAndExpiry(t *testing.T) {
	tg, g, pod, s := objects(false, true)
	rig := newSessRig(t, tg, g, pod, s)
	rig.reconcile(t)
	res := rig.reconcile(t)
	if s := rig.session(t); s.Status.Phase != accessv1.PhaseFailed || len(s.Finalizers) != 0 || res.RequeueAfter != rig.r.TTL {
		t.Fatalf("a start-failed session: phase %q, finalizers %v, requeue %v", s.Status.Phase, s.Finalizers, res.RequeueAfter)
	}
	if rig.now = t0.Add(29 * 24 * time.Hour); rig.reconcile(t).RequeueAfter != 24*time.Hour {
		t.Fatal("a day before the TTL the session is not kept for a day")
	}
	rig.now = t0.Add(30 * 24 * time.Hour)
	rig.reconcile(t)
	if err := rig.c.Get(context.Background(), sessKey, &accessv1.AccessSession{}); !apierrors.IsNotFound(err) {
		t.Fatalf("a session past the TTL was kept: %v", err)
	}
}

// TestSessionReports_ThroughTheInternalPort: ready and closed reach the status
// only from the session pod's address; 204 once the reconciler wrote them.
func TestSessionReports_ThroughTheInternalPort(t *testing.T) {
	rig := started(t)
	h := &broker.Internal{Reader: rig.c, Signals: rig.r.Signals, Wait: 5 * time.Second}
	post := func(from, route, body string) int {
		req := httptest.NewRequest("POST", "/internal/v1/sessions/"+string(rig.session(t).UID)+"/"+route, strings.NewReader(body))
		req.RemoteAddr = from + ":41000"
		rec, done := httptest.NewRecorder(), make(chan struct{})
		go func() { h.ServeHTTP(rec, req); close(done) }()
		select {
		case <-rig.r.Signals.Wake:
			rig.reconcile(t)
		case <-done:
		}
		<-done
		return rec.Code
	}
	if got := post("10.0.0.8", "ready", `{"credentialID": "1a:2b"}`); got != 403 || rig.session(t).Status.Phase != accessv1.PhaseStarting {
		t.Fatalf("ready from another address: %d, phase %q", got, rig.session(t).Status.Phase)
	}
	if got := post("10.0.0.7", "ready", `{"credentialID": "1a:2b"}`); got != 204 || rig.session(t).Status.Phase != accessv1.PhaseActive {
		t.Fatalf("ready from the pod: %d, phase %q", got, rig.session(t).Status.Phase)
	}
	if got := post("10.0.0.7", "closed", `{"reason": "user"}`); got != 204 || rig.session(t).Status.EndReason != "user" {
		t.Fatalf("closed from the pod: %d, reason %q", got, rig.session(t).Status.EndReason)
	}
}

// TestSessionWatches: a session pod, a grant and a target wake the sessions
// that name them, and nothing else.
func TestSessionWatches(t *testing.T) {
	tg, _, _, s := objects(true, true)
	rig := newSessRig(t, s, &accessv1.AccessSession{ObjectMeta: metav1.ObjectMeta{Name: "s-2", Namespace: "acme"}, Spec: accessv1.AccessSessionSpec{TargetRef: accessv1.LocalRef{Name: "other"}}})
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{kinds.LabelSession: "true"}, Annotations: map[string]string{kinds.AnnotationSession: "acme/s-1"}}}
	if got := sessionOfPod(context.Background(), pod); len(got) != 1 || got[0].NamespacedName != sessKey {
		t.Fatalf("a session pod maps to %v", got)
	}
	if pod.Labels = nil; len(sessionOfPod(context.Background(), pod)) != 0 {
		t.Fatal("a pod without the session label maps to a session")
	}
	byTarget := rig.r.sessionsOf(func(s *accessv1.AccessSession) string { return s.Spec.TargetRef.Name })
	if got := byTarget(context.Background(), tg); len(got) != 1 || got[0].NamespacedName != sessKey {
		t.Fatalf("the target maps to %v", got)
	}
}

// closing reconciles until the session is Closed, Failed or gone; the last read.
func (g *sessRig) closing(t *testing.T) *accessv1.AccessSession {
	var last accessv1.AccessSession
	for range 6 {
		if err := g.c.Get(context.Background(), sessKey, &last); apierrors.IsNotFound(err) {
			last.Status.Phase = accessv1.PhaseClosed // its finalizer went with the Closed write
		}
		if last.Status.Phase == accessv1.PhaseClosed || last.Status.Phase == accessv1.PhaseFailed {
			break
		}
		g.now = g.now.Add(closeWait)
		_, _ = g.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: sessKey})
	}
	return &last
}

// TestSessionClosed_EveryEnding: each cause of an end puts the session in
// Closing; it is Closed (Failed) only once session_closed was acknowledged.
func TestSessionClosed_EveryEnding(t *testing.T) {
	ctx := context.Background()
	report := func(reason string) func(*sessRig) {
		return func(g *sessRig) {
			g.r.Signals.Post(g.session(t), func(s *broker.Signal) { s.Closed, s.Reason = true, reason })
		}
	}
	cases := map[string]func(*sessRig){"user": report("user"), "idle": report("idle"), "credential-expired": report("credential-expired"),
		"recording-failed": report("recording-failed"), "recording-volume-full": report("recording-volume-full"), "review": report("review"),
		"expired": func(g *sessRig) { g.now = t0.Add(30 * time.Minute) },
		"grant-suspended": func(g *sessRig) {
			g.update(t, &accessv1.AccessGrant{}, types.NamespacedName{Namespace: "acme", Name: "g"}, func(o client.Object) {
				o.(*accessv1.AccessGrant).Status.Phase = accessv1.PhaseSuspended
			})
		},
		"grant-deleted": func(g *sessRig) {
			_ = g.c.Delete(ctx, &accessv1.AccessGrant{ObjectMeta: metav1.ObjectMeta{Name: "g", Namespace: "acme"}})
		},
		"pod-failed": func(g *sessRig) {
			g.update(t, &corev1.Pod{}, podKey, func(o client.Object) { o.(*corev1.Pod).Status.Phase = corev1.PodFailed })
		},
		"operator":     func(g *sessRig) { _ = g.c.Delete(ctx, g.session(t)) },
		"start-failed": nil, // the target is not Ready at the start
	}
	maps.Copy(cases, rereads(t))
	if len(cases) != len(accessv1.EndReasons) {
		t.Fatalf("%d cases for %d end reasons", len(cases), len(accessv1.EndReasons))
	}
	for _, reason := range accessv1.EndReasons {
		tg, g, pod, s := objects(cases[reason] != nil, true)
		rig := newSessRig(t, tg, g, pod, s)
		if cause := cases[reason]; cause != nil {
			rig = started(t)
			rig.r.Signals.Post(rig.session(t), func(s *broker.Signal) { s.Ready, s.CredentialID = true, "1a:2b" })
			rig.reconcile(t)
			cause(rig)
		}
		rig.update(t, &accessv1.AccessSession{}, sessKey, func(o client.Object) { o.SetAnnotations(map[string]string{broker.AnnotationOpening: "01JOPEN"}) })
		rig.ev.fail = errors.New("no ack")
		rig.reconcile(t)
		if s := rig.closing(t); s.Status.Phase != accessv1.PhaseClosing || s.Status.EndReason != reason || len(rig.ev.got) != 0 {
			t.Errorf("%s: without the acknowledgement the session is %q, %q, %d sent", reason, s.Status.Phase, s.Status.EndReason, len(rig.ev.got))
		}
		rig.ev.fail = nil
		s = rig.closing(t)
		want, started := map[bool]string{true: accessv1.PhaseFailed, false: accessv1.PhaseClosed}[cases[reason] == nil], map[bool]string{false: "2026-11-20T14:00:00Z"}[cases[reason] == nil]
		data := map[string]string{}
		if len(rig.ev.got) == 1 {
			_ = json.Unmarshal(rig.ev.got[0].Data, &data)
		}
		if s.Status.Phase != want || len(rig.ev.got) != 1 || rig.ev.got[0].Type != "io.openova."+events.SubjectSessionClosed || data["openingID"] != "01JOPEN" ||
			data["sessionUID"] != string(s.UID) || data["session"] != "s-1" || data["namespace"] != "acme" || data["subject"] != subject ||
			data["endReason"] != reason || data["startedAt"] != started || data["endedAt"] != events.Time(s.Status.EndedAt.Time) {
			t.Errorf("%s: %q, sent %d, session_closed %v", reason, s.Status.Phase, len(rig.ev.got), data)
		}
	}
}

// TestSessionClosed_RetrySendsTheSameID: a retry after a failed Closed write,
// by the same leader or by the next one after a restart between the
// acknowledgement and the write, sends the same envelope id (the session's UID
// and reason), so the stream keeps one closing record.
func TestSessionClosed_RetrySendsTheSameID(t *testing.T) {
	for _, restart := range []bool{false, true} {
		rig := started(t)
		rig.r.Signals.Post(rig.session(t), func(s *broker.Signal) { s.Closed, s.Reason = true, "user" })
		rig.reconcile(t)
		rig.r.Client = interceptor.NewClient(rig.c, interceptor.Funcs{SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, o client.Object, opts ...client.SubResourceUpdateOption) error {
			if s, ok := o.(*accessv1.AccessSession); ok && s.Status.Phase == accessv1.PhaseClosed && len(rig.ev.got) < 2 {
				if restart { // the next leader: a reconciler of its own, nothing in memory
					next := *rig.r
					next.Signals, rig.r = broker.NewSignals(), &next
				}
				return errors.New("conflict")
			}
			return c.SubResource(sub).Update(ctx, o, opts...)
		}})
		if s := rig.closing(t); s.Status.Phase != accessv1.PhaseClosed || len(rig.ev.got) != 2 || rig.ev.got[0].ID != rig.ev.got[1].ID ||
			rig.ev.got[0].ID != "5b0f6f0e-6f1e-4c58-9d0c-0d6b1f1f3a11/user" {
			t.Fatalf("restart %v: phase %q, sent %d, ids %v", restart, s.Status.Phase, len(rig.ev.got), rig.ev.got)
		}
	}
}

// TestSessionBreakGlass: without a grant a session starts only where the target
// allows break-glass, and no grant ends it; the broker's tunnel count is written.
func TestSessionBreakGlass(t *testing.T) {
	for _, allowed := range []bool{true, false} {
		tg, _, pod, s := objects(true, true)
		s.Spec.GrantRef, s.Spec.BreakGlass, tg.Spec.Policy.BreakGlass.Allowed = nil, &accessv1.BreakGlass{Reason: "the database is down"}, &allowed
		rig := newSessRig(t, tg, pod, s)
		if rig.reconcile(t); allowed != (rig.session(t).Status.Phase == accessv1.PhaseStarting) || !allowed && rig.session(t).Status.EndReason != accessv1.EndStartFailed {
			t.Fatalf("allowed %v: %+v", allowed, rig.session(t).Status)
		}
		if allowed {
			rig.update(t, &corev1.Pod{}, podKey, func(o client.Object) {
				o.(*corev1.Pod).Status.Phase, o.(*corev1.Pod).Status.PodIP = corev1.PodRunning, "10.0.0.7"
			})
			rig.r.Signals.Post(rig.session(t), func(s *broker.Signal) { s.Ready, s.CredentialID, s.Connections = true, "1a:2b", 2 })
			rig.reconcile(t)
			if rig.reconcile(t); rig.session(t).Status.Phase != accessv1.PhaseActive || rig.session(t).Status.Connections != 2 {
				t.Fatalf("a break-glass session: %+v", rig.session(t).Status)
			}
		}
	}
}
