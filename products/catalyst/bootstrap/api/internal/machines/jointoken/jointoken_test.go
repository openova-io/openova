package jointoken

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/apis/v1alpha1"
)

var (
	t0 = time.Date(2027, 1, 1, 8, 0, 0, 0, time.UTC)
	// joinTokenForm is what the modules of the packs and the runner accept.
	joinTokenForm = regexp.MustCompile(`^K10[0-9a-f]{64}::[a-z0-9]{6}\.[a-z0-9]{16}$`)
)

// cert makes a certificate signed by parent, or by itself.
func cert(t *testing.T, name string, parent *x509.Certificate, by ed25519.PrivateKey) (*x509.Certificate, ed25519.PrivateKey) {
	t.Helper()
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	c := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: name}, IsCA: true, BasicConstraintsValid: true,
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), SubjectKeyId: []byte(name), KeyUsage: x509.KeyUsageCertSign}
	if parent == nil {
		parent, by = c, private
	}
	der, err := x509.CreateCertificate(rand.Reader, c, parent, public, by)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return parsed, private
}

func encode(certs ...*x509.Certificate) []byte {
	var out []byte
	for _, c := range certs {
		out = append(out, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.Raw})...)
	}
	return out
}

func sum(b []byte) string {
	d := sha256.Sum256(b)
	return hex.EncodeToString(d[:])
}

// The hash is the one a K3s agent works out from what the server shows it: of
// one certificate the file itself, of a bundle the root the first one leads to.
func TestTheHashOfTheClusterIsTheOneK3sWorksOut(t *testing.T) {
	root, rootKey := cert(t, "root", nil, nil)
	middle, middleKey := cert(t, "middle", root, rootKey)
	server, _ := cert(t, "server", middle, middleKey)
	other, _ := cert(t, "other", nil, nil)
	for name, tt := range map[string]struct {
		bundle []byte
		want   string
	}{
		"one certificate":            {encode(root), sum(encode(root))},
		"a bundle":                   {encode(server, middle, root), sum(root.Raw)},
		"a bundle in another order":  {encode(server, root, middle), sum(root.Raw)},
		"a bundle without its root":  {encode(server, other), sum(encode(server, other))},
		"text before the first one":  {append([]byte("comment\n"), encode(root)...), sum(append([]byte("comment\n"), encode(root)...))},
		"no certificate at all":      {[]byte("nothing"), ""},
		"a certificate that is none": {pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("x")}), ""},
	} {
		got, err := hashCA(tt.bundle)
		if got != tt.want || (err != nil) != (tt.want == "") {
			t.Errorf("%s: %q, %v; want %q", name, got, err, tt.want)
		}
	}
}

// world is a region: its API server with a clock of the test.
type world struct {
	t    *testing.T
	c    client.Client
	ca   []byte
	mu   sync.Mutex
	now  time.Time
	fail func(verb string, o client.Object) error // nil: every call is carried out
	// hook runs before a call is carried out.
	hook   func(verb string, o client.Object)
	events *record.FakeRecorder
}

func newWorld(t *testing.T, objects ...client.Object) *world {
	t.Helper()
	root, _ := cert(t, "root", nil, nil)
	w := &world{t: t, now: t0, ca: encode(root), events: record.NewFakeRecorder(100)}
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	for _, k := range []schema.GroupVersionKind{workspaces.GroupVersion().WithKind("Workspace"), v1alpha1.MachineWorkerKind} {
		scheme.AddKnownTypeWithName(k, &unstructured.Unstructured{})
		scheme.AddKnownTypeWithName(k.GroupVersion().WithKind(k.Kind+"List"), &unstructured.UnstructuredList{})
	}
	worker := &unstructured.Unstructured{}
	worker.SetGroupVersionKind(v1alpha1.MachineWorkerKind)
	call := func(verb string, o client.Object) error {
		w.mu.Lock()
		hook, fail := w.hook, w.fail
		w.mu.Unlock()
		if hook != nil {
			hook(verb, o)
		}
		if fail != nil {
			return fail(verb, o)
		}
		return nil
	}
	w.c = fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).WithStatusSubresource(worker).WithInterceptorFuncs(interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.CreateOption) error {
			var set client.CreateOptions
			set.ApplyOptions(opts)
			if len(set.DryRun) > 0 {
				// The API server answers a try for a name that is taken with
				// AlreadyExists; the client of the tests does not.
				if err := call("try", o); err != nil {
					return err
				}
				if err := c.Get(ctx, client.ObjectKeyFromObject(o), &corev1.Secret{}); err == nil {
					return apierrors.NewAlreadyExists(schema.GroupResource{Resource: "secrets"}, o.GetName())
				}
				return nil
			}
			if err := call("create", o); err != nil {
				return err
			}
			return c.Create(ctx, o, opts...)
		},
		Update: func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.UpdateOption) error {
			if err := call("update", o); err != nil {
				return err
			}
			return c.Update(ctx, o, opts...)
		},
		Delete: func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.DeleteOption) error {
			if err := call("delete", o); err != nil {
				return err
			}
			return c.Delete(ctx, o, opts...)
		},
		SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, o client.Object, opts ...client.SubResourceUpdateOption) error {
			if err := call(sub, o); err != nil {
				return err
			}
			return c.SubResource(sub).Update(ctx, o, opts...)
		},
	}).Build()
	return w
}

func (w *world) cluster() Cluster {
	return Cluster{Client: w.c, CA: func() ([]byte, error) { return w.ca, nil }, Now: func() time.Time { return w.now }}
}

func (w *world) pools() *Pools {
	return &Pools{Cluster: w.cluster(), Reader: w.c, Events: w.events}
}

// pass is one look of the maker; failing says whether it must end with an error.
func (w *world) pass(failing bool) {
	w.t.Helper()
	if err := w.pools().Pass(context.Background()); (err != nil) != failing {
		w.t.Fatalf("the look ended with %v, want an error: %v", err, failing)
	}
}

func (w *world) record() Record {
	w.t.Helper()
	cm := &corev1.ConfigMap{}
	if err := w.c.Get(context.Background(), types.NamespacedName{Namespace: Namespace, Name: RecordConfigMap}, cm); err != nil {
		w.t.Fatal(err)
	}
	r, err := ParseRecord(cm)
	if err != nil {
		w.t.Fatal(err)
	}
	return r
}

// given is the token the pools read, with its id; "" when there is none.
func (w *world) given() (id, text string, end time.Time) {
	w.t.Helper()
	s := &corev1.Secret{}
	err := w.c.Get(context.Background(), types.NamespacedName{Namespace: Namespace, Name: PoolSecret}, s)
	if apierrors.IsNotFound(err) {
		return "", "", time.Time{}
	}
	if err != nil {
		w.t.Fatal(err)
	}
	t, ok := published(s)
	if !ok {
		w.t.Fatal("the Secret of the pools holds no token")
	}
	return t.ID, string(s.Data[TokenKey]), t.ExpiresAt.Time
}

// living are the tokens the cluster has, by id; the ended ones are taken out
// by K3s itself, which this world does not do.
func (w *world) living() map[string]corev1.Secret {
	w.t.Helper()
	list := &corev1.SecretList{}
	if err := w.c.List(context.Background(), list, client.InNamespace("kube-system")); err != nil {
		w.t.Fatal(err)
	}
	out := map[string]corev1.Secret{}
	for _, s := range list.Items {
		out[strings.TrimPrefix(s.Name, secretPrefix)] = s
	}
	return out
}

// joins reports whether the cluster lets a machine in with the token now.
func (w *world) joins(text string) bool {
	w.t.Helper()
	_, creds, _ := strings.Cut(text, "::")
	id, secret, _ := strings.Cut(creds, ".")
	s, ok := w.living()[id]
	if !ok || string(s.Data["token-secret"]) != secret || text[3:67] != sum(w.ca) {
		return false
	}
	end, err := time.Parse(time.RFC3339, string(s.Data["expiration"]))
	return err == nil && w.now.Before(end)
}

func (w *world) events4(reason string) int {
	n := 0
	for len(w.events.Events) > 0 {
		if strings.Contains(<-w.events.Events, reason) {
			n++
		}
	}
	return n
}

func workspace(name string, secrets ...string) *unstructured.Unstructured {
	var env []any
	for _, s := range secrets {
		env = append(env, map[string]any{"name": "TF_VAR_x", "secretKeyRef": map[string]any{"name": s, "key": TokenKey}})
	}
	u := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"forProvider": map[string]any{"env": env}}}}
	u.SetGroupVersionKind(workspaces.GroupVersion().WithKind("Workspace"))
	u.SetNamespace(Namespace)
	u.SetName(name)
	return u
}

func TestAPoolWithBoundsGetsATokenThatEnds(t *testing.T) {
	w := newWorld(t, workspace("fixed", "k3s-join"))
	w.pass(false)
	if id, _, _ := w.given(); id != "" || len(w.living()) != 0 {
		t.Fatal("a token was made and no pool with bounds wants one")
	}
	if ok, why := w.record().Ready(w.now); !ok {
		t.Errorf("a region whose maker works does not offer bounds: %s", why)
	}
	if err := w.c.Create(context.Background(), workspace("scaled", "k3s-join", PoolSecret)); err != nil {
		t.Fatal(err)
	}
	w.pass(false)
	id, text, end := w.given()
	if !joinTokenForm.MatchString(text) || !w.joins(text) || !end.Equal(t0.Add(PoolLife)) {
		t.Fatalf("the pools got a token that ends at %s and joins: %v", end, w.joins(text))
	}
	s := w.living()[id]
	if s.Type != corev1.SecretTypeBootstrapToken || string(s.Data["expiration"]) != end.Format(time.RFC3339) ||
		string(s.Data["auth-extra-groups"]) != nodeGroup || string(s.Data["usage-bootstrap-authentication"]) != "true" || s.Labels[labelManagedBy] != ManagedBy {
		t.Errorf("the cluster knows the token as %s %v", s.Type, s.Labels)
	}
	if r := w.record(); len(r.Tokens) != 1 || r.Tokens[0].ID != id || !r.Expires().Equal(end) {
		t.Errorf("the record is %+v", r)
	}
	// A look that finds all well writes nothing but, every ten minutes, that it was there.
	w.fail = func(verb string, o client.Object) error {
		if verb != "try" {
			t.Errorf("a look that finds all well carries out %s of %s", verb, o.GetName())
		}
		return nil
	}
	w.now = w.now.Add(seenEvery - time.Second)
	w.pass(false)
	w.fail = nil
	w.now = w.now.Add(time.Second)
	w.pass(false)
	if !w.record().SeenAt.Time.Equal(w.now) {
		t.Errorf("the record was last seen at %s, it is %s", w.record().SeenAt, w.now)
	}
}

// Over three days, whatever minute a machine starts in, the token it is given
// then is good, and still is after the time the cloud's start data may be old.
func TestEveryMachineStartsWithATokenThatIsGood(t *testing.T) {
	w := newWorld(t, workspace("scaled", PoolSecret))
	w.pass(false)
	_, startData, _ := w.given()
	seen := map[string]bool{}
	for minute := range 3 * 24 * 60 {
		if minute%10 == 9 { // the provider looks every ten minutes
			_, startData, _ = w.given()
		}
		before, old, _ := w.given()
		w.now = w.now.Add(time.Minute)
		w.pass(false)
		if !w.joins(startData) {
			t.Fatalf("minute %d: a machine that starts now is refused", minute)
		}
		id, _, end := w.given()
		if id != before && !w.joins(old) {
			t.Fatalf("minute %d: the renewal took the earlier token away", minute)
		}
		if left := end.Sub(w.now); left < PoolRenew-poolLook {
			t.Fatalf("minute %d: the newest token has %s left", minute, left)
		}
		if n := len(w.living()); n > 2 {
			t.Fatalf("minute %d: %d tokens are kept", minute, n)
		}
		seen[id] = true
	}
	if len(seen) < 6 || len(seen) > 8 {
		t.Errorf("%d tokens in three days", len(seen))
	}
}

func TestAnEndedTokenIsTakenOut(t *testing.T) {
	w := newWorld(t, workspace("scaled", PoolSecret))
	w.pass(false)
	first, text, _ := w.given()
	w.now = w.now.Add(PoolLife - PoolRenew)
	w.pass(false)
	if second, _, _ := w.given(); second == first || !w.joins(text) {
		t.Fatalf("after half of its life the token is %s (was %s), the earlier one good: %v", second, first, w.joins(text))
	}
	w.now = t0.Add(PoolLife - time.Second)
	w.pass(false)
	if !w.joins(text) {
		t.Error("the token was taken out before its end")
	}
	w.now = t0.Add(PoolLife)
	if w.joins(text) {
		t.Error("the token opens after its end")
	}
	w.pass(false)
	if _, there := w.living()[first]; there || slices.ContainsFunc(w.record().Tokens, sameID(first)) {
		t.Error("the ended token is still there")
	}
}

// Whatever step a renewal breaks off at, the pools keep a token that is good,
// it is told, and the next look leaves nothing behind.
func TestABrokenRenewalTakesNothingAway(t *testing.T) {
	leak := regexp.MustCompile(`[a-z0-9]{6}\.[a-z0-9]{16}`)
	for name, step := range map[string]struct{ verb, object string }{
		"the record":             {"update", RecordConfigMap},
		"the token":              {"create", secretPrefix},
		"the Secret of the pool": {"update", PoolSecret},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t, workspace("scaled", PoolSecret))
			w.pass(false)
			first, text, _ := w.given()
			w.now = w.now.Add(PoolLife - PoolRenew)
			w.fail = func(verb string, o client.Object) error {
				if verb == step.verb && strings.HasPrefix(o.GetName(), step.object) {
					b, _ := json.Marshal(o)
					secret, _ := o.(*corev1.Secret)
					if secret != nil && secret.Data["token-secret"] != nil {
						b = append(b, " "+string(secret.Data["token-id"])+"."+string(secret.Data["token-secret"])...)
					}
					return apierrors.NewInternalError(errors.New("refused: " + string(b)))
				}
				return nil
			}
			for range 5 {
				err := w.pools().Pass(context.Background())
				if err == nil || leak.MatchString(err.Error()) {
					t.Fatalf("the look ended with %v", err)
				}
				if step.object != RecordConfigMap && strings.Contains(err.Error(), "refused") {
					t.Errorf("the error holds the text of the API server, which can hold the object: %v", err)
				}
				w.now = w.now.Add(time.Minute)
			}
			if id, _, _ := w.given(); id != first || !w.joins(text) {
				t.Fatal("the pools lost their token to a renewal that broke off")
			}
			if step.object != RecordConfigMap {
				if ok, why := w.record().Ready(w.now); ok || why == "" {
					t.Error("the record says that all is well")
				}
				if n := w.events4("JoinTokenNotRenewed"); n == 0 || n > 5 {
					t.Errorf("%d events tell it", n)
				}
			}
			w.fail = nil
			w.pass(false)
			w.pass(false)
			if id, now, _ := w.given(); id == first || !w.joins(now) || len(w.living()) != 2 || w.record().Problem != "" {
				t.Errorf("after the renewal %d tokens are there and the record is %+v", len(w.living()), w.record())
			}
		})
	}
}

// Two makers at once: one loses the write of the record and makes nothing. The
// loser of a race that began earlier is put right by the next look.
func TestTwoMakersLeaveOneToken(t *testing.T) {
	w := newWorld(t, workspace("scaled", PoolSecret))
	w.pass(false)
	first, text, _ := w.given()
	w.now = w.now.Add(PoolLife - PoolRenew)
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = w.pools().Pass(context.Background()) // the losers end with an error
		}()
	}
	wg.Wait()
	w.pass(false)
	w.pass(false)
	id, now, _ := w.given()
	if id == first || !w.joins(now) || !w.joins(text) || len(w.living()) != 2 || len(w.record().Tokens) != 2 {
		t.Errorf("%d tokens are there, the record is %+v", len(w.living()), w.record())
	}

	// The second one looks between the two writes of the first.
	w = newWorld(t, workspace("scaled", PoolSecret))
	w.pass(false)
	w.now = w.now.Add(PoolLife - PoolRenew)
	looked := false
	w.hook = func(verb string, o client.Object) {
		if verb == "update" && o.GetName() == PoolSecret && !looked {
			looked = true
			if err := w.pools().Pass(context.Background()); err != nil {
				t.Errorf("the second maker: %v", err)
			}
		}
	}
	_ = w.pools().Pass(context.Background())
	w.hook = nil
	w.pass(false)
	w.pass(false)
	if _, now, _ := w.given(); !w.joins(now) || len(w.living()) != 2 {
		t.Errorf("%d tokens are there, and the one the pools have joins: %v", len(w.living()), w.joins(now))
	}

	// The second one looks when the first has written its id down and has not made
	// the token yet: no record names that token any more.
	w = newWorld(t, workspace("scaled", PoolSecret))
	w.pass(false)
	w.now = w.now.Add(PoolLife - PoolRenew)
	looked = false
	w.hook = func(verb string, o client.Object) {
		if verb == "create" && strings.HasPrefix(o.GetName(), secretPrefix) && !looked {
			looked = true
			if err := w.pools().Pass(context.Background()); err != nil {
				t.Errorf("the second maker: %v", err)
			}
		}
	}
	_ = w.pools().Pass(context.Background())
	w.hook = nil
	w.pass(false)
	if _, now, _ := w.given(); !looked || !w.joins(now) || len(w.living()) != 2 {
		t.Errorf("looked %v: %d tokens are there, and the one the pools have joins: %v", looked, len(w.living()), w.joins(now))
	}

	// Both wrote their ids down and one was given to the pools: the other goes,
	// wherever it stands in the record. The earlier token stays.
	for _, last := range []bool{false, true} {
		w = newWorld(t, workspace("scaled", PoolSecret))
		w.pass(false)
		_, text, _ = w.given()
		w.now = w.now.Add(PoolLife - PoolRenew)
		w.pass(false)
		_, now, end := w.given()
		other := newToken(end)
		if err := w.cluster().store(context.Background(), other, ""); err != nil {
			t.Fatal(err)
		}
		cm := &corev1.ConfigMap{}
		if err := w.c.Get(context.Background(), client.ObjectKey{Namespace: Namespace, Name: RecordConfigMap}, cm); err != nil {
			t.Fatal(err)
		}
		r := w.record()
		at := 1
		if last {
			at = 2
		}
		r.Tokens = slices.Insert(r.Tokens, at, RecordToken{ID: other.id, ExpiresAt: metav1.NewTime(other.end)})
		b, _ := json.Marshal(r)
		cm.Data[RecordKey] = string(b)
		if err := w.c.Update(context.Background(), cm); err != nil {
			t.Fatal(err)
		}
		w.pass(false)
		if !w.joins(now) || !w.joins(text) || len(w.living()) != 2 || len(w.record().Tokens) != 2 {
			t.Errorf("last %v: %d tokens are there, the record is %+v", last, len(w.living()), w.record())
		}
	}

	// The second one writes the record first: the other makes nothing, and that
	// is no failure a person has to hear of.
	w = newWorld(t, workspace("scaled", PoolSecret))
	w.pass(false)
	w.now = w.now.Add(PoolLife - PoolRenew)
	looked = false
	w.hook = func(verb string, o client.Object) {
		if verb == "update" && o.GetName() == RecordConfigMap && !looked {
			looked = true
			if err := w.pools().Pass(context.Background()); err != nil {
				t.Errorf("the second maker: %v", err)
			}
		}
	}
	if err := w.pools().Pass(context.Background()); err == nil || len(w.living()) != 2 || w.events4("JoinTokenNotRenewed") != 0 {
		t.Errorf("the slower maker ended with %v; %d tokens are there", err, len(w.living()))
	}
}

func TestATokenIsTakenBackBeforeItsEnd(t *testing.T) {
	w := newWorld(t, workspace("scaled", PoolSecret))
	w.pass(false)
	first, text, _ := w.given()
	// One token, with K3s's own command.
	if err := w.c.Delete(context.Background(), &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: secretPrefix + first}}); err != nil {
		t.Fatal(err)
	}
	w.pass(false)
	second, now, _ := w.given()
	if second == first || w.joins(text) || !w.joins(now) {
		t.Fatal("the pools do not get another token for the one that was taken back")
	}
	// Every token of the pools, by their Secret, also with the earlier one alive.
	w.now = w.now.Add(PoolLife - PoolRenew)
	w.pass(false)
	_, newest, _ := w.given()
	if err := w.c.Delete(context.Background(), &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: Namespace, Name: PoolSecret}}); err != nil {
		t.Fatal(err)
	}
	w.fail = func(verb string, _ client.Object) error {
		if verb == "delete" {
			return apierrors.NewServiceUnavailable("later")
		}
		return nil
	}
	w.pass(true)
	if id, _, _ := w.given(); id != "" {
		t.Fatal("a new token hides that the earlier ones could not be taken back")
	}
	w.fail = nil
	w.pass(false)
	if _, last, _ := w.given(); w.joins(now) || w.joins(newest) || !w.joins(last) || len(w.living()) != 1 {
		t.Errorf("%d tokens are there after all were taken back", len(w.living()))
	}
}

func TestTheTokensGoWithTheLastPool(t *testing.T) {
	w := newWorld(t, workspace("scaled", PoolSecret))
	w.pass(false)
	first, text, _ := w.given()
	if err := w.c.Delete(context.Background(), workspace("scaled")); err != nil {
		t.Fatal(err)
	}
	w.pass(false)
	// A Workspace that is made anew within the time finds its token.
	if !w.joins(text) {
		t.Fatal("the token went with the first look without a pool")
	}
	w.now = w.now.Add(poolIdle)
	w.pass(false)
	if id, _, _ := w.given(); id != "" || len(w.living()) != 0 || len(w.record().Tokens) != 0 {
		t.Errorf("the pools' token %s stays without a pool (%d in the cluster)", first, len(w.living()))
	}
}

// The list of the Workspaces decides whether tokens go: what is not an answer
// takes none away, and a region without the kind has no pools.
func TestAListThatFailsTakesNothingAway(t *testing.T) {
	w := newWorld(t, workspace("scaled", PoolSecret))
	w.pass(false)
	_, text, _ := w.given()
	for name, tt := range map[string]struct {
		err  error
		told bool
	}{
		"not reached": {errors.New("connection refused"), true},
		"no kind":     {&meta.NoKindMatchError{GroupKind: workspaces.GroupKind()}, false},
	} {
		p := w.pools()
		p.Reader = failingList{w.c, tt.err}
		if err := p.Pass(context.Background()); (err != nil) != tt.told {
			t.Errorf("%s: %v", name, err)
		}
		if got := w.record().Problem != ""; got != tt.told || !w.joins(text) {
			t.Errorf("%s: the record tells it: %v; the token is good: %v", name, got, w.joins(text))
		}
	}
}

type failingList struct {
	client.Reader
	err error
}

func (f failingList) List(context.Context, client.ObjectList, ...client.ListOption) error {
	return f.err
}

func TestALostRecordIsWrittenAnew(t *testing.T) {
	w := newWorld(t, workspace("scaled", PoolSecret))
	w.pass(false)
	first, _, end := w.given()
	cm := &corev1.ConfigMap{}
	if err := w.c.Get(context.Background(), types.NamespacedName{Namespace: Namespace, Name: RecordConfigMap}, cm); err != nil {
		t.Fatal(err)
	}
	for _, data := range []map[string]string{nil, {RecordKey: "{"}, {RecordKey: "{}"}} {
		cm.Data = data
		if err := w.c.Update(context.Background(), cm); err != nil {
			t.Fatal(err)
		}
		w.pass(false)
		if id, _, _ := w.given(); id != first || len(w.record().Tokens) != 1 || !w.record().Expires().Equal(end) {
			t.Errorf("with %v the record became %+v, and the token %s", data, w.record(), id)
		}
		if err := w.c.Get(context.Background(), types.NamespacedName{Namespace: Namespace, Name: RecordConfigMap}, cm); err != nil {
			t.Fatal(err)
		}
	}
}

func TestBoundsAreOfferedOnlyWhileTheMakerWorks(t *testing.T) {
	seen := metav1.NewTime(t0)
	for _, tt := range []struct {
		r     Record
		after time.Duration
		want  bool
	}{
		{Record{SeenAt: seen}, RecordFresh, true},
		{Record{SeenAt: seen}, RecordFresh + time.Second, false},
		{Record{SeenAt: seen, Problem: "the API server answered 403 Forbidden"}, 0, false},
		{Record{}, 0, false},
	} {
		if got, why := tt.r.Ready(t0.Add(tt.after)); got != tt.want || (why == "") != tt.want {
			t.Errorf("%+v after %s: %v %q, want %v", tt.r, tt.after, got, why, tt.want)
		}
	}
}

// vault is the store of the entries, one path.
type vault struct {
	version int64
	alive   map[int64]string
	fail    string
}

func (v *vault) step(name string) error {
	if v.fail == name {
		return errors.New("openbao: " + name + ": status 503")
	}
	return nil
}

func (v *vault) Current(context.Context, string) (int64, bool, error) {
	return v.version, v.alive[v.version] != "", v.step("current")
}

func (v *vault) Write(_ context.Context, path string, cas int64, data map[string]string) error {
	if err := v.step("write"); err != nil {
		return err
	}
	if cas != v.version || path != "machine-ops/sa/mr-catalyst-infra/join-given-1/j1" && !strings.HasSuffix(path, "/j1") {
		return errors.New("check-and-set")
	}
	v.version++
	v.alive[v.version] = data[TokenKey]
	return nil
}

func (v *vault) Destroy(_ context.Context, _ string, version int64) error {
	if err := v.step("destroy"); err != nil {
		return err
	}
	delete(v.alive, version)
	return nil
}

func machineWorker(asked bool) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"machineRef": map[string]any{"namespace": Namespace, "name": "given-1"}}}}
	u.SetGroupVersionKind(v1alpha1.MachineWorkerKind)
	u.SetNamespace(Namespace)
	u.SetName("worker-a")
	if asked {
		u.Object["status"] = map[string]any{"joinRequestedAt": t0.Format(time.RFC3339)}
	}
	return u
}

func (w *world) ask(asked bool) {
	w.t.Helper()
	u := machineWorker(false)
	if err := w.c.Get(context.Background(), client.ObjectKeyFromObject(u), u); err != nil {
		w.t.Fatal(err)
	}
	if asked {
		_ = unstructured.SetNestedField(u.Object, w.now.Format(time.RFC3339), "status", "joinRequestedAt")
	} else {
		unstructured.RemoveNestedField(u.Object, "status", "joinRequestedAt")
	}
	if err := w.c.Status().Update(context.Background(), u); err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) grant() *v1alpha1.WorkerGrant {
	w.t.Helper()
	u := machineWorker(false)
	if err := w.c.Get(context.Background(), client.ObjectKeyFromObject(u), u); err != nil {
		w.t.Fatal(err)
	}
	m, err := v1alpha1.MachineWorkerFromUnstructured(u)
	if err != nil {
		w.t.Fatal(err)
	}
	return m.Status.Grant
}

func TestAMachineGetsOneTokenAndItIsTakenBack(t *testing.T) {
	w := newWorld(t, machineWorker(false))
	v := &vault{alive: map[int64]string{}}
	r := &Workers{Cluster: w.cluster(), Vault: v, Events: w.events}
	step := func() {
		t.Helper()
		if _, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: client.ObjectKeyFromObject(machineWorker(false))}); err != nil {
			t.Fatal(err)
		}
	}
	step()
	if len(w.living()) != 0 || v.version != 0 {
		t.Fatal("a token was made that nobody asked for")
	}
	w.ask(true)
	step()
	step()
	step()
	g := w.grant()
	if g == nil || g.Version != 1 || !g.ExpiresAt.Time.Equal(t0.Add(WorkerLife)) || len(w.living()) != 1 || v.version != 1 {
		t.Fatalf("the grant is %+v with %d tokens and %d entries", g, len(w.living()), v.version)
	}
	text := v.alive[1]
	if !joinTokenForm.MatchString(text) || !w.joins(text) || !strings.Contains(text, "::"+g.TokenID+".") {
		t.Error("the entry does not hold the token of the grant")
	}
	w.ask(false)
	step()
	if w.joins(text) || len(v.alive) != 0 || w.grant() != nil {
		t.Errorf("the token joins: %v, %d entries live, the grant is %+v", w.joins(text), len(v.alive), w.grant())
	}
	// A retry has a secret of its own: the earlier one opens nothing.
	w.ask(true)
	step()
	if g := w.grant(); g.Version != 2 || v.alive[2] == text || w.joins(text) || !w.joins(v.alive[2]) {
		t.Errorf("the retry got %+v", g)
	}
	// The order goes: whatever the status asks for, the token goes.
	u := machineWorker(false)
	if err := w.c.Get(context.Background(), client.ObjectKeyFromObject(u), u); err != nil {
		t.Fatal(err)
	}
	u.SetFinalizers([]string{v1alpha1.WorkerFinalizer})
	if err := w.c.Update(context.Background(), u); err != nil {
		t.Fatal(err)
	}
	if err := w.c.Delete(context.Background(), u); err != nil {
		t.Fatal(err)
	}
	step()
	step()
	if len(w.living())+len(v.alive) != 0 || w.grant() != nil {
		t.Error("the token of a worker that goes lives on")
	}
}

// The runbook, section 2.47, ends every token by this label: the one of the
// pools and the one of a machine carry it. That the section names it is held
// by tests/e2e/bootstrap-kit/join_token_runbook_cld607_test.go.
func TestEveryTokenHasTheLabelTheRunbookDeletesBy(t *testing.T) {
	const runbook = "app.kubernetes.io/managed-by=machine-controller-join-tokens"
	if got := labelManagedBy + "=" + ManagedBy; got != runbook {
		t.Errorf("the maker labels its tokens %s, the runbook deletes by %s", got, runbook)
	}
	w := newWorld(t, workspace("scaled", PoolSecret), machineWorker(true))
	w.pass(false)
	r := &Workers{Cluster: w.cluster(), Vault: &vault{alive: map[int64]string{}}, Events: w.events}
	if _, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: client.ObjectKeyFromObject(machineWorker(false))}); err != nil {
		t.Fatal(err)
	}
	_, ofPools, _ := w.given()
	ofMachine := r.Vault.(*vault).alive[1]
	if len(w.living()) != 2 || !w.joins(ofPools) || !w.joins(ofMachine) {
		t.Fatalf("%d tokens live, want the one of the pools and the one of the machine", len(w.living()))
	}
	// The first command of the runbook's step.
	name, value, _ := strings.Cut(runbook, "=")
	if err := w.c.DeleteAllOf(context.Background(), &corev1.Secret{}, client.InNamespace("kube-system"), client.MatchingLabels{name: value}); err != nil {
		t.Fatal(err)
	}
	if len(w.living()) != 0 || w.joins(ofPools) || w.joins(ofMachine) {
		t.Errorf("%d tokens live after all were deleted by the label", len(w.living()))
	}
}

// Without a store no token is made, and the order says why.
func TestNoTokenIsMadeThatHasNoPlace(t *testing.T) {
	w := newWorld(t, machineWorker(true))
	r := &Workers{Cluster: w.cluster(), Events: w.events}
	if _, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: client.ObjectKeyFromObject(machineWorker(false))}); err == nil || w.events4("OpenBao") != 1 {
		t.Errorf("the making ended with %v", err)
	}
	if len(w.living()) != 0 || w.grant() != nil {
		t.Error("a token was made that no machine can get")
	}
}

// Whatever step the making breaks off at, the next steps end what was made and
// one token is there.
func TestABrokenMakingLeavesOneToken(t *testing.T) {
	for name, broken := range map[string]func(w *world, v *vault){
		"the grant":       func(w *world, _ *vault) { w.fail = failOnce("status", 1) },
		"the token":       func(w *world, _ *vault) { w.fail = failOnce("create", 1) },
		"the versions":    func(_ *world, v *vault) { v.fail = "current" },
		"the entry":       func(_ *world, v *vault) { v.fail = "write" },
		"the version":     func(w *world, _ *vault) { w.fail = failOnce("status", 2) },
		"the certificate": func(w *world, _ *vault) { w.ca = nil },
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t, machineWorker(true))
			ca := w.ca
			v := &vault{alive: map[int64]string{}}
			r := &Workers{Cluster: w.cluster(), Vault: v, Events: w.events}
			req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(machineWorker(false))}
			broken(w, v)
			if _, err := r.Reconcile(context.Background(), req); err == nil {
				t.Fatal("the making did not break off")
			}
			if w.events4("JoinTokenFailed") != 1 {
				t.Error("nothing tells it")
			}
			w.fail, v.fail, w.ca = nil, "", ca
			for range 3 {
				if _, err := r.Reconcile(context.Background(), req); err != nil {
					t.Fatal(err)
				}
			}
			g := w.grant()
			if g == nil || g.Version != v.version || len(w.living()) != 1 || len(v.alive) != 1 || !w.joins(v.alive[g.Version]) {
				t.Errorf("the grant is %+v with %d tokens and the entries %d", g, len(w.living()), len(v.alive))
			}
		})
	}
}

// failOnce refuses the nth call of the verb.
func failOnce(verb string, nth int) func(string, client.Object) error {
	return func(got string, _ client.Object) error {
		if got == verb {
			if nth--; nth == 0 {
				return apierrors.NewServiceUnavailable("later")
			}
		}
		return nil
	}
}
