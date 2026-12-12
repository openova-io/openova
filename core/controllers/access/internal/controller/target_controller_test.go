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

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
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
}

func newTargetRig(t *testing.T, objs ...client.Object) *targetRig {
	t.Helper()
	rig := &targetRig{roles: &fakeRoles{}}
	rig.c = fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(objs...).
		WithStatusSubresource(&accessv1.AccessTarget{}).
		WithInterceptorFuncs(interceptor.Funcs{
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

func TestTargetWhoseServiceAccountCannotBeCreated(t *testing.T) {
	got, creates, _, err := targetCase(t, target(true, 1, "1h"), errors.New("forbidden"))
	if cond := condition(t, got, accessv1.ConditionReady); err == nil || creates != 1 || cond.Status != metav1.ConditionFalse || cond.Reason != "ServiceAccountWriteFailed" {
		t.Fatalf("err %v, creates %d, Ready %+v; want an error and False ServiceAccountWriteFailed", err, creates, cond)
	}
}

// TestTargetDatabase: a target of kind database runs its session pods in its
// own namespace, so the service account access-session is created there and
// not in the session namespace; it holds no OpenBao role and no finalizer of
// its own, and is Ready with the service account's sentence.
func TestTargetDatabase(t *testing.T) {
	tg := target(true, 1, "55m")
	tg.Spec.Kind, tg.Spec.Pod = accessv1.KindDatabase, nil
	tg.Spec.Database = &accessv1.DatabaseTarget{Cluster: "orders-pg", Database: "orders", Modes: []string{"ro"}}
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
		t.Errorf("a target of kind database has role condition %v, finalizers %v, role %q; want none", c, got.Finalizers, got.Status.OpenbaoRole)
	}
	var sa corev1.ServiceAccount
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "acme", Name: SessionServiceAccount}, &sa); err != nil {
		t.Errorf("service account acme/%s: %v", SessionServiceAccount, err)
	}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "guacamole", Name: SessionServiceAccount}, &sa); !apierrors.IsNotFound(err) {
		t.Errorf("service account guacamole/%s: %v; want none", SessionServiceAccount, err)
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

// cond is the status, reason and message of one condition.
type cond struct{ status, reason, message string }

// TestTargetSSH_EveryCombination: a target of kind ssh in every combination
// of its namespace allowed, its spec valid, its finalizer on before the pass,
// and the service-account create, the finalizer patch, the role write and
// the role removal each succeeding or failing. Only an allowed, valid target
// holds its role: the finalizer is stored after the role is written, never
// when the write fails, the role has the payload above, and the status names
// it. A refused or invalid
// target has a role written before removed, and names none. The service
// account is in the target's namespace. Every failure is a False condition
// whose message is a sentence, and an error of the pass; Ready carries the
// first False condition, or every message when all hold.
func TestTargetSSH_EveryCombination(t *testing.T) {
	names := []string{"namespace allowed", "spec valid", "finalizer on", "service account created", "finalizer stored", "role written", "role removed"}
	all := 1<<len(names) - 1
	for cell := range all + 1 {
		on := func(i int) bool { return cell&(1<<i) != 0 }
		refuse := func(i int, what string) error {
			if on(i) {
				return nil
			}
			return errors.New("the " + what + " was refused")
		}
		tg := sshTarget()
		if !on(0) {
			tg.Namespace = "openbao"
		}
		if !on(1) {
			tg.Spec.SSH.Principals = nil
		}
		if on(2) {
			tg.Finalizers, tg.Status.OpenbaoRole = []string{SSHRoleFinalizer}, "acc."+tg.Namespace+".shell"
		}
		rig := newTargetRig(t, tg)
		rig.createErr, rig.updateErr = refuse(3, "create"), refuse(4, "update")
		rig.roles.writeErr, rig.roles.deleteErr = refuse(5, "write"), refuse(6, "removal")
		got, err := rig.reconcile(t, client.ObjectKeyFromObject(tg))
		if got == nil {
			t.Fatalf("cell %07b: the target is gone", cell)
		}

		path, allowed, valid := "ssh/roles/acc."+tg.Namespace+".shell", on(0), on(1)
		sa, sentences := cond{"True", "Present", "service account acme/access-session exists"}, []string{}
		switch {
		case !allowed:
			sa = cond{"False", "NamespaceNotAllowed", "a target of kind ssh may not be in namespace openbao (access.session.deniedTargetNamespaces)"}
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
			role = cond{"False", "RoleWriteFailed", "add the finalizer access.openova.io/ssh-role after the OpenBao role " + path + " was written: the update was refused"}
		case allowed && valid:
			calls, finalizer, named = []string{"write " + path}, true, "acc.acme.shell"
			updates = map[bool]int{false: 1}[on(2)]
			role = cond{"True", "Written", "OpenBao role " + path + " signs user certificates of 5 minutes for ops, deploy"}
		default:
			role = cond{"False", "Invalid", "the target is not valid, so it holds no OpenBao role: spec.ssh.principals: Required value: a target of kind ssh names at least one account"}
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
				t.Errorf("cell %07b of %v: condition %s is %s %s %q at %d; want %s %s %q at 2", cell, names, typ, c.Status, c.Reason, c.Message, c.ObservedGeneration,
					want.status, want.reason, want.message)
			}
		}
		errOK := (err == nil) == (len(sentences) == 0)
		for _, s := range sentences {
			errOK = errOK && strings.Contains(err.Error(), s)
		}
		if !errOK || !slices.Equal(rig.roles.calls, calls) || controllerutil.ContainsFinalizer(got, SSHRoleFinalizer) != finalizer || got.Status.OpenbaoRole != named ||
			rig.updates != updates || rig.creates != creates || (saErr == nil) != (allowed && on(3)) || got.Status.ObservedGeneration != 2 {
			t.Errorf("cell %07b of %v: error %v, calls %v, finalizers %v, role %q, updates %d, creates %d, account %v; want the sentences %q, %v, finalizer %v, %q, %d, %d",
				cell, names, err, rig.roles.calls, got.Finalizers, got.Status.OpenbaoRole, rig.updates, rig.creates, saErr, sentences, calls, finalizer, named, updates, creates)
		}
		if len(calls) == 1 && strings.HasPrefix(calls[0], "write ") && !reflect.DeepEqual(rig.roles.payload, wantPayload) {
			t.Errorf("cell %07b: the role written is %v; want %v", cell, rig.roles.payload, wantPayload)
		}
	}
}

// TestTargetSSH_EveryPassWritesTheRole: the role is written again on every
// pass, so one changed or removed in OpenBao is put back at the target's next
// pass (an event of the target; there is no timer); the finalizer is stored
// once, and a pass that changes nothing leaves the status as it was.
func TestTargetSSH_EveryPassWritesTheRole(t *testing.T) {
	tg := sshTarget()
	rig := newTargetRig(t, tg)
	key := client.ObjectKeyFromObject(tg)
	first, err := rig.reconcile(t, key)
	if err != nil {
		t.Fatal(err)
	}
	second, err := rig.reconcile(t, key)
	want := []string{"write ssh/roles/acc.acme.shell", "write ssh/roles/acc.acme.shell"}
	if err != nil || !slices.Equal(rig.roles.calls, want) || rig.updates != 1 || second.ResourceVersion != first.ResourceVersion ||
		condition(t, *second, accessv1.ConditionReady).Status != metav1.ConditionTrue {
		t.Fatalf("two passes: %v, calls %v, updates %d, resource version %s then %s; want %v, one update, the status unchanged and Ready",
			err, rig.roles.calls, rig.updates, first.ResourceVersion, second.ResourceVersion, want)
	}
}

// TestTargetSSH_Deleted: a deleted target with the finalizer has its role
// removed, then the finalizer, and is gone; a removal that fails keeps the
// finalizer and is an error naming the role and the target, as is a
// finalizer that cannot be removed. A deleted target without the finalizer
// is left to its other finalizers, and OpenBao is not called.
func TestTargetSSH_Deleted(t *testing.T) {
	const path = "ssh/roles/acc.acme.shell"
	for _, c := range []struct {
		name                 string
		finalizers           []string
		deleteErr, updateErr error
		calls                []string
		gone                 bool
		left                 []string
		sentence             string
	}{
		{"the role removed", []string{SSHRoleFinalizer}, nil, nil, []string{"delete " + path}, true, nil, ""},
		{"the removal refused", []string{SSHRoleFinalizer}, errors.New("DELETE ssh/roles/acc.acme.shell answered 403"), nil, []string{"delete " + path}, false,
			[]string{SSHRoleFinalizer}, "remove the OpenBao role ssh/roles/acc.acme.shell of the deleted target acme/shell: DELETE ssh/roles/acc.acme.shell answered 403"},
		{"the finalizer kept by the API", []string{SSHRoleFinalizer}, nil, errors.New("the update was refused"), []string{"delete " + path}, false,
			[]string{SSHRoleFinalizer}, "the update was refused"},
		{"another finalizer alone", []string{"example.org/other"}, nil, nil, []string{}, false, []string{"example.org/other"}, ""},
		{"another finalizer beside it", []string{"example.org/other", SSHRoleFinalizer}, nil, nil, []string{"delete " + path}, false, []string{"example.org/other"}, ""},
	} {
		tg := sshTarget()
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
			t.Errorf("%s: gone %v, finalizers %v, calls %v, error %v; want gone %v, %v, %v, %q", c.name, got == nil, left, rig.roles.calls, err, c.gone, c.left, c.calls, c.sentence)
		}
	}
}
