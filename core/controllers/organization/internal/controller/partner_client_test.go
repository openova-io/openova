package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	orgapi "github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
	pcapi "github.com/openova-io/openova/core/controllers/pkg/apis/partnerclient/v1alpha1"
)

const (
	pcTestNamespace  = "bank-one"
	pcTestHost       = "fingate.bank-one.example"
	pcTestThumbprint = "Qk9VTkQtVEhVTUJQUklOVC1PRi1BLUNFUlRJRklDQVQ"
)

func pcSpec() pcapi.PartnerClientSpec {
	return pcapi.PartnerClientSpec{
		PartnerID: "acme", ApplicationID: "pay", State: pcapi.StateActive,
		RedirectURIs:          []string{"https://pay.acme.example/cb", "https://pay.acme.example/cb2"},
		CertificateThumbprint: pcTestThumbprint,
	}
}

// pcGolden is the client of testdata/partner-client/representation.golden.json.
func pcGolden(t *testing.T) map[string]any {
	t.Helper()
	raw, err := os.ReadFile("testdata/partner-client/representation.golden.json")
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

// jsonFields flattens a JSON value into path → value, so two clients compare field by field.
func jsonFields(prefix string, v any, out map[string]string) {
	switch x := v.(type) {
	case map[string]any:
		for k, e := range x {
			jsonFields(prefix+"."+k, e, out)
		}
	default:
		b, _ := json.Marshal(x)
		out[prefix] = string(b)
	}
}

// fieldDiff lists every field of got that the golden lacks or holds otherwise, and every field
// of the golden got lacks.
func fieldDiff(got, golden any) []string {
	g, w := map[string]string{}, map[string]string{}
	jsonFields("", got, g)
	jsonFields("", golden, w)
	var out []string
	for k, v := range g {
		if wv, ok := w[k]; !ok {
			out = append(out, "field "+k+" = "+v+" is outside the golden")
		} else if wv != v {
			out = append(out, "field "+k+" = "+v+", the golden holds "+wv)
		}
	}
	for k, v := range w {
		if _, ok := g[k]; !ok {
			out = append(out, "field "+k+" (golden "+v+") is missing")
		}
	}
	sort.Strings(out)
	return out
}

func asJSON(t *testing.T, v any) any {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var out any
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// TestPartnerClientRepresentationGolden holds the client the reconciler writes equal, field by
// field, to the golden: every field outside it fails.
func TestPartnerClientRepresentationGolden(t *testing.T) {
	s := pcSpec()
	rep := PartnerClientRepresentation(PartnerClientID(pcTestNamespace, s.PartnerID, s.ApplicationID), pcTestNamespace+"/acme-pay", pcTestHost, &s)
	if d := fieldDiff(asJSON(t, rep), pcGolden(t)); len(d) > 0 {
		t.Fatalf("the client differs from the golden:\n%s", strings.Join(d, "\n"))
	}
	s.State, s.CertificateThumbprint = pcapi.StateSuspended, ""
	rep = PartnerClientRepresentation("acme.pay."+pcTestNamespace, pcTestNamespace+"/acme-pay", pcTestHost, &s)
	if rep["enabled"] != false {
		t.Fatalf("a suspended request: enabled %v", rep["enabled"])
	}
	// The sign-in service authenticates by the certificate's name: no attribute carries a pin.
	for k := range rep["attributes"].(map[string]string) {
		if strings.Contains(k, "thumbprint") {
			t.Fatalf("the client carries the attribute %q that nothing reads", k)
		}
	}
	// The request's slice is not shared with the client written.
	rep["redirectUris"].([]string)[0] = "https://other.example/cb"
	if s.RedirectURIs[0] != "https://pay.acme.example/cb" {
		t.Fatal("the representation shares the request's redirect URIs")
	}
}

// TestPartnerClientSpecIsTheWholeRequest holds the request to its five fields: an object that
// carries more (a service account, another scope, a public client, no PAR) decodes to the same
// spec, so the client written is the golden.
func TestPartnerClientSpecIsTheWholeRequest(t *testing.T) {
	if n := reflect.TypeOf(pcapi.PartnerClientSpec{}).NumField(); n != 5 {
		t.Fatalf("the request carries %d fields, want the five the registrar may choose", n)
	}
	raw := `{"apiVersion":"orgs.openova.io/v1alpha1","kind":"PartnerClient","metadata":{"name":"acme-pay","namespace":"bank-one"},
	"spec":{"partnerId":"acme","applicationId":"pay","state":"active","certificateThumbprint":"` + pcTestThumbprint + `",
	"redirectUris":["https://pay.acme.example/cb","https://pay.acme.example/cb2"],
	"serviceAccountsEnabled":true,"publicClient":true,"defaultClientScopes":["basic","roles","offline_access"],
	"directAccessGrantsEnabled":true,"clientAuthenticatorType":"client-secret",
	"attributes":{"require.pushed.authorization.requests":"false"},"clientId":"admin-cli"}}`
	var pc pcapi.PartnerClient
	if err := json.Unmarshal([]byte(raw), &pc); err != nil {
		t.Fatal(err)
	}
	rep := PartnerClientRepresentation(PartnerClientID(pc.Namespace, pc.Spec.PartnerID, pc.Spec.ApplicationID), pc.Namespace+"/"+pc.Name, pcTestHost, &pc.Spec)
	if d := fieldDiff(asJSON(t, rep), pcGolden(t)); len(d) > 0 {
		t.Fatalf("the extra fields reached the client:\n%s", strings.Join(d, "\n"))
	}
}

func TestValidatePartnerClient(t *testing.T) {
	long := "https://pay.acme.example/" + strings.Repeat("a", pcapi.MaxRedirectURILength)
	many := make([]string, pcapi.MaxRedirectURIs+1)
	for i := range many {
		many[i] = fmt.Sprintf("https://pay.acme.example/cb%d", i)
	}
	for name, c := range map[string]struct {
		change func(*pcapi.PartnerClientSpec)
		reason string
	}{
		"valid":              {func(*pcapi.PartnerClientSpec) {}, ""},
		"unbound":            {func(s *pcapi.PartnerClientSpec) { s.CertificateThumbprint = "" }, ""},
		"suspended":          {func(s *pcapi.PartnerClientSpec) { s.State = pcapi.StateSuspended }, ""},
		"upper partner":      {func(s *pcapi.PartnerClientSpec) { s.PartnerID = "Acme" }, pcapi.ReasonInvalidID},
		"dotted application": {func(s *pcapi.PartnerClientSpec) { s.ApplicationID = "pay.x" }, pcapi.ReasonInvalidID},
		"empty partner":      {func(s *pcapi.PartnerClientSpec) { s.PartnerID = "" }, pcapi.ReasonInvalidID},
		"short thumbprint":   {func(s *pcapi.PartnerClientSpec) { s.CertificateThumbprint = "abc" }, pcapi.ReasonInvalidThumb},
		"padded thumbprint":  {func(s *pcapi.PartnerClientSpec) { s.CertificateThumbprint = pcTestThumbprint[:42] + "=" }, pcapi.ReasonInvalidThumb},
		"unknown state":      {func(s *pcapi.PartnerClientSpec) { s.State = "deleted" }, pcapi.ReasonInvalidState},
		"no redirect":        {func(s *pcapi.PartnerClientSpec) { s.RedirectURIs = nil }, pcapi.ReasonInvalidRedirect},
		"too many redirects": {func(s *pcapi.PartnerClientSpec) { s.RedirectURIs = many }, pcapi.ReasonInvalidRedirect},
		"http":               {func(s *pcapi.PartnerClientSpec) { s.RedirectURIs = []string{"http://pay.acme.example/cb"} }, pcapi.ReasonInvalidRedirect},
		"wildcard":           {func(s *pcapi.PartnerClientSpec) { s.RedirectURIs = []string{"https://pay.acme.example/*"} }, pcapi.ReasonInvalidRedirect},
		"wildcard host":      {func(s *pcapi.PartnerClientSpec) { s.RedirectURIs = []string{"https://*.acme.example/cb"} }, pcapi.ReasonInvalidRedirect},
		"bare wildcard":      {func(s *pcapi.PartnerClientSpec) { s.RedirectURIs = []string{"*"} }, pcapi.ReasonInvalidRedirect},
		"fragment":           {func(s *pcapi.PartnerClientSpec) { s.RedirectURIs = []string{"https://pay.acme.example/cb#x"} }, pcapi.ReasonInvalidRedirect},
		"empty fragment":     {func(s *pcapi.PartnerClientSpec) { s.RedirectURIs = []string{"https://pay.acme.example/cb#"} }, pcapi.ReasonInvalidRedirect},
		"no host":            {func(s *pcapi.PartnerClientSpec) { s.RedirectURIs = []string{"https:///cb"} }, pcapi.ReasonInvalidRedirect},
		"opaque":             {func(s *pcapi.PartnerClientSpec) { s.RedirectURIs = []string{"https:pay.acme.example"} }, pcapi.ReasonInvalidRedirect},
		"relative":           {func(s *pcapi.PartnerClientSpec) { s.RedirectURIs = []string{"/cb"} }, pcapi.ReasonInvalidRedirect},
		"custom scheme":      {func(s *pcapi.PartnerClientSpec) { s.RedirectURIs = []string{"acme://cb"} }, pcapi.ReasonInvalidRedirect},
		"user info":          {func(s *pcapi.PartnerClientSpec) { s.RedirectURIs = []string{"https://u:p@pay.acme.example/cb"} }, pcapi.ReasonInvalidRedirect},
		"space":              {func(s *pcapi.PartnerClientSpec) { s.RedirectURIs = []string{"https://pay.acme.example/c b"} }, pcapi.ReasonInvalidRedirect},
		"too long":           {func(s *pcapi.PartnerClientSpec) { s.RedirectURIs = []string{long} }, pcapi.ReasonInvalidRedirect},
		"named twice": {func(s *pcapi.PartnerClientSpec) {
			s.RedirectURIs = []string{"https://pay.acme.example/cb", "https://pay.acme.example/cb"}
		}, pcapi.ReasonInvalidRedirect},
	} {
		s := pcSpec()
		c.change(&s)
		if got, msg := ValidatePartnerClient(&s); got != c.reason {
			t.Errorf("%s: reason %q (%s), want %q", name, got, msg, c.reason)
		}
	}
}

// fakePartnerKC records what the reconciler asks of the sign-in service and keeps the clients
// of every realm (realm -> clientId -> mark), as the real one does.
type fakePartnerKC struct {
	ensured []map[string]any
	realms  []string
	deleted []string
	clients map[string]map[string]string
	err     error
}

func (f *fakePartnerKC) EnsurePartnerClient(_ context.Context, realm, mark string, rep map[string]any) error {
	if f.err != nil {
		return f.err
	}
	f.realms = append(f.realms, realm)
	f.ensured = append(f.ensured, rep)
	if rep["attributes"].(map[string]string)[PartnerClientMarkAttribute] != mark {
		return errors.New("the mark of the client is not the mark asked")
	}
	id := rep["clientId"].(string)
	if have, ok := f.clients[realm][id]; ok && have != mark {
		return errClientNotMarked
	}
	if f.clients == nil {
		f.clients = map[string]map[string]string{}
	}
	if f.clients[realm] == nil {
		f.clients[realm] = map[string]string{}
	}
	f.clients[realm][id] = mark
	return nil
}

func (f *fakePartnerKC) DeletePartnerClient(_ context.Context, realm, clientID, mark string) error {
	f.deleted = append(f.deleted, realm+" "+clientID+" "+mark)
	if f.err != nil {
		return f.err
	}
	if f.clients[realm][clientID] == mark {
		delete(f.clients[realm], clientID)
	}
	return nil
}

func (f *fakePartnerKC) PartnerClients(_ context.Context, realm string) (map[string]string, error) {
	out := map[string]string{}
	for id, mark := range f.clients[realm] {
		out[id] = mark
	}
	return out, nil
}

// fill gives realm n clients marked as objects of namespace.
func (f *fakePartnerKC) fill(realm, namespace string, n int) {
	if f.clients == nil {
		f.clients = map[string]map[string]string{}
	}
	if f.clients[realm] == nil {
		f.clients[realm] = map[string]string{}
	}
	for i := 0; i < n; i++ {
		f.clients[realm][fmt.Sprintf("p%d.app.%s", i, namespace)] = fmt.Sprintf("%s/p%d-app", namespace, i)
	}
}

func pcScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := orgapi.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := pcapi.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	return s
}

// pcOrganization is the Organization of the namespace, its realm holding the open-banking profile.
func pcOrganization(realm string) *orgapi.Organization {
	return &orgapi.Organization{
		ObjectMeta: metav1.ObjectMeta{Name: pcTestNamespace, Annotations: map[string]string{RealmProfileAnnotation: PartnerRealmProfile}},
		Spec:       orgapi.OrganizationSpec{Slug: pcTestNamespace, TenantPublic: orgapi.OrganizationTenantPublic{ParentDomain: "example"}},
		Status: orgapi.OrganizationStatus{
			PerOrgRealm: orgapi.PerOrgRealmStatus{RealmName: realm},
			Conditions:  []orgapi.Condition{{Type: realmProfileConditionType, Status: "True", Reason: "ProfileApplied"}},
		},
	}
}

func pcObject(name string, s pcapi.PartnerClientSpec) *pcapi.PartnerClient {
	return pcObjectIn(pcTestNamespace, name, s)
}

func pcObjectIn(ns, name string, s pcapi.PartnerClientSpec) *pcapi.PartnerClient {
	return &pcapi.PartnerClient{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Generation: 3}, Spec: s}
}

// pcOrgIn is pcOrganization for the Organization (and namespace) ns.
func pcOrgIn(ns, realm string) *orgapi.Organization {
	o := pcOrganization(realm)
	o.Name, o.Spec.Slug = ns, ns
	return o
}

func pcReconciler(t *testing.T, kc PartnerKeycloak, objs ...client.Object) *PartnerClientReconciler {
	t.Helper()
	c := fake.NewClientBuilder().WithScheme(pcScheme(t)).WithObjects(objs...).WithStatusSubresource(&pcapi.PartnerClient{}).Build()
	return &PartnerClientReconciler{Client: c, Keycloak: kc, Log: logr.Discard()}
}

func pcReconcile(t *testing.T, r *PartnerClientReconciler, name string) (*pcapi.PartnerClient, error) {
	t.Helper()
	return pcReconcileIn(t, r, pcTestNamespace, name)
}

func pcReconcileIn(t *testing.T, r *PartnerClientReconciler, ns, name string) (*pcapi.PartnerClient, error) {
	t.Helper()
	key := types.NamespacedName{Namespace: ns, Name: name}
	_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key})
	var got pcapi.PartnerClient
	if gerr := r.Get(context.Background(), key, &got); gerr != nil {
		return nil, err
	}
	return &got, err
}

func pcReady(t *testing.T, pc *pcapi.PartnerClient) *metav1.Condition {
	t.Helper()
	c := meta.FindStatusCondition(pc.Status.Conditions, pcapi.ConditionReady)
	if c == nil {
		t.Fatalf("no Ready condition: %+v", pc.Status)
	}
	return c
}

func TestPartnerClientReconcileMakesTheClient(t *testing.T) {
	kc := &fakePartnerKC{}
	r := pcReconciler(t, kc, pcOrganization("bank-one"), pcObject("acme-pay", pcSpec()))
	pc, err := pcReconcile(t, r, "acme-pay")
	if err != nil {
		t.Fatal(err)
	}
	if len(kc.ensured) != 1 || kc.realms[0] != "bank-one" {
		t.Fatalf("the reconcile asked the sign-in service %d times, realms %v", len(kc.ensured), kc.realms)
	}
	if d := fieldDiff(asJSON(t, kc.ensured[0]), pcGolden(t)); len(d) > 0 {
		t.Fatalf("the client written differs from the golden:\n%s", strings.Join(d, "\n"))
	}
	c := pcReady(t, pc)
	if c.Status != metav1.ConditionTrue || c.Reason != pcapi.ReasonReady || pc.Status.ClientID != "acme.pay.bank-one" || pc.Status.ObservedGeneration != 3 {
		t.Fatalf("status %+v", pc.Status)
	}
	if len(pc.Finalizers) != 1 || pc.Finalizers[0] != PartnerClientFinalizer {
		t.Fatalf("finalizers %v", pc.Finalizers)
	}

	// Suspension disables the client in the same reconcile.
	pc.Spec.State = pcapi.StateSuspended
	if err := r.Update(context.Background(), pc); err != nil {
		t.Fatal(err)
	}
	if _, err := pcReconcile(t, r, "acme-pay"); err != nil {
		t.Fatal(err)
	}
	if len(kc.ensured) != 2 || kc.ensured[1]["enabled"] != false {
		t.Fatalf("the suspension did not disable the client: %v", kc.ensured)
	}

	// Deletion: the finalizer deletes the marked client, then goes.
	if err := r.Delete(context.Background(), pc); err != nil {
		t.Fatal(err)
	}
	if got, err := pcReconcile(t, r, "acme-pay"); err != nil || got != nil {
		t.Fatalf("after the deletion: %v %v", got, err)
	}
	if len(kc.deleted) != 1 || kc.deleted[0] != "bank-one acme.pay.bank-one bank-one/acme-pay" {
		t.Fatalf("deleted %v", kc.deleted)
	}
}

// TestPartnerClientRefusals: a refusal writes its reason and asks nothing of the sign-in service.
func TestPartnerClientRefusals(t *testing.T) {
	bad := pcSpec()
	bad.RedirectURIs = []string{"https://*.acme.example/cb"}
	noProfile := pcOrganization("bank-one")
	noProfile.Status.Conditions[0].Status = "False"
	noAnnotation := pcOrganization("bank-one")
	noAnnotation.Annotations = nil
	noRealm := pcOrganization("")
	noDomain := pcOrganization("bank-one")
	noDomain.Spec.TenantPublic.ParentDomain = ""
	for name, c := range map[string]struct {
		objs   []client.Object
		reason string
	}{
		"invalid redirect":      {[]client.Object{pcOrganization("bank-one"), pcObject("acme-pay", bad)}, pcapi.ReasonInvalidRedirect},
		"no organization":       {[]client.Object{pcObject("acme-pay", pcSpec())}, pcapi.ReasonNoOrganization},
		"profile not applied":   {[]client.Object{noProfile, pcObject("acme-pay", pcSpec())}, pcapi.ReasonProfileNotActive},
		"profile not requested": {[]client.Object{noAnnotation, pcObject("acme-pay", pcSpec())}, pcapi.ReasonProfileNotActive},
		"no domain":             {[]client.Object{noDomain, pcObject("acme-pay", pcSpec())}, pcapi.ReasonProfileNotActive},
		"no realm":              {[]client.Object{noRealm, pcObject("acme-pay", pcSpec())}, pcapi.ReasonProfileNotActive},
	} {
		kc := &fakePartnerKC{}
		pc, err := pcReconcile(t, pcReconciler(t, kc, c.objs...), "acme-pay")
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if cond := pcReady(t, pc); cond.Status != metav1.ConditionFalse || cond.Reason != c.reason || pc.Status.ClientID != "" {
			t.Errorf("%s: condition %+v client %q, want False %s", name, cond, pc.Status.ClientID, c.reason)
		}
		if len(kc.ensured)+len(kc.deleted) != 0 {
			t.Errorf("%s: the refusal asked the sign-in service: %v %v", name, kc.ensured, kc.deleted)
		}
	}
}

// TestFingateHost: the host is the one the application controller resolves for the endpoint of
// products/fingate/blueprint.yaml, fingate.<subdomain, else slug>.<parent domain>.
func TestFingateHost(t *testing.T) {
	for want, tp := range map[string]orgapi.OrganizationTenantPublic{
		"":                       {Subdomain: "one"},
		"fingate.acme.example":   {ParentDomain: "example"},
		"fingate.bank.a.example": {ParentDomain: " A.example ", Subdomain: "Bank"},
	} {
		if got := fingateHost(&orgapi.Organization{Spec: orgapi.OrganizationSpec{Slug: "acme", TenantPublic: tp}}); got != want {
			t.Errorf("%+v: host %q, want %q", tp, got, want)
		}
	}
}

// simClientKC is the Admin API of the realm bank for one client. It takes the mappers and the
// scopes of a client from its creation alone, and drops a scope the realm lacks.
type simClientKC struct {
	t       *testing.T
	scopes  []string // of the realm; a scope's id is "id-" and its name
	client  map[string]any
	mappers []map[string]any
	lists   map[string][]string // the client's default and optional scopes
	writes  []string
}

func (s *simClientKC) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	reply := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	if r.URL.Path == "/realms/sovereign/protocol/openid-connect/token" {
		reply(map[string]string{"access_token": "t"})
		return
	}
	var in map[string]any
	if b, _ := io.ReadAll(r.Body); len(b) > 0 {
		if err := json.Unmarshal(b, &in); err != nil {
			s.t.Errorf("%s %s: %v", r.Method, r.URL.Path, err)
		}
	}
	named := func(names []string) []map[string]any {
		out := []map[string]any{}
		for _, n := range names {
			out = append(out, map[string]any{"id": "id-" + n, "name": n})
		}
		return out
	}
	path := strings.TrimPrefix(r.URL.Path, "/admin/realms/bank/")
	if r.Method != http.MethodGet {
		s.writes = append(s.writes, r.Method+" "+path)
	}
	list, scope, _ := strings.Cut(strings.TrimPrefix(path, "clients/c1/"), "-client-scopes")
	switch call := r.Method + " " + path; {
	case call == "GET clients":
		if s.client == nil {
			reply([]any{})
			return
		}
		reply([]any{s.client})
	case call == "POST clients":
		s.client = map[string]any{"id": "c1", "clientId": in["clientId"], "attributes": in["attributes"]}
		for i, m := range in["protocolMappers"].([]any) {
			m.(map[string]any)["id"] = fmt.Sprintf("m%d", i)
			s.mappers = append(s.mappers, m.(map[string]any))
		}
		s.lists = map[string][]string{}
		for kind, key := range map[string]string{"default": "defaultClientScopes", "optional": "optionalClientScopes"} {
			for _, n := range in[key].([]any) {
				if slices.Contains(s.scopes, n.(string)) {
					s.lists[kind] = append(s.lists[kind], n.(string))
				}
			}
		}
		w.WriteHeader(http.StatusCreated)
	case call == "PUT clients/c1", strings.HasPrefix(path, "clients/c1/roles"):
		w.WriteHeader(http.StatusNoContent)
	case call == "GET client-scopes":
		reply(named(s.scopes))
	case call == "GET clients/c1/protocol-mappers/models":
		reply(s.mappers)
	case call == "POST clients/c1/protocol-mappers/models":
		in["id"] = "m-new"
		s.mappers = append(s.mappers, in)
		w.WriteHeader(http.StatusCreated)
	case strings.HasPrefix(call, "PUT clients/c1/protocol-mappers/models/"):
		for i, m := range s.mappers {
			if strings.HasSuffix(path, "/"+m["id"].(string)) {
				s.mappers[i] = in
			}
		}
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodGet && (list == "default" || list == "optional"):
		reply(named(s.lists[list]))
	case r.Method == http.MethodPut && (list == "default" || list == "optional"):
		s.lists[list] = append(s.lists[list], strings.TrimPrefix(scope, "/id-"))
		w.WriteHeader(http.StatusNoContent)
	default:
		s.t.Errorf("unexpected request %s", call)
		w.WriteHeader(http.StatusNotFound)
	}
}

// TestEnsurePartnerClientKeepsMappersAndScopes: a client that exists follows a changed host and
// gets back a mapper or a scope it lacks, though an update of the client carries neither; a
// client that holds them takes the one update of every reconcile. A scope the realm lacks is an
// error.
func TestEnsurePartnerClientKeepsMappersAndScopes(t *testing.T) {
	s := &simClientKC{t: t, scopes: []string{"basic", "accounts", "payments", "fundsconfirmations"}}
	srv := httptest.NewServer(s)
	defer srv.Close()
	k := NewLiveKeycloak(srv.URL, "sovereign", "org-controller", "secret")
	spec := pcSpec()
	const mark = "bank-one/acme-pay"
	ensure := func(what, host string, want ...string) {
		t.Helper()
		s.writes = nil
		rep := PartnerClientRepresentation("acme.pay.bank-one", mark, host, &spec)
		if err := k.EnsurePartnerClient(context.Background(), "bank", mark, rep); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if !slices.Equal(s.writes, want) {
			t.Errorf("%s: writes %q, want %q", what, s.writes, want)
		}
		if len(s.mappers) != 2 || !covers(asJSON(t, rep["protocolMappers"]), asJSON(t, s.mappers)) {
			t.Errorf("%s: the client holds the mappers %v, want %v", what, s.mappers, rep["protocolMappers"])
		}
		slices.Sort(s.lists["optional"])
		if !slices.Equal(s.lists["default"], []string{"basic"}) || !slices.Equal(s.lists["optional"], []string{"accounts", "fundsconfirmations", "payments"}) {
			t.Errorf("%s: the client holds the scopes %v", what, s.lists)
		}
	}
	ensure("a new client", "one.example", "POST clients")
	ensure("the same client", "one.example", "PUT clients/c1")
	ensure("another host", "two.example", "PUT clients/c1", "PUT clients/c1/protocol-mappers/models/m0")
	s.mappers = s.mappers[:1]
	ensure("a mapper is gone", "two.example", "PUT clients/c1", "POST clients/c1/protocol-mappers/models")
	s.lists["optional"] = []string{"payments", "fundsconfirmations"}
	ensure("a scope is gone", "two.example", "PUT clients/c1", "PUT clients/c1/optional-client-scopes/id-accounts")

	s.scopes, s.lists["optional"] = []string{"basic"}, nil
	err := k.EnsurePartnerClient(context.Background(), "bank", mark, PartnerClientRepresentation("acme.pay.bank-one", mark, "two.example", &spec))
	if err == nil || !strings.Contains(err.Error(), "holds no client scope accounts") {
		t.Errorf("a realm without the scope: %v", err)
	}
}

func TestPartnerClientNotMarkedIsRefused(t *testing.T) {
	kc := &fakePartnerKC{err: errClientNotMarked}
	pc, err := pcReconcile(t, pcReconciler(t, kc, pcOrganization("bank-one"), pcObject("acme-pay", pcSpec())), "acme-pay")
	if err != nil {
		t.Fatal(err)
	}
	if c := pcReady(t, pc); c.Reason != pcapi.ReasonClientNotMarked || c.Status != metav1.ConditionFalse {
		t.Fatalf("condition %+v", c)
	}
	// A transient failure is returned for a retry and claims no outcome.
	kc = &fakePartnerKC{err: errors.New("keycloak: connection refused")}
	pc, err = pcReconcile(t, pcReconciler(t, kc, pcOrganization("bank-one"), pcObject("acme-pay", pcSpec())), "acme-pay")
	if err == nil || meta.FindStatusCondition(pc.Status.Conditions, pcapi.ConditionReady) != nil {
		t.Fatalf("a transient failure: err %v status %+v", err, pc.Status)
	}
}

// TestPartnerClientCountPerOrganization counts the clients that EXIST in the Organization's realm
// under its mark, not objects: with the maximum standing a new one is refused, one fewer admits it,
// and a client that exists is still reconciled when the realm holds more than the maximum.
func TestPartnerClientCountPerOrganization(t *testing.T) {
	kc := &fakePartnerKC{}
	kc.fill("bank-one", pcTestNamespace, pcapi.MaxClientsPerOrganization)
	r := pcReconciler(t, kc, pcOrganization("bank-one"), pcObject("acme-pay", pcSpec()))
	pc, err := pcReconcile(t, r, "acme-pay")
	if err != nil {
		t.Fatal(err)
	}
	if c := pcReady(t, pc); c.Reason != pcapi.ReasonTooManyClients || len(kc.ensured) != 0 {
		t.Fatalf("the client past the count: condition %+v, asked %d", c, len(kc.ensured))
	}
	delete(kc.clients["bank-one"], "p0.app.bank-one")
	if pc, err = pcReconcile(t, r, "acme-pay"); err != nil || pcReady(t, pc).Reason != pcapi.ReasonReady {
		t.Fatalf("the last client within the count: %v %+v", err, pc.Status)
	}
	if n := len(kc.clients["bank-one"]); n != pcapi.MaxClientsPerOrganization {
		t.Fatalf("the realm holds %d clients", n)
	}
	// The object whose client exists stays admitted at the maximum.
	if pc, err = pcReconcile(t, r, "acme-pay"); err != nil || pcReady(t, pc).Reason != pcapi.ReasonReady {
		t.Fatalf("the existing client at the count: %v %+v", err, pc.Status)
	}
	// Past the maximum (a marked client added by hand), the existing client is still
	// reconciled: its suspension disables it instead of a refusal that leaves it enabled.
	kc.clients["bank-one"]["by.hand.bank-one"] = pcTestNamespace + "/by-hand"
	pc.Spec.State = pcapi.StateSuspended
	if err := r.Update(context.Background(), pc); err != nil {
		t.Fatal(err)
	}
	asked := len(kc.ensured)
	if pc, err = pcReconcile(t, r, "acme-pay"); err != nil || pcReady(t, pc).Reason != pcapi.ReasonReady {
		t.Fatalf("the existing client past the count: %v %+v", err, pc.Status)
	}
	if len(kc.ensured) != asked+1 || kc.ensured[asked]["enabled"] != false {
		t.Fatalf("the suspension past the count did not disable the client: asked %d", len(kc.ensured)-asked)
	}
}

// TestPartnerClientTwoOrganizations: the realm is the one of the object's own Organization and
// the count is per Organization. bank-two at its maximum refuses its new client while bank-one
// admits its own, even with the maximum of bank-two's marked clients in bank-one's own realm
// (they are not bank-one's); below the maximum bank-two's client lands in realm-two only.
func TestPartnerClientTwoOrganizations(t *testing.T) {
	kc := &fakePartnerKC{}
	kc.fill("realm-two", "bank-two", pcapi.MaxClientsPerOrganization)
	kc.fill("realm-one", "bank-two", pcapi.MaxClientsPerOrganization)
	r := pcReconciler(t, kc, pcOrgIn(pcTestNamespace, "realm-one"), pcOrgIn("bank-two", "realm-two"),
		pcObjectIn(pcTestNamespace, "acme-pay", pcSpec()), pcObjectIn("bank-two", "acme-pay", pcSpec()))
	two, err := pcReconcileIn(t, r, "bank-two", "acme-pay")
	if err != nil || pcReady(t, two).Reason != pcapi.ReasonTooManyClients {
		t.Fatalf("bank-two at its maximum: %v %+v", err, two.Status)
	}
	one, err := pcReconcileIn(t, r, pcTestNamespace, "acme-pay")
	if err != nil || pcReady(t, one).Reason != pcapi.ReasonReady {
		t.Fatalf("bank-one beside a full bank-two: %v %+v", err, one.Status)
	}
	delete(kc.clients["realm-two"], "p0.app.bank-two")
	if two, err = pcReconcileIn(t, r, "bank-two", "acme-pay"); err != nil || pcReady(t, two).Reason != pcapi.ReasonReady {
		t.Fatalf("bank-two below its maximum: %v %+v", err, two.Status)
	}
	if kc.clients["realm-two"]["acme.pay.bank-two"] != "bank-two/acme-pay" || len(kc.clients["realm-one"]) != pcapi.MaxClientsPerOrganization+1 ||
		kc.clients["realm-one"]["acme.pay.bank-one"] != "bank-one/acme-pay" {
		t.Fatalf("the clients landed in the wrong realms: %v", kc.realms)
	}
}

// TestPartnerClientRenameIsRefused: a change of identity forced past the API server's rule is
// refused, makes no client and cannot pass the maximum; deletion removes the client the status
// names.
func TestPartnerClientRenameIsRefused(t *testing.T) {
	ctx := context.Background()
	kc := &fakePartnerKC{}
	kc.fill("bank-one", pcTestNamespace, pcapi.MaxClientsPerOrganization-1)
	r := pcReconciler(t, kc, pcOrganization("bank-one"), pcObject("acme-pay", pcSpec()))
	pc, err := pcReconcile(t, r, "acme-pay")
	if err != nil || pcReady(t, pc).Reason != pcapi.ReasonReady || pc.Status.ClientID != "acme.pay.bank-one" {
		t.Fatalf("the first client: %v %+v", err, pc.Status)
	}
	for i := 0; i < 3; i++ {
		pc.Spec.ApplicationID = fmt.Sprintf("other%d", i)
		if err := r.Update(ctx, pc); err != nil {
			t.Fatal(err)
		}
		if pc, err = pcReconcile(t, r, "acme-pay"); err != nil || pcReady(t, pc).Reason != pcapi.ReasonIdentityChanged || pc.Status.ClientID != "acme.pay.bank-one" {
			t.Fatalf("rename %d: %v %+v", i, err, pc.Status)
		}
	}
	if n := len(kc.clients["bank-one"]); n != pcapi.MaxClientsPerOrganization {
		t.Fatalf("after the renames the realm holds %d clients", n)
	}
	if err := r.Delete(ctx, pc); err != nil {
		t.Fatal(err)
	}
	if got, err := pcReconcile(t, r, "acme-pay"); err != nil || got != nil {
		t.Fatalf("deletion: object %v err %v", got, err)
	}
	if _, left := kc.clients["bank-one"]["acme.pay.bank-one"]; left || len(kc.clients["bank-one"]) != pcapi.MaxClientsPerOrganization-1 {
		t.Fatalf("deletion left the client the object made: %v", kc.deleted)
	}
}

// TestPartnerClientFailedDeleteKeepsTheFinalizer: when the sign-in service refuses the delete,
// the error is returned and the object keeps its finalizer and its client, to be tried again.
func TestPartnerClientFailedDeleteKeepsTheFinalizer(t *testing.T) {
	ctx := context.Background()
	kc := &fakePartnerKC{}
	r := pcReconciler(t, kc, pcOrganization("bank-one"), pcObject("acme-pay", pcSpec()))
	pc, err := pcReconcile(t, r, "acme-pay")
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Delete(ctx, pc); err != nil {
		t.Fatal(err)
	}
	kc.err = errors.New("keycloak: connection refused")
	got, err := pcReconcile(t, r, "acme-pay")
	if err == nil || got == nil || len(got.Finalizers) != 1 || got.Finalizers[0] != PartnerClientFinalizer {
		t.Fatalf("a failed delete: err %v object %+v", err, got)
	}
	if kc.clients["bank-one"]["acme.pay.bank-one"] != "bank-one/acme-pay" {
		t.Fatal("the client is gone though the delete failed")
	}
	kc.err = nil
	if got, err = pcReconcile(t, r, "acme-pay"); err != nil || got != nil || len(kc.clients["bank-one"]) != 0 {
		t.Fatalf("the retried delete: err %v object %v clients %v", err, got, kc.clients)
	}
}

// TestPartnerClientDeletionOfAnOrganization: an Organization being deleted takes its realm back
// whole, so the finalizer goes without asking the sign-in service.
func TestPartnerClientDeletionOfAnOrganization(t *testing.T) {
	org := pcOrganization("bank-one")
	org.Finalizers = []string{"orgs.openova.io/test"}
	now := metav1.Now()
	org.DeletionTimestamp = &now
	pc := pcObject("acme-pay", pcSpec())
	pc.Finalizers = []string{PartnerClientFinalizer}
	pc.DeletionTimestamp = &now
	kc := &fakePartnerKC{}
	got, err := pcReconcile(t, pcReconciler(t, kc, org, pc), "acme-pay")
	if err != nil || got != nil || len(kc.deleted) != 0 {
		t.Fatalf("object %v err %v deleted %v", got, err, kc.deleted)
	}
}
