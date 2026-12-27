package suite

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/modelcontract"
)

const aipG18TestKey = "ovk_ABCDEFGHIJKLMNOPQRSTUVWXYZ234567ABCDEFGH" // 40 characters of base32

// aipG18World is a Sovereign whose virtual-key routes, OpenBao, registry, gateway and meter
// behave as the contract says; each fault field makes one of them wrong.
type aipG18World struct {
	mu         sync.Mutex
	ns         string
	bao        map[string]string // path below mounted/data/ -> key
	cm         map[string]any    // the registry ConfigMap; nil when absent
	entries    map[string]string // request id -> the meter's entry JSON
	calls      []string          // <method> <path> of every console call
	kubectl    []string          // the arguments of every kubectl call
	gw, meter  *httptest.Server
	postStatus int      // answer of the POST when not 0
	leakKey    bool     // the POST answer holds the key
	noBao      bool     // the POST stores nothing in OpenBao
	badHash    bool     // the registry entry has another key's hash
	badOrg     bool     // the registry entry names another Organization
	noLabel    bool     // the registry ConfigMap lacks the selector label
	secretKey  bool     // a Secret holds the key
	noSecrets  bool     // the region lists no Secret
	neverTake  bool     // the gateway refuses the key
	agentKind  bool     // the meter records the principal kind agent
	keepCM     bool     // the DELETE leaves the ConfigMap
	keepTake   bool     // the gateway keeps accepting the key after the DELETE
	keepBao    bool     // the DELETE leaves the value in OpenBao
	delStatus  int      // answer of the DELETE when not 0
	openDoor   bool     // the gateway answers a call without Authorization
	anyToken   bool     // the gateway answers any well-formed token, verified or not
	meterAll   bool     // the meter has an entry of every request, also of a refused one
	auths      []string // the Authorization header of every gateway call
	base       string   // the console's address
	created    string   // the namespace kubectl created
}

func newAipG18World(t *testing.T) *aipG18World {
	w := &aipG18World{bao: map[string]string{}, entries: map[string]string{}}
	w.gw = httptest.NewServer(http.HandlerFunc(w.gateway))
	w.meter = httptest.NewServer(http.HandlerFunc(w.events))
	t.Cleanup(w.gw.Close)
	t.Cleanup(w.meter.Close)
	return w
}

func (w *aipG18World) console(t *testing.T) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		w.mu.Lock()
		defer w.mu.Unlock()
		w.calls = append(w.calls, req.Method+" "+req.URL.Path)
		parts := strings.Split(req.URL.Path, "/") // "", api, v1, organizations, <ns>, model-keys[, gate]
		if len(parts) < 6 || parts[3] != "organizations" || parts[5] != "model-keys" {
			http.NotFound(rw, req)
			return
		}
		ns := parts[4]
		path := ns + "/shared/model-key-gate/e1"
		switch req.Method {
		case http.MethodPost:
			b, _ := io.ReadAll(req.Body)
			if string(b) != `{"name":"gate"}` || w.postStatus != 0 {
				rw.WriteHeader(map[bool]int{true: w.postStatus, false: http.StatusBadRequest}[w.postStatus != 0])
				_, _ = io.WriteString(rw, `{"error":"invalid-request","detail":"x"}`)
				return
			}
			w.ns = ns
			if !w.noBao {
				w.bao[path] = aipG18TestKey
			}
			hash, org := aipG18Hash(aipG18TestKey), ns
			if w.badHash {
				hash = aipG18Hash("ovk_OTHER")
			}
			if w.badOrg {
				org = "someone-else"
			}
			labels := map[string]any{aipG18Label: "true", "app.kubernetes.io/managed-by": "flux"}
			if w.noLabel {
				delete(labels, aipG18Label)
			}
			entry, _ := json.Marshal(map[string]any{"keyHash": hash, "metadata": map[string]string{"organization": org, "name": "gate", "id": "01JSPIKE00000000000000AIP1"}})
			w.cm = map[string]any{"apiVersion": "v1", "kind": "ConfigMap",
				"metadata": map[string]any{"name": "model-keys-" + ns, "namespace": "model-gateway", "labels": labels,
					"annotations": map[string]any{aipG18Change: "01JSPIKE00000000000000AIP0"}},
				"data": map[string]any{"gate": string(entry)}}
			body := `{"changeId":"01JSPIKE00000000000000AIP0","commit":"c0ffee","id":"01JSPIKE00000000000000AIP1","name":"gate","secretPath":"mounted/data/` + path + `"`
			if w.leakKey {
				body += `,"key":"` + aipG18TestKey + `"`
			}
			rw.WriteHeader(http.StatusAccepted)
			_, _ = io.WriteString(rw, body+"}")
		case http.MethodDelete:
			if w.delStatus != 0 {
				rw.WriteHeader(w.delStatus)
				_, _ = io.WriteString(rw, `{"error":"git-unavailable","detail":"x"}`)
				return
			}
			if !w.keepCM {
				w.cm = nil
			}
			if !w.keepBao {
				delete(w.bao, path)
			}
			rw.WriteHeader(http.StatusAccepted)
			_, _ = io.WriteString(rw, `{"changeId":"01JSPIKE00000000000000AIP2","commit":"c0ffef","name":"gate"}`)
		default:
			rw.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	t.Cleanup(srv.Close)
	w.base = srv.URL
	return srv
}

// gateway answers a call with the registered key as conformance-echo does, and records the meter's entry.
func (w *aipG18World) gateway(rw http.ResponseWriter, req *http.Request) {
	w.mu.Lock()
	defer w.mu.Unlock()
	authz := req.Header.Get("Authorization")
	w.auths = append(w.auths, authz)
	take := authz == "Bearer "+aipG18TestKey && !w.neverTake && (w.cm != nil || w.keepTake)
	if (w.openDoor && authz == "") || (w.anyToken && strings.Count(authz, ".") == 2) {
		w.entries[req.Header.Get("X-Request-Id")] = `{}`
		_, _ = io.WriteString(rw, `{"choices":[]}`)
		return
	}
	if !take && w.meterAll {
		w.entries[req.Header.Get("X-Request-Id")] = `{}`
	}
	if !take {
		rw.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(rw, "authentication failed")
		return
	}
	id := req.Header.Get("X-Request-Id")
	cached := int64(0)
	u := modelcontract.Usage{Prompt: 5, Completion: 3, Total: 8}
	u.Details.Cached = &cached
	kind := "application"
	if w.agentKind {
		kind = "agent"
	}
	measures, _ := json.Marshal(modelcontract.Measures(u))
	w.entries[id] = fmt.Sprintf(`{"requestId":%q,"organization":%q,"principalKind":%q,"principal":"gate","alias":"conformance-echo","stream":false,"status":"ok","published":true,`+
		`"event":{"subject":%q,"data":{"organization":%q,"resource":{"id":"conformance-echo"},"measures":%s}}}`, id, w.ns, kind, w.ns, w.ns, measures)
	rw.Header().Set("X-Request-Id", id)
	_, _ = io.WriteString(rw, `{"choices":[{"message":{"content":"probe"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":3,"total_tokens":8,"prompt_tokens_details":{"cached_tokens":0}}}`)
}

func (w *aipG18World) events(rw http.ResponseWriter, req *http.Request) {
	w.mu.Lock()
	defer w.mu.Unlock()
	e, ok := w.entries[strings.TrimPrefix(req.URL.Path, "/internal/events/")]
	if !ok {
		http.NotFound(rw, req)
		return
	}
	_, _ = io.WriteString(rw, e)
}

func (w *aipG18World) run(_ kube.Region, _ context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	got := strings.Join(args, " ")
	w.kubectl = append(w.kubectl, got)
	switch {
	case strings.HasPrefix(got, "create namespace "):
		w.created = strings.TrimPrefix(got, "create namespace ")
		return nil, nil
	case got == "-n "+w.created+" create serviceaccount "+aipG18Reader:
		return nil, nil
	case strings.HasPrefix(got, "-n openbao get pods -l "):
		return []byte("openbao-0"), nil
	case got == "-n "+w.created+" create token "+aipG18Reader+" --duration=10m --audience=openbao":
		return []byte("e30.e30.sig\n"), nil
	case got == "-n openbao exec -i openbao-0 -c openbao -- sh -s":
		script, _ := io.ReadAll(stdin)
		if err := baoTLS(string(script)); err != nil {
			return nil, err
		}
		path := ""
		for _, line := range strings.Split(string(script), "\n") {
			if v, ok := strings.CutPrefix(line, "path="); ok {
				path = strings.Trim(v, "'")
			}
		}
		if !strings.Contains(string(script), "role=workload jwt=\"$jwt\"") || !strings.Contains(string(script), "jwt='e30.e30.sig'") {
			return []byte("login=failed\n"), nil
		}
		if k, ok := w.bao[path]; ok {
			return []byte("login=ok\nresult=ok\nkey=" + k + "\nrevoked=yes\n"), nil
		}
		return []byte("login=ok\nresult=absent\nrevoked=yes\n"), nil
	case got == "-n model-gateway get configmap model-keys-"+w.created+" --ignore-not-found -o json":
		if w.cm == nil {
			return nil, nil
		}
		return json.Marshal(w.cm)
	case got == "get secrets --all-namespaces -o json":
		items := []string{`{"metadata":{"namespace":"a","name":"s"},"data":{"k":"` + base64.StdEncoding.EncodeToString([]byte("other")) + `"}}`}
		if w.noSecrets {
			return []byte(`{"items":[]}`), nil
		}
		if w.secretKey {
			items = append(items, `{"metadata":{"namespace":"b","name":"leak"},"data":{"key":"`+base64.StdEncoding.EncodeToString([]byte(aipG18TestKey))+`"}}`)
		}
		return []byte(`{"items":[` + strings.Join(items, ",") + `]}`), nil
	case got == "-n model-gateway get pods -l app.kubernetes.io/name=model-meter -o jsonpath={.items[*].metadata.name}":
		return []byte("model-meter-0"), nil
	case got == "delete namespace "+w.created+" --wait=false --ignore-not-found":
		return nil, nil
	}
	return nil, fmt.Errorf("unexpected kubectl %q", got)
}

func (w *aipG18World) forward(_ context.Context, _ kube.Region, target string, port int) (string, func(), error) {
	switch {
	case target == "service/model-gateway" && port == 8080:
		return strings.TrimPrefix(w.gw.URL, "http://"), func() {}, nil
	case target == "pod/model-meter-0" && port == 9090:
		return strings.TrimPrefix(w.meter.URL, "http://"), func() {}, nil
	}
	return "", nil, fmt.Errorf("unexpected forward %s:%d", target, port)
}

// aipG18Test runs check AIP-G18 the way the runner does, with the console session "owner". It
// fails the test unless the check passed (want is empty) or failed with a reason that holds want.
func aipG18Test(t *testing.T, w *aipG18World, want string) *runner {
	t.Helper()
	cc := &CheckContext{Regions: twoRegions(), API: api.New(w.console(t).URL, "owner")}
	r := &runner{out: io.Discard, run: &Run{Mode: "run"}}
	c := aipG18Check{kubectl: w.run, forward: w.forward, apply: 300 * time.Millisecond, gateway: 300 * time.Millisecond, every: 10 * time.Millisecond}
	r.runChecks(context.Background(), &Manifest{Checks: []ManifestCheck{entry(c.ID(), StateRequired)}}, []Check{c}, cc, true)
	if res := r.run.Checks[0]; (want == "") != (res.Status == Pass) || !strings.Contains(res.Reason, want) {
		t.Errorf("status %s, reason %q; want a reason that holds %q (empty: PASS)", res.Status, res.Reason, want)
	}
	return r
}

// TestAipG18Check: with every clause true the check passes in 14 steps, calls POST and DELETE
// once each, sends one call without Authorization and one with a well-formed token of the
// console's issuer that does not verify, deletes its namespace, and records no plaintext key in
// any evidence.
func TestAipG18Check(t *testing.T) {
	w := newAipG18World(t)
	r := aipG18Test(t, w, "")
	if n := len(r.run.Steps); n != 14 {
		t.Errorf("%d steps, want 14 (namespace, POST, OpenBao, registry, two Secret scans, take-up, DELETE, gone, refusal, OpenBao, no credential, bad token, clean-up)", n)
	}
	for _, i := range []int{11, 12} {
		if ev := r.run.Steps[i].Evidence; ev["status"] != http.StatusUnauthorized || ev["meter_entries"] != 0 || !strings.HasPrefix(fmt.Sprint(ev["request_id"]), "aip-g18-") {
			t.Errorf("evidence of step %s: %v", r.run.Steps[i].ID, ev)
		}
	}
	none, tokens := 0, []string{}
	for _, a := range w.auths {
		switch {
		case a == "":
			none++
		case a != "Bearer "+aipG18TestKey:
			tokens = append(tokens, a)
		}
	}
	if none != 1 || len(tokens) != 1 {
		t.Fatalf("gateway calls without Authorization %d, with another credential %v; want 1 and 1", none, tokens)
	}
	parts := strings.Split(strings.TrimPrefix(tokens[0], "Bearer "), ".")
	if len(parts) != 3 {
		t.Fatalf("the token that does not verify has %d parts, want 3", len(parts))
	}
	raw, _ := base64.RawURLEncoding.DecodeString(parts[1])
	var claims struct {
		Iss string   `json:"iss"`
		Aud []string `json:"aud"`
		Org string   `json:"org_id"`
		Exp int64    `json:"exp"`
	}
	if json.Unmarshal(raw, &claims) != nil || claims.Iss != w.base || len(claims.Aud) != 1 || claims.Aud[0] != "model-gateway" ||
		claims.Org != w.created || claims.Exp <= time.Now().Unix() {
		t.Errorf("the claims of the token that does not verify: %s (issuer want %s)", raw, w.base)
	}
	route := "/api/v1/organizations/" + w.created + "/model-keys"
	if got := strings.Join(w.calls, "|"); got != "POST "+route+"|DELETE "+route+"/gate" {
		t.Errorf("console calls %q", got)
	}
	if !strings.HasPrefix(w.created, "aip-g18-") || w.kubectl[len(w.kubectl)-1] != "delete namespace "+w.created+" --wait=false --ignore-not-found" {
		t.Errorf("namespace %q, last kubectl %q", w.created, w.kubectl[len(w.kubectl)-1])
	}
	for _, s := range r.run.Steps {
		if b, _ := json.Marshal(s.Evidence); strings.Contains(string(b), aipG18TestKey) {
			t.Errorf("step %s records the plaintext key", s.ID)
		}
	}
	if ev := r.run.Steps[2].Evidence; ev["key_sha256"] != aipG18Hash(aipG18TestKey) {
		t.Errorf("evidence of the OpenBao read %v", ev)
	}
	if ev := r.run.Steps[6].Evidence; ev["organization"] != w.created || ev["principal_kind"] != "application" || ev["principal"] != "gate" {
		t.Errorf("evidence of the take-up %v", ev)
	}
}

// TestAipG18CheckFails: each clause can fail the check with a reason that names it, and the
// namespace is deleted whatever failed.
func TestAipG18CheckFails(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		change     func(w *aipG18World)
	}{
		{"the POST is refused", `answered 503 "invalid-request", want 202`, func(w *aipG18World) { w.postStatus = http.StatusServiceUnavailable }},
		{"the POST answer holds the key", "holds a plaintext key", func(w *aipG18World) { w.leakKey = true }},
		{"OpenBao holds nothing", `gave "absent", want ok`, func(w *aipG18World) { w.noBao = true }},
		{"the registry holds another key's hash", "hashes to", func(w *aipG18World) { w.badHash = true }},
		{"the registry names another Organization", `organization "someone-else"`, func(w *aipG18World) { w.badOrg = true }},
		{"the registry lacks the selector label", "the label agentgateway.dev/apikey", func(w *aipG18World) { w.noLabel = true }},
		{"a Secret holds the key", "the key is in 1 Secret values: b/leak key key", func(w *aipG18World) { w.secretKey = true }},
		{"a region lists no Secret", "no Secret value was listed: nothing was measured", func(w *aipG18World) { w.noSecrets = true }},
		{"the gateway refuses the key", "timed out", func(w *aipG18World) { w.neverTake = true }},
		{"the meter records principal kind agent", `principal kind "agent"`, func(w *aipG18World) { w.agentKind = true }},
		{"the DELETE is refused", "answered 503", func(w *aipG18World) { w.delStatus = http.StatusServiceUnavailable }},
		{"the registry keeps the entry", "the ConfigMap model-keys-", func(w *aipG18World) { w.keepCM = true }},
		{"the gateway keeps accepting the deleted key", "timed out", func(w *aipG18World) { w.keepTake = true }},
		{"OpenBao keeps the value", `after the delete, want absent`, func(w *aipG18World) { w.keepBao = true }},
		{"the gateway answers a call without Authorization", "the call without Authorization answered 200, want 401", func(w *aipG18World) { w.openDoor = true }},
		{"the gateway answers a token that does not verify", "the call with an agent token that does not verify answered 200, want 401", func(w *aipG18World) { w.anyToken = true }},
		{"a meter has an entry of a refused call", "the call without Authorization answered 401 and 1 meter pods hold an entry of its request aip-g18-nocred-", func(w *aipG18World) { w.meterAll = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newAipG18World(t)
			tc.change(w)
			aipG18Test(t, w, tc.want)
			if last := w.kubectl[len(w.kubectl)-1]; last != "delete namespace "+w.created+" --wait=false --ignore-not-found" {
				t.Errorf("the last kubectl call is %q, want the delete of the namespace", last)
			}
		})
	}
}

// TestAipG18CheckCleansUpAKeyItIssued: when the DELETE of the clauses fails, the clean-up step
// sends it again, so no key outlives the run.
func TestAipG18CheckCleansUpAKeyItIssued(t *testing.T) {
	w := newAipG18World(t)
	w.delStatus = http.StatusServiceUnavailable
	aipG18Test(t, w, "answered 503")
	route := "DELETE /api/v1/organizations/" + w.created + "/model-keys/gate"
	if n := strings.Count(strings.Join(w.calls, "|"), route); n != 2 {
		t.Errorf("%d DELETE calls, want 2 (the clause and the clean-up): %v", n, w.calls)
	}
}
