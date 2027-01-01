package handler

// The archive of the work folders on its way into the child's OpenBao: a
// deployment on two providers fills more than the store takes for one entry.

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/openova-io/openova/core/controllers/pkg/custodybundle"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/openbao"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providergroup"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// baoMaxEntry is max_entry_size of the store's Raft storage, its default.
const baoMaxEntry = 1 << 20

const archiveEntry = "/v1/secret/data/" + custodybundle.Path

// fakeBaoKV is a KV-v2 engine that takes no entry over baoMaxEntry and refuses
// one with the words of the real store.
type fakeBaoKV struct {
	mu      sync.Mutex
	entries map[string]json.RawMessage
	writes  []string
	refuse  func(path string) bool
}

func (f *fakeBaoKV) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Method == http.MethodGet {
		data, ok := f.entries[r.URL.Path]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"errors":[]}`)
			return
		}
		_, _ = fmt.Fprintf(w, `{"data":{"data":%s}}`, data)
		return
	}
	raw, _ := io.ReadAll(r.Body)
	var body struct {
		Data json.RawMessage `json:"data"`
	}
	_ = json.Unmarshal(raw, &body)
	if len(body.Data) >= baoMaxEntry-256 || (f.refuse != nil && f.refuse(r.URL.Path)) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, `{"errors":["put failed due to value being too large"]}`)
		return
	}
	if f.entries == nil {
		f.entries = map[string]json.RawMessage{}
	}
	f.entries[r.URL.Path] = body.Data
	f.writes = append(f.writes, r.URL.Path)
	w.WriteHeader(http.StatusNoContent)
}

// entry is one stored value, nil when there is none.
func (f *fakeBaoKV) entry(path string) map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out map[string]any
	_ = json.Unmarshal(f.entries["/v1/secret/data/"+path], &out)
	return out
}

func (f *fakeBaoKV) client(t *testing.T) *openbao.Client {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	c := openbao.New(srv.URL, "test-token")
	c.HTTP = srv.Client()
	return c
}

func (f *fakeBaoKV) files(t *testing.T) map[string]string {
	t.Helper()
	files, err := custodybundle.Files(context.Background(), f.entry(custodybundle.Path),
		func(_ context.Context, path string) (map[string]any, error) { return f.entry(path), nil })
	if err != nil {
		t.Fatalf("the stored archive is not read back: %v", err)
	}
	return files
}

// twoProviderArchive is the archive of a deployment on two providers, built by
// the parent's own code from two work folders with the real modules in them.
func twoProviderArchive(t *testing.T) map[string]string {
	t.Helper()
	root := t.TempDir()
	dep := s5Dep("dep-two", true)
	for dir, module := range map[string]string{dep.ID: "huawei", dep.ID + "~r1": "aws"} {
		dst := filepath.Join(root, dir)
		if err := os.CopyFS(dst, os.DirFS(filepath.Join(provisioner.ProvidersDir, module))); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dst, "terraform.tfstate"), []byte(`{"version":4,"lineage":"`+dir+`"}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	archive, err := buildTofuArchive(filepath.Join(root, dep.ID))
	if err != nil {
		t.Fatal(err)
	}
	if err := providergroup.AddArchives(archive, root, dep.ID, dep.Request, buildTofuArchive); err != nil {
		t.Fatal(err)
	}
	return archive
}

func size(t *testing.T, files map[string]string) int {
	t.Helper()
	raw, err := json.Marshal(files)
	if err != nil {
		t.Fatal(err)
	}
	return len(raw)
}

func sendArchive(t *testing.T, h *Handler, files map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(tofuArchiveRequest{
		DeploymentID: "dep-two", SovereignFQDN: "two.example", CapturedAt: "2026-05-01T00:00:00Z",
		Files: files, ReleaseToken: "the-release-token",
	})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	h.ReceiveTofuArchive(rec, httptest.NewRequest(http.MethodPost, "/api/v1/handover/tofu-archive", bytes.NewReader(body)))
	return rec
}

// handedOverChild is a child whose mark and whose engine starts can be read.
func handedOverChild(t *testing.T, bao *fakeBaoKV) (h *Handler, marked func() bool, starts chan string) {
	t.Helper()
	h = newTestHandler(t)
	h.SetOpenBao(bao.client(t))
	deps := &cutoverDeps{ns: "catalyst", core: fake.NewSimpleClientset(&corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: defaultCutoverStatusConfigMap, Namespace: "catalyst"},
	})}
	h.SetCutoverDepsFactory(func() (*cutoverDeps, error) { return deps, nil })
	starts = make(chan string, 8)
	h.spawnCutoverEngineFn = func(_ context.Context, _ *cutoverDeps, source string) (cutoverSpawnResult, error) {
		starts <- source
		return cutoverSpawnResult{outcome: cutoverSpawnStarted}, nil
	}
	return h, func() bool { ok, _ := h.sovereignHandedOver(context.Background()); return ok }, starts
}

func TestTofuArchive_OfTwoProvidersIsStoredAndReadBackWhole(t *testing.T) {
	archive := twoProviderArchive(t)
	today := size(t, archive)
	t.Logf("the archive of two providers without their states: %d files, %d bytes", len(archive), today)
	if today <= baoMaxEntry {
		t.Fatalf("the archive has %d bytes and fits one entry: this test proves nothing", today)
	}
	// Two more regions and their states: three times today's archive.
	for i := 0; size(t, archive) < 3*today; i++ {
		archive[fmt.Sprintf("dep-two~r%d/terraform.tfstate", i+2)] =
			base64.StdEncoding.EncodeToString(bytes.Repeat([]byte(fmt.Sprintf("resource %d;", i)), 40<<10))
	}

	bao := &fakeBaoKV{}
	h, marked, starts := handedOverChild(t, bao)
	if rec := sendArchive(t, h, archive); rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	if !reflect.DeepEqual(bao.files(t), archive) {
		t.Fatal("the archive read back is not the one that was sent")
	}
	if bao.writes[len(bao.writes)-1] != archiveEntry {
		t.Fatal("the index is not the last write")
	}
	if !marked() {
		t.Fatal("the installation is not marked handed over")
	}
	select {
	case <-starts:
	case <-time.After(5 * time.Second):
		t.Fatal("the engine did not start")
	}

	// A repeat of the hand-over ends the same: no part again, no second start.
	bao.writes = nil
	if rec := sendArchive(t, h, archive); rec.Code != http.StatusOK {
		t.Fatalf("repeat: status %d: %s", rec.Code, rec.Body.String())
	}
	if !reflect.DeepEqual(bao.writes, []string{archiveEntry}) {
		t.Fatalf("the repeat wrote %d entries, not only the index", len(bao.writes))
	}
	if !reflect.DeepEqual(bao.files(t), archive) {
		t.Fatal("after the repeat the archive is not whole")
	}
	select {
	case <-starts:
		t.Fatal("the repeat started the engine again")
	case <-time.After(100 * time.Millisecond):
	}
}

// The hand-over goes the same way with an archive whose variables hold the key
// of the cloud and with one whose variables hold none: the parent builds it, the
// child stores it whole, is marked handed over and starts the engine.
func TestTofuArchive_WithAndWithoutTheKeyOfTheCloud(t *testing.T) {
	for name, vars := range map[string]string{
		"with the key": `{"huawei_access_key":"fixture-ak","huawei_secret_key":"fixture-sk","regions":[]}`,
		"without":      `{"regions":[]}`,
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			for file, body := range map[string]string{"tofu.auto.tfvars.json": vars, "terraform.tfstate": `{"version":4,"lineage":"dep-two"}`} {
				if err := os.WriteFile(filepath.Join(dir, file), []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			archive, err := buildTofuArchive(dir)
			if err != nil {
				t.Fatal(err)
			}
			bao := &fakeBaoKV{}
			h, marked, starts := handedOverChild(t, bao)
			if rec := sendArchive(t, h, archive); rec.Code != http.StatusOK {
				t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
			}
			if got, _ := base64.StdEncoding.DecodeString(bao.files(t)["tofu.auto.tfvars.json"]); string(got) != vars || !marked() {
				t.Fatalf("the child holds other variables than the parent sent, or is not marked handed over (%v)", marked())
			}
			select {
			case <-starts:
			case <-time.After(5 * time.Second):
				t.Fatal("the engine did not start")
			}
		})
	}
}

func TestTofuArchive_AFailedWriteIsAnErrorAndNoHandOver(t *testing.T) {
	archive := twoProviderArchive(t)
	parts := 0
	for name, refuse := range map[string]func(string) bool{
		"a part": func(p string) bool {
			if p != archiveEntry {
				parts++
			}
			return parts == 3
		},
		"the index": func(p string) bool { return p == archiveEntry },
	} {
		t.Run(name, func(t *testing.T) {
			bao := &fakeBaoKV{refuse: refuse}
			h, marked, starts := handedOverChild(t, bao)
			rec := sendArchive(t, h, archive)
			if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), "put failed due to value being too large") {
				t.Fatalf("status %d without the store's own words: %s", rec.Code, rec.Body.String())
			}
			if bao.entry(custodybundle.Path) != nil {
				t.Fatal("a half-written archive has an index")
			}
			if marked() {
				t.Fatal("the installation is marked handed over without its archive")
			}
			select {
			case <-starts:
				t.Fatal("the engine started without the archive")
			case <-time.After(100 * time.Millisecond):
			}
			// The parent sends again and the store answers.
			bao.refuse = nil
			if rec := sendArchive(t, h, archive); rec.Code != http.StatusOK || !marked() {
				t.Fatalf("the repeat: status %d, marked %v", rec.Code, marked())
			}
			if !reflect.DeepEqual(bao.files(t), archive) {
				t.Fatal("after the repeat the archive is not whole")
			}
		})
	}
}

// The parent's log says why the child refused, at each attempt and at the end.
func TestPostTofuArchive_LogsTheChildsOwnWords(t *testing.T) {
	t.Setenv("CATALYST_HANDOVER_EXPORT_BUDGET_SECONDS", "1")
	t.Setenv("CATALYST_HANDOVER_EXPORT_MAX_BACKOFF_SECONDS", "0.05")
	const words = "seal archive: put failed due to value being too large"
	for status, want := range map[int]int{http.StatusBadGateway: 3, http.StatusBadRequest: 1} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, status, tofuArchiveResponse{Error: words})
		}))
		var logged bytes.Buffer
		h := NewWithPDM(slog.New(slog.NewTextHandler(&logged, nil)), &fakePDM{})
		h.postTofuArchiveWithRetry(&http.Client{Timeout: 5 * time.Second, Transport: newRoundTripperToServer(srv)},
			"https://api.x.example/api/v1/handover/tofu-archive", []byte(`{}`), "d")
		srv.Close()
		if n := strings.Count(logged.String(), words); n < want {
			t.Errorf("status %d: the child's words stand %d times in the parent's log, want at least %d:\n%.600s", status, n, want, logged.String())
		}
		if status >= 500 && !strings.Contains(logged.String(), "level=ERROR msg=\"tofu-archive-export: gave up") {
			t.Errorf("no error line at the end of the budget")
		}
	}
}
