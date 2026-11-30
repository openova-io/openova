package modelkeys

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite/fake"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

const testFQDN = "t1.example.org"

var (
	admin   = &auth.Claims{Email: "admin@example.test", Tier: "admin"}
	keyRE   = regexp.MustCompile(`^ovk_[A-Z2-7]{40}$`)
	testRep = gitwrite.Repo{Owner: "openova", Name: "sovereign-regions", Branch: "main"}
)

// TestNewKey: ovk_ and the base32 of 25 bytes, 40 characters without padding.
func TestNewKey(t *testing.T) {
	for _, c := range []struct {
		in   byte
		want string
	}{{0x00, "ovk_" + strings.Repeat("A", 40)}, {0xff, "ovk_" + strings.Repeat("7", 40)}} {
		got, err := NewKey(bytes.NewReader(bytes.Repeat([]byte{c.in}, 25)))
		if err != nil || got != c.want {
			t.Errorf("NewKey of 25 bytes %#x = %q, %v; want %q", c.in, got, err, c.want)
		}
	}
	if _, err := NewKey(bytes.NewReader(make([]byte, 24))); err == nil {
		t.Error("NewKey of 24 bytes made a key")
	}
	seen := map[string]bool{}
	for i := 0; i < 50; i++ {
		k, err := RandomKey()
		if err != nil || !keyRE.MatchString(k) || seen[k] {
			t.Fatalf("RandomKey %q, %v (seen before: %v)", k, err, seen[k])
		}
		seen[k] = true
	}
}

// TestHash is sha256: and the hex of the SHA-256 of the key's bytes (FIPS 180-2 vector of "abc").
func TestHash(t *testing.T) {
	if got := Hash("abc"); got != "sha256:ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad" {
		t.Errorf("Hash(abc) = %s", got)
	}
}

func TestNamesAndPaths(t *testing.T) {
	for name, want := range map[string]bool{"cortex": true, "a": true, "a-1": true, strings.Repeat("a", 40): true,
		"": false, "-a": false, "a-": false, "A": false, "a_b": false, "a.b": false, strings.Repeat("a", 41): false} {
		if ValidName(name) != want {
			t.Errorf("ValidName(%q) = %v", name, !want)
		}
	}
	for org, want := range map[string]bool{"acme": true, "gate-a1": true, strings.Repeat("a", 63): true,
		"": false, "Acme": false, "a/b": false, "..": false, strings.Repeat("a", 64): false} {
		if ValidOrganization(org) != want {
			t.Errorf("ValidOrganization(%q) = %v", org, !want)
		}
	}
	if got := SecretPath("acme", "cortex"); got != "acme/shared/model-key-cortex/e1" {
		t.Errorf("SecretPath %s", got)
	}
	if got := RegistryPath(testFQDN, "acme"); got != "clusters/t1.example.org/intent/model-keys/acme.yaml" {
		t.Errorf("RegistryPath %s", got)
	}
}

// TestRegistryDocument: the entry is the gateway's shape, keyHash then metadata; the
// ConfigMap carries the selector label in model-gateway; a serialised registry parses back.
func TestRegistryDocument(t *testing.T) {
	v := EntryValue(Entry{KeyHash: "sha256:00", Metadata: Metadata{Organization: "acme", Name: "cortex", ID: "01JSPIKE00000000000000AIP0"}})
	if v != `{"keyHash":"sha256:00","metadata":{"organization":"acme","name":"cortex","id":"01JSPIKE00000000000000AIP0"}}` {
		t.Errorf("EntryValue %s", v)
	}
	b, err := intent.Serialize(Registry("acme", map[string]string{"cortex": v, "other": "{}"}))
	if err != nil {
		t.Fatal(err)
	}
	want := "apiVersion: v1\ndata:\n  cortex: '" + v + "'\n  other: '{}'\nkind: ConfigMap\nmetadata:\n  labels:\n    agentgateway.dev/apikey: \"true\"\n  name: model-keys-acme\n  namespace: model-gateway\n"
	if string(b) != want {
		t.Errorf("registry file\n%s\nwant\n%s", b, want)
	}
	got, err := ParseRegistry("acme", b)
	if err != nil || len(got) != 2 || got["cortex"] != v || got["other"] != "{}" {
		t.Errorf("ParseRegistry %v, %v", got, err)
	}
	for name, doc := range map[string]string{
		"another Organization's": strings.Replace(want, "model-keys-acme", "model-keys-other", 1),
		"another namespace":      strings.Replace(want, "namespace: model-gateway", "namespace: acme", 1),
		"not a ConfigMap":        strings.Replace(want, "kind: ConfigMap", "kind: Secret", 1),
		"a value not a string":   strings.Replace(want, "other: '{}'", "other: 1", 1),
		"not YAML":               "a: [",
		"no data":                strings.Replace(want, "data:\n  cortex: '"+v+"'\n  other: '{}'\n", "", 1),
		"data not a map":         strings.Replace(want, "data:\n  cortex: '"+v+"'\n  other: '{}'\n", "data: [cortex]\n", 1),
		"data null":              strings.Replace(want, "data:\n  cortex: '"+v+"'\n  other: '{}'\n", "data:\n", 1),
	} {
		if _, err := ParseRegistry("acme", []byte(doc)); err == nil {
			t.Errorf("ParseRegistry accepted %s file", name)
		}
	}
}

// vault is an in-memory Vault that records each call.
type vault struct {
	mu        sync.Mutex
	values    map[string]map[string]string
	calls     []string
	createErr error
	deleteErr error
}

func (v *vault) Store(_ context.Context, path string, data map[string]string) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.calls = append(v.calls, "create "+path)
	if v.createErr != nil {
		return v.createErr
	}
	if _, ok := v.values[path]; ok {
		return ErrExists
	}
	v.values[path] = data
	return nil
}

func (v *vault) Erase(_ context.Context, path string) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.calls = append(v.calls, "delete "+path)
	if v.deleteErr != nil {
		return v.deleteErr
	}
	delete(v.values, path)
	return nil
}

func (v *vault) log() string {
	v.mu.Lock()
	defer v.mu.Unlock()
	return strings.Join(v.calls, "|")
}

// cache is an informer cache that holds nothing and sends no event: Submit waits its SyncWait.
type cache struct{}

func (cache) Get(string, string, string, string) *unstructured.Unstructured { return nil }

func (cache) Watch(string, string) (<-chan intent.CacheEvent, func()) {
	ch := make(chan intent.CacheEvent)
	var once sync.Once
	return ch, func() { once.Do(func() { close(ch) }) }
}

// movingWriter moves the registry file once, right after the route's first read of it, as a
// concurrent request would.
type movingWriter struct {
	*fake.Writer
	once sync.Once
	path string
}

func (m *movingWriter) Read(ctx context.Context, s gitwrite.Scope, r gitwrite.Repo, path string) ([]byte, string, error) {
	b, sha, err := m.Writer.Read(ctx, s, r, path)
	m.once.Do(func() {
		m.Put(r, m.path, []byte(strings.Replace(string(b)+"\n", "data:", "data:\n  moved: '{}'", 1)))
	})
	return b, sha, err
}

type harness struct {
	route *Route
	git   *fake.Writer
	vault *vault
	log   *bytes.Buffer
	srv   http.Handler
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	git := fake.New()
	t.Cleanup(git.Close)
	h := &harness{git: git, vault: &vault{values: map[string]map[string]string{}}, log: &bytes.Buffer{}}
	deps := intent.Deps{Git: git, Cache: cache{}, ClusterID: "c1", FQDN: testFQDN, SyncWait: time.Millisecond}
	h.route = &Route{Log: slog.New(slog.NewTextHandler(h.log, nil)), Intent: func() (intent.Deps, error) { return deps, nil },
		Vault: h.vault, Repo: testRep, NewKey: RandomKey}
	r := chi.NewRouter()
	r.Post("/api/v1/organizations/{id}/model-keys", h.route.Create)
	r.Delete("/api/v1/organizations/{id}/model-keys/{name}", h.route.Delete)
	h.srv = r
	return h
}

func (h *harness) do(method, path string, claims *auth.Claims, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if claims != nil {
		req = req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, claims))
	}
	rec := httptest.NewRecorder()
	h.srv.ServeHTTP(rec, req)
	return rec
}

func (h *harness) registry(t *testing.T, org string) (map[string]string, map[string]any, bool) {
	t.Helper()
	b, _, err := h.git.Read(context.Background(), gitwrite.FleetIntent(testFQDN), testRep, RegistryPath(testFQDN, org))
	if errors.Is(err, gitwrite.ErrNotFound) {
		return nil, nil, false
	}
	if err != nil {
		t.Fatal(err)
	}
	entries, err := ParseRegistry(org, b)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := yaml.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	meta, _ := doc["metadata"].(map[string]any)
	return entries, meta, true
}

func errorCode(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var e struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &e)
	return e.Error
}

// TestCreate: 202 with the change, the id, the name and the OpenBao path; the plaintext is
// created once at that path and is in no answer and no log line; the registry file holds the
// key's hash with its metadata, the selector label and the change identifier of the answer, in
// one commit of the admin with the Organization as a trailer.
func TestCreate(t *testing.T) {
	h := newHarness(t)
	rec := h.do(http.MethodPost, "/api/v1/organizations/acme/model-keys", admin, `{"name":"cortex"}`)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("answered %d %s", rec.Code, rec.Body)
	}
	var out struct{ ChangeID, Commit, ID, Name, SecretPath string }
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.ChangeID) != 26 || out.Commit == "" || len(out.ID) != 26 || out.ID == out.ChangeID || out.Name != "cortex" ||
		out.SecretPath != "mounted/data/acme/shared/model-key-cortex/e1" {
		t.Fatalf("answer %s", rec.Body)
	}
	if got := h.vault.log(); got != "create acme/shared/model-key-cortex/e1" {
		t.Fatalf("OpenBao calls %s", got)
	}
	stored := h.vault.values["acme/shared/model-key-cortex/e1"]
	key := stored["key"]
	if len(stored) != 1 || !keyRE.MatchString(key) {
		t.Fatalf("stored %v", stored)
	}
	if strings.Contains(rec.Body.String(), key) || strings.Contains(h.log.String(), key) || strings.Contains(rec.Body.String(), "ovk_") {
		t.Fatal("the plaintext reached the answer or the log")
	}
	entries, meta, ok := h.registry(t, "acme")
	if !ok {
		t.Fatal("no registry file")
	}
	want := `{"keyHash":"` + Hash(key) + `","metadata":{"organization":"acme","name":"cortex","id":"` + out.ID + `"}}`
	if len(entries) != 1 || entries["cortex"] != want {
		t.Fatalf("registry %v, want cortex: %s", entries, want)
	}
	labels, _ := meta["labels"].(map[string]any)
	annotations, _ := meta["annotations"].(map[string]any)
	if labels[RegistryLabel] != "true" || labels[intent.ManagedByLabel] != intent.ManagedByValue || annotations[intent.ChangeIDAnnotation] != out.ChangeID {
		t.Fatalf("labels %v, annotations %v", labels, annotations)
	}
	commits := h.git.Commits()
	if len(commits) != 1 || commits[0].SHA != out.Commit || commits[0].Author.Email != admin.Email ||
		!strings.HasPrefix(commits[0].Message, "Add model key cortex\n") || !strings.Contains(commits[0].Message, "Organization: acme") ||
		len(commits[0].Paths) != 1 || commits[0].Paths[0] != RegistryPath(testFQDN, "acme") {
		t.Fatalf("commits %+v", commits)
	}
	// A second key of the same Organization joins the same file; the first entry is kept.
	if rec := h.do(http.MethodPost, "/api/v1/organizations/acme/model-keys", admin, `{"name":"search"}`); rec.Code != http.StatusAccepted {
		t.Fatalf("second key answered %d %s", rec.Code, rec.Body)
	}
	if entries, _, _ := h.registry(t, "acme"); len(entries) != 2 || entries["cortex"] != want || entries["search"] == "" {
		t.Fatalf("registry after the second key %v", entries)
	}
}

// TestCreateRefusals: each refusal answers its code and neither writes OpenBao nor commits.
func TestCreateRefusals(t *testing.T) {
	for _, c := range []struct {
		name, path, body, code string
		claims                 *auth.Claims
		status                 int
	}{
		{"not a sovereign-admin", "acme", `{"name":"cortex"}`, "forbidden", &auth.Claims{Email: "u@example.test", Tier: "viewer"}, http.StatusForbidden},
		{"no session", "acme", `{"name":"cortex"}`, "forbidden", nil, http.StatusForbidden},
		{"an Organization that is not a slug", "Acme", `{"name":"cortex"}`, "invalid-request", admin, http.StatusUnprocessableEntity},
		{"a name that is not a key name", "acme", `{"name":"Cortex"}`, "invalid-request", admin, http.StatusUnprocessableEntity},
		{"no name", "acme", `{}`, "invalid-request", admin, http.StatusUnprocessableEntity},
		{"an unknown field", "acme", `{"name":"cortex","key":"ovk_x"}`, "bad-body", admin, http.StatusBadRequest},
		{"no JSON", "acme", `name=cortex`, "bad-body", admin, http.StatusBadRequest},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t)
			rec := h.do(http.MethodPost, "/api/v1/organizations/"+c.path+"/model-keys", c.claims, c.body)
			if rec.Code != c.status || errorCode(t, rec) != c.code {
				t.Fatalf("answered %d %s, want %d %s", rec.Code, rec.Body, c.status, c.code)
			}
			if h.vault.log() != "" || len(h.git.Commits()) != 0 {
				t.Fatalf("OpenBao %q, commits %d", h.vault.log(), len(h.git.Commits()))
			}
		})
	}
}

// TestCreateConflicts: a name with an entry, a path that holds a value, and a registry that
// moved between the read and the commit are each a 409; the last one deletes the path it created.
func TestCreateConflicts(t *testing.T) {
	h := newHarness(t)
	if rec := h.do(http.MethodPost, "/api/v1/organizations/acme/model-keys", admin, `{"name":"cortex"}`); rec.Code != http.StatusAccepted {
		t.Fatal(rec.Body)
	}
	calls := h.vault.log()
	if rec := h.do(http.MethodPost, "/api/v1/organizations/acme/model-keys", admin, `{"name":"cortex"}`); rec.Code != http.StatusConflict || errorCode(t, rec) != "model-key-exists" {
		t.Fatalf("a taken name answered %d %s", rec.Code, rec.Body)
	}
	if h.vault.log() != calls || len(h.git.Commits()) != 1 {
		t.Fatalf("a taken name reached OpenBao (%s) or committed", h.vault.log())
	}

	h = newHarness(t)
	h.vault.values["acme/shared/model-key-cortex/e1"] = map[string]string{"key": "left"}
	if rec := h.do(http.MethodPost, "/api/v1/organizations/acme/model-keys", admin, `{"name":"cortex"}`); rec.Code != http.StatusConflict || errorCode(t, rec) != "secret-path-exists" {
		t.Fatalf("a held path answered %d %s", rec.Code, rec.Body)
	}
	if h.vault.values["acme/shared/model-key-cortex/e1"]["key"] != "left" || len(h.git.Commits()) != 0 {
		t.Fatal("a held path was overwritten or committed")
	}

	h = newHarness(t)
	h.git.Put(testRep, RegistryPath(testFQDN, "acme"), []byte("apiVersion: v1\ndata:\n  other: '{}'\nkind: ConfigMap\nmetadata:\n  name: model-keys-acme\n  namespace: model-gateway\n"))
	mw := &movingWriter{Writer: h.git, path: RegistryPath(testFQDN, "acme")}
	deps := intent.Deps{Git: mw, Cache: cache{}, ClusterID: "c1", FQDN: testFQDN, SyncWait: time.Millisecond}
	h.route.Intent = func() (intent.Deps, error) { return deps, nil }
	if rec := h.do(http.MethodPost, "/api/v1/organizations/acme/model-keys", admin, `{"name":"cortex"}`); rec.Code != http.StatusConflict || errorCode(t, rec) != "conflict" {
		t.Fatalf("a moved registry answered %d %s", rec.Code, rec.Body)
	}
	if got := h.vault.log(); got != "create acme/shared/model-key-cortex/e1|delete acme/shared/model-key-cortex/e1" || len(h.vault.values) != 0 {
		t.Fatalf("OpenBao after the conflict: %s, %v", got, h.vault.values)
	}
	if len(h.git.Commits()) != 0 {
		t.Fatal("a moved registry was committed over")
	}
}

// TestCreateUnavailable: no intent dependencies, and an OpenBao that fails, are 503 without a commit.
func TestCreateUnavailable(t *testing.T) {
	h := newHarness(t)
	h.route.Intent = func() (intent.Deps, error) {
		return intent.Deps{}, errors.New("intent: the informer cache is not started")
	}
	if rec := h.do(http.MethodPost, "/api/v1/organizations/acme/model-keys", admin, `{"name":"cortex"}`); rec.Code != http.StatusServiceUnavailable || errorCode(t, rec) != "intent-not-configured" {
		t.Fatalf("no deps answered %d %s", rec.Code, rec.Body)
	}
	h = newHarness(t)
	h.vault.createErr = ErrNotConfigured
	if rec := h.do(http.MethodPost, "/api/v1/organizations/acme/model-keys", admin, `{"name":"cortex"}`); rec.Code != http.StatusServiceUnavailable || errorCode(t, rec) != "openbao-not-configured" {
		t.Fatalf("no OpenBao answered %d %s", rec.Code, rec.Body)
	}
	h.vault.createErr = errors.New("openbao: status 500")
	if rec := h.do(http.MethodPost, "/api/v1/organizations/acme/model-keys", admin, `{"name":"cortex"}`); rec.Code != http.StatusServiceUnavailable || errorCode(t, rec) != "openbao-unavailable" {
		t.Fatalf("a failing OpenBao answered %d %s", rec.Code, rec.Body)
	}
	if len(h.git.Commits()) != 0 {
		t.Fatal("committed without the plaintext in OpenBao")
	}
}

// TestDelete: the entry leaves the registry in one commit and then the OpenBao path is deleted;
// the last entry deletes the file; a name without an entry clears its path and answers 404.
func TestDelete(t *testing.T) {
	h := newHarness(t)
	for _, n := range []string{"cortex", "search"} {
		if rec := h.do(http.MethodPost, "/api/v1/organizations/acme/model-keys", admin, `{"name":"`+n+`"}`); rec.Code != http.StatusAccepted {
			t.Fatal(rec.Body)
		}
	}
	before, _, _ := h.registry(t, "acme")
	rec := h.do(http.MethodDelete, "/api/v1/organizations/acme/model-keys/cortex", admin, "")
	var out struct{ ChangeID, Commit, Name string }
	if err := json.Unmarshal(rec.Body.Bytes(), &out); rec.Code != http.StatusAccepted || err != nil || len(out.ChangeID) != 26 || out.Name != "cortex" {
		t.Fatalf("answered %d %s", rec.Code, rec.Body)
	}
	if entries, meta, _ := h.registry(t, "acme"); len(entries) != 1 || entries["search"] != before["search"] ||
		meta["annotations"].(map[string]any)[intent.ChangeIDAnnotation] != out.ChangeID {
		t.Fatalf("registry after the delete %v", entries)
	}
	if _, held := h.vault.values["acme/shared/model-key-cortex/e1"]; held || len(h.vault.values) != 1 {
		t.Fatalf("OpenBao after the delete %v", h.vault.values)
	}
	commits := h.git.Commits()
	if len(commits) != 3 || commits[2].SHA != out.Commit || !strings.HasPrefix(commits[2].Message, "Remove model key cortex\n") {
		t.Fatalf("commits %+v", commits)
	}
	if rec := h.do(http.MethodDelete, "/api/v1/organizations/acme/model-keys/search", admin, ""); rec.Code != http.StatusAccepted {
		t.Fatalf("the last key answered %d %s", rec.Code, rec.Body)
	}
	if _, _, ok := h.registry(t, "acme"); ok || len(h.vault.values) != 0 {
		t.Fatalf("the last delete left the file (%v) or a value (%v)", ok, h.vault.values)
	}
	h.vault.values["acme/shared/model-key-lost/e1"] = map[string]string{"key": "left"}
	n := len(h.git.Commits())
	if rec := h.do(http.MethodDelete, "/api/v1/organizations/acme/model-keys/lost", admin, ""); rec.Code != http.StatusNotFound || errorCode(t, rec) != "model-key-not-found" {
		t.Fatalf("a name without an entry answered %d %s", rec.Code, rec.Body)
	}
	if len(h.vault.values) != 0 || len(h.git.Commits()) != n {
		t.Fatalf("a name without an entry left %v or committed", h.vault.values)
	}
	if rec := h.do(http.MethodDelete, "/api/v1/organizations/acme/model-keys/search", &auth.Claims{Tier: "developer"}, ""); rec.Code != http.StatusForbidden {
		t.Fatalf("a developer answered %d", rec.Code)
	}
}

// TestDeleteOpenBaoFails: the entry is removed and the answer is 503 naming the change.
func TestDeleteOpenBaoFails(t *testing.T) {
	h := newHarness(t)
	if rec := h.do(http.MethodPost, "/api/v1/organizations/acme/model-keys", admin, `{"name":"cortex"}`); rec.Code != http.StatusAccepted {
		t.Fatal(rec.Body)
	}
	h.vault.deleteErr = errors.New("openbao: status 500")
	rec := h.do(http.MethodDelete, "/api/v1/organizations/acme/model-keys/cortex", admin, "")
	if rec.Code != http.StatusServiceUnavailable || errorCode(t, rec) != "openbao-unavailable" || !strings.Contains(rec.Body.String(), "removed by change ") {
		t.Fatalf("answered %d %s", rec.Code, rec.Body)
	}
	if _, _, ok := h.registry(t, "acme"); ok {
		t.Fatal("the entry was kept")
	}
}

// TestDeleteRefusals: a registry that moved between the read and the commit is 409 conflict and
// keeps both the entry and the OpenBao value; no intent dependencies are 503 intent-not-configured
// before any read; an OpenBao that fails on a name with no entry is 503 without a commit.
func TestDeleteRefusals(t *testing.T) {
	h := newHarness(t)
	if rec := h.do(http.MethodPost, "/api/v1/organizations/acme/model-keys", admin, `{"name":"cortex"}`); rec.Code != http.StatusAccepted {
		t.Fatal(rec.Body)
	}
	calls := h.vault.log()
	mw := &movingWriter{Writer: h.git, path: RegistryPath(testFQDN, "acme")}
	deps := intent.Deps{Git: mw, Cache: cache{}, ClusterID: "c1", FQDN: testFQDN, SyncWait: time.Millisecond}
	h.route.Intent = func() (intent.Deps, error) { return deps, nil }
	if rec := h.do(http.MethodDelete, "/api/v1/organizations/acme/model-keys/cortex", admin, ""); rec.Code != http.StatusConflict || errorCode(t, rec) != "conflict" {
		t.Fatalf("a moved registry answered %d %s", rec.Code, rec.Body)
	}
	if entries, _, _ := h.registry(t, "acme"); entries["cortex"] == "" || entries["moved"] != "{}" {
		t.Fatalf("the registry after the conflict %v, want cortex and moved", entries)
	}
	if h.vault.log() != calls || len(h.vault.values) != 1 || len(h.git.Commits()) != 1 {
		t.Fatalf("a moved registry reached OpenBao (%s, %v) or committed (%d)", h.vault.log(), h.vault.values, len(h.git.Commits()))
	}

	h = newHarness(t)
	h.route.Intent = func() (intent.Deps, error) {
		return intent.Deps{}, errors.New("intent: the informer cache is not started")
	}
	if rec := h.do(http.MethodDelete, "/api/v1/organizations/acme/model-keys/cortex", admin, ""); rec.Code != http.StatusServiceUnavailable || errorCode(t, rec) != "intent-not-configured" {
		t.Fatalf("no deps answered %d %s", rec.Code, rec.Body)
	}
	if h.vault.log() != "" || len(h.git.Commits()) != 0 {
		t.Fatalf("no deps reached OpenBao (%s) or committed", h.vault.log())
	}

	for _, c := range []struct {
		err  error
		code string
	}{{errors.New("openbao: status 500"), "openbao-unavailable"}, {ErrNotConfigured, "openbao-not-configured"}} {
		h = newHarness(t)
		h.vault.values["acme/shared/model-key-lost/e1"] = map[string]string{"key": "left"}
		h.vault.deleteErr = c.err
		if rec := h.do(http.MethodDelete, "/api/v1/organizations/acme/model-keys/lost", admin, ""); rec.Code != http.StatusServiceUnavailable || errorCode(t, rec) != c.code {
			t.Fatalf("%v on a name without an entry answered %d %s, want 503 %s", c.err, rec.Code, rec.Body, c.code)
		}
		if h.vault.log() != "delete acme/shared/model-key-lost/e1" || len(h.git.Commits()) != 0 {
			t.Fatalf("OpenBao calls %s, commits %d", h.vault.log(), len(h.git.Commits()))
		}
	}
}

// TestRegistryInvalidWritesNothing: a registry file whose entries cannot be read (no data map, or
// a data that is not a map) is 500 registry-invalid for a Create and a Delete; OpenBao is not
// called, nothing is committed and the file is left as it was, so no key of the Organization is lost.
func TestRegistryInvalidWritesNothing(t *testing.T) {
	head := "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  labels:\n    agentgateway.dev/apikey: \"true\"\n  name: model-keys-acme\n  namespace: model-gateway\n"
	for name, doc := range map[string]string{"no data": head, "data not a map": head + "data: [other]\n"} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			path := RegistryPath(testFQDN, "acme")
			h.git.Put(testRep, path, []byte(doc))
			h.vault.values["acme/shared/model-key-other/e1"] = map[string]string{"key": "kept"}
			for _, rec := range []*httptest.ResponseRecorder{
				h.do(http.MethodPost, "/api/v1/organizations/acme/model-keys", admin, `{"name":"cortex"}`),
				h.do(http.MethodDelete, "/api/v1/organizations/acme/model-keys/other", admin, ""),
			} {
				if rec.Code != http.StatusInternalServerError || errorCode(t, rec) != "registry-invalid" {
					t.Fatalf("answered %d %s, want 500 registry-invalid", rec.Code, rec.Body)
				}
			}
			b, _, err := h.git.Read(context.Background(), gitwrite.FleetIntent(testFQDN), testRep, path)
			if err != nil || string(b) != doc {
				t.Fatalf("the registry file is now %q (%v), want it unchanged", b, err)
			}
			if h.vault.log() != "" || len(h.vault.values) != 1 || len(h.git.Commits()) != 0 {
				t.Fatalf("OpenBao calls %q, values %v, commits %d", h.vault.log(), h.vault.values, len(h.git.Commits()))
			}
		})
	}
}

// bao is OpenBao: the Kubernetes login and mounted/ of kv version 2.
type bao struct {
	mu       sync.Mutex
	requests []string
	values   map[string]string
	code     int // when not 0, every call below mounted/ answers it
}

func (b *bao) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b.mu.Lock()
	defer b.mu.Unlock()
	body, _ := io.ReadAll(r.Body)
	b.requests = append(b.requests, r.Method+" "+r.URL.Path+" "+string(body))
	if r.URL.Path == "/v1/auth/kubernetes/login" {
		_, _ = io.WriteString(w, `{"auth":{"client_token":"bao-token","lease_duration":900}}`)
		return
	}
	if r.Header.Get("X-Vault-Token") != "bao-token" {
		http.Error(w, `{"errors":["permission denied"]}`, http.StatusForbidden)
		return
	}
	if b.code != 0 {
		http.Error(w, `{"errors":["internal error"]}`, b.code)
		return
	}
	switch p := strings.TrimPrefix(r.URL.Path, "/v1/mounted/"); {
	case r.Method == http.MethodPost && strings.HasPrefix(p, "data/"):
		if _, ok := b.values[p[5:]]; ok {
			http.Error(w, `{"errors":["check-and-set parameter did not match the current version"]}`, http.StatusBadRequest)
			return
		}
		b.values[p[5:]] = string(body)
		_, _ = io.WriteString(w, `{"data":{"version":1}}`)
	case r.Method == http.MethodDelete && strings.HasPrefix(p, "metadata/"):
		delete(b.values, p[9:])
		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, "unexpected", http.StatusTeapot)
	}
}

// TestBao: a login as the producer role with the projected token, then a write with
// check-and-set 0 (ErrExists the second time) and a delete of the metadata; any other answer
// is an error, and an empty address is ErrNotConfigured.
func TestBao(t *testing.T) {
	b := &bao{values: map[string]string{}}
	srv := httptest.NewServer(b)
	t.Cleanup(srv.Close)
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("sa-jwt\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	v := NewBao(srv.URL + "/")
	v.TokenFile, v.HTTP = token, srv.Client()
	ctx := context.Background()
	if err := v.Store(ctx, "acme/shared/model-key-cortex/e1", map[string]string{"key": "ovk_X"}); err != nil {
		t.Fatal(err)
	}
	if err := v.Store(ctx, "acme/shared/model-key-cortex/e1", map[string]string{"key": "ovk_Y"}); !errors.Is(err, ErrExists) {
		t.Fatalf("a second create: %v", err)
	}
	if err := v.Erase(ctx, "acme/shared/model-key-cortex/e1"); err != nil {
		t.Fatal(err)
	}
	want := strings.Join([]string{
		`POST /v1/auth/kubernetes/login {"jwt":"sa-jwt","role":"producer-catalyst-api"}`,
		`POST /v1/mounted/data/acme/shared/model-key-cortex/e1 {"data":{"key":"ovk_X"},"options":{"cas":0}}`,
		`POST /v1/auth/kubernetes/login {"jwt":"sa-jwt","role":"producer-catalyst-api"}`,
		`POST /v1/mounted/data/acme/shared/model-key-cortex/e1 {"data":{"key":"ovk_Y"},"options":{"cas":0}}`,
		`POST /v1/auth/kubernetes/login {"jwt":"sa-jwt","role":"producer-catalyst-api"}`,
		`DELETE /v1/mounted/metadata/acme/shared/model-key-cortex/e1 `,
	}, "\n")
	if got := strings.Join(b.requests, "\n"); got != want {
		t.Fatalf("requests\n%s\nwant\n%s", got, want)
	}
	if len(b.values) != 0 {
		t.Fatalf("left %v", b.values)
	}
	b.code = http.StatusInternalServerError
	if err := v.Store(ctx, "acme/shared/model-key-a/e1", map[string]string{"key": "k"}); err == nil || errors.Is(err, ErrExists) {
		t.Fatalf("a 500 on the write: %v", err)
	}
	if err := v.Erase(ctx, "acme/shared/model-key-a/e1"); err == nil {
		t.Fatal("a 500 on the delete is not an error")
	}
	b.code = http.StatusNotFound
	if err := v.Erase(ctx, "acme/shared/model-key-a/e1"); err != nil {
		t.Fatalf("a 404 on the delete: %v", err)
	}
	if err := NewBao("").Store(ctx, "p", nil); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("no address: %v", err)
	}
}
