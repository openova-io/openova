package modelkeys

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// kvBao is OpenBao with the two roles catalyst-api has: the producer writes and
// removes an entry of install-keys-* and reads its versions, never a value; the
// workload role reads the values below its own service account.
type kvBao struct {
	mu      sync.Mutex
	values  map[string][]map[string]any // path -> its versions
	seen    []string                    // role, method and path of every call
	noMount bool                        // mounted/ is not there
	keep    bool                        // a DELETE answers 204 and removes nothing
}

func (b *kvBao) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b.mu.Lock()
	defer b.mu.Unlock()
	answer := func(code int, body any) {
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(body)
	}
	if r.URL.Path == "/v1/auth/kubernetes/login" {
		var in struct{ Role, JWT string }
		if json.NewDecoder(r.Body).Decode(&in) != nil || in.JWT != "sa-jwt" {
			answer(http.StatusForbidden, map[string]any{"errors": []string{"permission denied"}})
			return
		}
		answer(http.StatusOK, map[string]any{"auth": map[string]any{"client_token": in.Role, "lease_duration": 900}})
		return
	}
	role := r.Header.Get("X-Vault-Token")
	kind, path, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/v1/mounted/"), "/")
	b.seen = append(b.seen, role+" "+r.Method+" "+kind+"/"+path)
	const own = "catalyst-system/sa/catalyst-api-cutover-driver/"
	allowed := map[string]bool{
		Role + " POST data":       strings.HasPrefix(path, own+"install-keys-"),
		Role + " GET metadata":    strings.HasPrefix(path, own+"install-keys-"),
		Role + " DELETE metadata": strings.HasPrefix(path, own+"install-keys-"),
		"workload GET data":       strings.HasPrefix(path, own),
	}
	if !allowed[role+" "+r.Method+" "+kind] {
		answer(http.StatusForbidden, map[string]any{"errors": []string{"permission denied"}})
		return
	}
	if b.noMount {
		answer(http.StatusNotFound, map[string]any{"errors": []string{"no handler for route " + strconv.Quote("mounted/")}})
		return
	}
	versions := b.values[path]
	switch {
	case r.Method == http.MethodPost:
		var in struct {
			Data    map[string]any
			Options struct{ CAS *int }
		}
		if json.NewDecoder(r.Body).Decode(&in) != nil || in.Options.CAS == nil || *in.Options.CAS != len(versions) {
			answer(http.StatusBadRequest, map[string]any{"errors": []string{"check-and-set parameter did not match the current version"}})
			return
		}
		b.values[path] = append(versions, in.Data)
		answer(http.StatusOK, map[string]any{"data": map[string]any{"version": len(versions) + 1}})
	case r.Method == http.MethodDelete:
		if !b.keep {
			delete(b.values, path)
		}
		w.WriteHeader(http.StatusNoContent)
	case len(versions) == 0:
		answer(http.StatusNotFound, map[string]any{"errors": []string{}})
	case kind == "metadata":
		all := map[string]any{}
		for i := range versions {
			all[strconv.Itoa(i+1)] = map[string]any{"deletion_time": "", "destroyed": false}
		}
		answer(http.StatusOK, map[string]any{"data": map[string]any{"current_version": len(versions), "versions": all}})
	default:
		answer(http.StatusOK, map[string]any{"data": map[string]any{"data": versions[len(versions)-1]}})
	}
}

func newKVBao(t *testing.T) (*kvBao, InstallKeys) {
	t.Helper()
	b := &kvBao{values: map[string][]map[string]any{}}
	srv := httptest.NewServer(b)
	t.Cleanup(srv.Close)
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("sa-jwt\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	v := NewInstallKeys(func(name string) string { return map[string]string{InstallVaultAddrEnv: srv.URL + "/"}[name] })
	v.Bao.TokenFile, v.Bao.HTTP = token, srv.Client()
	return b, v
}

// The entry of a deployment is written, read back, written over, and gone with
// every version; the value is read as workload only.
func TestInstallKeys(t *testing.T) {
	b, v := newKVBao(t)
	ctx := context.Background()
	if _, err := v.Open(ctx, "0a1b"); !errors.Is(err, provisioner.ErrNoKeptKeys) {
		t.Errorf("an absent entry: %v, want ErrNoKeptKeys", err)
	}
	for _, text := range []string{`{"credentials":{"token":"one"}}`, `{"credentials":{"token":"two"}}`} {
		if err := v.Seal(ctx, "0a1b", []byte(text)); err != nil {
			t.Fatal(err)
		}
		if got, err := v.Open(ctx, "0a1b"); err != nil || string(got) != text {
			t.Errorf("read back %q, %v; want %q", got, err, text)
		}
	}
	const path = "catalyst-system/sa/catalyst-api-cutover-driver/install-keys-0a1b/e1"
	if len(b.values[path]) != 2 {
		t.Errorf("the store holds %v, want two versions at %s", b.values, path)
	}
	for range 2 { // the second finds nothing, which is not an error
		if err := v.Remove(ctx, "0a1b"); err != nil {
			t.Error(err)
		}
	}
	if len(b.values) != 0 {
		t.Errorf("after the removal the store holds %v", b.values)
	}
	for _, call := range b.seen {
		if strings.Contains(call, " GET data/") != strings.HasPrefix(call, "workload ") {
			t.Errorf("a call of the wrong role: %s", call)
		}
	}
}

// What the store did not confirm is never taken for an absence or a removal.
func TestInstallKeys_UnclearAnswers(t *testing.T) {
	b, v := newKVBao(t)
	ctx := context.Background()
	if err := v.Seal(ctx, "0a1b", []byte("{}")); err != nil {
		t.Fatal(err)
	}
	b.keep = true
	if err := v.Remove(ctx, "0a1b"); err == nil || !strings.Contains(err.Error(), "still holds version 1") {
		t.Errorf("a removal that removed nothing: %v", err)
	}
	b.keep, b.noMount = false, true
	if err := v.Remove(ctx, "0a1b"); err == nil {
		t.Error("a mount that is not there counts as a removal")
	}
	if _, err := v.Open(ctx, "0a1b"); err == nil || errors.Is(err, provisioner.ErrNoKeptKeys) {
		t.Errorf("a mount that is not there: %v, want an error that says nothing about the entry", err)
	}
	if err := v.Seal(ctx, "0a1b", []byte("{}")); !errors.Is(err, provisioner.ErrNothingSealed) {
		t.Errorf("a mount that is not there: %v, want ErrNothingSealed", err)
	}
	if err := v.Seal(ctx, "../x", []byte("{}")); !errors.Is(err, provisioner.ErrNothingSealed) {
		t.Errorf("an id that is a path: %v, want ErrNothingSealed", err)
	}

	unset := NewInstallKeys(func(string) string { return "" })
	if err := unset.Seal(ctx, "0a1b", []byte("{}")); !errors.Is(err, provisioner.ErrNothingSealed) || !strings.Contains(err.Error(), InstallVaultAddrEnv) {
		t.Errorf("without an address: %v", err)
	}
}

// The path starts with the namespace of the pod.
func TestInstallKeys_Namespace(t *testing.T) {
	v := NewInstallKeys(func(name string) string {
		return map[string]string{InstallVaultAddrEnv: "https://bao.example.test", InstallVaultNamespaceEnv: "parent"}[name]
	})
	if got, err := v.path("0a1b"); err != nil || got != "parent/sa/catalyst-api-cutover-driver/install-keys-0a1b/e1" {
		t.Errorf("path %q, %v", got, err)
	}
}
