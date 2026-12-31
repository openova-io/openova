package intake

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/services/notification/internal/quota"
)

const (
	welcome = `{"defaultLanguage":"en","values":{"name":{"type":"string","pattern":"[a-zA-Z ]{1,60}"}},` +
		`"texts":{"en":{"subject":"Welcome to {{caller}}","text":"Hello {{name}}"}}}`
	typePath = "/v1/notice-types/welcome"
)

func (f *fixture) register(t *testing.T, token string) {
	t.Helper()
	if got := call(t, f.deps, http.MethodPut, typePath, token, welcome); got.status != http.StatusNoContent {
		t.Fatalf("registration: %d %s", got.status, got.body)
	}
}

func welcomeNotice(change func(map[string]any)) string {
	b := map[string]any{"notice": "welcome", "to": map[string]any{"mail": "owner@example.org"}, "language": "en",
		"values": map[string]any{"name": "Ann"}}
	if change != nil {
		change(b)
	}
	out, _ := json.Marshal(b)
	return string(out)
}

func TestProductSendsOnlyTypesItRegistered(t *testing.T) {
	f := newFixture(t)
	before := f.post(t, "product-a", f.key(t), welcomeNotice(nil))
	if before.status != http.StatusUnprocessableEntity || before.problem.Error != "unknown-notice" {
		t.Errorf("before the registration: %d %s", before.status, before.problem.Error)
	}
	f.register(t, "product-a")
	if got := f.post(t, "product-a", f.key(t), welcomeNotice(nil)); got.status != http.StatusAccepted {
		t.Fatalf("its own type: %d %s", got.status, got.body)
	}
	// Another service account of the same Organization, a child Sovereign, and
	// a notice of the platform for the product itself.
	for token, body := range map[string]string{"product-b": welcomeNotice(nil), "child-a": welcomeNotice(nil), "product-a": f.body(nil)} {
		if got := f.post(t, token, f.key(t), body); got.status != http.StatusUnprocessableEntity || got.problem.Error != "unknown-notice" {
			t.Errorf("%s: %d %s", token, got.status, got.problem.Error)
		}
	}
	if n := f.notices(t); n != 1 {
		t.Errorf("%d notices stored, want 1", n)
	}
	var callerID, name string
	if err := f.db.QueryRow(`SELECT caller_id, caller_name FROM notices`).Scan(&callerID, &name); err != nil || callerID != "organization/acme/product-a" {
		t.Errorf("stored for %s, %v", callerID, err)
	}
}

func TestRequestNamesNoOrganization(t *testing.T) {
	f := newFixture(t)
	f.register(t, "product-a")
	for _, field := range []string{"organization", "caller", "from", "subject", "text"} {
		got := f.post(t, "product-a", f.key(t), welcomeNotice(func(b map[string]any) { b[field] = "other" }))
		if got.status/100 != 4 {
			t.Errorf("a request with %s: %d", field, got.status)
		}
	}
	got := f.post(t, "product-a", f.key(t), welcomeNotice(func(b map[string]any) { b["values"] = map[string]any{"name": "https://example.com"} }))
	if got.status != http.StatusUnprocessableEntity || strings.Contains(got.body, "example.com") {
		t.Errorf("a wrong value: %d %s", got.status, got.body)
	}
}

func TestProductQuotaExceeded(t *testing.T) {
	f := newFixture(t)
	f.register(t, "product-a")
	f.quota.answer = quota.Decision{RetryAfter: 1}
	got := f.post(t, "product-a", f.key(t), welcomeNotice(nil))
	if got.status != http.StatusTooManyRequests || got.problem.Error != "quota-exceeded" || got.header.Get("Retry-After") == "" {
		t.Errorf("%d %s, Retry-After %q", got.status, got.problem.Error, got.header.Get("Retry-After"))
	}
	if ask := f.quota.asks[len(f.quota.asks)-1]; ask.CallerID != "organization/acme/product-a" {
		t.Errorf("the quota of %s was asked", ask.CallerID)
	}
}

func TestNoticeTypesOfTheCaller(t *testing.T) {
	f := newFixture(t)
	f.register(t, "product-a")
	list := func(token string) []noticeType {
		t.Helper()
		got := call(t, f.deps, http.MethodGet, "/v1/notice-types", token, "")
		var answer noticeTypes
		if err := json.Unmarshal([]byte(got.body), &answer); err != nil || got.status != http.StatusOK {
			t.Fatalf("%s: %d %s", token, got.status, got.body)
		}
		return answer.Types
	}
	own := list("product-a")
	if len(own) != 1 || own[0].Name != "welcome" || strings.Join(own[0].Channels, ",") != "mail" || own[0].Values["name"].Type != "string" {
		t.Errorf("own types: %+v", own)
	}
	if other := list("product-b"); len(other) != 0 {
		t.Errorf("another service account reads %+v", other)
	}
	found := false
	for _, n := range list("child-a") {
		found = found || n.Name == "sign-in-code" && n.Credential && len(n.Values) == 2
	}
	if !found {
		t.Error("a Sovereign does not read the platform's types")
	}
	if got := call(t, f.deps, http.MethodGet, "/v1/notice-types", "", ""); got.status != http.StatusUnauthorized {
		t.Errorf("without a token: %d", got.status)
	}
}

func TestRegistrationIsRefused(t *testing.T) {
	f := newFixture(t)
	for name, tc := range map[string]struct {
		method, path, token, body string
		status                    int
		problem                   string
	}{
		"a Sovereign":            {http.MethodPut, typePath, "child-a", welcome, 403, "forbidden"},
		"a Sovereign's name":     {http.MethodPut, "/v1/caller", "child-a", `{"displayName":"x"}`, 403, "forbidden"},
		"nobody":                 {http.MethodPut, typePath, "", welcome, 401, "unauthenticated"},
		"an unknown field":       {http.MethodPut, typePath, "product-a", `{"organization":"other"}`, 422, "invalid-registration"},
		"a platform's type":      {http.MethodPut, "/v1/notice-types/sign-in-code", "product-a", welcome, 422, "invalid-registration"},
		"two documents":          {http.MethodPut, typePath, "product-a", welcome + welcome, 422, "invalid-registration"},
		"a name with a sender":   {http.MethodPut, "/v1/caller", "product-a", `{"displayName":"a <b@example.org>"}`, 422, "invalid-registration"},
		"a type that is not his": {http.MethodDelete, typePath, "product-a", "", 404, "not-found"},
	} {
		got := call(t, f.deps, tc.method, tc.path, tc.token, tc.body)
		if got.status != tc.status || got.problem.Error != tc.problem {
			t.Errorf("%s: %d %s, want %d %s", name, got.status, got.problem.Error, tc.status, tc.problem)
		}
		if strings.Contains(got.body, "example.org") {
			t.Errorf("%s: the answer repeats the value", name)
		}
	}
	for i := range 50 {
		path := "/v1/notice-types/t" + strings.Repeat("a", i)
		if got := call(t, f.deps, http.MethodPut, path, "product-a", welcome); got.status != http.StatusNoContent {
			t.Fatalf("type %d: %d %s", i, got.status, got.body)
		}
	}
	if got := call(t, f.deps, http.MethodPut, typePath, "product-a", welcome); got.status != http.StatusConflict || got.problem.Error != "too-many-registrations" {
		t.Errorf("one more: %d %s", got.status, got.problem.Error)
	}
}

func TestRenameAndRemove(t *testing.T) {
	f := newFixture(t)
	f.register(t, "product-a")
	if got := call(t, f.deps, http.MethodPut, "/v1/caller", "product-a", `{"displayName":"Acme Shop"}`); got.status != http.StatusNoContent {
		t.Fatalf("rename: %d %s", got.status, got.body)
	}
	if got := f.post(t, "product-a", f.key(t), welcomeNotice(nil)); got.status != http.StatusAccepted {
		t.Fatalf("%d %s", got.status, got.body)
	}
	var name string
	if err := f.db.QueryRow(`SELECT caller_name FROM notices`).Scan(&name); err != nil || name != "Acme Shop" {
		t.Errorf("the recipient reads %q, %v", name, err)
	}
	if got := call(t, f.deps, http.MethodDelete, typePath, "product-a", ""); got.status != http.StatusNoContent {
		t.Fatalf("remove: %d %s", got.status, got.body)
	}
	if got := f.post(t, "product-a", f.key(t), welcomeNotice(nil)); got.problem.Error != "unknown-notice" {
		t.Errorf("a removed type: %d %s", got.status, got.problem.Error)
	}
}

func TestQuotaAnswer(t *testing.T) {
	f := newFixture(t)
	got := call(t, f.deps, http.MethodGet, "/v1/quota", "product-a", "")
	var answer quotaAnswer
	if err := json.Unmarshal([]byte(got.body), &answer); err != nil || got.status != http.StatusOK {
		t.Fatalf("%d %s", got.status, got.body)
	}
	if answer.Caller != "organization/acme/product-a" || len(answer.Buckets) != 2 {
		t.Fatalf("%+v", answer)
	}
	for _, b := range answer.Buckets {
		want := bucket{Channel: "mail", Class: "notice", Limit: 60, Remaining: 60 - len(answer.Caller), RefillSeconds: b.RefillSeconds}
		if b.Class == "credential" {
			want.Class, want.Limit, want.Remaining = "credential", 3, 1
		}
		if b != want || b.RefillSeconds <= 0 {
			t.Errorf("%+v, want %+v", b, want)
		}
	}
	if got := call(t, f.deps, http.MethodGet, "/v1/quota", "", ""); got.status != http.StatusUnauthorized {
		t.Errorf("without a token: %d", got.status)
	}
}
