package command

import (
	"context"
	"encoding/base64"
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
	rs, err := peers(dir)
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

func TestPeersNoneAndBroken(t *testing.T) {
	dir := t.TempDir()
	if rs, err := peers(dir); err != nil || len(rs) != 0 {
		t.Errorf("a Sovereign of one region: %v, %v", rs, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "r.yaml"), []byte("contexts: []"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := peers(dir); err == nil {
		t.Error("a kubeconfig without a context was accepted: its region would be left out in silence")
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
