package ownerkey

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/openova-io/openova/core/controllers/pkg/cloudkey"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/audit"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/cutoverreconcile"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/openbao"
)

// Marks that must never leave the route. They are no keys.
const (
	markID     = "not-a-key-own-id"
	markSecret = "not-a-key-own-secret" //nolint:gosec // G101: a made-up value
	bootID     = "not-a-key-boot-id"
	bootSecret = "not-a-key-boot-secret" //nolint:gosec // G101: a made-up value
)

const goodBody = `{"credentials":{"access_key":"` + markID + `","secret_key":"` + markSecret + `"}}`

type stored struct {
	mount, path string
	data        map[string]any
}

type fakeStore struct {
	writes []stored
	held   map[string]any // what UpdateKVv2 reads
	err    error
	fail   string // the one path whose writes fail
}

func (f *fakeStore) UpdateKVv2(ctx context.Context, mount, path string, change func(map[string]any) (map[string]any, error)) error {
	data, err := change(f.held)
	if err != nil || data == nil {
		return err
	}
	return f.PutKVv2(ctx, mount, path, data)
}

func (f *fakeStore) PutKVv2(_ context.Context, mount, path string, data map[string]any) error {
	if f.err != nil {
		return f.err
	}
	if f.fail != "" && f.fail == path {
		return errors.New("sealed")
	}
	f.writes = append(f.writes, stored{mount, path, data})
	return nil
}

type rig struct {
	status  map[string]string
	statErr error
	boot    map[string][]byte
	bootErr error
	store   *fakeStore
	noStore bool
	fires   int
	fireErr error
	job     *fakeJob
	pages   Pages
	cloud   Cloud
	cloudNo error
	events  []audit.Event
	log     bytes.Buffer
	route   *Route
	now     time.Time
}

func newRig() *rig {
	r := &rig{
		status: map[string]string{
			"currentStep": pivotStep, "failedStep": pivotStep,
			cutoverreconcile.OwnerWaitStepKey: pivotStep,
			cutoverreconcile.OwnerWaitKey:     `{"reason":"own-key-required","step":"ownership-pivot","provider":"aws","detail":"d","checkedAt":"2026-12-25T08:00:00Z"}`,
			RequestKey:                        `{"provider":"aws","fields":["access_key","secret_key"]}`,
			bootstrapSecretKeysKey:            `{"access_key":"id","secret_key":"sec"}`,
		},
		boot:  map[string][]byte{"id": []byte(bootID + "\n"), "sec": []byte(bootSecret)},
		store: &fakeStore{},
		job:   &fakeJob{},
		cloud: Cloud{Provider: "aws", Fields: []string{"access_key", "secret_key"}},
		now:   time.Date(2026, 12, 25, 8, 0, 0, 0, time.UTC),
	}
	r.route = New(slog.New(slog.NewTextHandler(&r.log, &slog.HandlerOptions{Level: slog.LevelDebug})), Deps{
		Status:    func(context.Context) (map[string]string, error) { return r.status, r.statErr },
		Bootstrap: func(context.Context) (map[string][]byte, error) { return r.boot, r.bootErr },
		Store: func() Store {
			if r.noStore {
				return nil
			}
			return r.store
		},
		Fire:        func(context.Context) error { r.fires++; return r.fireErr },
		Replacement: r.job,
		Cloud:       func(context.Context) (Cloud, error) { return r.cloud, r.cloudNo },
		Pages:       func(context.Context, string) Pages { return r.pages },
		Audit:       func(_ context.Context, ev audit.Event) { r.events = append(r.events, ev) },
	})
	r.route.now = func() time.Time { return r.now }
	return r
}

var owner = &auth.Claims{Email: "owner@example.test", Tier: "owner"}

func (r *rig) put(claims *auth.Claims, contentType, body string) *httptest.ResponseRecorder {
	return r.call(r.route.Put, http.MethodPut, claims, contentType, body)
}

func (r *rig) call(do http.HandlerFunc, method string, claims *auth.Claims, contentType, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "/api/v1/sovereign/cloud-key", strings.NewReader(body))
	req.Header.Set("Content-Type", contentType)
	if claims != nil {
		req = req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, claims))
	}
	w := httptest.NewRecorder()
	do(w, req)
	return w
}

// noKey asserts that no value of a key is in the answer, the log or an event.
func (r *rig) noKey(t *testing.T, w *httptest.ResponseRecorder) {
	t.Helper()
	events, err := json.Marshal(r.events)
	if err != nil {
		t.Fatal(err)
	}
	for where, text := range map[string]string{"answer": w.Body.String() + fmt.Sprint(w.Header()), "log": r.log.String(), "event": string(events)} {
		if strings.Contains(text, "not-a-key") {
			t.Errorf("the %s holds a value of a key: %s", where, text)
		}
	}
}

// listedFirst is what is written before a key that something else uses.
func listedFirst() stored {
	return stored{"secret", sharedList, map[string]any{"fingerprints": []string{ownPrint()}}}
}

const (
	sharedList = "catalyst/cloud/aws/sovereign-shared"
	nextKey    = "catalyst/cloud/aws/sovereign-next"
)

// ownPrint is the fingerprint of the key of goodBody.
func ownPrint() string {
	return cloudkey.Fingerprint("aws", map[string]string{"access_key": markID, "secret_key": markSecret})
}

func TestTheKeyIsStoredAndTheChainStarts(t *testing.T) {
	r := newRig()
	w := r.put(owner, "application/json; charset=utf-8", `{"credentials":{"access_key":" `+markID+`\n","secret_key":"`+markSecret+`"}}`)
	if w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != `{"result":"stored"}` {
		t.Fatalf("answer %d %s", w.Code, w.Body)
	}
	want := []stored{listedFirst(), {"secret", "catalyst/cloud/aws/sovereign", map[string]any{
		"credentials": map[string]string{"access_key": markID, "secret_key": markSecret},
		"mode":        "supplied", "origin": "owner", "shared": true, "storedAt": "2026-12-25T08:00:00Z", "fingerprint": ownPrint(),
	}}}
	if !reflect.DeepEqual(r.store.writes, want) {
		t.Errorf("stored %+v, want %+v", r.store.writes, want)
	}
	if r.fires != 1 {
		t.Errorf("the engine was started %d times, want 1", r.fires)
	}
	if len(r.events) != 1 || r.events[0].Result != "ok" || r.events[0].Actor != owner.Email {
		t.Errorf("audit events %+v, want one with result ok", r.events)
	}
	if w.Header().Get("Cache-Control") != "no-store" {
		t.Error("the answer may be cached")
	}
	r.noKey(t, w)
}

func TestAStartThatFailsDoesNotLoseTheKey(t *testing.T) {
	r := newRig()
	r.fireErr = errors.New("engine")
	if w := r.put(owner, "application/json", goodBody); w.Code != http.StatusOK || len(r.store.writes) != 2 || !strings.Contains(w.Body.String(), "stored-not-started") {
		t.Fatalf("answer %d %s, writes %d", w.Code, w.Body, len(r.store.writes))
	}
}

// withPlace lets the bootstrap key and the request name a project as well.
func withPlace(r *rig) {
	r.status[RequestKey] = `{"provider":"aws","fields":["access_key","project_id","secret_key"]}`
	r.status[bootstrapSecretKeysKey] = `{"access_key":"id","project_id":"project","secret_key":"sec"}`
	r.boot["project"] = []byte("p-1")
}

// TestAnotherKeyOfTheSameProject: the project says where a key works, not
// which key it is.
func TestAnotherKeyOfTheSameProject(t *testing.T) {
	r := newRig()
	withPlace(r)
	w := r.put(owner, "application/json", `{"credentials":{"access_key":"`+markID+`","project_id":"p-1","secret_key":"`+markSecret+`"}}`)
	if w.Code != http.StatusOK || len(r.store.writes) != 2 {
		t.Fatalf("answer %d %s, writes %d", w.Code, w.Body, len(r.store.writes))
	}
	r.noKey(t, w)
}

func TestRefusals(t *testing.T) {
	js := "application/json"
	for _, tc := range []struct {
		name   string
		change func(*rig)
		claims *auth.Claims
		ct     string
		body   string
		status int
		code   string
	}{
		{"no session", nil, nil, js, goodBody, 401, "unauthenticated"},
		{"a session without an e-mail", nil, &auth.Claims{Tier: "owner"}, js, goodBody, 401, "unauthenticated"},
		{"an administrator", nil, &auth.Claims{Email: "a@example.test", Tier: "admin"}, js, goodBody, 403, "owner-only"},
		{"a session without a tier", nil, &auth.Claims{Email: "a@example.test"}, js, goodBody, 403, "owner-only"},
		{"no store", func(r *rig) { r.noStore = true }, owner, js, goodBody, 503, "store-unavailable"},
		{"no status", func(r *rig) { r.statErr = errors.New("x") }, owner, js, goodBody, 503, "status-unavailable"},
		{"not asked for", func(r *rig) { delete(r.status, RequestKey); r.status["failedStep"] = "" }, owner, js, goodBody, 409, "not-requested"},
		{"another step failed", func(r *rig) { delete(r.status, RequestKey); r.status["failedStep"] = "gitea-mirror" }, owner, js, goodBody, 409, "not-requested"},
		{"a provider that is a path", func(r *rig) {
			r.status[RequestKey], r.cloud.Provider = `{"provider":"../aws","fields":["a"]}`, "../aws"
		}, owner, js, goodBody, 503, "cloud-unavailable"},
		{"the pivot works with the key", func(r *rig) {
			r.status["failedStep"], r.status[cutoverreconcile.OwnerWaitKey] = "", ""
		}, owner, js, goodBody, 409, "key-in-use"},
		{"another content type", nil, owner, "text/plain", goodBody, 400, "invalid-body"},
		{"not JSON", nil, owner, js, markSecret, 400, "invalid-body"},
		{"a value of another type", nil, owner, js, `{"credentials":{"access_key":"` + markID + `","secret_key":7}}`, 400, "invalid-body"},
		{"a field missing", nil, owner, js, `{"credentials":{"access_key":"` + markID + `"}}`, 400, "invalid-body"},
		{"a field more", nil, owner, js, `{"credentials":{"access_key":"` + markID + `","secret_key":"` + markSecret + `","x":"y"}}`, 400, "invalid-body"},
		{"another field", nil, owner, js, `{"credentials":{"access_key":"` + markID + `","x":"` + markSecret + `"}}`, 400, "invalid-body"},
		{"an empty field", nil, owner, js, `{"credentials":{"access_key":"` + markID + `","secret_key":"  "}}`, 400, "invalid-body"},
		{"a line break inside", nil, owner, js, `{"credentials":{"access_key":"` + markID + `","secret_key":"a\nb"}}`, 400, "invalid-body"},
		{"an unknown member", nil, owner, js, `{"provider":"x",` + goodBody[1:], 400, "invalid-body"},
		{"text after the body", nil, owner, js, goodBody + goodBody, 400, "invalid-body"},
		{"a body over the limit", nil, owner, js, goodBody + strings.Repeat(" ", maxBody), 400, "invalid-body"},
		{"the key of the bring-up", nil, owner, js, `{"credentials":{"access_key":"` + bootID + `","secret_key":"` + bootSecret + `\n"}}`, 422, "bootstrap-key"},
		{"the key of the bring-up under another project", withPlace, owner, js, `{"credentials":{"access_key":"` + bootID + `","project_id":"p-2","secret_key":"` + bootSecret + `"}}`, 422, "bootstrap-key"},
		{"the id of the bring-up with another secret", nil, owner, js, `{"credentials":{"access_key":"` + bootID + `","secret_key":"` + markSecret + `"}}`, 422, "bootstrap-key"},
		{"another id with the secret of the bring-up", nil, owner, js, `{"credentials":{"access_key":"` + markID + `","secret_key":"` + bootSecret + `"}}`, 422, "bootstrap-key"},
		{"a record that names only the project", func(r *rig) {
			withPlace(r)
			r.status[RequestKey] = `{"provider":"aws","fields":["access_key","secret_key"]}`
			r.status[bootstrapSecretKeysKey] = `{"project_id":"project"}`
		}, owner, js, goodBody, 503, "cannot-compare"},
		{"an owner of one Organization", nil, &auth.Claims{Email: "a@example.test", Tier: "owner", Org: "acme"}, js, goodBody, 403, "owner-only"},
		{"no record to compare with", func(r *rig) { delete(r.status, bootstrapSecretKeysKey) }, owner, js, goodBody, 503, "cannot-compare"},
		{"the bootstrap Secret unreadable", func(r *rig) { r.bootErr = errors.New("x") }, owner, js, goodBody, 503, "cannot-compare"},
		{"the bootstrap Secret without a field", func(r *rig) { delete(r.boot, "sec") }, owner, js, goodBody, 503, "cannot-compare"},
		{"the store refuses and quotes the body", func(r *rig) { r.store.err = errors.New("bad: " + goodBody) }, owner, js, goodBody, 502, "store-failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig()
			if tc.change != nil {
				tc.change(r)
			}
			w := r.put(tc.claims, tc.ct, tc.body)
			var got map[string]string
			if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if w.Code != tc.status || got["error"] != tc.code || got["detail"] == "" {
				t.Errorf("answer %d %v, want %d %s", w.Code, got, tc.status, tc.code)
			}
			if len(r.store.writes) != 0 || r.fires != 0 {
				t.Errorf("a refused key was stored (%d) or started the engine (%d)", len(r.store.writes), r.fires)
			}
			if len(r.events) != 1 || r.events[0].Result == "ok" {
				t.Errorf("audit events %+v, want one refusal", r.events)
			}
			r.noKey(t, w)
		})
	}
}

func TestTheRateLimit(t *testing.T) {
	r := newRig()
	for i := range perMinute {
		if w := r.put(owner, "application/json", "{}"); w.Code != http.StatusBadRequest {
			t.Fatalf("try %d: %d", i, w.Code)
		}
	}
	if w := r.put(owner, "application/json", goodBody); w.Code != http.StatusTooManyRequests || len(r.store.writes) != 0 {
		t.Fatalf("the try over the limit: %d, writes %d", w.Code, len(r.store.writes))
	}
	r.now = r.now.Add(time.Minute)
	if w := r.put(owner, "application/json", goodBody); w.Code != http.StatusOK {
		t.Fatalf("a minute later: %d %s", w.Code, w.Body)
	}
}

// TestAReplacementAfterAnotherError: the pivot failed for another reason while
// the request is open, so the owner may still replace the key.
func TestAReplacementAfterAnotherError(t *testing.T) {
	r := newRig()
	r.status[cutoverreconcile.OwnerWaitKey], r.status[cutoverreconcile.OwnerWaitStepKey] = "", ""
	if w := r.put(owner, "application/json", goodBody); w.Code != http.StatusOK {
		t.Fatalf("answer %d %s", w.Code, w.Body)
	}
}

func TestViewOf(t *testing.T) {
	base := func() map[string]string { return newRig().status }
	for name, tc := range map[string]struct {
		change        func(map[string]string)
		wait, request bool
	}{
		"waiting":                   {func(map[string]string) {}, true, true},
		"a run that looks again":    {func(m map[string]string) { m["failedStep"], m[cutoverreconcile.OwnerWaitStepKey] = "", "" }, true, true},
		"another step failed":       {func(m map[string]string) { m["failedStep"] = "egress-block-test" }, false, true},
		"the step failed otherwise": {func(m map[string]string) { m[cutoverreconcile.OwnerWaitStepKey] = "" }, false, true},
		"complete":                  {func(m map[string]string) { m["cutoverComplete"] = "true" }, false, false},
		"records that do not parse": {func(m map[string]string) { m[cutoverreconcile.OwnerWaitKey], m[RequestKey] = "{", "{" }, false, false},
		"a request without a field": {func(m map[string]string) { m[RequestKey] = `{"provider":"aws"}` }, true, false},
	} {
		m := base()
		m[BootstrapDeadAtKey] = "2026-12-25T09:00:00Z"
		tc.change(m)
		v := ViewOf(m)
		if (v.OwnerWait != nil) != tc.wait || (v.OwnerKeyRequest != nil) != tc.request || v.BootstrapKeyDeadAt == "" {
			t.Errorf("%s: %+v, want wait %v, request %v", name, v, tc.wait, tc.request)
		}
	}
}

// TestDepsOf: a missing store is nil, the bootstrap Secret is read by its name,
// and the engine starts only after the status was read.
func TestDepsOf(t *testing.T) {
	var calls []string
	readErr := error(nil)
	client := fake.NewSimpleClientset(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "flux-system", Name: "cloud-credentials"}, Data: map[string][]byte{"id": []byte("x")},
	})
	d := DepsOf(func() cutoverreconcile.Ops {
		return cutoverreconcile.Ops{
			Read: func(context.Context) (map[string]string, error) { calls = append(calls, "read"); return nil, readErr },
			Fire: func(context.Context) (bool, error) { calls = append(calls, "fire"); return false, nil },
		}
	}, func() (kubernetes.Interface, error) { return client, nil }, nil, func() *openbao.Client { return nil }, func() *audit.Bus { return nil })
	ctx := context.Background()
	if d.Store() != nil {
		t.Error("a store that is not wired is not nil")
	}
	d.Audit(ctx, audit.Event{})
	if data, err := d.Bootstrap(ctx); err != nil || string(data["id"]) != "x" {
		t.Errorf("bootstrap Secret: %v, %v", data, err)
	}
	if err := d.Fire(ctx); err != nil || !reflect.DeepEqual(calls, []string{"read", "fire"}) {
		t.Errorf("start: %v, %v", calls, err)
	}
	calls, readErr = nil, errors.New("x")
	if err := d.Fire(ctx); err == nil || len(calls) != 1 {
		t.Errorf("start without a status: %v, %v", calls, err)
	}
}

// The mark of an owed pivot asks for another run only until the release has
// ended well; a request for a key does so after it too.
func TestPivotOwed(t *testing.T) {
	const released = "step.parent-release.result"
	for _, c := range []struct {
		name, step string
		status     map[string]string
		want       bool
	}{
		{"marked", pivotStep, map[string]string{PivotOwedKey: "true"}, true},
		{"marked, and the release failed", pivotStep, map[string]string{PivotOwedKey: "true", released: "failed"}, true},
		{"marked, and the release ended well", pivotStep, map[string]string{PivotOwedKey: "true", released: "success"}, false},
		{"a key is asked for after the release", pivotStep, map[string]string{RequestKey: "{}", released: "success"}, true},
		{"not marked", pivotStep, map[string]string{}, false},
		{"another step", "parent-release", map[string]string{PivotOwedKey: "true"}, false},
	} {
		if got := PivotOwed(c.status, c.step); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}
