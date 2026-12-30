package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kfake "k8s.io/client-go/kubernetes/fake"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance/decisions"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/handler"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

// robotTokens answers "tok-<robot>", or err.
type robotTokens struct{ err error }

func (r robotTokens) Token(_ context.Context, robot string) (string, error) {
	return "tok-" + robot, r.err
}

// commitOf asks Gitea for the last commit of the path on the fleet
// repository's branch, with the robot's token, and names it; every other
// answer is an error.
func TestSnapshotCommitOf(t *testing.T) {
	const path = "clusters/s.example.test/evidence/posture/2026/2026-12-07.json"
	for name, c := range map[string]struct {
		tokenErr error
		status   int
		body     string
		want     string // "" : an error
		asked    bool
	}{
		"the newest commit":   {status: http.StatusOK, body: `[{"sha":"abc"},{"sha":"def"}]`, want: "abc", asked: true},
		"no commit":           {status: http.StatusOK, body: `[]`, asked: true},
		"a commit with no id": {status: http.StatusOK, body: `[{"sha":""}]`, asked: true},
		"not found":           {status: http.StatusNotFound, body: `{"message":"not found"}`, asked: true},
		"not JSON":            {status: http.StatusOK, body: `<html>`, asked: true},
		"no token":            {tokenErr: errors.New("openbao: sealed")},
	} {
		asked := false
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			asked = true
			want := url.Values{"sha": {"main"}, "path": {path}, "limit": {"1"}, "stat": {"false"}, "verification": {"false"}, "files": {"false"}}
			if r.Method != http.MethodGet || r.URL.Path != "/api/v1/repos/openova/sovereign-regions/commits" || r.URL.Query().Encode() != want.Encode() {
				t.Errorf("%s: %s %s, want GET /api/v1/repos/openova/sovereign-regions/commits?%s", name, r.Method, r.URL.RequestURI(), want.Encode())
			}
			if got := r.Header.Get("Authorization"); got != "token tok-catalyst-fleet-bot" {
				t.Errorf("%s: Authorization %q", name, got)
			}
			w.WriteHeader(c.status)
			_, _ = io.WriteString(w, c.body)
		}))
		cfg := gitwrite.Config{BaseURL: srv.URL + "/", Tokens: robotTokens{err: c.tokenErr}}
		got, err := commitOf(cfg, gitwrite.FleetEvidence("s.example.test").Robot)(context.Background(), path)
		srv.Close()
		if got != c.want || (err == nil) != (c.want != "") || asked != c.asked {
			t.Errorf("%s: %q, %v (Gitea asked: %v), want %q (asked: %v)", name, got, err, asked, c.want, c.asked)
		}
	}
}

// lister is an informer store of one cluster, c1: objects by kind.
type lister map[string][]*unstructured.Unstructured

func (l lister) List(cluster, kind string, _ labels.Selector) ([]*unstructured.Unstructured, time.Duration, error) {
	if cluster != "c1" {
		return nil, 0, errors.New("no cluster " + cluster)
	}
	return l[kind], 0, nil
}

// decisionCounts counts the decisions of the target's cluster by state;
// revoked, rejected, expired and resolved ones count nowhere, and a target
// with no read model measures nothing.
func TestSnapshotDecisionCounts(t *testing.T) {
	now := time.Date(2026, 12, 7, 0, 10, 0, 0, time.UTC)
	in := func(d time.Duration) *time.Time { t := now.Add(d); return &t }
	jane, omar := decisions.Identity{Email: "jane@example.org"}, decisions.Identity{Email: "omar@example.org"}
	ok := []decisions.Approval{{By: omar, At: now.Add(-time.Hour), Verdict: decisions.VerdictApprove}}
	waiver := func(exp *time.Time, a []decisions.Approval) decisions.Spec {
		return decisions.Spec{Decision: decisions.Waive, RequestedBy: jane, ExpiresAt: exp, Approvals: a,
			Target: decisions.Target{Check: "probes-present", Namespace: "acme"}}
	}
	fix := func(due *time.Time) decisions.Spec {
		return decisions.Spec{Decision: decisions.Remediate, RequestedBy: jane, DueAt: due,
			Target: decisions.Target{Check: "probes-present", Namespace: "acme", Kind: "Deployment", Name: "web"}}
	}
	revoked := waiver(in(time.Hour), ok)
	revoked.Revoked = &decisions.Revocation{By: omar, At: now}
	rejected := waiver(in(time.Hour), []decisions.Approval{{By: omar, At: now, Verdict: decisions.VerdictReject}})
	l := lister{k8scache.KindComplianceModel: {{Object: map[string]any{
		"apiVersion": "compliance.openova.io/v1alpha1", "kind": "ComplianceModel", "metadata": map[string]any{"name": compliance.ModelObjectName},
		"spec": map[string]any{"waivers": map[string]any{"requiredApprovals": int64(1), "maxDays": int64(30)}},
	}}}}
	for name, s := range map[string]decisions.Spec{
		"cd-active": waiver(in(time.Hour), ok), "cd-active-2": waiver(in(2*time.Hour), ok), "cd-pending": waiver(in(time.Hour), nil),
		"cd-expired": waiver(in(0), ok), "cd-revoked": revoked, "cd-rejected": rejected,
		"cd-open": fix(in(time.Minute)), "cd-overdue": fix(in(0)), "cd-overdue-2": fix(nil),
	} {
		o, err := decisions.Decision{Name: name, Spec: s}.Object()
		if err != nil {
			t.Fatal(err)
		}
		l[k8scache.KindComplianceDecision] = append(l[k8scache.KindComplianceDecision], o)
	}
	src := decisions.NewSource(l)
	got, err := decisionCounts(src, compliance.Target{Cluster: "c1"}, now)
	if want := (compliance.DecisionCounts{Active: 2, Pending: 1, RemediationOpen: 1, RemediationOverdue: 2}); err != nil || got != want {
		t.Fatalf("counts %+v, %v; want %+v", got, err, want)
	}
	// Decisions not read are an error (null with the reason in the snapshot), never zeros.
	for name, c := range map[string]struct {
		src     *decisions.Source
		cluster string
	}{
		"a cluster the store does not hold": {src, "c2"},
		"no informer cache":                 {decisions.NewSource(nil), "c1"},
		"a decision that does not parse": {decisions.NewSource(lister{k8scache.KindComplianceDecision: {{Object: map[string]any{
			"apiVersion": "compliance.openova.io/v1alpha1", "kind": "ComplianceDecision", "metadata": map[string]any{"name": "cd-bad"},
			"spec": map[string]any{"approvals": "not a list"}}}}}), "c1"},
	} {
		if got, err := decisionCounts(c.src, compliance.Target{Cluster: c.cluster}, now); err == nil || got != (compliance.DecisionCounts{}) {
			t.Errorf("%s: %+v, %v; want an error and no counts", name, got, err)
		}
	}
	// A cluster read with no decision counts zeros.
	if got, err := decisionCounts(decisions.NewSource(lister{k8scache.KindComplianceDecision: {}}), compliance.Target{Cluster: "c1"}, now); err != nil || got != (compliance.DecisionCounts{}) {
		t.Fatalf("a cluster with no decision: %+v, %v; want zeros", got, err)
	}
}

// lockedBuffer is a log sink the timer's goroutine and the test share.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// decisionCache is a running informer cache of the cluster c1 that holds one
// open remediation request.
func decisionCache(t *testing.T, log *slog.Logger) *k8scache.Factory {
	t.Helper()
	gvr := schema.GroupVersionResource{Group: "compliance.openova.io", Version: "v1alpha1", Resource: "compliancedecisions"}
	reg := k8scache.NewRegistry()
	if err := reg.Add(k8scache.Kind{Name: k8scache.KindComplianceDecision, GVR: gvr}); err != nil {
		t.Fatal(err)
	}
	scheme := runtime.NewScheme()
	scheme.AddKnownTypeWithName(gvr.GroupVersion().WithKind("ComplianceDecision"), &unstructured.Unstructured{})
	scheme.AddKnownTypeWithName(gvr.GroupVersion().WithKind("ComplianceDecisionList"), &unstructured.UnstructuredList{})
	due := time.Now().Add(24 * time.Hour)
	o, err := decisions.Decision{Name: "cd-open", Spec: decisions.Spec{Decision: decisions.Remediate, RequestedBy: decisions.Identity{Email: "jane@example.org"}, DueAt: &due,
		Target: decisions.Target{Check: "probes-present", Namespace: "acme", Kind: "Deployment", Name: "web"}}}.Object()
	if err != nil {
		t.Fatal(err)
	}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme, map[schema.GroupVersionResource]string{gvr: "ComplianceDecisionList"}, o)
	f, err := k8scache.NewFactory(k8scache.Config{Logger: log, Registry: reg,
		Clusters: []k8scache.ClusterRef{{ID: "c1", DynamicClient: dyn, CoreClient: kfake.NewSimpleClientset()}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(f.Stop)
	if err := f.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	for start := time.Now(); ; time.Sleep(20 * time.Millisecond) {
		if objs, _, err := f.List("c1", k8scache.KindComplianceDecision, labels.Everything()); err == nil && len(objs) == 1 {
			return f
		}
		if time.Since(start) > 10*time.Second {
			t.Fatal("the decision never reached the cache")
		}
	}
}

// Without the configuration of the commit library the snapshots have no Git
// (routes R16 and R20 answer 503) and no timer runs; with it they commit as
// the fleet robot and the timer runs on the context given, none once that
// context has ended. The decisions are read from the handler's informer
// cache: an error without one. The cache is set before a timer runs, which
// reads it.
func TestNewSnapshotsWiring(t *testing.T) {
	logs := &lockedBuffer{}
	log := slog.New(slog.NewTextHandler(logs, nil))
	h := handler.NewWithJobsStore(log, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	const timer = "compliance: the daily posture snapshot timer runs"

	s := newSnapshots(ctx, log, h, env(map[string]string{"SOVEREIGN_FQDN": "s.example.test"}))
	if s.Git != nil || s.CommitOf != nil || s.FQDN != "s.example.test" || s.Sovereign == nil || s.Decisions == nil {
		t.Fatalf("no Gitea configured: %+v, want no Git and no commit reader", s)
	}
	if _, ok := s.Sovereign(); ok {
		t.Fatal("a handler with no compliance plane gives a snapshot target")
	}
	if strings.Contains(logs.String(), timer) {
		t.Fatal("the snapshot timer runs with no commit library")
	}
	if got, err := s.Decisions(compliance.Target{Cluster: "c1"}, time.Now()); err == nil || got != (compliance.DecisionCounts{}) {
		t.Fatalf("no informer cache: decisions %+v, %v; want an error and no counts", got, err)
	}

	git := env(map[string]string{"SOVEREIGN_FQDN": "s.example.test",
		"CATALYST_GITEA_URL": "http://gitea.invalid", "CATALYST_OPENBAO_ADDR": "http://openbao.invalid"})
	ended, end := context.WithCancel(context.Background())
	end()
	if s = newSnapshots(ended, log, h, git); s.Git == nil || strings.Contains(logs.String(), timer) {
		t.Fatalf("Gitea configured, the context ended: Git %v; want the commit library and no timer; log:\n%s", s.Git, logs.String())
	}

	h.SetK8sCache(decisionCache(t, log), k8scache.NewSARCache(), "")
	s = newSnapshots(ctx, log, h, git)
	if s.Git == nil || s.CommitOf == nil {
		t.Fatalf("Gitea configured: %+v, want the commit library and the commit reader", s)
	}
	if !strings.Contains(logs.String(), timer) {
		t.Fatalf("Gitea configured: the snapshot timer was not started; log:\n%s", logs.String())
	}
	if got, err := s.Decisions(compliance.Target{Cluster: "c1"}, time.Now()); err != nil || got != (compliance.DecisionCounts{RemediationOpen: 1}) {
		t.Fatalf("the informer cache of the handler: decisions %+v, %v; want one open remediation request", got, err)
	}
}

// The router of catalyst-api gives the compliance routes their snapshots
// (routes_sovereigns.go): with the commit library configured, route R16 of
// a Sovereign whose compliance aggregator is wired reads the fleet
// repository (out of reach here), never "the commit library is not
// configured", and route R20 reads the aggregator's read model, never "not
// wired". The timer runs on routeDeps.ctx, which has ended here, so none
// starts.
func TestRouterWiresTheSnapshots(t *testing.T) {
	t.Setenv("SOVEREIGN_FQDN", "s.example.test")
	t.Setenv("CATALYST_GITEA_URL", "http://127.0.0.1:1")
	t.Setenv("CATALYST_OPENBAO_ADDR", "http://127.0.0.1:1")
	logs := &lockedBuffer{}
	d := goldenDeps()
	d.log = slog.New(slog.NewTextHandler(logs, nil))
	d.h = handler.NewWithJobsStore(d.log, nil)
	d.h.SetComplianceHandler(handler.NewComplianceHandler(handler.ComplianceConfig{}, d.log, nil))
	ended, end := context.WithCancel(context.Background())
	end()
	d.ctx = ended
	rec := httptest.NewRecorder()
	buildRouter(d).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/sovereigns/s1/compliance/history", nil))
	// The read asks the token of the fleet repository's robot, which nothing here serves.
	if rec.Code == http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "token of catalyst-fleet-bot") || strings.Contains(rec.Body.String(), "not configured") {
		t.Fatalf("R16 through the router: HTTP %d %s; want the fleet repository read with the token of its robot", rec.Code, rec.Body.String())
	}
	if strings.Contains(logs.String(), "the daily posture snapshot timer runs") {
		t.Fatalf("a timer started on another context than routeDeps.ctx; log:\n%s", logs.String())
	}

	// The Sovereign the snapshots read, R20's and the timer's, is the
	// aggregator of the handler: the cluster the empty Sovereign id resolves
	// to (none, with no informer cache), with its read model.
	if tg, ok := newSnapshots(ended, d.log, d.h, os.Getenv).Sovereign(); !ok || tg.Model == nil || tg.Cluster != "" {
		t.Errorf("the snapshot target of a wired aggregator: %+v, %v; want the read model of the cluster \"\"", tg, ok)
	}
	// R20 through the router reads that read model, which has loaded no
	// model here, and never answers that the aggregator is not wired.
	req := httptest.NewRequest(http.MethodPost, "/api/v1/sovereigns/s1/compliance/snapshot", nil)
	req = req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, &auth.Claims{Email: "admin@example.invalid", Tier: "admin"}))
	rec = httptest.NewRecorder()
	buildRouter(d).ServeHTTP(rec, req)
	var body struct{ Error string }
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || rec.Code != http.StatusServiceUnavailable || body.Error != "model-not-loaded" {
		t.Fatalf("R20 through the router: HTTP %d %s; want the read model's answer model-not-loaded, never not-wired", rec.Code, rec.Body.String())
	}
}
