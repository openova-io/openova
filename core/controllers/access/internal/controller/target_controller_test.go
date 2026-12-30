package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	accessv1 "github.com/openova-io/openova/core/controllers/access/api/v1alpha1"
)

// fakeRoles records the calls the controller makes to OpenBao and answers
// each with the error it is given.
type fakeRoles struct {
	writeErr, deleteErr error
	calls               []string
	payload             any
}

func (f *fakeRoles) Write(_ context.Context, path string, in any) error {
	f.calls, f.payload = append(f.calls, "write "+path), in
	return f.writeErr
}

func (f *fakeRoles) Delete(_ context.Context, path string) error {
	f.calls = append(f.calls, "delete "+path)
	return f.deleteErr
}

// apiCopy reads a target untyped the way the API server holds one that Git
// declares with an explicit empty host key and no reviewer group: values a
// typed AccessTarget cannot carry, since its omitempty fields drop them.
type apiCopy struct{ client.Reader }

func (a apiCopy) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if err := a.Reader.Get(ctx, key, obj, opts...); err != nil {
		return err
	}
	if u, ok := obj.(*unstructured.Unstructured); ok && u.GetKind() == "AccessTarget" {
		if _, ssh, _ := unstructured.NestedMap(u.Object, "spec", "ssh"); ssh {
			_ = unstructured.SetNestedField(u.Object, "", "spec", "ssh", "hostKey")
		}
		_ = unstructured.SetNestedSlice(u.Object, []any{}, "spec", "policy", "recording", "reviewerGroups")
	}
	return nil
}

// writerLock refuses an update of a target whose spec is not the one stored,
// as the admission policy access-kinds-writers does for the controller.
func writerLock(ctx context.Context, c client.WithWatch, obj client.Object) error {
	if _, typed := obj.(*accessv1.AccessTarget); !typed && obj.GetObjectKind().GroupVersionKind().Kind != "AccessTarget" {
		return nil
	}
	sent, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
	if u, ok := obj.(*unstructured.Unstructured); ok {
		sent, err = u.Object, nil
	}
	stored := &unstructured.Unstructured{}
	stored.SetGroupVersionKind(accessv1.GroupVersion.WithKind("AccessTarget"))
	if err == nil {
		err = apiCopy{c}.Get(ctx, client.ObjectKeyFromObject(obj), stored)
	}
	if err == nil && !reflect.DeepEqual(sent["spec"], stored.Object["spec"]) {
		err = apierrors.NewForbidden(accessv1.GroupVersion.WithResource("accesstargets").GroupResource(), obj.GetName(),
			errors.New("AccessTarget may be written only by Git through the Catalyst API"))
	}
	return err
}

// finalizersOnly says why patch, of a target, is not a merge patch of
// metadata.finalizers and metadata.resourceVersion alone, or nil.
func finalizersOnly(obj client.Object, patch client.Patch) error {
	if _, typed := obj.(*accessv1.AccessTarget); !typed {
		return nil
	}
	raw, err := patch.Data(obj)
	if err != nil {
		return err
	}
	var body map[string]map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		return fmt.Errorf("the patch %s is not an object of objects: %w", raw, err)
	}
	keys := []string{}
	for k, v := range body {
		for kk := range v {
			keys = append(keys, k+"."+kk)
		}
	}
	slices.Sort(keys)
	if patch.Type() != types.MergePatchType || !slices.Equal(keys, []string{"metadata.finalizers", "metadata.resourceVersion"}) {
		return fmt.Errorf("a %s patch %s; want a merge patch of metadata.finalizers and metadata.resourceVersion alone", patch.Type(), raw)
	}
	return nil
}

// targetRig is a target reconciler on a fake client that counts the creates,
// and the updates and patches of objects (not of a status), and fails them
// with the errors it is given. Its reader is apiCopy, an update that changes
// the spec of a target is refused (writerLock), and a patch of a target that
// is not a merge patch of metadata.finalizers alone (with the resource
// version) fails the test.
type targetRig struct {
	c                    client.Client
	r                    *TargetReconciler
	roles                *fakeRoles
	createErr, updateErr error
	creates, updates     int
	// listErr fails each read of a ConfigMap (the list of accounts).
	listErr error
}

func newTargetRig(t *testing.T, objs ...client.Object) *targetRig {
	t.Helper()
	rig := &targetRig{roles: &fakeRoles{}}
	objs = append([]client.Object{accountsMap("acme: [svc-desk-1, svc-desk-2]")}, objs...)
	rig.c = fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(objs...).
		WithStatusSubresource(&accessv1.AccessTarget{}).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, list := obj.(*corev1.ConfigMap); list && rig.listErr != nil {
					return rig.listErr
				}
				return c.Get(ctx, key, obj, opts...)
			},
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				rig.creates++
				if rig.createErr != nil {
					return rig.createErr
				}
				return c.Create(ctx, obj, opts...)
			},
			Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				rig.updates++
				if rig.updateErr != nil {
					return rig.updateErr
				}
				if err := writerLock(ctx, c, obj); err != nil {
					return err
				}
				return c.Update(ctx, obj, opts...)
			},
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				rig.updates++
				if rig.updateErr != nil {
					return rig.updateErr
				}
				if err := finalizersOnly(obj, patch); err != nil {
					t.Errorf("patch of %s: %v", obj.GetName(), err)
				}
				return c.Patch(ctx, obj, patch, opts...)
			},
		}).Build()
	rig.r = &TargetReconciler{Client: rig.c, Reader: apiCopy{rig.c}, SessionNamespace: "guacamole",
		DeniedNamespaces: []string{"openbao", "kube-system", "flux-system", "guacamole"}, Roles: rig.roles}
	return rig
}

// accountsMap is the ConfigMap of the list raw, in the controller's namespace.
func accountsMap(raw string) *corev1.ConfigMap {
	return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "guacamole", Name: AccountsConfigMap}, Data: map[string]string{AccountsKey: raw}}
}

// setList stores raw as the list of accounts, or removes its ConfigMap when
// raw is empty; the counts of writes stay those of the controller.
func (rig *targetRig) setList(t *testing.T, raw string) {
	t.Helper()
	err := rig.c.Delete(context.Background(), accountsMap(""))
	if err == nil && raw != "" {
		err = rig.c.Create(context.Background(), accountsMap(raw))
	}
	if err != nil {
		t.Fatal(err)
	}
	rig.creates = 0
}

// reconcile reconciles the target once and returns it after the pass, or nil
// when it is gone, with the error of the pass.
func (rig *targetRig) reconcile(t *testing.T, key types.NamespacedName) (*accessv1.AccessTarget, error) {
	t.Helper()
	_, err := rig.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key})
	var got accessv1.AccessTarget
	if gerr := rig.c.Get(context.Background(), key, &got); apierrors.IsNotFound(gerr) {
		return nil, err
	} else if gerr != nil {
		t.Fatal(gerr)
	}
	return &got, err
}

// targetCase reconciles target acme/shell (or the one given) and returns the
// target after it, the error and the number of service-account creates.
func targetCase(t *testing.T, tg *accessv1.AccessTarget, createErr error, objs ...client.Object) (accessv1.AccessTarget, int, client.Client, error) {
	t.Helper()
	rig := newTargetRig(t, append(objs, tg)...)
	rig.createErr = createErr
	got, err := rig.reconcile(t, client.ObjectKeyFromObject(tg))
	if got == nil {
		t.Fatalf("target %s is gone after one pass", tg.Name)
	}
	if len(rig.roles.calls) != 0 || rig.updates != 0 {
		t.Errorf("a target of kind %s: OpenBao calls %v, updates %d; want none", tg.Spec.Kind, rig.roles.calls, rig.updates)
	}
	return *got, rig.creates, rig.c, err
}

func condition(t *testing.T, tg accessv1.AccessTarget, typ string) metav1.Condition {
	t.Helper()
	c := meta.FindStatusCondition(tg.Status.Conditions, typ)
	if c == nil {
		t.Fatalf("target %s has no condition %s: %+v", tg.Name, typ, tg.Status.Conditions)
	}
	return *c
}

func TestTargetReadyCreatesTheSessionServiceAccount(t *testing.T) {
	tg := target(true, 1, "1h")
	tg.Generation = 3
	got, creates, c, err := targetCase(t, tg, nil)
	if err != nil || creates != 1 {
		t.Fatalf("err %v, creates %d; want nil, 1", err, creates)
	}
	for _, typ := range []string{accessv1.ConditionServiceAccountReady, accessv1.ConditionReady} {
		if cond := condition(t, got, typ); cond.Status != metav1.ConditionTrue || cond.Reason != "Present" || cond.ObservedGeneration != 3 {
			t.Errorf("condition %s: %+v; want True, Present, generation 3", typ, cond)
		}
	}
	if got.Status.ObservedGeneration != 3 {
		t.Errorf("observedGeneration %d, want 3", got.Status.ObservedGeneration)
	}
	if c := meta.FindStatusCondition(got.Status.Conditions, accessv1.ConditionRoleReady); c != nil || len(got.Finalizers) != 0 || got.Status.OpenbaoRole != "" {
		t.Errorf("a target of kind pod has role condition %v, finalizers %v, role %q; want none", c, got.Finalizers, got.Status.OpenbaoRole)
	}
	var sa corev1.ServiceAccount
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "guacamole", Name: SessionServiceAccount}, &sa); err != nil {
		t.Fatalf("service account guacamole/%s: %v", SessionServiceAccount, err)
	}
	if sa.AutomountServiceAccountToken == nil || *sa.AutomountServiceAccountToken {
		t.Errorf("the session service account mounts a token: %v", sa.AutomountServiceAccountToken)
	}
}

func TestTargetWithTheServiceAccountPresentCreatesNothing(t *testing.T) {
	sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: "guacamole", Name: SessionServiceAccount}}
	got, creates, _, err := targetCase(t, target(true, 1, "1h"), nil, sa)
	if err != nil || creates != 0 || condition(t, got, accessv1.ConditionReady).Status != metav1.ConditionTrue {
		t.Fatalf("err %v, creates %d, Ready %+v; want nil, 0, True", err, creates, condition(t, got, accessv1.ConditionReady))
	}
}

func TestTargetInADeniedNamespace(t *testing.T) {
	for _, ns := range []string{"openbao", "kube-system", "flux-system", "guacamole"} {
		tg := target(true, 1, "1h")
		tg.Namespace = ns
		got, creates, _, err := targetCase(t, tg, nil)
		for _, typ := range []string{accessv1.ConditionServiceAccountReady, accessv1.ConditionReady} {
			if cond := condition(t, got, typ); err != nil || creates != 0 || cond.Status != metav1.ConditionFalse || cond.Reason != "NamespaceNotAllowed" {
				t.Errorf("namespace %s, condition %s: %+v, err %v, creates %d; want False NamespaceNotAllowed, no create", ns, typ, cond, err, creates)
			}
		}
	}
}

// TestTargetOfAClusterNode: a target of a cluster node (ssh.node) is in the
// session namespace alone, which the deny-list otherwise holds. There it is
// Ready and its role signs the scoped principal acc.guacamole.catalyst, the
// account the node trusts; in any other namespace it is refused and writes
// nothing; a target of the same kind that is no node stays refused there.
func TestTargetOfAClusterNode(t *testing.T) {
	node := func(ns string, isNode bool) *accessv1.AccessTarget {
		tg := sshTarget()
		tg.Name, tg.Namespace = "node-cp-1", ns
		tg.Spec.SSH = &accessv1.SSHTarget{Host: "10.0.1.4", Node: isNode, Principals: []string{"catalyst"}}
		return tg
	}
	cases := []struct {
		name          string
		tg            *accessv1.AccessTarget
		ready, reason string
		message       string
		calls         []string
		creates       int
	}{
		{"a node in the session namespace", node("guacamole", true), "True", "Present", "", []string{"write ssh/roles/acc.guacamole.node-cp-1"}, 1},
		{"a node in another namespace", node("acme", true), "False", "NamespaceNotAllowed",
			"a target of a cluster node (ssh.node) may be in namespace guacamole alone, not acme", nil, 0},
		{"a node in a denied namespace", node("kube-system", true), "False", "NamespaceNotAllowed",
			"a target of a cluster node (ssh.node) may be in namespace guacamole alone, not kube-system", nil, 0},
		{"no node in the session namespace", node("guacamole", false), "False", "NamespaceNotAllowed",
			"a target of kind ssh may not be in namespace guacamole (access.session.deniedTargetNamespaces)", nil, 0},
		{"a target of kind rdp that says ssh.node", func() *accessv1.AccessTarget {
			tg := rdpTarget()
			tg.Namespace, tg.Spec.SSH = "guacamole", &accessv1.SSHTarget{Host: "10.0.1.4", Node: true}
			return tg
		}(), "False", "NamespaceNotAllowed", "a target of kind rdp may not be in namespace guacamole (access.session.deniedTargetNamespaces)", nil, 0},
	}
	for _, c := range cases {
		rig := newTargetRig(t, c.tg)
		got, err := rig.reconcile(t, client.ObjectKeyFromObject(c.tg))
		if got == nil {
			t.Fatalf("%s: the target is gone after one pass", c.name)
		}
		if err != nil || !slices.Equal(rig.roles.calls, c.calls) || rig.creates != c.creates {
			t.Errorf("%s: error %v, calls %v, creates %d; want nil, %v, %d", c.name, err, rig.roles.calls, rig.creates, c.calls, c.creates)
		}
		sa := condition(t, *got, accessv1.ConditionServiceAccountReady)
		if string(sa.Status) != c.ready || sa.Reason != c.reason || (c.message != "" && sa.Message != c.message) {
			t.Errorf("%s: service account condition %s %s %q; want %s %s %q", c.name, sa.Status, sa.Reason, sa.Message, c.ready, c.reason, c.message)
		}
		if ready := condition(t, *got, accessv1.ConditionReady); string(ready.Status) != c.ready {
			t.Errorf("%s: Ready %s %s %q; want %s", c.name, ready.Status, ready.Reason, ready.Message, c.ready)
		}
		if len(c.calls) == 1 && (rig.roles.payload.(map[string]any)["allowed_users"] != "acc.guacamole.catalyst" || got.Status.OpenbaoRole != "acc.guacamole.node-cp-1") {
			t.Errorf("%s: role %q signs %v; want acc.guacamole.node-cp-1 for acc.guacamole.catalyst", c.name, got.Status.OpenbaoRole, rig.roles.payload)
		}
	}
}

func TestTargetWhoseServiceAccountCannotBeCreated(t *testing.T) {
	got, creates, _, err := targetCase(t, target(true, 1, "1h"), errors.New("forbidden"))
	if cond := condition(t, got, accessv1.ConditionReady); err == nil || creates != 1 || cond.Status != metav1.ConditionFalse || cond.Reason != "ServiceAccountWriteFailed" {
		t.Fatalf("err %v, creates %d, Ready %+v; want an error and False ServiceAccountWriteFailed", err, creates, cond)
	}
}

// TestTargetDatabase, of kind database and of kind web (the name the gates of
// ACC-132 and ACC-211 run): a target of either kind runs its session pods in
// its own namespace, so the service account access-session is created there
// and not in the session namespace; it holds no OpenBao role and no finalizer
// of its own, and is Ready with the service account's sentence.
func TestTargetDatabase(t *testing.T) {
	blocks := map[string]func(*accessv1.AccessTarget){
		accessv1.KindDatabase: func(tg *accessv1.AccessTarget) {
			tg.Spec.Database = &accessv1.DatabaseTarget{Cluster: "orders-pg", Database: "orders", Modes: []string{"ro"}}
		},
		accessv1.KindWeb: func(tg *accessv1.AccessTarget) {
			tg.Spec.Web = &accessv1.WebTarget{URL: "https://app.acme.example/", AllowedHosts: []string{"app.acme.example"}}
		},
	}
	for kind, block := range blocks {
		t.Run(kind, func(t *testing.T) {
			tg := target(true, 1, "55m")
			tg.Spec.Kind, tg.Spec.Pod = kind, nil
			block(tg)
			got, creates, c, err := targetCase(t, tg, nil)
			if err != nil || creates != 1 {
				t.Fatalf("err %v, creates %d; want nil, 1", err, creates)
			}
			want := "service account acme/access-session exists"
			for _, typ := range []string{accessv1.ConditionServiceAccountReady, accessv1.ConditionReady} {
				if cond := condition(t, got, typ); cond.Status != metav1.ConditionTrue || cond.Message != want {
					t.Errorf("condition %s: %+v; want True, %q", typ, cond, want)
				}
			}
			if c := meta.FindStatusCondition(got.Status.Conditions, accessv1.ConditionRoleReady); c != nil || len(got.Finalizers) != 0 || got.Status.OpenbaoRole != "" {
				t.Errorf("a target of kind %s has role condition %v, finalizers %v, role %q; want none", kind, c, got.Finalizers, got.Status.OpenbaoRole)
			}
			var sa corev1.ServiceAccount
			if err := c.Get(context.Background(), types.NamespacedName{Namespace: "acme", Name: SessionServiceAccount}, &sa); err != nil {
				t.Errorf("service account acme/%s: %v", SessionServiceAccount, err)
			}
			if err := c.Get(context.Background(), types.NamespacedName{Namespace: "guacamole", Name: SessionServiceAccount}, &sa); !apierrors.IsNotFound(err) {
				t.Errorf("service account guacamole/%s: %v; want none", SessionServiceAccount, err)
			}
		})
	}
}

// TestTargetWebOfAnotherNamespacesService: the definition cannot see the
// target's namespace, so a target of namespace acme that names a Service of
// namespace other passes it; the kind's Validate refuses it, the target is not
// Ready (reason Invalid) and no session starts on it. A Service of its own
// namespace, in either written form, leaves it Ready.
func TestTargetWebOfAnotherNamespacesService(t *testing.T) {
	cases := []struct {
		url   string
		hosts []string
		ready bool
	}{
		{"https://site.acme.svc/", []string{"site.acme.svc"}, true},
		{"https://site.acme.svc.cluster.local/", []string{"site.acme.svc.cluster.local", "app.acme.example"}, true},
		{"https://site.other.svc/", []string{"site.other.svc"}, false},
		{"https://app.acme.example/", []string{"app.acme.example", "openbao.openbao.svc.cluster.local"}, false},
	}
	for _, k := range cases {
		tg := target(true, 1, "55m")
		tg.Spec.Kind, tg.Spec.Pod = accessv1.KindWeb, nil
		tg.Spec.Web = &accessv1.WebTarget{URL: k.url, AllowedHosts: k.hosts}
		got, _, _, err := targetCase(t, tg, nil)
		cond := condition(t, got, accessv1.ConditionReady)
		switch {
		case err != nil:
			t.Errorf("%v: err %v", k.hosts, err)
		case k.ready && cond.Status != metav1.ConditionTrue:
			t.Errorf("%v: Ready %+v; want True", k.hosts, cond)
		case !k.ready && (cond.Status != metav1.ConditionFalse || cond.Reason != "Invalid" || !strings.Contains(cond.Message, "own namespace acme")):
			t.Errorf("%v: Ready %+v; want False, Invalid, naming the namespace acme", k.hosts, cond)
		}
		if c := condition(t, got, accessv1.ConditionServiceAccountReady); c.Status != metav1.ConditionTrue {
			t.Errorf("%v: ServiceAccountReady %+v; want True", k.hosts, c)
		}
	}
}

// sshTarget is target acme/shell of kind ssh, generation 2, on 192.0.2.10
// for the accounts ops and deploy.
func sshTarget() *accessv1.AccessTarget {
	tg := target(true, 1, "1h")
	tg.Generation = 2
	tg.Spec.Kind, tg.Spec.Pod = accessv1.KindSSH, nil
	tg.Spec.SSH = &accessv1.SSHTarget{Host: "192.0.2.10", Principals: []string{"ops", "deploy"}}
	return tg
}

// wantPayload is the role of acme/shell: user certificates for ops and
// deploy, ops by default, five minutes, the key id the caller's, a
// pseudo-terminal and no forwarding.
var wantPayload = map[string]any{
	"key_type": "ca", "allow_user_certificates": true, "allow_host_certificates": false,
	"allowed_users": "ops,deploy", "allowed_users_template": false, "default_user": "ops",
	"ttl": "5m", "max_ttl": "5m", "allow_user_key_ids": true,
	"default_extensions": map[string]string{"permit-pty": ""}, "allowed_extensions": "permit-pty", "allowed_critical_options": "",
}

// rdpTarget is acme/desk of kind rdp, lending svc-desk-1 and svc-desk-2.
func rdpTarget() *accessv1.AccessTarget {
	tg := target(true, 1, "55m")
	tg.Name, tg.Generation = "desk", 2
	tg.Spec.Kind, tg.Spec.Pod = accessv1.KindRDP, nil
	tg.Spec.RDP = &accessv1.RDPTarget{Host: "192.0.2.20", Domain: "ACME", Library: []string{"svc-desk-1", "svc-desk-2"}}
	return tg
}

// wantLibrary is the library set of acme/desk; only its holder checks it in.
var wantLibrary = map[string]any{
	"service_account_names": []string{"svc-desk-1", "svc-desk-2"}, "ttl": "55m", "max_ttl": "55m", "disable_check_in_enforcement": false,
}

// homeCase is, for one kind, a target and what it holds in OpenBao, and how to
// make it invalid with the sentence that says so.
type homeCase struct {
	kind, prefix, what, finalizer, written, invalid string
	target                                          func() *accessv1.AccessTarget
	invalidate                                      func(*accessv1.AccessTarget)
	payload                                         any
}

var homeCases = []homeCase{
	{"ssh", "ssh/roles/", "role", "access.openova.io/ssh-role", "signs user certificates of 5 minutes for ops, deploy",
		"spec.ssh.principals: Required value: a target of kind ssh names at least one account",
		sshTarget, func(tg *accessv1.AccessTarget) { tg.Spec.SSH.Principals = nil }, wantPayload},
	{"rdp", "ldap/library/", "library set", "access.openova.io/ldap-library",
		"lends each session one free account of svc-desk-1, svc-desk-2, checked out for 55 minutes at most",
		"spec.rdp.library: Required value: a target of kind rdp names at least one account",
		rdpTarget, func(tg *accessv1.AccessTarget) { tg.Spec.RDP.Library = nil }, wantLibrary},
}

// path is the OpenBao path of the home of tg.
func (k homeCase) path(tg *accessv1.AccessTarget) string {
	return k.prefix + "acc." + tg.Namespace + "." + tg.Name
}

// cond is the status, reason and message of one condition.
type cond struct{ status, reason, message string }

// TestTargetHome_EveryCombination: each kind in every combination of names.
// Only an allowed, valid target holds its home (finalizer after the write,
// never on a failed one); a refused or invalid one has it removed. Every
// failure is a False condition and an error; Ready carries the first one.
func TestTargetHome_EveryCombination(t *testing.T) {
	names := []string{"namespace allowed", "spec valid", "finalizer on", "service account created", "finalizer stored", "home written", "home removed"}
	all := 1<<len(names) - 1
	for _, k := range homeCases {
		everyCombination(t, k, names, all)
	}
}

// everyCombination runs the cells of TestTargetHome_EveryCombination for k.
func everyCombination(t *testing.T, k homeCase, names []string, all int) {
	t.Helper()
	for cell := range all + 1 {
		on := func(i int) bool { return cell&(1<<i) != 0 }
		refuse := func(i int, what string) error {
			if on(i) {
				return nil
			}
			return errors.New("the " + what + " was refused")
		}
		tg := k.target()
		if !on(0) {
			tg.Namespace = "openbao"
		}
		if !on(1) {
			k.invalidate(tg)
		}
		if on(2) {
			tg.Finalizers, tg.Status.OpenbaoRole = []string{k.finalizer}, "acc."+tg.Namespace+"."+tg.Name
		}
		rig := newTargetRig(t, tg)
		rig.createErr, rig.updateErr = refuse(3, "create"), refuse(4, "update")
		rig.roles.writeErr, rig.roles.deleteErr = refuse(5, "write"), refuse(6, "removal")
		got, err := rig.reconcile(t, client.ObjectKeyFromObject(tg))
		if got == nil {
			t.Fatalf("%s cell %07b: the target is gone", k.kind, cell)
		}

		path, allowed, valid := k.path(tg), on(0), on(1)
		sa, sentences := cond{"True", "Present", "service account acme/access-session exists"}, []string{}
		switch {
		case !allowed:
			sa = cond{"False", "NamespaceNotAllowed", "a target of kind " + k.kind + " may not be in namespace openbao (access.session.deniedTargetNamespaces)"}
		case !on(3):
			sa = cond{"False", "ServiceAccountWriteFailed", "create service account acme/access-session: the create was refused"}
			sentences = append(sentences, sa.message)
		}
		role, calls, finalizer, named, updates := cond{}, []string{}, on(2), tg.Status.OpenbaoRole, 0
		switch {
		case allowed && valid && !on(5):
			calls, role = []string{"write " + path}, cond{"False", "RoleWriteFailed", "the write was refused"}
		case allowed && valid && !on(2) && !on(4):
			calls, updates = []string{"write " + path}, 1
			role = cond{"False", "RoleWriteFailed", "add the finalizer " + k.finalizer + " after the OpenBao " + k.what + " " + path + " was written: the update was refused"}
		case allowed && valid:
			calls, finalizer, named = []string{"write " + path}, true, "acc.acme."+tg.Name
			updates = map[bool]int{false: 1}[on(2)]
			role = cond{"True", "Written", "OpenBao " + k.what + " " + path + " " + k.written}
		default:
			role = cond{"False", "Invalid", "the target is not valid, so it holds no OpenBao " + k.what + ": " + k.invalid}
			if !allowed {
				role = cond{"False", "NamespaceNotAllowed", sa.message}
			}
			if on(2) {
				calls = []string{"delete " + path}
			}
			if on(2) && !on(6) {
				role = cond{"False", "RoleWriteFailed", "the removal was refused"}
			} else {
				named = ""
			}
		}
		if role.status == "False" && role.reason != "NamespaceNotAllowed" && role.reason != "Invalid" {
			sentences = append(sentences, role.message)
		}
		ready := cond{"True", "Present", sa.message + "; " + role.message}
		if sa.status == "False" {
			ready = cond{"False", sa.reason, sa.message}
		} else if role.status == "False" {
			ready = cond{"False", role.reason, role.message}
		}

		var saGot corev1.ServiceAccount
		saErr := rig.c.Get(context.Background(), types.NamespacedName{Namespace: "acme", Name: SessionServiceAccount}, &saGot)
		creates := map[bool]int{true: 1}[allowed]
		for typ, want := range map[string]cond{accessv1.ConditionServiceAccountReady: sa, accessv1.ConditionRoleReady: role, accessv1.ConditionReady: ready} {
			c := condition(t, *got, typ)
			if string(c.Status) != want.status || c.Reason != want.reason || c.Message != want.message || c.ObservedGeneration != 2 {
				t.Errorf("%s cell %07b of %v: condition %s is %s %s %q at %d; want %s %s %q at 2", k.kind, cell, names, typ, c.Status, c.Reason, c.Message, c.ObservedGeneration,
					want.status, want.reason, want.message)
			}
		}
		errOK := (err == nil) == (len(sentences) == 0)
		for _, s := range sentences {
			errOK = errOK && strings.Contains(err.Error(), s)
		}
		if !errOK || !slices.Equal(rig.roles.calls, calls) || controllerutil.ContainsFinalizer(got, k.finalizer) != finalizer || got.Status.OpenbaoRole != named ||
			rig.updates != updates || rig.creates != creates || (saErr == nil) != (allowed && on(3)) || got.Status.ObservedGeneration != 2 {
			t.Errorf("%s cell %07b of %v: error %v, calls %v, finalizers %v, home %q, updates %d, creates %d, account %v; want the sentences %q, %v, finalizer %v, %q, %d, %d",
				k.kind, cell, names, err, rig.roles.calls, got.Finalizers, got.Status.OpenbaoRole, rig.updates, rig.creates, saErr, sentences, calls, finalizer, named, updates, creates)
		}
		if len(calls) == 1 && strings.HasPrefix(calls[0], "write ") && !reflect.DeepEqual(rig.roles.payload, k.payload) {
			t.Errorf("%s cell %07b: the %s written is %v; want %v", k.kind, cell, k.what, rig.roles.payload, k.payload)
		}
	}
}

// TestTargetHome_EveryPassWritesIt: every pass writes the home again; the
// finalizer is stored once and an unchanged pass leaves the status as it was.
func TestTargetHome_EveryPassWritesIt(t *testing.T) {
	for _, k := range homeCases {
		tg := k.target()
		rig := newTargetRig(t, tg)
		key := client.ObjectKeyFromObject(tg)
		first, err := rig.reconcile(t, key)
		if err != nil {
			t.Fatal(err)
		}
		second, err := rig.reconcile(t, key)
		want := []string{"write " + k.path(tg), "write " + k.path(tg)}
		if err != nil || !slices.Equal(rig.roles.calls, want) || rig.updates != 1 || second.ResourceVersion != first.ResourceVersion ||
			condition(t, *second, accessv1.ConditionReady).Status != metav1.ConditionTrue {
			t.Fatalf("%s, two passes: %v, calls %v, updates %d, resource version %s then %s; want %v, one update, the status unchanged and Ready",
				k.kind, err, rig.roles.calls, rig.updates, first.ResourceVersion, second.ResourceVersion, want)
		}
	}
}

// TestTargetHome_Deleted: a deleted target loses its home, then the finalizer;
// a failed removal keeps the finalizer and is an error naming both. Without
// the finalizer OpenBao is not called.
func TestTargetHome_Deleted(t *testing.T) {
	for _, k := range homeCases {
		path, fin, name := k.path(k.target()), k.finalizer, "acme/"+k.target().Name
		for _, c := range []struct {
			name                 string
			finalizers           []string
			deleteErr, updateErr error
			calls                []string
			gone                 bool
			left                 []string
			sentence             string
		}{
			{"the home removed", []string{fin}, nil, nil, []string{"delete " + path}, true, nil, ""},
			{"the removal refused", []string{fin}, errors.New("DELETE " + path + " answered 403"), nil, []string{"delete " + path}, false,
				[]string{fin}, "remove the OpenBao " + k.what + " " + path + " of the deleted target " + name + ": DELETE " + path + " answered 403"},
			{"the finalizer kept by the API", []string{fin}, nil, errors.New("the update was refused"), []string{"delete " + path}, false,
				[]string{fin}, "the update was refused"},
			{"another finalizer alone", []string{"example.org/other"}, nil, nil, []string{}, false, []string{"example.org/other"}, ""},
			{"another finalizer beside it", []string{"example.org/other", fin}, nil, nil, []string{"delete " + path}, false, []string{"example.org/other"}, ""},
		} {
			tg := k.target()
			now := metav1.Now()
			tg.DeletionTimestamp, tg.Finalizers = &now, c.finalizers
			rig := newTargetRig(t, tg)
			rig.roles.deleteErr, rig.updateErr = c.deleteErr, c.updateErr
			got, err := rig.reconcile(t, client.ObjectKeyFromObject(tg))
			left := []string(nil)
			if got != nil {
				left = got.Finalizers
			}
			if (got == nil) != c.gone || !slices.Equal(left, c.left) || !slices.Equal(rig.roles.calls, c.calls) || (err == nil) != (c.sentence == "") ||
				err != nil && err.Error() != c.sentence || len(rig.roles.calls) > 0 && rig.roles.payload != nil {
				t.Errorf("%s, %s: gone %v, finalizers %v, calls %v, error %v; want gone %v, %v, %v, %q", k.kind, c.name, got == nil, left, rig.roles.calls, err, c.gone, c.left, c.calls, c.sentence)
			}
		}
	}
}

// notAllowed is the message of a target of acme refused the account a.
func notAllowed(a string) string {
	return "namespace acme may not lend the account " + a + ": it is not on the namespace's list (access.rdp.accounts), so the target holds no OpenBao library set"
}

// TestTargetAccounts_Listed: a set is written only when its own namespace's
// list names each account, in any case; otherwise AccountNotAllowed, no call.
func TestTargetAccounts_Listed(t *testing.T) {
	for _, c := range []struct {
		name, list string
		library    []string
		calls      []string
		reason     string
		message    string
	}{
		{"listed in another case", "acme: [SVC-DESK-1, svc-desk-2]", []string{"svc-desk-1", "Svc-Desk-2"}, []string{"write ldap/library/acc.acme.desk"}, "Present", ""},
		{"a name that is a number, read as its text", "acme: [svc-desk-1, 123]", []string{"svc-desk-1", "123"}, []string{"write ldap/library/acc.acme.desk"}, "Present", ""},
		{"one unlisted", "acme: [svc-desk-1]", nil, nil, "AccountNotAllowed", notAllowed("svc-desk-2")},
		{"listed for another namespace alone", "acme: [svc-desk-1]\nbeta: [svc-desk-2]", nil, nil, "AccountNotAllowed", notAllowed("svc-desk-2")},
		{"the default empty list", "{}", nil, nil, "AccountNotAllowed", notAllowed("svc-desk-1")},
	} {
		tg := rdpTarget()
		if c.library != nil {
			tg.Spec.RDP.Library = c.library
		}
		rig := newTargetRig(t, tg)
		rig.setList(t, c.list)
		got, err := rig.reconcile(t, client.ObjectKeyFromObject(tg))
		r := condition(t, *got, accessv1.ConditionReady)
		if err != nil || !slices.Equal(rig.roles.calls, c.calls) || r.Reason != c.reason || c.message != "" && r.Message != c.message {
			t.Errorf("%s: error %v, calls %v, Ready %s %q; want %v, %s %q", c.name, err, rig.roles.calls, r.Reason, r.Message, c.calls, c.reason, c.message)
		}
	}
}

// TestTargetAccounts_Watch: a change of the list's ConfigMap, and of no other,
// sends each target of kind rdp, of any namespace, for a pass.
func TestTargetAccounts_Watch(t *testing.T) {
	beta := rdpTarget()
	beta.Namespace = "beta"
	rig := newTargetRig(t, rdpTarget(), sshTarget(), beta)
	var got []string
	for _, q := range rig.r.rdpTargets(context.Background(), accountsMap("")) {
		got = append(got, q.String())
	}
	slices.Sort(got)
	if want := []string{"acme/desk", "beta/desk"}; !slices.Equal(got, want) {
		t.Errorf("a change of the list sends %v; want %v", got, want)
	}
	other, elsewhere := accountsMap(""), accountsMap("")
	other.Name, elsewhere.Namespace = "access-review-rules", "acme"
	if !rig.r.isAccounts(accountsMap("")) || rig.r.isAccounts(other) || rig.r.isAccounts(elsewhere) {
		t.Errorf("the watch takes the list %v, another name %v, another namespace %v; want only the list",
			rig.r.isAccounts(accountsMap("")), rig.r.isAccounts(other), rig.r.isAccounts(elsewhere))
	}
}

// TestTargetAccounts_ListChanged: an account of a Ready target taken off the
// list, the list's ConfigMap removed, or an entry that is not a list of names
// (an empty list) sends the target for a pass, which refuses it and deletes
// its set without an error.
func TestTargetAccounts_ListChanged(t *testing.T) {
	for list, off := range map[string]string{"acme: [svc-desk-1]": "svc-desk-2", "": "svc-desk-1", "acme: svc-desk-1": "svc-desk-1", "acme: [svc-desk-1, [svc-desk-2]]": "svc-desk-1"} {
		tg := rdpTarget()
		rig := newTargetRig(t, tg)
		key := client.ObjectKeyFromObject(tg)
		if got, err := rig.reconcile(t, key); err != nil || got.Status.OpenbaoRole == "" {
			t.Fatalf("first pass: %v, set %q; want the set written", err, got.Status.OpenbaoRole)
		}
		rig.setList(t, list)
		if q := rig.r.rdpTargets(context.Background(), accountsMap("")); len(q) != 1 || q[0].NamespacedName != key {
			t.Errorf("the change sends %v; want %s", q, key)
		}
		got, err := rig.reconcile(t, key)
		r := condition(t, *got, accessv1.ConditionReady)
		want := []string{"write ldap/library/acc.acme.desk", "delete ldap/library/acc.acme.desk"}
		if err != nil || r.Reason != "AccountNotAllowed" || r.Message != notAllowed(off) || !slices.Equal(rig.roles.calls, want) || got.Status.OpenbaoRole != "" {
			t.Errorf("list %q: %v, Ready %s %q, calls %v, set %q; want AccountNotAllowed for %s, %v, none", list, err, r.Reason, r.Message, rig.roles.calls, got.Status.OpenbaoRole, off, want)
		}
	}
}

// TestTargetAccounts_ReadError: a read of the list that fails other than by
// its absence returns the error and changes nothing (no PUT, no DELETE, the set
// and conditions as they were, a target with no set not Ready) but
// AccountListRead, which names the error until a pass reads the list.
func TestTargetAccounts_ReadError(t *testing.T) {
	for _, readErr := range []error{
		apierrors.NewForbidden(corev1.Resource("configmaps"), AccountsConfigMap, errors.New("access denied")),
		apierrors.NewTimeoutError("the read of the list timed out", 1),
		errors.New("dial tcp 10.0.0.1:443: connect: connection refused"),
	} {
		tg := rdpTarget()
		rig := newTargetRig(t, tg)
		key := client.ObjectKeyFromObject(tg)
		rig.listErr = readErr
		if got, err := rig.reconcile(t, key); !errors.Is(err, readErr) || rig.roles.calls != nil || meta.IsStatusConditionTrue(got.Status.Conditions, accessv1.ConditionReady) {
			t.Errorf("%v, no set yet: error %v, calls %v, conditions %+v; want the error, no call, not Ready", readErr, err, rig.roles.calls, got.Status.Conditions)
		}
		rig.listErr = nil
		first, err := rig.reconcile(t, key)
		if err != nil || first.Status.OpenbaoRole == "" || meta.FindStatusCondition(first.Status.Conditions, "AccountListRead") != nil {
			t.Fatalf("%v, then a read: error %v, set %q, conditions %+v; want the set, no AccountListRead", readErr, err, first.Status.OpenbaoRole, first.Status.Conditions)
		}
		rig.listErr = readErr
		got, err := rig.reconcile(t, key)
		c := meta.FindStatusCondition(got.Status.Conditions, "AccountListRead")
		was := slices.DeleteFunc(slices.Clone(got.Status.Conditions), func(c metav1.Condition) bool { return c.Type == "AccountListRead" })
		want := []string{"write ldap/library/acc.acme.desk"}
		if !errors.Is(err, readErr) || !slices.Equal(rig.roles.calls, want) || got.Status.OpenbaoRole != first.Status.OpenbaoRole ||
			!equality.Semantic.DeepEqual(was, first.Status.Conditions) || c == nil || c.Status != metav1.ConditionFalse || c.Reason != "ReadFailed" || !strings.HasSuffix(c.Message, ": "+readErr.Error()) {
			t.Errorf("%v: error %v, calls %v, conditions %+v; want the error, %v, the conditions as they were, AccountListRead False ReadFailed naming it", readErr, err, rig.roles.calls, got.Status.Conditions, want)
		}
	}
}

// TestParseAccounts_OneNamespacePerAccount: an account listed for two
// namespaces, in any case, is refused; listed twice for one, it is not.
func TestParseAccounts_OneNamespacePerAccount(t *testing.T) {
	if _, err := ParseAccounts([]byte("acme: [svc-a, SVC-A]\n")); err != nil {
		t.Errorf("one namespace: %v; want none", err)
	}
	_, err := ParseAccounts([]byte("acme: [svc-a]\nbeta: [SVC-A]\n"))
	if want := "the account SVC-A is listed for namespace acme and namespace beta; an account may be lent by one namespace only"; err == nil || err.Error() != want {
		t.Errorf("two namespaces: %v; want %q", err, want)
	}
}

// TestTargetAccounts_InUse: an account another target's set holds, in any
// case, gives AccountInUse and a pass a minute later; of two holders the older
// keeps its set and the younger's is deleted.
func TestTargetAccounts_InUse(t *testing.T) {
	holder, second := rdpTarget(), rdpTarget()
	second.Name, second.Spec.RDP.Library, second.CreationTimestamp = "desk-2", []string{"SVC-DESK-2"}, metav1.Unix(200, 0)
	holder.CreationTimestamp, holder.Finalizers, holder.Status.OpenbaoRole = metav1.Unix(100, 0), []string{LibraryFinalizer}, "acc.acme.desk"
	inUse := "the account SVC-DESK-2 is held by the library set of target desk of this namespace, so this target holds none"
	for _, c := range []struct {
		name    string
		both    bool
		tg      *accessv1.AccessTarget
		calls   []string
		reason  string
		requeue time.Duration
	}{
		{"a second target", false, second, nil, "AccountInUse", time.Minute},
		{"both hold, the younger", true, second, []string{"delete ldap/library/acc.acme.desk-2"}, "AccountInUse", time.Minute},
		{"both hold, the older", true, holder, []string{"write ldap/library/acc.acme.desk"}, "Present", 0},
	} {
		s := second.DeepCopy()
		if c.both {
			s.Finalizers, s.Status.OpenbaoRole = []string{LibraryFinalizer}, "acc.acme.desk-2"
		}
		rig := newTargetRig(t, holder.DeepCopy(), s)
		key := client.ObjectKeyFromObject(c.tg)
		res, err := rig.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key})
		var got accessv1.AccessTarget
		if gerr := rig.c.Get(context.Background(), key, &got); gerr != nil {
			t.Fatal(gerr)
		}
		r := condition(t, got, accessv1.ConditionReady)
		if err != nil || res.RequeueAfter != c.requeue || r.Reason != c.reason || c.requeue > 0 && r.Message != inUse || !slices.Equal(rig.roles.calls, c.calls) {
			t.Errorf("%s: %v, again after %v, Ready %s %q, calls %v; want after %v, %s, %v", c.name, err, res.RequeueAfter, r.Reason, r.Message, rig.roles.calls, c.requeue, c.reason, c.calls)
		}
	}
}

// machineObj is Machine ns/name (machines.openova.io/v1alpha1) with the
// status given, or none.
func machineObj(ns, name string, status map[string]any) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "machines.openova.io/v1alpha1", "kind": "Machine",
		"metadata": map[string]any{"name": name, "namespace": ns},
	}}
	if status != nil {
		u.Object["status"] = status
	}
	return u
}

// machineTarget is acme/shell of kind ssh naming Machine vm-1, whose status
// still holds the address 198.51.100.1 an earlier pass read for it.
func machineTarget() *accessv1.AccessTarget {
	tg := sshTarget()
	tg.Spec.SSH.Host, tg.Spec.SSH.MachineRef = "", &accessv1.LocalRef{Name: "vm-1"}
	tg.Status.Machine = &accessv1.ResolvedMachine{Name: "vm-1", Address: "198.51.100.1"}
	return tg
}

// failedMachineRead answers each read of a Machine with err; every other read
// goes to the reader it wraps.
type failedMachineRead struct {
	client.Reader
	err error
}

func (f failedMachineRead) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if u, ok := obj.(*unstructured.Unstructured); ok && u.GetKind() == "Machine" {
		return f.err
	}
	return f.Reader.Get(ctx, key, obj, opts...)
}

// TestTargetMachine_EveryState: a target naming a Machine records the address
// of that Machine of its own namespace in status.machine and is Ready, its
// role naming acc.<namespace>.<account> for each account; every
// other state of the Machine, its kind or the read clears status.machine (an
// address read before is never kept) and leaves the target not Ready with the
// reason; a failed read is returned. Each pass asks again after a minute,
// except a failed one (its error alone is returned, which controller-runtime
// backs off) and one in a denied namespace (no read can make it Ready); the
// Machine is never written to.
func TestTargetMachine_EveryState(t *testing.T) {
	noKind := &meta.NoKindMatchError{GroupKind: schema.GroupKind{Group: "machines.openova.io", Kind: "Machine"}, SearchedVersions: []string{"v1alpha1"}}
	active := func(addr string) map[string]any { return map[string]any{"phase": "Active", "primaryAddress": addr} }
	refused := "a target of kind ssh may not be in namespace openbao (access.session.deniedTargetNamespaces)"
	for _, c := range []struct {
		name    string
		machine *unstructured.Unstructured
		readErr error
		ns      string
		reason  string
		message string
		address string // status.machine.address after the pass, "" for none
		failed  bool
	}{
		{"an active Machine on IPv4", machineObj("acme", "vm-1", active("198.51.100.7")), nil, "acme",
			"Resolved", "Machine acme/vm-1 is reached at 198.51.100.7", "198.51.100.7", false},
		{"a stale Machine on a DNS name", machineObj("acme", "vm-1", map[string]any{"phase": "Stale", "primaryAddress": "vm-1.acme.example"}), nil, "acme",
			"Resolved", "Machine acme/vm-1 is reached at vm-1.acme.example", "vm-1.acme.example", false},
		{"a Machine with an address and no phase yet", machineObj("acme", "vm-1", map[string]any{"primaryAddress": "198.51.100.8"}), nil, "acme",
			"Resolved", "Machine acme/vm-1 is reached at 198.51.100.8", "198.51.100.8", false},
		{"a retired Machine", machineObj("acme", "vm-1", map[string]any{"phase": "Retired", "primaryAddress": "198.51.100.7"}), nil, "acme",
			"MachineNotReady", "Machine acme/vm-1 is retired", "", false},
		{"a Machine without an address", machineObj("acme", "vm-1", map[string]any{"phase": "Active"}), nil, "acme",
			"MachineNotReady", "Machine acme/vm-1 has no address yet", "", false},
		{"a Machine without a status", machineObj("acme", "vm-1", nil), nil, "acme",
			"MachineNotReady", "Machine acme/vm-1 has no address yet", "", false},
		{"a Machine on IPv6", machineObj("acme", "vm-1", active("2001:db8::7")), nil, "acme",
			"MachineNotReady", `Machine acme/vm-1 has the address "2001:db8::7", which is not an IPv4 address or a DNS name`, "", false},
		{"a Machine of that name in another namespace alone", machineObj("other", "vm-1", active("198.51.100.7")), nil, "acme",
			"MachineNotFound", "Machine acme/vm-1 does not exist", "", false},
		{"no Machine", nil, nil, "acme", "MachineNotFound", "Machine acme/vm-1 does not exist", "", false},
		{"no Machine kind on the cluster", nil, noKind, "acme", "MachineNotFound", "Machine acme/vm-1 does not exist", "", false},
		{"a read that fails", nil, errors.New("connection refused"), "acme",
			"ReadFailed", "read Machine acme/vm-1: connection refused", "", true},
		{"a target in a denied namespace", machineObj("openbao", "vm-1", active("198.51.100.7")), nil, "openbao",
			"NamespaceNotAllowed", refused, "", false},
	} {
		tg := machineTarget()
		tg.Namespace = c.ns
		objs := []client.Object{tg}
		if c.machine != nil {
			objs = append(objs, c.machine.DeepCopy())
		}
		rig := newTargetRig(t, objs...)
		if c.readErr != nil {
			rig.r.Reader = failedMachineRead{rig.r.Reader, c.readErr}
		}
		key := client.ObjectKeyFromObject(tg)
		res, err := rig.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key})
		var got accessv1.AccessTarget
		if gerr := rig.c.Get(context.Background(), key, &got); gerr != nil {
			t.Fatal(gerr)
		}
		m, r := condition(t, got, accessv1.ConditionMachineResolved), condition(t, got, accessv1.ConditionReady)
		resolved := c.reason == "Resolved"
		if (m.Status == metav1.ConditionTrue) != resolved || m.Reason != c.reason || m.Message != c.message || m.ObservedGeneration != 2 {
			t.Errorf("%s: MachineResolved %s %s %q generation %d; want %v %s %q generation 2", c.name, m.Status, m.Reason, m.Message, m.ObservedGeneration, resolved, c.reason, c.message)
		}
		switch {
		case resolved && (r.Status != metav1.ConditionTrue || !strings.HasSuffix(r.Message, "; "+c.message)):
			t.Errorf("%s: Ready %s %q; want True, ending on %q", c.name, r.Status, r.Message, c.message)
		case !resolved && (r.Status != metav1.ConditionFalse || r.Reason != c.reason || r.Message != c.message):
			t.Errorf("%s: Ready %s %s %q; want False %s %q", c.name, r.Status, r.Reason, r.Message, c.reason, c.message)
		}
		// The role a target that names its Machine writes carries the principals
		// scoped to the target's own namespace, and Ready says so.
		if p, _ := rig.roles.payload.(map[string]any); resolved && (p["allowed_users"] != "acc.acme.ops,acc.acme.deploy" || p["default_user"] != "acc.acme.ops" ||
			!strings.Contains(r.Message, "; OpenBao role ssh/roles/acc.acme.shell signs user certificates of 5 minutes for acc.acme.ops, acc.acme.deploy; ")) {
			t.Errorf("%s: the role is %v and Ready %q; want it for acc.acme.ops, acc.acme.deploy", c.name, p, r.Message)
		}
		var want *accessv1.ResolvedMachine
		if c.address != "" {
			want = &accessv1.ResolvedMachine{Name: "vm-1", Address: c.address}
		}
		if !reflect.DeepEqual(got.Status.Machine, want) {
			t.Errorf("%s: status.machine %+v, want %+v", c.name, got.Status.Machine, want)
		}
		if (err != nil) != c.failed || c.failed && err.Error() != c.message {
			t.Errorf("%s: the pass returned %v; want an error %v (%q)", c.name, err, c.failed, c.message)
		}
		again := time.Minute
		if c.failed || c.reason == "NamespaceNotAllowed" {
			again = 0
		}
		if res.RequeueAfter != again {
			t.Errorf("%s: again after %v, want %v", c.name, res.RequeueAfter, again)
		}
		if c.machine != nil {
			after := machineObj(c.machine.GetNamespace(), "vm-1", nil)
			if gerr := rig.c.Get(context.Background(), client.ObjectKeyFromObject(after), after); gerr != nil {
				t.Fatal(gerr)
			}
			if !reflect.DeepEqual(after.Object["status"], c.machine.Object["status"]) || after.GetResourceVersion() != "999" || len(after.GetFinalizers()) != 0 {
				t.Errorf("%s: the Machine was written to: %v", c.name, after.Object)
			}
		}
	}
}

// TestTargetMachine_HostTargetHoldsNone: a target that names its machine by
// host (again) holds no MachineResolved condition and no status.machine, and
// is not asked again after a minute.
func TestTargetMachine_HostTargetHoldsNone(t *testing.T) {
	tg := sshTarget()
	tg.Status.Machine = &accessv1.ResolvedMachine{Name: "vm-1", Address: "198.51.100.1"}
	tg.Status.Conditions = []metav1.Condition{{Type: accessv1.ConditionMachineResolved, Status: metav1.ConditionTrue, Reason: "Resolved",
		Message: "Machine acme/vm-1 is reached at 198.51.100.1", LastTransitionTime: metav1.Unix(100, 0)}}
	rig := newTargetRig(t, tg)
	res, err := rig.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(tg)})
	var got accessv1.AccessTarget
	if gerr := rig.c.Get(context.Background(), client.ObjectKeyFromObject(tg), &got); gerr != nil {
		t.Fatal(gerr)
	}
	if c := meta.FindStatusCondition(got.Status.Conditions, accessv1.ConditionMachineResolved); err != nil || c != nil || got.Status.Machine != nil || res.RequeueAfter != 0 {
		t.Errorf("err %v, MachineResolved %v, status.machine %v, again after %v; want none of them", err, c, got.Status.Machine, res.RequeueAfter)
	}
	if r := condition(t, got, accessv1.ConditionReady); r.Status != metav1.ConditionTrue {
		t.Errorf("Ready %+v, want True", r)
	}
}
