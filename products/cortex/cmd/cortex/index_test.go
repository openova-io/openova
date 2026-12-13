package main

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/openova-io/openova/products/cortex/internal/httpapi"
	"github.com/openova-io/openova/products/cortex/internal/ingest"
	"github.com/openova-io/openova/products/cortex/internal/jobs"
	"github.com/openova-io/openova/products/cortex/internal/store"
)

// fakeIndex reports the definitions it is given, each claim made of it, and its close.
type fakeIndex struct {
	ingest.IndexStore
	jobs.Queue
	httpapi.RunStore
	applied chan []store.SourceDefinition
	claimed chan struct{}
	closed  chan struct{}
	started chan string // the sources whose sync was started; nil: none is expected
}

func (f *fakeIndex) BeginRun(context.Context, string, string, time.Duration) (bool, error) {
	return false, nil
}
func (f *fakeIndex) StartSync(_ context.Context, id string) (string, error) {
	f.started <- id
	return "job-1", nil
}
func (f *fakeIndex) Ping(context.Context) error { return nil }
func (f *fakeIndex) Close()                     { close(f.closed) }
func (f *fakeIndex) ApplyDefinitions(_ context.Context, defs []store.SourceDefinition) error {
	f.applied <- defs
	return nil
}
func (f *fakeIndex) Claim(context.Context, time.Duration) (*store.Job, error) {
	select {
	case f.claimed <- struct{}{}:
	default:
	}
	return nil, nil
}
func (f *fakeIndex) NextDue(context.Context) (time.Duration, bool, error) { return 0, false, nil }
func (f *fakeIndex) Listen(ctx context.Context, fn func(string)) error {
	fn("")
	<-ctx.Done()
	return nil
}

func indexFlags(t *testing.T, more ...string) []string {
	return append([]string{"index", "--database-dir", dbDir(t), "--embed-alias", "embed-default",
		"--embed-dimensions", "1024", "--originals-dir", t.TempDir(), "--namespace", "acme-ai", "--health-listen", "127.0.0.1:0"}, more...)
}

// TestIndexServesAndStops runs the index process against a fake cluster that holds the
// definitions: it applies them, runs a claim pass and answers its health paths.
func TestIndexServesAndStops(t *testing.T) {
	db := &fakeIndex{applied: make(chan []store.SourceDefinition, 4), claimed: make(chan struct{}, 1), closed: make(chan struct{})}
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "acme-ai", Name: "cortex-definitions"}, Data: map[string]string{
		"definitions.yaml": "sources: [{id: hr, title: HR, connector: {type: upload}, access: {readers: [], managers: ['group:a']}}]"}}
	ctx, cancel := context.WithCancel(context.Background())
	health := make(chan net.Addr, 1)
	opened := make(chan string, 1)
	done := make(chan int, 1)
	var out bytes.Buffer
	go func() {
		done <- run(ctx, indexFlags(t), &out, deps{openBucket: bucket,
			kube:      func() (kubernetes.Interface, error) { return fake.NewSimpleClientset(cm), nil },
			openIndex: func(_ context.Context, u string, _ int) (indexDB, error) { opened <- u; return db, nil },
			listening: func(_, h net.Addr) { health <- h }})
	}()
	select {
	case defs := <-db.applied:
		if len(defs) != 1 || defs[0].ID != "hr" || defs[0].Connector != "upload" {
			t.Fatalf("applied %+v", defs)
		}
	case <-time.After(20 * time.Second):
		t.Fatalf("the definitions were not applied:\n%s", &out)
	}
	if u := <-opened; u != dbURL("cortex-index") {
		t.Fatalf("opened %q, want %q", u, dbURL("cortex-index"))
	}
	h := <-health
	for path, want := range map[string]int{"/readyz": 200, "/healthz": 200, "/v1/sources": 404} {
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://"+h.String()+path, nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("%s: %d, want %d", path, resp.StatusCode, want)
		}
	}
	select {
	case <-db.claimed:
	case <-time.After(10 * time.Second):
		t.Fatal("no claim pass ran")
	}
	cancel()
	if code := <-done; code != 0 {
		t.Fatalf("exit code %d:\n%s", code, &out)
	}
	select {
	case <-db.closed:
	default:
		t.Fatal("the database was not closed")
	}
}

// TestIndexServesTheInternalRoutes: with --fetch-image the index process serves the result route
// and the schedule route on --results-listen, both refusing a call without a token, and counts
// both routes' refusals on /metrics. The schedule route takes the token of the service account
// <release>-schedule from a pod of the source's own CronJob <release>-sync-<hash>, and refuses
// the fetch service account's token and a pod of another source's CronJob.
func TestIndexServesTheInternalRoutes(t *testing.T) {
	db := &fakeIndex{applied: make(chan []store.SourceDefinition, 4), claimed: make(chan struct{}, 1), closed: make(chan struct{}),
		started: make(chan string, 4)}
	key := newKey(t)
	ctx, cancel := context.WithCancel(context.Background())
	addrs := make(chan [2]net.Addr, 1)
	done := make(chan int, 1)
	var out bytes.Buffer
	go func() {
		done <- run(ctx, indexFlags(t, "--fetch-image", "ghcr.io/x/cortex-fetch:1", "--release", "cortex",
			"--fetch-results-url", "http://cortex-results:9091", "--results-listen", "127.0.0.1:0"), &out, deps{openBucket: bucket,
			kube:      func() (kubernetes.Interface, error) { return fake.NewSimpleClientset(), nil },
			keys:      func(context.Context) ([]byte, error) { return keySet(key), nil },
			openIndex: func(context.Context, string, int) (indexDB, error) { return db, nil },
			listening: func(r, h net.Addr) { addrs <- [2]net.Addr{r, h} }})
	}()
	var a [2]net.Addr
	select {
	case a = <-addrs:
	case code := <-done:
		t.Fatalf("exit code %d:\n%s", code, &out)
	}
	call := func(method, url, token string) (int, string) {
		req, _ := http.NewRequestWithContext(context.Background(), method, url, nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	for _, p := range []string{httpapi.ResultsPath, "/internal/v1/sources/docs/sync"} {
		if code, body := call(http.MethodPost, "http://"+a[0].String()+p, ""); code != http.StatusForbidden || !strings.Contains(body, `"refused"`) {
			t.Errorf("POST %s: %d %s", p, code, body)
		}
	}
	// A projected token of the cluster's issuer for the internal audience, bound to pod.
	projected := func(account, pod string) string {
		return sign(t, key, map[string]any{"iss": "https://kubernetes.default.svc.cluster.local", "aud": []string{httpapi.FetchAudience},
			"sub": "system:serviceaccount:acme-ai:" + account, "iat": time.Now().Unix(), "exp": time.Now().Add(10 * time.Minute).Unix(),
			"kubernetes.io": map[string]any{"namespace": "acme-ai", "pod": map[string]string{"name": pod}}})
	}
	// cortex-sync-46b42b4229 is the CronJob of the source docs, as the chart names it.
	docs := "cortex-sync-46b42b4229-29412360-q8x2m"
	for _, c := range []struct {
		name, token string
		code        int
		body        string
	}{
		{"the fetch service account in the source's own pod", projected("cortex-fetch", docs), http.StatusForbidden, `"refused"`},
		{"the schedule service account in a pod of another source's CronJob", projected("cortex-schedule", httpapi.CronJobName("cortex-sync-", "hr")+"-29412360-q8x2m"), http.StatusForbidden, `"refused"`},
		{"the schedule service account in the source's own pod", projected("cortex-schedule", docs), http.StatusAccepted, `"job-1"`},
	} {
		if code, body := call(http.MethodPost, "http://"+a[0].String()+"/internal/v1/sources/docs/sync", c.token); code != c.code || !strings.Contains(body, c.body) {
			t.Errorf("%s: %d %s", c.name, code, body)
		}
	}
	select {
	case id := <-db.started:
		if id != "docs" {
			t.Errorf("the sync of %q was started, want docs", id)
		}
	default:
		t.Error("the sync of docs was not started")
	}
	if len(db.started) != 0 {
		t.Errorf("%d more syncs were started", len(db.started))
	}
	_, metrics := call(http.MethodGet, "http://"+a[1].String()+"/metrics", "")
	for _, line := range []string{`cortex_fetch_results_refused_total{reason="token"} 1`, `cortex_schedule_sync_refused_total{reason="token"} 1`,
		`cortex_schedule_sync_refused_total{reason="subject"} 1`, `cortex_schedule_sync_refused_total{reason="pod"} 1`} {
		if !strings.Contains(metrics, line) {
			t.Errorf("/metrics lacks %s:\n%s", line, metrics)
		}
	}
	cancel()
	if code := <-done; code != 0 {
		t.Fatalf("exit code %d:\n%s", code, &out)
	}
}
