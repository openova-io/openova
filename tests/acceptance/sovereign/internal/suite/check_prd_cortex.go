package suite

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/modelcontract"
)

// Check PRD-G01, Knowledge access trimming. In the test Organization
// gate-prd-g01 (the helper of fixture_org.go) the check installs bp-cortex
// with two upload sources:
// "both", read by the users reader-a and reader-b, and "only-b", read by
// reader-b; the user manager manages both. In the Organization's realm
// (status.perOrgRealm.realmName of its Organization object) it creates the
// three users, with a verified e-mail address, and three public clients with
// direct grants: gate-prd-g01 and gate-prd-g01-short put cortex into aud (the
// second's access tokens live 15 seconds), gate-prd-g01-other does not. It
// does so with kcadm.sh inside the Keycloak pod, signed in with the pod's own
// bootstrap administrator; no credential leaves the pod but the users'
// passwords, which the check makes and keeps in memory.
//
// The manager uploads three text files: "shared" and "narrow" to source both,
// "narrow" with the one reader reader-a, and "b-only" to source only-b. When
// all three are indexed, each user searches for the one phrase all three
// hold, with topK 50: reader-a must get exactly shared and narrow, reader-b
// exactly shared and b-only, the manager all three. POST /v1/search without a
// token, with a token whose aud lacks cortex, and with a token of the short
// client once it has expired must each return 401; the same short token is
// first accepted, so the last 401 is the expiry's. The users and clients are
// deleted, the forwards stopped and the Organization removed at the end, also
// when a step failed.
const (
	prdG01ID       = "PRD-G01"
	prdG01Org      = "gate-prd-g01"
	prdCortexBP    = "bp-cortex"
	prdCortexApp   = "cortex"
	prdKCNamespace = "keycloak"
	prdKCPod       = "keycloak-0"
	prdKCService   = "keycloak"
	prdKCPort      = 80
	prdShortLife   = 15 * time.Second
	prdPhrase      = "quarterly reconciliation of the harbour ledger"
)

// prdFixture is what check PRD-G01 calls besides kubectl: the helper of a test Organization
// (fixture_org.go), the port forward of check_org_isolation.go, the longest wait for the index with
// the pause between two reads, and the pause that lets the short token expire.
type prdFixture struct {
	ensure, remove func(ctx context.Context, cc *CheckContext, slug string) error
	install        func(ctx context.Context, cc *CheckContext, org, blueprint, name string, values map[string]any) error
	forward        func(ctx context.Context, region kube.Region, namespace, service string, port int) (string, func(), error)
	index, every   time.Duration
	pause          func(ctx context.Context, d time.Duration)
}

// prdLive is the fixture of a run.
var prdLive = prdFixture{ensure: EnsureOrganization, remove: RemoveOrganization, install: InstallBlueprint, forward: portForward,
	index: 10 * time.Minute, every: 5 * time.Second, pause: func(ctx context.Context, d time.Duration) {
		select {
		case <-ctx.Done():
		case <-time.After(d):
		}
	}}

var (
	prdClients = []string{"gate-prd-g01", "gate-prd-g01-short", "gate-prd-g01-other"}
	prdUsers   = []string{"reader-a", "reader-b", "manager"}
	// prdSees is what each user's search must return, by document.
	prdSees = map[string][]string{"reader-a": {"narrow", "shared"}, "reader-b": {"b-only", "shared"}, "manager": {"b-only", "narrow", "shared"}}
)

func init() { RegisterCheck(prdCortexCheck{kubectl: kube.Region.Run}) }

// prdCortexCheck is check PRD-G01; a nil fx is prdLive.
type prdCortexCheck struct {
	kubectl kubectlFunc
	fx      *prdFixture
}

func (prdCortexCheck) ID() string { return prdG01ID }

func prdUser(u string) string      { return prdG01Org + "-" + u }
func prdPrincipal(u string) string { return "user:" + prdUser(u) + "@acceptance.invalid" }

// prdKCScript runs in the Keycloak pod after the lines REALM, MODE (up or down), PAIRS (user:password
// words) and CLIENTS. It deletes the check's users and clients and, with MODE up, creates them again.
const prdKCScript = `set -eu
k=/opt/bitnami/keycloak/bin/kcadm.sh
c=/tmp/gate-prd-g01.kcadm
trap 'rm -f "$c"' EXIT
p=$(cat "$KC_BOOTSTRAP_ADMIN_PASSWORD_FILE")
"$k" config credentials --config "$c" --server http://localhost:8080 --realm master --user "$KC_BOOTSTRAP_ADMIN_USERNAME" --password "$p" >/dev/null
kc() { "$k" "$@" --config "$c" -r "$REALM"; }
for pair in $PAIRS; do
	for id in $(kc get users -q username="${pair%%:*}" -q exact=true --fields id --format csv --noquotes); do kc delete "users/$id"; done
done
for cl in $CLIENTS; do
	for id in $(kc get clients -q clientId="$cl" --fields id --format csv --noquotes); do kc delete "clients/$id"; done
done
[ "$MODE" = up ] || exit 0
aud='protocolMappers=[{"name":"cortex-audience","protocol":"openid-connect","protocolMapper":"oidc-audience-mapper","config":{"included.custom.audience":"cortex","access.token.claim":"true","id.token.claim":"false"}}]'
client() { id=$1; shift; kc create clients -s clientId="$id" -s publicClient=true -s directAccessGrantsEnabled=true -s standardFlowEnabled=false "$@" >/dev/null; }
client gate-prd-g01 -s "$aud"
client gate-prd-g01-short -s "$aud" -s 'attributes."access.token.lifespan"=15'
client gate-prd-g01-other
for pair in $PAIRS; do
	u=${pair%%:*}
	kc create users -s username="$u" -s email="$u@acceptance.invalid" -s emailVerified=true -s enabled=true -s firstName=Gate -s lastName=Check >/dev/null
	kc set-password --username "$u" --new-password "${pair#*:}"
done
`

// prdG01 is the state of one run of the check.
type prdG01 struct {
	c        prdCortexCheck
	fx       *prdFixture
	region   kube.Region
	org      string // the test Organization: prdG01Org, or that of check PRD-G02
	realm    string
	pass     map[string]string // user -> password
	kc, base string            // the forwarded Keycloak and cortex addresses
	docs     map[string]string // document id -> name
}

func (c prdCortexCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	if len(cc.Regions) == 0 {
		return errors.New("the run has no region")
	}
	fx := c.fx
	if fx == nil {
		fx = &prdLive
	}
	g, n := &prdG01{c: c, fx: fx, region: cc.Regions[0], org: prdG01Org, pass: map[string]string{}, docs: map[string]string{}}, 0
	step := func(name string, fn func(ev Evidence) error) bool {
		n++
		return checkStep(rec, prdG01ID, n, name, fn)
	}
	defer step("the test Organization "+prdG01Org+" is removed", func(Evidence) error { return fx.remove(context.WithoutCancel(ctx), cc, prdG01Org) })
	if !step("the test Organization "+prdG01Org+" is done", func(Evidence) error { return fx.ensure(ctx, cc, prdG01Org) }) {
		return nil
	}
	up := step("the users and clients of the check exist in the realm of "+prdG01Org, func(ev Evidence) error {
		err := g.users(ctx, "up")
		ev["realm"], ev["users"], ev["clients"] = g.realm, prdUsers, prdClients
		return err
	})
	if g.realm != "" {
		defer step("the users and clients of the check are deleted from the realm", func(Evidence) error { return g.users(context.WithoutCancel(ctx), "down") })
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
	if !step("bp-cortex is installed in "+prdG01Org+" with the sources both and only-b, and cortex and Keycloak are forwarded", func(ev Evidence) error {
		dims, err := prdDeclaredDimensions(ctx, prdServingCheck{kubectl: c.kubectl}, g.region)
		if err != nil {
			return err
		}
		if err := fx.install(ctx, cc, prdG01Org, prdCortexBP, prdCortexApp, prdCortexValues(dims)); err != nil {
			return err
		}
		svc, port, err := g.cortexService(ctx)
		ev["service"], ev["port"] = svc, port
		if err != nil {
			return err
		}
		for _, f := range []struct {
			ns, svc string
			port    int
			addr    *string
		}{{prdG01Org, svc, port, &g.base}, {prdKCNamespace, prdKCService, prdKCPort, &g.kc}} {
			addr, stop, err := fx.forward(ctx, g.region, f.ns, f.svc, f.port)
			if err != nil {
				return err
			}
			*f.addr, stops = "http://"+addr, append(stops, stop)
		}
		return nil
	}) {
		return nil
	}
	tokens := map[string]string{}
	if !step("the manager uploads shared and narrow (reader reader-a) to both and b-only to only-b, and all three are indexed", func(ev Evidence) error {
		for _, u := range prdUsers {
			t, err := g.token(ctx, prdClients[0], u)
			if err != nil {
				return err
			}
			tokens[u] = t
		}
		for _, d := range [][3]string{{"both", "shared", ""}, {"both", "narrow", prdPrincipal("reader-a")}, {"only-b", "b-only", ""}} {
			if err := g.upload(ctx, tokens["manager"], d[0], d[1], d[2]); err != nil {
				return err
			}
		}
		ev["documents"] = g.docs
		return g.indexed(ctx, tokens["manager"])
	}) {
		return nil
	}
	for _, u := range prdUsers {
		step(fmt.Sprintf("the search of %s returns exactly %s", u, strings.Join(prdSees[u], ", ")), func(ev Evidence) error {
			status, got, err := g.search(ctx, tokens[u])
			if ev["status"], ev["documents"] = status, got; err == nil && (status != http.StatusOK || !slices.Equal(got, prdSees[u])) {
				err = fmt.Errorf("POST /v1/search as %s answered %d with %v, want 200 with %v", u, status, got, prdSees[u])
			}
			return err
		})
	}
	g.refusals(ctx, step)
	return nil
}

// prdCortexValues are the parameters of the cortex Application: the two sources and their access.
func prdCortexValues(dims int) map[string]any {
	source := func(id string, readers ...string) map[string]any {
		r := []string{}
		for _, u := range readers {
			r = append(r, prdPrincipal(u))
		}
		return map[string]any{"id": id, "title": "Gate check " + id, "connector": map[string]any{"type": "upload"}, "parse": map[string]any{"profile": "text"},
			"access": map[string]any{"readers": r, "managers": []string{prdPrincipal("manager")}}}
	}
	return map[string]any{
		"models":  map[string]any{"embed": map[string]any{"alias": prdEmbedAlias, "dimensions": dims}, "chat": map[string]any{"alias": modelcontract.ConformanceAlias}},
		"sources": []any{source("both", "reader-a", "reader-b"), source("only-b", "reader-b")},
	}
}

// users reads the Organization's realm, then runs prdKCScript in the Keycloak pod with mode.
func (g *prdG01) users(ctx context.Context, mode string) error {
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
			if o.Str("spec", "slug") == g.org || o.Name() == g.org {
				g.realm = o.Str("status", "perOrgRealm", "realmName")
			}
		}
		if g.realm == "" {
			return fmt.Errorf("the Organization %s names no realm in status.perOrgRealm.realmName", g.org)
		}
	}
	pairs := []string{}
	for _, u := range prdUsers {
		if g.pass[u] == "" {
			b := make([]byte, 16)
			_, _ = rand.Read(b)
			g.pass[u] = hex.EncodeToString(b)
		}
		pairs = append(pairs, prdUser(u)+":"+g.pass[u])
	}
	script := fmt.Sprintf("REALM=%s\nMODE=%s\nPAIRS='%s'\nCLIENTS='%s'\n", g.realm, mode, strings.Join(pairs, " "), strings.Join(prdClients, " ")) + prdKCScript
	if _, err := g.c.kubectl(g.region, ctx, strings.NewReader(script), "-n", prdKCNamespace, "exec", "-i", prdKCPod, "-c", "keycloak", "--", "sh", "-s"); err != nil {
		return fmt.Errorf("kcadm.sh %s in %s/%s: %v", mode, prdKCNamespace, prdKCPod, err)
	}
	return nil
}

// cortexService is the one Service of bp-cortex in the Organization's namespace, and its first port.
func (g *prdG01) cortexService(ctx context.Context) (string, int, error) {
	out, err := g.c.kubectl(g.region, ctx, nil, "-n", g.org, "get", "services", "-l", "catalyst.openova.io/blueprint="+prdCortexBP, "-o", "json")
	if err != nil {
		return "", 0, err
	}
	var l kube.List
	if err := json.Unmarshal(out, &l); err != nil {
		return "", 0, fmt.Errorf("the Services of namespace %s are not JSON: %v", g.org, err)
	}
	// The results Service of the fetch Jobs (port 9091) is not the API's.
	l.Items = slices.DeleteFunc(l.Items, func(o kube.Object) bool { return strings.HasSuffix(o.Name(), "-results") })
	if len(l.Items) != 1 || len(l.Items[0].Objects("spec", "ports")) == 0 {
		return "", 0, fmt.Errorf("namespace %s holds %d Services of %s, want one with a port", g.org, len(l.Items), prdCortexBP)
	}
	return l.Items[0].Name(), l.Items[0].Objects("spec", "ports")[0].Int("port"), nil
}

// call sends one request and returns the status and the body. The token is never in an error.
func prdCall(ctx context.Context, method, target, token, ctype string, body io.Reader) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return 0, nil, err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	res, err := (&http.Client{Timeout: time.Minute}).Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("%s %s got no answer: %v", method, req.URL.Path, errors.Unwrap(err))
	}
	defer func() { _ = res.Body.Close() }()
	out, _ := io.ReadAll(io.LimitReader(res.Body, 4<<20))
	return res.StatusCode, out, nil
}

// token is an access token of user from client, by the password grant of the realm.
func (g *prdG01) token(ctx context.Context, client, user string) (string, error) {
	form := url.Values{"grant_type": {"password"}, "client_id": {client}, "username": {prdUser(user)}, "password": {g.pass[user]}, "scope": {"openid email"}}
	status, out, err := prdCall(ctx, http.MethodPost, g.kc+"/realms/"+url.PathEscape(g.realm)+"/protocol/openid-connect/token", "",
		"application/x-www-form-urlencoded", strings.NewReader(form.Encode()))
	var v struct {
		Token string `json:"access_token"`
		Error string `json:"error"`
	}
	if err == nil && (json.Unmarshal(out, &v) != nil || status != http.StatusOK || v.Token == "") {
		err = fmt.Errorf("the token endpoint of realm %s answered %d %q for %s of client %s", g.realm, status, v.Error, user, client)
	}
	return v.Token, err
}

// upload posts one text file named name to source, with the one reader reader when it is not empty.
func (g *prdG01) upload(ctx context.Context, token, source, name, reader string) error {
	var b bytes.Buffer
	w := multipart.NewWriter(&b)
	fw, err := w.CreateFormFile("file", name+".txt")
	if err == nil {
		_, err = io.WriteString(fw, "Document "+name+" of the gate check. It covers the "+prdPhrase+".\n")
	}
	if err == nil && reader != "" {
		err = w.WriteField("reader", reader)
	}
	if err != nil || w.Close() != nil {
		return fmt.Errorf("the upload of %s cannot be written: %v", name, err)
	}
	status, out, err := prdCall(ctx, http.MethodPost, g.base+"/v1/sources/"+source+"/documents", token, w.FormDataContentType(), &b)
	var v struct {
		ID string `json:"documentId"`
	}
	if err == nil && (status != http.StatusAccepted || json.Unmarshal(out, &v) != nil || v.ID == "") {
		err = fmt.Errorf("POST /v1/sources/%s/documents (%s) answered %d %s, want 202 with a documentId", source, name, status, trunc(string(out), 200))
	}
	if err == nil {
		g.docs[v.ID] = name
	}
	return err
}

// indexed waits until every uploaded document is in state indexed.
func (g *prdG01) indexed(ctx context.Context, token string) error {
	_, err := poll(ctx, g.fx.index, g.fx.every, func() (bool, string, error) {
		for id, name := range g.docs {
			status, out, err := prdCall(ctx, http.MethodGet, g.base+"/v1/documents/"+url.PathEscape(id), token, "", nil)
			var v struct{ State string }
			if err != nil || status != http.StatusOK || json.Unmarshal(out, &v) != nil || v.State != "indexed" {
				return false, fmt.Sprintf("%s: %d %s %v", name, status, v.State, err), nil
			}
		}
		return true, "", nil
	})
	return err
}

// search returns the status of POST /v1/search for the phrase and the names of the documents of its
// results, sorted and without repeats.
func (g *prdG01) search(ctx context.Context, token string) (int, []string, error) {
	body, _ := json.Marshal(map[string]any{"query": prdPhrase, "topK": 50, "rerank": false})
	status, out, err := prdCall(ctx, http.MethodPost, g.base+"/v1/search", token, "application/json", bytes.NewReader(body))
	if err != nil || status != http.StatusOK {
		return status, nil, err
	}
	var v struct {
		Results []struct {
			ID string `json:"documentId"`
		} `json:"results"`
	}
	if err := json.Unmarshal(out, &v); err != nil {
		return status, nil, fmt.Errorf("POST /v1/search answered no results: %v", err)
	}
	names := []string{}
	for _, r := range v.Results {
		name, ok := g.docs[r.ID]
		if !ok {
			name = "unknown document " + r.ID
		}
		if !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return status, names, nil
}

// refusals: no token, a token whose aud lacks cortex, and an expired token each get 401; the short
// token is first accepted.
func (g *prdG01) refusals(ctx context.Context, step modelStep) {
	call := func(name string, want int, token func() (string, error)) bool {
		return step(fmt.Sprintf("POST /v1/search with %s returns %d", name, want), func(ev Evidence) error {
			t, err := token()
			if err != nil {
				return err
			}
			status, _, err := g.search(ctx, t)
			if ev["status"] = status; err == nil && status != want {
				err = fmt.Errorf("POST /v1/search with %s answered %d, want %d", name, status, want)
			}
			return err
		})
	}
	call("no token", http.StatusUnauthorized, func() (string, error) { return "", nil })
	call("a token of reader-a whose aud lacks cortex", http.StatusUnauthorized, func() (string, error) { return g.token(ctx, prdClients[2], "reader-a") })
	var short string
	if call("a fresh token of reader-a from "+prdClients[1], http.StatusOK, func() (t string, err error) {
		short, err = g.token(ctx, prdClients[1], "reader-a")
		return short, err
	}) {
		g.fx.pause(ctx, prdShortLife+5*time.Second)
		call("the same token once it expired", http.StatusUnauthorized, func() (string, error) { return short, nil })
	}
}
