package suite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// complianceAPI answers the compliance routes of the console API from its fields.
type complianceAPI struct {
	sync.Mutex
	num, den     int
	resources    map[string][2]int // the numerator and the denominator of one subject, by its key kind/namespace/name
	everySubject [2]int            // when set, the score of every subject that resources has no entry for
	violations   []map[string]string
	policies     []map[string]string
	frames       chan string // each text goes to the open stream as the data of one change frame
	waiting      bool        // the seed is applied and its frame is not sent yet
	early        int         // requests that arrived while waiting
}

func (a *complianceAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	route := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
	if route == "stream" {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, ": connected cluster=c1\n\n") // the stream of the API sends no snapshot (CMP-053)
		for seq := 1; ; seq++ {
			w.(http.Flusher).Flush()
			select {
			case text := <-a.frames:
				_, _ = fmt.Fprintf(w, "id: %d\nevent: change\ndata: %s\n\n", seq, text)
			case <-r.Context().Done():
				return
			}
		}
	}
	a.Lock()
	defer a.Unlock()
	if a.waiting {
		a.early++
	}
	body := map[string]any{"items": a.policies}
	switch route {
	case "scorecard":
		body = map[string]any{"sovereign": map[string]int{"numerator": a.num, "denominator": a.den}}
	case "resource": // a subject without a verdict answers zero and zero, as the API does
		q := r.URL.Query()
		key := q.Get("kind") + "/" + q.Get("ns") + "/" + q.Get("name")
		s, found := a.resources[key]
		if !found && a.everySubject != [2]int{} {
			s, found = a.everySubject, true
		}
		body = map[string]any{"resource": key, "found": found, "numerator": s[0], "denominator": s[1]}
	case "violations": // one item per page: the check must read every page
		offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
		body = map[string]any{"total": len(a.violations),
			"items": a.violations[min(offset, len(a.violations)):min(offset+1, len(a.violations))]}
	}
	_ = json.NewEncoder(w).Encode(body)
}

// complianceRun runs one check against the fake API the way the runner does.
// It fails the test unless the check passed (want is empty) or failed with a
// reason that holds want.
func complianceRun(t *testing.T, a *complianceAPI, c Check, want string) {
	t.Helper()
	srv := httptest.NewServer(a)
	defer srv.Close()
	cc := &CheckContext{API: api.New(srv.URL, "session"), Deploy: &DeploymentInfo{ID: "dep"}, Regions: []kube.Region{{ID: "region-a"}}}
	r := &runner{out: io.Discard, run: &Run{Mode: "run"}}
	r.runChecks(context.Background(), &Manifest{Checks: []ManifestCheck{entry(c.ID(), StateExpectedFail)}}, []Check{c}, cc, true)
	if res := r.run.Checks[0]; (want == "") != (res.Status == Pass) || !strings.Contains(res.Reason, want) {
		t.Fatalf("status %s, reason %q; want a reason that holds %q (empty: PASS)", res.Status, res.Reason, want)
	}
}

func TestCompliancePush(t *testing.T) {
	const image = "registry.example/proxy-ghcr/kyverno/kyverno:v1.18.0"
	for fault, want := range map[string]string{
		"":        "", // the seed is counted, pushed and dropped
		"empty":   "scorecard empty",
		"refused": "admission webhook denied the request",
		// The stream sends no frame before the seed's: no snapshot (CMP-053).
		"silent": "not within 1s (0 frames read): no frame arrived",
		// CMP-053: a frame counts only as a change frame naming the seed's
		// workload <cluster>/<ns>/Deployment/cmp-bad. A frame of the same
		// name in another namespace, one naming only the seed's namespace, and
		// the score frame the stream sent before do not count.
		"elsewhere": "not within 1s (1 frames read): no change frame named the seed's workload",
		"namespace": "not within 1s (1 frames read): no change frame named the seed's workload",
		"score":     "not within 1s (1 frames read): no change frame named the seed's workload",
		"uncounted": "the seed's own score numerator 0 and denominator 0 (before the seed 0 and 0)",
		"passes":    "the seed's own score numerator 5 and denominator 5 (before the seed 0 and 0)",
		"unlisted":  "0 violations of the seed",
		"kept":      "the violations still list the seed 2 times",
		// Other resources leave the cluster between the two readings: the
		// Sovereign denominator falls while the seed is counted. It passes.
		"churn": "",
		// Other resources join the cluster: the Sovereign denominator and its
		// failures rise while the seed's own subject is not counted. It fails.
		"others": "the seed's own score numerator 0 and denominator 0 (before the seed 0 and 0), the Sovereign score numerator 93 and denominator 105",
		// The route answers the same score for a subject that does not exist yet.
		"preexisting": "has denominator 5 before the seed exists",
	} {
		t.Run("fault="+fault, func(t *testing.T) {
			a := &complianceAPI{num: 90, den: 100, resources: map[string][2]int{}, frames: make(chan string, 8)}
			switch fault {
			case "empty":
				a.den = 0
			case "preexisting":
				a.everySubject = [2]int{3, 5}
			}
			calls := []string{}
			kubectl := func(_ kube.Region, _ context.Context, stdin io.Reader, args ...string) ([]byte, error) {
				a.Lock()
				defer a.Unlock()
				calls = append(calls, strings.Join(args, " "))
				switch {
				case args[2] == "get":
					return []byte(image + "\n"), nil
				case args[0] == "delete":
					if fault != "kept" {
						a.violations = a.violations[:min(1, len(a.violations))]
					}
					a.frames <- `{"seq":9,"cluster":"c1","scopes":[{"scope":"sovereign","id":""}],"kinds":["finding"]}`
				case args[2] == "apply":
					ns, key := args[1], "deployment/"+args[1]+"/cmp-bad"
					var seed kube.Object
					b, _ := io.ReadAll(stdin)
					_ = json.Unmarshal(b, &seed)
					containers := seed.Objects("spec", "template", "spec", "containers")
					if !strings.HasPrefix(ns, "cmp-gate-") || seed.Namespace() != ns || seed.Get("spec", "replicas") != 0.0 ||
						len(containers) != 1 || containers[0].Str("image") != image {
						t.Errorf("the seed is not a Deployment of its namespace cmp-gate-... with zero replicas and one container of the image %s: %s", image, b)
					}
					if fault == "refused" {
						return nil, errors.New("admission webhook denied the request")
					}
					a.waiting = true
					time.AfterFunc(50*time.Millisecond, func() { // the API takes the seed in: its score, its violations, then its frame
						a.Lock()
						defer a.Unlock()
						a.waiting = false
						a.num, a.den = 93, 105 // the seed adds 3 passes and 2 failures
						a.resources[key] = [2]int{3, 5}
						a.resources["deployment/other/cmp-bad"] = [2]int{1, 2}
						a.violations = []map[string]string{{"resource": "deployment/other/cmp-bad", "namespace": "other", "policy": "p"},
							{"resource": key, "namespace": ns, "policy": "topology-spread"}, {"resource": key, "namespace": ns, "policy": "multi-replica-drainability"}}
						switch fault {
						case "silent":
							return
						case "uncounted":
							a.num, a.den = 90, 100
							delete(a.resources, key)
						case "passes":
							a.num = 95
							a.resources[key] = [2]int{5, 5}
						case "churn": // 8 passing subjects of other resources are gone again, as on 24 November
							a.num, a.den = 85, 97
						case "others": // other resources add the 3 passes and 2 failures, the seed's own subject is not counted
							delete(a.resources, key)
						case "unlisted":
							a.violations = a.violations[:1]
						}
						scopes := `{"scope":"workload","id":"c1/` + ns + `/Deployment/cmp-bad"},{"scope":"namespace","id":"c1/` + ns + `"}`
						switch fault {
						case "elsewhere":
							scopes = `{"scope":"workload","id":"c1/other/Deployment/cmp-bad"},{"scope":"namespace","id":"c1/other"}`
						case "namespace":
							scopes = `{"scope":"namespace","id":"c1/` + ns + `"}`
						case "score":
							a.frames <- `{"type":"score","score":{"scope":"resource","resource":"` + key + `"}}`
							return
						}
						a.frames <- `{"seq":2,"cluster":"c1","scopes":[` + scopes + `,{"scope":"sovereign","id":""}],"kinds":["finding"]}`
					})
				}
				return nil, nil
			}
			complianceRun(t, a, compliancePushCheck{kubectl: kubectl, wait: time.Second}, want)
			wantCalls := []string{}
			if fault != "empty" && len(calls) > 1 { // the seed is applied once, in one namespace, and that namespace is always deleted
				ns := strings.TrimPrefix(calls[1], "create namespace ")
				wantCalls = []string{"-n kyverno get deploy -o jsonpath={.items[0].spec.template.spec.containers[0].image}",
					"create namespace " + ns, "-n " + ns + " apply -f -", "delete namespace " + ns + " --wait=false --ignore-not-found"}
			}
			if !reflect.DeepEqual(calls, wantCalls) || a.early != 0 {
				t.Errorf("kubectl calls %q, want %q; %d requests while waiting for a frame, want 0", calls, wantCalls, a.early)
			}
		})
	}
}

func TestComplianceMode(t *testing.T) {
	const legacy = `{"items": [
	  {"metadata": {"name": "audits"}, "spec": {"validationFailureAction": "Audit", "rules": [{"name": "r", "validate": {}}]}},
	  {"metadata": {"name": "enforces"}, "spec": {"validationFailureAction": "Enforce"}},
	  {"metadata": {"name": "rule-enforces"}, "spec": {"validationFailureAction": "Audit", "rules": [{"name": "r", "validate": {"failureAction": "Enforce"}}]}},
	  {"metadata": {"name": "lower-case"}, "spec": {"validationFailureAction": "enforce"}},
	  {"metadata": {"name": "mutates"}, "spec": {"rules": [{"name": "r", "mutate": {}}]}}]}`
	const validating = `{"items": [
	  {"metadata": {"name": "denies"}, "spec": {"validationActions": ["Audit", "Deny"]}},
	  {"metadata": {"name": "warns"}, "spec": {"validationActions": ["Warn"]}}]}`
	const mutating = `{"items": [
	  {"metadata": {"name": "mutates-new"}, "spec": {"mutations": [{"patchType": "ApplyConfiguration"}]}}]}`
	const images = `{"items": [
	  {"metadata": {"name": "signed"}, "spec": {"validationActions": ["Deny"]}},
	  {"metadata": {"name": "signed-audit"}, "spec": {"validationActions": ["Audit"]}}]}`
	// The per-Organization Policy of the kit: a mutate rule and a validate rule
	// with failureAction Enforce; in org-b the same name audits.
	const legacyNs = `{"items": [
	  {"metadata": {"namespace": "org-a", "name": "org-platform-scope"}, "spec": {"rules": [{"name": "stamp", "mutate": {}}, {"name": "synced", "validate": {"failureAction": "Enforce"}}]}},
	  {"metadata": {"namespace": "org-b", "name": "org-platform-scope"}, "spec": {"validationFailureAction": "Audit", "rules": [{"name": "stamp", "mutate": {}}]}}]}`
	const validatingNs = `{"items": [
	  {"metadata": {"namespace": "org-a", "name": "ns-denies"}, "spec": {"validationActions": ["Deny"]}}]}`
	const mutatingNs = `{"items": [
	  {"metadata": {"namespace": "org-b", "name": "ns-mutates"}, "spec": {"mutations": [{"patchType": "ApplyConfiguration"}]}}]}`
	absent, refused := errors.New(`error: the server doesn't have a resource type "x"`), errors.New("connection refused")
	shown := func(pairs ...string) []map[string]string { // name, mode, name, mode, ...: the list of the API
		out := []map[string]string{{"name": "judged", "mode": "permissive", "source": "evaluator"}}
		for i := 0; i+1 < len(pairs); i += 2 {
			out = append(out, map[string]string{"name": pairs[i], "mode": pairs[i+1], "source": "kyverno"})
		}
		return out
	}
	old := []string{"audits", "permissive", "enforces", "enforcing", "rule-enforces", "enforce", "lower-case", "enforcing", "mutates", "audit"}
	newKinds := []string{"denies", "enforcing", "warns", "permissive", "mutates-new", "audit"}
	nsKinds := []string{"org-a/org-platform-scope", "enforcing", "org-b/org-platform-scope", "permissive", "org-a/ns-denies", "enforcing", "org-b/ns-mutates", "audit"}
	join := func(parts ...[]string) []string { return slices.Concat(parts...) }
	every := join(old, newKinds, nsKinds) // every engine object, each in its mode: 12 policies, 13 with "judged"
	// with is every, the mode of each name of pairs (name, mode, ...) set
	// to the given one; an empty mode leaves the name out.
	with := func(pairs ...string) []string {
		out := []string{}
		for i := 0; i+1 < len(every); i += 2 {
			name, mode := every[i], every[i+1]
			if j := slices.Index(pairs, name); j >= 0 && j%2 == 0 {
				mode = pairs[j+1]
			}
			if mode != "" {
				out = append(out, name, mode)
			}
		}
		return out
	}
	noObject := " the engine has no policy object of that name"
	for name, tc := range map[string]struct {
		policies                    []map[string]string
		legacyErr, validErr, mutErr error
		nsErr                       error  // of the three namespaced kinds
		image                       string // the ImageValidatingPolicy objects; empty: none
		imageErr                    error
		want                        string
	}{
		"every mode is the engine's":                 {policies: shown(every...)},
		"validating policies are not served":         {policies: shown(with("denies", "", "warns", "")...), validErr: absent},
		"mutating policies are not served":           {policies: shown(with("mutates-new", "")...), mutErr: absent},
		"only the mutating kind holds the policy":    {policies: shown(with("mutates-new", "audit")...)},
		"the API shows enforce, the mutation audits": {policies: shown(with("mutates-new", "enforcing")...), want: `1 of 13 policies differ: mutates-new: the API shows "enforcing" and the engine object carries audit`},
		"a mutating policy and its kind not served":  {policies: shown(every...), mutErr: absent, want: "1 of 13 policies differ: mutates-new:" + noObject},
		"the API shows audit, the engine enforces":   {policies: shown(with("enforces", "permissive")...), want: `1 of 13 policies differ: enforces: the API shows "permissive" and the engine object carries enforce`},
		"the API shows enforce, the engine audits":   {policies: shown(with("warns", "enforcing")...), want: `1 of 13 policies differ: warns: the API shows "enforcing" and the engine object carries audit`},
		"a mode word that is neither":                {policies: shown(with("audits", "relaxed")...), want: `1 of 13 policies differ: audits: the API shows "relaxed"`},
		"a policy without an engine object":          {policies: shown(append(with(), "ghost", "permissive")...), want: "1 of 14 policies differ: ghost:" + noObject},
		"the API lists no policy":                    {want: "nothing was measured: the API lists no policy"},
		"only a policy the API judges itself":        {policies: shown(), want: "nothing was measured: no listed policy has an engine object"},
		"the image policy in its mode":               {policies: shown(append(with(), "signed", "enforcing", "signed-audit", "permissive")...), image: images},
		"image policies are not served":              {policies: shown(every...), imageErr: absent},
		"the image policies cannot be read":          {policies: shown(every...), imageErr: refused, want: "connection refused"},
		"the API shows audit, the image policy denies": {policies: shown(append(with(), "signed", "permissive", "signed-audit", "permissive")...), image: images,
			want: `1 of 15 policies differ: signed: the API shows "permissive" and the engine object carries enforce`},
		"the API does not list an image policy":    {policies: shown(append(with(), "signed", "enforcing")...), image: images, want: "the API leaves out 1 of the engine's policy objects: signed-audit"},
		"no kind is served":                        {policies: shown(old...), legacyErr: absent, validErr: absent, mutErr: absent, imageErr: absent, want: "the cluster serves none of"},
		"the region cannot be read":                {policies: shown(old...), legacyErr: refused, want: "connection refused"},
		"the API shows audit, the Policy enforces": {policies: shown(with("org-a/org-platform-scope", "permissive")...), want: `1 of 13 policies differ: org-a/org-platform-scope: the API shows "permissive" and the engine object carries enforce`},
		"the API shows enforce, the Policy audits": {policies: shown(with("org-b/org-platform-scope", "enforcing")...), want: `1 of 13 policies differ: org-b/org-platform-scope: the API shows "enforcing" and the engine object carries audit`},
		"a Policy in a namespace without it":       {policies: shown(append(with(), "org-c/org-platform-scope", "permissive")...), want: "1 of 14 policies differ: org-c/org-platform-scope:" + noObject},
		"a bare name is no namespaced object":      {policies: shown(append(with(), "org-platform-scope", "enforcing")...), want: "1 of 14 policies differ: org-platform-scope:" + noObject},
		"a namespaced name is no cluster object":   {policies: shown(append(with(), "org-a/enforces", "enforcing")...), want: "1 of 14 policies differ: org-a/enforces:" + noObject},
		"the namespaced kinds are not served":      {policies: shown(join(old, newKinds, []string{"org-a/org-platform-scope", "enforcing"})...), nsErr: absent, want: "1 of 10 policies differ: org-a/org-platform-scope:" + noObject},
		"the namespaced kinds cannot be read":      {policies: shown(old...), nsErr: refused, want: "connection refused"},
		// CMP-024: the route leaves engine objects out. Before, the check
		// compared only what the route listed and passed on the missing data.
		"the API does not list a Policy":             {policies: shown(with("org-a/org-platform-scope", "")...), want: "the API leaves out 1 of the engine's policy objects: org-a/org-platform-scope"},
		"the API lists no namespaced policy":         {policies: shown(join(old, newKinds)...), want: "the API leaves out 4 of the engine's policy objects: org-a/ns-denies, org-a/org-platform-scope, org-b/ns-mutates, org-b/org-platform-scope"},
		"the API does not list a ClusterPolicy":      {policies: shown(with("enforces", "")...), want: "the API leaves out 1 of the engine's policy objects: enforces"},
		"a Policy differs and another is not listed": {policies: shown(with("org-a/org-platform-scope", "permissive", "org-b/org-platform-scope", "")...), want: `1 of 12 policies differ: org-a/org-platform-scope: the API shows "permissive" and the engine object carries enforce; the API leaves out 1 of the engine's policy objects: org-b/org-platform-scope`},
		// CMP-091: only a policy of the engine's source must have an engine
		// object; a check judged from the scanner's reports has none.
		"a scanner check without an engine object": {policies: append(shown(every...), map[string]string{"name": "vuln-high-within-deadline", "mode": "permissive", "source": "trivy-vulnerability"})},
		"a kyverno check without an engine object": {policies: append(shown(every...), map[string]string{"name": "vuln-high-within-deadline", "mode": "permissive", "source": "kyverno"}), want: "1 of 14 policies differ: vuln-high-within-deadline:" + noObject},
		"a check of no source without an object":   {policies: append(shown(every...), map[string]string{"name": "vuln-high-within-deadline", "mode": "permissive"}), want: "1 of 14 policies differ: vuln-high-within-deadline:" + noObject},
	} {
		t.Run(name, func(t *testing.T) {
			kubectl := func(_ kube.Region, _ context.Context, _ io.Reader, args ...string) ([]byte, error) {
				// A namespaced kind read without -A answers only the default
				// namespace, which holds no policy.
				allNamespaces := len(args) == 5 && args[4] == "-A"
				switch {
				case len(args) != 4 && !allNamespaces || args[0] != "get" || args[2] != "-o" || args[3] != "json":
					return nil, fmt.Errorf("unexpected kubectl %q", args)
				case args[1] == legacyPolicies:
					return []byte(legacy), tc.legacyErr
				case args[1] == validatingPolicies:
					return []byte(validating), tc.validErr
				case args[1] == mutatingPolicies:
					return []byte(mutating), tc.mutErr
				case args[1] == "imagevalidatingpolicies.policies.kyverno.io":
					if tc.image == "" {
						return []byte(`{"items": []}`), tc.imageErr
					}
					return []byte(tc.image), tc.imageErr
				case !allNamespaces:
					return []byte(`{"items": []}`), tc.nsErr
				case args[1] == "policies.kyverno.io": // the legacy kind Policy of group kyverno.io
					return []byte(legacyNs), tc.nsErr
				case args[1] == "namespacedvalidatingpolicies.policies.kyverno.io":
					return []byte(validatingNs), tc.nsErr
				case args[1] == "namespacedmutatingpolicies.policies.kyverno.io":
					return []byte(mutatingNs), tc.nsErr
				}
				return nil, fmt.Errorf("unexpected kubectl %q", args)
			}
			complianceRun(t, &complianceAPI{policies: tc.policies}, complianceModeCheck{kubectl: kubectl}, tc.want)
		})
	}
}

func TestComplianceFrames(t *testing.T) {
	const body = ": connected\n\nevent: snapshot\ndata: {\"a\":1}\n\n: ping 7\n\nevent: score\r\ndata: one\r\ndata:two\r\n\r\nevent: bare\n\ndata: cut off"
	got := []string{}
	if err := readFrames(strings.NewReader(body), func(data string) { got = append(got, data) }); err != nil {
		t.Fatal(err)
	}
	if want := []string{`{"a":1}`, "one\ntwo"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("frames %q, want %q: a comment, an event without data and a frame that is cut off are no frames", got, want)
	}
	n, err := onFrames(make(chan string), 20*time.Millisecond, false, func(string) (bool, string, error) { return true, "", nil })
	if n != 0 || err == nil || !strings.Contains(err.Error(), "no frame arrived") {
		t.Fatalf("a wait without a frame gave %d frames and the error %v; want 0 and \"no frame arrived\"", n, err)
	}
}

func TestComplianceRegistered(t *testing.T) {
	push, isPush := registry[compliancePushID].(compliancePushCheck)
	mode, isMode := registry[complianceModeID].(complianceModeCheck)
	if !isPush || !isMode || push.kubectl == nil || mode.kubectl == nil || push.wait != 120*time.Second {
		t.Fatalf("the registry must hold %s and %s, each with kube.Region.Run, and a wait of 120 seconds for %s",
			compliancePushID, complianceModeID, compliancePushID)
	}
}
