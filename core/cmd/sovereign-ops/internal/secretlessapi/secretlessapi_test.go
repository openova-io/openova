package secretlessapi

import (
	"context"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
)

const token = "the-token-of-the-pod"

// apiServer stands in for the Kubernetes API under Roles that name no Secret:
// every request for one is refused, a list and a watch of ConfigMaps answers.
type apiServer struct {
	mu      sync.Mutex
	secrets []string
	bearer  map[string]bool
}

func (a *apiServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	a.bearer[r.Header.Get("Authorization")] = true
	secret := strings.Contains(r.URL.Path, "/secrets")
	if secret {
		a.secrets = append(a.secrets, r.Method+" "+r.URL.Path)
	}
	a.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch {
	case secret:
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"Forbidden","code":403}`)
	case r.URL.Query().Get("watch") != "":
		_, _ = io.WriteString(w, `{"type":"ADDED","object":{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"later","namespace":"acme","resourceVersion":"8"}}}`+"\n")
		_ = http.NewResponseController(w).Flush()
		<-r.Context().Done()
	case r.Method == http.MethodPost:
		body, _ := io.ReadAll(r.Body)
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write(body)
	default:
		_, _ = io.WriteString(w, `{"apiVersion":"v1","kind":"ConfigMapList","metadata":{"resourceVersion":"7"},"items":[{"metadata":{"name":"first","namespace":"acme"}}]}`)
	}
}

func (a *apiServer) secretRequests() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.secrets...)
}

// client is a client of the subcommand's address, which stands before api.
func client(t *testing.T, contentType string) (*kubernetes.Clientset, *apiServer, string) {
	t.Helper()
	api := &apiServer{bearer: map[string]bool{}}
	upstream := httptest.NewServer(api)
	t.Cleanup(upstream.Close)
	h, err := Handler(&rest.Config{Host: upstream.URL, BearerToken: token}, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatal(err)
	}
	front := httptest.NewServer(h)
	t.Cleanup(front.Close)
	c, err := kubernetes.NewForConfig(&rest.Config{Host: front.URL, ContentConfig: rest.ContentConfig{ContentType: contentType, AcceptContentTypes: contentType}})
	if err != nil {
		t.Fatal(err)
	}
	return c, api, front.URL
}

// The reason for the subcommand: an informer on Secrets syncs on an empty list
// although the API refuses every Secret, and the informer beside it sees what
// the API server holds and sends.
func TestInformerOnSecretsSyncsWithoutTheRight(t *testing.T) {
	for _, contentType := range []string{"application/json", "application/vnd.kubernetes.protobuf,application/json"} {
		for _, namespace := range []string{"acme", metav1.NamespaceAll} {
			t.Run(contentType+"/"+namespace, func(t *testing.T) {
				c, api, _ := client(t, contentType)
				f := informers.NewSharedInformerFactoryWithOptions(c, 0, informers.WithNamespace(namespace))
				secrets, configMaps := f.Core().V1().Secrets().Informer(), f.Core().V1().ConfigMaps().Informer()
				ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
				defer cancel()
				f.Start(ctx.Done())
				if !cache.WaitForCacheSync(ctx.Done(), secrets.HasSynced, configMaps.HasSynced) {
					t.Fatal("an informer never synced")
				}
				if n := len(secrets.GetStore().List()); n != 0 {
					t.Errorf("%d Secrets", n)
				}
				for len(configMaps.GetStore().List()) != 2 {
					select {
					case <-ctx.Done():
						t.Fatalf("ConfigMaps %v, want the listed one and the one the watch sends", configMaps.GetStore().ListKeys())
					case <-time.After(10 * time.Millisecond):
					}
				}
				if got := api.secretRequests(); len(got) != 0 {
					t.Errorf("the API server was asked for Secrets: %v", got)
				}
			})
		}
	}
}

// A newer client asks for the list inside the watch.
func TestWatchListOfSecretsSyncs(t *testing.T) {
	c, api, _ := client(t, "application/json")
	store := cache.NewStore(cache.MetaNamespaceKeyFunc)
	r := cache.NewReflector(cache.NewListWatchFromClient(c.CoreV1().RESTClient(), "secrets", "acme", fields.Everything()), &corev1.Secret{}, store, 0)
	yes := true
	r.UseWatchList = &yes
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	go r.Run(ctx.Done())
	for r.LastSyncResourceVersion() != resourceVersion {
		select {
		case <-ctx.Done():
			t.Fatal("the reflector never synced")
		case <-time.After(10 * time.Millisecond):
		}
	}
	if got := api.secretRequests(); len(store.List()) != 0 || len(got) != 0 {
		t.Errorf("store %v, requests %v", store.ListKeys(), got)
	}
}

// One Secret by name, a write of a Secret and its metadata are the API server's
// to refuse: the subcommand hides no refusal.
func TestEveryOtherSecretRequestIsTheAPIServers(t *testing.T) {
	c, api, front := client(t, "application/json")
	ctx := t.Context()
	if _, err := c.CoreV1().Secrets("acme").Get(ctx, "x", metav1.GetOptions{}); !apierrors.IsForbidden(err) {
		t.Errorf("get: %v", err)
	}
	if _, err := c.CoreV1().Secrets("acme").Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "x"}}, metav1.CreateOptions{}); !apierrors.IsForbidden(err) {
		t.Errorf("create: %v", err)
	}
	if err := c.CoreV1().Secrets("acme").DeleteCollection(ctx, metav1.DeleteOptions{}, metav1.ListOptions{}); !apierrors.IsForbidden(err) {
		t.Errorf("deletecollection: %v", err)
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, front+"/api/v1/namespaces/acme/secrets", nil)
	req.Header.Set("Accept", "application/json;as=PartialObjectMetadataList;g=meta.k8s.io;v=v1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("metadata list: %s", resp.Status)
	}
	if got := api.secretRequests(); len(got) != 4 {
		t.Errorf("the API server saw %v", got)
	}
}

func TestOtherRequestsGoOnUnderTheToken(t *testing.T) {
	c, api, _ := client(t, "application/json")
	got, err := c.CoreV1().ConfigMaps("acme").Create(t.Context(), &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "made"}, Data: map[string]string{"k": "v"}}, metav1.CreateOptions{})
	if err != nil || got.Name != "made" || got.Data["k"] != "v" {
		t.Fatalf("%v, %v", got, err)
	}
	if len(api.bearer) != 1 || !api.bearer["Bearer "+token] {
		t.Error("a request did not carry the ServiceAccount's token")
	}
}

func TestAWatchEndsAtItsTime(t *testing.T) {
	c, _, _ := client(t, "application/json")
	one := int64(1)
	w, err := c.CoreV1().Secrets("acme").Watch(t.Context(), metav1.ListOptions{TimeoutSeconds: &one})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case e, open := <-w.ResultChan():
		if open {
			t.Errorf("event %v", e)
		}
	case <-time.After(10 * time.Second):
		t.Error("the watch is open after its time")
	}
}

func TestServeEndsWithOpenWatches(t *testing.T) {
	free := func() string {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = l.Close() }()
		return l.Addr().String()
	}
	listen, health := free(), free()
	h, err := Handler(&rest.Config{Host: "http://127.0.0.1:1"}, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ended := make(chan error, 1)
	go func() { ended <- serve(ctx, listen, h, health) }()
	for i := 0; ; i++ {
		resp, err := http.Get("http://" + health + "/healthz")
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatal(resp.Status)
			}
			break
		}
		if i > 200 {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	resp, err := http.Get("http://" + listen + "/api/v1/secrets?watch=true")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	cancel()
	select {
	case err := <-ended:
		if err != nil {
			t.Errorf("ended with %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("still serving")
	}
	if _, err := io.Copy(io.Discard, resp.Body); errors.Is(err, context.DeadlineExceeded) {
		t.Error(err)
	}
}

func TestOnlyALoopbackAddressIsServed(t *testing.T) {
	for _, listen := range []string{":8001", "0.0.0.0:8001", "10.0.0.1:8001", "localhost:8001", "127.0.0.1"} {
		if _, err := Main(t.Context(), []string{"--listen=" + listen}, io.Discard); err == nil || !strings.Contains(err.Error(), "--listen") {
			t.Errorf("%s: %v", listen, err)
		}
	}
}
