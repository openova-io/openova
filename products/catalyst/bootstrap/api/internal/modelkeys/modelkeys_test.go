package modelkeys

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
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
	b, err := intent.Serialize(Registry("acme", "", map[string]string{"cortex": v, "other": "{}"}))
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
	// metaCode and metaBody answer a GET of metadata/ (a metaCode of 0 is a 200).
	metaCode int
	metaBody string
	// destroyCode answers a POST of destroy/ (0 is a 204 that drops the value).
	destroyCode int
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
	case r.Method == http.MethodGet && strings.HasPrefix(p, "metadata/"):
		if b.metaCode != 0 {
			w.WriteHeader(b.metaCode)
		}
		_, _ = io.WriteString(w, b.metaBody)
	case r.Method == http.MethodPost && strings.HasPrefix(p, "destroy/"):
		if b.destroyCode != 0 {
			w.WriteHeader(b.destroyCode)
			_, _ = io.WriteString(w, `{"errors":["destroy answer"]}`)
			return
		}
		delete(b.values, p[8:])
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

// TestBaoRole: a Bao with a Role logs in with that role, not the producer's.
func TestBaoRole(t *testing.T) {
	b := &bao{values: map[string]string{"machine-ops/sa/mr-acme/enrol-vm-1/e1": "x"}}
	srv := httptest.NewServer(b)
	t.Cleanup(srv.Close)
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("sa-jwt\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	v := &Bao{Addr: srv.URL, Role: "machine-controller", TokenFile: token, HTTP: srv.Client()}
	if err := v.Destroy(context.Background(), "machine-ops/sa/mr-acme/enrol-vm-1/e1", 1); err != nil {
		t.Fatal(err)
	}
	want := "POST /v1/auth/kubernetes/login {\"jwt\":\"sa-jwt\",\"role\":\"machine-controller\"}\nPOST /v1/mounted/destroy/machine-ops/sa/mr-acme/enrol-vm-1/e1 {\"versions\":[1]}"
	if got := strings.Join(b.requests, "\n"); got != want || len(b.values) != 0 {
		t.Fatalf("requests\n%s\nwant\n%s\nleft %v", got, want, b.values)
	}
}

// TestBaoVersions: Current reads the metadata of a path, and only a 404 with an
// empty errors list is an absent path; Write sends its check-and-set version, and
// only a 400 that names the check-and-set is ErrExists;
// Destroy names the one version it destroys, and only a 200 or a 204 is done.
func TestBaoVersions(t *testing.T) {
	b := &bao{values: map[string]string{}}
	srv := httptest.NewServer(b)
	t.Cleanup(srv.Close)
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("sa-jwt\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	v := &Bao{Addr: srv.URL, Role: "machine-controller", TokenFile: token, HTTP: srv.Client()}
	ctx := context.Background()
	const path = "machine-ops/sa/mr-acme/enrol-vm-1/e1"
	held := func(cur int, deleted string, destroyed bool) string {
		return fmt.Sprintf(`{"data":{"current_version":%d,"versions":{"1":{"deletion_time":"","destroyed":true},"2":{"deletion_time":%q,"destroyed":%t}}}}`, cur, deleted, destroyed)
	}
	for _, c := range []struct {
		name    string
		code    int
		body    string
		version int64
		holds   bool
		fails   string
	}{
		{name: "absent", code: http.StatusNotFound, body: `{"errors":[]}`},
		{name: "a missing mount", code: http.StatusNotFound, body: `{"errors":["no handler for route \"mounted/metadata/x\""]}`, fails: "status 404"},
		{name: "a 404 without errors", code: http.StatusNotFound, body: `{}`, fails: "status 404"},
		{name: "a 404 of another shape", code: http.StatusNotFound, body: `not found`, fails: "status 404"},
		{name: "held", body: held(2, "", false), version: 2, holds: true},
		{name: "deleted", body: held(2, "2026-12-17T00:00:00Z", false), version: 2},
		{name: "destroyed", body: held(2, "", true), version: 2},
		{name: "no version", body: `{"data":{"current_version":0,"versions":{}}}`},
		{name: "the current version not listed", body: held(3, "", false), fails: "the current version 3 is not among its versions"},
		{name: "an answer that does not decode", body: `{"data":`, fails: "does not decode"},
		{name: "a 500", code: http.StatusInternalServerError, body: `{"errors":["internal error"]}`, fails: "status 500"},
		{name: "a 403", code: http.StatusForbidden, body: `{"errors":[]}`, fails: "status 403"},
	} {
		t.Run(c.name, func(t *testing.T) {
			b.mu.Lock()
			b.metaCode, b.metaBody = c.code, c.body
			b.mu.Unlock()
			version, holds, err := v.Current(ctx, path)
			if c.fails != "" {
				if err == nil || !strings.Contains(err.Error(), c.fails) {
					t.Fatalf("error %v, want %q", err, c.fails)
				}
				if version != 0 || holds {
					t.Fatalf("an error answered version %d, holds %t", version, holds)
				}
				return
			}
			if err != nil || version != c.version || holds != c.holds {
				t.Fatalf("version %d, holds %t, error %v; want %d, %t", version, holds, err, c.version, c.holds)
			}
		})
	}
	b.requests = nil
	if err := v.Write(ctx, path, 3, map[string]string{"password": "p"}); err != nil {
		t.Fatal(err)
	}
	if err := v.Write(ctx, path, 4, map[string]string{"password": "q"}); !errors.Is(err, ErrExists) {
		t.Fatalf("a check-and-set refusal: %v", err)
	}
	if err := v.Destroy(ctx, path, 4); err != nil {
		t.Fatal(err)
	}
	want := strings.Join([]string{
		`POST /v1/auth/kubernetes/login {"jwt":"sa-jwt","role":"machine-controller"}`,
		`POST /v1/mounted/data/` + path + ` {"data":{"password":"p"},"options":{"cas":3}}`,
		`POST /v1/auth/kubernetes/login {"jwt":"sa-jwt","role":"machine-controller"}`,
		`POST /v1/mounted/data/` + path + ` {"data":{"password":"q"},"options":{"cas":4}}`,
		`POST /v1/auth/kubernetes/login {"jwt":"sa-jwt","role":"machine-controller"}`,
		`POST /v1/mounted/destroy/` + path + ` {"versions":[4]}`,
	}, "\n")
	if got := strings.Join(b.requests, "\n"); got != want || len(b.values) != 0 {
		t.Fatalf("requests\n%s\nwant\n%s\nleft %v", got, want, b.values)
	}
	for code, fails := range map[int]bool{http.StatusOK: false, http.StatusNotFound: true, http.StatusInternalServerError: true} {
		b.mu.Lock()
		b.destroyCode = code
		b.mu.Unlock()
		err := v.Destroy(ctx, path, 5)
		if fails != (err != nil) || fails && !strings.Contains(err.Error(), fmt.Sprintf("destroy version 5 of mounted/%s: status %d", path, code)) {
			t.Fatalf("a destroy answered %d: %v", code, err)
		}
	}
	for name, call := range map[string]func(*Bao) error{
		"Current": func(n *Bao) error { _, _, err := n.Current(ctx, path); return err },
		"Write":   func(n *Bao) error { return n.Write(ctx, path, 1, nil) },
		"Destroy": func(n *Bao) error { return n.Destroy(ctx, path, 1) },
	} {
		if err := call(NewBao("")); !errors.Is(err, ErrNotConfigured) {
			t.Fatalf("%s with no address: %v", name, err)
		}
	}
	b.mu.Lock()
	b.code = http.StatusBadRequest
	b.mu.Unlock()
	if err := v.Write(ctx, path, 4, nil); err == nil || errors.Is(err, ErrExists) {
		t.Fatalf("a 400 that is not a check-and-set refusal: %v", err)
	}
}

// childFQDN is the child Sovereign of the tests of a child's key.
const childFQDN = "t42.omani.works"

// childRegistry is a registry file of org with the data lines data, annotated
// with owner when owner is not empty.
func childRegistry(org, owner, data string) []byte {
	s := "apiVersion: v1\ndata:\n" + data + "kind: ConfigMap\nmetadata:\n"
	if owner != "" {
		s += "  annotations:\n    " + OwnerAnnotation + ": " + owner + "\n"
	}
	return []byte(s + "  labels:\n    agentgateway.dev/apikey: \"true\"\n    " + ChildLabel + ": \"true\"\n  name: " + RegistryName(org) + "\n  namespace: model-gateway\n")
}

// orgRules are the rules of the tree that validate a tenant Organization's
// name, read from their five files: the Organization definition, the slug of
// the tenant and the marketplace's provisioning services, the console's
// tenant-Organization handler and the Organization intake.
func orgRules(t *testing.T) []*regexp.Regexp {
	t.Helper()
	var out []*regexp.Regexp
	for file, rules := range map[string][]string{
		"../../../../chart/crds/organization.yaml":                          {`pattern: '^[a-z][a-z0-9-]{2,31}$'`, `pattern: '^[a-z][a-z0-9-]{1,30}$'`},
		"../../../../../../core/services/tenant/handlers/handlers.go":       {"regexp.MustCompile(`^[a-z][a-z0-9-]{2,30}$`)"},
		"../../../../../../core/services/provisioning/handlers/consumer.go": {"regexp.MustCompile(`^[a-z][a-z0-9-]{2,30}$`)"},
		"../handler/org_tenant_org_cr.go":                                   {"regexp.MustCompile(`^[a-z][a-z0-9-]{2,30}$`)"},
		"../orgintake/orgintake.go":                                         {"regexp.MustCompile(`^[a-z][a-z0-9-]{2,30}$`)"},
	} {
		b, err := os.ReadFile(filepath.FromSlash(file))
		if err != nil {
			t.Fatal(err)
		}
		for _, rule := range rules {
			if !strings.Contains(string(b), rule) {
				t.Fatalf("%s no longer holds the rule %s: check that a child's Organization is still outside it", file, rule)
			}
			out = append(out, regexp.MustCompile(rule[strings.Index(rule, "^"):strings.LastIndex(rule, "$")+1]))
		}
	}
	return out
}

// TestChildNames: a child's Organization is 0sovereign- and 40 hex digits of
// the SHA-256 of its FQDN in lower case without a trailing dot, 51
// characters, a valid namespace and registry name, which no rule of a tenant
// Organization's name in the tree admits; distinct FQDNs give distinct names,
// also where dashes and dots trade places. Its key name is sovereign- and the
// deployment id, in lower case.
func TestChildNames(t *testing.T) {
	org := ChildOrganization(childFQDN)
	if !regexp.MustCompile(`^0sovereign-[0-9a-f]{40}$`).MatchString(org) || len(org) != 51 || !ValidOrganization(org) || !IsChildOrganization(org) {
		t.Fatalf("ChildOrganization(%q) = %q, want 0sovereign- and 40 hex digits, a valid Organization slug", childFQDN, org)
	}
	for _, rule := range orgRules(t) {
		if rule.MatchString(org) {
			t.Errorf("the tenant rule %s admits the child's Organization %s", rule, org)
		}
	}
	if got := ChildOrganization(" T42.Omani.Works. "); got != org {
		t.Errorf("the FQDN in another case with a trailing dot gives %s, want %s", got, org)
	}
	for a, b := range map[string]string{"x-y.omani.works": "x.y.omani.works", "t42.omani.works": "t43.omani.works", "a.b-c.omani.works": "a-b.c.omani.works"} {
		if ChildOrganization(a) == ChildOrganization(b) {
			t.Errorf("%s and %s share the Organization %s", a, b, ChildOrganization(a))
		}
	}
	for _, tenant := range []string{"t42-omani-works", "acme", "sovereign-t42", "0sovereign"} {
		if IsChildOrganization(tenant) {
			t.Errorf("%s is taken for a child's Organization", tenant)
		}
	}
	if name := ChildKeyName(" 0123456789ABCDEF "); name != "sovereign-0123456789abcdef" {
		t.Errorf("ChildKeyName = %q", name)
	}
}

// TestIssue: Issue registers the hash of the key it returns under the child's
// Organization and key name, in one commit of the controller whose author is
// the committing robot (no person asked for it), in a registry labelled
// ChildLabel and annotated with the child's FQDN, and writes nothing to
// OpenBao; the plaintext reaches no log line. Another entry of the file is
// kept, and a second Issue for the same deployment rotates the key.
func TestIssue(t *testing.T) {
	h := newHarness(t)
	const fqdn, id, name = childFQDN, "0123456789abcdef", "sovereign-0123456789abcdef"
	org := ChildOrganization(fqdn)
	path := RegistryPath(testFQDN, org)
	h.git.Put(testRep, path, childRegistry(org, fqdn, "  other: '{\"keyHash\":\"h\",\"metadata\":{\"organization\":\""+org+"\",\"name\":\"other\",\"id\":\"i\"}}'\n"))
	key, err := h.route.Issue(context.Background(), fqdn, id)
	if err != nil {
		t.Fatal(err)
	}
	if !keyRE.MatchString(key) {
		t.Fatalf("the key %q is not a virtual key", key)
	}
	entries, meta, ok := h.registry(t, org)
	if !ok || len(entries) != 2 || !strings.Contains(entries["other"], `"name":"other"`) {
		t.Fatalf("registry %v, want other and %s", entries, name)
	}
	labels, _ := meta["labels"].(map[string]any)
	annotations, _ := meta["annotations"].(map[string]any)
	if labels[RegistryLabel] != "true" || labels[ChildLabel] != "true" || annotations[OwnerAnnotation] != fqdn {
		t.Fatalf("the registry's labels %v and annotations %v, want %s, %s and the owner %s", labels, annotations, RegistryLabel, ChildLabel, fqdn)
	}
	var e Entry
	if err := json.Unmarshal([]byte(entries[name]), &e); err != nil {
		t.Fatal(err)
	}
	if e.KeyHash != Hash(key) || e.Metadata.Organization != org || e.Metadata.Name != name || len(e.Metadata.ID) != 26 {
		t.Fatalf("entry %+v, want the hash of the returned key under %s/%s", e, org, name)
	}
	commits := h.git.Commits()
	if len(commits) != 1 || commits[0].Author != commits[0].Committer || !strings.HasPrefix(commits[0].Message, "Add child model key "+name+"\n") ||
		!strings.Contains(commits[0].Message, "Requested-Via: controller") || !strings.Contains(commits[0].Message, "Organization: "+org) ||
		len(commits[0].Paths) != 1 || commits[0].Paths[0] != path {
		t.Fatalf("commits %+v", commits)
	}
	if h.vault.log() != "" {
		t.Fatalf("Issue called OpenBao: %s", h.vault.log())
	}
	if strings.Contains(h.log.String(), key) || !strings.Contains(h.log.String(), "model key issued for a child Sovereign") {
		t.Fatalf("log %q: the plaintext is in it or the issue is not", h.log.String())
	}

	again, err := h.route.Issue(context.Background(), fqdn, id)
	if err != nil {
		t.Fatal(err)
	}
	entries, _, _ = h.registry(t, org)
	if again == key || len(entries) != 2 || !strings.Contains(entries[name], Hash(again)) || len(h.git.Commits()) != 2 {
		t.Fatalf("a second Issue did not rotate the key: %v", entries)
	}
}

// everMoving moves the registry file after every read, as a stream of
// concurrent writers would.
type everMoving struct {
	*fake.Writer
	path  string
	moves int
}

func (m *everMoving) Read(ctx context.Context, s gitwrite.Scope, r gitwrite.Repo, path string) ([]byte, string, error) {
	b, sha, err := m.Writer.Read(ctx, s, r, path)
	m.moves++
	m.Put(r, m.path, childRegistry(ChildOrganization(childFQDN), childFQDN, fmt.Sprintf("  moved%d: '{}'\n", m.moves)))
	return b, sha, err
}

// TestIssueRefusals: a registry that moved once is read again and the key is
// issued; one that moves on every read is refused after issueAttempts reads;
// an FQDN that is not a host name or a key name the deployment id cannot
// give, no intent dependencies, an invalid registry and a registry under the
// child's Organization that another child or no child holds are refused with a
// sentence; no refusal commits or calls OpenBao.
func TestIssueRefusals(t *testing.T) {
	const fqdn, id = childFQDN, "0123456789abcdef"
	org := ChildOrganization(fqdn)
	path := RegistryPath(testFQDN, org)
	withWriter := func(h *harness, w gitwrite.Writer) {
		deps := intent.Deps{Git: w, Cache: cache{}, ClusterID: "c1", FQDN: testFQDN, SyncWait: time.Millisecond}
		h.route.Intent = func() (intent.Deps, error) { return deps, nil }
	}

	h := newHarness(t)
	h.git.Put(testRep, path, childRegistry(org, fqdn, "  other: '{}'\n"))
	withWriter(h, &movingWriter{Writer: h.git, path: path})
	key, err := h.route.Issue(context.Background(), fqdn, id)
	if err != nil {
		t.Fatalf("a registry that moved once: %v", err)
	}
	if entries, _, _ := h.registry(t, org); !strings.Contains(entries["sovereign-"+id], Hash(key)) || entries["moved"] != "{}" || len(h.git.Commits()) != 1 {
		t.Fatalf("the registry after a retried Issue %v", entries)
	}

	var ever *everMoving
	for _, c := range []struct {
		name, fqdn, id, want string
		setup                func(h *harness)
	}{
		{"moves on every read", fqdn, id, "commit the registry " + path + ":", func(h *harness) {
			h.git.Put(testRep, path, childRegistry(org, fqdn, "  other: '{}'\n"))
			ever = &everMoving{Writer: h.git, path: path}
			withWriter(h, ever)
		}},
		{"an FQDN with an underscore", "t_42.omani.works", id, "is not a host name of lower-case letters, digits, inner dashes and dots, at most 253", nil},
		{"an FQDN with a label of 64 characters", strings.Repeat("a", 64) + ".omani.works", id, "is not a host name", nil},
		{"an FQDN of one label", "t42", id, "is not a host name", nil},
		{"an FQDN longer than 253", strings.Repeat("abcdefgh.", 28) + "works", id, "is not a host name", nil},
		{"an FQDN with an empty label", "t42..omani.works", id, "is not a host name", nil},
		{"another child's registry under the name", fqdn, id, "the registry is not this child Sovereign's: " + path + " holds the keys of \"other.omani.works\"", func(h *harness) {
			h.git.Put(testRep, path, childRegistry(org, "other.omani.works", "  sovereign-0123456789abcdef: '{}'\n"))
		}},
		{"a registry under the name that no child holds", fqdn, id, "the registry is not this child Sovereign's: " + path + " holds the keys of \"\"", func(h *harness) {
			h.git.Put(testRep, path, childRegistry(org, "", "  other: '{}'\n"))
		}},
		{"a deployment id too long for a key name", fqdn, strings.Repeat("a", 31), "which is not lower-case letters, digits and inner dashes, 1 to 40", nil},
		{"no deployment id", fqdn, "", "gives the key name \"sovereign-\"", nil},
		{"no intent dependencies", fqdn, id, "no registry of virtual keys can be written: intent: the informer cache is not started", func(h *harness) {
			h.route.Intent = func() (intent.Deps, error) {
				return intent.Deps{}, errors.New("intent: the informer cache is not started")
			}
		}},
		{"an invalid registry", fqdn, id, "read the registry " + path + ":", func(h *harness) {
			h.git.Put(testRep, path, []byte("apiVersion: v1\nkind: ConfigMap\ndata: [other]\nmetadata:\n  name: model-keys-t42-omani-works\n  namespace: model-gateway\n"))
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t)
			if c.setup != nil {
				c.setup(h)
			}
			key, err := h.route.Issue(context.Background(), c.fqdn, c.id)
			if err == nil || !strings.Contains(err.Error(), c.want) || key != "" {
				t.Fatalf("= %q, %v; want the refusal %q", key, err, c.want)
			}
			if h.vault.log() != "" || len(h.git.Commits()) != 0 {
				t.Fatalf("a refusal called OpenBao (%s) or committed (%d)", h.vault.log(), len(h.git.Commits()))
			}
		})
	}
	if ever == nil {
		t.Fatal("the case of a registry that moves on every read did not run")
	}
	// Each attempt reads the file twice: Issue reads the entries, and
	// intent.Submit reads it again to check the blob Issue read against.
	if ever.moves != 2*issueAttempts {
		t.Fatalf("a registry that moves on every read was read %d times, want %d (two reads in each of %d attempts)", ever.moves, 2*issueAttempts, issueAttempts)
	}
}

// TestRevokeAndCheck: Check is true for the key issued to the deployment and
// false for any other, for a revoked key and where nothing is registered;
// Revoke removes the deployment's entry and keeps the others, in one commit
// of the controller, deletes the file with its last entry, and is nil without
// a commit where nothing is registered.
func TestRevokeAndCheck(t *testing.T) {
	ctx := context.Background()
	const id, other = "0123456789abcdef", "fedcba9876543210"
	org, name := ChildOrganization(childFQDN), ChildKeyName(id)
	h := newHarness(t)
	if err := h.route.Revoke(ctx, childFQDN, id); err != nil || len(h.git.Commits()) != 0 {
		t.Fatalf("Revoke of an unregistered key: %v, %d commits", err, len(h.git.Commits()))
	}
	if ok, err := h.route.Check(ctx, childFQDN, id, "ovk_x"); ok || err != nil {
		t.Fatalf("Check where nothing is registered: %v, %v", ok, err)
	}
	key, err := h.route.Issue(ctx, childFQDN, id)
	if err != nil {
		t.Fatal(err)
	}
	if _, meta, _ := h.registry(t, org); meta["labels"].(map[string]any)[ChildLabel] != "true" {
		t.Fatalf("a new child's registry has the labels %v, want %s", meta["labels"], ChildLabel)
	}
	otherKey, err := h.route.Issue(ctx, childFQDN, other)
	if err != nil {
		t.Fatal(err)
	}
	for k, want := range map[string]bool{key: true, otherKey: false, "ovk_x": false} {
		if ok, err := h.route.Check(ctx, childFQDN, id, k); ok != want || err != nil {
			t.Fatalf("Check of a key that is the deployment's %v = %v, %v", want, ok, err)
		}
	}
	if err := h.route.Revoke(ctx, childFQDN, id); err != nil {
		t.Fatal(err)
	}
	entries, _, ok := h.registry(t, org)
	commits := h.git.Commits()
	if !ok || len(entries) != 1 || !strings.Contains(entries[ChildKeyName(other)], Hash(otherKey)) || len(commits) != 3 ||
		!strings.HasPrefix(commits[2].Message, "Remove child model key "+name+"\n") || !strings.Contains(commits[2].Message, "Requested-Via: controller") {
		t.Fatalf("after Revoke the registry is %v and the commits %+v", entries, commits)
	}
	if ok, err := h.route.Check(ctx, childFQDN, id, key); ok || err != nil {
		t.Fatalf("Check of the revoked key: %v, %v", ok, err)
	}
	if !strings.Contains(h.log.String(), "model key revoked for a child Sovereign") {
		t.Fatalf("log %q has no revoke", h.log.String())
	}
	if err := h.route.Revoke(ctx, childFQDN, other); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := h.registry(t, org); ok || len(h.git.Commits()) != 4 {
		t.Fatalf("the registry file outlived its last entry (%d commits)", len(h.git.Commits()))
	}
}

// TestWipeAfterTheOfferWentOff: with the route's own issuer, revoker and
// checker, a child that is wiped while the offer is off (AIP-623) leaves no
// registered key, as its variables file says that it was given one, and a
// parent without a registry says so.
func TestWipeAfterTheOfferWentOff(t *testing.T) {
	ctx := context.Background()
	const id = "0123456789abcdef"
	h := newHarness(t)
	provisioner.SetModelKeyRevoker(h.route.Revoke)
	t.Cleanup(func() { provisioner.SetModelKeyRevoker(nil) })
	work := t.TempDir()
	t.Setenv("CATALYST_TOFU_WORKDIR", work)
	key, err := h.route.Issue(ctx, childFQDN, id)
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(os.Mkdir(filepath.Join(work, id), 0o700), os.WriteFile(filepath.Join(work, id, "tofu.auto.tfvars.json"), []byte(`{"model_upstream_key":"ovk_child"}`), 0o600)); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CATALYST_MODEL_GATEWAY_URL", "")
	if err := provisioner.RevokeModelKey(ctx, provisioner.Request{SovereignFQDN: childFQDN, DeploymentID: id}); err != nil {
		t.Fatal(err)
	}
	if ok, err := h.route.Check(ctx, childFQDN, id, key); ok || err != nil {
		t.Fatalf("the wiped child's key after the wipe: registered %v, %v; want false", ok, err)
	}
	h.route.Intent = func() (intent.Deps, error) { return intent.Deps{}, errors.New("no cluster of its own") }
	if err := h.route.Revoke(ctx, childFQDN, id); err == nil || !strings.Contains(err.Error(), "no registry of virtual keys can be written: no cluster of its own") {
		t.Fatalf("Revoke without a registry = %v, want that no registry can be written and its reason", err)
	}
}

// TestChildRegistryNotTheChilds: under the child's Organization a registry
// that another child holds, or no child (a file made by hand under the name),
// is refused by Issue, Revoke and Check with ErrNotTheChilds and left as it is.
func TestChildRegistryNotTheChilds(t *testing.T) {
	ctx := context.Background()
	const id = "0123456789abcdef"
	org := ChildOrganization(childFQDN)
	path := RegistryPath(testFQDN, org)
	for c, owner := range map[string]string{"another child's": "other.omani.works", "no child's": ""} {
		t.Run(c, func(t *testing.T) {
			h := newHarness(t)
			content := childRegistry(org, owner, "  "+ChildKeyName(id)+": '{\"keyHash\":\"sha256:00\",\"metadata\":{}}'\n")
			h.git.Put(testRep, path, content)
			if key, err := h.route.Issue(ctx, childFQDN, id); !errors.Is(err, ErrNotTheChilds) || key != "" {
				t.Errorf("Issue = %q, %v", key, err)
			}
			if err := h.route.Revoke(ctx, childFQDN, id); !errors.Is(err, ErrNotTheChilds) {
				t.Errorf("Revoke = %v", err)
			}
			if ok, err := h.route.Check(ctx, childFQDN, id, "ovk_x"); !errors.Is(err, ErrNotTheChilds) || ok {
				t.Errorf("Check = %v, %v", ok, err)
			}
			b, _, err := h.git.Read(ctx, gitwrite.FleetIntent(testFQDN), testRep, path)
			if err != nil || string(b) != string(content) || len(h.git.Commits()) != 0 {
				t.Fatalf("the registry changed (%d commits): %s", len(h.git.Commits()), b)
			}
		})
	}
}

// TestTenantNamedLikeAChild: a tenant Organization named like the FQDN with
// dashes for dots, whose key has the child's key name, gets nothing of the
// child: the child's key is registered under the child's Organization alone,
// the tenant's registry is not changed, and the tenant's key is not the
// child's.
func TestTenantNamedLikeAChild(t *testing.T) {
	ctx := context.Background()
	const tenant, id = "t42-omani-works", "0123456789abcdef"
	h := newHarness(t)
	if rec := h.do(http.MethodPost, "/api/v1/organizations/"+tenant+"/model-keys", admin, `{"name":"`+ChildKeyName(id)+`"}`); rec.Code != http.StatusAccepted {
		t.Fatalf("the tenant's key: %d %s", rec.Code, rec.Body)
	}
	tenantKey := h.vault.values[SecretPath(tenant, ChildKeyName(id))][SecretField]
	before, _, _ := h.git.Read(ctx, gitwrite.FleetIntent(testFQDN), testRep, RegistryPath(testFQDN, tenant))
	key, err := h.route.Issue(ctx, childFQDN, id)
	if err != nil {
		t.Fatal(err)
	}
	after, _, _ := h.git.Read(ctx, gitwrite.FleetIntent(testFQDN), testRep, RegistryPath(testFQDN, tenant))
	if string(before) != string(after) || strings.Contains(string(after), Hash(key)) {
		t.Fatalf("Issue changed the tenant's registry:\n%s", after)
	}
	child, _, ok := h.registry(t, ChildOrganization(childFQDN))
	if !ok || len(child) != 1 || !strings.Contains(child[ChildKeyName(id)], Hash(key)) {
		t.Fatalf("the child's registry %v", child)
	}
	if ok, err := h.route.Check(ctx, childFQDN, id, tenantKey); ok || err != nil || tenantKey == "" {
		t.Fatalf("the tenant's key passes as the child's: %v, %v", ok, err)
	}
}

// TestRoutesRefuseAChildsOrganization: the routes refuse to create or delete
// a key under a child's Organization with 422 invalid-request, and commit
// nothing: its keys are the provisioner's alone.
func TestRoutesRefuseAChildsOrganization(t *testing.T) {
	h := newHarness(t)
	org := ChildOrganization(childFQDN)
	for _, c := range []struct{ method, path, body string }{
		{http.MethodPost, "/api/v1/organizations/" + org + "/model-keys", `{"name":"cortex"}`},
		{http.MethodDelete, "/api/v1/organizations/" + org + "/model-keys/sovereign-0123456789abcdef", ""},
	} {
		rec := h.do(c.method, c.path, admin, c.body)
		if rec.Code != http.StatusUnprocessableEntity || errorCode(t, rec) != "invalid-request" || len(h.git.Commits()) != 0 || h.vault.log() != "" {
			t.Errorf("%s %s = %d %s", c.method, c.path, rec.Code, rec.Body)
		}
	}
}
