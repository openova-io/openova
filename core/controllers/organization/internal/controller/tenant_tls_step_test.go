package controller

// tenant_tls_step_test.go — CTL-204: the TLS step of the organization-controller,
// the one writer of an Organization's console certificate, of the copies of its
// Secret and of its listeners and route in every region, and its condition
// TLSReady.
//
// The first test is the rule of the condition as one table of every combination
// of its inputs. The second adopts what catalyst-api wrote before CTL-204 (an
// Organization with an old Secret, with none, with an expired one, and with a
// Secret whose Certificate is gone) without a second certificate and without
// writing a Secret. The third changes the Organization's host. The fourth keeps
// the private key out of the status and the log. The fifth starts the
// controller's manager with the real SetupWithManager: the step runs after the
// identity step, every kind of status carries TLSReady by value, and the
// Certificate watch brings TLSReady=True when cert-manager issues. The others
// pin the route in every region, the watch's predicate and a status written once
// for two passes that fail alike.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	toolscache "k8s.io/client-go/tools/cache"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache/informertest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllertest"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
	"github.com/openova-io/openova/core/controllers/organization/internal/sourcehandover"
)

// The Issuing messages cert-manager writes when the ACME authority refuses an
// order: under its rate limit, and for another reason.
const (
	tlsRateLimitedIssuing = `The certificate request has failed to complete and will be retried: Failed to wait for order resource "o" to become ready: order is in "errored" state: Failed to create Order: 429 urn:ietf:params:acme:error:rateLimited: Error creating new order :: too many certificates (5) already issued for this exact set of domains in the last 168h0m0s`
	tlsRefusedIssuing     = `The certificate request has failed to complete and will be retried: Failed to finalize Order: 403 urn:ietf:params:acme:error:unauthorized: DNS problem: NXDOMAIN looking up TXT`
)

// tlsCertStates are the states a Certificate can be in when the step reads it;
// "absent" is no Certificate at all.
var tlsCertStates = []string{"absent", "requested", "issued", "renewing", "renewal-ratelimited",
	"renewal-refused", "expired", "ratelimited", "refused"}

// certStatus is the status cert-manager writes for a Certificate in the state.
func certStatus(state string) map[string]any {
	cond := func(typ, status, reason, message string) any {
		return map[string]any{"type": typ, "status": status, "reason": reason, "message": message}
	}
	ready := cond("Ready", "True", "Ready", "Certificate is up to date and has not expired")
	notReady := cond("Ready", "False", "DoesNotExist", "Issuing certificate as Secret does not exist")
	out := map[string]any{"notAfter": "2027-03-01T00:00:00Z"}
	switch state {
	case "requested":
		out["conditions"] = []any{notReady, cond("Issuing", "True", "DoesNotExist", "Issuing certificate as Secret does not exist")}
	case "issued":
		out["conditions"] = []any{ready}
	case "renewing":
		out["conditions"] = []any{ready, cond("Issuing", "True", "Renewing", "Renewing certificate as renewal was scheduled")}
	case "renewal-ratelimited":
		out["conditions"] = []any{ready, cond("Issuing", "False", "Failed", tlsRateLimitedIssuing)}
	case "renewal-refused":
		out["conditions"] = []any{ready, cond("Issuing", "False", "Failed", tlsRefusedIssuing)}
	case "expired":
		out["conditions"] = []any{cond("Ready", "False", "Expired", "Certificate expired on Sun, 01 Nov 2026 00:00:00 UTC"),
			cond("Issuing", "True", "Expired", "Renewing certificate as it has expired")}
	case "ratelimited":
		out["conditions"] = []any{notReady, cond("Issuing", "False", "Failed", tlsRateLimitedIssuing)}
	case "refused":
		out["conditions"] = []any{notReady, cond("Issuing", "False", "Failed", tlsRefusedIssuing)}
	}
	return out
}

// certHasSecret reports whether cert-manager has written the Secret in the state.
func certHasSecret(state string) bool {
	switch state {
	case "issued", "renewing", "renewal-ratelimited", "renewal-refused", "expired":
		return true
	}
	return false
}

// tlsCell is one combination of the inputs of the TLS step: the Organization's
// host (none, a pool parent, internal under the Sovereign's domain), the state
// of its Certificate, whether the ClusterIssuer exists, and the regions (one;
// two, the peer reachable; two, the peer's kubeconfig not wired).
type tlsCell struct {
	host, cert, regions string
	issuer              bool
}

type tlsWant struct {
	status, reason string
	retry          bool
}

// tlsRule is the table of the condition, written once; every cell is checked
// against it and none is left to refuse:
//
//  1. no host: Unknown NotAttempted, no retry, nothing written;
//  2. Certificate Ready=True: with a region not served, False
//     NotServedInEveryRegion and a retry; else True, CertificateRenewing while
//     Issuing=True, RenewalRefused when the renewal failed, CertificateIssued;
//  3. Ready=False Expired: False CertificateExpired;
//  4. the issuance refused (Issuing=False Failed): False RateLimited when the
//     authority named its rate limit, else False IssuanceRefused;
//  5. not issued yet: False IssuerNotFound without the ClusterIssuer, else False
//     CertificateIssuing;
//  6. in 3 to 5 the pass is retried only when a region was not written; the
//     Certificate watch announces the end of every other state.
func tlsRule(c tlsCell) tlsWant {
	if c.host == "none" {
		return tlsWant{"Unknown", "NotAttempted", false}
	}
	unwired := c.regions == "unwired"
	switch c.cert {
	case "issued", "renewing", "renewal-ratelimited", "renewal-refused":
		switch {
		case unwired:
			return tlsWant{"False", "NotServedInEveryRegion", true}
		case c.cert == "renewing":
			return tlsWant{"True", "CertificateRenewing", false}
		case c.cert == "issued":
			return tlsWant{"True", "CertificateIssued", false}
		}
		return tlsWant{"True", "RenewalRefused", false}
	case "expired":
		return tlsWant{"False", "CertificateExpired", unwired}
	case "ratelimited":
		return tlsWant{"False", "RateLimited", unwired}
	case "refused":
		return tlsWant{"False", "IssuanceRefused", unwired}
	}
	if !c.issuer {
		return tlsWant{"False", "IssuerNotFound", unwired}
	}
	return tlsWant{"False", "CertificateIssuing", unwired}
}

// tlsOrg is the Organization of a cell's host.
func tlsOrg(host string) *orgapi.Organization {
	org := multiRegionOrg()
	org.Spec.SovereignRef = "hw292.omani.works"
	switch host {
	case "none":
		org.Spec.TenantPublic = orgapi.OrganizationTenantPublic{}
	case "internal":
		org.Spec.Kind = "internal"
		org.Spec.TenantPublic.ParentDomain = ""
	}
	return org
}

// setCertStatus writes the status of the state onto the live Certificate.
func setCertStatus(t *testing.T, c client.Client, name, state string) *unstructured.Unstructured {
	t.Helper()
	cert := &unstructured.Unstructured{}
	cert.SetGroupVersionKind(certificateGVK)
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: consoleTLSDefaultCertNamespace, Name: name}, cert); err != nil {
		t.Fatalf("read Certificate %s: %v", name, err)
	}
	cert.Object["status"] = certStatus(state)
	if err := c.Update(context.Background(), cert); err != nil {
		t.Fatalf("set the status of Certificate %s: %v", name, err)
	}
	return cert
}

// issuedSecret is the TLS Secret cert-manager writes for the names.
func issuedSecret(names orgConsoleTLSNames, crt, key string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: names.CertName, Namespace: consoleTLSDefaultCertNamespace,
			Annotations: map[string]string{"cert-manager.io/issuer-name": consoleTLSDefaultClusterIssuer}},
		Type: corev1.SecretTypeTLS,
		Data: map[string][]byte{"tls.crt": []byte(crt), "tls.key": []byte(key)},
	}
}

// tlsFixture builds the host cluster of a cell (the console Gateway, the
// Certificate in its state written as the controller writes it, its Secret, the
// ClusterIssuer, the region witnesses) and, for two reachable regions, the peer
// region's cluster.
func tlsFixture(t *testing.T, c tlsCell) (*Reconciler, *orgapi.Organization, client.Client) {
	t.Helper()
	ctx := context.Background()
	org := tlsOrg(c.host)
	r := consoleTLSReconciler(t, org, regionGatewayListeners(8443, 8080))
	r.Scheme().AddKnownTypeWithName(clusterIssuerGVK, &unstructured.Unstructured{})
	if names, ok := orgConsoleTLSNamesForOrg(org); ok {
		if c.cert != "absent" {
			if _, _, err := r.reconcileOrgWildcardCert(ctx, org, names); err != nil {
				t.Fatalf("seed Certificate: %v", err)
			}
			setCertStatus(t, r.Client, names.CertName, c.cert)
		}
		if certHasSecret(c.cert) {
			if err := r.Create(ctx, issuedSecret(names, "CERT-BYTES", "KEY-BYTES")); err != nil {
				t.Fatalf("seed TLS Secret: %v", err)
			}
		}
	}
	if c.issuer {
		issuer := &unstructured.Unstructured{}
		issuer.SetGroupVersionKind(clusterIssuerGVK)
		issuer.SetName(consoleTLSDefaultClusterIssuer)
		if err := r.Create(ctx, issuer); err != nil {
			t.Fatalf("seed ClusterIssuer: %v", err)
		}
	}
	var peer client.Client
	if c.regions != "one" {
		mesh := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: consoleClusterMeshSecretDefaultName, Namespace: consoleClusterMeshSecretDefaultNamespace},
			Data:       map[string][]byte{meshRemoteCluster: []byte("endpoints: [https://10.218.1.5:2379]")},
		}
		if err := r.Create(ctx, mesh); err != nil {
			t.Fatalf("seed ClusterMesh witness: %v", err)
		}
	}
	if c.regions == "two" {
		bridge := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: consoleSecondaryKubeconfigSecretDefaultName, Namespace: consoleSecondaryKubeconfigSecretDefaultNamespace},
			Data:       map[string][]byte{secondaryRegionKey + ".yaml": []byte(fixtureRegionKubeconfig(secondaryRegionKey))},
		}
		if err := r.Create(ctx, bridge); err != nil {
			t.Fatalf("seed kubeconfig bridge: %v", err)
		}
		peer = newRegionCluster(t, regionGatewayListeners(9443, 9080))
		r.RegionClientBuilder = func([]byte) (client.Client, error) { return peer, nil }
	}
	return r, org, peer
}

// certificatesIn lists the Certificates of the console TLS namespace.
func certificatesIn(t *testing.T, c client.Client) []unstructured.Unstructured {
	t.Helper()
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(certificateListGVK)
	if err := c.List(context.Background(), list, client.InNamespace(consoleTLSDefaultCertNamespace)); err != nil {
		t.Fatalf("list Certificates: %v", err)
	}
	return list.Items
}

// secretIn reads a Secret of the console TLS namespace; nil when absent.
func secretIn(t *testing.T, c client.Client, name string) *corev1.Secret {
	t.Helper()
	s := &corev1.Secret{}
	err := c.Get(context.Background(), client.ObjectKey{Namespace: consoleTLSDefaultCertNamespace, Name: name}, s)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		t.Fatalf("read Secret %s: %v", name, err)
	}
	return s
}

func TestTLSReady_EveryCombination(t *testing.T) {
	cells := 0
	for _, host := range []string{"none", "pool", "internal"} {
		for _, cert := range tlsCertStates {
			for _, issuer := range []bool{true, false} {
				for _, regions := range []string{"one", "two", "unwired"} {
					c := tlsCell{host: host, cert: cert, issuer: issuer, regions: regions}
					cells++
					t.Run(fmt.Sprintf("host=%s/cert=%s/issuer=%v/regions=%s", host, cert, issuer, regions), func(t *testing.T) {
						r, org, peer := tlsFixture(t, c)
						names, hasHost := orgConsoleTLSNamesForOrg(org)
						var certBefore, secretBefore string
						if hasHost && cert != "absent" {
							certBefore = certificatesIn(t, r.Client)[0].GetResourceVersion()
						}
						if s := secretIn(t, r.Client, names.CertName); hasHost && s != nil {
							secretBefore = s.ResourceVersion
						}
						cond, retry := r.tlsStep(context.Background(), org)
						w := tlsRule(c)
						if cond.Type != "TLSReady" || cond.Status != w.status || cond.Reason != w.reason || retry != w.retry {
							t.Fatalf("got %s=%s %s retry=%v (%q), want %s %s retry=%v", cond.Type, cond.Status, cond.Reason, retry, cond.Message, w.status, w.reason, w.retry)
						}
						certs := certificatesIn(t, r.Client)
						if !hasHost {
							if len(certs) != 0 {
								t.Fatalf("an Organization with no host of its own got %d Certificates", len(certs))
							}
							return
						}
						// One Certificate, of the host: a pass never requests a
						// second, and leaves one that exists as it is.
						if len(certs) != 1 || certs[0].GetName() != names.CertName {
							t.Fatalf("Certificates after the pass: %d (%v), want exactly %s", len(certs), certs, names.CertName)
						}
						if certBefore != "" && certs[0].GetResourceVersion() != certBefore {
							t.Fatalf("the pass rewrote an existing Certificate whose spec and labels were right")
						}
						if dns, _, _ := unstructured.NestedStringSlice(certs[0].Object, "spec", "dnsNames"); len(dns) != 2 || dns[0] != names.WildcardHost {
							t.Fatalf("Certificate dnsNames %v, want the wildcard %s first", dns, names.WildcardHost)
						}
						if s := secretIn(t, r.Client, names.CertName); (s == nil) != (secretBefore == "") || (s != nil && s.ResourceVersion != secretBefore) {
							t.Fatalf("the pass wrote the host Secret: before %q, after %+v", secretBefore, s)
						}
						if !strings.Contains(cond.Message, names.WildcardHost) {
							t.Fatalf("message %q does not name the host %s", cond.Message, names.WildcardHost)
						}
						if (cond.Reason == "RateLimited" || (cond.Reason == "RenewalRefused" && cert == "renewal-ratelimited")) && !strings.Contains(cond.Message, "rate limit") {
							t.Fatalf("message %q does not name the rate limit", cond.Message)
						}
						if peer != nil {
							copied := secretIn(t, peer, names.CertName)
							if certHasSecret(cert) != (copied != nil) || (copied != nil && string(copied.Data["tls.crt"]) != "CERT-BYTES") {
								t.Fatalf("the peer region's copy is %+v, want the host's issued Secret exactly when there is one", copied)
							}
							if listenerIn(t, peer, names.HTTPSName) == nil {
								t.Fatalf("the peer region has no listener %s", names.HTTPSName)
							}
						}
					})
				}
			}
		}
	}
	if cells != 162 {
		t.Fatalf("%d cells, want 162", cells)
	}
}

// writeCounter counts the writes of a client by kind and verb.
type writeCounter struct {
	mu     sync.Mutex
	counts map[string]int
}

func (w *writeCounter) add(verb string, obj client.Object) {
	kind := obj.GetObjectKind().GroupVersionKind().Kind
	if _, ok := obj.(*corev1.Secret); ok {
		kind = "Secret"
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.counts[verb+" "+kind]++
}

func (w *writeCounter) n(key string) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.counts[key]
}

// counted wraps a fake client so every create, update and delete is counted.
func counted(c client.Client, w *writeCounter) client.Client {
	return interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
		Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			w.add("create", obj)
			return cl.Create(ctx, obj, opts...)
		},
		Update: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			w.add("update", obj)
			return cl.Update(ctx, obj, opts...)
		},
		Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			w.add("delete", obj)
			return cl.Delete(ctx, obj, opts...)
		},
	})
}

// apiCertificate is the Certificate catalyst-api wrote before CTL-204: the same
// name and spec, its own labels.
func apiCertificate(names orgConsoleTLSNames, state string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(certificateGVK)
	u.SetName(names.CertName)
	u.SetNamespace(consoleTLSDefaultCertNamespace)
	u.SetLabels(map[string]string{"catalyst.openova.io/managed-by": "catalyst-api", "app.kubernetes.io/managed-by": "catalyst-api",
		"catalyst.openova.io/org-subdomain": names.Slug, "catalyst.openova.io/pool-parent": names.ParentDomain})
	u.Object["spec"] = map[string]any{
		"secretName": names.CertName,
		"commonName": names.OrgZone,
		"dnsNames":   []any{names.WildcardHost, names.OrgZone},
		"issuerRef":  map[string]any{"name": consoleTLSDefaultClusterIssuer, "kind": "ClusterIssuer"},
	}
	u.Object["status"] = certStatus(state)
	return u
}

// TestTLSStep_AdoptsWhatCatalystAPIWrote runs the step on an Organization of a
// running Sovereign, as catalyst-api left it before CTL-204: the step requests
// no second certificate when one exists, writes no Secret of the host region,
// keeps the bytes of a copy whose data is right and never deletes one, so the
// listener never points at a missing Secret. What it adds, once, is the copy
// into the Organization's own namespace (copyAnnotations): on the Certificate's
// secretTemplate and on the peer's copy.
func TestTLSStep_AdoptsWhatCatalystAPIWrote(t *testing.T) {
	for _, tc := range []struct {
		name        string
		cert        string // "" = no Certificate
		secret      string // the bytes of the host Secret and of the peer's copy, "" = none
		reason      string
		certCreates int
		peerUpdates int
	}{
		{"an old Secret, issued", "issued", "OLD-CERT", "CertificateIssued", 0, 1},
		{"no Secret, no Certificate", "", "", "CertificateIssuing", 1, 0},
		{"an expired Secret", "expired", "EXPIRED-CERT", "CertificateExpired", 0, 1},
		{"a Secret whose Certificate is gone", "", "OLD-CERT", "CertificateIssuing", 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			r, org, _ := tlsFixture(t, tlsCell{host: "pool", cert: "absent", issuer: true, regions: "one"})
			names, _ := orgConsoleTLSNamesForOrg(org)
			if tc.cert != "" {
				if err := r.Create(ctx, apiCertificate(names, tc.cert)); err != nil {
					t.Fatalf("seed catalyst-api's Certificate: %v", err)
				}
			}
			var hostSecret *corev1.Secret
			if tc.secret != "" {
				hostSecret = issuedSecret(names, tc.secret, "KEY")
				hostSecret.Labels = map[string]string{"catalyst.openova.io/managed-by": "catalyst-api"}
				if err := r.Create(ctx, hostSecret); err != nil {
					t.Fatalf("seed the host Secret: %v", err)
				}
			}
			// The peer region holds catalyst-api's copy with the same bytes.
			if err := r.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: consoleClusterMeshSecretDefaultName, Namespace: consoleClusterMeshSecretDefaultNamespace},
				Data: map[string][]byte{meshRemoteCluster: []byte("e")}}); err != nil {
				t.Fatalf("seed witness: %v", err)
			}
			if err := r.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: consoleSecondaryKubeconfigSecretDefaultName, Namespace: consoleSecondaryKubeconfigSecretDefaultNamespace},
				Data: map[string][]byte{secondaryRegionKey + ".yaml": []byte(fixtureRegionKubeconfig(secondaryRegionKey))}}); err != nil {
				t.Fatalf("seed bridge: %v", err)
			}
			peer := newRegionCluster(t, regionGatewayListeners(9443, 9080))
			if tc.secret != "" {
				cp := issuedSecret(names, tc.secret, "KEY")
				cp.Labels = map[string]string{"catalyst.openova.io/managed-by": "catalyst-api"}
				if err := peer.Create(ctx, cp); err != nil {
					t.Fatalf("seed the peer's copy: %v", err)
				}
			}
			host, region := &writeCounter{counts: map[string]int{}}, &writeCounter{counts: map[string]int{}}
			r.Client = counted(r.Client, host)
			r.RegionClientBuilder = func([]byte) (client.Client, error) { return counted(peer, region), nil }

			cond, _ := r.tlsStep(ctx, org)
			if cond.Reason != tc.reason {
				t.Fatalf("TLSReady = %+v, want the reason %s", cond, tc.reason)
			}
			if again, _ := r.tlsStep(ctx, org); again.Reason != tc.reason {
				t.Fatalf("second pass: TLSReady = %+v, want the reason %s", again, tc.reason)
			}
			if n := host.n("create Certificate"); n != tc.certCreates {
				t.Fatalf("%d Certificates created, want %d: no second certificate is requested when one exists", n, tc.certCreates)
			}
			certs := certificatesIn(t, r.Client)
			if len(certs) != 1 {
				t.Fatalf("%d Certificates, want 1", len(certs))
			}
			want := apiCertificate(names, tc.cert).Object["spec"].(map[string]any)
			want["secretTemplate"] = map[string]any{"annotations": names.copyAnnotations()}
			if spec := certs[0].Object["spec"]; tc.cert != "" && !specEqual(spec, want) {
				t.Fatalf("the adopted Certificate's spec changed in more than its secretTemplate: %v", spec)
			}
			if secretName, _, _ := unstructured.NestedString(certs[0].Object, "spec", "secretName"); secretName != names.CertName {
				t.Fatalf("the Certificate names the Secret %q, want the existing %q", secretName, names.CertName)
			}
			if certs[0].GetLabels()[OrganizationLabel] != org.Name {
				t.Fatalf("the adopted Certificate carries no label %s: the watch would not find its Organization", OrganizationLabel)
			}
			for _, verb := range []string{"create", "update", "delete"} {
				if n := host.n(verb + " Secret"); n != 0 {
					t.Fatalf("the step made %d %s of a Secret in the host region; cert-manager is its one writer", n, verb)
				}
				want := 0
				if verb == "update" {
					want = tc.peerUpdates
				}
				if n := region.n(verb + " Secret"); n != want {
					t.Fatalf("two passes made %d %s of the peer's copy whose bytes were right, want %d", n, verb, want)
				}
			}
			if cp := secretIn(t, peer, names.CertName); tc.secret != "" && (cp == nil || string(cp.Data["tls.crt"]) != tc.secret) {
				t.Fatalf("the peer's copy after the pass: %+v, want the bytes %q", cp, tc.secret)
			}
			if got := secretIn(t, r.Client, names.CertName); (got == nil) != (hostSecret == nil) {
				t.Fatalf("host Secret after the pass: %+v", got)
			}
			if l := listenerIn(t, peer, names.HTTPSName); l == nil {
				t.Fatalf("the peer region has no listener %s", names.HTTPSName)
			}
		})
	}
}

// TestTLSStep_ANameChangeRemovesTheFormerHost changes the Organization's host:
// the step requests the Certificate of the new host and removes the
// Certificate, the Secret, the listeners and the routes of the former one in
// every region. When only the parent changes, the listener names stay and are
// rewritten in place, not removed.
func TestTLSStep_ANameChangeRemovesTheFormerHost(t *testing.T) {
	for _, tc := range []struct {
		name, subdomain, parent string
		listenersGo             bool
	}{
		{"the subdomain changes", "shop", "omani.homes", true},
		{"the parent changes", "uatco", "omani.rest", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			r, org, peer := tlsFixture(t, tlsCell{host: "pool", cert: "absent", issuer: true, regions: "two"})
			former, _ := orgConsoleTLSNamesForOrg(org)
			if cond, _ := r.tlsStep(ctx, org); cond.Reason != "CertificateIssuing" {
				t.Fatalf("first pass: %+v", cond)
			}
			setCertStatus(t, r.Client, former.CertName, "issued")
			if err := r.Create(ctx, issuedSecret(former, "C", "K")); err != nil {
				t.Fatal(err)
			}
			if _, err := r.reconcileTenantRoute(ctx, org); err != nil {
				t.Fatalf("route: %v", err)
			}
			if cond, _ := r.tlsStep(ctx, org); cond.Reason != "CertificateIssued" || secretIn(t, peer, former.CertName) == nil {
				t.Fatalf("second pass: %+v; the copy must be in the peer region", cond)
			}

			hostWrites, peerWrites := &writeCounter{counts: map[string]int{}}, &writeCounter{counts: map[string]int{}}
			r.Client = counted(r.Client, hostWrites)
			r.RegionClientBuilder = func([]byte) (client.Client, error) { return counted(peer, peerWrites), nil }
			// A new bridge resourceVersion drops the cached region client.
			bridge := &corev1.Secret{}
			if err := r.Get(ctx, client.ObjectKey{Namespace: consoleSecondaryKubeconfigSecretDefaultNamespace, Name: consoleSecondaryKubeconfigSecretDefaultName}, bridge); err != nil {
				t.Fatal(err)
			}
			bridge.Labels = map[string]string{"touched": "1"}
			if err := r.Update(ctx, bridge); err != nil {
				t.Fatal(err)
			}
			org.Spec.TenantPublic.Subdomain, org.Spec.TenantPublic.ParentDomain = tc.subdomain, tc.parent
			current, _ := orgConsoleTLSNamesForOrg(org)
			cond, retry := r.tlsStep(ctx, org)
			if cond.Reason != "CertificateIssuing" || retry || !strings.Contains(cond.Message, current.WildcardHost) {
				t.Fatalf("after the change: %+v retry=%v, want the new host's Certificate requested", cond, retry)
			}
			// Listener names that stay are rewritten in place: one write of each
			// region's Gateway, never a removal and an append (a gap).
			if w := 1 + map[bool]int{true: 1}[tc.listenersGo]; hostWrites.n("update Gateway") != w || peerWrites.n("update Gateway") != w {
				t.Fatalf("Gateway writes: host %d, peer %d, want %d each", hostWrites.n("update Gateway"), peerWrites.n("update Gateway"), w)
			}
			certs := certificatesIn(t, r.Client)
			if len(certs) != 1 || certs[0].GetName() != current.CertName {
				t.Fatalf("Certificates %v, want only %s", certs, current.CertName)
			}
			for _, c := range []client.Client{r.Client, peer} {
				if secretIn(t, c, former.CertName) != nil {
					t.Fatalf("the Secret of the former host %s is still there", former.CertName)
				}
				if l := listenerIn(t, c, former.HTTPSName); (l == nil) != tc.listenersGo {
					t.Fatalf("listener %s present: %v, want removed: %v", former.HTTPSName, l != nil, tc.listenersGo)
				}
				if l := listenerIn(t, c, current.HTTPSName); l == nil || l["hostname"] != current.WildcardHost {
					t.Fatalf("listener %s = %v, want the new host %s", current.HTTPSName, l, current.WildcardHost)
				}
				route := &unstructured.Unstructured{}
				route.SetGroupVersionKind(httpRouteGVK)
				err := c.Get(ctx, client.ObjectKey{Namespace: consoleRouteDefaultNamespace, Name: "catalyst-ui-" + dnsDashed("console."+former.Slug+"."+former.ParentDomain)}, route)
				if !apierrors.IsNotFound(err) {
					t.Fatalf("the route of the former host: %v", err)
				}
			}
		})
	}
}

// TestTLSStep_NoPrivateKeyInTheStatusOrTheLog copies an issued Secret whose key
// is known into a peer region that refuses the write, through full passes of
// Reconcile: the key reaches neither the status nor the log.
func TestTLSStep_NoPrivateKeyInTheStatusOrTheLog(t *testing.T) {
	t.Setenv("CATALYST_ORG_DNS", "central")
	const known = "PRIVATE-KEY-4b1d-known-value"
	ctx := context.Background()
	r, org, peer := tlsFixture(t, tlsCell{host: "pool", cert: "issued", issuer: true, regions: "two"})
	names, _ := orgConsoleTLSNamesForOrg(org)
	if err := r.Delete(ctx, issuedSecret(names, "", "")); err != nil {
		t.Fatal(err)
	}
	if err := r.Create(ctx, issuedSecret(names, "CERT-BYTES", known)); err != nil {
		t.Fatal(err)
	}
	r.RegionClientBuilder = func([]byte) (client.Client, error) {
		return interceptor.NewClient(peer.(client.WithWatch), interceptor.Funcs{
			Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if s, ok := obj.(*corev1.Secret); ok {
					return apierrors.NewForbidden(schema.GroupResource{Resource: "secrets"}, s.Name, errors.New("denied by policy"))
				}
				return cl.Create(ctx, obj, opts...)
			},
		}), nil
	}
	var mu sync.Mutex
	var logs bytes.Buffer
	r.Log = funcr.New(func(prefix, args string) {
		mu.Lock()
		defer mu.Unlock()
		logs.WriteString(prefix + " " + args + "\n")
	}, funcr.Options{Verbosity: 10})
	for i := 0; i < 3; i++ {
		if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: org.Name}}); err != nil {
			t.Fatalf("reconcile %d: %v", i, err)
		}
	}
	got := &orgapi.Organization{}
	if err := r.Get(ctx, client.ObjectKey{Name: org.Name}, got); err != nil {
		t.Fatal(err)
	}
	status, _ := json.Marshal(got.Status)
	mu.Lock()
	logged := logs.String()
	mu.Unlock()
	if c := conditionOf(got, "TLSReady"); c == nil || c.Reason != "NotServedInEveryRegion" {
		t.Fatalf("TLSReady = %+v, want False NotServedInEveryRegion: the copy was refused", c)
	}
	if !strings.Contains(logged, "TLS step") || !strings.Contains(logged, "denied by policy") {
		t.Fatalf("the log does not record the refused copy: %s", logged)
	}
	if strings.Contains(string(status), known) || strings.Contains(logged, known) {
		t.Fatalf("the private key reached the status or the log:\nstatus %s\nlog %s", status, logged)
	}
}

// TestTLSStep_TwoFailingPassesWriteTheStatusOnce fails the read of the
// Certificate with an error that names a new port on every pass: TLSReady is
// False KubernetesError with no error text, and the second pass writes no
// status.
func TestTLSStep_TwoFailingPassesWriteTheStatusOnce(t *testing.T) {
	t.Setenv("CATALYST_ORG_DNS", "central")
	ctx := context.Background()
	r, org, _ := tlsFixture(t, tlsCell{host: "pool", cert: "absent", issuer: true, regions: "one"})
	port := 40000
	r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if u, ok := obj.(*unstructured.Unstructured); ok && u.GroupVersionKind() == certificateGVK {
				port++
				return fmt.Errorf("dial tcp 127.0.0.1:%d: connection refused", port)
			}
			return cl.Get(ctx, key, obj, opts...)
		},
	})
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: org.Name}}
	for i := 0; i < 3; i++ {
		if _, err := r.Reconcile(ctx, req); err != nil {
			t.Fatalf("reconcile %d: %v", i, err)
		}
	}
	read := func() *orgapi.Organization {
		o := &orgapi.Organization{}
		if err := r.Get(ctx, client.ObjectKey{Name: org.Name}, o); err != nil {
			t.Fatal(err)
		}
		return o
	}
	before := read()
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatal(err)
	}
	after := read()
	c := conditionOf(after, "TLSReady")
	if c == nil || c.Status != "False" || c.Reason != "KubernetesError" || strings.Contains(c.Message, "127.0.0.1") {
		t.Fatalf("TLSReady = %+v, want False KubernetesError with no error text", c)
	}
	if after.ResourceVersion != before.ResourceVersion {
		t.Fatalf("a pass that failed as the one before wrote the status: %s → %s", before.ResourceVersion, after.ResourceVersion)
	}
}

// TestConsoleRoute_EveryRegionAndOneRoutePerHost writes the console route into
// every region and deletes there the route catalyst-api named for the same
// host; the teardown deletes both names in every region. A region whose
// kubeconfig is not wired is an error, never silence.
func TestConsoleRoute_EveryRegionAndOneRoutePerHost(t *testing.T) {
	ctx := context.Background()
	r, org, peer := tlsFixture(t, tlsCell{host: "pool", cert: "issued", issuer: true, regions: "two"})
	legacy := legacyConsoleRouteName(org.Spec.TenantPublic.Subdomain, org.Spec.TenantPublic.ParentDomain)
	_, own, _ := r.tenantRouteNameNS(org)
	for _, c := range []client.Client{r.Client, peer} {
		old := &unstructured.Unstructured{}
		old.SetGroupVersionKind(httpRouteGVK)
		old.SetNamespace(consoleRouteDefaultNamespace)
		old.SetName(legacy)
		if err := c.Create(ctx, old); err != nil {
			t.Fatalf("seed catalyst-api's route: %v", err)
		}
	}
	routeIn := func(c client.Client, name string) bool {
		u := &unstructured.Unstructured{}
		u.SetGroupVersionKind(httpRouteGVK)
		err := c.Get(ctx, client.ObjectKey{Namespace: consoleRouteDefaultNamespace, Name: name}, u)
		if err != nil && !apierrors.IsNotFound(err) {
			t.Fatal(err)
		}
		return err == nil
	}
	if _, err := r.reconcileTenantRoute(ctx, org); err != nil {
		t.Fatalf("route: %v", err)
	}
	for i, c := range []client.Client{r.Client, peer} {
		if !routeIn(c, own) || routeIn(c, legacy) {
			t.Fatalf("region %d: own route %s present %v, catalyst-api's %s present %v; want one route, ours", i, own, routeIn(c, own), legacy, routeIn(c, legacy))
		}
	}
	if _, err := r.teardownTenantRoute(ctx, org); err != nil {
		t.Fatalf("teardown: %v", err)
	}
	for i, c := range []client.Client{r.Client, peer} {
		if routeIn(c, own) {
			t.Fatalf("region %d still has the route %s after the teardown", i, own)
		}
	}
	unwired, uorg, _ := tlsFixture(t, tlsCell{host: "pool", cert: "issued", issuer: true, regions: "unwired"})
	if _, err := unwired.reconcileTenantRoute(ctx, uorg); err == nil || !strings.Contains(err.Error(), "unwired secondary region") {
		t.Fatalf("an unwired region: %v, want an error naming it", err)
	}
}

// TestTLSStep_AnInternalOrganizationEngagesTheTeardown: an internal
// Organization's certificate under the Sovereign's domain is the controller's,
// so its finalizer is added and the teardown removes the Certificate, the
// Secret and the route catalyst-api gave it.
func TestTLSStep_AnInternalOrganizationEngagesTheTeardown(t *testing.T) {
	ctx := context.Background()
	r, org, _ := tlsFixture(t, tlsCell{host: "internal", cert: "issued", issuer: true, regions: "one"})
	names, _ := orgConsoleTLSNamesForOrg(org)
	if names.WildcardHost != "*.uatco.hw292.omani.works" || !orgEngagesTenantNetworking(org) {
		t.Fatalf("internal Organization: host %s, engages %v", names.WildcardHost, orgEngagesTenantNetworking(org))
	}
	legacy := &unstructured.Unstructured{}
	legacy.SetGroupVersionKind(httpRouteGVK)
	legacy.SetNamespace(consoleRouteDefaultNamespace)
	legacy.SetName(legacyConsoleRouteName(names.Slug, names.ParentDomain))
	if err := r.Create(ctx, legacy); err != nil {
		t.Fatal(err)
	}
	if err := r.teardownTenantNetworking(ctx, org); err != nil {
		t.Fatalf("teardown: %v", err)
	}
	if n := len(certificatesIn(t, r.Client)); n != 0 || secretIn(t, r.Client, names.CertName) != nil {
		t.Fatalf("after the teardown: %d Certificates, Secret %v", n, secretIn(t, r.Client, names.CertName))
	}
	if err := r.Get(ctx, client.ObjectKeyFromObject(legacy), legacy); !apierrors.IsNotFound(err) {
		t.Fatalf("catalyst-api's route of the internal Organization: %v, want deleted", err)
	}
}

func TestCertificateWatch_PassesWhatTheStepReads(t *testing.T) {
	t.Parallel()
	cert := func(state string, labels map[string]string) *unstructured.Unstructured {
		u := &unstructured.Unstructured{}
		u.SetGroupVersionKind(certificateGVK)
		u.SetLabels(labels)
		u.Object["status"] = certStatus(state)
		return u
	}
	p := certificateChanged()
	for _, c := range []struct {
		old, new string
		pass     bool
	}{
		{"requested", "issued", true},
		{"issued", "renewing", true},
		{"issued", "renewal-ratelimited", true},
		{"requested", "ratelimited", true},
		{"ratelimited", "refused", false},
		{"issued", "expired", true},
		{"issued", "issued", false},
	} {
		if got := p.Update(event.UpdateEvent{ObjectOld: cert(c.old, nil), ObjectNew: cert(c.new, nil)}); got != c.pass {
			t.Errorf("%s → %s passes %v, want %v", c.old, c.new, got, c.pass)
		}
	}
	renewed := cert("issued", nil)
	renewed.Object["status"].(map[string]any)["notAfter"] = "2027-05-30T00:00:00Z"
	if !p.Update(event.UpdateEvent{ObjectOld: cert("issued", nil), ObjectNew: renewed}) {
		t.Errorf("a renewal (a new notAfter, Ready stays True) must pass: the copies of the other regions follow it")
	}
	if got := organizationForLabelledObject(context.Background(), cert("issued", map[string]string{OrganizationLabel: "acme"})); len(got) != 1 || got[0].Name != "acme" {
		t.Errorf("a labelled Certificate maps to %v, want acme", got)
	}
}

// TestTLSStep_TheManagerRunsTheStepAfterTheIdentityStep starts the manager with
// the real SetupWithManager. acme's pass fails after the step with its issued
// certificate (True), beta's and gamma's finish with a Certificate requested
// (False CertificateIssuing) and with one the authority refused under its rate
// limit (False RateLimited), stopped's stops before it (Unknown). beta's
// Certificate is written after its console callback is registered. Then cert-manager issues beta's
// certificate: the Certificate watch alone brings TLSReady=True.
func TestTLSStep_TheManagerRunsTheStepAfterTheIdentityStep(t *testing.T) {
	t.Setenv("CATALYST_ORG_DNS", "central")
	scheme := watchScheme(t)
	started := make(chan struct{})
	var once sync.Once
	orgInformer, certInformer := &controllertest.FakeInformer{}, &controllertest.FakeInformer{}
	informers := &informertest.FakeInformers{Scheme: scheme, InformersByGVK: map[schema.GroupVersionKind]toolscache.SharedIndexInformer{
		orgapi.GroupVersion.WithKind("Organization"): orgInformer,
		helmReleaseGVK:     &controllertest.FakeInformer{},
		gatewayGVK:         &controllertest.FakeInformer{},
		certificateGVK:     certInformer,
		sourcehandover.GVK: &controllertest.FakeInformer{},
		userAccessGVK:      &controllertest.FakeInformer{},
		rbacv1.SchemeGroupVersion.WithKind("RoleBinding"): &controllertest.FakeInformer{},
	}}
	skip := true
	mgr, err := manager.New(&rest.Config{Host: "http://127.0.0.1:1"}, manager.Options{
		Scheme: scheme,
		Logger: funcr.New(func(_, args string) {
			if strings.Contains(args, `"msg"="Starting workers"`) {
				once.Do(func() { close(started) })
			}
		}, funcr.Options{}),
		Metrics:    metricsserver.Options{BindAddress: "0"},
		Controller: config.Controller{SkipNameValidation: &skip},
		NewCache:   func(*rest.Config, cache.Options) (cache.Cache, error) { return informers, nil },
	})
	if err != nil {
		t.Fatalf("manager: %v", err)
	}
	acme := orgNamed("acme", "acme", "omani.homes")
	stopped := orgNamed("stopped", "stopped-mismatch", "omani.homes")
	beta := orgNamed("beta", "beta", "omani.trade")
	gamma := orgNamed("gamma", "gamma", "omani.rest")
	r, _, kc := makeReconciler(t, acme.DeepCopyObject().(client.Object), stopped.DeepCopyObject().(client.Object),
		beta.DeepCopyObject().(client.Object), gamma.DeepCopyObject().(client.Object))
	for _, gvk := range []schema.GroupVersionKind{certificateGVK, gatewayGVK, clusterIssuerGVK} {
		r.Scheme().AddKnownTypeWithName(gvk, &unstructured.Unstructured{})
		r.Scheme().AddKnownTypeWithName(gvk.GroupVersion().WithKind(gvk.Kind+"List"), &unstructured.UnstructuredList{})
	}
	ctx0 := context.Background()
	issuer := &unstructured.Unstructured{}
	issuer.SetGroupVersionKind(clusterIssuerGVK)
	issuer.SetName(consoleTLSDefaultClusterIssuer)
	if err := r.Create(ctx0, issuer); err != nil {
		t.Fatal(err)
	}
	acmeNames, _ := orgConsoleTLSNamesForOrg(acme)
	if _, _, err := r.reconcileOrgWildcardCert(ctx0, acme, acmeNames); err != nil {
		t.Fatal(err)
	}
	setCertStatus(t, r.Client, acmeNames.CertName, "issued")
	gammaNames, _ := orgConsoleTLSNamesForOrg(gamma)
	if _, _, err := r.reconcileOrgWildcardCert(ctx0, gamma, gammaNames); err != nil {
		t.Fatal(err)
	}
	setCertStatus(t, r.Client, gammaNames.CertName, "ratelimited")
	calls := &callLog{}
	inner := r.Client.(client.WithWatch)
	r.Client = interceptor.NewClient(inner, interceptor.Funcs{
		Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if obj.GetObjectKind().GroupVersionKind() == certificateGVK {
				calls.add("certificate " + obj.GetLabels()[OrganizationLabel])
			}
			return cl.Create(ctx, obj, opts...)
		},
	})
	r.Keycloak = orderedKeycloak{failingGroupKeycloak{kc}, calls}
	if err := r.SetupWithManager(mgr); err != nil {
		t.Fatalf("SetupWithManager: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- mgr.Start(ctx) }()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("manager stopped before its controller started: %v", err)
	case <-time.After(20 * time.Second):
		t.Fatalf("the controller did not start within 20s")
	}
	for _, o := range []*orgapi.Organization{stopped, acme, beta, gamma} {
		orgInformer.Add(o)
	}
	waitFor := func(what string, ok func(map[string]*orgapi.Organization) bool) map[string]*orgapi.Organization {
		t.Helper()
		deadline := time.Now().Add(20 * time.Second)
		for {
			got := map[string]*orgapi.Organization{}
			for _, name := range []string{"acme", "stopped", "beta", "gamma"} {
				o := &orgapi.Organization{}
				_ = inner.Get(context.Background(), client.ObjectKey{Name: name}, o)
				got[name] = o
			}
			if ok(got) {
				return got
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s within 20s: %+v", what, got)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	got := waitFor("no TLSReady", func(g map[string]*orgapi.Organization) bool {
		return conditionOf(g["acme"], "TLSReady") != nil && conditionOf(g["stopped"], "TLSReady") != nil &&
			g["beta"].Status.GiteaOrg.Name == "beta" && g["gamma"].Status.GiteaOrg.Name == "gamma"
	})
	for _, c := range []struct {
		name, status, reason, host, ready string
	}{
		{"acme", "True", "CertificateIssued", "*.acme.omani.homes", "KeycloakGroupFailed"},
		{"beta", "False", "CertificateIssuing", "*.beta.omani.trade", pendingBoundaryReason},
		{"gamma", "False", "RateLimited", "*.gamma.omani.rest", pendingBoundaryReason},
		{"stopped", "Unknown", "NotAttempted", "stopped before the TLS step", "SlugMetadataMismatch"},
	} {
		cond := conditionOf(got[c.name], "TLSReady")
		if cond == nil || cond.Status != c.status || cond.Reason != c.reason || !strings.Contains(cond.Message, c.host) {
			t.Errorf("%s TLSReady = %+v, want %s %s naming %q", c.name, cond, c.status, c.reason, c.host)
		}
		if ready := got[c.name].Status.Conditions[0]; ready.Type != "Ready" || ready.Reason != c.ready {
			t.Errorf("%s Ready = %+v, want the reason %s of its pass", c.name, ready, c.ready)
		}
	}
	for _, slug := range []string{"beta"} {
		id, cert := calls.first("register "+slug), calls.first("certificate "+slug)
		if id < 0 || cert < 0 || cert < id {
			t.Errorf("%s: the registration at %d, the Certificate at %d of %v; want the Certificate after the registration", slug, id, cert, calls.all())
		}
	}
	if calls.first("certificate stopped") >= 0 {
		t.Errorf("a pass that stopped before the step wrote a Certificate: %v", calls.all())
	}

	// cert-manager issues beta's certificate; only the Certificate watch can
	// bring the pass that reads it (beta's pass asked for no requeue sooner
	// than its safety net).
	betaNames, _ := orgConsoleTLSNamesForOrg(beta)
	old := &unstructured.Unstructured{}
	old.SetGroupVersionKind(certificateGVK)
	if err := inner.Get(context.Background(), client.ObjectKey{Namespace: consoleTLSDefaultCertNamespace, Name: betaNames.CertName}, old); err != nil {
		t.Fatal(err)
	}
	issued := setCertStatus(t, inner, betaNames.CertName, "issued")
	certInformer.Update(old, issued)
	waitFor("beta's TLSReady=True after the Certificate turned Ready", func(g map[string]*orgapi.Organization) bool {
		c := conditionOf(g["beta"], "TLSReady")
		return c != nil && c.Status == "True" && c.Reason == "CertificateIssued"
	})
}

// TestTLSStep_AFormerHostItCannotNameIsKeptAndRetried: a Certificate labelled
// with the Organization whose labels do not name the host it was issued for is
// not removed, and the pass asks to be run again; the current certificate's
// condition is unchanged by it.
func TestTLSStep_AFormerHostItCannotNameIsKeptAndRetried(t *testing.T) {
	ctx := context.Background()
	r, org, _ := tlsFixture(t, tlsCell{host: "pool", cert: "issued", issuer: true, regions: "one"})
	odd := &unstructured.Unstructured{}
	odd.SetGroupVersionKind(certificateGVK)
	odd.SetNamespace(consoleTLSDefaultCertNamespace)
	odd.SetName("org-wildcard-tls-hand-made")
	odd.SetLabels(map[string]string{OrganizationLabel: org.Name})
	if err := r.Create(ctx, odd); err != nil {
		t.Fatal(err)
	}
	cond, retry := r.tlsStep(ctx, org)
	if cond.Reason != "CertificateIssued" || !retry {
		t.Fatalf("TLSReady = %+v retry=%v, want CertificateIssued and a retry", cond, retry)
	}
	if err := r.Get(ctx, client.ObjectKeyFromObject(odd), odd); err != nil {
		t.Fatalf("a Certificate whose labels name no host was removed: %v", err)
	}
}
