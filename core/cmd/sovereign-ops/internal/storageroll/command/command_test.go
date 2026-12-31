package command

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
)

func kubeconfig(server, ca string) string {
	return "current-context: two\ncontexts:\n- name: one\n  context: {cluster: other, user: other}\n- name: two\n  context: {cluster: c, user: u}\n" +
		"clusters:\n- name: c\n  cluster: {server: \"" + server + "/\", certificate-authority-data: " + ca + "}\n" +
		"users:\n- name: u\n  user: {token: test-token}\n"
}

func TestPeerRegionIsReachedWithItsKubeconfig(t *testing.T) {
	var got []string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = append(got, strings.Join([]string{r.Method, r.URL.RequestURI(), r.Header.Get("Content-Type"), r.Header.Get("Authorization"), string(b)}, " "))
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte("answer"))
	}))
	ca := base64.StdEncoding.EncodeToString(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}))
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "region-b.yaml"), []byte(kubeconfig(srv.URL, ca)), 0o600); err != nil {
		t.Fatal(err)
	}
	rs, err := reach(dir, sovereign{all: []string{"region-b"}, peers: []string{"region-b"}})
	if err != nil || len(rs) != 1 || rs[0].Name != "region-b" || rs[0].PodName != "" {
		t.Fatalf("peers: %+v, %v", rs, err)
	}
	ctx := context.Background()
	code, body, err := rs[0].API.Get(ctx, "/api/v1/pods?fieldSelector=a%3Db")
	if err != nil || code != http.StatusConflict || string(body) != "answer" {
		t.Errorf("Get: %d %s %v", code, body, err)
	}
	_, _, _ = rs[0].API.Patch(ctx, "/p", []byte("{}"))
	_, _, _ = rs[0].API.Post(ctx, "/e", []byte("{}"))
	want := []string{
		"GET /api/v1/pods?fieldSelector=a%3Db  Bearer test-token ",
		"PATCH /p application/merge-patch+json Bearer test-token {}",
		"POST /e application/json Bearer test-token {}",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("requests:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	srv.Close()
	if _, _, err := rs[0].API.Get(ctx, "/x"); !errors.Is(err, ops.ErrTransient) {
		t.Errorf("an API that does not answer gave %v, want one to try again", err)
	}
}

// A listed peer without a usable kubeconfig fails the run: with exit code 0 its
// nodes would keep a key that is then ended.
func TestPeerWithoutAKubeconfigFails(t *testing.T) {
	vars := map[string]string{"PROVIDER": "one", "SOVEREIGN_REGION_CANONICAL_LABEL": "region-a",
		"SOVEREIGN_REGIONS_JSON": `[{"cloudRegion":"region-a","provider":"one"},{"cloudRegion":"region-b","provider":"one"}]`}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/namespaces/flux-system/configmaps/sovereign-variables" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": vars})
	}))
	defer srv.Close()
	ca := base64.StdEncoding.EncodeToString(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}))
	good := kubeconfig(srv.URL, ca)
	own, err := fromKubeconfig([]byte(good))
	if err != nil {
		t.Fatal(err)
	}
	ctx, dir := context.Background(), t.TempDir()
	for _, d := range []string{dir, filepath.Join(dir, "not-mounted")} {
		if _, rs, err := peers(ctx, own, d); err == nil || !strings.Contains(err.Error(), "region region-b cannot be read") {
			t.Errorf("no kubeconfig of a listed region: %v, %v", rs, err)
		}
	}
	file := filepath.Join(dir, "region-b.yaml")
	if err := os.WriteFile(file, []byte("contexts: []"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := peers(ctx, own, dir); err == nil {
		t.Error("a kubeconfig without a context was accepted")
	}
	if err := os.WriteFile(file, []byte(good), 0o600); err != nil {
		t.Fatal(err)
	}
	if sov, rs, err := peers(ctx, own, dir); err != nil || sov.self != "region-a" || len(rs) != 1 || rs[0].Name != "region-b" {
		t.Errorf("both regions are there: %+v, %+v, %v", sov, rs, err)
	}
	// A list that lost a region whose kubeconfig is mounted.
	vars["SOVEREIGN_REGIONS_JSON"] = ""
	if _, rs, err := peers(ctx, own, dir); err == nil || !strings.Contains(err.Error(), "region-b, which the Sovereign's list of regions does not name") {
		t.Errorf("a region that is not listed: %v, %v", rs, err)
	}
}

func TestRegionsOfTheSovereign(t *testing.T) {
	const two = `[{"cloudRegion":"a","provider":"one"},{"cloudRegion":"b","provider":"%"}]`
	for name, c := range map[string]struct{ self, provider, list, peers, said, err string }{
		"one region":                      {"a", "one", `[{"cloudRegion":"a","provider":"one"}]`, "", "", ""},
		"no list":                         {"a", "one", "", "", "", ""},
		"a peer on the same cloud":        {"a", "one", strings.Replace(two, "%", "one", 1), "b", "", ""},
		"a peer on another cloud":         {"a", "one", strings.Replace(two, "%", "two", 1), "", "region b: of the provider two", ""},
		"a peer without a provider":       {"a", "one", strings.Replace(two, "%", "", 1), "", "", "no provider of region b"},
		"no own provider":                 {"a", "", strings.Replace(two, "%", "one", 1), "", "", "no provider"},
		"the own region is not known":     {"", "one", strings.Replace(two, "%", "one", 1), "", "", "SOVEREIGN_REGION_CANONICAL_LABEL"},
		"the own region is not in it":     {"c", "one", strings.Replace(two, "%", "one", 1), "", "", "own region c is not in"},
		"a list that cannot be read":      {"a", "one", "[{", "", "", "SOVEREIGN_REGIONS_JSON"},
		"a region that leaves the folder": {"a", "one", `[{"cloudRegion":"a","provider":"one"},{"cloudRegion":"../b","provider":"one"}]`, "", "", "not the name of a region"},
	} {
		sov, err := readSovereign(map[string]string{"PROVIDER": c.provider, "SOVEREIGN_REGION_CANONICAL_LABEL": c.self, "SOVEREIGN_REGIONS_JSON": c.list})
		if c.err != "" {
			if err == nil || !strings.Contains(err.Error(), c.err) {
				t.Errorf("%s: %v, want an error that says %q", name, err, c.err)
			}
			continue
		}
		said := strings.Join(sov.said, "")
		if err != nil || strings.Join(sov.peers, " ") != c.peers || !strings.Contains(said, c.said) || (c.said == "") != (said == "") {
			t.Errorf("%s: %+v, %v", name, sov, err)
		}
	}
}

func TestUsage(t *testing.T) {
	for _, args := range [][]string{
		{"x"}, {"--pod", "p", "--bootstrap-credentials-secret", "no-namespace"}, {"--pod", "p/../q"}, {"--empty-limit", "10"},
	} {
		if _, err := Main(context.Background(), args, io.Discard); err == nil || err.Error() != usage {
			t.Errorf("%v: %v, want the usage", args, err)
		}
	}
}
