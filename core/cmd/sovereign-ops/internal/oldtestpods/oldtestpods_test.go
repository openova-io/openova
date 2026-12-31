package oldtestpods

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
)

const (
	before = "2026-12-20T10:00:00Z"
	update = "2026-12-28T10:00:00Z"
	after  = "2026-12-28T11:00:00Z"
)

// cluster is an API server with the Jobs, releases and Pods of a test. It
// answers only what the subcommand has the right to ask.
type cluster struct {
	t        *testing.T
	jobs     []map[string]any
	releases []map[string]any
	pods     map[string]map[string]any // <namespace>/<name>
	deleted  []string
	answer   func(w http.ResponseWriter, r *http.Request) bool
}

func (c *cluster) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer secret" {
		c.t.Errorf("%s %s without the token", r.Method, r.URL)
	}
	if c.answer != nil && c.answer(w, r) {
		return
	}
	write := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/apis/batch/v1/jobs":
		if got := r.URL.Query().Get("labelSelector"); got != Label+"=true" {
			c.t.Errorf("the Jobs are asked with selector %q", got)
		}
		write(map[string]any{"items": c.jobs})
	case r.Method == http.MethodGet && r.URL.Path == "/apis/helm.toolkit.fluxcd.io/v2/namespaces/flux-system/helmreleases":
		write(map[string]any{"items": c.releases})
	case strings.HasPrefix(r.URL.Path, "/api/v1/namespaces/"):
		p := strings.Split(r.URL.Path, "/")
		if len(p) != 7 || p[5] != "pods" {
			c.t.Fatalf("unexpected %s %s", r.Method, r.URL)
		}
		key := p[4] + "/" + p[6]
		pod, ok := c.pods[key]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Method == http.MethodGet {
			write(pod)
			return
		}
		var o struct {
			Preconditions struct {
				UID string `json:"uid"`
			} `json:"preconditions"`
		}
		if err := json.NewDecoder(r.Body).Decode(&o); err != nil || r.Method != http.MethodDelete {
			c.t.Fatalf("%s %s: %v", r.Method, r.URL, err)
		}
		if o.Preconditions.UID != pod["metadata"].(map[string]any)["uid"] {
			c.t.Errorf("%s is deleted with uid %q", key, o.Preconditions.UID)
		}
		c.deleted = append(c.deleted, key)
		delete(c.pods, key)
		write(pod)
	default:
		c.t.Fatalf("unexpected %s %s", r.Method, r.URL)
	}
}

func (c *cluster) run() ([]string, error) {
	c.t.Helper()
	srv := httptest.NewServer(c)
	defer srv.Close()
	return (&apiServer{base: srv.URL, token: "secret", client: srv.Client()}).sweep(context.Background())
}

func object(ns, name, created string) map[string]any {
	return map[string]any{"metadata": map[string]any{"namespace": ns, "name": name, "creationTimestamp": created, "uid": "u-" + name}}
}

// pod is a bare Helm test Pod; change edits its metadata.
func pod(ns, name, created string, change func(m map[string]any)) map[string]any {
	p := object(ns, name, created)
	m := p["metadata"].(map[string]any)
	m["annotations"] = map[string]any{hook: "test"}
	if change != nil {
		change(m)
	}
	return p
}

func release(ns, target string, spec map[string]any, excluded ...string) map[string]any {
	filters := []map[string]any{{"name": "kept", "exclude": false}}
	for _, n := range excluded {
		filters = append(filters, map[string]any{"name": n, "exclude": true})
	}
	if spec == nil {
		spec = map[string]any{}
	}
	spec["test"] = map[string]any{"enable": true, "filters": filters}
	if target != "" {
		spec["targetNamespace"] = target
	}
	return map[string]any{"metadata": map[string]any{"namespace": ns, "name": "r"}, "spec": spec}
}

func TestOldTestPodsAreDeletedAndEveryOtherPodStays(t *testing.T) {
	c := &cluster{t: t,
		jobs: []map[string]any{
			object("gitea", "gitea-function-test", update),
			object("loki", "loki-function-test", update),
			object("a", "owned-function-test", update),
			object("a", "newer-function-test", update),
			object("a", "nohook-function-test", update),
			object("a", "going-function-test", update),
			object("a", "gone-function-test", update),
		},
		releases: []map[string]any{
			release("flux-system", "nats-system", nil, "nats-jetstream-test-request-reply"),
			release("flux-system", "", nil, "own-namespace-test"),
			release("flux-system", "elsewhere", map[string]any{"kubeConfig": map[string]any{"secretRef": map[string]any{"name": "k"}}}, "remote-test"),
		},
		pods: map[string]map[string]any{
			"gitea/gitea-function-test": pod("gitea", "gitea-function-test", before, nil),
			"loki/loki-function-test": pod("loki", "loki-function-test", before, func(m map[string]any) {
				m["annotations"] = map[string]any{hook: "post-install, test"}
			}),
			"a/owned-function-test": pod("a", "owned-function-test", before, func(m map[string]any) {
				m["ownerReferences"] = []any{map[string]any{"kind": "Job"}}
			}),
			"a/newer-function-test":  pod("a", "newer-function-test", after, nil),
			"a/nohook-function-test": object("a", "nohook-function-test", before),
			"a/going-function-test": pod("a", "going-function-test", before, func(m map[string]any) {
				m["deletionTimestamp"] = after
			}),
			"nats-system/nats-jetstream-test-request-reply": pod("nats-system", "nats-jetstream-test-request-reply", before, nil),
			"flux-system/own-namespace-test":                pod("flux-system", "own-namespace-test", before, nil),
			"elsewhere/remote-test":                         pod("elsewhere", "remote-test", before, nil),
			"nats-system/kept":                              pod("nats-system", "kept", before, nil),
			// Its release still has the older form: no Job of its name.
			"b/older-function-test": pod("b", "older-function-test", before, nil),
		},
	}
	want := []string{"flux-system/own-namespace-test", "gitea/gitea-function-test", "loki/loki-function-test", "nats-system/nats-jetstream-test-request-reply"}
	evidence, err := c.run()
	if err != nil || !reflect.DeepEqual(c.deleted, want) {
		t.Fatalf("deleted %q, error %v; want %q", c.deleted, err, want)
	}
	if len(evidence) != 4 || evidence[1] != "deleted the old test Pod gitea/gitea-function-test" {
		t.Errorf("evidence %q", evidence)
	}
	// The next run finds nothing.
	c.deleted = nil
	if evidence, err := c.run(); err != nil || len(evidence) != 0 || len(c.deleted) != 0 {
		t.Errorf("second run: evidence %q, deleted %q, error %v", evidence, c.deleted, err)
	}
}

func TestOneFailureDoesNotKeepTheOthers(t *testing.T) {
	for _, tc := range []struct {
		name      string
		code      int
		method    string
		transient bool
		fails     bool
	}{
		{"refused", 403, http.MethodDelete, false, true},
		{"busy", 429, http.MethodDelete, true, true},
		{"broken", 500, http.MethodGet, true, true},
		{"replaced since the read", 409, http.MethodDelete, false, false},
		{"gone since the read", 404, http.MethodDelete, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &cluster{t: t,
				jobs: []map[string]any{object("a", "x-function-test", update), object("b", "y-function-test", update)},
				pods: map[string]map[string]any{
					"a/x-function-test": pod("a", "x-function-test", before, nil),
					"b/y-function-test": pod("b", "y-function-test", before, nil),
				},
				answer: func(w http.ResponseWriter, r *http.Request) bool {
					if r.Method != tc.method || !strings.HasSuffix(r.URL.Path, "/x-function-test") {
						return false
					}
					w.WriteHeader(tc.code)
					_, _ = io.WriteString(w, `{"message":"in its own words"}`)
					return true
				},
			}
			evidence, err := c.run()
			if !reflect.DeepEqual(c.deleted, []string{"b/y-function-test"}) || len(evidence) != 1 {
				t.Errorf("deleted %q, evidence %q", c.deleted, evidence)
			}
			if (err != nil) != tc.fails || errors.Is(err, ops.ErrTransient) != tc.transient {
				t.Errorf("error %v", err)
			}
			if err != nil && !strings.Contains(err.Error(), "in its own words") {
				t.Errorf("error %v without the words of the server", err)
			}
		})
	}
}

// A list that cannot be read deletes nothing.
func TestUnreadListDeletesNothing(t *testing.T) {
	for _, list := range []string{"/jobs", "/helmreleases"} {
		c := &cluster{t: t,
			jobs: []map[string]any{object("a", "x-function-test", update)},
			pods: map[string]map[string]any{"a/x-function-test": pod("a", "x-function-test", before, nil)},
			answer: func(w http.ResponseWriter, r *http.Request) bool {
				if !strings.HasSuffix(r.URL.Path, list) {
					return false
				}
				w.WriteHeader(http.StatusForbidden)
				return true
			},
		}
		if _, err := c.run(); err == nil || errors.Is(err, ops.ErrTransient) || len(c.deleted) != 0 {
			t.Errorf("%s: error %v, deleted %q", list, err, c.deleted)
		}
	}
}

func TestMainNeedsNoArgumentAndACluster(t *testing.T) {
	if _, err := Main(context.Background(), []string{"x"}, io.Discard); err == nil || err.Error() != usage {
		t.Errorf("error %v", err)
	}
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	if _, err := Main(context.Background(), nil, io.Discard); err == nil || !strings.Contains(err.Error(), "no Kubernetes service address") {
		t.Errorf("error %v", err)
	}
}

// The folder of slot 06c applies the CronJob in every region, with exactly
// the rights its requests need.
func TestManifest(t *testing.T) {
	const dir = "../../../../../clusters/_template/release-sync/"
	kit, err := os.ReadFile(dir + "kustomization.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var k struct{ Resources []string }
	if err := yaml.Unmarshal(kit, &k); err != nil || !slices.Contains(k.Resources, "old-test-pods.yaml") {
		t.Fatalf("resources %q, error %v", k.Resources, err)
	}
	raw, err := os.ReadFile(dir + "old-test-pods.yaml")
	if err != nil {
		t.Fatal(err)
	}
	type rule struct{ APIGroups, Resources, Verbs []string }
	rules := map[string][]rule{}
	seen := false
	for _, doc := range strings.Split(string(raw), "\n---\n") {
		var o struct {
			Kind     string
			Metadata struct{ Namespace string }
			Rules    []rule
			Spec     struct {
				Suspend     bool
				JobTemplate struct {
					Spec struct {
						Template struct {
							Spec struct {
								ServiceAccountName string
								Containers         []struct{ Args []string }
							}
						}
					}
				}
			}
		}
		if err := yaml.Unmarshal([]byte(doc), &o); err != nil {
			t.Fatal(err)
		}
		if o.Rules != nil {
			rules[o.Kind+"/"+o.Metadata.Namespace] = o.Rules
		}
		if o.Kind == "CronJob" {
			seen = true
			p := o.Spec.JobTemplate.Spec.Template.Spec
			if o.Metadata.Namespace != "flux-system" || o.Spec.Suspend || p.ServiceAccountName != "old-test-pods" ||
				len(p.Containers) != 1 || !reflect.DeepEqual(p.Containers[0].Args, []string{"old-test-pods"}) {
				t.Errorf("the CronJob is %+v", o)
			}
		}
	}
	want := map[string][]rule{
		"ClusterRole/": {
			{[]string{"batch"}, []string{"jobs"}, []string{"list"}},
			{[]string{""}, []string{"pods"}, []string{"get", "delete"}},
		},
		"Role/flux-system": {{[]string{"helm.toolkit.fluxcd.io"}, []string{"helmreleases"}, []string{"list"}}},
	}
	if !seen || !reflect.DeepEqual(rules, want) {
		t.Errorf("CronJob found: %v; the rights are %+v, want %+v", seen, rules, want)
	}
}
