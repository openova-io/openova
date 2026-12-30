package suite

// PRD-G14: partner onboarding through the fingate portal. A developer's registration is one
// request row and no commit; the developer's token is refused on the platform Application
// route and the admin routes; the bank administrator's approval is exactly one commit in
// the Organization's repository; the partner gets a client token only after that commit.
// The only write to the repository is the PUT the portal forwards for the administrator.

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

const (
	prtID        = "PRD-G14"
	prtOrg       = "gate-prd-g14"
	prtLabel     = "fingate-portal"
	prtAudience  = "fingate-portal" // the client of the portal, the audience its tokens name
	prtClient    = "gate-prd-g14"   // the public test client the check signs its users in with
	prtDev       = "gate-developer"
	prtAdmin     = "gate-bank-admin"
	prtDevRole   = "partner-developer"
	prtAdminRole = "application-admin"
	prtRepo      = "catalyst-tenant"
	prtBase      = "/portal/v1"
)

type prtCheck struct {
	kubectl kubectlFunc
	fx      *fgtFixture
}

func (prtCheck) ID() string { return prtID }

func init() { RegisterCheck(prtCheck{kubectl: kube.Region.Run}) }

type prtRun struct {
	*fgtRun
	portal, console string // https://<host> of the portal and the platform route of fingate
	base            string // the newest commit of the Application file before the journey
	devAT, adminAT  string
	devPass         string
	adminPass       string
	users           bool // the test client and users are in the realm
	request         int64
}

func (c prtCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	if len(cc.Regions) == 0 {
		return errors.New("the run has no region")
	}
	fx := c.fx
	if fx == nil {
		fx = &fgtLive
	}
	fc := fgtCheck{id: prtID, org: prtOrg, kubectl: c.kubectl, fx: fx}
	r := &prtRun{fgtRun: &fgtRun{c: fc, fx: fx, cc: cc, region: cc.Regions[0]}}
	n := 0
	step := func(name string, fn func(ev Evidence) error) bool {
		n++
		return checkStep(rec, prtID, n, name, fn)
	}
	defer step("the test Organization "+prtOrg+" is removed", func(Evidence) error {
		return fx.remove(context.WithoutCancel(ctx), cc, prtOrg)
	})
	defer r.close()
	defer r.cleanUp(context.WithoutCancel(ctx), step)
	_ = step("the test Organization "+prtOrg+" is ready", func(Evidence) error { return fx.ensure(ctx, cc, prtOrg) }) &&
		step("OpenBao signs a partner certificate for "+fgtClientID(prtOrg)+" through the role of the fingate registrar", func(ev Evidence) error { return r.certificate(ctx, ev) }) &&
		step("the sandbox ledger "+fgtSandboxBP+" is installed in "+prtOrg, func(ev Evidence) error { return r.sandbox(ctx, ev) }) &&
		step(fgtBP+" is installed in "+prtOrg+" with no partner and its portal pointed at the platform", func(ev Evidence) error { return r.install(ctx, ev) }) &&
		step("the Organization "+prtOrg+" names its realm", func(ev Evidence) error { return r.names(ctx, ev) }) &&
		step("the realm publishes its endpoints", func(ev Evidence) error { return r.discovery(ctx, ev) }) &&
		step("the portal answers at its host with the realm and its client", func(ev Evidence) error { return r.config(ctx, ev) }) &&
		step("a developer and a bank administrator sign in to the realm with their roles", func(ev Evidence) error { return r.signIn(ctx, ev) }) &&
		step("the repository of "+prtOrg+" is read before the journey", func(ev Evidence) error { return r.baseline(ctx, ev) }) &&
		step("a developer registration is one request row and no commit", func(ev Evidence) error { return r.register(ctx, ev) }) &&
		step("the developer token is refused on the platform Application route and on the admin routes", func(ev Evidence) error { return r.refused(ctx, ev) }) &&
		step("the application gets no client token before the approval is committed", func(ev Evidence) error { return r.noToken(ctx, ev) }) &&
		step("the bank administrator's approval is exactly one commit in the repository", func(ev Evidence) error { return r.approve(ctx, ev) }) &&
		step("the application gets a client-credentials token after the commit", func(ev Evidence) error { return r.clientToken(ctx, ev) })
	return nil
}

// install installs fingate.<subdomain>.<parent> with no partner and its portal at
// fingate-portal.<subdomain>.<parent> pointed at the platform route of the run's Sovereign.
func (r *prtRun) install(ctx context.Context, ev Evidence) error {
	fqdn := strings.ToLower(sovereignFQDN(r.cc.Prior))
	if fqdn == "" {
		return errors.New("step D0.1 named no Sovereign FQDN, so the platform route is unknown")
	}
	if r.cc.Deploy == nil || r.cc.Deploy.ID == "" {
		return errors.New("the run names no deployment, so the platform route of the Sovereign is unknown")
	}
	o, err := r.orgObject(ctx)
	if err != nil {
		return err
	}
	if o == nil {
		return errors.New("no Organization object of " + prtOrg)
	}
	parent := strings.ToLower(strings.TrimSpace(o.Str("spec", "tenantPublic", "parentDomain")))
	if parent == "" {
		return fmt.Errorf("the Organization object of %s names no spec.tenantPublic.parentDomain", prtOrg)
	}
	sub := strings.ToLower(nonEmpty(strings.TrimSpace(o.Str("spec", "tenantPublic", "subdomain")), prtOrg))
	r.host = fgtLabel + "." + sub + "." + parent
	r.audience = "https://" + r.host
	r.portal = "https://" + prtLabel + "." + sub + "." + parent
	platform := "https://console." + fqdn
	r.console = platform + "/api/v1/sovereigns/" + url.PathEscape(r.cc.Deploy.ID) + "/applications/" + fgtApp + "?" + url.Values{"namespace": {prtOrg}}.Encode()
	if err := r.fx.install(ctx, r.cc, prtOrg, fgtBP, fgtApp, prtValues(r.values(), platform, r.cc.Deploy.ID)); err != nil {
		return fmt.Errorf("installing %s: %w", fgtBP, err)
	}
	ev["host"], ev["portal"] = r.host, r.portal
	return nil
}

// prtValues are the values of the fingate journey with the partners emptied and the
// portal block added: the partner enters the definitions only through an approval.
func prtValues(v map[string]any, platform, sovereign string) map[string]any {
	if d, ok := v["definitions"].(map[string]any); ok {
		d["partners"] = []any{}
	}
	v["portal"] = map[string]any{"platformURL": platform, "sovereign": sovereign}
	return v
}

func (r *prtRun) config(ctx context.Context, ev Evidence) error {
	var c struct {
		Issuer   string `json:"issuer"`
		ClientID string `json:"clientId"`
	}
	if _, err := poll(ctx, r.fx.wait, r.fx.every, func() (bool, string, error) {
		res, b, err := r.call(ctx, http.MethodGet, r.portal+prtBase+"/config", "", "", nil)
		if err != nil {
			return false, err.Error(), nil
		}
		if res.StatusCode != http.StatusOK || json.Unmarshal(b, &c) != nil {
			return false, fmt.Sprintf("HTTP %d: %s", res.StatusCode, fgtHint(b)), nil
		}
		return true, "", nil
	}); err != nil {
		return fmt.Errorf("the portal does not answer its configuration at %s: %w", r.portal, err)
	}
	if c.Issuer != r.issuer || c.ClientID != prtAudience {
		return fmt.Errorf("the portal names the issuer %q and the client %q, want %q and %q", c.Issuer, c.ClientID, r.issuer, prtAudience)
	}
	ev["issuer"], ev["client"] = c.Issuer, c.ClientID
	return nil
}

// signIn adds the public test client and the two users with their realm roles, which must
// already exist: the check grants a role, it never defines one. Each user gets a
// password-grant token naming the portal as an audience.
func (r *prtRun) signIn(ctx context.Context, ev Evidence) error {
	r.devPass, r.adminPass = fgtRandom(16), fgtRandom(16)
	r.users = true
	if err := r.kcUsers(ctx, "up"); err != nil {
		return err
	}
	for _, u := range []struct {
		name, pass string
		at         *string
	}{{prtDev, r.devPass, &r.devAT}, {prtAdmin, r.adminPass, &r.adminAT}} {
		form := url.Values{"grant_type": {"password"}, "client_id": {prtClient}, "username": {u.name}, "password": {u.pass}, "scope": {"openid"}}
		t, detail := r.token(ctx, form)
		if detail != "" {
			return fmt.Errorf("no token for %s: %s", u.name, detail)
		}
		*u.at = t.Access
	}
	ev["developer"], ev["administrator"] = prtDev+" ("+prtDevRole+")", prtAdmin+" ("+prtAdminRole+")"
	return nil
}

// cleanUp removes the test client and users when signIn began to add them.
func (r *prtRun) cleanUp(ctx context.Context, step func(string, func(Evidence) error) bool) {
	if r.users {
		step("the test client and users are removed from the realm", func(Evidence) error { return r.kcUsers(ctx, "down") })
	}
}

func (r *prtRun) kcUsers(ctx context.Context, mode string) error {
	if _, err := r.kcRealm(ctx, mode); err != nil {
		return err
	}
	r.users = mode == "up"
	return nil
}

// kcRealm runs prtKCScript in the mode and returns what it printed once it finished.
func (r *prtRun) kcRealm(ctx context.Context, mode string) (probeValues, error) {
	out, err := r.c.kubectl(r.region, ctx, strings.NewReader(prtKCInput(r.realm, mode, r.devPass, r.adminPass)), "-n", prdKCNamespace, "exec", "-i", prdKCPod, "-c", "keycloak", "--", "sh", "-s")
	if err != nil {
		return nil, fmt.Errorf("kcadm.sh %s in %s/%s failed; its output is not shown because it may hold a credential", mode, prdKCNamespace, prdKCPod)
	}
	p := parseProbe(out)
	if m := p.one("missing"); m != "" {
		return nil, fmt.Errorf("the realm %s defines no role %s, so no user can hold it", r.realm, m)
	}
	if p.one("done") != "yes" {
		return nil, fmt.Errorf("kcadm.sh %s in %s/%s did not finish", mode, prdKCNamespace, prdKCPod)
	}
	return p, nil
}

// prtKCInput is the standard input of `sh -s` for kcadm.sh: the assignments, then
// prtKCScript. The passwords reach kcadm.sh on its standard input inside the user bodies.
func prtKCInput(realm, mode, devPass, adminPass string) string {
	return strings.Join([]string{
		"k=" + shellQuote(fgtKCAdm),
		"REALM=" + shellQuote(realm),
		"MODE=" + shellQuote(mode),
		"CLIENT=" + shellQuote(prtClient),
		"PARTNER=" + shellQuote(fgtClientID(prtOrg)),
		"DEV=" + shellQuote(prtDev),
		"ADMIN=" + shellQuote(prtAdmin),
		"DEVROLE=" + shellQuote(prtDevRole),
		"ADMINROLE=" + shellQuote(prtAdminRole),
		"CLIENTBODY=" + shellQuote(string(prtClientBody())),
		"DEVBODY=" + shellQuote(string(fgtUserBody(prtDev, devPass))),
		"ADMINBODY=" + shellQuote(string(fgtUserBody(prtAdmin, adminPass))),
		prtKCScript,
	}, "\n")
}

// prtClientBody is the public test client: direct grants, PS256 access tokens (the portal
// accepts no other algorithm) and the portal as an audience.
func prtClientBody() []byte {
	b, _ := json.Marshal(map[string]any{
		"clientId": prtClient, "publicClient": true, "directAccessGrantsEnabled": true,
		"standardFlowEnabled": false, "attributes": map[string]string{"access.token.signed.response.alg": "PS256"},
		"protocolMappers": []map[string]any{{
			"name": "audience " + prtAudience, "protocol": "openid-connect", "protocolMapper": "oidc-audience-mapper",
			"config": map[string]string{"included.client.audience": prtAudience, "access.token.claim": "true", "id.token.claim": "false"},
		}},
	})
	return b
}

// prtKCScript: absent prints partners=<n>, the count of the realm's clients named PARTNER.
// Otherwise it removes the test client and users; up then stops with missing=<role> when a
// realm role is absent, else creates the client and users and grants each its role. A
// failed lookup stops it; done=yes ends it.
const prtKCScript = `set -eu
c=/tmp/gate-prd-g14.kcadm.$$
trap 'rm -f "$c"' EXIT
p=$(cat "$KC_BOOTSTRAP_ADMIN_PASSWORD_FILE")
KC_CLI_PASSWORD="$p" "$k" config credentials --config "$c" --server http://localhost:8080 --realm master --user "$KC_BOOTSTRAP_ADMIN_USERNAME" >/dev/null
kc() { "$k" "$@" --config "$c" -r "$REALM"; }
case "$MODE" in up|down|absent) ;; *) exit 2 ;; esac
if [ "$MODE" = absent ]; then
	ids=$(kc get clients -q clientId="$PARTNER" --fields id --format csv --noquotes)
	set -- $ids
	printf 'partners=%s\ndone=yes\n' "$#"; exit 0
fi
ids=$(kc get clients -q clientId="$CLIENT" --fields id --format csv --noquotes)
for id in $ids; do kc delete "clients/$id"; done
for u in "$DEV" "$ADMIN"; do
	ids=$(kc get users -q username="$u" -q exact=true --fields id --format csv --noquotes)
	for id in $ids; do kc delete "users/$id"; done
done
if [ "$MODE" = up ]; then
	for role in "$DEVROLE" "$ADMINROLE"; do
		if ! kc get "roles/$role" >/dev/null 2>&1; then echo "missing=$role"; exit 0; fi
	done
	printf '%s' "$CLIENTBODY" | kc create clients -f - >/dev/null
	printf '%s' "$DEVBODY" | kc create users -f - >/dev/null
	printf '%s' "$ADMINBODY" | kc create users -f - >/dev/null
	kc add-roles --uusername "$DEV" --rolename "$DEVROLE"
	kc add-roles --uusername "$ADMIN" --rolename "$ADMINROLE"
fi
echo done=yes
`

// commits lists the commits of the Application file of fingate in the repository of the
// Organization, newest first, through the Gitea token of catalyst-api.
func (r *prtRun) commits(ctx context.Context) ([]string, error) {
	path := "intent/applications/" + fgtApp + ".yaml"
	read := `curl -sS -f -H "Authorization: token $CATALYST_GITEA_TOKEN" "$CATALYST_GITEA_URL/api/v1/repos/` + prtOrg + "/" + prtRepo + "/commits?sha=main&path=" + path + `&limit=50&stat=false"`
	out, err := r.c.kubectl(r.region, ctx, nil, "-n", "catalyst-system", "exec", "deploy/catalyst-api", "--", "sh", "-c", read)
	if err != nil {
		return nil, fmt.Errorf("reading the commits of %s in %s/%s: %w", path, prtOrg, prtRepo, err)
	}
	return prtCommits(out)
}

func prtCommits(out []byte) ([]string, error) {
	var l []struct {
		SHA string `json:"sha"`
	}
	if err := json.Unmarshal(out, &l); err != nil {
		return nil, fmt.Errorf("the commit list is not JSON: %v", err)
	}
	shas := make([]string, 0, len(l))
	for _, c := range l {
		shas = append(shas, c.SHA)
	}
	return shas, nil
}

// prtSince is the commits newer than base in a list newest first; all of them when base
// is empty. A base the list no longer holds is an error: the history was rewritten.
func prtSince(shas []string, base string) ([]string, error) {
	if base == "" {
		return shas, nil
	}
	i := slices.Index(shas, base)
	if i < 0 {
		return nil, fmt.Errorf("the commit %s read before the journey is no longer in the history", base)
	}
	return shas[:i], nil
}

func (r *prtRun) baseline(ctx context.Context, ev Evidence) error {
	shas, err := r.commits(ctx)
	if err != nil {
		return err
	}
	if len(shas) == 0 { // the install wrote the Application file, so it has a commit
		return fmt.Errorf("the Application file of %s has no commit in %s/%s, so no commit of the journey can be told from it", fgtApp, prtOrg, prtRepo)
	}
	r.base = shas[0]
	ev["repository"], ev["head"] = prtOrg+"/"+prtRepo, r.base
	return nil
}

// newCommits is the commits since the baseline.
func (r *prtRun) newCommits(ctx context.Context) ([]string, error) {
	shas, err := r.commits(ctx)
	if err != nil {
		return nil, err
	}
	return prtSince(shas, r.base)
}

func (r *prtRun) noCommit(ctx context.Context) error {
	c, err := r.newCommits(ctx)
	if err != nil {
		return err
	}
	if len(c) != 0 {
		return fmt.Errorf("%d commits reached %s/%s, want none", len(c), prtOrg, prtRepo)
	}
	return nil
}

// call sends one request with an optional bearer token, If-Match and JSON body.
func (r *prtRun) call(ctx context.Context, method, u, at, ifMatch string, body []byte) (*http.Response, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, u, bytes.NewReader(body)) // an empty body is http.NoBody
	if err != nil {
		return nil, nil, errors.New("a request to the portal could not be built")
	}
	req.Header.Set("Accept", "application/json")
	if at != "" {
		req.Header.Set("Authorization", "Bearer "+at)
	}
	if ifMatch != "" {
		req.Header.Set("If-Match", ifMatch)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return r.send(req)
}

// prtSubmission is the developer's registration: the partner application of the gate
// with the certificate OpenBao signed.
func (r *prtRun) prtSubmission() []byte {
	b, _ := json.Marshal(map[string]any{
		"partnerId": fgtPartner, "legalName": "Gate Check", "contacts": []string{"gate-check@acceptance.invalid"},
		"application": map[string]any{
			"id": fgtAppID, "clientAuth": "tls_client_auth", "redirectUris": []string{fgtRedirect},
			"products": []string{fgtScope}, "certificate": string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: r.leaf.Raw})),
		},
	})
	return b
}

type prtRequest struct {
	ID    int64          `json:"id"`
	State string         `json:"state"`
	Entry map[string]any `json:"entry"`
}

func (r *prtRun) requests(ctx context.Context, path, at string) ([]prtRequest, error) {
	res, b, err := r.call(ctx, http.MethodGet, r.portal+prtBase+path, at, "", nil)
	if err != nil {
		return nil, err
	}
	var l struct {
		Requests []prtRequest `json:"requests"`
	}
	if res.StatusCode != http.StatusOK || json.Unmarshal(b, &l) != nil {
		return nil, fmt.Errorf("GET %s: HTTP %d: %s", prtBase+path, res.StatusCode, fgtHint(b))
	}
	return l.Requests, nil
}

func (r *prtRun) register(ctx context.Context, ev Evidence) error {
	res, b, err := r.call(ctx, http.MethodPost, r.portal+prtBase+"/requests", r.devAT, "", r.prtSubmission())
	if err != nil {
		return err
	}
	var q prtRequest
	if res.StatusCode != http.StatusCreated || json.Unmarshal(b, &q) != nil {
		return fmt.Errorf("the registration answers HTTP %d, want 201: %s", res.StatusCode, fgtHint(b))
	}
	l, err := r.requests(ctx, "/requests", r.devAT)
	if err != nil {
		return err
	}
	if len(l) != 1 || l[0].ID != q.ID || l[0].State != "submitted" {
		return fmt.Errorf("the developer sees %d request rows, want exactly the one submitted row %d", len(l), q.ID)
	}
	if err := r.noCommit(ctx); err != nil {
		return fmt.Errorf("a registration is no commit: %w", err)
	}
	r.request = q.ID
	ev["request"], ev["state"] = q.ID, q.State
	return nil
}

// refused tries the developer's token, which is valid but holds no admin role, on the
// platform Application route, with the current version as If-Match, and on every admin
// route of the portal, the writes included. Each must answer 403; the request stays
// submitted and no commit is made.
func (r *prtRun) refused(ctx context.Context, ev Evidence) error {
	params, etag, err := r.application(ctx, r.adminAT)
	if err != nil {
		return err
	}
	body, _ := json.Marshal(map[string]any{"parameters": params})
	admin := r.portal + prtBase + "/admin"
	for _, c := range []struct {
		method, u, ifMatch string
		body               []byte
	}{
		{http.MethodPut, r.console, etag, body},
		{http.MethodGet, admin + "/config", "", nil},
		{http.MethodGet, admin + "/requests", "", nil},
		{http.MethodGet, admin + "/application", "", nil},
		{http.MethodPost, fmt.Sprintf("%s/requests/%d/decision", admin, r.request), "", []byte(`{"state":"approved"}`)},
		{http.MethodPut, admin + "/application", etag, body},
	} {
		res, b, err := r.call(ctx, c.method, c.u, r.devAT, c.ifMatch, c.body)
		if err != nil {
			return err
		}
		if res.StatusCode != http.StatusForbidden {
			return fmt.Errorf("%s %s answers the developer token with HTTP %d, want 403: %s", c.method, fgtWhere(res.Request.URL), res.StatusCode, fgtHint(b))
		}
	}
	l, err := r.requests(ctx, "/requests", r.devAT)
	if err != nil {
		return err
	}
	if len(l) != 1 || l[0].ID != r.request || l[0].State != "submitted" {
		return fmt.Errorf("after the refused decision the developer sees %d request rows, want exactly the submitted row %d", len(l), r.request)
	}
	if err := r.noCommit(ctx); err != nil {
		return fmt.Errorf("the refused writes are no commit: %w", err)
	}
	ev["refused"] = "HTTP 403 on the platform Application route and on 5 admin routes"
	return nil
}

// application reads the committed parameters of fingate and their ETag through the portal.
func (r *prtRun) application(ctx context.Context, at string) (map[string]any, string, error) {
	res, b, err := r.call(ctx, http.MethodGet, r.portal+prtBase+"/admin/application", at, "", nil)
	if err != nil {
		return nil, "", err
	}
	var a struct {
		Parameters map[string]any `json:"parameters"`
	}
	if res.StatusCode != http.StatusOK || json.Unmarshal(b, &a) != nil || a.Parameters == nil {
		return nil, "", fmt.Errorf("the portal answers the Application of fingate with HTTP %d: %s", res.StatusCode, fgtHint(b))
	}
	etag := res.Header.Get("ETag")
	if etag == "" {
		return nil, "", errors.New("the Application of fingate carries no ETag")
	}
	return a.Parameters, etag, nil
}

// noToken asks the realm that the partner's client does not exist yet and wants the token
// endpoint's invalid_client; a down endpoint or another refusal fails.
func (r *prtRun) noToken(ctx context.Context, ev Evidence) error {
	client := fgtClientID(prtOrg)
	p, err := r.kcRealm(ctx, "absent")
	if err != nil {
		return err
	}
	if n := p.one("partners"); n != "0" {
		return fmt.Errorf("the realm holds %q clients %s before the approval was committed, want 0", n, client)
	}
	form := url.Values{"grant_type": {"client_credentials"}, "client_id": {client}, "scope": {fgtScope}}
	res, b, err := r.post(ctx, r.tokenEP, form)
	if err != nil {
		return err
	}
	if d := prtUnknownClient(res.StatusCode, b); d != "" {
		return fmt.Errorf("the token endpoint answers %s for %s, want the invalid_client refusal of an unknown client", d, client)
	}
	ev["client"] = client + ": no client of the realm, the token endpoint answers invalid_client"
	return nil
}

// prtUnknownClient is "" only for Keycloak's HTTP 400 or 401 JSON error invalid_client;
// otherwise it says what came instead and never shows a token.
func prtUnknownClient(status int, b []byte) string {
	if status == http.StatusOK {
		return "HTTP 200, a token answer"
	}
	var e struct {
		Error string `json:"error"`
	}
	if (status == http.StatusBadRequest || status == http.StatusUnauthorized) && json.Unmarshal(b, &e) == nil && e.Error == "invalid_client" {
		return ""
	}
	return fgtKCError(status, b)
}

// prtAppend adds the entry to definitions.partners of the parameters.
func prtAppend(params, entry map[string]any) (map[string]any, error) {
	d, ok := params["definitions"].(map[string]any)
	if !ok {
		return nil, errors.New("the parameters of fingate hold no definitions")
	}
	p, _ := d["partners"].([]any)
	d["partners"] = append(slices.Clone(p), entry)
	return params, nil
}

func (r *prtRun) approve(ctx context.Context, ev Evidence) error {
	u := fmt.Sprintf("%s%s/admin/requests/%d/decision", r.portal, prtBase, r.request)
	res, b, err := r.call(ctx, http.MethodPost, u, r.adminAT, "", []byte(`{"state":"approved"}`))
	if err != nil {
		return err
	}
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("the approval answers HTTP %d, want 200: %s", res.StatusCode, fgtHint(b))
	}
	l, err := r.requests(ctx, "/admin/requests", r.adminAT)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(l, func(q prtRequest) bool { return q.ID == r.request })
	if i < 0 || l[i].State != "approved" || l[i].Entry == nil {
		return fmt.Errorf("the request %d is not an approved request with an entry", r.request)
	}
	if got := prtThumb(l[i].Entry); got != r.thumb {
		return fmt.Errorf("the entry pins the certificate %q, want the signed one %q", got, r.thumb)
	}
	params, etag, err := r.application(ctx, r.adminAT)
	if err != nil {
		return err
	}
	if params, err = prtAppend(params, l[i].Entry); err != nil {
		return err
	}
	body, _ := json.Marshal(map[string]any{"parameters": params})
	res, b, err = r.call(ctx, http.MethodPut, r.portal+prtBase+"/admin/application", r.adminAT, etag, body)
	if err != nil {
		return err
	}
	var w struct {
		Commit string `json:"commit"`
	}
	if (res.StatusCode != http.StatusOK && res.StatusCode != http.StatusAccepted) || json.Unmarshal(b, &w) != nil || w.Commit == "" {
		return fmt.Errorf("the write of the entry answers HTTP %d, want 200 or 202 with a commit: %s", res.StatusCode, fgtHint(b))
	}
	c, err := r.newCommits(ctx)
	if err != nil {
		return err
	}
	if len(c) != 1 || c[0] != w.Commit {
		return fmt.Errorf("%d new commits in %s/%s, want exactly the commit %s of the approval", len(c), prtOrg, prtRepo, w.Commit)
	}
	ev["commit"] = w.Commit
	return nil
}

// prtThumb is the thumbprint of the first certificate of an entry's first application.
func prtThumb(entry map[string]any) string {
	apps, _ := entry["applications"].([]any)
	if len(apps) == 0 {
		return ""
	}
	a, _ := apps[0].(map[string]any)
	certs, _ := a["certificates"].([]any)
	if len(certs) == 0 {
		return ""
	}
	c, _ := certs[0].(map[string]any)
	s, _ := c["sha256"].(string)
	return s
}
