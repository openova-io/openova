package controller

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"

	"github.com/openova-io/openova/core/controllers/pkg/orgsignin"
)

const ownIssuer = "https://keycloak.acme.pool.example/realms/org-acme"

// orgBornBy is the Organization acme as the maker source writes it.
func orgBornBy(source, tenantID string) *unstructured.Unstructured {
	org := makeOrg("acme")
	org.SetLabels(map[string]string{"openova.io/source": source, orgsignin.TenantIDLabel: tenantID})
	_ = unstructured.SetNestedField(org.Object, "pool.example", "spec", "tenantPublic", "parentDomain")
	return org
}

// signInRelease is the Organization's Keycloak release with one Ready
// condition; no condition when status is "".
func signInRelease(status, message string) *unstructured.Unstructured {
	hr := &unstructured.Unstructured{}
	hr.SetAPIVersion("helm.toolkit.fluxcd.io/v2")
	hr.SetKind("HelmRelease")
	hr.SetNamespace("acme")
	hr.SetName(orgsignin.Release)
	if status != "" {
		setReady(hr, status, message)
	}
	return hr
}

func setReady(hr *unstructured.Unstructured, status, message string) {
	hr.Object["status"] = map[string]interface{}{"conditions": []interface{}{
		map[string]interface{}{"type": "Ready", "status": status, "reason": "Test", "message": message},
	}}
}

func siteNaming(params map[string]interface{}) *unstructured.Unstructured {
	return makeApp("acme", "site", "acme-prod", "bp-site", "1.2.3", "single-region", []string{"hetzner-fsn-rtz-prod"}, params)
}

// waitingForRealm is a Blueprint whose chart cannot start without the
// Organization's realm.
func waitingForRealm(name string) *unstructured.Unstructured {
	bp := makeBlueprint(name, "1.2.3", nil, []string{"single-region"})
	bp.Object["spec"].(map[string]interface{})["sso"] = map[string]interface{}{"realm": "{{.OrgSlug}}", "waitForRealm": true}
	return bp
}

func namesOwn() map[string]interface{} {
	return map[string]interface{}{"oidc": map[string]interface{}{"enabled": true, "issuerURL": ownIssuer}}
}

const siteFile = "regions/hetzner-fsn-rtz-prod/apps/site.yaml"

// The sign-in is held back: the Application says in plain words what it waits
// for and nothing is committed; when the sign-in is ready the next pass
// installs it, and it is never held again.
func TestAnApplicationWaitsVisiblyForTheOrganizationsSignIn(t *testing.T) {
	for _, source := range []string{"org-tenant-funnel", "tenant-created-event"} {
		t.Run(source, func(t *testing.T) {
			fg := newFakeGitea()
			fg.orgsExist["acme"] = true
			r := newReconciler(t, fg, siteNaming(namesOwn()), makeEnv("acme-prod", "acme", "prod"), orgBornBy(source, "t-1"),
				makeBlueprint("bp-site", "1.2.3", nil, []string{"single-region"}))
			held := func(state string) {
				t.Helper()
				reconcileFromCluster(t, r, "acme", "site")
				phase, reason, message := readPhaseAndReason(t, readApp(t, r, "acme", "site"))
				if phase != PhasePending || reason != ReasonPreparingSignIn ||
					!strings.HasPrefix(message, "Preparing sign-in for this Organization ("+state+").") {
					t.Fatalf("phase %q reason %q message %q; want Pending, %s, the sentence with %q", phase, reason, message, ReasonPreparingSignIn, state)
				}
				if _, ok := fg.get("acme", "catalyst-tenant", "main", siteFile); ok {
					t.Fatal("the release was committed before the sign-in was ready")
				}
			}
			held("it is not installed yet")

			hrs := r.Dynamic.Resource(FluxHelmReleaseGVR).Namespace("acme")
			hr, err := hrs.Create(context.Background(), signInRelease("", ""), metav1.CreateOptions{})
			if err != nil {
				t.Fatal(err)
			}
			held("it is being installed")
			set := func(status, message string) {
				t.Helper()
				setReady(hr, status, message)
				if hr, err = hrs.Update(context.Background(), hr, metav1.UpdateOptions{}); err != nil {
					t.Fatal(err)
				}
			}
			set("False", "the chart was not found")
			held("it reports: the chart was not found")

			set("True", "")
			reconcileFromCluster(t, r, "acme", "site")
			if _, ok := fg.get("acme", "catalyst-tenant", "main", siteFile); !ok {
				phase, reason, message := readPhaseAndReason(t, readApp(t, r, "acme", "site"))
				t.Fatalf("the sign-in is ready and the Application was not installed: %s %s %s", phase, reason, message)
			}

			// A later fault of the sign-in never holds back what was delivered.
			set("False", "its database restarts")
			reconcileFromCluster(t, r, "acme", "site")
			if _, reason, _ := readPhaseAndReason(t, readApp(t, r, "acme", "site")); reason == ReasonPreparingSignIn {
				t.Fatal("an Application that was delivered is held back again")
			}
			if _, ok := fg.get("acme", "catalyst-tenant", "main", siteFile); !ok {
				t.Fatal("the delivered release was removed")
			}
		})
	}
}

// Who is held, and who is not.
func TestSignInHold(t *testing.T) {
	cases := []struct {
		name   string
		org    *unstructured.Unstructured
		params map[string]interface{}
		want   string
	}{
		{"names no sign-in", orgBornBy("tenant-created-event", "t-1"), map[string]interface{}{"replicas": int64(1)}, ""},
		{"names the Sovereign's sign-in", orgBornBy("tenant-created-event", "t-1"),
			map[string]interface{}{"oidc": map[string]interface{}{"issuerURL": "https://auth.pool.example/realms/sovereign"}}, ""},
		{"the block is switched off", orgBornBy("tenant-created-event", "t-1"),
			map[string]interface{}{"oidc": map[string]interface{}{"enabled": false, "issuerURL": ownIssuer}}, ""},
		{"names its own, in a list, with a slash", orgBornBy("tenant-created-event", "t-1"),
			map[string]interface{}{"issuers": []interface{}{map[string]interface{}{"url": ownIssuer + "/"}}}, ReasonPreparingSignIn},
		{"names one the Organization will never have", orgBornBy("other", ""), namesOwn(), ReasonNoOwnSignIn},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newReconciler(t, newFakeGitea())
			reason, message, err := r.signInHold(context.Background(), siteNaming(nil), c.org, makeBlueprint("bp-site", "1.2.3", nil, nil), c.params, condValue{})
			if err != nil || reason != c.want || (reason == "") != (message == "") {
				t.Fatalf("reason %q message %q err %v; want %q", reason, message, err, c.want)
			}
		})
	}
}

// Every way an Organization is born gives its Applications the same realm and
// address; until the realm is there the first install waits and says so.
func TestAnApplicationWaitsVisiblyForTheOrganizationsRealm(t *testing.T) {
	var addresses []map[string]interface{}
	for _, source := range []string{"org-tenant-funnel", "tenant-created-event"} {
		t.Run(source, func(t *testing.T) {
			fg := newFakeGitea()
			fg.orgsExist["acme"] = true
			app := makeApp("acme", "site", "acme-prod", "bp-wordpress-tenant", "1.2.3", "single-region", []string{testRegionA}, nil)
			r := identityReconciler(t, fg, app, makeEnv("acme-prod", "acme", "prod"), orgBornBy(source, "t-1"),
				waitingForRealm("bp-wordpress-tenant"))
			file := "regions/" + testRegionA + "/apps/site.yaml"
			report := func(status map[string]interface{}) {
				t.Helper()
				orgs := r.Dynamic.Resource(OrganizationGVR)
				org, err := orgs.Get(context.Background(), "acme", metav1.GetOptions{})
				if err != nil {
					t.Fatal(err)
				}
				org.Object["status"] = map[string]interface{}{"perOrgRealm": status}
				if _, err := orgs.Update(context.Background(), org, metav1.UpdateOptions{}); err != nil {
					t.Fatal(err)
				}
			}
			held := func(state string) {
				t.Helper()
				reconcileFromCluster(t, r, "acme", "site")
				phase, reason, message := readPhaseAndReason(t, readApp(t, r, "acme", "site"))
				if phase != PhasePending || reason != ReasonPreparingSignIn || message != preparingSignIn(state) {
					t.Fatalf("phase %q reason %q message %q; want Pending, %s, %q", phase, reason, message, ReasonPreparingSignIn, preparingSignIn(state))
				}
				if _, ok := fg.get("acme", "catalyst-tenant", "main", file); ok {
					t.Fatal("the release was committed before the realm was ready")
				}
			}
			held("it is being set up")
			failed := realmStatus("Failed", "acme")
			failed["lastError"] = "an inner detail"
			report(failed)
			held("it could not be set up yet and is tried again")

			report(realmStatus("Ready", "acme"))
			reconcileFromCluster(t, r, "acme", "site")
			got := identityInFile(t, fg, "acme", testRegionA, "site")
			if !reflect.DeepEqual(got, orgIdentityValues("acme")) {
				t.Fatalf("the installed Application is given %v, want %v", got, orgIdentityValues("acme"))
			}
			addresses = append(addresses, got)

			report(failed)
			reconcileFromCluster(t, r, "acme", "site")
			if _, reason, _ := readPhaseAndReason(t, readApp(t, r, "acme", "site")); reason == ReasonPreparingSignIn {
				t.Fatal("an Application that was delivered is held back again")
			}
		})
	}
	if len(addresses) != 2 || !reflect.DeepEqual(addresses[0], addresses[1]) {
		t.Fatalf("the two births give %v", addresses)
	}
}

// The realm holds back the Applications that sign in there, and only while it
// can still come.
func TestSignInHoldOnTheRealm(t *testing.T) {
	block := func(name string, v map[string]interface{}) map[string]interface{} {
		return map[string]interface{}{name: v}
	}
	named := map[string]interface{}{"issuerURL": "https://id.example.com/realms/x"}
	waits := waitingForRealm("bp-site")
	elsewhere := waitingForRealm("bp-site")
	unstructured.RemoveNestedField(elsewhere.Object, "spec", "sso", "waitForRealm")
	cases := []struct {
		name   string
		bp     *unstructured.Unstructured
		reason string
		params map[string]interface{}
		held   bool
	}{
		{"its chart needs the realm", waits, ReasonIdentityRealmNotReported, nil, true},
		{"a realm that failed and is tried again", waits, ReasonIdentityRealmFailed, nil, true},
		{"a realm that cannot be read", waits, ReasonIdentityRealmMalformed, nil, true},
		{"sign-in switched on without an address", waits, ReasonIdentityRealmNotReported, block("oidc", map[string]interface{}{"enabled": true}), true},
		{"the realm is there", waits, ReasonIdentityOrganizationRealm, nil, false},
		{"the Sovereign's realm", waits, ReasonIdentitySovereignRealm, nil, false},
		{"realms are switched off", waits, ReasonIdentityRealmDisabled, nil, false},
		{"no Sovereign name", waits, ReasonIdentityNoSovereignFQDN, nil, false},
		{"sign-in switched off", waits, ReasonIdentityRealmNotReported, block("oidc", map[string]interface{}{"enabled": false}), false},
		{"another issuer is named", waits, ReasonIdentityRealmNotReported, block("oidc", named), false},
		{"another issuer is named to the hub", waits, ReasonIdentityRealmNotReported, block("identity", named), false},
		{"names the realm and its chart does not need it", elsewhere, ReasonIdentityRealmNotReported, nil, false},
		{"has no sign-in", makeBlueprint("bp-site", "1.2.3", nil, nil), ReasonIdentityRealmNotReported, nil, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newReconciler(t, newFakeGitea())
			reason, message, err := r.signInHold(context.Background(), siteNaming(c.params), orgBornBy("tenant-created-event", "t-1"), c.bp, c.params, condValue{Reason: c.reason})
			if err != nil || (reason == ReasonPreparingSignIn) != c.held || (reason == "") != (message == "") {
				t.Fatalf("reason %q message %q err %v; want held %v", reason, message, err, c.held)
			}
		})
	}
}

// A reading that fails is neither "ready" nor "there is none": nothing is
// installed, the page names the sign-in, and the next pass that can read goes on.
func TestAFailedReadingOfTheSignInHoldsTheApplication(t *testing.T) {
	fg := newFakeGitea()
	fg.orgsExist["acme"] = true
	r := newReconciler(t, fg, siteNaming(namesOwn()), makeEnv("acme-prod", "acme", "prod"), orgBornBy("tenant-created-event", "t-1"),
		makeBlueprint("bp-site", "1.2.3", nil, []string{"single-region"}))
	if _, err := r.Dynamic.Resource(FluxHelmReleaseGVR).Namespace("acme").Create(context.Background(), signInRelease("True", ""), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	away := true
	r.Dynamic.(*dynamicfake.FakeDynamicClient).PrependReactor("get", "helmreleases", func(a clienttesting.Action) (bool, runtime.Object, error) {
		if away && a.(clienttesting.GetAction).GetName() == orgsignin.Release {
			return true, nil, errors.New("the answer did not come")
		}
		return false, nil, nil
	})
	reconcileFromCluster(t, r, "acme", "site")
	if _, reason, message := readPhaseAndReason(t, readApp(t, r, "acme", "site")); reason != ReasonSignInUnknown || !strings.Contains(message, "the answer did not come") {
		t.Fatalf("reason %q message %q; want %s", reason, message, ReasonSignInUnknown)
	}
	if _, ok := fg.get("acme", "catalyst-tenant", "main", siteFile); ok {
		t.Fatal("the release was committed although the sign-in could not be read")
	}
	away = false
	reconcileFromCluster(t, r, "acme", "site")
	if _, ok := fg.get("acme", "catalyst-tenant", "main", siteFile); !ok {
		t.Fatal("the sign-in can be read again and the Application was not installed")
	}
}
