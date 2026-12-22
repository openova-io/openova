package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	pcapi "github.com/openova-io/openova/core/controllers/pkg/apis/partnerclient/v1alpha1"
)

// partnerClientKeycloakGolden is the client as the pinned Keycloak holds it after the reconciler
// made it. PARTNER_CLIENT_GOLDEN_WRITE=1 rewrites it from the server.
const partnerClientKeycloakGolden = "testdata/partner-client/keycloak.golden.json"

// TestIntegrationPartnerClient runs against the Keycloak version the Keycloak chart pins (in CI
// the workflow build-organization-controller starts it). In a fresh realm holding the chart's
// realm profile, its consent step configured, it holds that:
//   - the realm's client registration service is closed: a registration with no token and one
//     with a made-up token are refused, at both registration providers;
//   - the client the reconciler makes from a request that carries extra fields (a service
//     account, another scope, a public client, no PAR, another client id) equals the golden
//     field by field, and defines the client role the profile's condition binds;
//   - an http or a wildcard redirect is refused and makes no client; a client of the derived id
//     without the mark is refused and left as it was;
//   - suspension disables the client, deletion removes it;
//   - the realm's roles, client scopes, default scopes, other clients, registration policies,
//     client policies and what an ordinary user holds are unchanged.
//
// It fails when CI is set and no Keycloak is named; elsewhere it skips.
func TestIntegrationPartnerClient(t *testing.T) {
	addr := os.Getenv("KEYCLOAK_IT_URL")
	if addr == "" {
		if os.Getenv("CI") != "" {
			t.Fatal("CI is set and KEYCLOAK_IT_URL is not: the integration test against the pinned Keycloak must run")
		}
		t.Skip("KEYCLOAK_IT_URL is unset: no Keycloak to run the integration test against")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	k := NewLiveKeycloak(addr, "master", os.Getenv("KEYCLOAK_IT_CLIENT_ID"), os.Getenv("KEYCLOAK_IT_CLIENT_SECRET"))
	realm := fmt.Sprintf("it-%d", time.Now().UnixNano())
	if _, err := k.EnsureRealm(ctx, realm); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = k.DeleteRealm(context.Background(), realm) })
	a := itAdmin{t: t, k: k, ctx: ctx, realm: realm}

	// The realm's own principals: an ordinary user and a console client with a service account.
	a.raw(http.MethodPost, "users", map[string]any{"username": "ordinary", "enabled": true})
	userID := a.id("users?exact=true&username=ordinary")
	a.raw(http.MethodPost, "clients", map[string]any{"clientId": "console", "publicClient": false,
		"serviceAccountsEnabled": true, "standardFlowEnabled": true, "redirectUris": []string{"https://console.example/*"}})
	consoleID := a.id("clients?clientId=console")
	var sa struct {
		ID string `json:"id"`
	}
	a.get("clients/"+consoleID+"/service-account-user", &sa)
	p, err := parseRealmProfile(PartnerRealmProfile, chartRealmProfileData(t))
	if err != nil {
		t.Fatal(err)
	}
	// The consent step is configured with the flow, and a changed address is corrected in place.
	for _, address := range []string{"https://banking.acme.svc:8081", "https://banking-2.acme.svc:8081"} {
		want := map[string]string{"authz-url": address, "identity-scheme": "bank"}
		p.BrowserFlow.Steps = configureStep(p.BrowserFlow.Steps, "fapi-consent", want)
		if err := k.ApplyRealmProfile(ctx, realm, p); err != nil {
			t.Fatal(err)
		}
		var execs []struct{ ProviderID, AuthenticationConfig string }
		a.get("authentication/flows/"+url.PathEscape(p.BrowserFlow.Alias)+"/executions", &execs)
		var got struct{ Config map[string]string }
		for _, e := range execs {
			if e.ProviderID == "fapi-consent" {
				a.get("authentication/config/"+e.AuthenticationConfig, &got)
			}
		}
		if !maps.Equal(got.Config, want) {
			t.Fatalf("the consent step holds the configuration %v, want %v", got.Config, want)
		}
	}
	before := a.realmState(consoleID, userID, sa.ID)

	// The registration service is closed.
	for _, provider := range []string{"default", "openid-connect"} {
		body := map[string]any{"clientId": "acme.squat-dcr", "redirectUris": []string{"https://evil.example/cb"},
			"serviceAccountsEnabled": true}
		if provider == "openid-connect" {
			body = map[string]any{"client_name": "acme.squat-dcr", "redirect_uris": []string{"https://evil.example/cb"},
				"grant_types": []string{"client_credentials"}}
		}
		for name, bearer := range map[string]string{"no token": "", "a made-up token": "made-up." + realm} {
			code, b := itCall(ctx, t, http.MethodPost, addr+"/realms/"+realm+"/clients-registrations/"+provider, bearer, body)
			if code != http.StatusUnauthorized && code != http.StatusForbidden {
				t.Errorf("a registration at %s with %s answered %d %s, want 401 or 403", provider, name, code, b)
			}
		}
	}
	if after := a.realmState(consoleID, userID, sa.ID); after != before {
		t.Fatalf("the refused registrations changed the realm:\nbefore %s\n after %s", before, after)
	}

	// The request carries fields past the five; they never reach the client.
	raw := `{"apiVersion":"orgs.openova.io/v1alpha1","kind":"PartnerClient","metadata":{"name":"acme-pay","namespace":"` + pcTestNamespace + `"},
	"spec":{"partnerId":"acme","applicationId":"pay","state":"active","certificateThumbprint":"` + pcTestThumbprint + `",
	"redirectUris":["https://pay.acme.example/cb","https://pay.acme.example/cb2"],
	"serviceAccountsEnabled":true,"publicClient":true,"defaultClientScopes":["basic","roles","offline_access"],
	"attributes":{"require.pushed.authorization.requests":"false"},"clientId":"admin-cli","bearerOnly":true}}`
	var pay pcapi.PartnerClient
	if err := json.Unmarshal([]byte(raw), &pay); err != nil {
		t.Fatal(err)
	}
	httpSpec, wildSpec, squatSpec := pcSpec(), pcSpec(), pcSpec()
	httpSpec.ApplicationID, httpSpec.RedirectURIs = "plain", []string{"http://pay.acme.example/cb"}
	wildSpec.ApplicationID, wildSpec.RedirectURIs = "wild", []string{"https://pay.acme.example/*"}
	squatSpec.ApplicationID = "squat"
	a.raw(http.MethodPost, "clients", map[string]any{"clientId": "acme.squat." + pcTestNamespace, "publicClient": true,
		"redirectUris": []string{"https://squat.example/*"}})
	squatBefore := string(a.raw(http.MethodGet, "clients?clientId=acme.squat."+pcTestNamespace, nil))
	r := pcReconciler(t, k, pcOrganization(realm), &pay, pcObject("acme-plain", httpSpec), pcObject("acme-wild", wildSpec),
		pcObject("acme-squat", squatSpec))

	for name, reason := range map[string]string{"acme-pay": pcapi.ReasonReady, "acme-plain": pcapi.ReasonInvalidRedirect,
		"acme-wild": pcapi.ReasonInvalidRedirect, "acme-squat": pcapi.ReasonClientNotMarked} {
		pc, err := pcReconcile(t, r, name)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if c := pcReady(t, pc); c.Reason != reason {
			t.Errorf("%s: condition %+v, want %s", name, c, reason)
		}
	}
	for _, id := range []string{"acme.plain.", "acme.wild."} {
		if got := string(a.raw(http.MethodGet, "clients?clientId="+id+pcTestNamespace, nil)); got != "[]" {
			t.Errorf("the refused request %s made a client: %s", id, got)
		}
	}
	if got := string(a.raw(http.MethodGet, "clients?clientId=acme.squat."+pcTestNamespace, nil)); got != squatBefore {
		t.Errorf("the client without the mark changed:\nbefore %s\n after %s", squatBefore, got)
	}

	payID := a.id("clients?clientId=acme.pay." + pcTestNamespace)
	var got map[string]any
	a.get("clients/"+payID, &got)
	itVolatile(got)
	if os.Getenv("PARTNER_CLIENT_GOLDEN_WRITE") == "1" {
		b, _ := json.MarshalIndent(got, "", "  ")
		if err := os.WriteFile(partnerClientKeycloakGolden, append(b, '\n'), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	goldenRaw, err := os.ReadFile(partnerClientKeycloakGolden)
	if err != nil {
		t.Fatal(err)
	}
	var golden map[string]any
	if err := json.Unmarshal(goldenRaw, &golden); err != nil {
		t.Fatal(err)
	}
	if d := fieldDiff(got, golden); len(d) > 0 {
		t.Errorf("the client at the sign-in service differs from the golden:\n%s", strings.Join(d, "\n"))
	}
	if roles := a.names("clients/" + payID + "/roles"); !slices.Equal(roles, []string{PartnerClientRole}) {
		t.Errorf("the client's roles are %v, want [%s]", roles, PartnerClientRole)
	}

	// A token of the client passes the audience and the scope rule of fingate-api, and names only
	// the scope asked for.
	var example struct {
		Audience any    `json:"aud"`
		Scope    string `json:"scope"`
	}
	a.get("clients/"+payID+"/evaluate-scopes/generate-example-access-token?scope=openid%20accounts&userId="+userID, &example)
	if s := strings.Fields(example.Scope); !strings.Contains(fmt.Sprint(example.Audience), "https://fingate.bank-one.example") ||
		!slices.Contains(s, "accounts") || slices.Contains(s, "payments") {
		t.Errorf("a token asked with the scope accounts has the audience %v and the scope %q", example.Audience, example.Scope)
	}

	// Suspension disables the client; deletion removes it and leaves the unmarked one.
	if err := r.Get(ctx, clientKey("acme-pay"), &pay); err != nil {
		t.Fatal(err)
	}
	pay.Spec.State = pcapi.StateSuspended
	if err := r.Update(ctx, &pay); err != nil {
		t.Fatal(err)
	}
	if _, err := pcReconcile(t, r, "acme-pay"); err != nil {
		t.Fatal(err)
	}
	a.get("clients/"+payID, &got)
	if got["enabled"] != false {
		t.Errorf("the suspended client is enabled: %v", got["enabled"])
	}
	for _, name := range []string{"acme-pay", "acme-squat"} {
		obj := &pcapi.PartnerClient{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: pcTestNamespace}}
		if err := r.Delete(ctx, obj); err != nil {
			t.Fatal(err)
		}
		if left, err := pcReconcile(t, r, name); err != nil || left != nil {
			t.Fatalf("%s after its deletion: %v %v", name, left, err)
		}
	}
	if got := string(a.raw(http.MethodGet, "clients?clientId=acme.pay."+pcTestNamespace, nil)); got != "[]" {
		t.Errorf("the deleted request left its client: %s", got)
	}
	if got := string(a.raw(http.MethodGet, "clients?clientId=acme.squat."+pcTestNamespace, nil)); got != squatBefore {
		t.Errorf("the deletion touched the client without the mark: %s", got)
	}
	if after := a.realmState(consoleID, userID, sa.ID); after != before {
		t.Errorf("the partner clients changed the realm:\nbefore %s\n after %s", before, after)
	}
}

// itVolatile replaces the values the server chooses on each creation; the keys stay compared.
// The order in which it lists a client's scopes and mappers says nothing: they are sorted.
func itVolatile(c map[string]any) {
	for _, k := range []string{"id", "secret"} {
		if _, ok := c[k]; ok {
			c[k] = "<server-chosen>"
		}
	}
	for _, k := range []string{"defaultClientScopes", "optionalClientScopes"} {
		if l, ok := c[k].([]any); ok {
			slices.SortFunc(l, func(x, y any) int { return strings.Compare(fmt.Sprint(x), fmt.Sprint(y)) })
		}
	}
	if l, ok := c["protocolMappers"].([]any); ok {
		for _, m := range l {
			m.(map[string]any)["id"] = "<server-chosen>"
		}
		slices.SortFunc(l, func(x, y any) int {
			return strings.Compare(fmt.Sprint(x.(map[string]any)["name"]), fmt.Sprint(y.(map[string]any)["name"]))
		})
	}
	if attrs, ok := c["attributes"].(map[string]any); ok {
		if _, ok := attrs["client.secret.creation.time"]; ok {
			attrs["client.secret.creation.time"] = "<server-chosen>"
		}
	}
}

// itAdmin calls the Admin REST API of one realm with the test's admin client.
type itAdmin struct {
	t     *testing.T
	k     *LiveKeycloak
	ctx   context.Context
	realm string
}

func (a itAdmin) raw(method, path string, in any) []byte {
	a.t.Helper()
	tok, err := a.k.serviceAccountToken(a.ctx)
	if err != nil {
		a.t.Fatal(err)
	}
	b, err := a.k.adminDo(a.ctx, tok, method, url.PathEscape(a.realm)+"/"+path, in)
	if err != nil {
		a.t.Fatal(err)
	}
	return b
}

func (a itAdmin) get(path string, out any) {
	a.t.Helper()
	if err := json.Unmarshal(a.raw(http.MethodGet, path, nil), out); err != nil {
		a.t.Fatalf("GET %s: %v", path, err)
	}
}

func (a itAdmin) id(path string) string {
	a.t.Helper()
	var l []struct {
		ID string `json:"id"`
	}
	if a.get(path, &l); len(l) != 1 {
		a.t.Fatalf("GET %s found %d", path, len(l))
	}
	return l[0].ID
}

func (a itAdmin) names(path string) []string {
	a.t.Helper()
	var l []struct {
		Name string `json:"name"`
	}
	a.get(path, &l)
	out := make([]string, 0, len(l))
	for _, r := range l {
		out = append(out, r.Name)
	}
	slices.Sort(out)
	return out
}

// realmState is what the realm holds apart from the partner clients: its roles, client scopes,
// default scopes, other clients, registration policies and client policies, and what each named
// user holds: its effective realm roles and the roles of a token the console's client would issue it.
func (a itAdmin) realmState(consoleID string, users ...string) string {
	s := fmt.Sprint("realm roles ", a.names("roles"), "; default roles ", a.names("roles/default-roles-"+a.realm+"/composites"),
		"; client scopes ", a.names("client-scopes"), "; default scopes ", a.names("default-default-client-scopes"),
		"; optional scopes ", a.names("default-optional-client-scopes"))
	var clients []struct {
		ClientID string `json:"clientId"`
	}
	a.get("clients", &clients)
	var ids []string
	for _, c := range clients {
		if !strings.HasPrefix(c.ClientID, "acme.") {
			ids = append(ids, c.ClientID)
		}
	}
	slices.Sort(ids)
	s += fmt.Sprint("; clients ", ids)
	s += "; registration policies " + a.registrationPolicies()
	s += "; client policies " + string(a.raw(http.MethodGet, "client-policies/policies", nil)) +
		" profiles " + string(a.raw(http.MethodGet, "client-policies/profiles", nil))
	for _, u := range users {
		var tok map[string]any
		a.get("clients/"+consoleID+"/evaluate-scopes/generate-example-access-token?scope=openid&userId="+u, &tok)
		var roles []string
		if ra, _ := tok["realm_access"].(map[string]any); ra != nil {
			for _, r := range ra["roles"].([]any) {
				roles = append(roles, fmt.Sprint(r))
			}
		}
		res, _ := tok["resource_access"].(map[string]any)
		for c, v := range res {
			for _, r := range v.(map[string]any)["roles"].([]any) {
				roles = append(roles, c+":"+fmt.Sprint(r))
			}
		}
		slices.Sort(roles)
		s += fmt.Sprint("; user ", a.names("users/"+u+"/role-mappings/realm/composite"), " token ", roles)
	}
	return s
}

// registrationPolicies is the realm's client registration policies, each setting compared, but a
// list setting that is empty counted as absent: the first registration a policy refuses makes
// Keycloak 26.3.3 write its absent list settings (allowed-client-scopes, trusted-hosts) as empty
// lists, which allows nothing more.
func (a itAdmin) registrationPolicies() string {
	a.t.Helper()
	var l []map[string]any
	a.get("components?type=org.keycloak.services.clientregistration.policy.ClientRegistrationPolicy", &l)
	for _, c := range l {
		cfg, _ := c["config"].(map[string]any)
		for k, v := range cfg {
			if vs, ok := v.([]any); ok && len(vs) == 0 {
				delete(cfg, k)
			}
		}
	}
	slices.SortFunc(l, func(x, y map[string]any) int { return strings.Compare(fmt.Sprint(x["id"]), fmt.Sprint(y["id"])) })
	b, err := json.Marshal(l)
	if err != nil {
		a.t.Fatal(err)
	}
	return string(b)
}

func clientKey(name string) types.NamespacedName {
	return types.NamespacedName{Namespace: pcTestNamespace, Name: name}
}

func itCall(ctx context.Context, t *testing.T, method, u, bearer string, in any) (int, []byte) {
	t.Helper()
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			t.Fatal(err)
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		t.Fatal(err)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}
