package suite

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/storefront"
)

// onboardWorld answers as the hosts of sov.test do for the onboarding journey,
// as the mailbox does, and as kubectl and its port forward do in the regions
// a and b. The Organization lives in region a. Every request is kept as
// "<host> <method> <path>", with " session" when it carried the console cookie.
type onboardWorld struct {
	t  *testing.T
	mu sync.Mutex

	env                     map[string]string
	offer, apps, checkout   string
	issueStatus, appStatus  int
	mailCode, token, role   string
	previewCredit           int
	orgReady                string
	quota, keepOrg          bool
	doc, quote              string
	quoteStatus             int
	seen, mailed            []string
	issued, orgReq, provReq map[string]any
	orgSlug                 string
	// The domains the storefront offers and the one the Organization is made
	// under, whatever was ordered.
	pool, madeUnder  string
	deleted, revoked bool

	// The first label of the application's routed host, and where its / sends
	// a visitor who has no session ("": it answers itself with appStatus).
	appLabel, signIn string

	// The platform's delete: its answer (0: 204), whether it was called, and
	// whether it removes the Organization (the storefront's delete alone does
	// not, as measured on hw307). nsStaysB leaves the namespace in region b.
	platformStatus  int
	platformDeleted bool
	nsStaysB        bool
	// Other Organizations in region a, each with its namespace in a and b, as
	// the Organizations that earlier runs left on hw307: slug → {owner's
	// address, tenant id}. The platform's delete of one answers otherStatus
	// (0: 204) and removes it unless otherStay.
	others      map[string][2]string
	otherStatus int
	otherStay   bool
	// The console session: expired after the voucher is issued (a long run),
	// and the console calls that answered 401.
	expire  bool
	expired bool
	refused []string

	// The Sovereign's own mailbox: its Secret per region, the reads of that
	// Secret, the forwards started and ended, the mailboxes opened.
	secrets                     map[string]string
	kubeCalls, forwards, opened []string
	stops                       int
	forwardErr                  error
}

const sovPhrase = "stand-in-7Hq2"

// sovSecret is the Secret of the Sovereign's gate mailbox as kubectl prints
// it, without the key drop and with the pairs of set.
func sovSecret(drop string, set ...string) string {
	kv := map[string]string{"address": "conformance@sov.test", "user": "conformance", "password": sovPhrase,
		"imap-host": "mail.sov.test", "imap-service": "bp-stalwart-sovereign-mail", "imap-port": "993"}
	delete(kv, drop)
	for i := 0; i+1 < len(set); i += 2 {
		kv[set[i]] = set[i+1]
	}
	for k, v := range kv {
		kv[k] = base64.StdEncoding.EncodeToString([]byte(v))
	}
	b, _ := json.Marshal(map[string]any{"kind": "Secret", "data": kv})
	return string(b)
}

func (w *onboardWorld) forward(_ context.Context, r kube.Region, ns, svc string, port int) (string, func(), error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.forwards = append(w.forwards, fmt.Sprintf("%s %s %s %d", r.ID, ns, svc, port))
	return "127.0.0.1:40993", func() { w.mu.Lock(); w.stops++; w.mu.Unlock() }, w.forwardErr
}

func (w *onboardWorld) open(addr, serverName, user, password string) codeReader {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.opened = append(w.opened, strings.Join([]string{addr, serverName, user, password}, "|"))
	return w
}

const (
	// The committed offer the storefront sells from: a free plan and a
	// package that is not a plan are never the plan of the journey.
	onboardOffer = `{"currency":"OMR","packages":[{"sku":"plan.free","name":"Free","price_month":"0.000"},
	  {"sku":"plan.m","name":"M","price_month":"4.490"},{"sku":"addon.backup","name":"Backup","price_month":"0.500"},
	  {"sku":"plan.s","name":"S","price_month":"2.490"}]}`
	onboardApps = `[{"id":"a-pg","slug":"postgres","system":true,"deployable":true},{"id":"a-wp","slug":"wordpress","deployable":true,"dependencies":["mysql"]},
	  {"id":"a-gh","slug":"ghost","deployable":true},{"id":"a-cs","slug":"comingsoon","deployable":false},{"id":"a-rd","slug":"redis","kind":"service","deployable":true}]`
	onboardCheckout = `{"order_id":"o-1","paid_by_credit":true,"amount_baisa":2490,"price_source":"bss:OpenOva plans@2026-11-19"}`
	onboardSession  = "console-session"
	renewedSession  = "console-session-renewed"
)

func newOnboardWorld(t *testing.T) *onboardWorld {
	return &onboardWorld{t: t, env: map[string]string{envMailboxIMAP: "imap.test:993", envMailboxUser: "gate", envMailboxPhrase: "pw",
		envMailboxAddress: "gate+{tag}@mail.test"}, offer: onboardOffer, apps: onboardApps, checkout: onboardCheckout,
		issueStatus: 200, appStatus: 200, mailCode: "123456", token: "customer-token", role: "member", previewCredit: 5,
		orgReady: "True", quota: true, doc: priceListDoc, quote: `{"amount_baisa":2490,"currency":"OMR"}`, quoteStatus: 200,
		appLabel: "ghost"}
}

func (w *onboardWorld) ServeHTTP(rw http.ResponseWriter, r *http.Request) {
	w.mu.Lock()
	defer w.mu.Unlock()
	line := r.URL.Host + " " + r.Method + " " + r.URL.Path
	cookie := ""
	if c, err := r.Cookie("catalyst_session"); err == nil {
		cookie = c.Value
	}
	if cookie == onboardSession || cookie == renewedSession {
		line += " session"
	}
	w.seen = append(w.seen, line)
	if r.URL.Host == "console.sov.test" && w.expired && cookie == onboardSession {
		w.refused = append(w.refused, r.Method+" "+r.URL.Path)
		rw.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(rw, `{"error":"unauthenticated"}`)
		return
	}
	var body map[string]any
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&body)
	}
	customer := r.Header.Get("Authorization") == "Bearer "+w.token
	out := func(status int, s string) {
		rw.WriteHeader(status)
		_, _ = io.WriteString(rw, s)
	}
	switch host, path := r.URL.Host, r.URL.Path; {
	case host == "console.sov.test" && path == "/api/v1/org/billing/vouchers/issue":
		w.issued, w.expired = body, w.expire
		out(w.issueStatus, `{"code":"VCH-ABCD2345","credit_omr":5}`)
	case host == "console.sov.test" && path == "/api/v1/organizations/t-1" && r.Method == http.MethodDelete:
		status := w.platformStatus
		if status == 0 {
			status = http.StatusNoContent
		}
		w.platformDeleted = status >= 200 && status <= 299
		out(status, `{"error":"org-tenant-not-found"}`)
	case host == "console.sov.test" && strings.HasPrefix(path, "/api/v1/organizations/") && r.Method == http.MethodDelete:
		id, status := strings.TrimPrefix(path, "/api/v1/organizations/"), w.otherStatus
		if status == 0 {
			status = http.StatusNoContent
		}
		for slug, o := range w.others {
			if (o[1] == id || (o[1] == "" && slug == id)) && status >= 200 && status <= 299 && !w.otherStay {
				delete(w.others, slug)
			}
		}
		out(status, `{"error":"organization-cr-delete-failed"}`)
	case host == "console.sov.test" && path == "/api/v1/org/billing/vouchers/revoke/VCH-ABCD2345":
		w.revoked = true
		out(404, `{"error":"voucher not valid"}`)
	case host == "chargeback.sov.test" && path == "/api/v1/public/packages":
		rw.Header().Set("Access-Control-Allow-Origin", "https://marketplace.sov.test")
		out(200, w.doc)
	case strings.HasSuffix(host, ".omani.homes") && path == "/" && w.signIn != "":
		http.Redirect(rw, r, w.signIn, http.StatusFound)
	case strings.HasSuffix(host, ".omani.homes"):
		out(w.appStatus, "<html>ok</html>")
	case host != "marketplace.sov.test":
		out(418, "")
	case path == "/api/billing/offer":
		out(200, w.offer)
	case path == "/api/catalog/apps":
		out(200, w.apps)
	case path == "/order-domains.json":
		out(200, cmp.Or(w.pool, `{"domains":["omani.homes","omani.trade"]}`))
	case path == "/api/auth/magic-link":
		w.mailed = append(w.mailed, fmt.Sprint(body["email"]))
		out(200, `{"message":"check your email","expires_in_sec":600}`)
	case path == "/api/auth/verify" && body["code"] == "123456":
		out(200, fmt.Sprintf(`{"token":%q,"refresh_token":"r1","user":{"email":%q,"role":"member"}}`, w.token, body["email"]))
	case path == "/api/auth/verify":
		out(401, `{"error":"invalid code"}`)
	case path == "/api/billing/vouchers/redeem-preview":
		out(200, fmt.Sprintf(`{"code":"VCH-ABCD2345","credit_omr":%d}`, w.previewCredit))
	case path == "/api/billing/quote":
		out(w.quoteStatus, w.quote)
	case !customer:
		out(401, `{"error":"unauthorized"}`)
	case path == "/api/auth/me":
		out(200, fmt.Sprintf(`{"user":{"email":%q,"role":%q}}`, w.mailed[0], w.role))
	case path == "/api/tenant/orgs":
		w.orgReq, w.orgSlug = body, fmt.Sprint(body["slug"])
		out(200, fmt.Sprintf(`{"id":"t-1","slug":%q,"parent_domain":%q}`, w.orgSlug, cmp.Or(w.madeUnder, "omani.homes")))
	case path == "/api/billing/checkout":
		out(200, w.checkout)
	case path == "/api/provisioning/start":
		w.provReq = body
		out(200, `{"status":"pending"}`)
	case path == "/api/tenant/orgs/t-1" && r.Method == http.MethodDelete:
		w.deleted = true
		out(200, `{"status":"deleted"}`)
	default:
		out(418, "")
	}
}

func (w *onboardWorld) RoundTrip(r *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	w.ServeHTTP(rec, r)
	return rec.Result(), nil
}

// Code is the gate lane's mailbox: the code reaches an address once the
// storefront was asked to mail it.
func (w *onboardWorld) Code(_ context.Context, address string) (string, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, m := range w.mailed {
		if m == address && w.mailCode != "" {
			return w.mailCode, nil
		}
	}
	return "", storefront.ErrNoMail
}

func (w *onboardWorld) kubectl(r kube.Region, _ context.Context, _ io.Reader, args ...string) ([]byte, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	// The Organization lives in region a until the platform deletes it; region
	// b serves no kind Organization, as on hw307.
	there := r.ID == "a" && w.orgSlug != "" && (!w.platformDeleted || w.keepOrg)
	switch args[1] {
	case "secret":
		w.kubeCalls = append(w.kubeCalls, r.ID+" "+strings.Join(args, " "))
		return []byte(w.secrets[r.ID]), nil
	case "organizations.orgs.openova.io":
		if r.ID == "b" {
			return nil, fmt.Errorf("[b] kubectl get organizations.orgs.openova.io -o json: exit status 1: error: %s \"organizations.orgs.openova.io\"", notServed)
		}
		items := []any{}
		if there {
			items = append(items, map[string]any{"metadata": map[string]any{"name": "org-x"}, "spec": map[string]any{"slug": w.orgSlug},
				"status": map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": w.orgReady, "reason": "R"}}}})
		}
		for slug, o := range w.others {
			labels := map[string]any{}
			if o[1] != "" {
				labels["openova.io/tenant-id"] = o[1]
			}
			items = append(items, map[string]any{"metadata": map[string]any{"name": slug, "labels": labels},
				"spec": map[string]any{"slug": slug, "owners": []any{map[string]any{"email": o[0], "role": "owner"}}}})
		}
		return json.Marshal(map[string]any{"items": items})
	case "resourcequota":
		if there && w.quota {
			return []byte("resourcequota/plan-quota\n"), nil
		}
	case "httproutes.gateway.networking.k8s.io":
		if there {
			return []byte(fmt.Sprintf(`{"items":[{"spec":{"hostnames":["console.%s.omani.homes","%s.%s.omani.homes"]}}]}`, w.orgSlug, w.appLabel, w.orgSlug)), nil
		}
		return []byte(`{"items":[]}`), nil
	case "namespace":
		if _, ok := w.others[args[2]]; ok {
			return []byte("namespace/" + args[2] + "\n"), nil
		}
		if there || (r.ID == "b" && w.nsStaysB && w.orgSlug != "") {
			return []byte("namespace/" + w.orgSlug + "\n"), nil
		}
	}
	return nil, nil
}

// onboardRun runs BSS-G01 against w with short waits, then the end of the run.
func onboardRun(t *testing.T, w *onboardWorld) *runner {
	t.Helper()
	o := onboarding{getenv: func(k string) string { return w.env[k] },
		mailbox:   w.open,
		kubectl:   w.kubectl,
		forward:   w.forward,
		transport: w,
		waits:     onboardWaits{mail: 60 * time.Millisecond, ready: 60 * time.Millisecond, price: 60 * time.Millisecond, gone: 60 * time.Millisecond, every: 5 * time.Millisecond},
		tag:       func() string { return "TAG1" }}
	console := api.New("https://console.sov.test", onboardSession)
	console.HTTP.Transport = w
	console.Renew = &api.Renewal{Mint: func(context.Context) (string, error) { return renewedSession, nil }}
	cc := &CheckContext{RunIn: RunInCloud, API: console, Regions: []kube.Region{{ID: "a"}, {ID: "b"}}}
	r := &runner{out: io.Discard, run: &Run{Mode: "run", Steps: []*Step{priceListD01()}}}
	m := &Manifest{Checks: []ManifestCheck{entry(onboardID, StateExpectedFail)}}
	r.runChecks(context.Background(), m, []Check{onboardingCheck{o: o}}, cc, true)
	r.runAtEnd(context.Background())
	return r
}

// onboardSteps is "<id> <status>" for every step of the check.
func onboardSteps(r *runner) []string {
	out := []string{}
	for _, s := range r.run.Steps {
		if s.Journey == onboardID {
			out = append(out, s.ID+" "+s.Status)
		}
	}
	return out
}

func onboardStep(r *runner, id string) *Step {
	for _, s := range r.run.Steps {
		if s.Journey == onboardID && s.ID == id {
			return s
		}
	}
	return nil
}

func TestOnboardingJourneyPasses(t *testing.T) {
	w := newOnboardWorld(t)
	r := onboardRun(t, w)
	if got := r.run.Checks[0]; got.Status != Pass {
		t.Fatalf("want PASS, got %s %q; steps %v", got.Status, got.Reason, onboardSteps(r))
	}
	want := "BSS-G01.1 PASS,BSS-G01.2 PASS,BSS-G01.3 PASS,BSS-G01.4 PASS,BSS-G01.5 PASS,BSS-G01.6 PASS,BSS-G01.7 PASS,BSS-G01.8 PASS,BSS-G01.9 PASS"
	if got := strings.Join(onboardSteps(r), ","); got != want {
		t.Errorf("steps:\n got %s\nwant %s", got, want)
	}
	if ev := onboardStep(r, "BSS-G01.8").Evidence; ev[onboardPriceKey] != "published" || ev["order_id"] != "o-1" || ev["price_source"] != "bss:OpenOva plans@2026-11-19" {
		t.Errorf("step 8 evidence: %v", ev)
	}
	if ev := onboardStep(r, "BSS-G01.6").Evidence; ev["region"] != "a" || ev["app_host"] != "ghost.g01-tag1.omani.homes" {
		t.Errorf("step 6 evidence: %v", ev)
	}
	if w.issued["credit_omr"] != float64(5) || w.issued["max_redemptions"] != float64(1) || w.issued["plan_tier"] != "s" {
		t.Errorf("voucher issued: %v", w.issued)
	}
	if fmt.Sprint(w.orgReq["apps"]) != "[a-gh]" || w.orgReq["package_sku"] != "plan.s" || w.orgReq["plan_id"] != "s" || w.orgReq["slug"] != "g01-tag1" || w.orgReq["parent_domain"] != "omani.homes" || w.orgReq["defer_launch"] != true {
		t.Errorf("organization request: %v", w.orgReq)
	}
	if w.provReq["order_id"] != "o-1" || w.provReq["subdomain"] != "g01-tag1" {
		t.Errorf("provisioning request: %v", w.provReq)
	}
	if len(w.mailed) != 1 || w.mailed[0] != "gate+tag1@mail.test" {
		t.Errorf("sign-in codes asked for %v, want one for gate+tag1@mail.test", w.mailed)
	}
	if strings.Join(w.opened, ",") != "imap.test:993||gate|pw" || len(w.forwards) != 0 || len(w.kubeCalls) != 0 {
		t.Errorf("the gate lane's mailbox: opened %v, forwards %v, Secret reads %v", w.opened, w.forwards, w.kubeCalls)
	}
	if !w.deleted || !w.platformDeleted || !w.revoked {
		t.Errorf("clean-up: deleted by the owner %t, by the platform %t, voucher revoked %t", w.deleted, w.platformDeleted, w.revoked)
	}
	if ev := onboardStep(r, "BSS-G01.9").Evidence; ev["platform_delete_http"] != http.StatusNoContent || fmt.Sprint(ev["left"]) != "[]" {
		t.Errorf("step 9 evidence: %v", ev)
	}
	for _, s := range w.seen {
		console := strings.HasPrefix(s, "console.sov.test ")
		if console != strings.HasSuffix(s, " session") {
			t.Errorf("request %q: the console session goes to the console and nowhere else", s)
		}
		if console && !strings.Contains(s, "/vouchers/") && s != "console.sov.test DELETE /api/v1/organizations/t-1 session" {
			t.Errorf("console request %q: the journey makes no console call but the voucher and the platform's delete", s)
		}
	}
}

// The storefront's delete ends the subscription and leaves the Organization,
// as on hw307: the clean-up passes only because the platform deletes it, and
// the region that serves no kind Organization holds none.
func TestOnboardingCleanUpAsksThePlatform(t *testing.T) {
	w := newOnboardWorld(t)
	r := onboardRun(t, w)
	if got := onboardStep(r, "BSS-G01.9"); got == nil || got.Status != Pass {
		t.Fatalf("step 9: %+v", got)
	}
	var calls []string
	for _, s := range w.seen {
		if strings.Contains(s, " DELETE ") {
			calls = append(calls, s)
		}
	}
	want := "marketplace.sov.test DELETE /api/tenant/orgs/t-1,console.sov.test DELETE /api/v1/organizations/t-1 session," +
		"console.sov.test DELETE /api/v1/org/billing/vouchers/revoke/VCH-ABCD2345 session"
	if strings.Join(calls, ",") != want {
		t.Errorf("deletes:\n got %s\nwant %s", strings.Join(calls, ","), want)
	}
}

// A run that lasts longer than its session: the console refuses the
// clean-up's calls, the session is renewed once and each call is sent again.
func TestOnboardingCleanUpRenewsAnExpiredSession(t *testing.T) {
	w := newOnboardWorld(t)
	w.expire = true
	r := onboardRun(t, w)
	if got := r.run.Checks[0]; got.Status != Pass {
		t.Fatalf("want PASS, got %s %q; steps %v", got.Status, got.Reason, onboardSteps(r))
	}
	if strings.Join(w.refused, ",") != "DELETE /api/v1/organizations/t-1" || !w.platformDeleted || !w.revoked {
		t.Errorf("refused %v, deleted by the platform %t, revoked %t: want the first console call refused, then both done", w.refused, w.platformDeleted, w.revoked)
	}
}

// What earlier runs left. On hw307 every run from 26 to 28 November 2026 left
// its Organization (the platform's delete answered 404, BSS-071); eight of
// them stayed and held the CPU that the vCluster of a new Organization needed,
// and check NET-G07 timed out at tenant_registered. The clean-up deletes each
// Organization an earlier run of the journey left, by its tenant id or,
// without one, by its slug, and waits until it is gone. It never deletes one
// whose owner is not the customer's address of the journey with its tag, nor
// one whose slug is not the journey's. Main sends no such delete.
func TestOnboardingCleanUpRemovesWhatEarlierRunsLeft(t *testing.T) {
	w := newOnboardWorld(t)
	w.others = map[string][2]string{
		"g01-old1": {"gate+old1@mail.test", "t-old1"},
		"g01-old2": {"Gate+OLD2@mail.test", ""},
		"g01-old3": {"someone+old3@mail.test", "t-old3"},
		"acme":     {"gate+acme@mail.test", "t-acme"},
	}
	r := onboardRun(t, w)
	s := onboardStep(r, "BSS-G01.9")
	if s == nil || s.Status != Pass {
		t.Fatalf("step 9: %+v", s)
	}
	var deletes []string
	for _, l := range w.seen {
		if strings.HasPrefix(l, "console.sov.test DELETE /api/v1/organizations/") {
			deletes = append(deletes, l)
		}
	}
	want := "console.sov.test DELETE /api/v1/organizations/t-1 session,console.sov.test DELETE /api/v1/organizations/t-old1 session," +
		"console.sov.test DELETE /api/v1/organizations/g01-old2 session"
	if got := strings.Join(deletes, ","); got != want {
		t.Errorf("the platform's deletes:\n got %s\nwant %s", got, want)
	}
	if got := fmt.Sprint(s.Evidence["earlier"], " ", s.Evidence["earlier_delete_http"], " ", s.Evidence["left"]); got != "[g01-old1 g01-old2] map[g01-old1:204 g01-old2:204] []" {
		t.Errorf("step 9 evidence: %s", got)
	}
	if _, kept := w.others["g01-old3"]; !kept || len(w.others) != 2 {
		t.Errorf("the Organizations left: %v, want g01-old3 and acme, which no run of the journey created", w.others)
	}
}

// A run that finds nothing left by an earlier run records that it looked.
func TestOnboardingCleanUpRecordsThatNothingWasLeft(t *testing.T) {
	r := onboardRun(t, newOnboardWorld(t))
	if ev := onboardStep(r, "BSS-G01.9").Evidence; fmt.Sprint(ev["earlier"]) != "[]" {
		t.Errorf("step 9 evidence: %v", ev)
	}
}

// mailApps is a catalog whose application with the fewest dependencies is the
// mail application, which serves on mail.<organization domain>.
const mailApps = `[{"id":"a-wp","slug":"wordpress","deployable":true,"dependencies":["mysql"]},{"id":"a-ml","slug":"stalwart-mail","deployable":true}]`

func TestOnboardingJourneyBuysTheMailApplication(t *testing.T) {
	const host = "mail.g01-tag1.omani.homes"
	for _, c := range []struct {
		name, label, signIn string
		status              int
		fail                string // "": the journey passes
	}{
		{"it answers at its own address", "mail", "", 200, ""},
		{"it sends a visitor to its sign-in page", "mail", "/login", 200, ""},
		{"its sign-in page fails", "mail", "/login", 503, "https://" + host + "/ answered 503"},
		{"it does not serve", "mail", "", 503, "https://" + host + "/ answered 503"},
		{"the gateway does not know it", "mail", "", 404, "https://" + host + "/ answered 404"},
		{"only another address is routed", "stalwart-mail", "", 200, "a: no HTTPRoute with a host mail.g01-tag1.*"},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newOnboardWorld(t)
			w.apps, w.appLabel, w.signIn, w.appStatus = mailApps, c.label, c.signIn, c.status
			r := onboardRun(t, w)
			got, step := r.run.Checks[0], onboardStep(r, "BSS-G01.6")
			if fmt.Sprint(w.orgReq["apps"]) != "[a-ml]" {
				t.Fatalf("bought %v, want the mail application", w.orgReq["apps"])
			}
			if c.fail == "" {
				if got.Status != Pass || step.Evidence["app_host"] != host {
					t.Errorf("want PASS at %s, got %s %q; step 6 evidence %v", host, got.Status, got.Reason, step.Evidence)
				}
				return
			}
			if got.Status != Fail || step.Status != Fail || !strings.Contains(got.Reason, c.fail) {
				t.Errorf("want step 6 to fail with %q, got %s %q", c.fail, got.Status, got.Reason)
			}
		})
	}
}

// The address the journey asks for the mail application is the one its
// Blueprint publishes: this test fails when the Blueprint moves it.
func TestAppHostLabelMirrorsTheMailBlueprint(t *testing.T) {
	raw, err := os.ReadFile("../../../../../platform/stalwart-tenant/blueprint.yaml")
	if err != nil {
		t.Fatal(err)
	}
	product, template, launch := "", "", ""
	for _, line := range strings.Split(string(raw), "\n") {
		key, val, _ := strings.Cut(strings.TrimPrefix(strings.TrimSpace(line), "- "), ":")
		val = strings.Trim(strings.TrimSpace(val), `"'`)
		switch {
		case key == "product":
			product = val
		case key == "hostnameTemplate":
			template = val
		case key == "launchDefault" && val == "true":
			launch = template
		}
	}
	if _, ok := appHostLabels[product]; !ok {
		t.Errorf("the mail Blueprint sells the product %q, which appHostLabels %v does not hold", product, appHostLabels)
	}
	if want := appHostPrefix(product, "org"); strings.Replace(launch, "{{.OrgDomain}}", "org.", 1) != want {
		t.Errorf("the mail Blueprint opens at %q, the journey asks a host that begins %q", launch, want)
	}
}

func TestOnboardingJourneyFails(t *testing.T) {
	for _, c := range []struct {
		name, step, fail string
		set              func(w *onboardWorld)
	}{
		{"a half-set mailbox of the gate lane", "BSS-G01.1", "BSS_GATE_MAILBOX_IMAP, BSS_GATE_MAILBOX_PASSWORD not set", func(w *onboardWorld) {
			delete(w.env, envMailboxIMAP)
			delete(w.env, envMailboxPhrase)
			w.secrets = map[string]string{"a": sovSecret("")}
		}},
		{"the storefront offers no domain", "BSS-G01.5", "GET /order-domains.json answered no domain", func(w *onboardWorld) { w.pool = `{"domains":[]}` }},
		{"another address than the one ordered", "BSS-G01.5", `ordered under "omani.homes" and the Organization was made under "omani.works"`, func(w *onboardWorld) { w.madeUnder = "omani.works" }},
		{"no mailbox", "BSS-G01.1", "no region (a, b) holds the Secret platform/stalwart-sovereign-conformance", func(w *onboardWorld) { w.env = map[string]string{} }},
		{"the Sovereign's Secret holds no password", "BSS-G01.1", "[b] the Secret platform/stalwart-sovereign-conformance holds no password", func(w *onboardWorld) {
			w.env, w.secrets = map[string]string{}, map[string]string{"b": sovSecret("password")}
		}},
		{"the Sovereign's Secret names a sub-address", "BSS-G01.1", "the key address of the Secret platform/stalwart-sovereign-conformance is not one plain address", func(w *onboardWorld) {
			w.env, w.secrets = map[string]string{}, map[string]string{"a": sovSecret("", "address", "conformance+x@sov.test")}
		}},
		{"the Sovereign's Secret names no port", "BSS-G01.1", "the key imap-port of the Secret platform/stalwart-sovereign-conformance is not a port", func(w *onboardWorld) {
			w.env, w.secrets = map[string]string{}, map[string]string{"a": sovSecret("", "imap-port", "imaps")}
		}},
		{"the port forward fails", "BSS-G01.4", "the sign-in code to conformance+tag1@sov.test: timed out after 60ms; last observed: [a] kubectl port-forward refused", func(w *onboardWorld) {
			w.env, w.secrets, w.forwardErr = map[string]string{}, map[string]string{"a": sovSecret("")}, errors.New("[a] kubectl port-forward refused")
		}},
		{"an address without {tag}", "BSS-G01.1", "holds {tag} once", func(w *onboardWorld) { w.env[envMailboxAddress] = "gate@mail.test" }},
		{"no priced plan", "BSS-G01.2", "billing/offer lists no plan package with a price", func(w *onboardWorld) {
			w.offer = `{"packages":[{"sku":"plan.free","price_month":"0.000"},{"sku":"addon.p","price_month":"0.900"}]}`
		}},
		{"a plan price that cannot be read", "BSS-G01.2", "package plan.s of GET https://marketplace.sov.test/api/billing/offer", func(w *onboardWorld) {
			w.offer = `{"packages":[{"sku":"plan.s","price_month":"2,490"}]}`
		}},
		{"no application", "BSS-G01.2", "lists no deployable application", func(w *onboardWorld) {
			w.apps = `[{"id":"a-cs","slug":"comingsoon","deployable":false}]`
		}},
		{"the voucher is refused", "BSS-G01.3", "HTTP 403", func(w *onboardWorld) { w.issueStatus = 403 }},
		{"no mail", "BSS-G01.4", "the sign-in code to gate+tag1@mail.test: timed out", func(w *onboardWorld) { w.mailCode = "" }},
		{"a wrong code", "BSS-G01.4", "POST /auth/verify: HTTP 401", func(w *onboardWorld) { w.mailCode = "654321" }},
		{"the customer is a sovereign-admin", "BSS-G01.4", `has the role "sovereign-admin"`, func(w *onboardWorld) { w.role = "sovereign-admin" }},
		{"the preview shows another credit", "BSS-G01.5", "a credit of 3 OMR, issued 5", func(w *onboardWorld) { w.previewCredit = 3 }},
		{"a card payment", "BSS-G01.5", "a card payment session", func(w *onboardWorld) {
			w.checkout = `{"session_url":"https://pay.test/x","order_id":"o-1"}`
		}},
		{"not paid from credit", "BSS-G01.5", "not paid from credit", func(w *onboardWorld) { w.checkout = `{"order_id":"o-1"}` }},
		{"the Organization is not Ready", "BSS-G01.6", `a: Organization Ready="False" R`, func(w *onboardWorld) { w.orgReady = "False" }},
		{"no plan-quota", "BSS-G01.6", "no ResourceQuota plan-quota in g01-tag1", func(w *onboardWorld) { w.quota = false }},
		{"the application does not serve", "BSS-G01.6", "https://ghost.g01-tag1.omani.homes/ answered 503", func(w *onboardWorld) { w.appStatus = 503 }},
		{"the customer holds the console session", "BSS-G01.7", "is the console session of the sovereign-admin", func(w *onboardWorld) { w.token = onboardSession }},
		{"the quote is priced from another list", "BSS-G01.8", "the storefront's quote of plan.s is 3000 baisa and the price book shows 2.490 for it", func(w *onboardWorld) {
			w.quote, w.quoteStatus = `{"amount_baisa":3000,"currency":"OMR"}`, 200
		}},
		{"the Organization stays", "BSS-G01.9", "the Organization g01-tag1 is not gone after 60ms: left Organization g01-tag1 in a, Namespace g01-tag1 in a " +
			"(the storefront's delete answered 2xx; DELETE /api/v1/organizations/t-1 answered 204)", func(w *onboardWorld) { w.keepOrg = true }},
		{"the platform does not know the Organization", "BSS-G01.9", "left Organization g01-tag1 in a, Namespace g01-tag1 in a " +
			"(the storefront's delete answered 2xx; DELETE /api/v1/organizations/t-1 answered 404)", func(w *onboardWorld) { w.platformStatus = 404 }},
		{"the platform's delete fails", "BSS-G01.9", "the platform's delete: DELETE /api/v1/organizations/t-1: HTTP 502", func(w *onboardWorld) { w.platformStatus = 502 }},
		{"the namespace stays in region b", "BSS-G01.9", "left Namespace g01-tag1 in b (", func(w *onboardWorld) { w.nsStaysB = true }},
		{"what an earlier run left stays", "BSS-G01.9", "the Organizations that earlier runs of the journey left are not gone after 60ms: " +
			"left Organization g01-old1 in a, Namespace g01-old1 in a, Namespace g01-old1 in b", func(w *onboardWorld) {
			w.others, w.otherStay = map[string][2]string{"g01-old1": {"gate+old1@mail.test", "t-old1"}}, true
		}},
		{"the platform refuses to delete what an earlier run left", "BSS-G01.9", "the platform's delete of g01-old1, left by an earlier run: " +
			"DELETE /api/v1/organizations/t-old1: HTTP 502", func(w *onboardWorld) {
			w.others, w.otherStatus = map[string][2]string{"g01-old1": {"gate+old1@mail.test", "t-old1"}}, 502
		}},
		{"the renewed session is refused too", "BSS-G01.9", "the platform's delete: DELETE /api/v1/organizations/t-1: HTTP 401 again with a renewed session", func(w *onboardWorld) {
			w.expire, w.platformStatus = true, 401
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newOnboardWorld(t)
			c.set(w)
			r := onboardRun(t, w)
			got := r.run.Checks[0]
			failed := []string{}
			for _, s := range r.run.Steps {
				if s.Status == Fail {
					failed = append(failed, s.ID)
				}
			}
			if got.Status != Fail || !strings.Contains(got.Reason, c.fail) || len(failed) != 1 || failed[0] != c.step {
				t.Errorf("want FAIL at %s with %q, got %s %q, failed steps %v", c.step, c.fail, got.Status, got.Reason, failed)
			}
		})
	}
}

func TestOnboardingJourneySendsNothingWithoutAMailbox(t *testing.T) {
	w := newOnboardWorld(t)
	w.env = map[string]string{}
	r := onboardRun(t, w)
	read := "get secret stalwart-sovereign-conformance -n platform --ignore-not-found -o json"
	if len(w.seen) != 0 || len(onboardSteps(r)) != 1 || len(w.forwards) != 0 || strings.Join(w.kubeCalls, ",") != "a "+read+",b "+read {
		t.Errorf("want one failed step, no request or forward, and the two reads of the Secret; got steps %v, requests %v, forwards %v, reads %v",
			onboardSteps(r), w.seen, w.forwards, w.kubeCalls)
	}
}

// With no BSS_GATE_MAILBOX_* the journey reads the Secret from the region that
// holds it, signs in a sub-address of its one address, and reads the code
// through a port forward of that region, the certificate checked against the
// server's name; the password is in no record.
func TestOnboardingJourneyReadsTheSovereignsMailbox(t *testing.T) {
	w := newOnboardWorld(t)
	w.env, w.secrets = map[string]string{}, map[string]string{"b": sovSecret("")}
	r := onboardRun(t, w)
	if got := r.run.Checks[0]; got.Status != Pass {
		t.Fatalf("want PASS, got %s %q; steps %v", got.Status, got.Reason, onboardSteps(r))
	}
	if strings.Join(w.mailed, ",") != "conformance+tag1@sov.test" || len(w.forwards) == 0 || w.stops != len(w.forwards) || len(w.opened) != len(w.forwards) {
		t.Errorf("codes asked for %v, forwards %v (%d ended), mailboxes opened %v", w.mailed, w.forwards, w.stops, w.opened)
	}
	for i := range w.forwards {
		if w.forwards[i] != "b platform bp-stalwart-sovereign-mail 993" || w.opened[i] != "127.0.0.1:40993|mail.sov.test|conformance|"+sovPhrase {
			t.Errorf("read %d: forward %q and mailbox %q, want the Service and port of the Secret in region b, the server's name and its login", i, w.forwards[i], w.opened[i])
		}
	}
	ev := onboardStep(r, "BSS-G01.1").Evidence
	all, _ := json.Marshal(r.run)
	if ev["mailbox"] != "sovereign" || ev["mailbox_region"] != "b" || ev["address"] != "conformance+tag1@sov.test" ||
		strings.Contains(string(all), sovPhrase) || strings.Contains(string(all), base64.StdEncoding.EncodeToString([]byte(sovPhrase))) {
		t.Errorf("step 1 evidence %v, or the record of the run holds the password", ev)
	}
}

func TestOnboardingPriceListNotSeen(t *testing.T) {
	w := newOnboardWorld(t)
	w.doc = `{"packages":[{"sku":"plan.m","price_month":"4.490"}]}`
	r := onboardRun(t, w)
	ev := onboardStep(r, "BSS-G01.8").Evidence
	if got := r.run.Checks[0]; got.Status != Pass || ev[onboardPriceKey] != "not-seen" {
		t.Errorf("want PASS with %s not-seen, got %s %q %v", onboardPriceKey, got.Status, got.Reason, ev[onboardPriceKey])
	}
}

func TestOnboardedOrgIsMemoised(t *testing.T) {
	w := newOnboardWorld(t)
	o := onboarding{getenv: func(k string) string { return w.env[k] }, mailbox: w.open,
		kubectl: w.kubectl, forward: w.forward, transport: w, waits: onboardWaits{mail: time.Second, ready: time.Second, every: time.Millisecond},
		tag: func() string { return "m1" }}
	console := api.New("https://console.sov.test", onboardSession)
	console.HTTP.Transport = w
	cc := &CheckContext{API: console, Regions: []kube.Region{{ID: "a"}}, Prior: []*Step{priceListD01()}}
	rec := &runner{out: io.Discard, run: &Run{}}
	first, ran, err := o.onboarded(context.Background(), cc, checkRecorder{r: rec, id: onboardID})
	if err != nil || !ran || first.OrgSlug != "g01-m1" || first.Token != "customer-token" {
		t.Fatalf("first call: %+v ran=%t %v", first, ran, err)
	}
	asked := len(w.seen)
	again, ran, err := o.onboarded(context.Background(), cc, checkRecorder{r: rec, id: "BSS-G04"})
	if err != nil || ran || again != first || len(w.seen) != asked {
		t.Errorf("second call: ran=%t err=%v, %d new requests, same result %t", ran, err, len(w.seen)-asked, again == first)
	}
	// A later check of the billing area calls onboardedOrg and gets the same.
	if later, err := onboardedOrg(context.Background(), cc, checkRecorder{r: rec, id: "BSS-G05"}); err != nil || later != first || len(w.seen) != asked {
		t.Errorf("onboardedOrg: err=%v, %d new requests, same result %t", err, len(w.seen)-asked, later == first)
	}
	// Another run journeys again, and a failed journey is stored as failed.
	w.env = map[string]string{}
	cc2 := &CheckContext{API: console, Regions: []kube.Region{{ID: "a"}}, Prior: []*Step{priceListD01()}}
	_, _, err1 := o.onboarded(context.Background(), cc2, checkRecorder{r: rec, id: onboardID})
	_, ran, err2 := o.onboarded(context.Background(), cc2, checkRecorder{r: rec, id: "BSS-G04"})
	if err1 == nil || ran || err2 == nil || err2.Error() != err1.Error() {
		t.Errorf("a failed journey: %v then ran=%t %v", err1, ran, err2)
	}
	atEnd = nil
}

func TestAtEndRunsInReverseAndFailsItsCheck(t *testing.T) {
	r := &runner{out: io.Discard, run: &Run{Checks: []CheckResult{{ID: "X-G01", Status: Pass}, {ID: "X-G02", Status: Pass}}}}
	order := []string{}
	AtEnd("X-G01", func(_ context.Context, rec StepRecorder) {
		order = append(order, "first")
		rec.Step("X-G01.9", "clean", func(Evidence) error { return fmt.Errorf("left behind") })
	})
	AtEnd("X-G02", func(_ context.Context, rec StepRecorder) {
		order = append(order, "second")
		rec.Step("X-G02.9", "clean", func(Evidence) error { return nil })
	})
	r.runAtEnd(context.Background())
	if strings.Join(order, ",") != "second,first" || len(atEnd) != 0 {
		t.Errorf("order %v, %d hooks left", order, len(atEnd))
	}
	if c := r.run.Checks; c[0].Status != Fail || c[0].Reason != "left behind" || c[1].Status != Pass {
		t.Errorf("checks after the hooks: %+v", c)
	}
}

func TestOnboardingCheckIsRegistered(t *testing.T) {
	found := false
	for _, c := range RegisteredChecks() {
		found = found || c.ID() == onboardID
	}
	if !found {
		t.Errorf("%s is not registered", onboardID)
	}
}
