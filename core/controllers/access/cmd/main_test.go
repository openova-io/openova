package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	"github.com/minio/minio-go/v7"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache/informertest"
	"sigs.k8s.io/controller-runtime/pkg/event"

	accessv1 "github.com/openova-io/openova/core/controllers/access/api/v1alpha1"
	"github.com/openova-io/openova/core/controllers/access/internal/broker"
	"github.com/openova-io/openova/core/controllers/access/internal/openbao"
	"github.com/openova-io/openova/core/controllers/access/internal/recording"
	"github.com/openova-io/openova/core/controllers/access/internal/recording/recordingtest"
	"github.com/openova-io/openova/core/controllers/access/internal/review"
)

// TestSetupSessions_StartsTheReconcilerAndTheInternalPort starts the manager
// main makes, with setupSessions, against an API server that answers
// discovery and empty lists: the manager starts the session reconciler, and
// the internal port takes the chunks of the recordings.
func TestSetupSessions_StartsTheReconcilerAndTheInternalPort(t *testing.T) {
	// started closes when the manager logs the start of the session reconciler.
	started, once := make(chan struct{}), sync.Once{}
	ctrl.SetLogger(funcr.New(func(_, args string) {
		if strings.Contains(args, `"Starting Controller"`) && strings.Contains(args, `"controller"="accesssession"`) {
			once.Do(func() { close(started) })
		}
	}, funcr.Options{}))
	res := func(gv, kinds string) string {
		out := []string{}
		for _, k := range strings.Fields(kinds) {
			out = append(out, `{"name":"`+strings.ToLower(k)+`s","namespaced":true,"kind":"`+k+`","verbs":["get","list","watch"]}`)
		}
		return `{"kind":"APIResourceList","groupVersion":"` + gv + `","resources":[` + strings.Join(out, ",") + `]}`
	}
	gv := `{"groupVersion":"access.openova.io/v1alpha1","version":"v1alpha1"}`
	docs := map[string]string{"/api": `{"kind":"APIVersions","versions":["v1"]}`, "/api/v1": res("v1", "Pod ConfigMap"),
		"/apis":                            `{"kind":"APIGroupList","groups":[{"name":"access.openova.io","versions":[` + gv + `],"preferredVersion":` + gv + `}]}`,
		"/apis/access.openova.io/v1alpha1": res("access.openova.io/v1alpha1", "AccessTarget AccessGrant AccessSession")}
	lists := map[string]string{"/api/v1/pods": `"v1","kind":"PodList"`}
	for _, k := range []string{"AccessTarget", "AccessGrant", "AccessSession"} {
		lists["/apis/access.openova.io/v1alpha1/"+strings.ToLower(k)+"s"] = `"access.openova.io/v1alpha1","kind":"` + k + `List"`
	}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if typ, ok := lists[r.URL.Path]; ok {
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Query().Get("watch") == "true" {
				w.(http.Flusher).Flush()
				<-r.Context().Done() // a watch that sees no change
				return
			}
			_, _ = w.Write([]byte(`{"apiVersion":` + typ + `,"metadata":{"resourceVersion":"1"},"items":[]}`))
			return
		}
		if d, ok := docs[r.URL.Path]; ok {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(d))
			return
		}
		http.NotFound(w, r)
	}))
	defer api.Close()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	internal := ln.Addr().String()
	_ = ln.Close()
	if ln, err = net.Listen("tcp", "127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	reviewAddr := ln.Addr().String()
	_ = ln.Close()
	mgr, err := newManager(&rest.Config{Host: api.URL}, false, "guacamole")
	if err != nil {
		t.Fatal(err)
	}
	none := func(string) string { return "" }
	// The recording flags as the chart sets them: the address alone, the rest
	// by their defaults.
	rec, fs := &recordingFlags{}, flag.NewFlagSet("t", flag.ContinueOnError)
	rec.bind(fs)
	if err := fs.Parse([]string{"--openbao-address", "http://openbao.openbao.svc.cluster.local:8200"}); err != nil {
		t.Fatal(err)
	}
	// The rule file the chart mounts (ACC-202).
	const rules = "../../../../platform/guacamole/chart/files/review-rules.yaml"
	if _, err := setupSessions(mgr, "guacamole", internal, "2Gi", "/etc/access/proxy-ca/ca.crt", rules, 400, rec, none); err == nil {
		t.Fatal("a session object lifetime of 400 days was accepted")
	}
	if _, err := setupSessions(mgr, "guacamole", internal, "2Gi", "/etc/access/proxy-ca/ca.crt", rules, 30, &recordingFlags{bindingDir: "/b", openbaoRole: "r", tokenFile: "/t", transitKey: "k"}, none); err == nil ||
		!strings.Contains(err.Error(), "are each needed: the store the recordings are put in") {
		t.Fatalf("setupSessions without OpenBao's address: %v", err)
	}
	for bad, why := range map[string]string{"": "no file named", t.TempDir() + "/rules.yaml": "open "} {
		if _, err := setupSessions(mgr, "guacamole", internal, "2Gi", "/etc/access/proxy-ca/ca.crt", bad, 30, rec, none); err == nil ||
			!strings.HasPrefix(err.Error(), fmt.Sprintf("--review-rules-file %q: review rules: %s", bad, why)) {
			t.Fatalf("setupSessions with the rule file %q: %v", bad, err)
		}
	}
	// The variables of the images main reads are the ones the chart sets (the
	// controller's Deployment pairs each image's key with its variable): a
	// name misspelt on either side leaves that image unset and fails here.
	tpl, err := os.ReadFile("../../../../platform/guacamole/chart/templates/controller-deployment.yaml")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`\$vars := dict((?: "\w+" "ACCESS_IMAGE_[A-Z_]+")+) }}`).FindSubmatch(tpl)
	if m == nil {
		t.Fatal("the controller's Deployment pairs no image key with its variable")
	}
	chartVars, wantImages := map[string]string{}, map[string]string{}
	for f := strings.Fields(strings.ReplaceAll(string(m[1]), `"`, "")); len(f) > 1; f = f[2:] {
		chartVars[f[1]], wantImages[f[0]] = f[0], "image-of-"+f[0]
	}
	// The variable of the pull secrets of a session pod, by the name the chart gives it.
	pull := regexp.MustCompile(`- name: (ACCESS_\w+)\n\s+value: \{\{ join "," \$pull `).FindSubmatch(tpl)
	if pull == nil {
		t.Fatal("the controller's Deployment hands it no pull secrets for the session pods")
	}
	images := func(name string) string {
		if name == string(pull[1]) {
			return "ghcr-pull, second,"
		}
		if k, ok := chartVars[name]; ok {
			return "image-of-" + k
		}
		return ""
	}
	r, err := setupSessions(mgr, "guacamole", internal, "2Gi", "/etc/access/proxy-ca/ca.crt", rules, 30, rec, images)
	if err != nil {
		t.Fatal(err)
	}
	if len(wantImages) != 6 || wantImages["browser"] == "" || wantImages["toolDbDesktop"] == "" || !reflect.DeepEqual(r.Env.Images, wantImages) {
		t.Fatalf("main reads the images %v, the chart sets %v", r.Env.Images, chartVars)
	}
	if want := []string{"ghcr-pull", "second"}; !reflect.DeepEqual(r.Env.PullSecrets, want) {
		t.Fatalf("the session pods get the pull secrets %q, want %q", r.Env.PullSecrets, want)
	}
	// The ingest reviews by the rule file: a cleared history is found.
	if r.Ingest.Review == nil {
		t.Fatal("the ingest has no review")
	}
	r.Ingest.Review.Begin("u-1", review.Session{Namespace: "acme", Name: "s-1", Kind: accessv1.KindPod, Start: time.Now()})
	if found := r.Ingest.Review.Terminal("u-1", "typescript-0", []byte("$ history -c\r\n")); !found || len(r.Ingest.Review.Findings("u-1")) != 1 ||
		r.Ingest.Review.Findings("u-1")[0].RuleID != "history-wiped" {
		t.Fatalf("the review of a cleared history: %v %+v", found, r.Ingest.Review.Findings("u-1"))
	}
	if s, ok := r.Signer.(openbao.Transit); !ok || s.Key != "access-recordings" || s.Version != 1 || r.KeyVersion != 1 || s.Client.Addr != "http://openbao.openbao.svc.cluster.local:8200" || s.Client.Role != "access-binder" ||
		s.Client.TokenFile != "/var/run/secrets/openbao/token" || r.Store != (recording.S3{Dir: "/bindings/recordings"}) ||
		r.Ingest == nil || r.Ingest.Store != r.Store || r.Ingest.Wake != (chan<- event.GenericEvent)(r.Signals.Wake) || r.Ingest.Every != 5*time.Second {
		t.Fatalf("the reconciler signs with %+v, names key version %d, stores in %+v, ingests with %+v", r.Signer, r.KeyVersion, r.Store, r.Ingest)
	}
	// setupBroker (ACC-107) refuses each value out of its range; /readyz waits
	// for the lease; every other path goes through the broker.
	const o, g = "https://guacamole.t1.omani.works", "sovereign-admins"
	tok := func(keys string) *broker.Tokens {
		return &broker.Tokens{Issuer: "https://auth.t1.omani.works/realms/sovereign", Audience: "guacamole-gate", KeysURL: keys}
	}
	// The review flags as the chart sets them (ACC-203): the port, the alias
	// and the agent's account; the models' namespace by its default.
	rf, rfs := &reviewFlags{}, flag.NewFlagSet("r", flag.ContinueOnError)
	rf.bind(rfs)
	if err := rfs.Parse([]string{"--review-address", reviewAddr, "--review-model-alias", "review", "--review-agent-namespace", "agenity", "--review-agent-service-account", "access-review"}); err != nil {
		t.Fatal(err)
	}
	if *rf != (reviewFlags{addr: reviewAddr, alias: "review", modelNamespace: "model-gateway", agentNamespace: "agenity", agentServiceAccount: "access-review",
		disposer: "system:serviceaccount:catalyst-system:catalyst-api-cutover-driver", frameTokenFile: "/var/run/secrets/access-frame/token"}) {
		t.Fatalf("the review flags: %+v", *rf)
	}
	keys := tok("https://auth.t1.omani.works/realms/sovereign/protocol/openid-connect/certs")
	if _, err := setupBroker(mgr, r, o, "", g, 2, 15, tok(""), rf); err == nil || !strings.Contains(err.Error(), "--token-keys-url \"\" are each needed") {
		t.Errorf("setupBroker without the key document: %v", err)
	}
	for _, bad := range [][4]any{{o, g, 0, 15}, {o, g, 6, 15}, {o, g, 2, 4}, {o, g, 2, 61}, {o, "", 2, 15}, {"https://guacamole.", g, 2, 15}} {
		if _, err := setupBroker(mgr, r, bad[0].(string), "", bad[1].(string), bad[2].(int), bad[3].(int), tok(o), rf); err == nil {
			t.Errorf("setupBroker took %v", bad)
		}
	}
	// The regional hosts (ACC-250): a list that leaves out this region, or
	// that is not <region>=<host>, is refused.
	r.Region = "region-a"
	const hosts = "region-a=guacamole-region-a.t1.omani.works,region-b=guacamole-region-b.t1.omani.works"
	for want, bad := range map[string]string{"names no host of this region \"region-a\"": "region-b=guacamole-region-b.t1.omani.works",
		"is not <region>=<host>": "region-a", "is named twice": hosts + ",region-a=x.t1.omani.works"} {
		if _, err := setupBroker(mgr, r, o, bad, g, 2, 15, keys, rf); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("setupBroker with the regional hosts %q: %v", bad, err)
		}
	}
	for want, bad := range map[string]*reviewFlags{"--review-address is needed": nil, "--review-address is needed: ": {modelNamespace: "model-gateway"},
		"the review tools need the namespace of the model gateway": {addr: reviewAddr}} {
		if _, err := setupBroker(mgr, r, o, "", g, 2, 15, keys, bad); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("setupBroker with the review flags %+v: %v", bad, err)
		}
	}
	h, err := setupBroker(mgr, r, o, hosts, g, 2, 15, keys, rf)
	if err != nil {
		t.Fatal(err)
	}
	// the internal port serves the dispositions on this broker, for catalyst-api's account alone (ACC-204)
	if r.Internal == nil || r.Internal.Broker == nil || r.Internal.Disposer != rf.disposer {
		t.Errorf("the internal port's dispositions: %+v", r.Internal)
	}
	// the broker reads the recordings from the reconciler's bucket and verifies them with its key (ACC-112)
	if hb, _ := h.(*http.ServeMux).Handler(httptest.NewRequest(http.MethodGet, "/api/v1/recordings/u", nil)); !func() bool {
		b, ok := hb.(*broker.Broker)
		return ok && b.Store != nil && reflect.DeepEqual(b.Store, r.Store) && b.Verifier != nil && reflect.DeepEqual(b.Verifier, r.Signer)
	}() {
		t.Fatalf("the recordings are replayed by %#v, not from the reconciler's bucket %v with its key", hb, r.Store)
	}
	// The four review values reach the Review each in its own field: they
	// differ from each other, so a swap of any two is seen.
	hb, _ := h.(*http.ServeMux).Handler(httptest.NewRequest(http.MethodGet, "/connect", nil))
	b, _ := hb.(*broker.Broker)
	if b.Regions.Self != "region-a" || b.Regions.Own() != "guacamole-region-a.t1.omani.works" || b.Regions.Hosts["region-b"] != "guacamole-region-b.t1.omani.works" {
		t.Fatalf("the broker's regions: %+v", b.Regions)
	}
	rv, err := newReview(b, r, &reviewFlags{addr: reviewAddr, alias: "the-alias", modelNamespace: "the-models", agentNamespace: "the-agents", agentServiceAccount: "the-account"})
	if err != nil {
		t.Fatal(err)
	}
	if rv.B != b || rv.Alias != "the-alias" || rv.ModelNamespace != "the-models" || rv.AgentNamespace != "the-agents" || rv.AgentServiceAccount != "the-account" {
		t.Fatalf("the review tools of the flags: alias %q, models %q, agent %q/%q", rv.Alias, rv.ModelNamespace, rv.AgentNamespace, rv.AgentServiceAccount)
	}
	// Without a frame renderer nothing is indexed and the frame tool has no
	// renderer; with one, the tool and the reconciler call the same client
	// with the renderer's address and the projected token (ACC-205).
	if rv.Frames != nil || r.Frames != nil {
		t.Fatalf("no renderer is named, the frame tool calls %#v and the reconciler %#v", rv.Frames, r.Frames)
	}
	const renderer = "http://access-frame-renderer.guacamole.svc.cluster.local:8090"
	frf := &reviewFlags{addr: reviewAddr, alias: "review", modelNamespace: "model-gateway", frameURL: renderer, frameTokenFile: "/run/frame/token"}
	if rv, err = newReview(b, r, frf); err != nil {
		t.Fatal(err)
	}
	if fc, ok := rv.Frames.(*broker.FrameClient); !ok || fc.URL != renderer || fc.TokenFile != "/run/frame/token" || r.Frames != broker.FrameIndexer(fc) {
		t.Fatalf("the frame renderer of the flags: the tool calls %#v, the reconciler %#v", rv.Frames, r.Frames)
	}
	for _, bad := range [][2]string{{"ftp://renderer:8090", "/run/frame/token"}, {"http://", "/run/frame/token"}, {"renderer:8090", "/run/frame/token"}, {renderer, ""}} {
		r.Frames = nil
		if _, err := newReview(b, r, &reviewFlags{addr: reviewAddr, alias: "review", modelNamespace: "model-gateway", frameURL: bad[0], frameTokenFile: bad[1]}); err == nil ||
			!strings.Contains(err.Error(), "are both needed to call the frame renderer") || r.Frames != nil {
			t.Errorf("newReview with the renderer %q and the token file %q: %v, the reconciler calls %#v", bad[0], bad[1], err, r.Frames)
		}
	}
	r.Frames = nil
	for path, want := range map[string]int{"/healthz": 200, "/readyz": 503, "/connect": 401, "/api/v1/sessions/acme/s-1/events": 401} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		if w.Code != want {
			t.Errorf("%s: %d, want %d", path, w.Code, want)
		}
	}
	if r.ProxyCAFile != "/etc/access/proxy-ca/ca.crt" || r.Env.ProxyHost != "k8s-ws-proxy.catalyst-system.svc.cluster.local" || r.Env.ProxyPort != 8443 {
		t.Fatalf("the session reconciler reads the proxy's authority from %q and dials %s:%d", r.ProxyCAFile, r.Env.ProxyHost, r.Env.ProxyPort)
	}
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() { _ = mgr.Start(ctx); close(stopped) }()
	defer func() { cancel(); <-stopped }()
	// The manager starts the session reconciler and the two ports; the test
	// binary's timeout bounds the waits.
	<-started
	for _, addr := range []string{internal, reviewAddr} {
		c, err := net.Dial("tcp", addr)
		for ; err != nil; c, err = net.Dial("tcp", addr) {
			runtime.Gosched()
		}
		_ = c.Close()
	}
	// The review port has the review tools: a call without the agent's bearer
	// token is refused before its body is read.
	rresp, err := http.Post("http://"+reviewAddr+"/mcp", "application/json", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	if err != nil {
		t.Fatal(err)
	}
	rbody, _ := io.ReadAll(rresp.Body)
	_ = rresp.Body.Close()
	if rresp.StatusCode != http.StatusUnauthorized || rresp.Header.Get("WWW-Authenticate") != `Bearer realm="access-review"` || !strings.Contains(string(rbody), `"error":"unauthenticated"`) {
		t.Fatalf("a review call without a token: %d %q %s", rresp.StatusCode, rresp.Header.Get("WWW-Authenticate"), rbody)
	}
	// The internal port has the ingest: a chunk of a session it does not know
	// is refused by the session's UID, not for want of a store.
	req, _ := http.NewRequest(http.MethodPut, "http://"+internal+"/internal/v1/sessions/5b0f6f0e-6f1e-4c58-9d0c-0d6b1f1f3a11/streams/screen-0/chunks/1", strings.NewReader("x"))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound || !strings.Contains(string(body), `"error":"not-found"`) {
		t.Fatalf("a chunk of an unknown session: %d %s", resp.StatusCode, body)
	}
}

// TestReady_FeedsTheBrokerThenAnswers: on the leader ready hands the broker each
// change of the informer, then answers true, and false at the end of the lease.
func TestReady_FeedsTheBrokerThenAnswers(t *testing.T) {
	var mu sync.Mutex
	got, fi := []string{}, &informertest.FakeInformers{Scheme: scheme}
	rd := &ready{cache: fi, changed: func(s *accessv1.AccessSession, deleted bool) {
		mu.Lock()
		defer mu.Unlock()
		got = append(got, fmt.Sprint(s.Name, " ", deleted))
	}}
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan error)
	go func() { stopped <- rd.Start(ctx) }()
	for !rd.ok.Load() { // the cache's sync; the test binary's timeout bounds it
		runtime.Gosched()
	}
	inf, _ := fi.FakeInformerFor(ctx, &accessv1.AccessSession{})
	s := &accessv1.AccessSession{ObjectMeta: metav1.ObjectMeta{Name: "s-1", Namespace: "acme"}}
	inf.Add(s)
	inf.Update(s, s)
	inf.Delete(s)
	mu.Lock()
	if !rd.ok.Load() || !slices.Equal(got, []string{"s-1 false", "s-1 false", "s-1 true"}) {
		t.Errorf("ready %v, the broker got %v", rd.ok.Load(), got)
	}
	mu.Unlock()
	if cancel(); <-stopped != nil || rd.ok.Load() {
		t.Fatal("after the lease ready is still true, or Start failed")
	}
}

// TestVerify: the subcommand verify prints one verdict and ends 0 for a whole
// recording, 1 for a broken one and 2 for one it could not check. The chain
// values are those of chain_test.go, computed with sha256sum.
func TestVerify(t *testing.T) {
	const uid = "5b0f6f0e-6f1e-4c58-9d0c-0d6b1f1f3a11"
	const prefix = "org/acme/2026/11/20/" + uid + "/"
	const seed, c1, c2 = "0e8a0b908b39d5328d0695a948508badd86994e9882f3301d9435b7dd5921717",
		"da4a0b5fbede34b74a4510ce62f0a4ea6a13fef01b0daca6bafa98a9854305c6", "a5df03b4ccc0cfdc7eac2a8cfe44c8ec886e73039144f5ddcc5664f9295a3840"
	ctx, until := context.Background(), time.Date(2027, 11, 20, 15, 0, 0, 0, time.UTC)
	sealed := func() (*recordingtest.Store, *recordingtest.Signer) {
		st, signer := &recordingtest.Store{}, recordingtest.NewSigner()
		for _, c := range [][3]string{{"00000001", "hello ", seed + c1}, {"00000002", "world", c1 + c2}} {
			if err := st.Put(ctx, prefix+"typescript-0/"+c[0]+".chunk", []byte(c[1]), map[string]string{"prev": c[2][:64], "chain": c[2][64:]}, until); err != nil {
				t.Fatal(err)
			}
		}
		m := recording.Manifest{SessionUID: uid, Namespace: "acme", Organization: "acme", Session: "s-1", CreatedAt: "2026-11-20T09:00:00Z", KeyVersion: 1}
		stored, err := recordingtest.Stored(ctx, st, prefix)
		if err != nil {
			t.Fatal(err)
		}
		b, _, err := recording.Seal(ctx, st, signer, prefix, "", stored, true, &m, until)
		if !errors.Is(err, recording.ErrUnrecorded) {
			t.Fatal(err)
		}
		m = recording.Manifest{SessionUID: uid, Namespace: "acme", Organization: "acme", Session: "s-1", CreatedAt: "2026-11-20T09:00:00Z", KeyVersion: 1}
		if _, _, err := recording.Seal(ctx, st, signer, prefix, recording.Digest(b), stored, true, &m, until); err != nil {
			t.Fatal(err)
		}
		return st, signer
	}
	now := until.Add(-time.Second)
	run := func(st recording.Store, v recording.Verifier) (int, verdict) {
		var out bytes.Buffer
		code, got := check(ctx, st, v, prefix, now, &out), verdict{}
		if err := json.Unmarshal(out.Bytes(), &got); err != nil || strings.Count(out.String(), "\n") != 1 {
			t.Fatalf("the verdict is not one JSON line: %q", out.String())
		}
		return code, got
	}

	st, signer := sealed()
	code, v := run(st, signer)
	if code != 0 || v.Verdict != "valid" || v.Prefix != prefix || v.Detail != "" || v.Manifest == nil || v.Manifest.SessionUID != uid ||
		len(v.Manifest.Streams) != 1 || v.Manifest.Streams[0] != (recording.Stream{Name: "typescript-0", Format: "typescript", Chunks: 2, Bytes: 11, Chain: c2}) {
		t.Errorf("a whole recording: %d %+v", code, v)
	}
	if code, v := run(st, recording.PublicKeys{1: signer.Key.Public().(ed25519.PublicKey)}); code != 0 || v.Verdict != "valid" || v.Manifest == nil {
		t.Errorf("a whole recording by the public key alone: %d %+v", code, v)
	}
	const ends = "the recording is no longer kept for replay: its keeping time ended on 2027-11-20T15:00:00Z"
	now = until
	if code, v := run(st, signer); code != 2 || v.Verdict != "no-longer-kept" || v.Detail != ends {
		t.Errorf("a whole recording at the end of its keeping time: %d %+v", code, v)
	}
	now = until.Add(-time.Second)
	st.Rewrite(prefix+"typescript-0/00000002.chunk", 0, []byte("w0rld"), nil)
	want := "the chunk " + prefix + "typescript-0/00000002.chunk carries chain \"" + c2 + "\" after \"" + c1 + "\", its bytes give "
	if code, v := run(st, signer); code != 1 || v.Verdict != "integrity-failed" || !strings.HasPrefix(v.Detail, want) || v.Manifest != nil {
		t.Errorf("a chunk rewritten: %d %+v", code, v)
	}
	ended := recording.Removal{Reminder: recording.Reminder{Prefix: prefix, SessionUID: uid}, RetainUntil: "2026-11-20T15:00:00Z", RemovedAt: "2026-11-21T14:00:30Z"}
	st = &recordingtest.Store{}
	if err := recording.PutJSON(ctx, st, recording.RemovedKey(prefix), ended, until); err != nil {
		t.Fatal(err)
	}
	if code, v := run(st, signer); code != 2 || v.Verdict != "no-longer-kept" || v.Detail != "the recording is no longer kept for replay: its keeping time ended on 2026-11-20T15:00:00Z" {
		t.Errorf("a recording removed after its keeping time: %d %+v", code, v)
	}
	st, signer = sealed()
	signer.Fail = errors.New("transit/verify/access-recordings: connection refused")
	if code, v := run(st, signer); code != 2 || v.Verdict != "not-checked" || v.Detail != "transit/verify/access-recordings: connection refused" {
		t.Errorf("OpenBao not answering: %d %+v", code, v)
	}
	st.Fail = errors.New("dial tcp: connection refused")
	if code, v := run(st, recordingtest.NewSigner()); code != 2 || v.Verdict != "not-checked" || v.Detail != "dial tcp: connection refused" {
		t.Errorf("the store not answering: %d %+v", code, v)
	}

	// The flags: each refusal is not-checked, with its reason.
	dir := t.TempDir()
	bao := []string{"--openbao-address", "http://openbao.openbao.svc.cluster.local:8200", "--recording-binding-dir", dir}
	keys := t.TempDir() + "/access-recordings.json"
	pub := base64.StdEncoding.EncodeToString(recordingtest.NewSigner().Key.Public().(ed25519.PublicKey))
	if err := os.WriteFile(keys, []byte(`{"data":{"type":"ed25519","derived":false,"keys":{"1":{"public_key":"`+pub+`"}}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"--prefix", prefix}, `--openbao-address "" (an http or https address)`},
		{append([]string{"--prefix", "org/acme/"}, bao...), `--prefix "org/acme/" is not the prefix of one session's recording`},
		{append([]string{"--prefix", prefix}, bao...), "the recording store's binding has no endpoint in " + dir},
		{append([]string{"--prefix", prefix, "--transit-key-version", "0"}, bao...), "--transit-key-version 0 is not a version"},
		{[]string{"--prefix", prefix, "--public-key-file", keys, "--recording-binding-dir", dir}, "the recording store's binding has no endpoint in " + dir},
		{[]string{"--prefix", prefix, "--public-key-file", dir + "/none.json"}, "--public-key-file: "},
		{[]string{"--prefix", prefix, "--public-key-file", keys, "--recording-binding-dir", ""}, "--recording-binding-dir is needed"},
	} {
		var out bytes.Buffer
		got := verdict{}
		code := verify(ctx, c.args, &out, io.Discard)
		if err := json.Unmarshal(out.Bytes(), &got); err != nil || code != 2 || got.Verdict != "not-checked" || !strings.Contains(got.Detail, c.want) {
			t.Errorf("verify %v: %d %q, want not-checked with %q", c.args, code, out.String(), c.want)
		}
	}
	var out bytes.Buffer
	if code := verify(ctx, []string{"--session", uid}, &out, io.Discard); code != 2 || out.Len() != 0 {
		t.Errorf("an unknown flag: %d %q", code, out.String())
	}
}

// versions is a bucket whose versions in open can be deleted; the rest are locked.
type versions struct {
	all  []recording.Object
	open map[string]bool
	err  error
	gone []string
}

func (v *versions) ListVersions(context.Context, string) ([]recording.Object, error) {
	return v.all, v.err
}
func (v *versions) Delete(_ context.Context, key, id string) error {
	if !v.open[id] {
		return errors.New("Access Denied")
	}
	v.gone = append(v.gone, key+"@"+id)
	return nil
}

// TestProbeLocks: probe-locks tries every version, says of each whether its
// delete was refused, and ends 0 only when all were; with nothing listed it
// ends 2, so an empty or unreachable bucket never passes.
func TestProbeLocks(t *testing.T) {
	const p = "platform/2026/11/20/5b0f6f0e-6f1e-4c58-9d0c-0d6b1f1f3a11/"
	all := []recording.Object{{Key: p + "manifest.json", VersionID: "m1"}, {Key: p + "typescript-0/00000001.chunk", VersionID: "c1"}, {Key: p + "typescript-0/00000001.chunk", VersionID: "c0"}}
	for _, c := range []struct {
		v    *versions
		code int
		out  string
	}{
		{&versions{all: all}, 0, "refused manifest.json m1: Access Denied\nrefused typescript-0/00000001.chunk c1: Access Denied\nrefused typescript-0/00000001.chunk c0: Access Denied\n"},
		{&versions{all: all, open: map[string]bool{"c0": true}}, 1, "refused manifest.json m1: Access Denied\nrefused typescript-0/00000001.chunk c1: Access Denied\ndeleted typescript-0/00000001.chunk c0\n"},
		{&versions{}, 2, ""},
		{&versions{all: all, err: errors.New("dial tcp: connection refused")}, 2, ""},
	} {
		var out bytes.Buffer
		if code := tryDeletes(context.Background(), c.v, p, &out, io.Discard); code != c.code || out.String() != c.out || len(c.v.gone) != strings.Count(c.out, "deleted ") {
			t.Errorf("%+v: %d %q, deleted %v; want %d %q", c.v, code, out.String(), c.v.gone, c.code, c.out)
		}
	}
	var errOut bytes.Buffer
	if code := probeLocks(context.Background(), []string{"--prefix", "org/acme/", "--openbao-address", "http://openbao:8200"}, io.Discard, &errOut); code != 2 ||
		!strings.Contains(errOut.String(), `--prefix "org/acme/" is not the prefix of one session's recording`) {
		t.Errorf("a bad prefix: %d %q", code, errOut.String())
	}
}

// lockBucket is a versioned bucket that answers as S3 does: a delete without a
// version adds a delete marker, a delete a lock refuses is answered 403. answer,
// while set, takes the place of the answer to the delete of a version.
type lockBucket struct {
	*recordingtest.Store
	answer func(key, id string) (error, bool)
}

func (b lockBucket) Delete(ctx context.Context, key, id string) error {
	if id == "" {
		b.MarkDeleted(key)
		return nil
	}
	if b.answer != nil {
		if err, ok := b.answer(key, id); ok {
			return err
		}
	}
	err := b.Store.Delete(ctx, key, id)
	if err != nil && strings.HasPrefix(err.Error(), "AccessDenied") {
		return minio.ErrorResponse{StatusCode: http.StatusForbidden, Code: "AccessDenied", Message: "Access Denied."}
	}
	return err
}

// TestProbeLockEnd: probe-lock-end ends 0 only when the store refuses both
// versions before the end of their lock and lets them go after it; a store that
// lets one go early, never, or only in word ends 1, and one that does not
// answer ends 2. A recording beside the probe's objects stays.
func TestProbeLockEnd(t *testing.T) {
	const p, kept = "probes/1/", "platform/2026/11/20/5b0f6f0e-6f1e-4c58-9d0c-0d6b1f1f3a11/manifest.json"
	start := time.Date(2026, 11, 20, 14, 0, 0, 0, time.UTC)
	denied := minio.ErrorResponse{StatusCode: http.StatusForbidden, Code: "AccessDenied", Message: "Access Denied."}
	for _, c := range []struct {
		name string
		set  func(b *lockBucket, now *time.Time)
		code int
		err  string
	}{
		{"a store that keeps and ends its locks", func(*lockBucket, *time.Time) {}, 0, ""},
		{"a store that keeps no lock", func(b *lockBucket, _ *time.Time) {
			b.answer = func(string, string) (error, bool) { return nil, true }
		}, 1, "before its lock ended"},
		{"a store that lets go halfway", func(b *lockBucket, now *time.Time) {
			b.answer = func(string, string) (error, bool) { return nil, now.Sub(start) >= 30*time.Second }
		}, 1, "before its lock ended"},
		{"a store that never lets go", func(b *lockBucket, _ *time.Time) {
			b.answer = func(string, string) (error, bool) { return denied, true }
		}, 1, "still refused"},
		{"a store that never lets go beside a delete marker", func(b *lockBucket, _ *time.Time) {
			b.answer = func(key, _ string) (error, bool) { return denied, key == p+"marked" }
		}, 1, "probes/1/marked is still refused"},
		{"a store that says deleted and keeps the version", func(b *lockBucket, now *time.Time) {
			b.answer = func(string, string) (error, bool) { return nil, now.Sub(start) >= time.Minute }
		}, 1, "the store lists 3 versions, want the 0"},
		{"a store that stops to answer", func(b *lockBucket, now *time.Time) {
			b.answer = func(string, string) (error, bool) {
				return errors.New("dial tcp: connection refused"), now.Sub(start) >= 20*time.Second
			}
		}, 2, "was not answered"},
		{"a store that is not there", func(b *lockBucket, _ *time.Time) { b.Fail = errors.New("dial tcp: connection refused") }, 2, "plain was not stored"},
	} {
		now := start
		b := lockBucket{Store: &recordingtest.Store{Now: func() time.Time { return now }}}
		if err := b.Put(t.Context(), kept, []byte("{}"), nil, start.Add(time.Second)); err != nil {
			t.Fatal(err)
		}
		c.set(&b, &now)
		var out, errOut bytes.Buffer
		code := tryLockEnd(t.Context(), b, p, func() time.Time { return now }, func(d time.Duration) { now = now.Add(d) }, &out, &errOut)
		if code != c.code || !strings.Contains(errOut.String(), c.err) || (code == 0) != strings.HasSuffix(out.String(), "\ngone\n") {
			t.Errorf("%s: %d %q %q, want %d %q", c.name, code, out.String(), errOut.String(), c.code, c.err)
		}
		if len(b.Versions(kept)) != 1 {
			t.Errorf("%s: the recording beside the probe is gone", c.name)
		}
		if code != 0 {
			continue
		}
		if keys := b.Keys(); !slices.Equal(keys, []string{kept}) {
			t.Errorf("%s: left behind %v", c.name, keys)
		}
		var want []string
		for _, round := range []string{"stored", "refused", "refused", "refused", "refused", "refused", "refused", "deleted"} {
			want = append(want, round+" marked", round+" plain")
		}
		var got []string
		for _, l := range strings.Split(strings.TrimSuffix(out.String(), "\ngone\n"), "\n") {
			got = append(got, strings.Join(strings.Fields(l)[:2], " "))
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s: %v, want %v", c.name, got, want)
		}
	}
	var errOut bytes.Buffer
	if code := probeLockEnd(t.Context(), []string{"--prefix", "org/acme/"}, io.Discard, &errOut); code != 2 || !strings.Contains(errOut.String(), "not defined: -prefix") {
		t.Errorf("a prefix: %d %q", code, errOut.String())
	}
}
