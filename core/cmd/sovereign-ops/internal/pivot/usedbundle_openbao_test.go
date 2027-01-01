package pivot

// The custody bundle in a real OpenBao of the version the platform's chart
// pins. The test runs where REAL_OPENBAO=required, against the empty server at
// BAO_ADDR with the root token BAO_TOKEN; it then fails, and never skips, when
// that server is missing. Elsewhere it skips, so that no test writes to an
// OpenBao somebody else named in the environment.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/controllers/pkg/custodybundle"
)

// opsPolicy is what the chart's policy sovereign-ops grants on the bundle: the
// very rules of its template, so that a right missing there fails here.
func opsPolicy(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(repoRoot, "platform/openbao/chart/templates/_config.tpl"))
	must(t, err)
	_, policy, found := strings.Cut(string(raw), `{{- define "openbao.policy.sovereign-ops" -}}`)
	policy, _, ended := strings.Cut(policy, "{{- define ")
	rules := regexp.MustCompile(`(?s)path "\{\{ \.kv \}\}/(?:data|metadata)/catalyst/tofu-phase0-archive[^"]*" \{.*?\n\}`).FindAllString(policy, -1)
	if !found || !ended || len(rules) == 0 {
		t.Fatal("the chart's policy sovereign-ops names no path of the custody bundle")
	}
	return strings.ReplaceAll(strings.Join(rules, "\n"), "{{ .kv }}", kvMount)
}

// handOver writes to the store as the hand-over does; left is the number of
// writes it makes before it ends, below 0 for no end.
type handOver struct {
	*bao
	left int
}

var errEnded = errors.New("the writer ended")

func (s *handOver) Get(ctx context.Context, path string) (map[string]any, error) {
	return s.get(ctx, path)
}

func (s *handOver) Put(ctx context.Context, path string, data map[string]any) error {
	if s.left == 0 {
		return errEnded
	}
	s.left--
	return s.put(ctx, path, data)
}

func TestCustodyBundleInARealOpenBao(t *testing.T) {
	if os.Getenv("REAL_OPENBAO") != "required" {
		t.Skip("REAL_OPENBAO is not required")
	}
	ctx := context.Background()
	root := &bao{addr: os.Getenv("BAO_ADDR"), token: os.Getenv("BAO_TOKEN"), client: http.DefaultClient}
	if root.addr == "" || root.token == "" {
		t.Fatal("REAL_OPENBAO=required without BAO_ADDR and BAO_TOKEN")
	}
	health, err := root.call(ctx, http.MethodGet, "sys/health", nil)
	must(t, err)
	var server struct{ Version string }
	must(t, json.Unmarshal(health, &server))
	values, err := os.ReadFile(filepath.Join(repoRoot, "platform/openbao/chart/values.yaml"))
	must(t, err)
	if server.Version == "" || !strings.Contains(string(values), `tag: "`+server.Version+`"`) {
		t.Fatalf("the server is OpenBao %q, which the chart does not pin", server.Version)
	}

	policy, err := json.Marshal(map[string]string{"policy": opsPolicy(t)})
	must(t, err)
	_, err = root.call(ctx, http.MethodPost, "sys/policies/acl/bundle-ops", policy)
	must(t, err)
	made, err := root.call(ctx, http.MethodPost, "auth/token/create", []byte(`{"policies":["bundle-ops"],"no_default_policy":true}`))
	must(t, err)
	var login struct {
		Auth struct {
			ClientToken string `json:"client_token"`
		}
	}
	must(t, json.Unmarshal(made, &login))
	reader := &bao{addr: root.addr, token: login.Auth.ClientToken, client: root.client}

	w := newWorld(t, "huawei", "supplied")
	parts := len(inParts(t, w))
	files, err := custodybundle.Files(ctx, w.kv[custodyPath], w.get)
	must(t, err)
	fields := map[string]any{"deploymentId": deployment}
	read := func() (map[string]string, error) {
		index, err := reader.get(ctx, custodyPath)
		if err != nil {
			return nil, err
		}
		return custodybundle.Files(ctx, index, reader.get)
	}

	// The writer ends halfway: some parts are there and no reader takes them.
	if err := custodybundle.Write(ctx, &handOver{root, parts - 1}, fields, files); !errors.Is(err, errEnded) {
		t.Fatalf("the write that ended halfway says %v", err)
	}
	if names, err := reader.list(ctx, custodyPath); err != nil || len(names) != 1 {
		t.Fatalf("the ended write left the folders %v (%v), want one", names, err)
	}
	if got, err := read(); err == nil {
		t.Errorf("the reader takes %d files of a write that ended halfway", len(got))
	}
	// The repeat makes it whole, and it is read back as it was.
	must(t, custodybundle.Write(ctx, &handOver{root, -1}, fields, files))
	if got, err := read(); err != nil || !reflect.DeepEqual(got, files) {
		t.Fatalf("the bundle is not read back whole: %d of %d files, %v", len(got), len(files), err)
	}
	// A second hand-over leaves the parts of the first one behind it.
	files["later.txt"] = "bGF0ZXI="
	must(t, custodybundle.Write(ctx, &handOver{root, -1}, fields, files))
	// One part less, and the reader refuses it.
	index, err := reader.get(ctx, custodyPath)
	must(t, err)
	digest, _ := index["sha256"].(string)
	must(t, root.remove(ctx, custodyPath+"/"+digest+"/000"))
	if _, err := read(); err == nil {
		t.Error("the reader takes a bundle with a part missing")
	}
	// The removal leaves nothing, and its repeat finds nothing to do.
	must(t, root.put(ctx, "catalyst/other", map[string]any{"a": "1"}))
	for range 2 {
		must(t, custodybundle.Remove(ctx, bundleStore{reader}))
	}
	if out, err := root.call(ctx, http.MethodGet, kvMount+"/metadata/catalyst/?list=true", nil); err != nil || strings.Contains(string(out), "tofu-phase0-archive") || !strings.Contains(string(out), `"other"`) {
		t.Errorf("after the removal the store holds %s (%v)", out, err)
	}
}
