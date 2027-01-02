package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"sigs.k8s.io/yaml"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kfake "k8s.io/client-go/kubernetes/fake"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite/fake"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/audit"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/natstest"
)

var intentTestGVR = schema.GroupVersionResource{Group: "apps.openova.io", Version: "v1", Resource: "applications"}

func intentTestApp(name, changeID string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetAPIVersion("apps.openova.io/v1")
	u.SetKind("Application")
	u.SetNamespace("acme")
	u.SetName(name)
	if changeID != "" {
		u.SetAnnotations(map[string]string{intent.ChangeIDAnnotation: changeID})
	}
	return u
}

func intentTestDynamic(objs ...runtime.Object) *dynamicfake.FakeDynamicClient {
	scheme := runtime.NewScheme()
	scheme.AddKnownTypeWithName(schema.GroupVersionKind{Group: "apps.openova.io", Version: "v1", Kind: "Application"}, &unstructured.Unstructured{})
	scheme.AddKnownTypeWithName(schema.GroupVersionKind{Group: "apps.openova.io", Version: "v1", Kind: "ApplicationList"}, &unstructured.UnstructuredList{})
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme, map[schema.GroupVersionResource]string{intentTestGVR: "ApplicationList"}, objs...)
}

// intentTestFactory starts an informer cache over two fake clusters, c1
// holding the Application "seeded" and c2 empty.
func intentTestFactory(t *testing.T) (*k8scache.Factory, *dynamicfake.FakeDynamicClient, *dynamicfake.FakeDynamicClient) {
	t.Helper()
	c1 := intentTestDynamic(intentTestApp("seeded", "01JCDZ7K9M3Q4T5V6W7X8Y9Z0A"))
	c2 := intentTestDynamic()
	return intentTestFactoryOf(t, map[string]*dynamicfake.FakeDynamicClient{"c1": c1, "c2": c2}), c1, c2
}

// intentTestFactoryOf starts an informer cache over the fake clusters.
func intentTestFactoryOf(t *testing.T, clusters map[string]*dynamicfake.FakeDynamicClient) *k8scache.Factory {
	t.Helper()
	r := k8scache.NewRegistry()
	if err := r.Add(k8scache.Kind{Name: "application", GVR: intentTestGVR, Namespaced: true}); err != nil {
		t.Fatal(err)
	}
	var refs []k8scache.ClusterRef
	for id, client := range clusters {
		refs = append(refs, k8scache.ClusterRef{ID: id, DynamicClient: client, CoreClient: kfake.NewSimpleClientset()})
	}
	f, err := k8scache.NewFactory(k8scache.Config{
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		Registry: r,
		Clusters: refs,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(f.Stop)
	if err := f.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	return f
}

// TestIntentCacheRegions: the other regions of an installation are the clusters
// the cache reads under its name, a hyphen and the region's; the names an agent
// may not take are read in each of them. A region without an answer is an error.
func TestIntentCacheRegions(t *testing.T) {
	clusters := map[string]*dynamicfake.FakeDynamicClient{}
	for _, id := range []string{"dep", "dep-b", "dep-c", "depot", "other-dep-b"} {
		clusters[id] = intentTestDynamic(intentTestApp("in-"+id, ""))
	}
	f := intentTestFactoryOf(t, clusters)
	c := newIntentCache(f)
	for of, want := range map[string][]string{"dep": {"dep-b", "dep-c"}, "dep-b": nil, "depot": nil, "none": nil} {
		if got := c.Regions(of); !slices.Equal(got, want) {
			t.Errorf("the other regions of %s: %v, want %v", of, got, want)
		}
	}
	for _, region := range c.Regions("dep") {
		for deadline := time.Now().Add(5 * time.Second); !f.Synced()[region]["application"]; time.Sleep(20 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("the Applications of %s never synced", region)
			}
		}
		if got, err := c.List(region, "application", "acme"); err != nil || len(got) != 1 || got[0].GetName() != "in-"+region {
			t.Errorf("what region %s runs: %v, %v; want its own Application", region, got, err)
		}
		if _, err := c.List(region, "helmrelease", "acme"); err == nil {
			t.Errorf("the releases of region %s, which no informer has read, are not an error", region)
		}
	}
}

func TestIntentCacheGetAndWatch(t *testing.T) {
	f, c1, c2 := intentTestFactory(t)
	c := newIntentCache(f)
	deadline := time.Now().Add(5 * time.Second)
	for c.Get("c1", "application", "acme", "seeded") == nil {
		if time.Now().After(deadline) {
			t.Fatal("the seeded Application never reached the cache")
		}
		time.Sleep(20 * time.Millisecond)
	}
	got := c.Get("c1", "application", "acme", "seeded")
	if got.GetAnnotations()[intent.ChangeIDAnnotation] != "01JCDZ7K9M3Q4T5V6W7X8Y9Z0A" {
		t.Fatalf("Get returned %v", got.GetAnnotations())
	}
	for _, miss := range [][3]string{{"c2", "acme", "seeded"}, {"c1", "other", "seeded"}, {"c1", "acme", "absent"}, {"c9", "acme", "seeded"}} {
		if c.Get(miss[0], "application", miss[1], miss[2]) != nil {
			t.Errorf("Get(%v) found an object", miss)
		}
	}
	for !f.Synced()["c1"]["application"] {
		if time.Now().After(deadline) {
			t.Fatal("the Applications never synced")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if got, err := c.List("c1", "application", "acme"); err != nil || len(got) != 1 || got[0].GetName() != "seeded" {
		t.Errorf("List: %v, %v; want the seeded Application", got, err)
	}
	if got, err := c.List("c1", "application", "other"); err != nil || len(got) != 0 {
		t.Errorf("List of another namespace: %v, %v; want none", got, err)
	}
	if got, err := c.List("c1", "application", ""); err != nil || len(got) != 1 || got[0].GetName() != "seeded" {
		t.Errorf("List of every namespace: %v, %v; want the seeded Application", got, err)
	}
	for _, unread := range [][2]string{{"c1", "helmrelease"}, {"c9", "application"}} {
		if _, err := c.List(unread[0], unread[1], "acme"); err == nil {
			t.Errorf("List(%v), which no informer has read, is not an error", unread)
		}
	}

	events, cancel := c.Watch("c1", "applications")
	ctx := context.Background()
	if _, err := c2.Resource(intentTestGVR).Namespace("acme").Create(ctx, intentTestApp("in-c2", ""), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	for c.Get("c2", "application", "acme", "in-c2") == nil {
		if time.Now().After(deadline) {
			t.Fatal("the Application of c2 never reached the cache")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := c1.Resource(intentTestGVR).Namespace("acme").Create(ctx, intentTestApp("in-c1", ""), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	timeout := time.After(5 * time.Second)
	for got := false; !got; {
		select {
		case ev := <-events:
			if ev.Object.GetName() == "in-c2" {
				t.Fatal("Watch delivered an event of another cluster")
			}
			if ev.Object.GetName() == "in-c1" {
				if ev.Type != "ADDED" {
					t.Fatalf("event type %q", ev.Type)
				}
				got = true
			}
		case <-timeout:
			t.Fatal("no event for the Application created in c1")
		}
	}
	// Events that are still on their way must not be of c2 either.
	for quiet := time.After(200 * time.Millisecond); ; {
		select {
		case ev := <-events:
			if ev.Object.GetName() == "in-c2" {
				t.Fatal("Watch delivered an event of another cluster")
			}
			continue
		case <-quiet:
		}
		break
	}
	cancel()
	cancel()
	for range events {
	}
}

func TestIntentGitConfig(t *testing.T) {
	env := map[string]string{"CATALYST_GITEA_URL": "http://gitea.gitea.svc:3000", "CATALYST_OPENBAO_ADDR": "http://openbao.openbao.svc:8200",
		"CATALYST_GITEA_TOKEN": "shared", "SOVEREIGN_FQDN": "t1.example.invalid"}
	cfg, err := intentGitConfig(func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	if cfg.BaseURL != "http://gitea.gitea.svc:3000" || cfg.RobotDomain != "robots.t1.example.invalid" {
		t.Fatalf("config %+v", cfg)
	}
	// CTL-126: the token of each robot comes from OpenBao, never the shared token.
	src, ok := cfg.Tokens.(*intent.RobotTokens)
	if !ok || src.Addr != "http://openbao.openbao.svc:8200" || src.TokenFile != intent.RobotTokenFile {
		t.Fatalf("token source %#v, want intent.RobotTokens on http://openbao.openbao.svc:8200", cfg.Tokens)
	}
	for _, k := range []string{"CATALYST_GITEA_URL", "CATALYST_OPENBAO_ADDR", "SOVEREIGN_FQDN"} {
		saved := env[k]
		env[k] = ""
		if _, err := intentGitConfig(func(k string) string { return env[k] }); err == nil {
			t.Errorf("no error without %s", k)
		}
		env[k] = saved
	}
}

func TestNewIntentDeps(t *testing.T) {
	f, _, _ := intentTestFactory(t)
	env := map[string]string{"CATALYST_GITEA_URL": "http://gitea.gitea.svc:3000", "CATALYST_OPENBAO_ADDR": "http://openbao.openbao.svc:8200", "SOVEREIGN_FQDN": "t1.example.invalid"}
	getenv := func(k string) string { return env[k] }
	t.Setenv("CATALYST_ORG_POOL_DOMAINS", "orgs.example:primary,west.orgs.example")
	d, err := newIntentDeps(f, "c1", getenv)
	if err != nil {
		t.Fatal(err)
	}
	if d.Git == nil || d.Cache == nil || d.ClusterID != "c1" || d.FQDN != "t1.example.invalid" || d.SyncWait != 15*time.Second {
		t.Fatalf("deps %+v", d)
	}
	if got := strings.Join(d.ParentDomains, " "); got != "orgs.example west.orgs.example" {
		t.Errorf("the parent domains %q, want both of the Sovereign", got)
	}
	// Without its records the application-controller refuses what the platform itself wrote (ADR-0078).
	if d.Records == nil || d.Records.Client == nil || d.Records.Namespace != "catalyst-system" {
		t.Fatalf("the dependencies keep no record of the Applications: %+v", d.Records)
	}
	env["CATALYST_INSTALL_VAULT_NAMESPACE"] = "platform"
	if other, err := newIntentDeps(f, "c1", getenv); err != nil || other.Records.Namespace != "platform" {
		t.Fatalf("the records are not in the Pod's own namespace: %+v, %v", other.Records, err)
	}
	if d.Everywhere == nil {
		t.Fatal("the dependencies cannot read what the shared instances of the regions hold: a removal would never name a bucket or a database that stands")
	}
	if d.OwnGit != nil {
		t.Fatalf("the API's own Git access without its token: %#v; want none", d.OwnGit)
	}
	// SVC-666: the repository of a removed Organization outlives its robot; the API reads it with its own access.
	env["CATALYST_GITEA_TOKEN"] = "own"
	if d, err = newIntentDeps(f, "c1", getenv); err != nil || d.OwnGit == nil {
		t.Fatalf("the API's own Git access with its token: %+v %v; want it set", d, err)
	}
	if _, commits := d.OwnGit.(interface {
		Commit(context.Context, gitwrite.Change) (gitwrite.Result, error)
	}); commits {
		t.Fatal("the API's own Git access can commit; want a list alone")
	}
	env["CATALYST_GITEA_TOKEN"] = ""
	env["CATALYST_INTENT_SYNC_WAIT"] = "2s"
	if d, err = newIntentDeps(f, "c1", getenv); err != nil || d.SyncWait != 2*time.Second {
		t.Fatalf("sync wait 2s: %+v %v", d, err)
	}
	for _, bad := range []string{"soon", "0s", "-1s"} {
		env["CATALYST_INTENT_SYNC_WAIT"] = bad
		if _, err := newIntentDeps(f, "c1", getenv); err == nil {
			t.Errorf("no error for CATALYST_INTENT_SYNC_WAIT=%s", bad)
		}
	}
	env["CATALYST_INTENT_SYNC_WAIT"] = ""
	if _, err := newIntentDeps(nil, "c1", getenv); err == nil {
		t.Error("no error without a cache")
	}
	if _, err := newIntentDeps(f, "", getenv); err == nil {
		t.Error("no error without a cluster identifier")
	}
}

// applyWriter plays Flux for one cluster: each committed upsert is created
// in that cluster's API.
type applyWriter struct {
	*fake.Writer
	cluster dynamic.Interface
}

func (w applyWriter) Commit(ctx context.Context, c gitwrite.Change) (gitwrite.Result, error) {
	res, err := w.Writer.Commit(ctx, c)
	if err != nil || !res.Committed {
		return res, err
	}
	for _, fc := range c.Files {
		obj := &unstructured.Unstructured{}
		if err := yaml.Unmarshal(fc.Content, &obj.Object); err != nil {
			return res, err
		}
		if _, err := w.cluster.Resource(intentTestGVR).Namespace(obj.GetNamespace()).Create(ctx, obj, metav1.CreateOptions{}); err != nil {
			return res, err
		}
	}
	return res, nil
}

// TestIntentSubmitThroughCache runs Submit against the real informer cache
// through the adapter: the wait ends when the Application with the new
// change identifier arrives in cluster c1.
func TestIntentSubmitThroughCache(t *testing.T) {
	f, c1, _ := intentTestFactory(t)
	w := fake.New()
	t.Cleanup(w.Close)
	d := intent.Deps{Git: applyWriter{Writer: w, cluster: c1}, Cache: newIntentCache(f), ClusterID: "c1", SyncWait: 5 * time.Second}
	obj := &unstructured.Unstructured{}
	if err := yaml.Unmarshal([]byte("apiVersion: apps.openova.io/v1\nkind: Application\nmetadata:\n  name: site\n  namespace: acme\nspec:\n  environmentRef: acme-prod\n  blueprintRef:\n    name: bp-wordpress\n    version: 1.3.0\n"), &obj.Object); err != nil {
		t.Fatal(err)
	}
	out, err := intent.Submit(context.Background(), d, gitwrite.OrgIntent("acme"), gitwrite.Repo{Owner: "acme", Name: "catalyst-tenant"},
		[]*unstructured.Unstructured{obj}, nil, func(o *unstructured.Unstructured) string { return "intent/applications/" + o.GetName() + ".yaml" },
		"Install site", gitwrite.Identity{}, gitwrite.ViaAPI, gitwrite.AbsentSHA, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !out.Applied || out.Noop {
		t.Fatalf("outcome %+v", out)
	}
	got := newIntentCache(f).Get("c1", "application", "acme", "site")
	if got == nil || got.GetAnnotations()[intent.ChangeIDAnnotation] != out.ChangeID {
		t.Fatalf("cache holds %v", got)
	}
}

// entitlementTestBus runs the server of the chart with the stream
// CATALYST_ORG, and returns its URL and a JetStream client of it.
func entitlementTestBus(t *testing.T) (string, jetstream.JetStream) {
	t.Helper()
	url := natstest.Start(t, t.TempDir()).URL
	nc, err := nats.Connect(url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nc.Close)
	js, _ := jetstream.New(nc)
	commerceTestUntil(t, "the stream is created", func() bool {
		_, err := js.CreateStream(context.Background(), jetstream.StreamConfig{Name: "CATALYST_ORG", Subjects: []string{"catalyst.>"}})
		return err == nil
	})
	return url, js
}

// TestStartEntitlementConsumer: with a CATALYST_NATS_URL of blanks nothing
// starts. With a URL, building the router registers the durable consumer
// catalyst-api-entitlement on CATALYST_ORG; a published decision is not
// acknowledged while the Organization routes have no dependencies, and once
// orgIntakeIntent hands them over it is answered with them: a decision about
// an Organization the fleet repository and the cluster do not hold is
// acknowledged and recorded on the audit bus as entitlement-decision-refused.
func TestStartEntitlementConsumer(t *testing.T) {
	if startEntitlementConsumer(context.Background(), slog.New(slog.NewTextHandler(io.Discard, nil)), func(string) string { return " \t" }, nil) {
		t.Fatal("started with a CATALYST_NATS_URL of blanks")
	}
	orgIntakeIntent.set(nil)
	t.Cleanup(func() { orgIntakeIntent.set(nil) })
	defer func(d time.Duration) { entitlementRedeliver = d }(entitlementRedeliver)
	entitlementRedeliver = 100 * time.Millisecond
	url, js := entitlementTestBus(t)
	ctx := context.Background()
	d, bus := goldenDeps(), audit.NewBus(audit.BusConfig{})
	d.h.SetAuditBus(bus)
	t.Setenv("CATALYST_NATS_URL", " "+url+" ")
	buildRouter(d)
	consumer := func() jetstream.ConsumerInfo {
		c, err := js.Consumer(ctx, "CATALYST_ORG", "catalyst-api-entitlement")
		if err != nil {
			return jetstream.ConsumerInfo{}
		}
		return *c.CachedInfo()
	}
	commerceTestUntil(t, "the consumer catalyst-api-entitlement is registered", func() bool { return consumer().Name == "catalyst-api-entitlement" })
	const id = "01JCE0R6N00000000000000009"
	data, _ := json.Marshal(map[string]any{"decisionId": id, "sequence": 1, "organization": "ghost", "decision": "suspend"})
	ce, _ := json.Marshal(map[string]any{"specversion": "1.0", "id": id, "type": "io.openova.catalyst.entitlement.decision.v1", "source": "chargeback/t01.omani.works",
		"subject": "ghost", "time": time.Now().UTC(), "datacontenttype": "application/json", "data": json.RawMessage(data)})
	if _, err := js.Publish(ctx, "catalyst.entitlement.decision.v1", ce); err != nil {
		t.Fatal(err)
	}
	commerceTestUntil(t, "the decision is delivered again and not acknowledged", func() bool {
		i := consumer()
		return i.Delivered.Stream == 1 && i.NumRedelivered > 0 && i.AckFloor.Stream == 0
	})
	if ev := bus.List("", nil, 0); len(ev) != 0 {
		t.Fatalf("the audit bus holds %+v before the Organizations are ready; want nothing", ev)
	}
	w := fake.New()
	t.Cleanup(w.Close)
	orgIntakeIntent.set(func(context.Context) (intent.Deps, error) {
		return intent.Deps{Git: w, Cache: emptyCache{}, ClusterID: "c1", FQDN: "t01.omani.works", SyncWait: time.Second}, nil
	})
	commerceTestUntil(t, "the decision is acknowledged", func() bool { i := consumer(); return i.AckFloor.Stream == 1 && i.NumAckPending == 0 })
	ev := bus.List("", nil, 0)
	if len(ev) != 1 || ev[0].AuditType != "entitlement-decision-refused" || ev[0].Actor != "catalyst-api" || ev[0].Result != "error" ||
		!strings.HasPrefix(ev[0].Detail, "decision event "+id+": ") || !strings.Contains(ev[0].Detail, "ghost") {
		t.Fatalf("the audit bus holds %+v; want one entitlement-decision-refused event of %s about ghost", ev, id)
	}
	if n := len(w.Commits()); n != 0 {
		t.Fatalf("%d commits; want none", n)
	}
}
