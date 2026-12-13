package suite

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// prdChatFake is the Sovereign of check PRD-G10: the Organization objects, kcadm.sh in the Keycloak
// pod, the HelmRelease of bp-bge, the Services and the objects of bp-cortex and bp-librechat, the
// helper of a test Organization, and three HTTP servers for the forwarded Keycloak, cortex and chat.
// Keycloak serves the password grant of the check's client and a login page whose form carries the
// chat's callback; the chat signs a User in through that page, keeps the User's token of the realm
// and sends it to cortex with every message, as LibreChat with OPENID_REUSE_TOKENS does; cortex
// answers a token of a user of the assistant the check installed. broken names the one rule that
// the chat or cortex does not keep in a case.
type prdChatFake struct {
	t                  *testing.T
	mu                 sync.Mutex
	broken, realm, hrs string
	kcErr, ensureErr   error
	ins                error
	insBP              string // the one blueprint whose install fails with ins; "" is every one
	modes, calls       []string
	stopped            []string
	users              map[string]string // user name -> password
	client             bool
	values             map[string]map[string]any // blueprint -> the parameters it was installed with
	tokens             map[string]string         // a token of the realm -> its user
	codes, refresh     map[string]string         // a code of the login, a chat session -> its user
	jwts, streams      map[string]string         // a token of the chat -> its user; a stream -> its events
	seq                int
	kc, cortex, chat   *httptest.Server
}

const (
	prdFakeAuthHost = "auth.gate-prd-g10.omani.homes"
	prdFakeChatHost = "chat.gate-prd-g10.omani.homes"
	prdFakeAPIKey   = "user-access-token"
)

func (f *prdChatFake) id(prefix string) string { f.seq++; return fmt.Sprintf("%s-%d", prefix, f.seq) }

func (f *prdChatFake) kubectl(_ kube.Region, _ context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch strings.Join(args, " ") {
	case "get organizations.orgs.openova.io -o json":
		status := ""
		if f.realm != "" {
			status = `, "status": {"perOrgRealm": {"realmName": "` + f.realm + `"}}`
		}
		return []byte(`{"items": [{"metadata": {"name": "acme"}, "spec": {"slug": "acme"}, "status": {"perOrgRealm": {"realmName": "acme"}}},
			{"metadata": {"name": "org-5c1d"}, "spec": {"slug": "gate-prd-g10"}` + status + `}]}`), nil
	case "-n keycloak exec -i keycloak-0 -c keycloak -- sh -s":
		b, _ := io.ReadAll(stdin)
		return nil, f.kcadm(string(b))
	case "get helmreleases.helm.toolkit.fluxcd.io -A -o json":
		return []byte(f.hrs), nil
	case "-n gate-prd-g10 get services -l catalyst.openova.io/blueprint=bp-cortex -o json":
		return []byte(`{"items": [{"metadata": {"name": "cortex-bp-cortex"}, "spec": {"ports": [{"name": "http", "port": 8080}]}},
			{"metadata": {"name": "cortex-bp-cortex-results"}, "spec": {"ports": [{"name": "results", "port": 9091}]}}]}`), nil
	case "-n gate-prd-g10 get services -l catalyst.openova.io/blueprint=bp-librechat -o json":
		return []byte(`{"items": [{"metadata": {"name": "chat-bp-librechat"}, "spec": {"ports": [{"name": "http", "port": 3080}]}}]}`), nil
	case "-n gate-prd-g10 get deployments,configmaps -l catalyst.openova.io/blueprint=bp-librechat -o json":
		return f.objects(), nil
	}
	f.t.Errorf("unexpected kubectl call %v", args)
	return nil, errors.New("unexpected kubectl call")
}

// objects are the Deployment and the ConfigMap of bp-librechat, rendered from the parameters the
// check installed it with.
func (f *prdChatFake) objects() []byte {
	env := []any{map[string]any{"name": "DOMAIN_SERVER", "value": "https://" + prdFakeChatHost}, map[string]any{"name": "OPENID_REUSE_TOKENS", "value": "true"}}
	volumes := []any{map[string]any{"name": "env", "csi": map[string]any{"driver": "secrets-store.csi.k8s.io"}}}
	switch f.broken {
	case "secretKeyRef":
		env = append(env, map[string]any{"name": "CREDS_KEY", "valueFrom": map[string]any{"secretKeyRef": map[string]any{"name": "librechat", "key": "credsKey"}}})
	case "secret volume":
		volumes = append(volumes, map[string]any{"name": "keys", "projected": map[string]any{"sources": []any{map[string]any{"secret": map[string]any{"name": "librechat"}}}}})
	case "no reuse":
		env[1] = map[string]any{"name": "OPENID_REUSE_TOKENS", "value": "false"}
	}
	header := `"Bearer {{LIBRECHAT_OPENID_ACCESS_TOKEN}}"`
	if f.broken == "the apiKey header" {
		header = `"Bearer ${CORTEX_API_KEY}"`
	}
	base, _ := f.values[prdChatBP]["cortex"].(map[string]any)
	config := "version: 1.2.1\nendpoints:\n  custom:\n"
	if f.broken == "another endpoint" {
		config += "    - name: \"Other\"\n      apiKey: \"x\"\n      baseURL: \"http://other:80/v1\"\n"
	}
	config += "    - name: \"Cortex\"\n      apiKey: \"" + prdFakeAPIKey + "\"\n      baseURL: \"" + fmt.Sprint(base["baseURL"]) + "\"\n      headers:\n        Authorization: " + header +
		"\n      models:\n        default:\n          - \"assistant\"\n"
	if f.broken == "no objects" {
		return []byte(`{"items": []}`)
	}
	b, _ := json.Marshal(map[string]any{"items": []any{
		map[string]any{"kind": "Deployment", "metadata": map[string]any{"name": "chat-bp-librechat"}, "spec": map[string]any{"template": map[string]any{"spec": map[string]any{
			"containers": []any{map[string]any{"name": "librechat", "env": env}}, "volumes": volumes}}}},
		map[string]any{"kind": "ConfigMap", "metadata": map[string]any{"name": "chat-bp-librechat-config"}, "data": map[string]any{"librechat.yaml": config}},
	}})
	return b
}

// kcadm does what the script of the check does in the Keycloak pod: its four lines REALM, MODE,
// PAIRS and CLIENT, then the users and the client it deletes and, with MODE up, creates.
func (f *prdChatFake) kcadm(script string) error {
	f.modes = append(f.modes, "?")
	head, body := map[string]string{}, script
	for _, k := range []string{"REALM", "MODE", "PAIRS", "CLIENT"} {
		line, rest, _ := strings.Cut(body, "\n")
		v, ok := strings.CutPrefix(line, k+"=")
		if !ok {
			return fmt.Errorf("the script starts with %q, not %s=", line, k)
		}
		head[k], body = strings.Trim(v, "'"), rest
	}
	f.modes[len(f.modes)-1] = head["MODE"]
	if f.kcErr != nil {
		return f.kcErr
	}
	if head["REALM"] != f.realm || head["CLIENT"] != prdG10Client {
		return fmt.Errorf("Realm not found: %s", head["REALM"])
	}
	for _, p := range strings.Fields(head["PAIRS"]) {
		u, _, _ := strings.Cut(p, ":")
		delete(f.users, u)
	}
	f.client = false
	if head["MODE"] != "up" {
		return nil
	}
	f.client = strings.Contains(body, `"included.custom.audience":"cortex"`) && strings.Contains(body, `-s "$aud"`)
	for _, p := range strings.Fields(head["PAIRS"]) {
		u, pw, _ := strings.Cut(p, ":")
		f.users[u] = pw
	}
	return nil
}

func (f *prdChatFake) fixture() *prdFixture {
	log := func(s string) { f.mu.Lock(); f.calls = append(f.calls, s); f.mu.Unlock() }
	return &prdFixture{
		ensure: func(_ context.Context, _ *CheckContext, slug string) error { log("ensure " + slug); return f.ensureErr },
		remove: func(_ context.Context, _ *CheckContext, slug string) error { log("remove " + slug); return nil },
		install: func(_ context.Context, _ *CheckContext, org, bp, name string, values map[string]any) error {
			log("install " + org + " " + bp + " " + name)
			b, _ := json.Marshal(values)
			v := map[string]any{}
			_ = json.Unmarshal(b, &v)
			f.mu.Lock()
			defer f.mu.Unlock()
			f.values[bp] = v
			if f.insBP != "" && f.insBP != bp {
				return nil
			}
			return f.ins
		},
		forward: func(_ context.Context, _ kube.Region, ns, svc string, port int) (string, func(), error) {
			to := fmt.Sprintf("%s/%s:%d", ns, svc, port)
			log("forward " + to)
			srv := map[string]*httptest.Server{"keycloak/keycloak:80": f.kc, "gate-prd-g10/cortex-bp-cortex:8080": f.cortex, "gate-prd-g10/chat-bp-librechat:3080": f.chat}[to]
			if srv == nil {
				return "", nil, errors.New("no Service " + to)
			}
			return strings.TrimPrefix(srv.URL, "http://"), func() { f.mu.Lock(); f.stopped = append(f.stopped, "forward "+to); f.mu.Unlock() }, nil
		},
	}
}

// serveKC is Keycloak: the password grant of the check's client, the login page of the realm and
// its form, which answers the chat's callback with a code.
func (f *prdChatFake) serveKC(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	_ = r.ParseForm()
	realm := "/realms/" + f.realm + "/"
	switch {
	case r.Method == http.MethodPost && r.URL.Path == realm+"protocol/openid-connect/token":
		u := strings.TrimPrefix(r.PostForm.Get("username"), prdG10Org+"-")
		if !f.client || r.PostForm.Get("client_id") != prdG10Client || r.PostForm.Get("grant_type") != "password" || f.users[r.PostForm.Get("username")] == "" ||
			f.users[r.PostForm.Get("username")] != r.PostForm.Get("password") {
			http.Error(w, `{"error":"invalid_grant"}`, http.StatusUnauthorized)
			return
		}
		t := f.id("kc")
		f.tokens[t] = u
		_ = json.NewEncoder(w).Encode(map[string]string{"access_token": t})
	case r.Host != prdFakeAuthHost:
		http.Error(w, "the login page answers its public host only", http.StatusBadRequest)
	case r.Method == http.MethodGet && r.URL.Path == realm+"protocol/openid-connect/auth":
		http.SetCookie(w, &http.Cookie{Name: "AUTH_SESSION_ID", Value: f.id("session"), Secure: true, Path: realm})
		action := "https://" + prdFakeAuthHost + realm + "login-actions/authenticate?" + url.Values{"redirect": {r.Form.Get("redirect_uri")}, "state": {r.Form.Get("state")}}.Encode()
		_, _ = fmt.Fprintf(w, `<html><body><form id="other" action="/nowhere"></form><form id="kc-form-login" onsubmit="login.disabled = true; return true;" action="%s" method="post">`+
			`<input name="username"><input name="password" type="password"></form></body></html>`, strings.ReplaceAll(action, "&", "&amp;"))
	case r.Method == http.MethodPost && r.URL.Path == realm+"login-actions/authenticate":
		c, err := r.Cookie("AUTH_SESSION_ID")
		u := r.PostForm.Get("username")
		if err != nil || c.Value == "" || f.broken == "the login refused" || f.users[u] == "" || f.users[u] != r.PostForm.Get("password") {
			_, _ = fmt.Fprint(w, `<html><body><span id="input-error">Invalid username or password.</span></body></html>`)
			return
		}
		code := f.id("code")
		f.codes[code] = strings.TrimPrefix(u, prdG10Org+"-")
		http.Redirect(w, r, r.URL.Query().Get("redirect")+"?"+url.Values{"state": {r.URL.Query().Get("state")}, "code": {code}}.Encode(), http.StatusFound)
	default:
		http.NotFound(w, r)
	}
}

// serveCortex is the chat completion of cortex: a token of the realm, and an answer only to a user of
// the assistant.
func (f *prdChatFake) serveCortex(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var req struct {
		Model    string `json:"model"`
		Messages []struct {
			Role, Content string
		} `json:"messages"`
	}
	t := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	u, ok := f.tokens[t]
	if r.Method != http.MethodPost || r.URL.Path != "/v1/chat/completions" || json.NewDecoder(r.Body).Decode(&req) != nil || len(req.Messages) == 0 {
		http.NotFound(w, r)
		return
	}
	if !ok && (f.broken != "cortex takes the apiKey" || t != prdFakeAPIKey) {
		http.Error(w, `{"error":{"code":"unauthenticated"}}`, http.StatusUnauthorized)
		return
	}
	var users []string
	for _, a := range f.values[prdCortexBP]["assistants"].([]any) {
		if a := a.(map[string]any); a["id"] == req.Model {
			for _, p := range a["users"].([]any) {
				users = append(users, p.(string))
			}
		}
	}
	if ok && !slices.Contains(users, prdG10Principal(u)) && f.broken != "the outsider answered" {
		http.Error(w, `{"error":{"code":"assistant-not-found"}}`, http.StatusNotFound)
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": "The notes hold the gate check."}}}})
}

// serveChat is LibreChat behind its public host: the sign-in through the realm, the chat's own token
// of a session, and a message that the chat sends to cortex with the User's token of the realm. It
// answers chatter by a resumable stream and anyone else directly, the two ways the chat answers.
func (f *prdChatFake) serveChat(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	if r.Host != prdFakeChatHost || r.Header.Get("X-Forwarded-Proto") != "https" {
		f.mu.Unlock()
		http.Error(w, "the chat answers its public host over https only", http.StatusBadRequest)
		return
	}
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/oauth/openid":
		state := f.id("state")
		http.SetCookie(w, &http.Cookie{Name: "connect.sid", Value: state, Secure: true, HttpOnly: true})
		realm := f.realm
		if f.broken == "another realm" {
			realm = "other"
		}
		f.mu.Unlock()
		http.Redirect(w, r, "https://"+prdFakeAuthHost+"/realms/"+realm+"/protocol/openid-connect/auth?"+
			url.Values{"client_id": {"librechat"}, "response_type": {"code"}, "redirect_uri": {"https://" + prdFakeChatHost + "/oauth/openid/callback"}, "state": {state}}.Encode(), http.StatusFound)
	case r.Method == http.MethodGet && r.URL.Path == "/oauth/openid/callback":
		c, err := r.Cookie("connect.sid")
		u, ok := f.codes[r.URL.Query().Get("code")]
		if err != nil || c.Value != r.URL.Query().Get("state") || !ok {
			f.mu.Unlock()
			http.Error(w, "the sign-in failed", http.StatusUnauthorized)
			return
		}
		delete(f.codes, r.URL.Query().Get("code"))
		t, rt := f.id("kc"), f.id("refresh")
		f.tokens[t], f.refresh[rt] = u, t
		http.SetCookie(w, &http.Cookie{Name: "refreshToken", Value: rt, Secure: true, HttpOnly: true})
		f.mu.Unlock()
		http.Redirect(w, r, "/c/new", http.StatusFound)
	case r.Method == http.MethodPost && r.URL.Path == "/api/auth/refresh":
		c, err := r.Cookie("refreshToken")
		if err != nil || f.refresh[c.Value] == "" {
			f.mu.Unlock()
			http.Error(w, "Refresh token not provided", http.StatusUnauthorized)
			return
		}
		jwt := f.id("jwt")
		f.jwts[jwt] = f.refresh[c.Value]
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]string{"token": jwt})
	case r.Method == http.MethodPost && r.URL.Path == "/api/agents/chat/Cortex":
		f.message(w, r) // unlocks
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/agents/chat/stream/"):
		events, ok := f.streams[strings.TrimPrefix(r.URL.Path, "/api/agents/chat/stream/")]
		_, signed := f.jwts[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]
		f.mu.Unlock()
		if !ok || !signed && f.broken != "an open chat" {
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, events)
	default:
		f.mu.Unlock()
		http.NotFound(w, r)
	}
}

// message is a message to the Cortex endpoint; it is called with f.mu held and unlocks it before it
// calls cortex.
func (f *prdChatFake) message(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Text, Endpoint, EndpointType, Model, ParentMessageID, MessageID string
	}
	session, signed := f.jwts[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]
	user, token := "", prdFakeAPIKey
	if signed {
		user, token = f.tokens[session], session
	}
	if f.broken == "the chat drops the user's token" {
		token = prdFakeAPIKey
	}
	for t, u := range f.tokens {
		if f.broken == "the chat shares one token" && u == "chatter" {
			token = t
		}
	}
	id := f.id("stream")
	f.mu.Unlock()
	if !signed && f.broken != "an open chat" {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	if json.NewDecoder(r.Body).Decode(&req) != nil || req.Endpoint != "Cortex" || req.EndpointType != "custom" || req.Model != prdChatAsk || req.Text == "" || req.MessageID == "" {
		http.Error(w, "a bad message", http.StatusBadRequest)
		return
	}
	body, _ := json.Marshal(map[string]any{"model": req.Model, "messages": []any{map[string]any{"role": "user", "content": req.Text}}})
	status, out, err := prdCall(r.Context(), http.MethodPost, f.cortex.URL+"/v1/chat/completions", token, "application/json", bytes.NewReader(body))
	var v struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	events := "event: message\ndata: {\"created\":true}\n\n"
	if err != nil || status != http.StatusOK || json.Unmarshal(out, &v) != nil || len(v.Choices) == 0 {
		e, _ := json.Marshal(map[string]any{"error": fmt.Sprintf("%d %s", status, out)})
		events += "event: error\ndata: " + string(e) + "\n\n"
	} else {
		e, _ := json.Marshal(map[string]any{"final": true, "responseMessage": map[string]any{"text": "", "content": []any{
			map[string]any{"type": "think", "text": "..."}, map[string]any{"type": "text", "text": v.Choices[0].Message.Content}}}})
		events += "event: message\ndata: " + string(e) + "\n\n"
	}
	switch {
	case f.broken == "a failure with the reply" && user == "chatter":
		events += "event: error\ndata: {\"text\":\"the run stopped\"}\n\n"
	case f.broken == "the outsider gets nothing" && user != "chatter":
		events = "event: message\ndata: {\"created\":true}\n\n"
	}
	if user != "chatter" {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, events)
		return
	}
	f.mu.Lock()
	f.streams[id] = events
	f.mu.Unlock()
	_ = json.NewEncoder(w).Encode(map[string]string{"streamId": id, "conversationId": id})
}

// prdG10Case is one run of check PRD-G10: the rule the fake breaks, the realm of the test
// Organization, a change to the fake, and the steps and the reason of the verdict ("" is PASS).
type prdG10Case struct {
	broken, realm string
	set           func(f *prdChatFake)
	steps         int
	want          string
}

// prdG10All is the steps of a run that reaches its end: Organization, users, installs, no credential,
// cortex direct, no sign-in, chatter, outsider, users deleted, Organization removed.
const prdG10All = 10

func TestPrdG10(t *testing.T) {
	const all = prdG10All
	for name, c := range map[string]prdG10Case{
		"the user's own token":            {"", "gate-prd-g10", nil, all, ""},
		"a secretKeyRef":                  {"secretKeyRef", "gate-prd-g10", nil, all, "chat-bp-librechat/librechat reads the env CREDS_KEY by secretKeyRef"},
		"a projected Secret":              {"secret volume", "gate-prd-g10", nil, all, "chat-bp-librechat mounts the Secret volume keys"},
		"no reuse of tokens":              {"no reuse", "gate-prd-g10", nil, all, `sets OPENID_REUSE_TOKENS "false", want "true"`},
		"the endpoint sends a key":        {"the apiKey header", "gate-prd-g10", nil, all, `sends the header Authorization "Bearer ${CORTEX_API_KEY}"`},
		"cortex takes the apiKey":         {"cortex takes the apiKey", "gate-prd-g10", nil, all, "with the apiKey of the endpoint Cortex answered 200, want 401"},
		"the outsider answered":           {"the outsider answered", "gate-prd-g10", nil, all, "POST /v1/chat/completions as outsider answered 200"},
		"an open chat":                    {"an open chat", "gate-prd-g10", nil, all, "without a sign-in answered 200"},
		"the chat drops the user's token": {"the chat drops the user's token", "gate-prd-g10", nil, all, "the chat answered chatter 200 with the reply \"\" and the failure"},
		"the chat shares one token":       {"the chat shares one token", "gate-prd-g10", nil, all, "the chat answered outsider 200 with the reply \"The notes hold the gate check.\", want a failure and no reply"},
		"the login refused":               {"the login refused", "gate-prd-g10", nil, all, "the login of chatter in realm gate-prd-g10 answered 200, want 302 with a code"},
		"no realm":                        {"", "", nil, 3, "the Organization gate-prd-g10 names no realm in status.perOrgRealm.realmName"},
		"kcadm fails":                     {"", "gate-prd-g10", func(f *prdChatFake) { f.kcErr = errors.New("exit status 1") }, 4, "kcadm.sh up in keycloak/keycloak-0: exit status 1"},
		"the Organization not done":       {"", "gate-prd-g10", func(f *prdChatFake) { f.ensureErr = errors.New("the Organization gate-prd-g10 is failed") }, 2, "the Organization gate-prd-g10 is failed"},
		"the install fails":               {"", "gate-prd-g10", func(f *prdChatFake) { f.ins = errors.New("HTTP 409") }, 5, "HTTP 409"},
	} {
		t.Run(name, func(t *testing.T) { prdG10Run(t, c) })
	}
}

// TestPrdG10Verdicts holds the verdicts of check PRD-G10 that TestPrdG10 does not reach: a second
// model endpoint, a chat without its objects, a sign-in sent to another realm, a reply of chatter
// that also fails, an outsider answered with nothing, and the chat's install failing after cortex's.
func TestPrdG10Verdicts(t *testing.T) {
	const all = prdG10All
	for name, c := range map[string]prdG10Case{
		"another endpoint":          {"another endpoint", "gate-prd-g10", nil, all, "librechat.yaml has the custom endpoints Other (http://other:80/v1) besides Cortex: cortex is the only model endpoint"},
		"no objects":                {"no objects", "gate-prd-g10", nil, all, "namespace gate-prd-g10 holds 0 Deployments of bp-librechat and no librechat.yaml in its ConfigMaps"},
		"another realm":             {"another realm", "gate-prd-g10", nil, all, "want 302 to the realm gate-prd-g10"},
		"a failure with the reply":  {"a failure with the reply", "gate-prd-g10", nil, all, `the chat answered chatter 200 with the reply "The notes hold the gate check." and the failure "{\"text\":\"the run stopped\"}"`},
		"the outsider gets nothing": {"the outsider gets nothing", "gate-prd-g10", nil, all, `the chat answered outsider 200 with the reply "", want a failure and no reply`},
		"the chat install fails":    {"", "gate-prd-g10", func(f *prdChatFake) { f.ins, f.insBP = errors.New("HTTP 409"), prdChatBP }, 5, "HTTP 409"},
	} {
		t.Run(name, func(t *testing.T) {
			f := prdG10Run(t, c)
			if calls := strings.Join(f.calls, ", "); f.insBP != "" && calls != "ensure gate-prd-g10, install gate-prd-g10 bp-cortex cortex, install gate-prd-g10 bp-librechat chat, remove gate-prd-g10" {
				t.Errorf("calls %s; want cortex installed, then the chat, and no forward", calls)
			}
		})
	}
}

// prdG10Run runs check PRD-G10 against the fake of c, checks the verdict and what the run leaves
// behind, and returns the fake.
func prdG10Run(t *testing.T, c prdG10Case) *prdChatFake {
	t.Helper()
	const hrs = `{"items": [{"metadata": {"name": "bp-bge", "namespace": "flux-system"}, "spec": {"targetNamespace": "model-serving", "chart": {"spec": {"chart": "bp-bge"}}, "values": {"embedding": {"dimensions": 384}}}}]}`
	f := &prdChatFake{t: t, broken: c.broken, realm: c.realm, hrs: hrs, users: map[string]string{}, values: map[string]map[string]any{},
		tokens: map[string]string{}, codes: map[string]string{}, refresh: map[string]string{}, jwts: map[string]string{}, streams: map[string]string{}}
	if c.set != nil {
		c.set(f)
	}
	f.kc, f.cortex, f.chat = httptest.NewServer(http.HandlerFunc(f.serveKC)), httptest.NewServer(http.HandlerFunc(f.serveCortex)), httptest.NewServer(http.HandlerFunc(f.serveChat))
	defer f.kc.Close()
	defer f.cortex.Close()
	defer f.chat.Close()
	r := &runner{out: io.Discard, run: &Run{Mode: "run"}}
	cc := &CheckContext{Regions: []kube.Region{{ID: "region-a"}, {ID: "region-b"}}}
	r.runChecks(context.Background(), &Manifest{Checks: []ManifestCheck{entry(prdG10ID, StateExpectedFail)}}, []Check{prdChatCheck{kubectl: f.kubectl, fx: f.fixture()}}, cc, true)
	res := r.run.Checks[0]
	if (c.want == "") != (res.Status == Pass) || !strings.Contains(res.Reason, c.want) || len(r.run.Steps) != c.steps {
		t.Errorf("status %s, reason %q, %d steps; want %d steps and a reason that holds %q (empty: PASS); failed steps %v", res.Status, res.Reason, len(r.run.Steps), c.steps, c.want, failedSteps(r))
	}
	// The Organization is ensured first and removed last, once; every forward is stopped; once
	// the realm is known, the last kcadm.sh run deletes, and no user or client is left.
	calls, forwards := strings.Join(f.calls, ", "), []string{}
	for _, s := range f.calls {
		if strings.HasPrefix(s, "forward ") {
			forwards = append(forwards, s)
		}
	}
	if !strings.HasPrefix(calls, "ensure gate-prd-g10") || !strings.HasSuffix(calls, "remove gate-prd-g10") || strings.Count(calls, "remove ") != 1 ||
		strings.Join(forwards, " ") != strings.Join(f.stopped, " ") {
		t.Errorf("calls %s; forwards stopped %v", calls, f.stopped)
	}
	if c.realm != "" && f.ensureErr == nil && (len(f.modes) != 2 || f.modes[0] != "up" || f.modes[1] != "down" || f.kcErr == nil && (len(f.users) != 0 || f.client)) {
		t.Errorf("kcadm.sh ran %v and left users %v and the client %v; want up, then down, and nothing left", f.modes, f.users, f.client)
	}
	if c.want != "" {
		return f
	}
	// The parameters of the installs: the assistant of chatter alone over its source, and the
	// chat pointed at the cortex Service, not at its results Service.
	cortex, _ := json.Marshal(f.values[prdCortexBP]["assistants"])
	chat, _ := json.Marshal(f.values[prdChatBP])
	if string(cortex) != `[{"id":"assistant","instructions":"Answer from the notes of the gate check.","sources":[{"id":"notes","tier":"primary"}],"title":"Gate check assistant","users":["user:gate-prd-g10-chatter@acceptance.invalid"]}]` ||
		string(chat) != `{"cortex":{"baseURL":"http://cortex-bp-cortex:8080/v1","models":{"default":["assistant"]}}}` ||
		calls != "ensure gate-prd-g10, install gate-prd-g10 bp-cortex cortex, install gate-prd-g10 bp-librechat chat, forward gate-prd-g10/cortex-bp-cortex:8080, "+
			"forward gate-prd-g10/chat-bp-librechat:3080, forward keycloak/keycloak:80, remove gate-prd-g10" {
		t.Errorf("installed cortex %s and the chat %s, calls %s", cortex, chat, calls)
	}
	return f
}

// TestPrdSecretReads names each way a Deployment reads a Secret, and none in a Deployment whose
// credential is a CSI volume of OpenBao.
func TestPrdSecretReads(t *testing.T) {
	for name, c := range map[string]struct{ spec, want string }{
		"a CSI volume of OpenBao": {`{"containers": [{"name": "app", "env": [{"name": "A", "value": "1"}], "envFrom": [{"configMapRef": {"name": "c"}}]}],
			"volumes": [{"name": "env", "csi": {"driver": "secrets-store.csi.k8s.io", "volumeAttributes": {"secretProviderClass": "p"}}}, {"name": "c", "configMap": {"name": "c"}}]}`, ""},
		"env secretKeyRef":       {`{"containers": [{"name": "app", "env": [{"name": "K", "valueFrom": {"secretKeyRef": {"name": "s", "key": "k"}}}]}]}`, "d/app reads the env K by secretKeyRef"},
		"envFrom secretRef":      {`{"containers": [{"name": "app", "envFrom": [{"secretRef": {"name": "s"}}]}]}`, "d/app reads its env from a Secret"},
		"init secretKeyRef":      {`{"initContainers": [{"name": "init", "env": [{"name": "K", "valueFrom": {"secretKeyRef": {"name": "s", "key": "k"}}}]}], "containers": [{"name": "app"}]}`, "d/init reads the env K by secretKeyRef"},
		"init envFrom secretRef": {`{"initContainers": [{"name": "init", "envFrom": [{"secretRef": {"name": "s"}}]}], "containers": [{"name": "app"}]}`, "d/init reads its env from a Secret"},
		"a secret volume":        {`{"containers": [{"name": "app"}], "volumes": [{"name": "keys", "secret": {"secretName": "s"}}]}`, "d mounts the Secret volume keys"},
		"a projected secret":     {`{"containers": [{"name": "app"}], "volumes": [{"name": "keys", "projected": {"sources": [{"configMap": {"name": "c"}}, {"secret": {"name": "s"}}]}}]}`, "d mounts the Secret volume keys"},
		"a CSI nodePublishSecretRef": {`{"containers": [{"name": "app"}], "volumes": [{"name": "env", "csi": {"driver": "secrets-store.csi.k8s.io", "nodePublishSecretRef": {"name": "s"}}}]}`,
			"d mounts the Secret volume env"},
	} {
		var o kube.Object
		if err := json.Unmarshal([]byte(`{"kind": "Deployment", "metadata": {"name": "d"}, "spec": {"template": {"spec": `+c.spec+`}}}`), &o); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := strings.Join(prdSecretReads(o), "; "); got != c.want {
			t.Errorf("%s: found %q, want %q", name, got, c.want)
		}
	}
}

// TestPrdChatEvents reads the two ways a reply of the chat ends and the endpoints of a librechat.yaml.
func TestPrdChatEvents(t *testing.T) {
	for name, c := range map[string]struct{ body, reply, failure string }{
		"a text":           {"event: message\ndata: {\"final\":true,\"responseMessage\":{\"text\":\"hi\"}}\n\n", "hi", ""},
		"an error event":   {"event: error\ndata: {\"text\":\"403\"}\n\n", "", `{"text":"403"}`},
		"an error field":   {"data: {\"error\":\"no assistant\"}\r\n\r\n", "", `{"error":"no assistant"}`},
		"a failed message": {"data: {\"final\":true,\"responseMessage\":{\"text\":\"x\",\"error\":true}}\n\n", "", `{"final":true,"responseMessage":{"text":"x","error":true}}`},
		"no final":         {"event: message\ndata: {\"created\":true,\"error\":null}\n\n", "", ""},
	} {
		if reply, failure := prdChatEvents([]byte(c.body)); reply != c.reply || failure != c.failure {
			t.Errorf("%s: reply %q, failure %q; want %q, %q", name, reply, failure, c.reply, c.failure)
		}
	}
	got := prdChatEndpoints("endpoints:\n  custom:\n    - name: 'Cortex'\n      apiKey: \"k\"\n      baseURL: http://c:8080/v1\n      headers:\n        Authorization: \"Bearer {{X}}\"\n      models:\n        default:\n          - \"assistant\"\n")
	if b, _ := json.Marshal(got); string(b) != `[{"Authorization":"Bearer {{X}}","apiKey":"k","baseURL":"http://c:8080/v1","name":"Cortex"}]` {
		t.Errorf("endpoints %s", b)
	}
	if prdLoginAction([]byte(`<form id="kc-form-login">`)) != nil || prdLoginAction([]byte(`<p>`)) != nil {
		t.Error("a login page without an action has an action")
	}
}
