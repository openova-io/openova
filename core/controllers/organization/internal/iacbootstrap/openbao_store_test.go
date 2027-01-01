package iacbootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"

	"sigs.k8s.io/yaml"
)

// fakeBao serves the part of OpenBao the store uses, with the policy of a
// producer role: login with the one role and service-account token it
// knows, then create, update and metadata read and delete below mounted/,
// never a read of a value. It records every request.
type fakeBao struct {
	mu       sync.Mutex
	jwt      string
	values   map[string][]string // path below mounted/data/ → versions
	last     map[string]string   // the data of the latest write
	deleted  map[string]string   // path → deletion_time of the current version
	requests []string
	fail     bool // every request answers 500
}

const fakeClientToken = "s.minted"

func newFakeBao(t *testing.T) (*fakeBao, *httptest.Server) {
	b := &fakeBao{jwt: "sa-jwt", values: map[string][]string{}, deleted: map[string]string{}}
	srv := httptest.NewServer(http.HandlerFunc(b.serve))
	t.Cleanup(srv.Close)
	return b, srv
}

func (b *fakeBao) serve(w http.ResponseWriter, r *http.Request) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.requests = append(b.requests, r.Method+" "+r.URL.Path)
	if b.fail {
		http.Error(w, `{"errors":["injected"]}`, http.StatusInternalServerError)
		return
	}
	if r.URL.Path == "/v1/auth/kubernetes/login" {
		var in struct{ Role, JWT string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		if r.Method != http.MethodPost || in.Role != Role || in.JWT != b.jwt {
			http.Error(w, `{"errors":["permission denied"]}`, http.StatusForbidden)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"auth": map[string]string{"client_token": fakeClientToken}})
		return
	}
	if r.Header.Get("X-Vault-Token") != fakeClientToken {
		http.Error(w, `{"errors":["permission denied"]}`, http.StatusForbidden)
		return
	}
	data, isData := strings.CutPrefix(r.URL.Path, "/v1/mounted/data/")
	meta, isMeta := strings.CutPrefix(r.URL.Path, "/v1/mounted/metadata/")
	switch {
	case isData && r.Method == http.MethodPost:
		var in struct {
			Data map[string]string `json:"data"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		b.values[data] = append(b.values[data], in.Data["token"])
		b.last = in.Data
		delete(b.deleted, data)
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"version": len(b.values[data])}})
	case isMeta && r.Method == http.MethodGet:
		vs, ok := b.values[meta]
		if !ok {
			http.Error(w, `{"errors":[]}`, http.StatusNotFound)
			return
		}
		cur := strconv.Itoa(len(vs))
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"current_version": len(vs),
			"versions": map[string]any{cur: map[string]any{"deletion_time": b.deleted[meta], "destroyed": false}}}})
	case isMeta && r.Method == http.MethodDelete:
		delete(b.values, meta)
		w.WriteHeader(http.StatusNoContent)
	default: // a read of a value, or any other path: the producer policy refuses it
		http.Error(w, `{"errors":["permission denied"]}`, http.StatusForbidden)
	}
}

func newTestStore(t *testing.T, addr, role string) *OpenBaoStore {
	t.Helper()
	f := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(f, []byte("sa-jwt\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return NewOpenBaoStore(OpenBaoConfig{Addr: addr, Role: role, TokenFile: f})
}

func TestOpenBaoStore_PutHasDelete_RoundTrip(t *testing.T) {
	bao, srv := newFakeBao(t)
	store := newTestStore(t, srv.URL, Role)
	ctx := context.Background()
	const path = "catalyst-system/sa/catalyst-api-cutover-driver/gitea-robot-acme-iac-bot/e1"

	if has, err := store.HasToken(ctx, "acme-iac-bot"); err != nil || has {
		t.Fatalf("HasToken on an empty store: %v %v, want false", has, err)
	}
	if err := store.PutToken(ctx, "acme-iac-bot", "secret-plain"); err != nil {
		t.Fatalf("PutToken: %v", err)
	}
	if got := bao.values[path]; len(got) != 1 || got[0] != "secret-plain" {
		t.Fatalf("value at mounted/data/%s: %v, want [secret-plain]", path, got)
	}
	if has, err := store.HasToken(ctx, "acme-iac-bot"); err != nil || !has {
		t.Fatalf("HasToken after put: %v %v, want true", has, err)
	}
	if err := store.DeleteToken(ctx, "acme-iac-bot"); err != nil {
		t.Fatalf("DeleteToken: %v", err)
	}
	if has, err := store.HasToken(ctx, "acme-iac-bot"); err != nil || has {
		t.Fatalf("HasToken after delete: %v %v, want false", has, err)
	}
	if err := store.DeleteToken(ctx, "acme-iac-bot"); err != nil {
		t.Fatalf("DeleteToken of an absent path: %v", err)
	}
	login, meta, data := "POST /v1/auth/kubernetes/login", "/v1/mounted/metadata/"+path, "/v1/mounted/data/"+path
	want := []string{login, "GET " + meta, login, "POST " + data, login, "GET " + meta, login, "DELETE " + meta, login, "GET " + meta, login, "DELETE " + meta}
	if strings.Join(bao.requests, "\n") != strings.Join(want, "\n") {
		t.Errorf("requests:\n got  %v\n want %v", bao.requests, want)
	}
}

func TestOpenBaoStore_HasTokenIsFalseForADeletedVersion(t *testing.T) {
	bao, srv := newFakeBao(t)
	store := newTestStore(t, srv.URL, Role)
	if err := store.PutToken(context.Background(), "catalyst-fleet-bot", "v1"); err != nil {
		t.Fatal(err)
	}
	bao.deleted["catalyst-system/sa/catalyst-api-cutover-driver/gitea-robot-catalyst-fleet-bot/e1"] = "2026-12-01T00:00:00Z"
	if has, err := store.HasToken(context.Background(), "catalyst-fleet-bot"); err != nil || has {
		t.Fatalf("HasToken with the current version deleted: %v %v, want false", has, err)
	}
}

func TestOpenBaoStore_RefusedLoginStopsBeforeMounted(t *testing.T) {
	bao, srv := newFakeBao(t)
	store := newTestStore(t, srv.URL, "workload")
	if _, err := store.HasToken(context.Background(), "acme-iac-bot"); err == nil || !strings.Contains(err.Error(), "status 403") {
		t.Fatalf("HasToken with a refused login: %v, want a 403 error", err)
	}
	if err := store.PutToken(context.Background(), "acme-iac-bot", "x"); err == nil {
		t.Fatal("PutToken with a refused login: no error")
	}
	for _, r := range bao.requests {
		if strings.Contains(r, "/mounted/") {
			t.Errorf("request %q sent after a refused login", r)
		}
	}
}

// TestOpenBaoStore_DeleteTokenAfterARefusedLogin: without a producer
// identity at OpenBao (the login answers 403 or 400, or the pod has no
// service-account token) the store cannot see whether a path rests there,
// so DeleteToken returns an error that wraps ErrLoginRefused, never nil,
// sends nothing below mounted/ and leaves the stored token in place; an
// OpenBao that fails (500) is an error too.
func TestOpenBaoStore_DeleteTokenAfterARefusedLogin(t *testing.T) {
	bao, srv := newFakeBao(t)
	ctx := context.Background()
	const path = "catalyst-system/sa/catalyst-api-cutover-driver/gitea-robot-acme-iac-bot/e1"
	if err := newTestStore(t, srv.URL, Role).PutToken(ctx, "acme-iac-bot", "stored"); err != nil {
		t.Fatalf("PutToken precondition: %v", err)
	}
	bao.requests = nil
	noRole := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"errors":["invalid role name"]}`, http.StatusBadRequest)
	}))
	t.Cleanup(noRole.Close)
	for name, store := range map[string]*OpenBaoStore{
		"403":      newTestStore(t, srv.URL, "workload"),
		"400":      newTestStore(t, noRole.URL, Role),
		"no token": NewOpenBaoStore(OpenBaoConfig{Addr: srv.URL, Role: Role, TokenFile: filepath.Join(t.TempDir(), "absent")}),
	} {
		if err := store.DeleteToken(ctx, "acme-iac-bot"); !errors.Is(err, ErrLoginRefused) {
			t.Errorf("%s: DeleteToken with a refused login: %v, want an error that wraps ErrLoginRefused", name, err)
		}
		if _, err := store.HasToken(ctx, "acme-iac-bot"); !errors.Is(err, ErrLoginRefused) {
			t.Errorf("%s: HasToken with a refused login: %v, want ErrLoginRefused", name, err)
		}
	}
	for _, r := range bao.requests {
		if strings.Contains(r, "/mounted/") {
			t.Errorf("request %q sent after a refused login", r)
		}
	}
	if got := bao.values[path]; len(got) != 1 || got[0] != "stored" {
		t.Errorf("value at mounted/data/%s after the refused deletions: %v, want [stored]", path, got)
	}
	bao.fail = true
	if err := newTestStore(t, srv.URL, Role).DeleteToken(ctx, "acme-iac-bot"); err == nil || !strings.Contains(err.Error(), "status 500") {
		t.Errorf("DeleteToken with OpenBao answering 500: %v, want a 500 error", err)
	}
}

func TestOpenBaoStore_RefusesBadInput(t *testing.T) {
	bao, srv := newFakeBao(t)
	ctx := context.Background()
	for _, robot := range []string{"", "Acme-iac-bot", "acme/iac-bot", "../acme", "acme iac"} {
		if err := newTestStore(t, srv.URL, Role).PutToken(ctx, robot, "x"); err == nil {
			t.Errorf("PutToken accepted robot %q", robot)
		}
	}
	if err := newTestStore(t, srv.URL, Role).PutToken(ctx, "acme-iac-bot", ""); err == nil {
		t.Error("PutToken accepted an empty plaintext")
	}
	for i, cfg := range []OpenBaoConfig{{Role: Role, TokenFile: "/x"}, {Addr: srv.URL, TokenFile: "/x"}, {Addr: srv.URL, Role: Role}} {
		if _, err := NewOpenBaoStore(cfg).HasToken(ctx, "acme-iac-bot"); err == nil {
			t.Errorf("config %d: HasToken accepted %+v", i, cfg)
		}
	}
	if len(bao.requests) != 0 {
		t.Errorf("requests sent for bad input: %v", bao.requests)
	}
	missing := NewOpenBaoStore(OpenBaoConfig{Addr: srv.URL, Role: Role, TokenFile: filepath.Join(t.TempDir(), "absent")})
	if _, err := missing.HasToken(ctx, "acme-iac-bot"); err == nil {
		t.Error("HasToken without the service-account token file: no error")
	}
}

func TestOpenBaoStore_PropagatesUpstreamError(t *testing.T) {
	bao, srv := newFakeBao(t)
	bao.fail = true
	store := newTestStore(t, srv.URL, Role)
	if err := store.PutToken(context.Background(), "acme-iac-bot", "secret"); err == nil || !strings.Contains(err.Error(), "status 500") {
		t.Errorf("PutToken with OpenBao answering 500: %v, want a 500 error", err)
	}
}

// bpOpenbaoValues is platform/openbao/chart/values.yaml, read from the
// repository root.
const bpOpenbaoValues = "../../../../../platform/openbao/chart/values.yaml"

// globMatch is the matching of an OpenBao policy path: "+" stands for one
// segment, and a "*" at the end for any rest; every other byte is literal.
func globMatch(pattern, path string) bool {
	prefix, star := strings.CutSuffix(pattern, "*")
	ps, ss := strings.Split(prefix, "/"), strings.Split(path, "/")
	if len(ss) < len(ps) || (!star && len(ss) != len(ps)) {
		return false
	}
	last := len(ps) - 1
	for i := 0; i < last; i++ {
		if ps[i] != "+" && ps[i] != ss[i] {
			return false
		}
	}
	if star {
		// the rest of the path after the pattern's last prefix is free
		return strings.HasPrefix(ss[last], ps[last])
	}
	return ps[last] == "+" || ps[last] == ss[last]
}

// TestRoleIsAProducerOfBpOpenbao: the role the store logs in as is declared in
// bp-openbao, so the login is not refused on a Sovereign. The value
// `producers` has exactly one entry whose role, producer-<name>, is Role; its
// paths are exactly the pattern of the robot tokens and the pattern of the
// realm registrars, and each holds the paths the controller writes and
// deletes there. The patterns of the Git clients (SVC-638) and of the grants
// (ACC-640) are no entries there: the chart's template adds them only with
// gitClients.enabled, which is false.
func TestRoleIsAProducerOfBpOpenbao(t *testing.T) {
	raw, err := os.ReadFile(bpOpenbaoValues)
	if err != nil {
		t.Fatalf("read %s: %v", bpOpenbaoValues, err)
	}
	var values struct {
		GitClients struct {
			Enabled *bool `json:"enabled"`
		} `json:"gitClients"`
		Producers []struct {
			Name  string   `json:"name"`
			Paths []string `json:"paths"`
		} `json:"producers"`
	}
	if err := yaml.Unmarshal(raw, &values); err != nil {
		t.Fatalf("parse %s: %v", bpOpenbaoValues, err)
	}
	var paths [][]string
	for _, p := range values.Producers {
		if "producer-"+p.Name == Role {
			paths = append(paths, p.Paths)
		}
	}
	if len(paths) != 1 {
		t.Fatalf("%s: %d entries of producers have the role %s, want 1", bpOpenbaoValues, len(paths), Role)
	}
	want := []string{
		"catalyst-system/sa/catalyst-api-cutover-driver/gitea-robot-*",
		"sso-bridge/sa/sso-bridge-reconciler/realm-registrar-*",
	}
	if !reflect.DeepEqual(paths[0], want) {
		t.Errorf("paths of %s = %q, want %q: the robot tokens, the realm registrars and nothing else", Role, paths[0], want)
	}
	for _, robot := range []string{"acme" + RobotUserSuffix, FleetRobot} {
		if !globMatch(want[0], RobotTokenPath(robot)) {
			t.Errorf("RobotTokenPath(%q) = %q lies outside %q", robot, RobotTokenPath(robot), want[0])
		}
	}
	if !globMatch(want[1], RegistrarPath("acme")) {
		t.Errorf("RegistrarPath(acme) = %q lies outside %q", RegistrarPath("acme"), want[1])
	}
	for _, other := range []string{"catalyst-system/sa/catalyst-api-cutover-driver/model-key-x/e1", "acme/sa/catalyst-api-cutover-driver/gitea-robot-acme-iac-bot/e1", "catalyst-system/shared/gitea-robot-acme-iac-bot/e1"} {
		if globMatch(want[0], other) {
			t.Errorf("the pattern %q holds %q, which is no robot token", want[0], other)
		}
	}
	if on := values.GitClients.Enabled; on == nil || *on {
		t.Errorf("%s: gitClients.enabled must be stated and false", bpOpenbaoValues)
	}
	tpl, err := os.ReadFile(filepath.Join(filepath.Dir(bpOpenbaoValues), "templates", "_config.tpl"))
	if err != nil {
		t.Fatal(err)
	}
	ref := GitClientRef{Namespace: "acme", Account: "workspace", Declaration: "board", Person: "person-1"}
	for _, c := range []struct{ place, variable, pattern string }{
		{gitClientPlace, "$gitClientPath", "+/sa/+/git-client-*"},
		{gitGrantPlace, "$gitGrantPath", "+/sa/+/git-grant-*"},
	} {
		if !strings.Contains(string(tpl), c.variable+` := "`+c.pattern+`"`) {
			t.Errorf("the template of bp-openbao does not state the pattern %q", c.pattern)
		}
		if path, err := ref.path(c.place); err != nil || !globMatch(c.pattern, path) {
			t.Errorf("the path %q (%v) lies outside %q", path, err, c.pattern)
		}
		for _, other := range []string{"acme/shared/" + c.place + "board/person-1", "acme/sa/workspace/model-key/e1"} {
			if globMatch(c.pattern, other) {
				t.Errorf("the pattern %q holds %q, which is no place of a Git client", c.pattern, other)
			}
		}
	}
}
