package controller

// tenant_tls_repeat_test.go — NET-632: a failed issuance is asked for again
// within minutes, a bounded number of times and never under a rate limit, and an
// Organization without a served certificate is not Ready.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
)

// The Issuing messages cert-manager v1.16.5 writes for the ways an Order fails
// when the authority does not find what it has just made. A challenge it did not
// find is not named on the Certificate: only the state of its Order is.
const (
	tlsOrderFailed         = `The certificate request has failed to complete and will be retried: Failed to wait for order resource "o" to become ready: order is in `
	tlsNotDeliveredIssuing = tlsOrderFailed + `"errored" state: Failed to finalize Order: 404 urn:ietf:params:acme:error:malformed: Certificate not found`
	tlsNoOrderIssuing      = tlsOrderFailed + `"errored" state: Failed to retrieve Order resource: 404 urn:ietf:params:acme:error:malformed: No order for ID 1`
	tlsNoChallengeIssuing  = tlsOrderFailed + `"errored" state: Error accepting challenge: 404 urn:ietf:params:acme:error:malformed: No such challenge`
	tlsInvalidOrderIssuing = tlsOrderFailed + `"invalid" state: `
)

// certManagerFake plays cert-manager on the fake cluster: it keeps the count and
// the time of the failures, as the real one does, and counts the issuances the
// controller asks for through the status of the Certificate. Its request manager
// makes a new request and Order only when the last failure is before the
// lastTransitionTime of Issuing=True; otherwise the failed ones stay.
type certManagerFake struct {
	t        *testing.T
	inner    client.Client
	names    orgConsoleTLSNames
	asked    int
	failures int64
	refuse   error
}

// wrap returns r's client with the Certificate's status writes counted. The fake
// client keeps a Certificate's status in the object, so the write goes there.
func (f *certManagerFake) wrap(r *Reconciler) {
	f.inner = r.Client
	r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, cl client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			switch obj.GetObjectKind().GroupVersionKind() {
			case certificateRequestGVK:
				return cl.Update(ctx, obj)
			case certificateGVK:
			default:
				return cl.SubResource(sub).Update(ctx, obj, opts...)
			}
			if f.refuse != nil {
				return f.refuse
			}
			u := obj.(*unstructured.Unstructured)
			failed, _, _ := unstructured.NestedString(u.Object, "status", "lastFailureTime")
			was, errWas := time.Parse(time.RFC3339, failed)
			since, errSince := time.Parse(time.RFC3339, issuingSince(u))
			if errWas != nil || errSince != nil || !was.Before(since) {
				f.t.Errorf("Issuing since %q after a failure at %q: cert-manager keeps the failed Order", issuingSince(u), failed)
			}
			f.asked++
			return cl.Update(ctx, obj)
		},
	})
}

// issuingSince is the lastTransitionTime of a condition Issuing=True, else "".
func issuingSince(cert *unstructured.Unstructured) string {
	conds, _, _ := unstructured.NestedSlice(cert.Object, "status", "conditions")
	for _, c := range conds {
		if m, _ := c.(map[string]any); m["type"] == "Issuing" && m["status"] == "True" {
			s, _ := m["lastTransitionTime"].(string)
			return s
		}
	}
	return ""
}

func (f *certManagerFake) cert() *unstructured.Unstructured {
	f.t.Helper()
	cert := &unstructured.Unstructured{}
	cert.SetGroupVersionKind(certificateGVK)
	if err := f.inner.Get(context.Background(), client.ObjectKey{Namespace: consoleTLSDefaultCertNamespace, Name: f.names.CertName}, cert); err != nil {
		f.t.Fatalf("read the Certificate: %v", err)
	}
	return cert
}

// fail ends the running issuance as certificates-issuing does.
func (f *certManagerFake) fail(at time.Time, message string) {
	f.t.Helper()
	f.failures++
	cert := f.cert()
	cert.Object["status"] = map[string]any{
		"failedIssuanceAttempts": f.failures,
		"lastFailureTime":        at.UTC().Format(time.RFC3339),
		"conditions": []any{
			map[string]any{"type": "Ready", "status": "False", "reason": "DoesNotExist", "message": "Issuing certificate as Secret does not exist"},
			map[string]any{"type": "Issuing", "status": "False", "reason": "Failed", "message": message, "lastTransitionTime": at.UTC().Format(time.RFC3339)},
		},
	}
	if err := f.inner.Update(context.Background(), cert); err != nil {
		f.t.Fatalf("fail the issuance: %v", err)
	}
}

// issue ends the running issuance with a certificate: the Secret first.
func (f *certManagerFake) issue() {
	f.t.Helper()
	if err := f.inner.Create(context.Background(), issuedSecret(f.names, "CERT-BYTES", "KEY-BYTES")); err != nil {
		f.t.Fatalf("write the TLS Secret: %v", err)
	}
	f.failures = 0
	setCertStatus(f.t, f.inner, f.names.CertName, "issued")
}

func (f *certManagerFake) issuing() certCondition {
	f.t.Helper()
	c := readCertificateState(f.cert()).Issuing
	if c == nil {
		f.t.Fatal("the Certificate has no condition Issuing")
	}
	return *c
}

// repeatFixture is an Organization whose vCluster and plan boundary are up, on a
// cluster with the console Gateway and the ClusterIssuer.
func repeatFixture(t *testing.T) (*Reconciler, *certManagerFake) {
	t.Helper()
	org := poolOrg()
	r, _, _ := makeReconciler(t, org,
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "acme"}},
		readyVClusterHR("acme"),
		boundaryLimitRange("acme"),
		boundaryResourceQuota("acme"), platformResourceQuota("acme"),
		consoleGateway(),
	)
	for _, gvk := range []schema.GroupVersionKind{certificateGVK, clusterIssuerGVK, certificateRequestGVK,
		acmeOrderListGVK.GroupVersion().WithKind("Order"), acmeOrderListGVK.GroupVersion().WithKind("Challenge")} {
		if !r.Scheme().Recognizes(gvk) {
			r.Scheme().AddKnownTypeWithName(gvk, &unstructured.Unstructured{})
			r.Scheme().AddKnownTypeWithName(gvk.GroupVersion().WithKind(gvk.Kind+"List"), &unstructured.UnstructuredList{})
		}
	}
	issuer := &unstructured.Unstructured{}
	issuer.SetGroupVersionKind(clusterIssuerGVK)
	issuer.SetName(consoleTLSDefaultClusterIssuer)
	if err := r.Create(context.Background(), issuer); err != nil {
		t.Fatalf("seed ClusterIssuer: %v", err)
	}
	names, ok := orgConsoleTLSNamesForOrg(org)
	if !ok {
		t.Fatal("the fixture Organization has no host")
	}
	f := &certManagerFake{t: t, names: names}
	f.wrap(r)
	return r, f
}

// pass runs one Reconcile and returns its result with TLSReady and Ready.
func pass(t *testing.T, r *Reconciler) (ctrl.Result, orgapi.Condition, orgapi.Condition, orgapi.Organization) {
	t.Helper()
	res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "acme"}})
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	var got orgapi.Organization
	if err := r.Get(context.Background(), client.ObjectKey{Name: "acme"}, &got); err != nil {
		t.Fatal(err)
	}
	tls := conditionOf(&got, tlsReadyType)
	if tls == nil {
		t.Fatalf("no TLSReady on the status: %+v", got.Status.Conditions)
	}
	return res, *tls, mustReadyCondition(t, got), got
}

// TestTLSRepeat_AFailedLastStepEndsWithTheHostServed is the whole path: the
// first order fails at its last step, the controller asks again after a minute,
// the second is issued, and only then is the Organization Ready.
func TestTLSRepeat_AFailedLastStepEndsWithTheHostServed(t *testing.T) {
	r, f := repeatFixture(t)
	t0 := time.Date(2026, 12, 30, 1, 0, 0, 0, time.UTC)
	now := t0
	r.Now = func() time.Time { return now }

	// Requested, not issued: the vCluster is up and the Organization is not
	// Ready, on both signals the console reads.
	reconcileToStatus(t, r, "acme")
	_, tls, ready, org := pass(t, r)
	if tls.Reason != tlsReasonIssuing || ready.Status != "False" || ready.Reason != "ProvisioningIncomplete" ||
		org.Status.VCluster.Phase == "Ready" || !strings.Contains(ready.Message, f.names.WildcardHost) {
		t.Fatalf("no certificate yet: TLSReady %+v, Ready %+v, phase %q", tls, ready, org.Status.VCluster.Phase)
	}

	// The last step fails. The pause is not over: nothing is asked for, and the
	// pass comes back when it is.
	f.fail(t0, tlsNotDeliveredIssuing)
	now = t0.Add(20 * time.Second)
	res, tls, ready, _ := pass(t, r)
	if f.asked != 0 || res.RequeueAfter != 40*time.Second {
		t.Fatalf("20 s after the failure: asked %d times, requeue %s; want 0 and 40s", f.asked, res.RequeueAfter)
	}
	if tls.Status != "False" || tls.Reason != tlsReasonRefused || !strings.Contains(tls.Message, "404") || !strings.Contains(tls.Message, "try 2 follows 1m0s") {
		t.Fatalf("TLSReady = %+v, want the reason and the next try", tls)
	}
	if ready.Status != "False" || !strings.Contains(ready.Message, "404") {
		t.Fatalf("Ready = %+v, want False with the reason", ready)
	}

	// The pause is over: asked for once, the way cmctl renew does, and nothing
	// of the count is lost.
	now = t0.Add(time.Minute)
	pass(t, r)
	if c := f.issuing(); f.asked != 1 || c.Status != "True" || c.Reason != "ManuallyTriggered" {
		t.Fatalf("after the pause: asked %d times, Issuing %+v", f.asked, c)
	}
	if n, _, _ := unstructured.NestedInt64(f.cert().Object, "status", "failedIssuanceAttempts"); n != 1 {
		t.Fatalf("the repeat changed cert-manager's count of failures to %d", n)
	}
	// A pass while the new order runs asks for nothing.
	if _, tls, _, _ = pass(t, r); f.asked != 1 || tls.Reason != tlsReasonIssuing {
		t.Fatalf("while the second order runs: asked %d times, TLSReady %+v", f.asked, tls)
	}

	f.issue()
	_, tls, ready, _ = pass(t, r)
	if tls.Status != "True" || ready.Status != "True" {
		t.Fatalf("issued: TLSReady %+v, Ready %+v; want both True", tls, ready)
	}
	gw := &unstructured.Unstructured{}
	gw.SetGroupVersionKind(gatewayGVK)
	if err := r.Get(context.Background(), client.ObjectKey{Namespace: consoleGatewayDefaultNamespace, Name: consoleGatewayDefaultName}, gw); err != nil {
		t.Fatal(err)
	}
	if !hasListener(gw, f.names.HTTPSName, f.names.CertName) || secretIn(t, r.Client, f.names.CertName) == nil {
		t.Fatalf("the listener %s does not serve the issued Secret %s", f.names.HTTPSName, f.names.CertName)
	}
}

// A pass that fails at a later step comes back when the repeat is due, not after
// the pause of the failure: the certificate does not wait for the realm.
func TestTLSRepeat_IsNotHeldByAFailedRealm(t *testing.T) {
	r, f := repeatFixture(t)
	t0 := time.Date(2026, 12, 30, 1, 0, 0, 0, time.UTC)
	now := t0
	r.Now = func() time.Time { return now }
	reconcileToStatus(t, r, "acme")

	r.PerOrgRealmEnabled = true
	r.Realms = failingRealms{}
	f.fail(t0, tlsNotDeliveredIssuing)
	pass(t, r) // the finalizer of the realm
	for _, tc := range []struct{ after, want time.Duration }{
		{10 * time.Second, 30 * time.Second}, // the repeat is further away than the pause
		{45 * time.Second, 15 * time.Second},
	} {
		now = t0.Add(tc.after)
		res, _, ready, _ := pass(t, r)
		if ready.Reason != "PerOrgRealmFailed" || f.asked != 0 {
			t.Fatalf("%s after the failure: Ready %+v, asked %d times", tc.after, ready, f.asked)
		}
		if res.RequeueAfter != tc.want {
			t.Errorf("%s after the failure: the next pass comes after %s, want %s", tc.after, res.RequeueAfter, tc.want)
		}
	}
}

type failingRealms struct{ OrganizationRealms }

func (failingRealms) EnsureRealm(context.Context, OrganizationRealm) (string, error) {
	return "", errors.New("HTTP 503")
}

// TestTLSRepeat_AndTheWithdrawnRoute holds two rules at once. An Organization that
// served loses its certificate, whose new issuance fails at the last step, while
// its console route cannot be read. The first status write of that pass withdraws
// TLSReady and ConsoleRouteReady together, and from then on neither a repeat nor
// the return of the route brings back a condition that the other one lacks.
func TestTLSRepeat_AndTheWithdrawnRoute(t *testing.T) {
	r, f := repeatFixture(t)
	r.Scheme().AddKnownTypeWithName(httpRouteGVK, &unstructured.Unstructured{})
	r.Scheme().AddKnownTypeWithName(httpRouteListGVK, &unstructured.UnstructuredList{})
	t0 := time.Date(2026, 12, 30, 1, 0, 0, 0, time.UTC)
	now := t0
	r.Now = func() time.Time { return now }
	var routeErr error
	var writes []string // "<TLSReady> <ConsoleRouteReady>" of every status write
	r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if routeErr != nil && obj.GetObjectKind().GroupVersionKind() == httpRouteGVK {
				return routeErr
			}
			return cl.Get(ctx, key, obj, opts...)
		},
		SubResourceUpdate: func(ctx context.Context, cl client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			if org, ok := obj.(*orgapi.Organization); ok {
				writes = append(writes, servingOf(org))
			}
			return cl.SubResource(sub).Update(ctx, obj, opts...)
		},
	})
	// step runs one pass and checks the conditions it leaves and every status it
	// wrote on the way.
	step := func(what, serving, readyWant string, asked int) {
		t.Helper()
		writes = nil
		_, tls, ready, org := pass(t, r)
		if got := servingOf(&org); got != serving || ready.Status != readyWant || f.asked != asked {
			t.Fatalf("%s: TLSReady and ConsoleRouteReady %q, Ready %+v, asked %d times; want %q, %s, %d\nTLSReady %+v", what, got, ready, f.asked, serving, readyWant, asked, tls)
		}
		for _, w := range writes {
			if w != serving {
				t.Errorf("%s: a status write said %q, want %q in each of %v", what, w, serving, writes)
			}
		}
	}

	reconcileToStatus(t, r, "acme")
	f.issue()
	pass(t, r)
	step("it serves", "True True", "True", 0)

	if err := f.inner.Delete(context.Background(), secretIn(t, f.inner, f.names.CertName)); err != nil {
		t.Fatal(err)
	}
	f.fail(t0, tlsNotDeliveredIssuing)
	routeErr = errors.New("the region does not answer")
	step("the certificate failed, the route is not read", "False False", "False", 0)
	if len(writes) == 0 {
		t.Fatal("the pass wrote no status")
	}
	now = t0.Add(time.Minute)
	step("the repeat", "False False", "False", 1)
	routeErr = nil
	step("the route is back, the new order runs", "False True", "False", 1)
	f.issue()
	step("the certificate arrives", "True True", "True", 1)
}

// servingOf is the status of TLSReady and of ConsoleRouteReady.
func servingOf(org *orgapi.Organization) string {
	var out [2]string
	for i, typ := range []string{tlsReadyType, consoleRouteReadyType} {
		if c := conditionOf(org, typ); c != nil {
			out[i] = c.Status
		}
	}
	return out[0] + " " + out[1]
}

// hasListener reports a listener of the name whose certificate is the Secret.
func hasListener(gw *unstructured.Unstructured, name, secret string) bool {
	listeners, _, _ := unstructured.NestedSlice(gw.Object, "spec", "listeners")
	for _, l := range listeners {
		m, _ := l.(map[string]any)
		refs, _, _ := unstructured.NestedSlice(m, "tls", "certificateRefs")
		if m["name"] != name || len(refs) != 1 {
			continue
		}
		ref, _ := refs[0].(map[string]any)
		return ref["name"] == secret
	}
	return false
}

// TestTLSRepeat_ACostlyFailureIsBounded: every try fails where it can have used a
// certificate. Two repeats are made, 1 and 3 minutes after the failure before
// each, and then none, however often the Organization is reconciled. Every pass
// is a controller that has just started, so nothing of the count is in memory;
// failures that cost nothing in between do not use it up.
func TestTLSRepeat_ACostlyFailureIsBounded(t *testing.T) {
	r, f := repeatFixture(t)
	now := time.Date(2026, 12, 30, 1, 0, 0, 0, time.UTC)
	r.Now = func() time.Time { return now }
	reconcileToStatus(t, r, "acme")
	restarted := func() *Reconciler { return newReconcilerLike(r) }
	for range 3 { // three failed proofs first: they are not counted
		f.fail(now, tlsInvalidOrderIssuing)
		now = now.Add(time.Hour)
		pass(t, restarted())
	}
	before := f.asked
	f.fail(now, tlsNotDeliveredIssuing)
	// The count lies on the Certificate: one kept in memory is gone here.
	counted := func(n int) {
		t.Helper()
		want := fmt.Sprintf("%s %d", now.Format(time.RFC3339), n)
		pass(t, restarted())
		if got := f.cert().GetAnnotations()[tlsCostlyAnnotation]; got != want {
			t.Fatalf("the Certificate counts %q, want %q", got, want)
		}
	}
	counted(1)
	for i, pause := range []time.Duration{time.Minute, 3 * time.Minute} {
		now = now.Add(pause - time.Second)
		if pass(t, restarted()); f.asked != before+i {
			t.Fatalf("repeat %d came before its pause of %s", i+1, pause)
		}
		now = now.Add(time.Second)
		if pass(t, restarted()); f.asked != before+i+1 {
			t.Fatalf("repeat %d was not made after %s: asked %d times", i+1, pause, f.asked-before)
		}
		f.fail(now, tlsNotDeliveredIssuing)
		counted(i + 2)
	}
	for range 200 {
		now = now.Add(20 * time.Minute)
		if _, tls, ready, _ := pass(t, restarted()); f.asked != before+2 || tls.Reason != tlsReasonRefused || ready.Status != "False" ||
			!strings.Contains(tls.Message, "3 tries can each have used one") {
			t.Fatalf("after three costly failures: asked %d times, TLSReady %+v, Ready %+v", f.asked-before, tls, ready)
		}
	}
	// Its tries are spent: a rate limit after them is left to cert-manager.
	f.fail(now, tlsRateLimitedIssuing)
	now = now.Add(30 * time.Hour)
	if _, tls, _, _ := pass(t, restarted()); f.asked != before+2 || tls.Reason != tlsReasonRateLimited {
		t.Fatalf("a rate limit after three costly failures: asked %d times, TLSReady %+v", f.asked-before, tls)
	}
	// A success ends the count: the next first failure is asked for again.
	f.failures = 0
	f.fail(now, tlsNotDeliveredIssuing)
	now = now.Add(time.Minute)
	if pass(t, restarted()); f.asked != before+3 {
		t.Fatalf("after a success: asked %d times, want 3", f.asked-before)
	}
}

// newReconcilerLike is r after a restart: its configuration and its cluster, and
// nothing it kept in memory.
func newReconcilerLike(r *Reconciler) *Reconciler {
	again := *r
	again.signIns = nil
	return &again
}

// TestTLSRepeat_AFailedProofGoesOn: a fault that costs no certificate is asked
// for again as long as it lasts, never more than an hour later on the first day
// and 6 hours later after it, and in 7 days with not more than 51 orders. It is
// asked for at the full hour too, when cert-manager would have asked by itself.
func TestTLSRepeat_AFailedProofGoesOn(t *testing.T) {
	r, f := repeatFixture(t)
	t0 := time.Date(2026, 12, 30, 1, 0, 0, 0, time.UTC)
	now := t0
	r.Now = func() time.Time { return now }
	reconcileToStatus(t, r, "acme")
	f.fail(now, tlsInvalidOrderIssuing)
	var tries []time.Duration
	for now.Sub(t0) < 7*24*time.Hour {
		asked := f.asked
		res, _, _, _ := pass(t, r)
		if f.asked > asked {
			tries = append(tries, now.Sub(t0))
			f.fail(now, tlsInvalidOrderIssuing)
			continue
		}
		if res.RequeueAfter <= 0 {
			t.Fatalf("after %s: no repeat and no requeue", now.Sub(t0))
		}
		now = now.Add(res.RequeueAfter)
	}
	day := 0
	for i, at := range tries {
		if at < 24*time.Hour {
			day++
		}
		if i > 1 {
			if gap := at - tries[i-1]; gap > 6*time.Hour || (at < 24*time.Hour && gap > time.Hour) {
				t.Errorf("%s without a try before %s", gap, at)
			}
		}
	}
	// The first order is cert-manager's own.
	if tries[0] != time.Minute || tries[1] != 16*time.Minute || tries[2] != time.Hour || day+1 != 26 || len(tries)+1 != 51 {
		t.Fatalf("%d orders in 7 days, %d on the first day, the repeats at %v", len(tries)+1, day+1, tries)
	}
}

// TestTLSRepeat_AHungOrderIsEnded: a Challenge failed and the Order stayed
// pending. The request is marked as failed, once and only when it is old enough
// and nothing of it can go on; an Order that waits for its proof is left alone.
func TestTLSRepeat_AHungOrderIsEnded(t *testing.T) {
	t0 := time.Date(2026, 12, 30, 1, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		name, order, challenge string
		age                    time.Duration
		ended                  bool
	}{
		{"hung", "pending", "expired", 5 * time.Minute, true},
		{"a refused proof the order does not show", "pending", "invalid", time.Hour, true},
		{"too young", "pending", "expired", 4 * time.Minute, false},
		{"a slow proof", "pending", "pending", 24 * time.Hour, false},
		{"the order goes on", "ready", "expired", time.Hour, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, f := repeatFixture(t)
			r.Now = func() time.Time { return t0.Add(c.age) }
			reconcileToStatus(t, r, "acme")
			owned := func(gvk schema.GroupVersionKind, name, state string, owner *unstructured.Unstructured) *unstructured.Unstructured {
				u := &unstructured.Unstructured{Object: map[string]any{"status": map[string]any{"state": state, "conditions": []any{}}}}
				u.SetGroupVersionKind(gvk)
				u.SetNamespace(consoleTLSDefaultCertNamespace)
				u.SetName(name)
				u.SetUID(types.UID(name))
				u.SetCreationTimestamp(metav1.NewTime(t0))
				u.SetOwnerReferences([]metav1.OwnerReference{*metav1.NewControllerRef(owner, owner.GroupVersionKind())})
				if err := f.inner.Create(context.Background(), u); err != nil {
					t.Fatal(err)
				}
				return u
			}
			req := owned(certificateRequestGVK, f.names.CertName+"-1", "", f.cert())
			order := owned(acmeOrderListGVK.GroupVersion().WithKind("Order"), "o", c.order, req)
			owned(acmeOrderListGVK.GroupVersion().WithKind("Challenge"), "c1", "valid", order)
			owned(acmeOrderListGVK.GroupVersion().WithKind("Challenge"), "c2", c.challenge, order)
			if res, _, _, _ := pass(t, r); res.RequeueAfter <= 0 || res.RequeueAfter > tlsHungAfter {
				t.Fatalf("the next look is in %s", res.RequeueAfter)
			}
			if err := f.inner.Get(context.Background(), client.ObjectKeyFromObject(req), req); err != nil {
				t.Fatal(err)
			}
			ready := readCertificateState(req).Ready
			at, _, _ := unstructured.NestedString(req.Object, "status", "failureTime")
			if ended := ready != nil && ready.Status == "False" && ready.Reason == "Failed" && at != ""; ended != c.ended {
				t.Fatalf("the request is ended: %v (%+v, %q), want %v", ended, ready, at, c.ended)
			}
			if f.asked != 0 {
				t.Fatal("asked for a new order before cert-manager counted the failure")
			}
			if st := (certificateState{Issuing: ready}); c.ended && st.costly() {
				t.Fatal("a hung order counts as one that can have used a certificate")
			}
		})
	}
}

// TestTLSRepeat_WhateverTheFailureSaid: the repeat does not hang on the words of
// one failure, and the status says when the authority did not find its own work.
func TestTLSRepeat_WhateverTheFailureSaid(t *testing.T) {
	t0 := time.Date(2026, 12, 30, 1, 0, 0, 0, time.UTC)
	for name, c := range map[string]struct {
		message string
		says404 bool
	}{
		"finalize: certificate not found": {tlsNotDeliveredIssuing, true},
		"no order for the ID":             {tlsNoOrderIssuing, true},
		"no such challenge":               {tlsNoChallengeIssuing, true},
		"the order is invalid, no reason": {tlsInvalidOrderIssuing, false},
		"the DNS proof failed":            {tlsRefusedIssuing, false},
	} {
		t.Run(name, func(t *testing.T) {
			r, f := repeatFixture(t)
			now := t0.Add(59 * time.Second)
			r.Now = func() time.Time { return now }
			reconcileToStatus(t, r, "acme")
			f.fail(t0, c.message)
			_, tls, ready, _ := pass(t, r)
			if f.asked != 0 || tls.Reason != tlsReasonRefused || ready.Status != "False" || strings.Contains(tls.Message, "(404)") != c.says404 {
				t.Fatalf("before the pause: asked %d times, TLSReady %+v, Ready %+v", f.asked, tls, ready)
			}
			now = t0.Add(time.Minute)
			if pass(t, r); f.asked != 1 {
				t.Fatalf("after the pause: asked %d times, want 1", f.asked)
			}
			// The authority's limit ends the quick repeats; one follows after 6 hours.
			f.fail(now, tlsRateLimitedIssuing)
			now = now.Add(6*time.Hour - time.Second)
			if res, tls, _, _ := pass(t, r); f.asked != 1 || res.RequeueAfter != time.Second || tls.Reason != tlsReasonRateLimited || !strings.Contains(tls.Message, "rate limit") {
				t.Fatalf("under the rate limit: asked %d times, requeue %s, TLSReady %+v", f.asked, res.RequeueAfter, tls)
			}
			now = now.Add(time.Second)
			if pass(t, r); f.asked != 2 {
				t.Fatalf("6 hours after the rate limit: asked %d times, want 2", f.asked)
			}
		})
	}
}

// TestTLSRepeat_NotWhereItCannotHelp: a refusal under the rate limit, a status
// without cert-manager's count, a renewal of a certificate that serves and an
// expired one are not asked for again; a repeat the API server refuses is retried.
func TestTLSRepeat_NotWhereItCannotHelp(t *testing.T) {
	t0 := time.Date(2026, 12, 30, 1, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		name, message string
		change        func(status map[string]any)
		reason        string
	}{
		{"rate limit", tlsRateLimitedIssuing, nil, tlsReasonRateLimited},
		{"no count", tlsNotDeliveredIssuing, func(s map[string]any) { delete(s, "failedIssuanceAttempts") }, tlsReasonRefused},
		{"no time", tlsNotDeliveredIssuing, func(s map[string]any) { delete(s, "lastFailureTime") }, tlsReasonRefused},
		{"a renewal while the certificate serves", tlsNotDeliveredIssuing, func(s map[string]any) {
			s["conditions"].([]any)[0].(map[string]any)["status"] = "True"
		}, tlsReasonRenewalRefused},
		{"another issuer while the certificate serves", tlsNotDeliveredIssuing, func(s map[string]any) {
			s["conditions"].([]any)[0].(map[string]any)["reason"] = "IncorrectIssuer"
			s["notAfter"] = "2027-03-01T00:00:00Z"
		}, tlsReasonRenewalRefused},
		{"expired", tlsNotDeliveredIssuing, func(s map[string]any) {
			s["conditions"].([]any)[0].(map[string]any)["reason"] = "Expired"
			s["notAfter"] = "2026-12-29T00:00:00Z"
		}, tlsReasonExpired},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, f := repeatFixture(t)
			r.Now = func() time.Time { return t0.Add(time.Hour) }
			reconcileToStatus(t, r, "acme")
			f.fail(t0, c.message)
			if c.change != nil {
				cert := f.cert()
				c.change(cert.Object["status"].(map[string]any))
				if err := f.inner.Update(context.Background(), cert); err != nil {
					t.Fatal(err)
				}
			}
			if c.reason == tlsReasonRenewalRefused {
				if err := f.inner.Create(context.Background(), issuedSecret(f.names, "CERT-BYTES", "KEY-BYTES")); err != nil {
					t.Fatal(err)
				}
			}
			_, tls, ready, _ := pass(t, r)
			if f.asked != 0 || tls.Reason != c.reason || (ready.Status == "True") != (c.reason == tlsReasonRenewalRefused) {
				t.Fatalf("asked %d times, TLSReady %+v, Ready %+v; want 0 and %s", f.asked, tls, ready, c.reason)
			}
		})
	}
	t.Run("the write is refused", func(t *testing.T) {
		r, f := repeatFixture(t)
		r.Now = func() time.Time { return t0.Add(time.Hour) }
		reconcileToStatus(t, r, "acme")
		f.fail(t0, tlsNotDeliveredIssuing)
		f.refuse = errors.New("conflict")
		if res, tls, _, _ := pass(t, r); res.RequeueAfter != time.Minute || !strings.Contains(tls.Message, "could not be asked for again") || strings.Contains(tls.Message, "conflict") {
			t.Fatalf("requeue %s, TLSReady %+v; want 1m and no error text", res.RequeueAfter, tls)
		}
		f.refuse = nil
		if pass(t, r); f.asked != 1 {
			t.Fatalf("asked %d times after the refusal, want 1", f.asked)
		}
	})
}

// TestPostconditions_TLS: an unreadable Certificate is not evidence of absence, and
// neither is a region that does not have an issued one: a lost region must not
// turn every Organization not Ready.
func TestPostconditions_TLS(t *testing.T) {
	for _, c := range []struct {
		status, reason        string
		missing, unverifiable int
	}{
		{"True", tlsReasonIssued, 0, 0},
		{"True", tlsReasonRenewalRefused, 0, 0},
		{"Unknown", tlsReasonNotAttempted, 0, 0},
		{"False", tlsReasonError, 0, 1},
		{"False", tlsReasonIssuing, 1, 0},
		{"False", tlsReasonNotServed, 0, 1},
		{"False", tlsReasonExpired, 1, 0},
		{"False", tlsReasonRefused, 1, 0},
	} {
		var p provisioningPostconditions
		p.addTLS(tlsCondition(c.status, c.reason, "m"))
		if len(p.Missing) != c.missing || len(p.Unverifiable) != c.unverifiable {
			t.Errorf("%s %s: missing %v, unverifiable %v", c.status, c.reason, p.Missing, p.Unverifiable)
		}
	}
}
