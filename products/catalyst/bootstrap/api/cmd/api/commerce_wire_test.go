package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes"
	kfake "k8s.io/client-go/kubernetes/fake"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/offer"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/audit"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/handler"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

// commerceTestFile is the embedded default offer, read from the file itself.
const commerceTestFile = "../../../../../../core/controllers/pkg/offer/default-offer.json"

// commerceTestOffer is the default offer as version n with the list price of
// plan.s set to price, and its content hash.
func commerceTestOffer(t *testing.T, n int64, price string) ([]byte, string) {
	t.Helper()
	raw, err := os.ReadFile(commerceTestFile)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	if n == 0 {
		return raw, m["content_hash"].(string)
	}
	m["version"], m["seller"], m["published_at"] = n, "t01.omani.works", "2026-12-01T08:00:00Z"
	m["packages"].([]any)[0].(map[string]any)["price_month"] = price
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	h, err := offer.Hash(b)
	if err != nil {
		t.Fatal(err)
	}
	m["content_hash"] = h
	if b, err = json.Marshal(m); err != nil {
		t.Fatal(err)
	}
	return b, h
}

func commerceTestCM(namespace string, body []byte) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "commerce-offer", Namespace: namespace},
		Data:       map[string]string{"offer.json": string(body)},
	}
}

// commerceTestUntil calls fn until it reports true, at most five seconds.
func commerceTestUntil(t *testing.T, what string, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !fn() {
		if time.Now().After(deadline) {
			t.Fatalf("%s: not within five seconds", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestOfferSourceStartsWhenTheClusterIsKnown(t *testing.T) {
	stop := make(chan struct{})
	defer close(stop)
	v7, _ := commerceTestOffer(t, 7, "2.590")
	var client kubernetes.Interface
	s := &offerSource{client: func() kubernetes.Interface { return client }, stop: stop}
	if cm, synced := s.CommerceOffer(); cm != nil || synced {
		t.Fatalf("without a cluster: %v, %v; want nil, false", cm, synced)
	}
	cs := kfake.NewSimpleClientset(commerceTestCM("catalyst-system", v7), commerceTestCM("other", []byte("{}")))
	client = cs
	var got *corev1.ConfigMap
	commerceTestUntil(t, "the ConfigMap is read", func() bool {
		cm, synced := s.CommerceOffer()
		got = cm
		return synced && cm != nil
	})
	if got.Namespace != "catalyst-system" || got.Data["offer.json"] != string(v7) {
		t.Fatalf("read %s/%s; want catalyst-system/commerce-offer with the published offer", got.Namespace, got.Name)
	}
	awaitWatch(t, cs.Actions, "configmaps", "catalyst-system")
	if err := cs.CoreV1().ConfigMaps("catalyst-system").Delete(context.Background(), "commerce-offer", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	commerceTestUntil(t, "the deletion is seen", func() bool {
		cm, synced := s.CommerceOffer()
		return synced && cm == nil
	})
}

// TestCommerceOfferRoute serves the route through the router, over an
// informer cache that holds one cluster: the committed offer while the
// ConfigMap is there, the default offer once it is gone.
func TestCommerceOfferRoute(t *testing.T) {
	t.Setenv("CATALYST_SELF_DEPLOYMENT_ID", "")
	t.Setenv("SOVEREIGN_FQDN", "")
	v7, h7 := commerceTestOffer(t, 7, "2.590")
	decoy, _ := commerceTestOffer(t, 9, "9.990")
	cs := kfake.NewSimpleClientset(commerceTestCM("catalyst-system", v7), commerceTestCM("other", decoy))
	f, err := k8scache.NewFactory(k8scache.Config{
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		Registry: k8scache.NewRegistry(),
		Clusters: []k8scache.ClusterRef{{ID: "c1", DynamicClient: dynamicfake.NewSimpleDynamicClient(runtime.NewScheme()), CoreClient: cs}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(f.Stop)
	if err := f.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	d := goldenDeps()
	d.h = &handler.Handler{}
	d.h.SetK8sCache(f, nil, "")
	r := buildRouter(d)
	get := func() *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/commerce/offer", nil))
		return rec
	}
	var rec *httptest.ResponseRecorder
	commerceTestUntil(t, "the route answers 200", func() bool {
		rec = get()
		return rec.Code == http.StatusOK
	})
	if rec.Body.String() != string(v7) || rec.Header().Get("ETag") != `"`+h7+`"` || rec.Header().Get("X-Offer-Version") != "7" {
		t.Fatalf("served ETag %s version %s; want the committed offer, ETag %q, version 7", rec.Header().Get("ETag"), rec.Header().Get("X-Offer-Version"), `"`+h7+`"`)
	}
	awaitWatch(t, cs.Actions, "configmaps", "catalyst-system")
	if err := cs.CoreV1().ConfigMaps("catalyst-system").Delete(context.Background(), "commerce-offer", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	def, h0 := commerceTestOffer(t, 0, "")
	commerceTestUntil(t, "the default offer is served once the ConfigMap is gone", func() bool {
		rec = get()
		return rec.Code == http.StatusOK && rec.Header().Get("ETag") == `"`+h0+`"`
	})
	if rec.Body.String() != string(def) || rec.Header().Get("X-Offer-Version") != "0" {
		t.Fatalf("served version %s; want the default offer byte for byte, version 0", rec.Header().Get("X-Offer-Version"))
	}
}

func TestCommerceOfferRouteWithoutTheCache(t *testing.T) {
	rec := httptest.NewRecorder()
	buildRouter(goldenDeps()).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/commerce/offer", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status %d without the informer cache; want 503", rec.Code)
	}
}

// commerceWriter fails the first failures commits with err and then
// succeeds.
type commerceWriter struct {
	failures int
	err      error
	calls    int
}

func (w *commerceWriter) Commit(_ context.Context, c gitwrite.Change) (gitwrite.Result, error) {
	w.calls++
	if w.calls <= w.failures {
		return gitwrite.Result{}, w.err
	}
	return gitwrite.Result{Commit: "c0ffee", Committed: true, Files: []gitwrite.FileResult{{Path: c.Files[0].Path, BlobSHA: "b10b"}}}, nil
}

func (w *commerceWriter) Read(context.Context, gitwrite.Scope, gitwrite.Repo, string) ([]byte, string, error) {
	return nil, "", gitwrite.ErrNotFound
}

func (w *commerceWriter) List(context.Context, gitwrite.Scope, gitwrite.Repo, string) ([]gitwrite.Entry, error) {
	return nil, nil
}

func TestEnsureOfferRetrying(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	ctx := context.Background()
	w := &commerceWriter{failures: 2, err: gitwrite.ErrUnavailable}
	if err := ensureOfferRetrying(ctx, log, intent.Deps{Git: w, FQDN: "t01.omani.works"}, time.Millisecond, 2*time.Millisecond); err != nil || w.calls != 3 {
		t.Fatalf("%v after %d commit calls; want nil after 3", err, w.calls)
	}
	w = &commerceWriter{failures: 1, err: gitwrite.ErrForbiddenPath}
	if err := ensureOfferRetrying(ctx, log, intent.Deps{Git: w, FQDN: "t01.omani.works"}, time.Millisecond, time.Millisecond); !errors.Is(err, gitwrite.ErrForbiddenPath) || w.calls != 1 {
		t.Fatalf("%v after %d commit calls; want ErrForbiddenPath after 1", err, w.calls)
	}
	w = &commerceWriter{}
	if err := ensureOfferRetrying(ctx, log, intent.Deps{Git: w, FQDN: ""}, time.Millisecond, time.Millisecond); !errors.Is(err, intent.ErrInvalid) || w.calls != 0 {
		t.Fatalf("%v after %d commit calls; want intent.ErrInvalid after none", err, w.calls)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	w = &commerceWriter{failures: 100, err: gitwrite.ErrUnavailable}
	if err := ensureOfferRetrying(cancelled, log, intent.Deps{Git: w, FQDN: "t01.omani.works"}, time.Hour, time.Hour); !errors.Is(err, context.Canceled) || w.calls != 1 {
		t.Fatalf("%v after %d commit calls; want context.Canceled after 1", err, w.calls)
	}
}

// TestOfferAudit: a refused offer event is one commerce-offer-refused event on the audit bus; with no bus only the log records it.
func TestOfferAudit(t *testing.T) {
	bus := audit.NewBus(audit.BusConfig{})
	offerAudit(bus)(context.Background(), "E1", "the offer has no package")
	offerAudit(nil)(context.Background(), "E2", "no bus")
	if ev := bus.List("", nil, 0); len(ev) != 1 || ev[0].AuditType != "commerce-offer-refused" || ev[0].Actor != "catalyst-api" || ev[0].Result != "error" || ev[0].Detail != "offer event E1: the offer has no package" {
		t.Fatalf("the audit bus holds %+v; want one commerce-offer-refused event of E1", ev)
	}
}

func TestStartCommerceNeedsTheGitConfiguration(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	env := map[string]string{"CATALYST_GITEA_URL": "http://gitea.invalid", "SOVEREIGN_FQDN": "t01.omani.works"}
	if startCommerce(context.Background(), log, func(k string) string { return env[k] }, nil) {
		t.Fatal("started without CATALYST_OPENBAO_ADDR")
	}
}

// TestBuildRouter_StartsTheOfferConsumer starts the API's composition (the
// router registers the commerce routes, which start the commerce wiring) with
// the bus of CATALYST_NATS_URL: the durable consumer catalyst-api-offer is
// registered on CATALYST_ORG and takes a published offer, which it does not
// acknowledge while Git cannot be reached.
func TestBuildRouter_StartsTheOfferConsumer(t *testing.T) {
	bin := filepath.Join(os.TempDir(), "offer-consumer-nats-server-2.10.16", "nats-server")
	if _, err := os.Stat(bin); err != nil {
		cmd := exec.Command("go", "install", "github.com/nats-io/nats-server/v2@v2.10.16")
		cmd.Dir, cmd.Env = os.TempDir(), append(os.Environ(), "GOBIN="+filepath.Dir(bin), "GOFLAGS=", "GOWORK=off")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("go install nats-server: %v\n%s", err, out)
		}
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	url, port := "nats://"+l.Addr().String(), fmt.Sprint(l.Addr().(*net.TCPAddr).Port)
	_ = l.Close()
	srv := &exec.Cmd{Path: bin, Args: []string{bin, "-js", "-a", "127.0.0.1", "-p", port, "-sd", t.TempDir()}}
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Process.Kill(); _ = srv.Wait() })
	nc, err := nats.Connect(url, nats.RetryOnFailedConnect(true))
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	js, _ := jetstream.New(nc)
	ctx := context.Background()
	commerceTestUntil(t, "the stream is created", func() bool {
		_, err := js.CreateStream(ctx, jetstream.StreamConfig{Name: "CATALYST_ORG", Subjects: []string{"catalyst.>"}})
		return err == nil
	})
	for k, v := range map[string]string{"CATALYST_NATS_URL": url, "CATALYST_GITEA_URL": "http://127.0.0.1:1", "CATALYST_OPENBAO_ADDR": "http://127.0.0.1:1", "SOVEREIGN_FQDN": "t01.omani.works", "CATALYST_SELF_DEPLOYMENT_ID": ""} {
		t.Setenv(k, v)
	}
	buildRouter(goldenDeps())
	commerceTestUntil(t, "the consumer "+intent.OfferDurable+" is registered", func() bool {
		_, err := js.Consumer(ctx, "CATALYST_ORG", intent.OfferDurable)
		return err == nil
	})
	doc, _ := commerceTestOffer(t, 1, "2.490")
	var head struct {
		Hash string `json:"content_hash"`
	}
	_ = json.Unmarshal(doc, &head)
	data, _ := json.Marshal(map[string]any{"version": 1, "contentHash": head.Hash, "document": json.RawMessage(doc)})
	ce, _ := json.Marshal(map[string]any{"specversion": "1.0", "id": "E1", "type": "io.openova." + intent.OfferSubject, "source": "chargeback/t01.omani.works",
		"time": time.Now().UTC(), "datacontenttype": "application/json", "data": json.RawMessage(data)})
	if _, err := js.Publish(ctx, intent.OfferSubject, ce); err != nil {
		t.Fatal(err)
	}
	commerceTestUntil(t, "the consumer takes the event and does not acknowledge it", func() bool {
		c, err := js.Consumer(ctx, "CATALYST_ORG", intent.OfferDurable)
		return err == nil && c.CachedInfo().Delivered.Stream == 1 && c.CachedInfo().AckFloor.Stream == 0
	})
}
