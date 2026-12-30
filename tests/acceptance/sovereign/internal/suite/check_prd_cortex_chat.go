package suite

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/modelcontract"
)

// Check PRD-G10, Chat with the user's identity. In the test Organization
// gate-prd-g10 the check creates two users of the Organization's realm,
// chatter and outsider, and the public direct-grant client gate-prd-g10 that
// puts cortex into aud, with kcadm.sh inside the Keycloak pod as check PRD-G01
// does. It installs bp-cortex with the assistant "assistant", which only
// chatter may use, and bp-librechat with its Cortex endpoint pointed at that
// cortex. Before the chat can be Ready the check writes the chat's Application
// credential librechat-env, the dotenv file the chart mounts from OpenBao,
// through the console API's credential route of the Application, with
// generated session and signing values and a client secret of its own, and
// sets that secret on the realm's client librechat with the same kcadm.sh;
// either refusal fails the step by name.
//
// The chat must hold no credential of its own: no Deployment of bp-librechat
// reads a Secret (secretKeyRef, envFrom, a secret volume), OPENID_REUSE_TOKENS
// is "true", ENDPOINTS is "custom" (LibreChat's built-in endpoints are off),
// the Cortex endpoint of its librechat.yaml sends the header Authorization
// "Bearer {{LIBRECHAT_OPENID_ACCESS_TOKEN}}", the signed-in user's own access
// token, and cortex refuses the endpoint's apiKey with 401. With their own
// tokens cortex answers chatter and refuses outsider (404). The chat refuses a
// message without a sign-in (401). Each user then signs in to the chat as a
// browser does, through the realm's login page, and sends one message with
// the cookies of that sign-in: LibreChat picks the OpenID strategy only by the
// cookies token_provider=openid and openid_user_id (requireJwtAuth.js of
// v0.8.8). chatter gets the assistant's reply; outsider passes only with
// cortex's own refusal assistant-not-found and no reply. The users and the
// client are deleted, the forwards stopped and the Organization removed at the
// end, also when a step failed.
const (
	prdG10ID     = "PRD-G10"
	prdG10Org    = "gate-prd-g10"
	prdG10Client = "gate-prd-g10"
	prdChatBP    = "bp-librechat"
	prdChatApp   = "chat"
	prdChatAsk   = "assistant"
	prdChatText  = "Name one thing the notes of the gate check hold."
	prdNoParent  = "00000000-0000-0000-0000-000000000000"
	// prdChatHeader is the header of the Cortex endpoint: LibreChat puts the signed-in user's own
	// access token of the realm in its place.
	prdChatHeader = "Bearer {{LIBRECHAT_OPENID_ACCESS_TOKEN}}"
	// prdChatEnvName is the chart's secrets.credential and prdChatClient its keycloak.clientId.
	prdChatEnvName = "librechat-env"
	prdChatClient  = "librechat"
	// prdChatEnabled is the value of ENDPOINTS that offers only the custom endpoints.
	prdChatEnabled = "custom"
	// prdChatRefused is cortex's code for an assistant the person may not use.
	prdChatRefused = "assistant-not-found"
	// prdChatStore is the conversation store the credential names; no Blueprint installs one yet.
	prdChatStore = "mongodb://chat-store:27017/LibreChat"
)

var prdG10Users = []string{"chatter", "outsider"}

func init() { RegisterCheck(prdChatCheck{kubectl: kube.Region.Run}) }

// prdChatCheck is check PRD-G10; a nil fx is prdLive.
type prdChatCheck struct {
	kubectl kubectlFunc
	fx      *prdFixture
}

func (prdChatCheck) ID() string { return prdG10ID }

func prdG10User(u string) string      { return prdG10Org + "-" + u }
func prdG10Principal(u string) string { return "user:" + prdG10User(u) + "@acceptance.invalid" }

// prdG10KCScript runs in the Keycloak pod after the lines REALM, MODE (up or down), PAIRS (user:password
// words) and CLIENT. It deletes the check's users and client and, with MODE up, creates them again.
const prdG10KCScript = `set -eu
k=/opt/bitnami/keycloak/bin/kcadm.sh
c=/tmp/gate-prd-g10.kcadm
trap 'rm -f "$c"' EXIT
p=$(cat "$KC_BOOTSTRAP_ADMIN_PASSWORD_FILE")
"$k" config credentials --config "$c" --server http://localhost:8080 --realm master --user "$KC_BOOTSTRAP_ADMIN_USERNAME" --password "$p" >/dev/null
kc() { "$k" "$@" --config "$c" -r "$REALM"; }
for pair in $PAIRS; do
	for id in $(kc get users -q username="${pair%%:*}" -q exact=true --fields id --format csv --noquotes); do kc delete "users/$id"; done
done
for id in $(kc get clients -q clientId="$CLIENT" --fields id --format csv --noquotes); do kc delete "clients/$id"; done
[ "$MODE" = up ] || exit 0
aud='protocolMappers=[{"name":"cortex-audience","protocol":"openid-connect","protocolMapper":"oidc-audience-mapper","config":{"included.custom.audience":"cortex","access.token.claim":"true","id.token.claim":"false"}}]'
kc create clients -s clientId="$CLIENT" -s publicClient=true -s directAccessGrantsEnabled=true -s standardFlowEnabled=false -s "$aud" >/dev/null
for pair in $PAIRS; do
	u=${pair%%:*}
	kc create users -s username="$u" -s email="$u@acceptance.invalid" -s emailVerified=true -s enabled=true -s firstName=Gate -s lastName=Check >/dev/null
	kc set-password --username "$u" --new-password "${pair#*:}"
done
`

// prdG10ClientSetScript runs in the Keycloak pod after the lines REALM, MODE (secret), CLIENT and SECRET.
// It sets SECRET on the client and prints "set", or prints "absent" while the realm has no such client
// yet; the check runs it again until it prints "set".
const prdG10ClientSetScript = `set -eu
k=/opt/bitnami/keycloak/bin/kcadm.sh
c=/tmp/gate-prd-g10-secret.kcadm
trap 'rm -f "$c"' EXIT
p=$(cat "$KC_BOOTSTRAP_ADMIN_PASSWORD_FILE")
"$k" config credentials --config "$c" --server http://localhost:8080 --realm master --user "$KC_BOOTSTRAP_ADMIN_USERNAME" --password "$p" >/dev/null
kc() { "$k" "$@" --config "$c" -r "$REALM"; }
id=$(kc get clients -q clientId="$CLIENT" --fields id --format csv --noquotes)
[ -n "$id" ] || { echo absent; exit 0; }
kc update "clients/$id" -s secret="$SECRET"
echo set
`

// prdG10 is the state of one run of the check.
type prdG10 struct {
	c                prdChatCheck
	region           kube.Region
	realm            string
	pass             map[string]string // user -> password
	kc, cortex, chat string            // the forwarded Keycloak, cortex and chat addresses
	base             string            // the cortex API the chat was installed with
	host             string            // the public host of the chat (DOMAIN_SERVER)
	endpoint, apiKey string            // the Cortex endpoint of librechat.yaml
	secret           string            // the client secret of librechat the credential holds
}

func (c prdChatCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	if len(cc.Regions) == 0 {
		return errors.New("the run has no region")
	}
	fx := c.fx
	if fx == nil {
		fx = &prdLive
	}
	g, n := &prdG10{c: c, region: cc.Regions[0], pass: map[string]string{}, endpoint: "Cortex"}, 0
	step := func(name string, fn func(ev Evidence) error) bool {
		n++
		return checkStep(rec, prdG10ID, n, name, fn)
	}
	defer step("the test Organization "+prdG10Org+" is removed", func(Evidence) error { return fx.remove(context.WithoutCancel(ctx), cc, prdG10Org) })
	if !step("the test Organization "+prdG10Org+" is done", func(Evidence) error { return fx.ensure(ctx, cc, prdG10Org) }) {
		return nil
	}
	up := step("the users chatter and outsider and the client "+prdG10Client+" exist in the realm of "+prdG10Org, func(ev Evidence) error {
		err := g.users(ctx, "up")
		ev["realm"], ev["users"], ev["client"] = g.realm, prdG10Users, prdG10Client
		return err
	})
	if g.realm != "" {
		defer step("the users and the client of the check are deleted from the realm", func(Evidence) error { return g.users(context.WithoutCancel(ctx), "down") })
	}
	if !up {
		return nil
	}
	var stops []func()
	defer func() {
		for _, s := range stops {
			s()
		}
	}()
	if !step("bp-cortex with the assistant of chatter and bp-librechat pointed at it are installed in "+prdG10Org+" with the chat's credential "+prdChatEnvName+" and the secret of the client "+prdChatClient+", and cortex, the chat and Keycloak are forwarded", func(ev Evidence) error {
		stop, err := g.install(ctx, cc, fx, ev)
		stops = append(stops, stop...)
		return err
	}) {
		return nil
	}
	step("the chat holds no credential: no Deployment reads a Secret, tokens are reused, the built-in endpoints are off and the Cortex endpoint sends the user's own token", func(ev Evidence) error { return g.noCredential(ctx, ev) })
	step("with their own tokens cortex answers chatter and refuses outsider", func(ev Evidence) error {
		for _, u := range prdG10Users {
			t, err := g.token(ctx, u)
			if err != nil {
				return err
			}
			status, out, err := prdCall(ctx, http.MethodPost, g.cortex+"/v1/chat/completions", t, "application/json", bytes.NewReader(prdChatRequest()))
			if err != nil {
				return err
			}
			var v struct {
				Choices []struct {
					Message struct {
						Content string `json:"content"`
					} `json:"message"`
				} `json:"choices"`
			}
			ok, want := status == http.StatusNotFound, "404"
			if u == "chatter" {
				ok, want = status == http.StatusOK && json.Unmarshal(out, &v) == nil && len(v.Choices) > 0 && v.Choices[0].Message.Content != "", "200 with a reply"
			}
			if ev[u] = status; !ok {
				return fmt.Errorf("POST /v1/chat/completions as %s answered %d %s, want %s", u, status, trunc(string(out), 200), want)
			}
		}
		return nil
	})
	step("the chat refuses a message without a sign-in", func(ev Evidence) error {
		status, reply, _, err := g.ask(ctx, "", nil)
		if ev["status"] = status; err == nil && status != http.StatusUnauthorized {
			err = fmt.Errorf("POST /api/agents/chat/%s without a sign-in answered %d with %q, want 401", g.endpoint, status, trunc(reply, 120))
		}
		return err
	})
	for _, u := range prdG10Users {
		name := "chatter signs in to the chat and the assistant answers"
		if u != "chatter" {
			name = "outsider signs in to the chat and the same message is refused"
		}
		step(name, func(ev Evidence) error {
			jar := prdJar{}
			token, err := g.signIn(ctx, u, jar)
			if err != nil {
				return err
			}
			status, reply, failure, err := g.ask(ctx, token, jar)
			ev["status"], ev["reply"], ev["failure"] = status, trunc(reply, 200), failure
			switch {
			case err != nil:
				return err
			case u == "chatter" && (status != http.StatusOK || reply == "" || failure != ""):
				return fmt.Errorf("the chat answered chatter %d with the reply %q and the failure %q, want 200 with a reply", status, trunc(reply, 120), failure)
			case u != "chatter" && reply != "":
				return fmt.Errorf("the chat answered %s %d with the reply %q, want a failure and no reply", u, status, trunc(reply, 120))
			case u != "chatter" && !strings.Contains(failure, prdChatRefused):
				// A chat that refuses everybody must not pass: only cortex's own refusal counts.
				return fmt.Errorf("the chat refused %s with %d and the failure %q, without cortex's refusal %s", u, status, trunc(failure, 160), prdChatRefused)
			}
			return nil
		})
	}
	return nil
}

// install installs bp-cortex, then bp-librechat with the cortex Service as its Cortex endpoint, and
// forwards both and Keycloak; it returns the stops of the forwards it started.
func (g *prdG10) install(ctx context.Context, cc *CheckContext, fx *prdFixture, ev Evidence) ([]func(), error) {
	dims, err := prdDeclaredDimensions(ctx, prdServingCheck{kubectl: g.c.kubectl}, g.region)
	if err != nil {
		return nil, err
	}
	if err := fx.install(ctx, cc, prdG10Org, prdCortexBP, prdCortexApp, prdChatCortexValues(dims)); err != nil {
		return nil, err
	}
	cortex, cortexPort, err := g.service(ctx, prdCortexBP)
	if err != nil {
		return nil, err
	}
	g.base = fmt.Sprintf("http://%s:%d/v1", cortex, cortexPort)
	values := map[string]any{"cortex": map[string]any{"baseURL": g.base, "models": map[string]any{"default": []string{prdChatAsk}}}}
	if err := g.credential(ctx, cc); err != nil {
		return nil, err
	}
	ev["credential"] = prdChatEnvName
	// The realm's client librechat is created by the install; its secret is set while the install
	// waits for the chat to be Ready.
	sctx, cancel := context.WithCancel(ctx)
	defer cancel()
	set := make(chan error, 1)
	go func() { set <- g.clientSecret(sctx, fx) }()
	if err := fx.install(ctx, cc, prdG10Org, prdChatBP, prdChatApp, values); err != nil {
		cancel()
		<-set
		return nil, err
	}
	if err := <-set; err != nil {
		return nil, err
	}
	ev["client"] = prdChatClient
	chat, chatPort, err := g.service(ctx, prdChatBP)
	ev["cortex"], ev["chat"] = g.base, fmt.Sprintf("%s:%d", chat, chatPort)
	if err != nil {
		return nil, err
	}
	var stops []func()
	for _, f := range []struct {
		ns, svc string
		port    int
		addr    *string
	}{{prdG10Org, cortex, cortexPort, &g.cortex}, {prdG10Org, chat, chatPort, &g.chat}, {prdKCNamespace, prdKCService, prdKCPort, &g.kc}} {
		addr, stop, err := fx.forward(ctx, g.region, f.ns, f.svc, f.port)
		if err != nil {
			return stops, err
		}
		*f.addr, stops = "http://"+addr, append(stops, stop)
	}
	return stops, nil
}

// credential writes the chat's Application credential prdChatEnvName, the dotenv file the chart mounts
// at /app/.env, through the console API's credential route of the Application: generated session and
// signing values and g.secret, the client secret clientSecret sets on the realm's client. No value is
// logged.
func (g *prdG10) credential(ctx context.Context, cc *CheckContext) error {
	if cc.API == nil {
		return fmt.Errorf("the run has no console session to write the chat's credential %s", prdChatEnvName)
	}
	lines := []string{"MONGO_URI=" + prdChatStore}
	for _, k := range []struct {
		name string
		n    int
	}{{"CREDS_KEY", 32}, {"CREDS_IV", 16}, {"JWT_SECRET", 32}, {"JWT_REFRESH_SECRET", 32}, {"OPENID_SESSION_SECRET", 32}, {"OPENID_CLIENT_SECRET", 32}} {
		b := make([]byte, k.n)
		if _, err := rand.Read(b); err != nil {
			return err
		}
		v := hex.EncodeToString(b)
		if k.name == "OPENID_CLIENT_SECRET" {
			g.secret = v
		}
		lines = append(lines, k.name+"="+v)
	}
	path := "/api/v1/organizations/" + prdG10Org + "/applications/" + prdChatApp + "/credentials/" + prdChatEnvName
	res, err := cc.API.Do(ctx, http.MethodPut, path, map[string]string{"value": strings.Join(lines, "\n") + "\n"})
	if err != nil {
		return fmt.Errorf("the console API did not store the chat's credential %s: %v", prdChatEnvName, err)
	}
	if res.Status != http.StatusOK {
		return fmt.Errorf("the console API did not store the chat's credential %s: HTTP %d %s", prdChatEnvName, res.Status, api.Snippet(res.Body))
	}
	return nil
}

// clientSecret sets g.secret on the realm's client prdChatClient with kcadm.sh in the Keycloak pod,
// running prdG10ClientSetScript until the client exists and the secret is set.
func (g *prdG10) clientSecret(ctx context.Context, fx *prdFixture) error {
	script := fmt.Sprintf("REALM='%s'\nMODE=secret\nCLIENT='%s'\nSECRET='%s'\n", g.realm, prdChatClient, g.secret) + prdG10ClientSetScript
	last, err := poll(ctx, fx.index, fx.every, func() (bool, string, error) {
		out, err := g.c.kubectl(g.region, ctx, strings.NewReader(script), "-n", prdKCNamespace, "exec", "-i", prdKCPod, "-c", "keycloak", "--", "sh", "-s")
		if err != nil {
			return false, "", err
		}
		s := strings.TrimSpace(string(out))
		return s == "set", s, nil
	})
	if err != nil {
		return fmt.Errorf("kcadm.sh set no secret on the client %s of the realm %s (last: %s): %v", prdChatClient, g.realm, nonEmpty(last, "nothing"), err)
	}
	return nil
}

// prdChatCortexValues are the parameters of the cortex Application: one upload source and the
// assistant over it, both of chatter alone.
func prdChatCortexValues(dims int) map[string]any {
	chatter := []string{prdG10Principal("chatter")}
	return map[string]any{
		"models": map[string]any{"embed": map[string]any{"alias": prdEmbedAlias, "dimensions": dims}, "chat": map[string]any{"alias": modelcontract.ConformanceAlias}},
		"sources": []any{map[string]any{"id": "notes", "title": "Gate check notes", "connector": map[string]any{"type": "upload"},
			"parse": map[string]any{"profile": "text"}, "access": map[string]any{"readers": chatter, "managers": chatter}}},
		"assistants": []any{map[string]any{"id": prdChatAsk, "title": "Gate check assistant", "instructions": "Answer from the notes of the gate check.",
			"sources": []any{map[string]any{"id": "notes", "tier": "primary"}}, "users": chatter}},
	}
}

// prdChatRequest is the chat completion the check asks cortex directly.
func prdChatRequest() []byte {
	b, _ := json.Marshal(map[string]any{"model": prdChatAsk, "messages": []any{map[string]any{"role": "user", "content": prdChatText}}})
	return b
}

// users reads the Organization's realm, then runs prdG10KCScript in the Keycloak pod with mode.
func (g *prdG10) users(ctx context.Context, mode string) error {
	if g.realm == "" {
		out, err := g.c.kubectl(g.region, ctx, nil, "get", "organizations.orgs.openova.io", "-o", "json")
		if err != nil {
			return err
		}
		var l kube.List
		if err := json.Unmarshal(out, &l); err != nil {
			return fmt.Errorf("the Organizations are not JSON: %v", err)
		}
		for _, o := range l.Items {
			if o.Str("spec", "slug") == prdG10Org || o.Name() == prdG10Org {
				g.realm = o.Str("status", "perOrgRealm", "realmName")
			}
		}
		if g.realm == "" {
			return fmt.Errorf("the Organization %s names no realm in status.perOrgRealm.realmName", prdG10Org)
		}
	}
	pairs := []string{}
	for _, u := range prdG10Users {
		if g.pass[u] == "" {
			b := make([]byte, 16)
			_, _ = rand.Read(b)
			g.pass[u] = hex.EncodeToString(b)
		}
		pairs = append(pairs, prdG10User(u)+":"+g.pass[u])
	}
	script := fmt.Sprintf("REALM='%s'\nMODE=%s\nPAIRS='%s'\nCLIENT='%s'\n", g.realm, mode, strings.Join(pairs, " "), prdG10Client) + prdG10KCScript
	if _, err := g.c.kubectl(g.region, ctx, strings.NewReader(script), "-n", prdKCNamespace, "exec", "-i", prdKCPod, "-c", "keycloak", "--", "sh", "-s"); err != nil {
		return fmt.Errorf("kcadm.sh %s in %s/%s: %v", mode, prdKCNamespace, prdKCPod, err)
	}
	return nil
}

// service is the one Service of blueprint in the test Organization's namespace, and its first port.
func (g *prdG10) service(ctx context.Context, blueprint string) (string, int, error) {
	out, err := g.c.kubectl(g.region, ctx, nil, "-n", prdG10Org, "get", "services", "-l", "catalyst.openova.io/blueprint="+blueprint, "-o", "json")
	if err != nil {
		return "", 0, err
	}
	var l kube.List
	if err := json.Unmarshal(out, &l); err != nil {
		return "", 0, fmt.Errorf("the Services of namespace %s are not JSON: %v", prdG10Org, err)
	}
	// The results Service of the fetch Jobs of cortex (port 9091) is not the API's.
	l.Items = slices.DeleteFunc(l.Items, func(o kube.Object) bool { return strings.HasSuffix(o.Name(), "-results") })
	if len(l.Items) != 1 || len(l.Items[0].Objects("spec", "ports")) == 0 {
		return "", 0, fmt.Errorf("namespace %s holds %d Services of %s, want one with a port", prdG10Org, len(l.Items), blueprint)
	}
	return l.Items[0].Name(), l.Items[0].Objects("spec", "ports")[0].Int("port"), nil
}

// token is an access token of user from the client of the check, by the password grant of the realm.
func (g *prdG10) token(ctx context.Context, user string) (string, error) {
	form := url.Values{"grant_type": {"password"}, "client_id": {prdG10Client}, "username": {prdG10User(user)}, "password": {g.pass[user]}, "scope": {"openid email"}}
	status, out, err := prdCall(ctx, http.MethodPost, g.kc+"/realms/"+url.PathEscape(g.realm)+"/protocol/openid-connect/token", "",
		"application/x-www-form-urlencoded", strings.NewReader(form.Encode()))
	var v struct {
		Token string `json:"access_token"`
	}
	if err == nil && (json.Unmarshal(out, &v) != nil || status != http.StatusOK || v.Token == "") {
		err = fmt.Errorf("the token endpoint of realm %s answered %d for %s of client %s", g.realm, status, user, prdG10Client)
	}
	return v.Token, err
}

// noCredential reads the Deployments and the configuration of bp-librechat, then sends the
// endpoint's apiKey to cortex.
func (g *prdG10) noCredential(ctx context.Context, ev Evidence) error {
	out, err := g.c.kubectl(g.region, ctx, nil, "-n", prdG10Org, "get", "deployments,configmaps", "-l", "catalyst.openova.io/blueprint="+prdChatBP, "-o", "json")
	if err != nil {
		return err
	}
	var l kube.List
	if err := json.Unmarshal(out, &l); err != nil {
		return fmt.Errorf("the objects of %s are not JSON: %v", prdChatBP, err)
	}
	deployments, found, config := 0, []string{}, ""
	for _, o := range l.Items {
		switch o.Str("kind") {
		case "Deployment":
			deployments++
			found = append(found, prdSecretReads(o)...)
			if v := prdEnv(o, "OPENID_REUSE_TOKENS"); v != "true" {
				found = append(found, fmt.Sprintf("%s sets OPENID_REUSE_TOKENS %q, want \"true\"", o.Name(), v))
			}
			if v := prdEnv(o, "ENDPOINTS"); v != prdChatEnabled {
				found = append(found, fmt.Sprintf("%s sets ENDPOINTS %q, want %q: LibreChat's built-in endpoints are offered", o.Name(), v, prdChatEnabled))
			}
			if u, err := url.Parse(prdEnv(o, "DOMAIN_SERVER")); err == nil && u.Host != "" {
				g.host = u.Host
			}
		case "ConfigMap":
			if s := o.Str("data", "librechat.yaml"); s != "" {
				config = s
			}
		}
	}
	ev["deployments"], ev["host"] = deployments, g.host
	if deployments == 0 || config == "" {
		return fmt.Errorf("namespace %s holds %d Deployments of %s and no librechat.yaml in its ConfigMaps", prdG10Org, deployments, prdChatBP)
	}
	if len(found) > 0 {
		return fmt.Errorf("the chat holds a credential: %s", strings.Join(found, "; "))
	}
	var endpoint map[string]string
	others := []string{}
	for _, e := range prdChatEndpoints(config) {
		if e["baseURL"] == g.base && endpoint == nil {
			endpoint = e
		} else {
			others = append(others, fmt.Sprintf("%s (%s)", e["name"], e["baseURL"]))
		}
	}
	if endpoint == nil {
		return fmt.Errorf("librechat.yaml has no custom endpoint with the baseURL %s", g.base)
	}
	if len(others) > 0 {
		return fmt.Errorf("librechat.yaml has the custom endpoints %s besides %s: cortex is the only model endpoint", strings.Join(others, ", "), endpoint["name"])
	}
	g.endpoint, g.apiKey, ev["endpoint"] = endpoint["name"], endpoint["apiKey"], endpoint["name"]
	if endpoint["Authorization"] != prdChatHeader {
		return fmt.Errorf("the endpoint %s of librechat.yaml sends the header Authorization %q, want %q", g.endpoint, endpoint["Authorization"], prdChatHeader)
	}
	status, _, err := prdCall(ctx, http.MethodPost, g.cortex+"/v1/chat/completions", g.apiKey, "application/json", bytes.NewReader(prdChatRequest()))
	if ev["apiKey status"] = status; err == nil && status != http.StatusUnauthorized {
		err = fmt.Errorf("POST /v1/chat/completions with the apiKey of the endpoint %s answered %d, want 401", g.endpoint, status)
	}
	return err
}

// prdSecretReads names each read of a Secret by the containers and the volumes of a Deployment. A
// CSI volume (the Application's credential from OpenBao) is not a Secret, unless it hands the
// driver a Secret by nodePublishSecretRef.
func prdSecretReads(o kube.Object) []string {
	var found []string
	spec := kube.Object(nil)
	if m, ok := o.Get("spec", "template", "spec").(map[string]any); ok {
		spec = m
	}
	for _, ct := range append(spec.Objects("containers"), spec.Objects("initContainers")...) {
		for _, e := range ct.Objects("env") {
			if e.Get("valueFrom", "secretKeyRef") != nil {
				found = append(found, fmt.Sprintf("%s/%s reads the env %s by secretKeyRef", o.Name(), ct.Str("name"), e.Str("name")))
			}
		}
		for _, e := range ct.Objects("envFrom") {
			if e.Get("secretRef") != nil {
				found = append(found, fmt.Sprintf("%s/%s reads its env from a Secret", o.Name(), ct.Str("name")))
			}
		}
	}
	for _, v := range spec.Objects("volumes") {
		secret := v.Get("secret") != nil || v.Get("csi", "nodePublishSecretRef") != nil
		for _, s := range v.Objects("projected", "sources") {
			secret = secret || s.Get("secret") != nil
		}
		if secret {
			found = append(found, fmt.Sprintf("%s mounts the Secret volume %s", o.Name(), v.Str("name")))
		}
	}
	return found
}

// prdEnv is the value of the env name of the first container of a Deployment that sets it.
func prdEnv(o kube.Object, name string) string {
	for _, ct := range o.Objects("spec", "template", "spec", "containers") {
		for _, e := range ct.Objects("env") {
			if e.Str("name") == name {
				return e.Str("value")
			}
		}
	}
	return ""
}

// prdChatEndpoints reads the custom endpoints of a librechat.yaml line by line: name, apiKey,
// baseURL and the header Authorization of each.
func prdChatEndpoints(config string) []map[string]string {
	var out []map[string]string
	for _, line := range strings.Split(config, "\n") {
		t := strings.TrimSpace(line)
		if rest, ok := strings.CutPrefix(t, "- name:"); ok {
			out, t = append(out, map[string]string{}), "name:"+rest
		}
		k, v, ok := strings.Cut(t, ":")
		if !ok || len(out) == 0 || !slices.Contains([]string{"name", "apiKey", "baseURL", "Authorization"}, k) {
			continue
		}
		v = strings.TrimSpace(v)
		if u, err := strconv.Unquote(v); err == nil {
			v = u
		} else {
			v = strings.Trim(v, "'")
		}
		out[len(out)-1][k] = v
	}
	return out
}

// prdJar is the cookies of one site; Domain, Path and Secure are not kept.
type prdJar map[string]string

func (j prdJar) take(res *http.Response) {
	for _, c := range res.Cookies() {
		if c.MaxAge < 0 || c.Value == "" {
			delete(j, c.Name)
		} else {
			j[c.Name] = c.Value
		}
	}
}

// prdReq is one request of a browser: the forward it goes to and the public host it is for.
type prdReq struct {
	method, target, token, host, ctype string
	jar                                prdJar
	body                               io.Reader
}

type prdPage struct {
	status          int
	location, ctype string
	body            []byte
}

// prdBrowse sends one request as a browser behind the public gateway does, without following a
// redirect. The token is never in an error.
func prdBrowse(ctx context.Context, r prdReq) (prdPage, error) {
	req, err := http.NewRequestWithContext(ctx, r.method, r.target, r.body)
	if err != nil {
		return prdPage{}, err
	}
	req.Header.Set("X-Forwarded-Proto", "https")
	if r.host != "" {
		req.Host = r.host
		req.Header.Set("X-Forwarded-Host", r.host)
	}
	if r.token != "" {
		req.Header.Set("Authorization", "Bearer "+r.token)
	}
	if r.ctype != "" {
		req.Header.Set("Content-Type", r.ctype)
	}
	for k, v := range r.jar {
		req.AddCookie(&http.Cookie{Name: k, Value: v})
	}
	client := &http.Client{Timeout: 2 * time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(req)
	if err != nil {
		return prdPage{}, fmt.Errorf("%s %s got no answer: %v", r.method, req.URL.Path, errors.Unwrap(err))
	}
	defer func() { _ = res.Body.Close() }()
	if r.jar != nil {
		r.jar.take(res)
	}
	body, _ := io.ReadAll(io.LimitReader(res.Body, 4<<20))
	return prdPage{status: res.StatusCode, location: res.Header.Get("Location"), ctype: res.Header.Get("Content-Type"), body: body}, nil
}

// signIn signs user in to the chat through the login page of the realm, as a browser does, keeps the
// chat's cookies of that sign-in in chat and returns the chat's own token of that session.
func (g *prdG10) signIn(ctx context.Context, user string, chat prdJar) (string, error) {
	kc := prdJar{}
	p, err := prdBrowse(ctx, prdReq{method: http.MethodGet, target: g.chat + "/oauth/openid", host: g.host, jar: chat})
	if err != nil {
		return "", err
	}
	auth, err := url.Parse(p.location)
	if err != nil || p.status != http.StatusFound || !strings.Contains(auth.Path, "/realms/"+g.realm+"/") {
		return "", fmt.Errorf("GET /oauth/openid of the chat answered %d to %q, want 302 to the realm %s", p.status, trunc(p.location, 160), g.realm)
	}
	if p, err = prdBrowse(ctx, prdReq{method: http.MethodGet, target: g.kc + auth.RequestURI(), host: auth.Host, jar: kc}); err != nil {
		return "", err
	}
	action := prdLoginAction(p.body)
	if p.status != http.StatusOK || action == nil {
		return "", fmt.Errorf("the login page of realm %s answered %d without the form kc-form-login", g.realm, p.status)
	}
	form := url.Values{"username": {prdG10User(user)}, "password": {g.pass[user]}, "credentialId": {""}}
	if p, err = prdBrowse(ctx, prdReq{method: http.MethodPost, target: g.kc + action.RequestURI(), host: auth.Host, ctype: "application/x-www-form-urlencoded",
		jar: kc, body: strings.NewReader(form.Encode())}); err != nil {
		return "", err
	}
	back, err := url.Parse(p.location)
	if err != nil || p.status != http.StatusFound || back.Query().Get("code") == "" {
		return "", fmt.Errorf("the login of %s in realm %s answered %d, want 302 with a code", user, g.realm, p.status)
	}
	if p, err = prdBrowse(ctx, prdReq{method: http.MethodGet, target: g.chat + back.RequestURI(), host: g.host, jar: chat}); err != nil {
		return "", err
	}
	if p.status >= 400 {
		return "", fmt.Errorf("the callback of the chat answered %d for %s", p.status, user)
	}
	p, err = prdBrowse(ctx, prdReq{method: http.MethodPost, target: g.chat + "/api/auth/refresh", host: g.host, jar: chat})
	var v struct {
		Token string `json:"token"`
	}
	if err == nil && (p.status != http.StatusOK || json.Unmarshal(p.body, &v) != nil || v.Token == "") {
		err = fmt.Errorf("POST /api/auth/refresh of the chat answered %d for %s, want 200 with a token", p.status, user)
	}
	return v.Token, err
}

// prdLoginAction is the action of the form kc-form-login of a Keycloak login page, or nil.
func prdLoginAction(body []byte) *url.URL {
	s := string(body)
	i := strings.Index(s, `id="kc-form-login"`)
	if i < 0 {
		return nil
	}
	start, end := strings.LastIndex(s[:i], "<form"), strings.Index(s[i:], ">")
	if start < 0 || end < 0 {
		return nil
	}
	_, rest, ok := strings.Cut(s[start:i+end], `action="`)
	raw, _, closed := strings.Cut(rest, `"`)
	u, err := url.Parse(html.UnescapeString(raw))
	if !ok || !closed || err != nil || raw == "" {
		return nil
	}
	return u
}

// ask sends prdChatText to the Cortex endpoint of the chat with the chat's token ("" sends none) and
// the cookies of the sign-in (nil sends none) and reads the reply: the status, the reply's text and
// the failure the stream names. LibreChat v0.8.8 authenticates with the OpenID token only when the
// cookies token_provider=openid and openid_user_id come with the request (getAuthStrategies,
// api/server/middleware/requireJwtAuth.js lines 28 to 46), so both requests carry them.
func (g *prdG10) ask(ctx context.Context, token string, jar prdJar) (int, string, string, error) {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	body, _ := json.Marshal(map[string]any{"text": prdChatText, "endpoint": g.endpoint, "endpointType": "custom", "model": prdChatAsk, "conversationId": nil,
		"parentMessageId": prdNoParent, "messageId": fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:]), "isContinued": false})
	path := "/api/agents/chat/" + url.PathEscape(g.endpoint)
	p, err := prdBrowse(ctx, prdReq{method: http.MethodPost, target: g.chat + path, token: token, host: g.host, ctype: "application/json", jar: jar, body: bytes.NewReader(body)})
	if err != nil || p.status >= 300 {
		return p.status, "", "", err
	}
	if !strings.HasPrefix(p.ctype, "text/event-stream") {
		// A resumable reply: the stream is read apart.
		var v struct {
			Stream string `json:"streamId"`
		}
		if json.Unmarshal(p.body, &v) != nil || v.Stream == "" {
			return p.status, "", "", fmt.Errorf("POST %s answered %d %s without a stream: %s", path, p.status, p.ctype, trunc(string(p.body), 200))
		}
		if p, err = prdBrowse(ctx, prdReq{method: http.MethodGet, target: g.chat + "/api/agents/chat/stream/" + url.PathEscape(v.Stream), token: token, host: g.host, jar: jar}); err != nil || p.status >= 300 {
			return p.status, "", "", err
		}
	}
	reply, failure := prdChatEvents(p.body)
	return p.status, reply, failure, nil
}

// prdChatEvents reads the server-sent events of a reply of the chat: the text of the final event's
// responseMessage, and the failure an error event or an error of the data names.
func prdChatEvents(body []byte) (string, string) {
	reply, failure, event := "", "", ""
	for _, line := range strings.Split(string(body), "\n") {
		line = strings.TrimRight(line, "\r")
		if e, ok := strings.CutPrefix(line, "event:"); ok {
			event = strings.TrimSpace(e)
			continue
		}
		data, ok := strings.CutPrefix(line, "data:")
		if !ok {
			if line == "" {
				event = ""
			}
			continue
		}
		data = strings.TrimSpace(data)
		var v struct {
			Final    bool            `json:"final"`
			Error    json.RawMessage `json:"error"`
			Response *struct {
				Text    string `json:"text"`
				Error   bool   `json:"error"`
				Content []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"content"`
			} `json:"responseMessage"`
		}
		_ = json.Unmarshal([]byte(data), &v)
		switch e := string(v.Error); {
		case event == "error" || e != "" && e != "null" && e != "false" || v.Final && v.Response != nil && v.Response.Error:
			failure = trunc(data, 200)
		case v.Final && v.Response != nil:
			reply = v.Response.Text
			for _, c := range v.Response.Content {
				if reply == "" && c.Type == "text" {
					reply = c.Text
				}
			}
		}
	}
	return reply, failure
}
