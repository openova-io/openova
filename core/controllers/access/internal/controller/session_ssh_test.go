package controller

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/go-logr/logr/funcr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	accessv1 "github.com/openova-io/openova/core/controllers/access/api/v1alpha1"
	"github.com/openova-io/openova/core/controllers/access/internal/kinds"
)

// sshKey is where the objects of a session of kind ssh live: beside the
// target, in the session's own namespace, never the controller's.
var sshKey = types.NamespacedName{Namespace: "acme", Name: podKey.Name}

// sshObjects: a Ready target of kind ssh on 192.0.2.10 with the accounts ops
// and deploy, an Active grant of ops on it, and a session of ops. No pod of
// the target exists: the kind enters none.
func sshObjects() (*accessv1.AccessTarget, *accessv1.AccessGrant, *accessv1.AccessSession) {
	tg, g, _, s := objects(true, false)
	tg.Spec.Kind, tg.Spec.Pod = accessv1.KindSSH, nil
	tg.Spec.SSH = &accessv1.SSHTarget{Host: "192.0.2.10", Principals: []string{"ops", "deploy"}}
	g.Spec.Account, s.Spec.Account = "ops", "ops"
	return tg, g, s
}

// mounted is one object the mount class asks OpenBao for.
type mounted struct {
	ObjectName string            `json:"objectName"`
	SecretPath string            `json:"secretPath"`
	SecretKey  string            `json:"secretKey"`
	Method     string            `json:"method"`
	SecretArgs map[string]string `json:"secretArgs"`
}

// TestSessionSSH_Start: a session of kind ssh, with a grant or break-glass,
// starts only for an account the target names, and only when the grant
// names the session's account. Its policy, mount class and pod are created
// in the target's namespace, in that order; the pod runs as access-session,
// connects over ssh as the session's account with the key pair and the
// certificate ssh/issue/acc.acme.shell signs for that account alone; no pod
// of the target is recorded. Each refusal ends the session start-failed,
// creates nothing and logs its sentence.
func TestSessionSSH_Start(t *testing.T) {
	breakGlass := func(account string) func(*accessv1.AccessTarget, *accessv1.AccessGrant, *accessv1.AccessSession) {
		return func(_ *accessv1.AccessTarget, _ *accessv1.AccessGrant, s *accessv1.AccessSession) {
			s.Spec.GrantRef, s.Spec.BreakGlass, s.Spec.Account = nil, &accessv1.BreakGlass{Reason: "the database is down"}, account
		}
	}
	for _, c := range []struct {
		name, account, why string
		change             func(*accessv1.AccessTarget, *accessv1.AccessGrant, *accessv1.AccessSession)
	}{
		{"a grant of a principal", "ops", "", func(*accessv1.AccessTarget, *accessv1.AccessGrant, *accessv1.AccessSession) {}},
		{"a grant of the second principal", "deploy", "", func(_ *accessv1.AccessTarget, g *accessv1.AccessGrant, s *accessv1.AccessSession) {
			g.Spec.Account, s.Spec.Account = "deploy", "deploy"
		}},
		{"break-glass as a principal", "deploy", "", breakGlass("deploy")},
		{"a grant of an account the target does not name", "", `account \"root\" is not one of its principals ops, deploy`,
			func(_ *accessv1.AccessTarget, g *accessv1.AccessGrant, s *accessv1.AccessSession) {
				g.Spec.Account, s.Spec.Account = "root", "root"
			}},
		{"break-glass as an account the target does not name", "", `account \"root\" is not one of its principals ops, deploy`, breakGlass("root")},
		{"break-glass with no account", "", `account \"\" is not one of its principals ops, deploy`, breakGlass("")},
		{"a session of another account than its grant's", "", "the grant names another target, subject or account",
			func(_ *accessv1.AccessTarget, _ *accessv1.AccessGrant, s *accessv1.AccessSession) {
				s.Spec.Account = "deploy"
			}},
		{"a target without its ssh block", "", "kind ssh is unknown or its target is not valid",
			func(tg *accessv1.AccessTarget, _ *accessv1.AccessGrant, _ *accessv1.AccessSession) { tg.Spec.SSH = nil }},
	} {
		tg, g, s := sshObjects()
		c.change(tg, g, s)
		rig := newSessRig(t, tg, g, s)
		logged := []string{}
		ctx := log.IntoContext(context.Background(), funcr.New(func(_, args string) { logged = append(logged, args) }, funcr.Options{}))
		if _, err := rig.r.Reconcile(ctx, ctrl.Request{NamespacedName: sessKey}); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		st := rig.session(t).Status
		if c.why != "" {
			refused := slices.ContainsFunc(logged, func(l string) bool {
				return strings.Contains(l, "the session cannot start") && strings.Contains(l, c.why)
			})
			if st.Phase != accessv1.PhaseClosing || st.EndReason != accessv1.EndStartFailed || len(rig.creates) != 0 || !refused {
				t.Errorf("%s: phase %q, reason %q, created %v, logged %v; want start-failed, nothing created, %q", c.name, st.Phase, st.EndReason, rig.creates, logged, c.why)
			}
			continue
		}
		if st.Phase != accessv1.PhaseStarting || st.TargetPod != nil || st.PodRef == nil || *st.PodRef != (accessv1.PodRef{Namespace: "acme", Name: podKey.Name}) ||
			!slices.Equal(rig.creates, all3) || !slices.Equal(rig.existsAt(sshKey), all3) || len(rig.exists()) != 0 {
			t.Fatalf("%s: phase %q, target pod %v, pod %v, created %v, holds %v beside the target and %v in the controller's namespace",
				c.name, st.Phase, st.TargetPod, st.PodRef, rig.creates, rig.existsAt(sshKey), rig.exists())
		}
		var pod corev1.Pod
		class := &unstructured.Unstructured{}
		class.SetGroupVersionKind(gvs["SecretProviderClass"].WithKind("SecretProviderClass"))
		if err := rig.c.Get(ctx, sshKey, &pod); err != nil {
			t.Fatal(err)
		}
		if err := rig.c.Get(ctx, sshKey, class); err != nil {
			t.Fatal(err)
		}
		var cfg kinds.Config
		if err := json.Unmarshal([]byte(pod.Annotations[kinds.AnnotationConfig]), &cfg); err != nil {
			t.Fatal(err)
		}
		raw, _, _ := unstructured.NestedString(class.Object, "spec", "parameters", "objects")
		role, _, _ := unstructured.NestedString(class.Object, "spec", "parameters", "roleName")
		var objs []mounted
		if err := json.Unmarshal([]byte(raw), &objs); err != nil {
			t.Fatal(err)
		}
		args := map[string]string{"valid_principals": c.account, "cert_type": "user", "key_type": "ed25519", "key_id": string(s.UID), "ttl": "5m"}
		want := []mounted{{"ssh-key", "ssh/issue/acc.acme.shell", "private_key", "PUT", args}, {"ssh-cert", "ssh/issue/acc.acme.shell", "signed_key", "PUT", args}}
		if pod.Spec.ServiceAccountName != SessionServiceAccount || cfg.Protocol != "ssh" || cfg.Params["username"] != c.account || cfg.Params["hostname"] != "192.0.2.10" ||
			role != "access-session" || !reflect.DeepEqual(objs, want) {
			t.Errorf("%s: account %q, protocol %q, params %v, mount role %q, objects %+v", c.name, pod.Spec.ServiceAccountName, cfg.Protocol, cfg.Params, role, objs)
		}
	}
}

// TestSessionSSH_CloseBesideTheTarget: a started session of kind ssh, deleted,
// removes its pod, then its mount class, then its policy, from the target's
// namespace, and is released.
func TestSessionSSH_CloseBesideTheTarget(t *testing.T) {
	ctx := context.Background()
	tg, g, s := sshObjects()
	rig := newSessRig(t, tg, g, s)
	rig.reconcile(t)
	rig.update(t, &corev1.Pod{}, sshKey, func(o client.Object) {
		p := o.(*corev1.Pod)
		p.Status.Phase, p.Status.PodIP = corev1.PodRunning, "10.0.0.9"
	})
	rig.reconcile(t)
	if err := rig.c.Delete(ctx, rig.session(t)); err != nil {
		t.Fatal(err)
	}
	rig.deletes = nil
	for range 9 { // nothing was recorded: closed at the second empty list, sealRetry after the first
		if err := rig.c.Get(ctx, sessKey, &accessv1.AccessSession{}); apierrors.IsNotFound(err) {
			break
		}
		rig.now = rig.now.Add(closeWait / 2)
		rig.reconcile(t)
	}
	// The passes after the pod, up to the seal, remove the gone class and policy again: the order is in the first three.
	if err := rig.c.Get(ctx, sessKey, &accessv1.AccessSession{}); !apierrors.IsNotFound(err) || len(rig.existsAt(sshKey)) != 0 || len(rig.deletes) < 3 ||
		!slices.Equal(rig.deletes[:3], []string{"Pod", "SecretProviderClass", "CiliumNetworkPolicy"}) || slices.Contains(rig.deletes[1:], "Pod") {
		t.Fatalf("the closed session: deleted %v, holds %v beside the target, released: %v", rig.deletes, rig.existsAt(sshKey), err)
	}
}

// TestSessionSSH_DeletedBeforeThePod: a session of kind ssh whose pod was
// refused records no pod; deleted, it still removes the policy and the mount
// class it left beside the target, and is released.
func TestSessionSSH_DeletedBeforeThePod(t *testing.T) {
	ctx := context.Background()
	tg, g, s := sshObjects()
	rig := newSessRig(t, tg, g, s)
	rig.failCreate = "Pod"
	if _, err := rig.r.Reconcile(ctx, ctrl.Request{NamespacedName: sessKey}); err == nil || !slices.Equal(rig.existsAt(sshKey), all3[:2]) || rig.session(t).Status.PodRef != nil {
		t.Fatalf("the half start: %v, holds %v, pod %v", err, rig.existsAt(sshKey), rig.session(t).Status.PodRef)
	}
	if err := rig.c.Delete(ctx, rig.session(t)); err != nil {
		t.Fatal(err)
	}
	for range 9 { // nothing was recorded: closed at the second empty list, sealRetry after the first
		if err := rig.c.Get(ctx, sessKey, &accessv1.AccessSession{}); apierrors.IsNotFound(err) {
			break
		}
		rig.now = rig.now.Add(closeWait / 2)
		rig.reconcile(t)
	}
	if err := rig.c.Get(ctx, sessKey, &accessv1.AccessSession{}); !apierrors.IsNotFound(err) || len(rig.existsAt(sshKey)) != 0 {
		t.Fatalf("the deleted session left %v beside the target, released: %v", rig.existsAt(sshKey), err)
	}
}
