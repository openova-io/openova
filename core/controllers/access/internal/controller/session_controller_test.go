package controller

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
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
	"k8s.io/apimachinery/pkg/api/meta"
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
	"github.com/openova-io/openova/core/controllers/access/internal/recording"
	"github.com/openova-io/openova/core/controllers/access/internal/recording/recordingtest"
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
	mu                  sync.Mutex // of creates and deletes, which passes side by side write
	c                   client.WithWatch
	r                   *SessionReconciler
	now                 time.Time
	creates, deletes    []string
	failCreate, hideGet string
	ev                  *sender              // session_closed (ACC-107)
	st                  *recordingtest.Store // the recordings (ACC-111)
	signer              *recordingtest.Signer
	tok                 *tokens // the revokes of the tokens of the sessions' pods (ACC-132)
}

// tokens is OpenBao's token store as the controller sees it: logins holds the
// metadata of each token it knows, by accessor; looked and revoked record the
// lookups and the revokes; created holds a token's creation time where it is
// not t0; lookFail leaves a lookup unanswered and fail refuses the revokes.
type tokens struct {
	mu              sync.Mutex
	logins          map[string]map[string]string
	created         map[string]time.Time
	looked, revoked []string
	lookFail, fail  error
}

// login is the metadata a Kubernetes login of role writes on its token, for a
// pod of service account access-session in namespace ns (OpenBao v2.7.2,
// internal/builtin/credential/kubernetes/path_login.go).
func login(role, ns string) map[string]string {
	return map[string]string{"role": role, "service_account_name": SessionServiceAccount, "service_account_namespace": ns,
		"service_account_uid": "0b6f", "service_account_secret_name": ""}
}

func (k *tokens) LookupAccessor(_ context.Context, accessor string) (map[string]string, time.Time, bool, error) {
	if k.lookFail != nil {
		return nil, time.Time{}, false, k.lookFail
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	k.looked = append(k.looked, accessor)
	m, known := k.logins[accessor]
	created, ok := k.created[accessor]
	if !ok {
		created = t0
	}
	return m, created, known, nil
}

func (k *tokens) RevokeAccessor(_ context.Context, accessor string) error {
	if k.fail != nil {
		return k.fail
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	k.revoked = append(k.revoked, accessor)
	return nil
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
	g := &sessRig{now: t0, ev: &sender{}, st: &recordingtest.Store{}, signer: recordingtest.NewSigner(),
		tok: &tokens{logins: map[string]map[string]string{"acc-1": login(kinds.DatabaseRole, podKey.Namespace), "acc-2": login(kinds.DatabaseRole, podKey.Namespace)}}}
	g.st.Now = func() time.Time { return g.now }
	g.c = fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).
		WithStatusSubresource(&accessv1.AccessSession{}, &accessv1.AccessGrant{}, &accessv1.AccessTarget{}).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.CreateOption) error {
				if kindOf(o) == g.failCreate {
					return errors.New("refused")
				}
				g.mu.Lock()
				g.creates = append(g.creates, kindOf(o))
				g.mu.Unlock()
				return c.Create(ctx, o, opts...)
			},
			Delete: func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.DeleteOption) error {
				kind := kindOf(o)
				if do := (&client.DeleteOptions{}).ApplyOptions(opts); do.GracePeriodSeconds != nil && *do.GracePeriodSeconds == 0 {
					kind += " at once"
				}
				g.mu.Lock()
				g.deletes = append(g.deletes, kind)
				g.mu.Unlock()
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
		Store: g.st, Signer: g.signer, KeyVersion: 1, Sovereign: "t1.omani.works", Region: "region-a", Tokens: g.tok, indexing: &sync.WaitGroup{},
		Env: kinds.Env{AccessNamespace: "guacamole", ProxyHost: "k8s-ws-proxy.catalyst-system.svc.cluster.local", ProxyPort: 8443, RecordingLimit: resource.MustParse("2Gi"),
			Images: map[string]string{"guacd": "r/guacd@sha256:aa", "agent": "r/agent@sha256:bb"}, Ingest: "http://access-controller.guacamole.svc.cluster.local:8081"}}
	// An hour between wake-ups: no wake-up timer fires within a test, as the
	// test clock is read without a lock; the tests reconcile by hand.
	g.r.Ingest = &broker.Ingest{Store: g.st, Wake: g.r.Signals.Wake, Every: time.Hour, Now: func() time.Time { return g.now }}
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

// exists lists which of the session's three objects the cluster holds in the
// controller's namespace.
func (g *sessRig) exists() []string { return g.existsAt(podKey) }

// existsAt lists which of the session's three objects the cluster holds at key.
func (g *sessRig) existsAt(key types.NamespacedName) []string {
	out := []string{}
	for _, kind := range all3 {
		var o client.Object = &corev1.Pod{}
		if kind != "Pod" {
			u := &unstructured.Unstructured{}
			u.SetGroupVersionKind(gvs[kind].WithKind(kind))
			o = u
		}
		if g.c.Get(context.Background(), key, o) == nil {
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
	s := &accessv1.AccessSession{ObjectMeta: metav1.ObjectMeta{Name: "s-1", Namespace: "acme", UID: "5b0f6f0e-6f1e-4c58-9d0c-0d6b1f1f3a11", CreationTimestamp: metav1.NewTime(t0)},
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

// TestSessionStart_OnlyTheTargetsRegion (ACC-250): the controller of
// region-a starts a session of a target of no region or of region-a; a
// session of a target of region-b, all else held, ends start-failed with the
// region's sentence and no object of it is made in region-a.
func TestSessionStart_OnlyTheTargetsRegion(t *testing.T) {
	for _, c := range []struct{ region, why string }{{"", ""}, {"region-a", ""}, {"region-b", "the target is in the region region-b, not in this one"}} {
		tg, g, pod, s := objects(true, true)
		tg.Spec.Region = c.region
		rig := newSessRig(t, tg, g, pod, s)
		logged := []string{}
		ctx := log.IntoContext(context.Background(), funcr.New(func(_, args string) { logged = append(logged, args) }, funcr.Options{}))
		if _, err := rig.r.Reconcile(ctx, ctrl.Request{NamespacedName: sessKey}); err != nil {
			t.Fatalf("region %q: %v", c.region, err)
		}
		got, want, created := rig.session(t).Status, accessv1.PhaseStarting, all3
		if c.why != "" {
			want, created = accessv1.PhaseClosing, []string{}
		}
		refused := slices.ContainsFunc(logged, func(l string) bool { return c.why != "" && strings.Contains(l, c.why) })
		if got.Phase != want || !slices.Equal(rig.creates, created) || refused != (c.why != "") || (c.why != "" && got.EndReason != accessv1.EndStartFailed) {
			t.Errorf("target of region %q: phase %q, reason %q, created %v, logged %v; want %q, created %v, why %q", c.region, got.Phase, got.EndReason, rig.creates, logged, want, created, c.why)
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

// started is a rig with a Starting session whose pod runs at 10.0.0.7, and
// the extra objects.
func started(t *testing.T, extra ...client.Object) *sessRig {
	t.Helper()
	tg, g, pod, s := objects(true, true)
	rig := newSessRig(t, append([]client.Object{tg, g, pod, s}, extra...)...)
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
		{"the sign-in failed before ready", report(func(s *broker.Signal) { s.Closed, s.Reason = true, accessv1.EndSignInFailed }), accessv1.PhaseClosing, "sign-in-failed"},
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
// policy, and the instant of the seal is recorded; the store lists no
// chunk, twice, and the session is released.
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
	if rec := rig.session(t).Status.Recording; !slices.Equal(rig.deletes, []string{"Pod", "Pod at once", "SecretProviderClass", "CiliumNetworkPolicy"}) ||
		len(rig.exists()) != 0 || rec == nil || rec.SealedAt == nil || !rec.SealedAt.Time.Equal(rig.now) {
		t.Fatalf("after the pod: deleted %v, holds %v, recording %+v", rig.deletes, rig.exists(), rec)
	}
	rig.reconcile(t) // the write of the instant of the seal wakes it: the first list, empty
	rig.now = rig.now.Add(sealRetry)
	rig.reconcile(t) // the second empty list: nothing was recorded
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
	rig.reconcile(t) // the first list of the store, empty
	rig.now = rig.now.Add(sealRetry)
	rig.reconcile(t) // the second: nothing was recorded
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
	for range 9 { // a session of which nothing was recorded waits sealRetry for the second list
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

// settle reconciles until the session is Closed, eight times at most, and
// after a pass that asks for a later one lets that time pass.
func (g *sessRig) settle(t *testing.T) {
	t.Helper()
	for range 8 {
		if g.session(t).Status.Phase == accessv1.PhaseClosed {
			return
		}
		res := g.reconcile(t)
		if s := g.session(t).Status; s.Phase == accessv1.PhaseClosing && s.Recording != nil && s.Recording.ManifestSHA256 != "" {
			g.now = g.now.Add(res.RequeueAfter)
		}
	}
}

// TestSessionClosed_EveryEnding: each cause of an end puts the session in
// Closing; it is Closed (Failed) only once session_closed was acknowledged,
// after recording_sealed for a session that started, its digest that of the
// manifest the store holds.
func TestSessionClosed_EveryEnding(t *testing.T) {
	ctx := context.Background()
	report := func(reason string) func(*sessRig) {
		return func(g *sessRig) {
			g.r.Signals.Post(g.session(t), func(s *broker.Signal) { s.Closed, s.Reason = true, reason })
		}
	}
	cases := map[string]func(*sessRig){"user": report("user"), "idle": report("idle"), "credential-expired": report("credential-expired"),
		"recording-failed": report("recording-failed"), "recording-volume-full": report("recording-volume-full"), "review": report("review"),
		"pooler-ended": report("pooler-ended"), "tool-ended": report("tool-ended"), "browser-ended": report("browser-ended"),
		"sign-in-failed": report("sign-in-failed"),
		"expired":        func(g *sessRig) { g.now = t0.Add(30 * time.Minute) },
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
			rig.r.Signals.Post(rig.session(t), func(s *broker.Signal) { s.Ready, s.CredentialID, s.TokenAccessor = true, "1a:2b", "acc-1" })
			rig.reconcile(t)
			if code := rig.put("typescript-0", 1, "$ ls\r\n"); code != 204 {
				t.Fatalf("%s: the chunk: %d", reason, code)
			}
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
		sent, wantSent, data := []string{}, []string{"io.openova." + events.SubjectRecordingSealed, "io.openova." + events.SubjectSessionClosed}, map[string]string{}
		for _, ce := range rig.ev.got {
			sent = append(sent, ce.Type)
			_ = json.Unmarshal(ce.Data, &data) // the last: session_closed
		}
		digest := rig.manifestDigest("platform/2026/11/20/" + sessUID + "/") // the namespace is of no Organization
		if cases[reason] == nil {                                            // never started: nothing recorded, nothing sealed
			wantSent = wantSent[1:]
		}
		if s.Status.Phase != want || !slices.Equal(sent, wantSent) || (digest == "") != (cases[reason] == nil) || data["manifestSHA256"] != digest || data["openingID"] != "01JOPEN" ||
			data["sessionUID"] != string(s.UID) || data["session"] != "s-1" || data["namespace"] != "acme" || data["subject"] != subject ||
			data["endReason"] != reason || data["startedAt"] != started || data["endedAt"] != events.Time(s.Status.EndedAt.Time) {
			t.Errorf("%s: %q, sent %v, the stored manifest %q, session_closed %v", reason, s.Status.Phase, sent, digest, data)
		}
		// ACC-132: every close of a started session revokes the token its pod
		// reported, once: the session's database user goes with it.
		if want := map[bool][]string{true: {"acc-1"}}[cases[reason] != nil]; !slices.Equal(rig.tok.revoked, want) {
			t.Errorf("%s: the close revoked %v; want %v", reason, rig.tok.revoked, want)
		}
		if cases[reason] == nil {
			continue
		}
		// The manifest names what still exists at the seal: a deleted target by
		// its name alone, a deleted grant without its approvals.
		var m recording.Manifest
		if err := json.Unmarshal(rig.st.Versions("platform/2026/11/20/" + sessUID + "/" + recording.ManifestKey)[0].Body, &m); err != nil {
			t.Fatalf("%s: %v", reason, err)
		}
		tgt, grantName, approvals := recording.Target{Name: "shell", Kind: accessv1.KindPod}, "g", 1
		switch reason {
		case accessv1.EndTargetDeleted:
			tgt.Kind = ""
		case "grant-deleted":
			approvals = 0
		case accessv1.EndBreakGlassWithdrawn:
			grantName, approvals = "", 0
		}
		if m.Target != tgt || m.Grant != grantName || len(m.Approvals) != approvals || m.EndReason != reason || m.SessionUID != sessUID {
			t.Errorf("%s: the manifest names %+v, grant %q, approvals %v, reason %q", reason, m.Target, m.Grant, m.Approvals, m.EndReason)
		}
	}
}

// TestSessionClose_RevokesTheToken (ACC-132): the accessor a database session's
// pod reports, with ready or only with closed, is revoked once the pod is gone
// and before the seal, once; a refused revoke, or no OpenBao client to revoke
// it, keeps the session Closing, nothing sealed or sent, until a revoke
// succeeds; a session that reported no accessor revokes nothing.
func TestSessionClose_RevokesTheToken(t *testing.T) {
	cases := []struct {
		name, ready, closed, want string
		refuse, noClient          bool
	}{
		{name: "refused", ready: "acc-1", want: "acc-1", refuse: true},
		{name: "no client", ready: "acc-1", want: "acc-1", noClient: true},
		{name: "reported at the close", closed: "acc-2", want: "acc-2"},
		{name: "none"},
	}
	for _, c := range cases {
		rig := started(t)
		rig.r.Signals.Post(rig.session(t), func(s *broker.Signal) { s.Ready, s.CredentialID, s.TokenAccessor = true, "1a:2b", c.ready })
		rig.reconcile(t)
		if c.refuse {
			rig.tok.fail = errors.New("permission denied")
		}
		if c.noClient {
			rig.r.Tokens = nil
		}
		rig.r.Signals.Post(rig.session(t), func(s *broker.Signal) { s.Closed, s.Reason, s.TokenAccessor = true, "user", c.closed })
		for range 5 {
			_, _ = rig.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: sessKey})
			rig.now = rig.now.Add(closeWait)
		}
		if s := rig.session(t); c.refuse || c.noClient {
			if s.Status.Phase != accessv1.PhaseClosing || len(rig.ev.got) != 0 || (s.Status.Recording != nil && s.Status.Recording.SealedAt != nil) || len(rig.tok.revoked) != 0 {
				t.Errorf("%s: with the token unrevoked the session is %q, %d sent, recording %+v, revoked %v", c.name, s.Status.Phase, len(rig.ev.got), s.Status.Recording, rig.tok.revoked)
			}
			rig.tok.fail, rig.r.Tokens = nil, rig.tok
		}
		s := rig.closing(t)
		want := slices.DeleteFunc([]string{c.want}, func(a string) bool { return a == "" })
		if s.Status.Phase != accessv1.PhaseClosed || !slices.Equal(rig.tok.revoked, want) || meta.IsStatusConditionTrue(s.Status.Conditions, accessv1.ConditionRevoked) != (c.want != "") {
			t.Errorf("%s: %q, revoked %v, conditions %v; want the revokes %v", c.name, s.Status.Phase, rig.tok.revoked, s.Status.Conditions, want)
		}
	}
}

// TestSessionClose_RevokesOnlyItsOwnLogin (ACC-132): the controller keeps and
// revokes an accessor only once OpenBao names its token a login of role
// access-session-db, of service account access-session, in the session pod's
// namespace; any other is looked up once, refused (condition Revoked False,
// AccessorRefused), never revoked, and the session still closes. A lookup
// OpenBao does not answer is tried again, never taken for a refusal.
func TestSessionClose_RevokesOnlyItsOwnLogin(t *testing.T) {
	foreign := map[string]map[string]string{
		"acc-binder": {"role": "access-binder", "service_account_name": "access-controller", "service_account_namespace": podKey.Namespace},
		"acc-ns":     login(kinds.DatabaseRole, "beta"),
		"acc-ssh":    login("access-session", podKey.Namespace),
		"acc-sa":     {"role": kinds.DatabaseRole, "service_account_name": "default", "service_account_namespace": podKey.Namespace},
	}
	cases := []struct {
		name, accessor string
		unanswered     bool
		revoked        []string
	}{
		{name: "another role", accessor: "acc-binder"},
		{name: "the right role, another namespace", accessor: "acc-ns"},
		{name: "the login role of kind ssh", accessor: "acc-ssh"},
		{name: "another service account", accessor: "acc-sa"},
		{name: "unknown to OpenBao", accessor: "acc-none"},
		{name: "its own login", accessor: "acc-1", revoked: []string{"acc-1"}},
		{name: "its own login, the first lookup unanswered", accessor: "acc-2", unanswered: true, revoked: []string{"acc-2"}},
	}
	for _, c := range cases {
		rig := started(t)
		maps.Copy(rig.tok.logins, foreign)
		if c.unanswered {
			rig.tok.lookFail = errors.New("connection refused")
		}
		rig.r.Signals.Post(rig.session(t), func(s *broker.Signal) { s.Ready, s.CredentialID, s.TokenAccessor = true, "1a:2b", c.accessor })
		if _, err := rig.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: sessKey}); (err != nil) != c.unanswered || rig.session(t).Status.TokenAccessor != "" && c.unanswered {
			t.Errorf("%s: an unanswered lookup gives %v, keeps %q", c.name, err, rig.session(t).Status.TokenAccessor)
		}
		rig.tok.lookFail = nil
		rig.reconcile(t)
		rig.r.Signals.Post(rig.session(t), func(s *broker.Signal) { s.Closed, s.Reason, s.TokenAccessor = true, "user", c.accessor })
		s := rig.closing(t)
		cond := meta.FindStatusCondition(s.Status.Conditions, accessv1.ConditionRevoked)
		own := c.revoked != nil
		if s.Status.Phase != accessv1.PhaseClosed || !slices.Equal(rig.tok.revoked, c.revoked) || !slices.Equal(rig.tok.looked, []string{c.accessor}) ||
			(s.Status.TokenAccessor != "") != own || cond == nil || (cond.Status == metav1.ConditionTrue) != own || (!own && cond.Reason != "AccessorRefused") {
			t.Errorf("%s: %q, looked up %v, revoked %v, kept %q, condition %+v; want the revokes %v", c.name, s.Status.Phase, rig.tok.looked, rig.tok.revoked,
				s.Status.TokenAccessor, cond, c.revoked)
		}
	}
}

// logCtx is a context whose logger keeps every line it logs.
func logCtx() (context.Context, *[]string) {
	logged := &[]string{}
	return log.IntoContext(context.Background(), funcr.New(func(_, args string) { *logged = append(*logged, args) }, funcr.Options{})), logged
}

// hasLine says whether a logged line holds part.
func hasLine(logged []string, part string) bool {
	return slices.ContainsFunc(logged, func(l string) bool { return strings.Contains(l, part) })
}

// restart replaces the reconciler by the next leader's: a reconciler of its
// own, nothing in memory, so the agents' reports not answered yet are lost.
func (g *sessRig) restart() {
	o, sig := g.r, broker.NewSignals()
	g.r = &SessionReconciler{Client: o.Client, Reader: o.Reader, Signals: sig, TTL: o.TTL, Now: o.Now, ProxyCAFile: o.ProxyCAFile, Events: o.Events, Source: o.Source,
		Store: o.Store, Signer: o.Signer, KeyVersion: o.KeyVersion, Sovereign: o.Sovereign, Region: o.Region, Tokens: o.Tokens, Frames: o.Frames, indexing: o.indexing, Env: o.Env,
		Ingest: &broker.Ingest{Store: g.st, Wake: sig.Wake, Every: time.Hour, Now: o.Now}}
}

// TestSessionEnd_StoreFailing (ACC-132): the end of a session waits for
// nothing but the cluster. For each way a session ends (the person's end, the
// time up, a withdrawn grant, a withdrawn target, a failing recording), while
// OpenBao cannot look up the accessor the pod reported, the ready still makes
// the session Active and the cause still puts it in Closing with its reason,
// its pod deleted, nothing revoked; once OpenBao answers again the accessor
// is taken and revoked, and the session is Closed.
func TestSessionEnd_StoreFailing(t *testing.T) {
	down := errors.New("connection refused")
	causes := map[string]func(*sessRig){
		"user": func(g *sessRig) {
			g.r.Signals.Post(g.session(t), func(s *broker.Signal) { s.Closed, s.Reason = true, "user" })
		},
		"expired": func(g *sessRig) { g.now = t0.Add(30 * time.Minute) },
		"grant-suspended": func(g *sessRig) {
			g.update(t, &accessv1.AccessGrant{}, types.NamespacedName{Namespace: "acme", Name: "g"}, func(o client.Object) {
				o.(*accessv1.AccessGrant).Status.Phase = accessv1.PhaseSuspended
			})
		},
		"grant-deleted": func(g *sessRig) {
			_ = g.c.Delete(context.Background(), &accessv1.AccessGrant{ObjectMeta: metav1.ObjectMeta{Name: "g", Namespace: "acme"}})
		},
		accessv1.EndTargetDeleted: rereads(t)[accessv1.EndTargetDeleted],
		accessv1.EndRecordingFailed: func(g *sessRig) {
			g.now, g.st.Fail = t0.Add(2*time.Minute), down
			if code := g.put("screen-0", 1, "4.size,1.0,4.1024,3.768;"); code != 503 {
				t.Fatalf("a chunk the store refuses: %d", code)
			}
			_, _ = g.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: sessKey})
			g.now = t0.Add(2*time.Minute + 30*time.Second)
		},
	}
	for reason, cause := range causes {
		rig := started(t, acmeNS())
		rig.tok.lookFail, rig.now = down, t0.Add(time.Minute)
		rig.r.Signals.Post(rig.session(t), func(s *broker.Signal) { s.Ready, s.CredentialID, s.TokenAccessor = true, "1a:2b", "acc-1" })
		if _, err := rig.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: sessKey}); err == nil || rig.session(t).Status.Phase != accessv1.PhaseActive {
			t.Fatalf("%s: with the lookup unanswered the ready gives %v, phase %q; want the error, and Active", reason, err, rig.session(t).Status.Phase)
		}
		cause(rig)
		for range 4 {
			_, _ = rig.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: sessKey})
			rig.now = rig.now.Add(closeWait)
		}
		if s := rig.session(t); s.Status.Phase != accessv1.PhaseClosing || s.Status.EndReason != reason || slices.Contains(rig.exists(), "Pod") ||
			len(rig.tok.revoked) != 0 || s.Status.TokenAccessor != "" {
			t.Errorf("%s: with OpenBao down the session is %q, %q, holds %v, revoked %v, kept %q; want Closing with its reason, the pod gone",
				reason, s.Status.Phase, s.Status.EndReason, rig.exists(), rig.tok.revoked, s.Status.TokenAccessor)
		}
		rig.tok.lookFail, rig.st.Fail = nil, nil
		if s := rig.closing(t); s.Status.Phase != accessv1.PhaseClosed || s.Status.EndReason != reason || !slices.Equal(rig.tok.revoked, []string{"acc-1"}) || s.Status.TokenAccessor != "acc-1" {
			t.Errorf("%s: OpenBao up again: %q, %q, revoked %v, kept %q; want Closed and acc-1 revoked", reason, s.Status.Phase, s.Status.EndReason, rig.tok.revoked, s.Status.TokenAccessor)
		}
	}
}

// TestSessionAccessor_OneSessionSetOnce (ACC-132): one accessor, one session,
// set once. A second, different report of a session that holds an accessor
// is refused and logged, the first kept and revoked; an accessor another
// session of the cluster holds is refused and logged without asking OpenBao;
// an accessor whose token was created before the session's pod is refused
// and logged. A refused accessor is never revoked (Revoked False,
// AccessorRefused), and the session still closes.
func TestSessionAccessor_OneSessionSetOnce(t *testing.T) {
	other := &accessv1.AccessSession{ObjectMeta: metav1.ObjectMeta{Name: "s-2", Namespace: "acme", UID: "7c1d2e3f-0a1b-4c2d-8e3f-4a5b6c7d8e9f", CreationTimestamp: metav1.NewTime(t0)},
		Spec:   accessv1.AccessSessionSpec{TargetRef: accessv1.LocalRef{Name: "shell"}, Subject: accessv1.Subject{Email: subject}, NotAfter: metav1.NewTime(t0.Add(30 * time.Minute))},
		Status: accessv1.AccessSessionStatus{Phase: accessv1.PhaseActive, TokenAccessor: "acc-other"}}
	cases := []struct {
		name, first, then, line string
		early                   bool
		looked, revoked         []string
	}{
		{name: "a second, different report", first: "acc-1", then: "acc-2", line: "a session's accessor is set once", looked: []string{"acc-1"}, revoked: []string{"acc-1"}},
		{name: "the accessor of another session", first: "acc-other", line: "it is the token accessor of another session"},
		{name: "a token created before the pod", first: "acc-1", early: true, line: "its token was created before the session's pod", looked: []string{"acc-1"}},
	}
	for _, c := range cases {
		rig := started(t, other.DeepCopy())
		rig.tok.logins["acc-other"] = login(kinds.DatabaseRole, podKey.Namespace) // a login of the same namespace's account
		if c.early {
			rig.tok.created = map[string]time.Time{"acc-1": t0.Add(-time.Second)}
		}
		ctx, logged := logCtx()
		rig.r.Signals.Post(rig.session(t), func(s *broker.Signal) { s.Ready, s.CredentialID, s.TokenAccessor = true, "1a:2b", c.first })
		if _, err := rig.r.Reconcile(ctx, ctrl.Request{NamespacedName: sessKey}); err != nil {
			t.Fatalf("%s: the ready: %v", c.name, err)
		}
		rig.r.Signals.Post(rig.session(t), func(s *broker.Signal) {
			s.Closed, s.Reason = true, "user"
			if c.then != "" {
				s.TokenAccessor = c.then
			}
		})
		if _, err := rig.r.Reconcile(ctx, ctrl.Request{NamespacedName: sessKey}); err != nil {
			t.Fatalf("%s: the close: %v", c.name, err)
		}
		s := rig.closing(t)
		cond := meta.FindStatusCondition(s.Status.Conditions, accessv1.ConditionRevoked)
		if s.Status.Phase != accessv1.PhaseClosed || !slices.Equal(rig.tok.looked, c.looked) || !slices.Equal(rig.tok.revoked, c.revoked) || !hasLine(*logged, c.line) ||
			cond == nil || (cond.Reason == reasonAccessorRefused) != (c.revoked == nil) {
			t.Errorf("%s: %q, looked up %v, revoked %v, condition %+v, logged %q; want the lookups %v, the revokes %v and a line %q",
				c.name, s.Status.Phase, rig.tok.looked, rig.tok.revoked, cond, *logged, c.looked, c.revoked, c.line)
		}
	}
}

// TestSessionAccessor_RestartWhilePodLives (ACC-132): the agent's report lives
// in the controller's memory, and a restart before the accessor is taken
// loses it; the agent, unanswered, posts its report again for as long as its
// pod lives, so the next leader takes the accessor from the next post and
// revokes it at the close.
func TestSessionAccessor_RestartWhilePodLives(t *testing.T) {
	rig := started(t)
	rig.tok.lookFail = errors.New("connection refused")
	ready := func(s *broker.Signal) { s.Ready, s.CredentialID, s.TokenAccessor = true, "1a:2b", "acc-1" }
	rig.r.Signals.Post(rig.session(t), ready)
	if _, err := rig.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: sessKey}); err == nil {
		t.Fatal("an unanswered lookup gave no error")
	}
	rig.restart()
	rig.tok.lookFail = nil
	rig.reconcile(t)
	if a := rig.session(t).Status.TokenAccessor; a != "" {
		t.Fatalf("the next leader holds %q without a report", a)
	}
	rig.r.Signals.Post(rig.session(t), ready) // the agent's next post
	rig.reconcile(t)
	if a := rig.session(t).Status.TokenAccessor; a != "acc-1" {
		t.Fatalf("after the agent's next post the session holds %q; want acc-1", a)
	}
	rig.r.Signals.Post(rig.session(t), func(s *broker.Signal) { s.Closed, s.Reason = true, "user" })
	rig.reconcile(t)
	if s := rig.closing(t); s.Status.Phase != accessv1.PhaseClosed || !slices.Equal(rig.tok.revoked, []string{"acc-1"}) {
		t.Errorf("%q, revoked %v; want Closed and acc-1 revoked", s.Status.Phase, rig.tok.revoked)
	}
}

// TestSessionClose_NoAccessorTaken (ACC-132): a restart after the pod is gone,
// the accessor not taken yet, loses the report, and nothing asks for it
// again: the session still closes, nothing is looked up or revoked, and the
// controller logs that nothing could be revoked; the login's own end (55
// minutes) bounds the database user.
func TestSessionClose_NoAccessorTaken(t *testing.T) {
	rig := started(t)
	rig.tok.lookFail = errors.New("connection refused")
	rig.r.Signals.Post(rig.session(t), func(s *broker.Signal) { s.Ready, s.CredentialID, s.TokenAccessor = true, "1a:2b", "acc-1" })
	if _, err := rig.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: sessKey}); err == nil {
		t.Fatal("an unanswered lookup gave no error")
	}
	rereads(t)[accessv1.EndTargetDeleted](rig) // a target that can no longer be read may have been of kind database
	for range 4 {
		_, _ = rig.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: sessKey})
		rig.now = rig.now.Add(closeWait)
	}
	if s := rig.session(t); s.Status.Phase != accessv1.PhaseClosing || slices.Contains(rig.exists(), "Pod") {
		t.Fatalf("before the restart: %q, holds %v; want Closing, the pod gone", s.Status.Phase, rig.exists())
	}
	rig.restart()
	rig.tok.lookFail = nil
	ctx, logged := logCtx()
	for range 6 {
		if _, err := rig.r.Reconcile(ctx, ctrl.Request{NamespacedName: sessKey}); err != nil {
			t.Fatal(err)
		}
		if rig.session(t).Status.Phase == accessv1.PhaseClosed {
			break
		}
		rig.now = rig.now.Add(closeWait)
	}
	if s := rig.session(t); s.Status.Phase != accessv1.PhaseClosed || s.Status.EndReason != accessv1.EndTargetDeleted || len(rig.tok.looked) != 0 || len(rig.tok.revoked) != 0 ||
		!hasLine(*logged, "nothing to revoke") {
		t.Errorf("%q, %q, looked up %v, revoked %v, logged %q; want Closed, nothing revoked, and that logged", s.Status.Phase, s.Status.EndReason, rig.tok.looked, rig.tok.revoked, *logged)
	}
}

// TestSessionClose_RevokedWithinCloseWait (ACC-132): the bound is a number. A
// pod that does not end by itself is deleted at once closeWait (20 seconds)
// after the session's end, its deletion wakes the reconciler, and the pass
// that finds it gone revokes the token: with OpenBao up, the session's
// database user is revoked 20 seconds after the end at the latest.
func TestSessionClose_RevokedWithinCloseWait(t *testing.T) {
	if closeWait != 20*time.Second {
		t.Fatalf("closeWait is %v; the runbook states 20 seconds", closeWait)
	}
	rig := started(t)
	rig.r.Signals.Post(rig.session(t), func(s *broker.Signal) { s.Ready, s.CredentialID, s.TokenAccessor = true, "1a:2b", "acc-1" })
	rig.reconcile(t)
	hold := func(names ...string) func(client.Object) { return func(o client.Object) { o.SetFinalizers(names) } }
	rig.update(t, &corev1.Pod{}, podKey, hold("test/hold")) // the pod does not end by itself
	rig.r.Signals.Post(rig.session(t), func(s *broker.Signal) { s.Closed, s.Reason = true, "user" })
	rig.reconcile(t)
	rig.deletes = nil
	s := rig.session(t)
	for range 8 {
		res, err := rig.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: sessKey})
		if err != nil {
			t.Fatal(err)
		}
		if s = rig.session(t); meta.IsStatusConditionTrue(s.Status.Conditions, accessv1.ConditionRevoked) {
			break
		}
		if slices.Contains(rig.deletes, "Pod at once") && slices.Contains(rig.exists(), "Pod") {
			rig.update(t, &corev1.Pod{}, podKey, hold()) // deleted at once: the pod is gone
			continue
		}
		rig.now = rig.now.Add(res.RequeueAfter)
	}
	cond := meta.FindStatusCondition(s.Status.Conditions, accessv1.ConditionRevoked)
	if cond == nil || cond.Status != metav1.ConditionTrue || s.Status.EndedAt == nil || cond.LastTransitionTime.Sub(s.Status.EndedAt.Time) != closeWait ||
		!slices.Equal(rig.tok.revoked, []string{"acc-1"}) || len(rig.deletes) < 2 || !slices.Equal(rig.deletes[:2], []string{"Pod", "Pod at once"}) {
		t.Errorf("ended %v, condition %+v, revoked %v, deletes %v; want acc-1 revoked closeWait after the end, the pod deleted, then deleted at once",
			s.Status.EndedAt, cond, rig.tok.revoked, rig.deletes)
	}
}

// TestSessionClosed_RetrySendsTheSameID: a retry after a failed Closed write,
// by the same leader or by the next one after a restart between the
// acknowledgement and the write, sends the same envelope ids (the session's UID
// and "sealed", the session's UID and reason), so the stream keeps one seal
// and one closing record; the seal done again sends the same digest and
// signature.
func TestSessionClosed_RetrySendsTheSameID(t *testing.T) {
	for _, restart := range []bool{false, true} {
		rig := active(t)
		if code := rig.put("typescript-0", 1, "$ ls\r\n"); code != 204 {
			t.Fatalf("restart %v: the chunk: %d", restart, code)
		}
		rig.r.Signals.Post(rig.session(t), func(s *broker.Signal) { s.Closed, s.Reason = true, "user" })
		rig.reconcile(t)
		rig.r.Client = interceptor.NewClient(rig.c, interceptor.Funcs{SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, o client.Object, opts ...client.SubResourceUpdateOption) error {
			if s, ok := o.(*accessv1.AccessSession); ok && s.Status.Phase == accessv1.PhaseClosed && len(rig.ev.got) < 4 {
				if restart { // the next leader: a reconciler of its own, nothing in memory
					rig.restart()
				}
				return errors.New("conflict")
			}
			return c.SubResource(sub).Update(ctx, o, opts...)
		}})
		s, ids := rig.closing(t), []string{}
		for _, ce := range rig.ev.got {
			ids = append(ids, ce.ID)
		}
		if want := []string{sessUID + "/sealed", sessUID + "/user", sessUID + "/sealed", sessUID + "/user"}; s.Status.Phase != accessv1.PhaseClosed || !slices.Equal(ids, want) ||
			string(rig.ev.got[0].Data) != string(rig.ev.got[2].Data) || string(rig.ev.got[1].Data) != string(rig.ev.got[3].Data) {
			t.Fatalf("restart %v: phase %q, ids %v, want %v", restart, s.Status.Phase, ids, want)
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

const sessUID = "5b0f6f0e-6f1e-4c58-9d0c-0d6b1f1f3a11"

// acmeNS is the namespace of the Organization acme.
func acmeNS() *corev1.Namespace {
	return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "acme", Labels: map[string]string{"openova.io/organization": "acme"}}}
}

// active is a started rig whose agent reported ready at t0+1m.
func active(t *testing.T, extra ...client.Object) *sessRig {
	t.Helper()
	rig := started(t, extra...)
	rig.now = t0.Add(time.Minute)
	rig.r.Signals.Post(rig.session(t), func(s *broker.Signal) { s.Ready, s.CredentialID = true, "1a:2b" })
	rig.reconcile(t)
	return rig
}

// put sends one chunk of a stream from the session pod's address, as its
// agent does; the code of the answer.
func (g *sessRig) put(stream string, seq int, body string) int {
	return g.putVia(g.c, stream, seq, body)
}

// putVia sends the chunk to an internal port that reads the sessions from
// reader, as one on a cache behind the API server does.
func (g *sessRig) putVia(reader client.Reader, stream string, seq int, body string) int {
	h := &broker.Internal{Reader: reader, Signals: g.r.Signals, Wait: time.Second, Ingest: g.r.Ingest}
	sum := sha256.Sum256([]byte(body))
	req := httptest.NewRequest("PUT", fmt.Sprintf("/internal/v1/sessions/%s/streams/%s/chunks/%d", sessUID, stream, seq), strings.NewReader(body))
	req.Header.Set(broker.HeaderDigest, hex.EncodeToString(sum[:]))
	req.RemoteAddr = "10.0.0.7:41000"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Code
}

// manifestDigest is the SHA-256 of the manifest the store holds under prefix,
// empty when it holds none.
func (g *sessRig) manifestDigest(prefix string) string {
	v := g.st.Versions(prefix + recording.ManifestKey)
	if len(v) == 0 {
		return ""
	}
	sum := sha256.Sum256(v[0].Body)
	return hex.EncodeToString(sum[:])
}

// healthy is the session's condition RecordingHealthy, empty when it has none.
func (g *sessRig) healthy(t *testing.T) metav1.Condition {
	if c := meta.FindStatusCondition(g.session(t).Status.Conditions, accessv1.ConditionRecordingHealthy); c != nil {
		return *c
	}
	return metav1.Condition{}
}

// chainOf is a stream's chain value after its chunks, computed here as the
// format says: SHA-256 of the label, the session's UID and the stream, then
// for each chunk SHA-256 of the value before and the chunk's SHA-256.
func chainOf(stream string, chunks ...string) string {
	c := sha256.Sum256([]byte("openova-access-recording-v1\n" + sessUID + "\n" + stream))
	for _, b := range chunks {
		d := sha256.Sum256([]byte(b))
		c = sha256.Sum256(append(c[:], d[:]...))
	}
	return hex.EncodeToString(c[:])
}

// streamOf is a stream as its recorder states it once these chunks were taken.
func streamOf(name string, chunks ...string) accessv1.RecordingStream {
	return accessv1.RecordingStream{Name: name, Chunks: int64(len(chunks)), Bytes: int64(len(strings.Join(chunks, ""))), Chain: chainOf(name, chunks...)}
}

// closeStating is the agent's closed after a recording it wrote whole.
func (g *sessRig) closeStating(t *testing.T, streams ...accessv1.RecordingStream) {
	g.r.Signals.Post(g.session(t), func(s *broker.Signal) { s.Closed, s.Reason, s.Recorded = true, "user", &streams })
}

// TestSessionRecording_Place: the place of a session's recording is recorded
// with the pod it enters, before its first object: under the Organization its
// namespace is labelled with, else under platform. A label that is no slug
// ends the session start-failed with nothing created; a namespace that cannot
// be read stops the start with nothing recorded or created. A session whose
// pod the previous controller recorded without a place gets one.
func TestSessionRecording_Place(t *testing.T) {
	ns := func(labels map[string]string) *corev1.Namespace {
		return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "acme", Labels: labels}}
	}
	org, platform := "org/acme/2026/11/20/"+sessUID+"/", "platform/2026/11/20/"+sessUID+"/"
	for _, c := range []struct {
		name                         string
		ns                           *corev1.Namespace
		readFails, recorded, refused bool
		prefix, why                  string
		created                      []string
	}{
		{"an Organization's namespace", acmeNS(), false, false, false, org, "", all3},
		{"a namespace of no Organization", ns(map[string]string{"team": "payments"}), false, false, false, platform, "", all3},
		{"no namespace object", nil, false, false, false, platform, "", all3},
		{"a label that is no slug", ns(map[string]string{"openova.io/organization": "Acme_Corp"}), false, false, false, "",
			`the recording has no place: the organization \"Acme_Corp\" is not a slug`, []string{}},
		{"the namespace cannot be read", acmeNS(), true, false, false, "", "", []string{}},
		{"the pod was recorded by the previous controller", acmeNS(), false, true, false, org, "", all3},
		{"the pod is refused", acmeNS(), false, false, true, org, "", all3[:2]},
	} {
		tg, g, pod, s := objects(true, true)
		if c.recorded {
			s.Status.TargetPod = &accessv1.TargetPod{Name: "api-7d9f", Container: "main"}
		}
		objs := []client.Object{tg, g, pod, s}
		if c.ns != nil {
			objs = append(objs, c.ns)
		}
		rig := newSessRig(t, objs...)
		if c.readFails {
			rig.r.Reader = interceptor.NewClient(rig.c, interceptor.Funcs{Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, o client.Object, opts ...client.GetOption) error {
				if _, isNS := o.(*corev1.Namespace); isNS {
					return errors.New("the API server timed out")
				}
				return cl.Get(ctx, key, o, opts...)
			}})
		}
		if c.refused {
			rig.failCreate = "Pod"
		}
		logged := []string{}
		ctx := log.IntoContext(context.Background(), funcr.New(func(_, args string) { logged = append(logged, args) }, funcr.Options{}))
		_, err := rig.r.Reconcile(ctx, ctrl.Request{NamespacedName: sessKey})
		st, creates := rig.session(t).Status, append([]string{}, rig.creates...)
		prefix := ""
		if st.Recording != nil && st.Recording.State == accessv1.RecordingStreaming {
			prefix = st.Recording.Prefix
		}
		phase, reason, fails := map[bool]string{true: accessv1.PhaseStarting}[c.why == "" && c.prefix != "" && !c.refused], "", c.readFails || c.refused
		if c.why != "" {
			phase, reason = accessv1.PhaseClosing, accessv1.EndStartFailed
		}
		refusedLog := slices.ContainsFunc(logged, func(l string) bool { return strings.Contains(l, `"why"="`+c.why+`"`) })
		if prefix != c.prefix || (err != nil) != fails || st.Phase != phase || st.EndReason != reason || !slices.Equal(creates, c.created) || refusedLog != (c.why != "") ||
			(c.prefix != "") != (st.TargetPod != nil) {
			t.Errorf("%s: recorded %q, error %v, phase %q, reason %q, created %v, target pod %v, logged %v", c.name, prefix, err, st.Phase, st.EndReason, creates, st.TargetPod, logged)
		}
	}
}

// TestSessionRecording_SealedOnClose: the chunks the agent sends are stored
// and their progress written into the status. Once the session pod is gone,
// the first pass of the seal records its instant, and from then on the ingest
// refuses every chunk; the next pass writes the manifest of what was stored
// and its signature, each locked until that instant plus the retention, sends
// recording_sealed, records the seal, and closes the session with the
// manifest's digest. The recording verifies.
func TestSessionRecording_SealedOnClose(t *testing.T) {
	ctx, prefix := context.Background(), "org/acme/2026/11/20/"+sessUID+"/"
	rig := active(t, acmeNS())
	rig.update(t, &accessv1.AccessSession{}, sessKey, func(o client.Object) {
		s := o.(*accessv1.AccessSession)
		s.Annotations = map[string]string{broker.AnnotationOpening: "01JOPEN"}
		s.Spec.ClientAddress, s.Spec.RetentionDays, s.Spec.ReviewerGroups = "203.0.113.24", 30, []string{"acme-auditors"}
		s.Spec.Controls = accessv1.SessionControls{Keystrokes: true, ClipboardPaste: true}
	})
	rig.update(t, &accessv1.AccessTarget{}, types.NamespacedName{Namespace: "acme", Name: "shell"}, func(o client.Object) {
		o.(*accessv1.AccessTarget).Spec.DisplayName = "API shell"
	})
	chunks := map[string][]string{"typescript-0": {"$ ls\r\n", "README.md\r\n"}, "typescript-timing-0": {"0.250000 6\n0.500000 11\n"}}
	for _, stream := range []string{"typescript-0", "typescript-timing-0"} {
		for i, b := range chunks[stream] {
			if code := rig.put(stream, i+1, b); code != 204 {
				t.Fatalf("chunk %d of %s: %d", i+1, stream, code)
			}
		}
	}
	rig.now = t0.Add(2 * time.Minute)
	rig.reconcile(t)
	streams := []accessv1.RecordingStream{{Name: "typescript-0", Chunks: 2, Bytes: 17, Chain: chainOf("typescript-0", chunks["typescript-0"]...)},
		{Name: "typescript-timing-0", Chunks: 1, Bytes: 23, Chain: chainOf("typescript-timing-0", chunks["typescript-timing-0"]...)}}
	if rec := rig.session(t).Status.Recording; rec == nil || !reflect.DeepEqual(rec.Streams, streams) || rig.healthy(t).Reason != "ChunksStored" {
		t.Fatalf("the progress: %+v, %+v", rec, rig.healthy(t))
	}

	rig.now = t0.Add(5 * time.Minute)
	stale := rig.session(t).DeepCopy() // the session as a cache that has not seen the seal reads it
	rig.closeStating(t, streams...)
	for range 3 {
		if rec := rig.session(t).Status.Recording; rec.SealedAt != nil {
			break
		}
		rig.reconcile(t)
	}
	rec := rig.session(t).Status.Recording
	if rec.SealedAt == nil || !rec.SealedAt.Time.Equal(t0.Add(5*time.Minute)) || rec.State != accessv1.RecordingStreaming || len(rig.ev.got) != 0 ||
		len(rig.st.Versions(prefix+recording.ManifestKey)) != 0 || rig.session(t).Status.Phase != accessv1.PhaseClosing {
		t.Fatalf("the first pass of the seal: %+v, sent %d", rec, len(rig.ev.got))
	}
	if code := rig.put("typescript-0", 3, "exit\r\n"); code != 409 || len(rig.st.Versions(prefix+"typescript-0/00000003.chunk")) != 0 {
		t.Fatalf("a chunk after the instant of the seal: %d", code)
	}

	// The second pass records the digest of the manifest it built and writes
	// nothing to the store; from it on the ingest takes no chunk, not even one
	// let in by a cache that has not seen the instant of the seal.
	rig.now = t0.Add(5*time.Minute + time.Second)
	rig.reconcile(t)
	if rec := rig.session(t).Status.Recording; len(rec.ManifestSHA256) != 64 || rec.State != accessv1.RecordingStreaming || len(rig.ev.got) != 0 ||
		len(rig.st.Versions(prefix+recording.ManifestKey)) != 0 || rig.session(t).Status.Phase != accessv1.PhaseClosing {
		t.Fatalf("the second pass of the seal: %+v, sent %d", rec, len(rig.ev.got))
	}
	stale.Status.PodIP = "10.0.0.7"
	behind := interceptor.NewClient(rig.c, interceptor.Funcs{List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
		if l, ok := list.(*accessv1.AccessSessionList); ok {
			l.Items = []accessv1.AccessSession{*stale}
			return nil
		}
		return c.List(ctx, list, opts...)
	}})
	if code := rig.putVia(behind, "typescript-0", 3, "exit\r\n"); code != 409 || len(rig.st.Versions(prefix+"typescript-0/00000003.chunk")) != 0 {
		t.Fatalf("a chunk let in by a cache behind the seal: %d", code)
	}

	// The write of the digest wakes a pass at once: it writes nothing and comes
	// back when sealRetry has passed since the manifest was built.
	rig.now = t0.Add(5*time.Minute + 2*time.Second)
	if res := rig.reconcile(t); res.RequeueAfter != sealRetry-time.Second || len(rig.st.Versions(prefix+recording.ManifestKey)) != 0 || len(rig.ev.got) != 0 {
		t.Fatalf("a pass a second after the digest: again in %s, manifests %d, sent %d", res.RequeueAfter, len(rig.st.Versions(prefix+recording.ManifestKey)), len(rig.ev.got))
	}
	rig.now = t0.Add(5*time.Minute + time.Second + sealRetry)
	rig.reconcile(t)
	s := rig.session(t)
	mv, sv := rig.st.Versions(prefix+recording.ManifestKey), rig.st.Versions(prefix+recording.SignatureKey)
	if s.Status.Phase != accessv1.PhaseClosed || len(mv) != 1 || len(sv) != 1 {
		t.Fatalf("the seal: phase %q, manifests %d, signatures %d", s.Status.Phase, len(mv), len(sv))
	}
	sum := sha256.Sum256(mv[0].Body)
	digest, signature := hex.EncodeToString(sum[:]), strings.TrimSuffix(string(sv[0].Body), "\n")
	if ok, err := rig.signer.Verify(ctx, mv[0].Body, signature); !ok || err != nil {
		t.Errorf("the stored signature does not verify the stored manifest: %v", err)
	}
	var m recording.Manifest
	if err := json.Unmarshal(mv[0].Body, &m); err != nil {
		t.Fatal(err)
	}
	want := recording.Manifest{Schema: "openova.io/access-recording/v1", SessionUID: sessUID, Namespace: "acme", Organization: "acme", Session: "s-1",
		Target: recording.Target{Name: "shell", Kind: "pod", DisplayName: "API shell"}, Grant: "g", Approvals: []recording.Approval{{By: approver, At: "2026-11-20T13:58:00Z"}},
		Subject: subject, CredentialID: "1a:2b", ClientAddress: "203.0.113.24", StartedAt: "2026-11-20T14:01:00Z", EndedAt: "2026-11-20T14:05:00Z", EndReason: "user",
		Controls: recording.Controls{Keystrokes: true, ClipboardPaste: true}, ReviewerGroups: []string{"acme-auditors"}, RetainUntil: "2026-12-20T14:05:00Z",
		Sovereign: "t1.omani.works", Region: "region-a", CreatedAt: "2026-11-20T14:00:00Z", KeyVersion: 1, Streams: []recording.Stream{
			{Name: "typescript-0", Format: "typescript", Chunks: 2, Bytes: 17, Chain: streams[0].Chain},
			{Name: "typescript-timing-0", Format: "typescript-timing", Chunks: 1, Bytes: 23, Chain: streams[1].Chain}}}
	if !reflect.DeepEqual(m, want) {
		t.Errorf("the manifest\n got %+v\nwant %+v", m, want)
	}

	sent := []string{}
	for _, ce := range rig.ev.got {
		sent = append(sent, ce.Type+" "+ce.ID)
	}
	if want := []string{"io.openova." + events.SubjectRecordingSealed + " " + sessUID + "/sealed", "io.openova." + events.SubjectSessionClosed + " " + sessUID + "/user"}; !slices.Equal(sent, want) {
		t.Fatalf("sent %v, want %v", sent, want)
	}
	var sealed, closed map[string]any
	_ = json.Unmarshal(rig.ev.got[0].Data, &sealed)
	_ = json.Unmarshal(rig.ev.got[1].Data, &closed)
	if want := map[string]any{"openingID": "01JOPEN", "sessionUID": sessUID, "namespace": "acme", "session": "s-1", "prefix": prefix, "manifestSHA256": digest,
		"signature": signature, "sealedAt": "2026-11-20T14:05:00Z", "retainUntil": "2026-12-20T14:05:00Z"}; !reflect.DeepEqual(sealed, want) {
		t.Errorf("recording_sealed\n got %v\nwant %v", sealed, want)
	}
	if closed["manifestSHA256"] != digest {
		t.Errorf("session_closed carries %v, not the stored manifest's digest %s", closed["manifestSHA256"], digest)
	}
	r := s.Status.Recording
	if r.State != accessv1.RecordingSealed || r.ManifestSHA256 != digest || r.RetainUntil == nil || !r.RetainUntil.Time.Equal(time.Date(2026, 12, 20, 14, 5, 0, 0, time.UTC)) ||
		!reflect.DeepEqual(r.Streams, streams) || rig.healthy(t).Reason != "Sealed" || rig.healthy(t).Status != metav1.ConditionTrue {
		t.Errorf("the sealed status: %+v, %+v", r, rig.healthy(t))
	}

	chunkLock, sealLock := time.Date(2026, 12, 21, 14, 0, 0, 0, time.UTC), time.Date(2026, 12, 20, 14, 5, 0, 0, time.UTC)
	dueLock := time.Date(2027, 11, 21, 14, 0, 0, 0, time.UTC) // stored as the session began, with the retention of that time
	locks := map[string]time.Time{"typescript-0/00000001.chunk": chunkLock, "typescript-0/00000002.chunk": chunkLock, "typescript-timing-0/00000001.chunk": chunkLock,
		recording.ManifestKey: sealLock, recording.SignatureKey: sealLock, "due/20271121T140000Z/" + prefix + "due.json": dueLock}
	keys := rig.st.Keys()
	for _, k := range keys {
		if v := rig.st.Versions(k); len(v) != 1 || !v[0].RetainUntil.Equal(locks[strings.TrimPrefix(k, prefix)]) {
			t.Errorf("%s: locked until %v, want %v", k, v[0].RetainUntil, locks[strings.TrimPrefix(k, prefix)])
		}
	}
	if len(keys) != len(locks) {
		t.Errorf("the store holds %v", keys)
	}
	if got, err := recording.Verify(ctx, rig.st, rig.signer, prefix); err != nil || !reflect.DeepEqual(*got, want) {
		t.Errorf("verify: %v, %+v", err, got)
	}
	if p := rig.r.Ingest.Get(sessUID); len(p.Streams) != 0 {
		t.Errorf("the ingest keeps a Closed session: %+v", p)
	}
}

// indexer is the frame renderer as the seal asks it to index (ACC-205): asked
// records each ask as "prefix digest"; fail refuses them.
type indexer struct {
	mu       sync.Mutex
	asked    []string
	fail     error
	hold     chan struct{} // when set, an ask answers only once it is closed
	answered int
}

func (x *indexer) Index(ctx context.Context, prefix, digest string) (bool, error) {
	x.mu.Lock()
	x.asked = append(x.asked, prefix+" "+digest)
	hold, fail := x.hold, x.fail
	x.mu.Unlock()
	if hold != nil {
		select {
		case <-hold:
		case <-ctx.Done():
			fail = ctx.Err()
		}
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	x.answered++
	return false, fail
}

func (x *indexer) answers() int {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.answered
}

// TestSessionRecording_IndexAsked: once a recording with a screen stream is
// sealed, the renderer is asked once to index it, by its prefix and the digest
// of its manifest; a terminal-only recording is not, nor is anything asked
// with no renderer. A renderer that refuses the ask holds and fails nothing:
// the session closes with its recording sealed. A renderer that has not yet
// answered holds nothing either: the pass closes the session while the ask is
// still open, so the ask runs apart from the pass.
func TestSessionRecording_IndexAsked(t *testing.T) {
	prefix := "org/acme/2026/11/20/" + sessUID + "/"
	for _, c := range []struct {
		name    string
		streams []string
		frames  bool
		fail    error
		asked   int
		hold    bool
	}{
		{"a screen stream", []string{"screen-0"}, true, nil, 1, false},
		{"a screen stream and a terminal", []string{"screen-0", "typescript-0"}, true, nil, 1, false},
		{"a terminal only", []string{"typescript-0", "typescript-timing-0"}, true, nil, 0, false},
		{"no renderer", []string{"screen-0"}, false, nil, 0, false},
		{"the renderer refuses", []string{"screen-0"}, true, errors.New("renderer-unavailable"), 1, false},
		{"the renderer not yet answering", []string{"screen-0"}, true, nil, 1, true},
	} {
		rig, x := active(t, acmeNS()), &indexer{fail: c.fail}
		if c.hold {
			x.hold = make(chan struct{})
		}
		if c.frames {
			rig.r.Frames = x
		}
		for _, stream := range c.streams {
			if code := rig.put(stream, 1, "4.sync,1.0;"); code != 204 {
				t.Fatalf("%s: chunk of %s: %d", c.name, stream, code)
			}
		}
		rig.now = t0.Add(5 * time.Minute)
		rig.r.Signals.Post(rig.session(t), func(s *broker.Signal) { s.Closed, s.Reason = true, "user" })
		rig.settle(t)
		if c.hold {
			if phase, n := rig.session(t).Status.Phase, x.answers(); phase != accessv1.PhaseClosed || n != 0 {
				t.Errorf("%s: phase %q with %d asks answered: the pass waited for the renderer", c.name, phase, n)
			}
			close(x.hold)
		}
		rig.r.indexing.Wait()
		s := rig.session(t)
		want := []string{}
		for range c.asked {
			want = append(want, prefix+" "+rig.manifestDigest(prefix))
		}
		if s.Status.Phase != accessv1.PhaseClosed || s.Status.Recording.State != accessv1.RecordingSealed || !slices.Equal(append([]string{}, x.asked...), want) {
			t.Errorf("%s: phase %q, recording %q, asked %q, want %q", c.name, s.Status.Phase, s.Status.Recording.State, x.asked, want)
		}
	}
}

// TestSessionRecording_TamperedManifest: a manifest in the store that the seal
// did not write, here one naming another person, is not signed, planted before
// the close or after the seal recorded the digest of the manifest it built: the
// recording is recorded failed, the session fails, and session_closed names no
// manifest.
func TestSessionRecording_TamperedManifest(t *testing.T) {
	ctx, prefix := context.Background(), "org/acme/2026/11/20/"+sessUID+"/"
	planted, err := json.Marshal(recording.Manifest{Schema: "openova.io/access-recording/v1", SessionUID: sessUID, Namespace: "acme", Organization: "acme", Session: "s-1",
		Subject: "mallory@example.org", CreatedAt: "2026-11-20T14:00:00Z", KeyVersion: 1})
	if err != nil {
		t.Fatal(err)
	}
	for _, afterDigest := range []bool{false, true} {
		rig := active(t, acmeNS())
		if code := rig.put("typescript-0", 1, "$ ls\r\n"); code != 204 {
			t.Fatalf("a chunk: %d", code)
		}
		rig.now = t0.Add(5 * time.Minute)
		rig.r.Signals.Post(rig.session(t), func(s *broker.Signal) { s.Closed, s.Reason = true, "user" })
		for i := 0; afterDigest && i < 6 && rig.session(t).Status.Recording.ManifestSHA256 == ""; i++ {
			rig.now = rig.now.Add(closeWait)
			rig.reconcile(t)
		}
		if rec := rig.session(t).Status.Recording; afterDigest && (len(rec.ManifestSHA256) != 64 || len(rig.st.Versions(prefix+recording.ManifestKey)) != 0) {
			t.Fatalf("the digest is not recorded before the manifest is written: %+v", rec)
		}
		if err := rig.st.Put(ctx, prefix+recording.ManifestKey, planted, nil, t0.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		s := rig.closing(t)
		if rec := s.Status.Recording; s.Status.Phase != accessv1.PhaseFailed || rig.healthy(t).Reason != "Tampered" || rec == nil || rec.State != accessv1.RecordingFailed {
			t.Fatalf("a manifest planted, after the digest %t: phase %q, %+v, %+v", afterDigest, s.Status.Phase, rec, rig.healthy(t))
		}
		if sigs, ms := len(rig.st.Versions(prefix+recording.SignatureKey)), len(rig.st.Versions(prefix+recording.ManifestKey)); sigs != 0 || ms != 1 {
			t.Errorf("after the digest %t, the seal wrote: %d signatures, %d manifests", afterDigest, sigs, ms)
		}
		sent := []string{}
		for _, ce := range rig.ev.got {
			sent = append(sent, ce.Type)
		}
		if want := []string{"io.openova." + events.SubjectSessionClosed}; !slices.Equal(sent, want) {
			t.Fatalf("after the digest %t, sent %v, want %v", afterDigest, sent, want)
		}
		var closed map[string]any
		if err := json.Unmarshal(rig.ev.got[0].Data, &closed); err != nil {
			t.Fatal(err)
		}
		if d, _ := closed["manifestSHA256"].(string); d != "" {
			t.Errorf("after the digest %t, session_closed names the manifest %s", afterDigest, d)
		}
	}
}

// TestSessionRecording_ProgressAfterRestart: a new controller's ingest knows
// only the streams stored since it started; the status keeps the others as
// the previous one wrote them, and the stream that went on is counted on.
func TestSessionRecording_ProgressAfterRestart(t *testing.T) {
	rig := active(t, acmeNS())
	for _, c := range []struct {
		stream string
		seq    int
		body   string
	}{{"typescript-0", 1, "$ ls\r\n"}, {"typescript-0", 2, "README.md\r\n"}, {"typescript-timing-0", 1, "0.250000 6\n"}} {
		if code := rig.put(c.stream, c.seq, c.body); code != 204 {
			t.Fatalf("chunk %d of %s: %d", c.seq, c.stream, code)
		}
	}
	rig.reconcile(t)
	rig.r.Ingest = &broker.Ingest{Store: rig.st, Wake: rig.r.Signals.Wake, Every: time.Hour, Now: func() time.Time { return rig.now }}
	if code := rig.put("typescript-0", 3, "exit\r\n"); code != 204 {
		t.Fatalf("chunk 3 after the restart: %d", code)
	}
	rig.now = t0.Add(2 * time.Minute)
	rig.reconcile(t)
	want := []accessv1.RecordingStream{{Name: "typescript-0", Chunks: 3, Bytes: 23, Chain: chainOf("typescript-0", "$ ls\r\n", "README.md\r\n", "exit\r\n")},
		{Name: "typescript-timing-0", Chunks: 1, Bytes: 11, Chain: chainOf("typescript-timing-0", "0.250000 6\n")}}
	if rec := rig.session(t).Status.Recording; rec == nil || !reflect.DeepEqual(rec.Streams, want) {
		t.Errorf("the progress after the restart: %+v, want %+v", rec, want)
	}
}

// TestSessionRecording_StoreFailing: while the store refuses a session's
// chunks the session says so, since when, and stays; when the store takes one
// again within 30 seconds the session says that and stays; refused 30 seconds
// without a break, the session ends recording-failed.
func TestSessionRecording_StoreFailing(t *testing.T) {
	for _, recovers := range []bool{false, true} {
		rig := active(t, acmeNS())
		rig.now = t0.Add(2 * time.Minute)
		rig.st.Fail = errors.New("connection refused")
		if code := rig.put("screen-0", 1, "4.size,1.0,4.1024,3.768;"); code != 503 {
			t.Fatalf("a chunk the store refuses: %d", code)
		}
		res := rig.reconcile(t)
		failing := metav1.Condition{Type: accessv1.ConditionRecordingHealthy, Status: metav1.ConditionFalse, Reason: "StoreFailing",
			Message: "the store has refused the recording's chunks since 2026-11-20T14:02:00Z"}
		if c := rig.healthy(t); c.Status != failing.Status || c.Reason != failing.Reason || c.Message != failing.Message || res.RequeueAfter != 30*time.Second ||
			rig.session(t).Status.Phase != accessv1.PhaseActive {
			t.Fatalf("recovers %v, refused: %+v, requeue %v, phase %q", recovers, c, res.RequeueAfter, rig.session(t).Status.Phase)
		}
		rig.now = t0.Add(2*time.Minute + 29*time.Second)
		if res := rig.reconcile(t); res.RequeueAfter != time.Second || rig.session(t).Status.Phase != accessv1.PhaseActive {
			t.Fatalf("recovers %v, 29 seconds refused: requeue %v, phase %q", recovers, res.RequeueAfter, rig.session(t).Status.Phase)
		}
		if recovers {
			rig.st.Fail = nil
			if code := rig.put("screen-0", 1, "4.size,1.0,4.1024,3.768;"); code != 204 {
				t.Fatalf("the chunk taken again: %d", code)
			}
		}
		rig.now = t0.Add(2*time.Minute + 30*time.Second)
		rig.reconcile(t)
		st, c := rig.session(t).Status, rig.healthy(t)
		want := map[bool][3]string{false: {accessv1.PhaseClosing, accessv1.EndRecordingFailed, "StoreFailing"}, true: {accessv1.PhaseActive, "", "ChunksStored"}}[recovers]
		if got := [3]string{st.Phase, st.EndReason, c.Reason}; got != want {
			t.Errorf("recovers %v, 30 seconds on: phase %q, reason %q, condition %+v; want %v", recovers, st.Phase, st.EndReason, c, want)
		}
	}
}

// TestSealWait: the wait of a refused seal doubles from 30 seconds to 10
// minutes, and is one step for a span of time.
func TestSealWait(t *testing.T) {
	for refused, want := range map[time.Duration]time.Duration{
		0: 30 * time.Second, 59 * time.Second: 30 * time.Second, time.Minute: time.Minute, 119 * time.Second: time.Minute,
		2 * time.Minute: 2 * time.Minute, 4 * time.Minute: 4 * time.Minute, 8 * time.Minute: 8 * time.Minute,
		16 * time.Minute: 10 * time.Minute, 365 * 24 * time.Hour: 10 * time.Minute, -time.Minute: 30 * time.Second,
	} {
		if got := sealWait(refused); got != want {
			t.Errorf("refused for %s: the wait is %s, want %s", refused, got, want)
		}
	}
}

// TestSessionRecording_StoreUnreachableAtClose: a store that does not answer
// when a session closes. The session stays Closing, says why and when it tries
// again, and tries at waits that grow to 10 minutes; a pass inside one step
// changes nothing, so its own write does not wake the next try. The store
// answers after six hours: the recording is stored, sealed and the session
// closed, and what refused it is gone from the condition.
func TestSessionRecording_StoreUnreachableAtClose(t *testing.T) {
	prefix := "org/acme/2026/11/20/" + sessUID + "/"
	rig := active(t, acmeNS())
	if code := rig.put("typescript-0", 1, "$ ls\r\n"); code != 204 {
		t.Fatalf("the chunk: %d", code)
	}
	rig.now = t0.Add(5 * time.Minute)
	rig.closeStating(t, streamOf("typescript-0", "$ ls\r\n"))
	rig.st.Fail = errors.New("dial tcp: i/o timeout")
	for i := 0; rig.session(t).Status.Recording.SealedAt == nil; i++ {
		if i == 5 {
			t.Fatalf("no instant of the seal: %+v", rig.session(t).Status)
		}
		rig.reconcile(t)
	}
	since, waits := rig.now, []time.Duration{}
	for rig.now.Before(since.Add(6 * time.Hour)) {
		res := rig.reconcile(t)
		version := rig.session(t).ResourceVersion
		c := rig.healthy(t)
		if phase := rig.session(t).Status.Phase; phase != accessv1.PhaseClosing || c.Status != metav1.ConditionFalse || c.Reason != "SealFailing" ||
			!strings.Contains(c.Message, "tried again in "+res.RequeueAfter.String()) || !strings.Contains(c.Message, "i/o timeout") {
			t.Fatalf("%s after the close: phase %q, condition %+v, next try in %s", rig.now.Sub(since), phase, c, res.RequeueAfter)
		}
		if again := rig.reconcile(t); again.RequeueAfter != res.RequeueAfter || rig.session(t).ResourceVersion != version {
			t.Fatalf("%s after the close: a pass inside the step writes the session again (next try in %s, then %s)", rig.now.Sub(since), res.RequeueAfter, again.RequeueAfter)
		}
		if n := len(waits); n == 0 || waits[n-1] != res.RequeueAfter {
			waits = append(waits, res.RequeueAfter)
		}
		rig.now = rig.now.Add(res.RequeueAfter)
	}
	if want := []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 10 * time.Minute}; !reflect.DeepEqual(waits, want) {
		t.Errorf("the waits between the tries: %v, want %v", waits, want)
	}
	rig.st.Fail = nil
	rig.settle(t)
	st, c := rig.session(t).Status, rig.healthy(t)
	if st.Phase != accessv1.PhaseClosed || st.Recording.State != accessv1.RecordingSealed || len(rig.st.Versions(prefix+recording.ManifestKey)) != 1 ||
		st.Recording.ManifestSHA256 != rig.manifestDigest(prefix) || c.Status != metav1.ConditionTrue || c.Reason != "Sealed" {
		t.Errorf("the store answers again: phase %q, recording %+v, condition %+v", st.Phase, st.Recording, c)
	}
}

// TestSessionRecording_SealedAfterKeepingTime: the store answers again only
// after the keeping time of the recording has ended. A store takes no lock that
// ends in the past, so the manifest and its signature are locked for one day,
// the manifest, the event and the status state the keeping time as declared,
// and the condition claims no lock. The status also states the end of that lock,
// so a reader can name a day of removal that is kept. The session closes. A keeping time that
// ends within the hour is sealed the same way, but has not ended.
func TestSessionRecording_SealedAfterKeepingTime(t *testing.T) {
	prefix, end := "org/acme/2026/11/20/"+sessUID+"/", time.Date(2026, 12, 20, 14, 5, 0, 0, time.UTC) // 30 days from the close
	for _, c := range []struct {
		name         string
		answers      time.Time
		lock         time.Time
		reason, says string
	}{
		{"before the end", end.Add(-2 * time.Hour), end, "Sealed", "manifest signed"},
		{"shortly before the end", end.Add(-time.Minute), end.Add(24*time.Hour - time.Minute + sealRetry), "Sealed", "manifest signed"},
		{"at the end", end, end.Add(24*time.Hour + sealRetry), "SealedAfterKeepingTime", "had already ended at 2026-12-20T14:05:00Z, before the seal, so no lock is claimed"},
		{"ten days after the end", end.Add(240 * time.Hour), end.Add(264*time.Hour + sealRetry), "SealedAfterKeepingTime", "had already ended at 2026-12-20T14:05:00Z"},
	} {
		rig := active(t, acmeNS())
		rig.update(t, &accessv1.AccessSession{}, sessKey, func(o client.Object) { o.(*accessv1.AccessSession).Spec.RetentionDays = 30 })
		if code := rig.put("typescript-0", 1, "$ ls\r\n"); code != 204 {
			t.Fatalf("%s: the chunk: %d", c.name, code)
		}
		rig.now = t0.Add(5 * time.Minute)
		rig.closeStating(t, streamOf("typescript-0", "$ ls\r\n"))
		rig.st.Fail = errors.New("dial tcp: i/o timeout")
		for range 5 {
			rig.reconcile(t)
		}
		rig.now, rig.st.Fail = c.answers, nil
		rig.settle(t) // the manifest is written sealRetry after the store answers
		st, h := rig.session(t).Status, rig.healthy(t)
		if st.Phase != accessv1.PhaseClosed || st.Recording.State != accessv1.RecordingSealed || st.Recording.RetainUntil == nil || !st.Recording.RetainUntil.Time.Equal(end) ||
			h.Status != metav1.ConditionTrue || h.Reason != c.reason || !strings.Contains(h.Message, c.says) {
			t.Errorf("%s: phase %q, recording %+v, condition %+v", c.name, st.Phase, st.Recording, h)
			continue
		}
		for _, k := range []string{recording.ManifestKey, recording.SignatureKey} {
			if v := rig.st.Versions(prefix + k); len(v) != 1 || !v[0].RetainUntil.Equal(c.lock) {
				t.Errorf("%s: %s: %+v, want one version locked until %s", c.name, k, v, c.lock)
			}
		}
		if l := st.Recording.LockedUntil; l == nil || !l.Time.Equal(c.lock) {
			t.Errorf("%s: the status states a lock until %v, want %s", c.name, l, c.lock)
		}
		m, err := recording.Verify(context.Background(), rig.st, rig.signer, prefix)
		if err != nil || m.RetainUntil != "2026-12-20T14:05:00Z" {
			t.Errorf("%s: the manifest: %v, %+v", c.name, err, m)
		}
		var sealed map[string]any
		_ = json.Unmarshal(rig.ev.got[0].Data, &sealed)
		if sealed["retainUntil"] != "2026-12-20T14:05:00Z" {
			t.Errorf("%s: recording_sealed carries %v", c.name, sealed)
		}
	}
}

// TestSessionRecording_RefusalTextChanges: each refusal of the store has
// another text (a new local port). Twenty passes at one instant write the
// session once, and the next wait writes it again, with the refusal of then.
func TestSessionRecording_RefusalTextChanges(t *testing.T) {
	rig := active(t, acmeNS())
	if code := rig.put("typescript-0", 1, "$ ls\r\n"); code != 204 {
		t.Fatalf("the chunk: %d", code)
	}
	rig.now = t0.Add(5 * time.Minute)
	rig.r.Signals.Post(rig.session(t), func(s *broker.Signal) { s.Closed, s.Reason = true, "user" })
	port := 40000
	pass := func() time.Duration {
		port++
		rig.st.Fail = fmt.Errorf("read tcp 192.0.2.7:%d->192.0.2.8:8333: connection reset by peer", port)
		return rig.reconcile(t).RequeueAfter
	}
	for i := 0; ; i++ {
		if c := meta.FindStatusCondition(rig.session(t).Status.Conditions, accessv1.ConditionRecordingHealthy); c != nil && c.Reason == "SealFailing" {
			break
		} else if i == 6 {
			t.Fatalf("the seal was never refused: %+v", c)
		}
		pass()
	}
	version, writes, first := rig.session(t).ResourceVersion, 0, rig.healthy(t).Message
	for range 20 {
		if wait := pass(); wait != sealRetry {
			t.Fatalf("the next try is in %s, want %s", wait, sealRetry)
		}
		if v := rig.session(t).ResourceVersion; v != version {
			version, writes = v, writes+1
		}
	}
	if writes != 0 || rig.healthy(t).Message != first {
		t.Errorf("20 passes at one instant wrote the session %d times: %q, then %q", writes, first, rig.healthy(t).Message)
	}
	rig.now = rig.now.Add(time.Minute)
	pass()
	if got := rig.healthy(t).Message; !strings.Contains(got, "tried again in 1m0s: ") || !strings.Contains(got, fmt.Sprint(port)) {
		t.Errorf("the next wait says %q, want the refusal at port %d", got, port)
	}
}

// TestSessionRecording_RefusalChangesItsCause: a cause that changes replaces
// the message within the wait, and the same cause with another local port does
// not. Two causes that take turns write the session once in sealRetry at most,
// as each write wakes the next pass at once.
func TestSessionRecording_RefusalChangesItsCause(t *testing.T) {
	rig := active(t, acmeNS())
	if code := rig.put("typescript-0", 1, "$ ls\r\n"); code != 204 {
		t.Fatalf("the chunk: %d", code)
	}
	timeout := func(port int) error {
		return fmt.Errorf("read tcp 192.0.2.7:%d->192.0.2.8:8333: i/o timeout", port)
	}
	rig.st.Fail = timeout(40000)
	rig.r.Signals.Post(rig.session(t), func(s *broker.Signal) { s.Closed, s.Reason = true, "user" })
	rig.closing(t)
	rig.now = rig.session(t).Status.Recording.SealedAt.Add(24 * time.Hour) // the wait is the longest one, and stays it
	rig.reconcile(t)
	first := rig.healthy(t).Message
	rig.now, rig.st.Fail = rig.now.Add(sealRetryMax), timeout(40001)
	rig.reconcile(t)
	if got := rig.healthy(t).Message; got != first || !strings.Contains(got, "i/o timeout") {
		t.Errorf("the same cause: %q became %q", first, got)
	}
	rig.now, rig.st.Fail = rig.now.Add(sealRetryMax), errors.New("Access Denied.")
	rig.reconcile(t)
	if got := rig.healthy(t); got.Reason != "SealFailing" || !strings.Contains(got.Message, "tried again in 10m0s: Access Denied.") {
		t.Errorf("another cause: the condition still says %+v", got)
	}
	version := rig.session(t).ResourceVersion
	for i := range 10 {
		if rig.st.Fail = errors.New("Access Denied."); i%2 == 0 {
			rig.st.Fail = timeout(40002 + i)
		}
		rig.reconcile(t)
	}
	if rig.session(t).ResourceVersion != version {
		t.Error("two causes that take turns at one instant wrote the session")
	}
}

// TestSessionRecording_NothingRecorded: a session of which no chunk was ever
// stored closes, but as one of which nothing was recorded, and only at the
// second empty list, sealRetry after the first: no manifest, no
// recording_sealed, no digest.
func TestSessionRecording_NothingRecorded(t *testing.T) {
	prefix := "org/acme/2026/11/20/" + sessUID + "/"
	rig := active(t, acmeNS())
	rig.now = t0.Add(5 * time.Minute)
	rig.r.Signals.Post(rig.session(t), func(s *broker.Signal) { s.Closed, s.Reason = true, "user" })
	for range 6 { // at one instant
		rig.reconcile(t)
	}
	if st, h := rig.session(t).Status, rig.healthy(t); st.Phase != accessv1.PhaseClosing || h.Reason != "SealFailing" || !strings.Contains(h.Message, "lists no chunk") {
		t.Errorf("one empty list decided: phase %q, condition %+v", st.Phase, h)
	}
	rig.now = rig.now.Add(sealRetry)
	st := rig.closing(t).Status
	h := rig.healthy(t)
	if st.Phase != accessv1.PhaseClosed || st.Recording.State != accessv1.RecordingFailed || h.Status != metav1.ConditionFalse || h.Reason != "NothingRecorded" ||
		!strings.Contains(h.Message, "nothing was recorded") || len(rig.st.Versions(prefix+recording.ManifestKey)) != 0 {
		t.Errorf("phase %q, recording %+v, condition %+v", st.Phase, st.Recording, h)
	}
	for _, ce := range rig.ev.got {
		if strings.Contains(ce.Type, "recording_sealed") || !strings.Contains(string(ce.Data), `"manifestSHA256":""`) {
			t.Errorf("sent %s %s", ce.Type, ce.Data)
		}
	}
}

// TestSessionRecording_ManifestBuiltTwice: a chunk is acknowledged, the
// controller restarts before the status names it, the recorder never states its
// end, and the store's lists lack the chunk for a while. A manifest built from such a list is recorded, never written:
// it is written once two lists sealRetry or more apart give the same one, so
// the session is sealed with every chunk and verifies.
func TestSessionRecording_ManifestBuiltTwice(t *testing.T) {
	prefix := "org/acme/2026/11/20/" + sessUID + "/"
	short := func(objs []recording.Object) []recording.Object {
		return slices.DeleteFunc(slices.Clone(objs), func(o recording.Object) bool { return strings.Contains(o.Key, "typescript-0/00000003") })
	}
	rig := active(t, acmeNS())
	for i, b := range []string{"a", "b", "c"} {
		if code := rig.put("typescript-0", i+1, b); code != 204 {
			t.Fatalf("chunk %d: %d", i+1, code)
		}
		if i == 1 {
			rig.reconcile(t) // the status names two chunks, never the third
		}
	}
	rig.restart()
	rig.st.Listed = short
	rig.r.Signals.Post(rig.session(t), func(s *broker.Signal) { s.Closed, s.Reason = true, "user" })
	unwritten := func(when string) {
		t.Helper()
		if n, p := len(rig.st.Versions(prefix+recording.ManifestKey)), rig.session(t).Status.Phase; n != 0 || p != accessv1.PhaseClosing || len(rig.ev.got) != 0 {
			t.Fatalf("%s: %d manifests, phase %q, sent %d", when, n, p, len(rig.ev.got))
		}
	}
	digest := func() string {
		if rec := rig.session(t).Status.Recording; rec != nil {
			return rec.ManifestSHA256
		}
		return ""
	}
	for i := 0; digest() == ""; i++ {
		if i == 6 {
			t.Fatalf("no digest: %+v", rig.session(t).Status)
		}
		rig.reconcile(t)
	}
	first := digest()

	rig.now = rig.now.Add(sealRetry - time.Second)
	rig.reconcile(t)
	unwritten("a second short list within sealRetry")

	// The next leader does not know when the manifest was built.
	rig.restart()
	rig.now = rig.now.Add(2 * time.Second)
	if res := rig.reconcile(t); res.RequeueAfter != sealRetry {
		t.Errorf("after a restart the next pass comes in %s, want %s", res.RequeueAfter, sealRetry)
	}
	unwritten("the first pass after a restart")

	rig.st.Listed = nil
	rig.now = rig.now.Add(sealRetry)
	rig.reconcile(t)
	unwritten("the first whole list")
	if d := digest(); d == first {
		t.Errorf("the digest of the short list stands: %s", d)
	}
	rig.now = rig.now.Add(sealRetry - time.Second)
	rig.reconcile(t)
	unwritten("a second whole list within sealRetry")
	rig.now = rig.now.Add(time.Second)
	rig.reconcile(t)
	s := rig.session(t)
	if s.Status.Phase != accessv1.PhaseClosed || rig.healthy(t).Reason != "SealedWithoutEnd" {
		t.Fatalf("phase %q, condition %+v", s.Status.Phase, rig.healthy(t))
	}
	if m, err := recording.Verify(context.Background(), rig.st, rig.signer, prefix); err != nil || len(m.Streams) != 1 || m.Streams[0].Chunks != 3 {
		t.Errorf("the sealed recording: %v, %+v", err, m.Streams)
	}
}

// TestSessionRecording_ListLacksChunks: a store that restarts answers an empty
// or a short list and no error. None ends the recording, not after an hour
// either; the condition says what is lacking, and once the list is whole the
// recording is sealed with every chunk and verifies. The last case is a
// controller restarted before the first progress write: nothing but the
// recorder's own statement and one empty list speak of the recording.
func TestSessionRecording_ListLacksChunks(t *testing.T) {
	prefix := "org/acme/2026/11/20/" + sessUID + "/"
	without := func(part string) func([]recording.Object) []recording.Object {
		return func(objs []recording.Object) []recording.Object {
			return slices.DeleteFunc(slices.Clone(objs), func(o recording.Object) bool { return strings.Contains(o.Key, part) })
		}
	}
	for _, c := range []struct {
		name, says string
		listed     func([]recording.Object) []recording.Object
		restart    bool
	}{
		{"an empty list", "the store lists 0 of the 1 chunks stored of stream screen-0", without(""), false},
		{"a stream lacks", "the store lists 0 of the 1 chunks stored of stream screen-0", without("screen-0"), false},
		{"the last chunk lacks", "the store lists 2 of the 3 chunks stored of stream typescript-0", without("typescript-0/00000003"), false},
		{"a gap", "stream typescript-0 has no chunk 2", without("typescript-0/00000002"), false},
		{"an empty list after a restart", "the store lists 0 of the 1 chunks stored of stream screen-0", without(""), true},
	} {
		rig := active(t, acmeNS())
		for i, b := range []string{"a", "b", "c"} {
			if code := rig.put("typescript-0", i+1, b); code != 204 {
				t.Fatalf("%s: chunk %d: %d", c.name, i+1, code)
			}
		}
		if code := rig.put("screen-0", 1, "4.sync;"); code != 204 {
			t.Fatalf("%s: the screen: %d", c.name, code)
		}
		if c.restart {
			rig.restart()
			if rec := rig.session(t).Status.Recording; len(rec.Streams) != 0 {
				t.Fatalf("%s: the status knows %+v", c.name, rec.Streams)
			}
		}
		rig.st.Listed = c.listed
		rig.closeStating(t, streamOf("typescript-0", "a", "b", "c"), streamOf("screen-0", "4.sync;"))
		waits := []time.Duration{0, 0, 0, 0, sealRetry, time.Hour}
		if c.restart {
			waits = waits[:4]
		}
		for _, d := range waits {
			rig.now = rig.now.Add(d)
			rig.reconcile(t)
		}
		s, h := rig.session(t), rig.healthy(t)
		if s.Status.Phase != accessv1.PhaseClosing || s.Status.Recording.State != accessv1.RecordingStreaming || h.Reason != "SealFailing" || !strings.Contains(h.Message, c.says) ||
			len(rig.st.Versions(prefix+recording.ManifestKey)) != 0 || len(rig.ev.got) != 0 {
			t.Errorf("%s: phase %q, recording %+v, condition %+v, sent %d", c.name, s.Status.Phase, s.Status.Recording, h, len(rig.ev.got))
		}
		rig.st.Listed = nil
		s = rig.closing(t)
		chunks := map[string]int64{}
		if s.Status.Recording != nil {
			for _, st := range s.Status.Recording.Streams {
				chunks[st.Name] = st.Chunks
			}
		}
		if s.Status.Phase != accessv1.PhaseClosed || rig.healthy(t).Reason != "Sealed" || !reflect.DeepEqual(chunks, map[string]int64{"typescript-0": 3, "screen-0": 1}) {
			t.Errorf("%s, then a whole one: phase %q, recording %+v, condition %+v", c.name, s.Status.Phase, s.Status.Recording, rig.healthy(t))
		}
		if _, err := recording.Verify(context.Background(), rig.st, rig.signer, prefix); err != nil {
			t.Errorf("%s: verify: %v", c.name, err)
		}
	}
}

// TestSessionRecording_ChunksStayAway: chunks that no list shows for a day are
// lost, and only then the recording is recorded failed and the session closes;
// a restart in between needs two lists sealRetryMax apart of its own.
func TestSessionRecording_ChunksStayAway(t *testing.T) {
	prefix := "org/acme/2026/11/20/" + sessUID + "/"
	rig := active(t, acmeNS())
	if code := rig.put("typescript-0", 1, "$ ls\r\n"); code != 204 {
		t.Fatalf("the chunk: %d", code)
	}
	rig.st.Remove(prefix + "typescript-0/00000001.chunk")
	rig.r.Signals.Post(rig.session(t), func(s *broker.Signal) { s.Closed, s.Reason = true, "user" })
	rig.closing(t)
	at := rig.session(t).Status.Recording.SealedAt.Time
	open := func(when string) {
		t.Helper()
		if s, h := rig.session(t), rig.healthy(t); s.Status.Phase != accessv1.PhaseClosing || h.Reason != "SealFailing" {
			t.Fatalf("%s: phase %q, condition %+v", when, s.Status.Phase, h)
		}
	}
	rig.now = at.Add(24*time.Hour - time.Second)
	rig.reconcile(t)
	open("within the day")
	rig.restart()
	rig.now = at.Add(25 * time.Hour)
	rig.reconcile(t)
	rig.reconcile(t)
	open("the first list after a restart")
	rig.now = rig.now.Add(sealRetryMax)
	s := rig.closing(t)
	if h := rig.healthy(t); s.Status.Phase != accessv1.PhaseClosed || s.Status.Recording.State != accessv1.RecordingFailed || h.Reason != "IntegrityFailed" || !strings.Contains(h.Message, "lists 0 of the 1 chunks stored") {
		t.Errorf("after the day: phase %q, recording %+v, condition %+v", s.Status.Phase, s.Status.Recording, h)
	}
}

// TestSessionRecording_ShortListWhileStreaming: a restarted controller that
// reads a short list asks for the chunks past it before it takes the first new
// one: the next chunk is stored, the last one sent again is the same write, and
// one of its number with other content is refused. A chunk the store does not
// give at all is not passed over: the next one is refused until it is back.
func TestSessionRecording_ShortListWhileStreaming(t *testing.T) {
	for _, progress := range []bool{true, false} { // written to the status before the restart
		rig := active(t, acmeNS())
		for i, b := range []string{"a", "b"} {
			if code := rig.put("typescript-0", i+1, b); code != 204 {
				t.Fatalf("chunk %d: %d", i+1, code)
			}
		}
		if progress {
			rig.reconcile(t)
			if rec := rig.session(t).Status.Recording; len(rec.Streams) != 1 || rec.Streams[0].Chunks != 2 {
				t.Fatalf("the status knows %+v", rec.Streams)
			}
		}
		rig.restart()
		rig.st.Listed = func(objs []recording.Object) []recording.Object { return objs[:min(1, len(objs))] }
		if code := rig.put("typescript-0", 2, "other"); code != 409 {
			t.Errorf("progress %v: other content as chunk 2: %d, want 409", progress, code)
		}
		if code := rig.put("typescript-0", 2, "b"); code != 204 {
			t.Errorf("progress %v: chunk 2 sent again on a list without it: %d, want 204", progress, code)
		}
		if code := rig.put("typescript-0", 3, "c"); code != 204 {
			t.Errorf("progress %v: chunk 3 on a short list: %d, want 204", progress, code)
		}
		rig.restart()
		rig.st.Listed = nil
		rig.st.Remove("org/acme/2026/11/20/" + sessUID + "/typescript-0/00000003.chunk")
		if code := rig.put("typescript-0", 4, "d"); code != 503 {
			t.Errorf("progress %v: chunk 4 on a store without chunk 3: %d, want 503", progress, code)
		}
		if code := rig.put("typescript-0", 3, "c"); code != 204 {
			t.Errorf("progress %v: chunk 3 sent again: %d, want 204", progress, code)
		}
	}
}

// TestSessionRecording_SealHoldsTheRecordersContent (SEC-637): what a close
// seals is what the recorder wrote. The cases change one thing between the
// recorder's chunks and the seal; each states what an auditor then reads.
func TestSessionRecording_SealHoldsTheRecordersContent(t *testing.T) {
	const stream = "typescript-0"
	prefix := "org/acme/2026/11/20/" + sessUID + "/"
	key := func(seq int) string { return recording.ChunkKey(prefix, stream, seq) }
	link := func(chunks ...string) map[string]string { // the metadata of the last chunk, as the ingest writes it
		return map[string]string{"chain": chainOf(stream, chunks...), "prev": chainOf(stream, chunks[:len(chunks)-1]...)}
	}
	whole := streamOf(stream, "a", "b", "c")
	for _, c := range []struct {
		name        string
		told        bool // the status names the three chunks before the restart
		change      func(*sessRig)
		stated      []accessv1.RecordingStream // nil: the recorder never states its end
		state, says string
		reason, end string
		chunks      int64
		unconfirmed int64
	}{
		{"untouched", true, nil, []accessv1.RecordingStream{whole}, "sealed", "manifest signed", "Sealed", "stated", 3, 0},
		{"stated after a restart the status knew nothing before", false, nil, []accessv1.RecordingStream{whole}, "sealed", "manifest signed", "Sealed", "stated", 3, 0},
		{"no end stated", true, nil, nil, "sealed", "never stated its end", "SealedWithoutEnd", "missing", 3, 0},
		{"a piece that differs, its values fitting", true, func(g *sessRig) { g.st.Rewrite(key(3), 0, []byte("X"), link("a", "b", "X")) },
			[]accessv1.RecordingStream{whole}, "failed", "", "IntegrityFailed", "stated", 0, 0},
		{"a piece that differs, no end stated", true, func(g *sessRig) { g.st.Rewrite(key(3), 0, []byte("X"), link("a", "b", "X")) },
			nil, "failed", "", "IntegrityFailed", "", 0, 0},
		{"the bytes of a piece in the middle", true, func(g *sessRig) { g.st.Rewrite(key(2), 0, []byte("X"), nil) },
			[]accessv1.RecordingStream{whole}, "failed", "", "IntegrityFailed", "stated", 0, 0},
		{"a piece too many after a stated end", true, func(g *sessRig) {
			_ = g.st.Put(context.Background(), key(4), []byte("d"), link("a", "b", "c", "d"), t0.Add(9000*time.Hour))
		}, []accessv1.RecordingStream{whole}, "failed", "", "IntegrityFailed", "stated", 0, 0},
		{"a write whose answer was lost", true, func(g *sessRig) {
			_ = g.st.Put(context.Background(), key(4), []byte("d"), link("a", "b", "c", "d"), t0.Add(9000*time.Hour))
		}, nil, "sealed", "never stated its end", "SealedWithoutEnd", "missing", 4, 1},
		{"two pieces past a count from before the restart, no end stated", true, func(g *sessRig) {
			_ = g.st.Put(context.Background(), key(4), []byte("d"), link("a", "b", "c", "d"), t0.Add(9000*time.Hour))
			_ = g.st.Put(context.Background(), key(5), []byte("e"), link("a", "b", "c", "d", "e"), t0.Add(9000*time.Hour))
		}, nil, "sealed", "never stated its end", "SealedWithoutEnd", "missing", 5, 2},
		{"two pieces past a differing one, no end stated", true, func(g *sessRig) {
			g.st.Rewrite(key(3), 0, []byte("X"), link("a", "b", "X"))
			_ = g.st.Put(context.Background(), key(4), []byte("d"), link("a", "b", "X", "d"), t0.Add(9000*time.Hour))
			_ = g.st.Put(context.Background(), key(5), []byte("e"), link("a", "b", "X", "d", "e"), t0.Add(9000*time.Hour))
		}, nil, "failed", "", "IntegrityFailed", "", 0, 0},
		{"a stream the recorder did not write", true, func(g *sessRig) {
			sum := chainOf("typescript-1", "x")
			_ = g.st.Put(context.Background(), recording.ChunkKey(prefix, "typescript-1", 1), []byte("x"), map[string]string{"chain": sum, "prev": chainOf("typescript-1")}, t0.Add(9000*time.Hour))
		}, []accessv1.RecordingStream{whole}, "failed", "", "IntegrityFailed", "stated", 0, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			rig := active(t, acmeNS())
			for i, b := range []string{"a", "b", "c"} {
				if code := rig.put(stream, i+1, b); code != 204 {
					t.Fatalf("chunk %d: %d", i+1, code)
				}
			}
			if c.told {
				rig.reconcile(t)
			}
			rig.restart()
			if c.change != nil {
				c.change(rig)
			}
			if c.stated != nil {
				rig.closeStating(t, c.stated...)
			} else {
				rig.r.Signals.Post(rig.session(t), func(s *broker.Signal) { s.Closed, s.Reason = true, "user" })
			}
			s, h := rig.closing(t), rig.healthy(t)
			rec := s.Status.Recording
			if s.Status.Phase != accessv1.PhaseClosed || rec.State != c.state || h.Reason != c.reason || !strings.Contains(h.Message, c.says) || rec.End != c.end {
				t.Fatalf("phase %q, recording %+v, condition %+v", s.Status.Phase, rec, h)
			}
			if c.state == "failed" {
				if n := len(rig.st.Versions(prefix + recording.ManifestKey)); n != 0 {
					t.Errorf("%d manifests of a recording that is not the recorder's", n)
				}
				return
			}
			m, err := recording.Verify(context.Background(), rig.st, rig.signer, prefix)
			if err != nil || len(m.Streams) != 1 || m.Streams[0].Chunks != c.chunks {
				t.Errorf("the sealed recording: %v, %+v", err, m.Streams)
			}
			var sealed events.RecordingSealed
			if err := json.Unmarshal(rig.ev.got[0].Data, &sealed); err != nil || sealed.EndMissing != (c.end == "missing") || sealed.Unconfirmed != c.unconfirmed {
				t.Errorf("recording_sealed: %v, end missing %v, unconfirmed %d", err, sealed.EndMissing, sealed.Unconfirmed)
			}
			if len(rec.Streams) != 1 || rec.Streams[0].Unconfirmed != c.unconfirmed || strings.Contains(h.Message, "never confirmed") != (c.unconfirmed > 0) {
				t.Errorf("the status states %+v, %q; want %d unconfirmed", rec.Streams, h.Message, c.unconfirmed)
			}
		})
	}
}

// TestSessionRecording_SealAfterARestartTheStatusLags (SEC-637): the status is
// written at most every few seconds, so a restart leaves it behind what the
// store answered for. An untouched recording is sealed whatever the status knew
// of it, also when the first list of the store lacks its newest chunks, and
// what the status had not counted is stated. Without a restart the ingest's own
// count is exact, and two chunks past it are not the recorder's.
func TestSessionRecording_SealAfterARestartTheStatusLags(t *testing.T) {
	const stream = "typescript-0"
	prefix := "org/acme/2026/11/20/" + sessUID + "/"
	bodies := []string{"a", "b", "c", "d"}
	closed := func(rig *sessRig) {
		rig.r.Signals.Post(rig.session(t), func(s *broker.Signal) { s.Closed, s.Reason = true, "user" })
	}
	sealed := func(t *testing.T, rig *sessRig, unconfirmed int64) {
		t.Helper()
		s, h := rig.closing(t), rig.healthy(t)
		rec := s.Status.Recording
		if s.Status.Phase != accessv1.PhaseClosed || rec.State != "sealed" || rec.End != "missing" || h.Reason != "SealedWithoutEnd" ||
			len(rec.Streams) != 1 || rec.Streams[0].Chunks != 4 || rec.Streams[0].Unconfirmed != unconfirmed {
			t.Fatalf("phase %q, recording %+v, condition %+v", s.Status.Phase, rec, h)
		}
		if m, err := recording.Verify(context.Background(), rig.st, rig.signer, prefix); err != nil || m.Streams[0].Chunks != 4 {
			t.Errorf("the sealed recording: %v, %+v", err, m.Streams)
		}
	}
	for known := 0; known <= 4; known++ {
		for _, short := range []bool{false, true} {
			if short && known == 4 {
				continue // a list with all the status knows lacks nothing here
			}
			t.Run(fmt.Sprintf("status knows %d of 4, short first list %v", known, short), func(t *testing.T) {
				rig := active(t, acmeNS())
				for i, b := range bodies {
					if code := rig.put(stream, i+1, b); code != 204 {
						t.Fatalf("chunk %d: %d", i+1, code)
					}
					if i+1 == known {
						rig.reconcile(t)
					}
				}
				if got := rig.session(t).Status.Recording; got != nil && len(got.Streams) == 1 && got.Streams[0].Chunks != int64(known) {
					t.Fatalf("the status knows %d chunks, the case is about %d", got.Streams[0].Chunks, known)
				}
				rig.restart()
				closed(rig)
				if short {
					rig.st.Listed = func(objs []recording.Object) []recording.Object {
						if len(objs) > max(known, 1) {
							rig.st.Listed = nil // the next list has them all
							return objs[:max(known, 1)]
						}
						return objs
					}
				}
				sealed(t, rig, int64(4-known))
			})
		}
	}
	t.Run("no restart, two chunks past the ingest's count", func(t *testing.T) {
		rig := active(t, acmeNS())
		for i, b := range bodies {
			if code := rig.put(stream, i+1, b); code != 204 {
				t.Fatalf("chunk %d: %d", i+1, code)
			}
		}
		for i, b := range []string{"e", "f"} {
			all := append(append([]string{}, bodies...), []string{"e", "f"}[:i+1]...)
			_ = rig.st.Put(context.Background(), recording.ChunkKey(prefix, stream, 5+i), []byte(b),
				map[string]string{"chain": chainOf(stream, all...), "prev": chainOf(stream, all[:len(all)-1]...)}, t0.Add(9000*time.Hour))
		}
		closed(rig)
		if s, h := rig.closing(t), rig.healthy(t); s.Status.Recording.State != "failed" || h.Reason != "IntegrityFailed" {
			t.Fatalf("recording %+v, condition %+v", s.Status.Recording, h)
		}
	})
}

// TestSessionRecording_CloseEveryCombination: the close of a session for each
// state of its recording (none, streaming, sealed, failed), each store (takes
// the seal, unavailable, lists a chunk less than it stored, holds the recording
// broken: a key that is not part of one) and each
// answer of the stream (acknowledges, refuses). Only a streaming recording is
// sealed; a store that is unavailable or short keeps the session Closing to
// try again,
// a broken recording is recorded failed and the session closes without a
// digest; nothing is recorded before its record is acknowledged.
func TestSessionRecording_CloseEveryCombination(t *testing.T) {
	prefix, earlier := "org/acme/2026/11/20/"+sessUID+"/", strings.Repeat("ab", 32)
	type want struct {
		phase, state, condition, digest string
		sent                            []string
		manifest                        bool
	}
	closedOnly, both, none := []string{"session_closed"}, []string{"recording_sealed", "session_closed"}, []string{}
	cells := map[string]want{
		"none/ok/ack": {accessv1.PhaseClosed, "none", "ChunksStored", "", closedOnly, false}, "none/ok/refuse": {accessv1.PhaseClosing, "none", "ChunksStored", "", none, false},
		"none/unavailable/ack": {accessv1.PhaseClosed, "none", "ChunksStored", "", closedOnly, false}, "none/unavailable/refuse": {accessv1.PhaseClosing, "none", "ChunksStored", "", none, false},
		"none/broken/ack": {accessv1.PhaseClosed, "none", "ChunksStored", "", closedOnly, false}, "none/broken/refuse": {accessv1.PhaseClosing, "none", "ChunksStored", "", none, false},
		"sealed/ok/ack": {accessv1.PhaseClosed, "sealed", "ChunksStored", earlier, closedOnly, false}, "sealed/ok/refuse": {accessv1.PhaseClosing, "sealed", "ChunksStored", "", none, false},
		"sealed/unavailable/ack": {accessv1.PhaseClosed, "sealed", "ChunksStored", earlier, closedOnly, false}, "sealed/unavailable/refuse": {accessv1.PhaseClosing, "sealed", "ChunksStored", "", none, false},
		"sealed/broken/ack": {accessv1.PhaseClosed, "sealed", "ChunksStored", earlier, closedOnly, false}, "sealed/broken/refuse": {accessv1.PhaseClosing, "sealed", "ChunksStored", "", none, false},
		"failed/ok/ack": {accessv1.PhaseClosed, "failed", "ChunksStored", "", closedOnly, false}, "failed/ok/refuse": {accessv1.PhaseClosing, "failed", "ChunksStored", "", none, false},
		"failed/unavailable/ack": {accessv1.PhaseClosed, "failed", "ChunksStored", "", closedOnly, false}, "failed/unavailable/refuse": {accessv1.PhaseClosing, "failed", "ChunksStored", "", none, false},
		"failed/broken/ack": {accessv1.PhaseClosed, "failed", "ChunksStored", "", closedOnly, false}, "failed/broken/refuse": {accessv1.PhaseClosing, "failed", "ChunksStored", "", none, false},
		"streaming/ok/ack":             {accessv1.PhaseClosed, "sealed", "Sealed", "stored", both, true},
		"streaming/ok/refuse":          {accessv1.PhaseClosing, "streaming", "ChunksStored", "", none, true},
		"streaming/unavailable/ack":    {accessv1.PhaseClosing, "streaming", "SealFailing", "", none, false},
		"streaming/unavailable/refuse": {accessv1.PhaseClosing, "streaming", "SealFailing", "", none, false},
		"none/short/ack":               {accessv1.PhaseClosed, "none", "ChunksStored", "", closedOnly, false},
		"none/short/refuse":            {accessv1.PhaseClosing, "none", "ChunksStored", "", none, false},
		"sealed/short/ack":             {accessv1.PhaseClosed, "sealed", "ChunksStored", earlier, closedOnly, false},
		"sealed/short/refuse":          {accessv1.PhaseClosing, "sealed", "ChunksStored", "", none, false},
		"failed/short/ack":             {accessv1.PhaseClosed, "failed", "ChunksStored", "", closedOnly, false},
		"failed/short/refuse":          {accessv1.PhaseClosing, "failed", "ChunksStored", "", none, false},
		"streaming/short/ack":          {accessv1.PhaseClosing, "streaming", "SealFailing", "", none, false},
		"streaming/short/refuse":       {accessv1.PhaseClosing, "streaming", "SealFailing", "", none, false},
		"streaming/broken/ack":         {accessv1.PhaseClosed, "failed", "IntegrityFailed", "", closedOnly, false},
		"streaming/broken/refuse":      {accessv1.PhaseClosing, "streaming", "ChunksStored", "", none, false},
	}
	n := 0
	for _, state := range []string{"none", "streaming", "sealed", "failed"} {
		for _, store := range []string{"ok", "unavailable", "short", "broken"} {
			for _, ack := range []string{"ack", "refuse"} {
				cell := state + "/" + store + "/" + ack
				w, known := cells[cell]
				if !known {
					t.Fatalf("%s: no expectation", cell)
				}
				n++
				rig := active(t, acmeNS())
				for i, b := range []string{"hello", "world"} {
					if code := rig.put("typescript-0", i+1, b); code != 204 {
						t.Fatalf("%s: chunk %d: %d", cell, i+1, code)
					}
				}
				rig.now = t0.Add(3 * time.Minute)
				rig.closeStating(t, streamOf("typescript-0", "hello", "world"))
				rig.reconcile(t)
				rig.update(t, &accessv1.AccessSession{}, sessKey, func(o client.Object) {
					rec := o.(*accessv1.AccessSession).Status.Recording
					switch state {
					case "none":
						o.(*accessv1.AccessSession).Status.Recording = nil
					case "sealed":
						rec.State, rec.ManifestSHA256 = accessv1.RecordingSealed, earlier
					case "failed":
						rec.State = accessv1.RecordingFailed
					}
				})
				switch store {
				case "unavailable":
					rig.st.Fail = errors.New("connection refused")
				case "short":
					rig.st.Remove(prefix + "typescript-0/00000001.chunk")
				case "broken":
					if err := rig.st.Put(context.Background(), prefix+"notes.txt", []byte("x"), nil, rig.now.Add(time.Hour)); err != nil {
						t.Fatal(err)
					}
				}
				if ack == "refuse" {
					rig.ev.fail = errors.New("no ack")
				}
				s := rig.closing(t)
				got := want{phase: s.Status.Phase, state: "none", condition: rig.healthy(t).Reason, sent: []string{}, manifest: len(rig.st.Versions(prefix+recording.ManifestKey)) > 0}
				if rec := s.Status.Recording; rec != nil {
					got.state = rec.State
				}
				for _, ce := range rig.ev.got {
					got.sent = append(got.sent, strings.TrimSuffix(strings.TrimPrefix(ce.Type, "io.openova.catalyst.access."), ".v1"))
					data := map[string]string{}
					_ = json.Unmarshal(ce.Data, &data)
					got.digest = data["manifestSHA256"]
				}
				if w.digest == "stored" {
					if w.digest = rig.manifestDigest(prefix); w.digest == "" {
						t.Errorf("%s: the store holds no manifest", cell)
					}
				}
				if !reflect.DeepEqual(got, w) {
					t.Errorf("%s:\n got %+v\nwant %+v", cell, got, w)
				}
				if w.condition == "SealFailing" {
					refused := rig.now.Sub(s.Status.Recording.SealedAt.Time)
					if res := rig.reconcile(t); refused > 3*time.Minute || res.RequeueAfter != sealWait(refused) {
						t.Errorf("%s: a seal the store refused for %s is tried again after %v", cell, refused, res.RequeueAfter)
					}
				}
			}
		}
	}
	if n != len(cells) {
		t.Errorf("%d cells walked, %d expected", n, len(cells))
	}
}
