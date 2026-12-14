package portal

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/openova-io/openova/products/fingate/internal/token"
)

type decisions struct {
	list    []AdminRequest
	err     error // the answer of All
	reads   int
	decided []string // "<id> <state> <by>" of every Decide
	answer  error    // the answer of Decide
}

func (d *decisions) All(context.Context) ([]AdminRequest, error) {
	d.reads++
	return d.list, d.err
}

func (d *decisions) Decide(_ context.Context, id int64, state, by string) error {
	d.decided = append(d.decided, fmt.Sprintf("%d %s %s", id, state, by))
	return d.answer
}

type deliveries struct {
	dead     []Delivery
	err      error // the answer of Dead
	reads    int
	replayed []string
	answer   error // the answer of Replay
}

func (d *deliveries) Dead(context.Context) ([]Delivery, error) {
	d.reads++
	return d.dead, d.err
}

func (d *deliveries) Replay(_ context.Context, id string) error {
	d.replayed = append(d.replayed, id)
	return d.answer
}

type adminPortal struct {
	*portal
	decisions  *decisions
	deliveries *deliveries
}

// newAdminPortal is the portal with the bank-admin screens configured; change edits the
// configuration before the handler is built.
func newAdminPortal(t *testing.T, change func(*AdminConfig)) *adminPortal {
	t.Helper()
	p := newPortal(t)
	a := &adminPortal{portal: p, decisions: &decisions{}, deliveries: &deliveries{}}
	cfg := AdminConfig{PlatformURL: "https://console.example", Sovereign: "bank", Application: "fingate",
		Namespace: "open-banking", Decisions: a.decisions, Deliveries: a.deliveries}
	if change != nil {
		change(&cfg)
	}
	p.handler = Handler(Config{Catalogue: catalogue(t), Requests: p.requests, Verifier: p.verifier,
		Issuer: "https://sso.example/realms/open-banking", ClientID: "fingate-portal", Now: func() time.Time { return at },
		UI: fstest.MapFS{"index.html": {Data: []byte("<h1>Open banking developer portal</h1>")}}, Admin: cfg})
	return a
}

var admin = "Bearer " + bearer("offline_access", "application-admin")

var adminCalls = []struct{ method, path, body string }{
	{"GET", "/portal/v1/admin/config", ""},
	{"GET", "/portal/v1/admin/application", ""},
	{"PUT", "/portal/v1/admin/application", `{"parameters": {}}`},
	{"GET", "/portal/v1/admin/requests", ""},
	{"POST", "/portal/v1/admin/requests/7/decision", `{"state": "approved"}`},
	{"GET", "/portal/v1/admin/deliveries", ""},
	{"POST", "/portal/v1/admin/deliveries/d-9/replay", ""},
}

func (a *adminPortal) send(method, path, auth, body string) (int, []byte) {
	a.t.Helper()
	var r io.Reader
	if body != "" {
		r = strings.NewReader(body)
	}
	code, _, b := a.call(method, path, auth, r)
	return code, b
}

// untouched fails the test if a store was read or changed.
func (a *adminPortal) untouched(t *testing.T, what string) {
	t.Helper()
	if a.decisions.reads+a.deliveries.reads+len(a.decisions.decided)+len(a.deliveries.replayed) != 0 {
		t.Fatalf("%s: a store was used: %+v %+v", what, a.decisions, a.deliveries)
	}
}

func TestAdminGate(t *testing.T) {
	a := newAdminPortal(t, nil)
	for _, c := range adminCalls {
		if code, body := a.send(c.method, c.path, "", c.body); code != 401 || sentence(t, body) != "sign in: the request carries no bearer token" {
			t.Errorf("%s %s without a token = %d %s", c.method, c.path, code, body)
		}
		a.verifier.err = errors.New("token: the signature does not verify")
		if code, body := a.send(c.method, c.path, admin, c.body); code != 401 || sentence(t, body) != "the token is not accepted: token: the signature does not verify" {
			t.Errorf("%s %s with a token not accepted = %d %s", c.method, c.path, code, body)
		}
		a.verifier.err = nil
		for _, roles := range [][]string{{"offline_access", Role}, {"partner-admin"}, {"application-admins"}, {}} {
			code, body := a.send(c.method, c.path, "Bearer "+bearer(roles...), c.body)
			if code != 403 || sentence(t, body) != "the user holds none of the realm roles application-admin, catalyst-admin, catalyst-owner" {
				t.Errorf("%s %s with the roles %v = %d %s", c.method, c.path, roles, code, body)
			}
		}
	}
	a.untouched(t, "refused users")

	for _, role := range AdminRoles {
		if code, body := a.send("GET", "/portal/v1/admin/requests", "Bearer "+bearer(role), ""); code != 200 {
			t.Errorf("the role %s = %d %s, want 200", role, code, body)
		}
	}
	// The developer's role does not open the bank-admin screens, and an admin role does not need it.
	if code, _ := a.send("GET", "/portal/v1/requests", admin, ""); code != 403 {
		t.Errorf("an admin without the developer's role reads the developer's requests: %d", code)
	}

	// The screens are off until the portal names the Application and holds both stores: every
	// missing piece answers 503 with the same sentence, and no store is touched.
	blank := map[string]func(*AdminConfig){
		"no platform address": func(c *AdminConfig) { c.PlatformURL = "" },
		"no Sovereign":        func(c *AdminConfig) { c.Sovereign = "" },
		"no Application":      func(c *AdminConfig) { c.Application = "" },
		"no namespace":        func(c *AdminConfig) { c.Namespace = "" },
		"no decisions store":  func(c *AdminConfig) { c.Decisions = nil },
		"no delivery log":     func(c *AdminConfig) { c.Deliveries = nil },
	}
	for name, change := range blank {
		off := newAdminPortal(t, change)
		for _, c := range adminCalls {
			code, body := off.send(c.method, c.path, admin, c.body)
			if code != 503 || sentence(t, body) !=
				"the bank-admin screens are not configured: the portal names no platform address, Sovereign, Application or namespace" {
				t.Errorf("%s: %s %s = %d %s", name, c.method, c.path, code, body)
			}
		}
		off.untouched(t, name)
	}
	if code, _, body := newPortal(t).call("GET", "/portal/v1/admin/config", admin, nil); code != 503 {
		t.Errorf("a portal started without the bank-admin flags = %d %s", code, body)
	}

	code, body := a.send("GET", "/portal/v1/admin/config", admin, "")
	want := `{"application":"fingate","namespace":"open-banking","platformUrl":"https://console.example","sovereign":"bank"}`
	if code != 200 || strings.TrimSpace(string(body)) != want {
		t.Fatalf("admin config = %d %s, want %s", code, body, want)
	}
}

// The screens reach the platform through the portal's own origin: the read is the committed one,
// the admin's token and If-Match go through, and the platform's status, ETag and body come back.
func TestApplicationRouteForwardsToThePlatform(t *testing.T) {
	var got []string // "<method> <uri> <authorization> <if-match> <body>" of every call the platform saw
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = append(got, strings.Join([]string{r.Method, r.URL.RequestURI(), r.Header.Get("Authorization"), r.Header.Get("If-Match"), string(b)}, " "))
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			w.Header().Set("ETag", `"b1"`)
			_, _ = io.WriteString(w, `{"parameters": {"definitions": {"partners": []}}}`)
			return
		}
		w.Header().Set("ETag", `"b2"`)
		w.WriteHeader(http.StatusAccepted)
		_, _ = io.WriteString(w, `{"parameters": {"definitions": {"partners": [{"id": "p1"}]}}}`)
	}))
	a := newAdminPortal(t, func(c *AdminConfig) { c.PlatformURL = fake.URL + "/" })
	send := func(method, ifMatch, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "/portal/v1/admin/application", strings.NewReader(body))
		r.Header.Set("Authorization", admin)
		if ifMatch != "" {
			r.Header.Set("If-Match", ifMatch)
		}
		w := httptest.NewRecorder()
		a.handler.ServeHTTP(w, r)
		return w
	}

	w := send("GET", "", "")
	if w.Code != 200 || w.Header().Get("ETag") != `"b1"` || !strings.Contains(w.Body.String(), `"partners": []`) {
		t.Fatalf("the committed read = %d %q %s", w.Code, w.Header().Get("ETag"), w.Body)
	}
	w = send("PUT", `"b1"`, `{"parameters": {"definitions": {"partners": [{"id": "p1"}]}}}`)
	if w.Code != 202 || w.Header().Get("ETag") != `"b2"` || !strings.Contains(w.Body.String(), `"id": "p1"`) {
		t.Fatalf("the write = %d %q %s", w.Code, w.Header().Get("ETag"), w.Body)
	}
	want := []string{
		"GET /api/v1/sovereigns/bank/applications/fingate?namespace=open-banking&committed=true " + admin + "  ",
		"PUT /api/v1/sovereigns/bank/applications/fingate?namespace=open-banking " + admin + ` "b1" {"parameters": {"definitions": {"partners": [{"id": "p1"}]}}}`,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("the platform saw\n%q\nwant\n%q", got, want)
	}

	// The browser calls only the portal's origin: the platform's is not in the screens' connect-src.
	r := httptest.NewRequest("GET", "/", nil)
	page := httptest.NewRecorder()
	a.handler.ServeHTTP(page, r)
	if csp := page.Header().Get("Content-Security-Policy"); !strings.HasPrefix(csp, "default-src 'self'; connect-src 'self' https://sso.example; ") {
		t.Errorf("the screens' policy = %q", csp)
	}

	fake.Close()
	if w := send("GET", "", ""); w.Code != 502 || sentence(t, w.Body.Bytes()) != "the platform cannot be reached now; try again shortly" {
		t.Errorf("a platform that cannot be reached = %d %s", w.Code, w.Body)
	}
}

// listed is the requests route's answer as the screen reads it.
type listed struct {
	Requests []struct {
		ID          int64          `json:"id"`
		State       string         `json:"state"`
		SubmittedBy string         `json:"submittedBy"`
		DecidedBy   string         `json:"decidedBy"`
		Entry       map[string]any `json:"entry"`
		Pin         *Pin           `json:"pin"`
		Problem     string         `json:"problem"`
	} `json:"requests"`
}

func TestAdminRequestsRoute(t *testing.T) {
	a := newAdminPortal(t, nil)
	if code, body := a.send("GET", "/portal/v1/admin/requests", admin, ""); code != 200 || strings.TrimSpace(string(body)) != `{"requests":[]}` {
		t.Fatalf("no requests = %d %s, want an empty list", code, body)
	}

	stored := json.RawMessage(`{"partnerId":"acme","legalName":"Acme Payroll LLC","contacts":["dev@acme.example"],
		"application":{"id":"payroll","clientAuth":"tls_client_auth","redirectUris":["https://acme.example/callback"],
		"products":["accounts"],"webhook":"https://acme.example/events","certificateRequest":"-----BEGIN CERTIFICATE REQUEST-----",
		"certificate":"","certificates":[{"SHA256":"q1q1q1q1q1q1q1q1q1q1q1q1q1q1q1q1q1q1q1q1q1q","NotAfter":"2027-01-31"}]}}`)
	// A request without a webhook or a certificate: the schema refuses an address that is "".
	bare := json.RawMessage(`{"partnerId":"zeta","legalName":"Zeta Pay","contacts":["ops@zeta.example"],
		"application":{"id":"wallet","clientAuth":"private_key_jwt","redirectUris":["https://zeta.example/cb"],"products":["payments"]}}`)
	pemText, der := certificate(t, time.Date(2027, 3, 1, 12, 0, 0, 0, time.UTC))
	sum := sha256.Sum256(der)
	issued := &Registration{ClientID: "acme.payroll", Client: "ready", Certificate: "issued", CertificatePEM: pemText}
	decided := at.Add(time.Hour)
	a.decisions.list = []AdminRequest{
		{Request: Request{ID: 7, PartnerID: "zeta", State: "submitted", Application: bare, CreatedAt: at}, SubmittedBy: "user-5"},
		{Request: Request{ID: 6, PartnerID: "acme", State: "approved", Application: stored, CreatedAt: at, DecidedAt: &decided,
			Registrar: issued}, SubmittedBy: "user-2", DecidedBy: "admin-1"},
		{Request: Request{ID: 5, PartnerID: "acme", State: "submitted", Application: stored, CreatedAt: at}, SubmittedBy: "user-2"},
		{Request: Request{ID: 4, PartnerID: "acme", State: "approved", Application: stored, CreatedAt: at, DecidedAt: &decided,
			Registrar: &Registration{ClientID: "acme.payroll", Certificate: "pending"}}, SubmittedBy: "user-3", DecidedBy: "admin-1"},
		{Request: Request{ID: 3, PartnerID: "acme", State: "declined", Application: stored, CreatedAt: at, DecidedAt: &decided,
			Registrar: issued}, SubmittedBy: "user-3", DecidedBy: "admin-2"},
		{Request: Request{ID: 2, PartnerID: "acme", State: "approved", Application: stored, CreatedAt: at, DecidedAt: &decided,
			Registrar: &Registration{Certificate: "issued", CertificatePEM: "not a certificate"}}, SubmittedBy: "user-4"},
		{Request: Request{ID: 1, PartnerID: "acme", State: "approved", Application: json.RawMessage(`"not an object"`), CreatedAt: at,
			DecidedAt: &decided, Registrar: &Registration{Certificate: "issued", CertificatePEM: "-----BEGIN CERTIFICATE-----\nAAAA\n-----END CERTIFICATE-----\n"}}},
	}
	code, body := a.send("GET", "/portal/v1/admin/requests", admin, "")
	var got listed
	if err := json.Unmarshal(body, &got); code != 200 || err != nil || len(got.Requests) != 7 {
		t.Fatalf("requests = %d %s (%v)", code, body, err)
	}

	// The entry is the definitions document's partner: its keys, the state approved, and the pinned
	// certificates under the document's own keys whatever keys the stored request used. An address
	// the request did not give is absent, never "".
	entry := map[string]any{"id": "acme", "legalName": "Acme Payroll LLC", "contacts": []any{"dev@acme.example"}, "state": "approved",
		"applications": []any{map[string]any{"id": "payroll", "clientAuth": "tls_client_auth",
			"redirectUris": []any{"https://acme.example/callback"},
			"certificates": []any{map[string]any{"sha256": "q1q1q1q1q1q1q1q1q1q1q1q1q1q1q1q1q1q1q1q1q1q", "notAfter": "2027-01-31"}},
			"products":     []any{"accounts"}, "webhook": "https://acme.example/events"}}}
	bareEntry := map[string]any{"id": "zeta", "legalName": "Zeta Pay", "contacts": []any{"ops@zeta.example"}, "state": "approved",
		"applications": []any{map[string]any{"id": "wallet", "clientAuth": "private_key_jwt",
			"redirectUris": []any{"https://zeta.example/cb"}, "certificates": []any{}, "products": []any{"payments"}}}}
	pin := &Pin{SHA256: base64.RawURLEncoding.EncodeToString(sum[:]), NotAfter: "2027-03-01"}
	cases := []struct {
		id                     int64
		submittedBy, decidedBy string
		entry                  map[string]any
		pin                    *Pin
		problem                string
	}{
		{7, "user-5", "", bareEntry, nil, ""},
		{6, "user-2", "admin-1", entry, pin, ""},
		{5, "user-2", "", entry, nil, ""},        // not decided: nothing to pin
		{4, "user-3", "admin-1", entry, nil, ""}, // the certificate is not issued yet
		{3, "user-3", "admin-2", entry, nil, ""}, // declined: never pinned
		{2, "user-4", "", entry, nil, "the issued certificate is not a PEM CERTIFICATE block"},
		{1, "", "", nil, nil, "the stored request cannot be read: json: cannot unmarshal string into Go value of type portal.Submission; " +
			"the issued certificate cannot be read: x509: malformed certificate"},
	}
	for i, c := range cases {
		r := got.Requests[i]
		if r.ID != c.id || r.SubmittedBy != c.submittedBy || r.DecidedBy != c.decidedBy || !reflect.DeepEqual(r.Entry, c.entry) ||
			!reflect.DeepEqual(r.Pin, c.pin) || r.Problem != c.problem {
			t.Errorf("request %d = %+v\nwant %+v", c.id, r, c)
		}
	}
	if pin.SHA256 != token.Thumbprint(der) {
		t.Fatalf("the pin %s is not the gateway's thumbprint of the certificate", pin.SHA256)
	}

	a.decisions.err = errors.New("connection reset by peer")
	if code, body := a.send("GET", "/portal/v1/admin/requests", admin, ""); code != 503 ||
		sentence(t, body) != "the requests cannot be read now; try again shortly" {
		t.Fatalf("a failed read = %d %s, want 503, never an empty list", code, body)
	}
}

func TestDecisionRoute(t *testing.T) {
	a := newAdminPortal(t, nil)
	for _, state := range []string{"approved", "declined"} {
		code, body := a.send("POST", "/portal/v1/admin/requests/7/decision", admin, `{"state": "`+state+`"}`)
		if code != 200 || strings.TrimSpace(string(body)) != `{"id":7,"state":"`+state+`"}` {
			t.Fatalf("decide %s = %d %s", state, code, body)
		}
	}
	if got := strings.Join(a.decisions.decided, "|"); got != "7 approved user-1|7 declined user-1" {
		t.Fatalf("decided %q, want both decisions by the token's subject", got)
	}
	a.decisions.decided = nil

	for _, body := range []string{"", "not json", `{"state": "submitted"}`, `{"state": "Approved"}`, `{}`,
		`{"state": "approved", "by": "admin-9"}`, `{"state": "approved"} {"state": "declined"}`, `["approved"]`} {
		if code, b := a.send("POST", "/portal/v1/admin/requests/7/decision", admin, body); code != 400 ||
			sentence(t, b) != `the decision is {"state": "approved"} or {"state": "declined"}` {
			t.Errorf("body %q = %d %s, want 400", body, code, b)
		}
	}
	for _, id := range []string{"0", "-3", "seven", "9223372036854775808"} {
		if code, b := a.send("POST", "/portal/v1/admin/requests/"+id+"/decision", admin, `{"state": "approved"}`); code != 404 ||
			sentence(t, b) != fmt.Sprintf("the portal holds no request %q", id) {
			t.Errorf("id %s = %d %s, want 404", id, code, b)
		}
	}
	if len(a.decisions.decided) != 0 {
		t.Fatalf("a refused decision reached the store: %v", a.decisions.decided)
	}

	answers := []struct {
		answer error
		code   int
		want   string
	}{
		{ErrUnknown, 404, "the portal holds no request 7"},
		{&StateError{State: "declined"}, 409, "the request is already declined"},
		{fmt.Errorf("record: %w", &StateError{State: "approved"}), 409, "the request is already approved"},
		{errors.New("connection reset by peer"), 503, "the decision cannot be recorded now; try again shortly"},
	}
	for _, c := range answers {
		a.decisions.answer = c.answer
		if code, b := a.send("POST", "/portal/v1/admin/requests/7/decision", admin, `{"state": "approved"}`); code != c.code || sentence(t, b) != c.want {
			t.Errorf("store answer %v = %d %s, want %d %q", c.answer, code, b, c.code, c.want)
		}
	}
}

func TestReplayRoute(t *testing.T) {
	a := newAdminPortal(t, nil)
	if code, body := a.send("GET", "/portal/v1/admin/deliveries", admin, ""); code != 200 || strings.TrimSpace(string(body)) != `{"deliveries":[]}` {
		t.Fatalf("no dead deliveries = %d %s", code, body)
	}
	status := 500
	a.deliveries.dead = []Delivery{
		{ID: "12", OutboxID: "40", Type: "consent.revoked", ClientID: "acme.payroll", Attempt: 8, StatusCode: &status, At: at},
		{ID: "11", OutboxID: "39", Type: "payment.settled", ClientID: "acme.payroll", Attempt: 8, At: at.Add(-time.Hour)},
	}
	code, body := a.send("GET", "/portal/v1/admin/deliveries", admin, "")
	want := `{"deliveries":[{"id":"12","outboxId":"40","type":"consent.revoked","clientId":"acme.payroll","attempt":8,"statusCode":500,"at":"2026-12-01T09:00:00Z"},` +
		`{"id":"11","outboxId":"39","type":"payment.settled","clientId":"acme.payroll","attempt":8,"statusCode":null,"at":"2026-12-01T08:00:00Z"}]}`
	if code != 200 || strings.TrimSpace(string(body)) != want {
		t.Fatalf("dead deliveries = %d %s\nwant %s", code, body, want)
	}

	for _, c := range []struct {
		err  error
		want string
	}{
		{ErrNoLog, "the delivery log does not exist yet: the relay that keeps it is not installed"},
		{fmt.Errorf("read: %w", ErrNoLog), "the delivery log does not exist yet: the relay that keeps it is not installed"},
		{errors.New("connection reset by peer"), "the delivery log cannot be read now; try again shortly"},
	} {
		a.deliveries.err = c.err
		if code, body := a.send("GET", "/portal/v1/admin/deliveries", admin, ""); code != 503 || sentence(t, body) != c.want {
			t.Errorf("log answer %v = %d %s, want 503 %q, never an empty list", c.err, code, body, c.want)
		}
	}

	code, body = a.send("POST", "/portal/v1/admin/deliveries/12/replay", admin, "")
	if code != 200 || strings.TrimSpace(string(body)) != `{"id":"12","state":"pending"}` || strings.Join(a.deliveries.replayed, "|") != "12" {
		t.Fatalf("replay = %d %s, replayed %v", code, body, a.deliveries.replayed)
	}
	for _, c := range []struct {
		answer error
		code   int
		want   string
	}{
		{ErrUnknown, 404, `the delivery log holds no delivery "12"`},
		{&StateError{State: "delivered"}, 409, "the delivery is delivered: only a dead delivery is sent again"},
		{&StateError{State: "pending"}, 409, "the delivery is pending: only a dead delivery is sent again"},
		{ErrNoLog, 503, "the delivery log does not exist yet: the relay that keeps it is not installed"},
		{errors.New("connection reset by peer"), 503, "the delivery cannot be replayed now; try again shortly"},
	} {
		a.deliveries.answer = c.answer
		if code, b := a.send("POST", "/portal/v1/admin/deliveries/12/replay", admin, ""); code != c.code || sentence(t, b) != c.want {
			t.Errorf("log answer %v = %d %s, want %d %q", c.answer, code, b, c.code, c.want)
		}
	}
	before := len(a.deliveries.replayed)
	if code, _ := a.send("GET", "/portal/v1/admin/deliveries/12/replay", admin, ""); code == http.StatusOK || len(a.deliveries.replayed) != before {
		t.Fatalf("a GET replays: %d %v", code, a.deliveries.replayed)
	}
}
