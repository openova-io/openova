package suite

import (
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// PRD-G13 — Event delivery. fingate is installed with the product events and the signing
// key of its answers, and its relay runs beside it. A partner application allowed the
// accounts, payments, funds-confirmation and events products subscribes to the resource
// update events with a signed request; fingate signs its answer and refuses a second
// subscription of the client. A customer then authorises an account-access consent, and
// polling returns the event of that consent as a security event token signed with the
// transit key the chart names in OpenBao, addressed to the partner and linking the
// consent. An acknowledged event is not returned again.

const (
	fgeG13ID   = "PRD-G13"
	fgeOrg     = "gate-prd-g13"
	fgeSubs    = "/open-banking/v4.0/event-subscriptions"
	fgeEvents  = "/open-banking/v4.0/events"
	fgeAAC     = "/open-banking/v4.0/aisp/account-access-consents/"
	fgeType    = "urn:uk:org:openbanking:events:resource-update"
	fgeSubject = "http://openbanking.org.uk/rid_http://openbanking.org.uk/rty"
	fgeRTY     = "account-access-consent"
	fgeVersion = "v4.0"
	fgeRelay   = "app.kubernetes.io/component=relay,catalyst.openova.io/blueprint=bp-fingate"
)

var (
	// fgeProducts are every product the schema of bp-fingate names, events included.
	fgeProducts = []any{"accounts", "payments", "funds-confirmation", "vrp", "events"}
	// fgeApp are the products of the partner application: the events operations need the
	// scopes of accounts, payments and funds confirmation together.
	fgeApp    = []any{"accounts", "payments", "funds-confirmation", "events"}
	fgeScopes = []string{"accounts", "payments", "fundsconfirmations"}
)

type fgeCheck struct {
	id, org string
	kubectl kubectlFunc
	fx      *fgtFixture
}

func (c fgeCheck) ID() string { return c.id }

func init() {
	RegisterCheck(fgeCheck{id: fgeG13ID, org: fgeOrg, kubectl: kube.Region.Run})
}

type fgeRun struct {
	*fgpRun
	eventsAT string
	sub      string
	body     []byte
	jti      string
}

func (c fgeCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	if len(cc.Regions) == 0 {
		return errors.New("the run has no region")
	}
	fx := c.fx
	if fx == nil {
		fx = &fgtLive
	}
	p := &fgeRun{fgpRun: &fgpRun{fgtRun: &fgtRun{c: fgtCheck{id: c.id, org: c.org, kubectl: c.kubectl, fx: fx}, fx: fx, cc: cc, region: cc.Regions[0]}}}
	n := 0
	step := func(name string, fn func(ev Evidence) error) bool {
		n++
		return checkStep(rec, c.id, n, name, fn)
	}
	defer step("the test Organization "+c.org+" is removed", func(Evidence) error {
		return fx.remove(context.WithoutCancel(ctx), cc, c.org)
	})
	defer p.close()
	if !p.setUp(ctx, step) {
		return nil
	}
	p.journey(ctx, step)
	return nil
}

func (p *fgeRun) setUp(ctx context.Context, step fgtStep) bool {
	org := p.c.org
	return step("the test Organization "+org+" is ready", func(Evidence) error { return p.fx.ensure(ctx, p.cc, org) }) &&
		step("OpenBao signs a partner certificate for "+fgtClientID(org)+" through the role of the fingate registrar", func(ev Evidence) error { return p.certificate(ctx, ev) }) &&
		step("the sandbox ledger "+fgtSandboxBP+" is installed in "+org, func(ev Evidence) error { return p.sandbox(ctx, ev) }) &&
		step(fgtBP+" is installed in "+org+" with the product events, the key set of the realm and the signing key "+fgpKey, func(ev Evidence) error { return p.install(ctx, ev) }) &&
		step("the Organization "+org+" names its realm and the passthrough host "+fgtLabel, func(ev Evidence) error { return p.names(ctx, ev) }) &&
		step(fgtBP+" answers at its host through the console Gateway", func(ev Evidence) error { return p.gateway(ctx, ev) })
}

// install installs fingate with every product, the partner application allowed the
// products the events operations need with the key set of the realm as its jwksUri, and
// the signing key of the answers and of the events.
func (p *fgeRun) install(ctx context.Context, ev Evidence) error {
	p.fqdn = strings.ToLower(sovereignFQDN(p.cc.Prior))
	if p.fqdn == "" {
		return errors.New("step D0.1 named no Sovereign FQDN, so the key set of the realm is unknown")
	}
	var o kube.Object
	if _, err := poll(ctx, p.fx.wait, p.fx.every, func() (bool, string, error) {
		obj, err := p.orgObject(ctx)
		if err != nil || obj == nil {
			return false, "no Organization object of " + p.c.org, err
		}
		if strings.TrimSpace(obj.Str("status", "perOrgRealm", "realmName")) == "" {
			return false, "the Organization names no realm yet", nil
		}
		o = obj
		return true, "", nil
	}); err != nil {
		return fmt.Errorf("the Organization %s names no realm: %w", p.c.org, err)
	}
	parent := strings.ToLower(strings.TrimSpace(o.Str("spec", "tenantPublic", "parentDomain")))
	if parent == "" {
		return fmt.Errorf("the Organization object of %s names no spec.tenantPublic.parentDomain, so the host of fingate is unknown", p.c.org)
	}
	sub := strings.ToLower(nonEmpty(strings.TrimSpace(o.Str("spec", "tenantPublic", "subdomain")), p.c.org))
	p.host = fgtLabel + "." + sub + "." + parent
	p.audience = "https://" + p.host
	p.jwks = "https://auth." + p.fqdn + "/realms/" + strings.TrimSpace(o.Str("status", "perOrgRealm", "realmName")) + "/protocol/openid-connect/certs"
	v := p.values()
	d, _ := v["definitions"].(map[string]any)
	d["products"] = fgeProducts
	app := d["partners"].([]any)[0].(map[string]any)["applications"].([]any)[0].(map[string]any)
	app["products"] = fgeApp
	app["jwksUri"] = p.jwks
	v["signing"] = map[string]any{"key": fgpKey, "version": 1, "kid": fgpKid, "issuer": p.host, "trustAnchor": fgpTAN}
	if err := p.fx.install(ctx, p.cc, p.c.org, fgtBP, fgtApp, v); err != nil {
		return fmt.Errorf("installing %s: %w", fgtBP, err)
	}
	ev["host"], ev["jwksUri"] = p.host, p.jwks
	return nil
}

func (p *fgeRun) journey(ctx context.Context, step fgtStep) {
	client := fgtClientID(p.c.org)
	if !step("the relay of "+fgtBP+" has an available replica", func(ev Evidence) error { return p.relay(ctx, ev) }) ||
		!step("Keycloak publishes the discovery document of the realm and the key set fingate reads", func(ev Evidence) error { return p.discover(ctx, ev) }) {
		return
	}
	defer step("the signing key "+fgtKeyName+" is removed from the realm", func(Evidence) error {
		return p.kcadm(context.WithoutCancel(ctx), "key-down", fgtKeyName, nil)
	})
	if !step("a passive PS256 key made for this run is published in the JWKS of the realm", func(ev Evidence) error { return p.keyUp(ctx, ev) }) ||
		!step("OpenBao holds the signing key "+fgpKey+" of "+fgpSA+" and returns its public key", func(ev Evidence) error { return p.bankKey(ctx, ev) }) ||
		!step("Keycloak issues "+client+" a client-credentials token with the scopes "+strings.Join(fgeScopes, " "), func(ev Evidence) error { return p.eventsToken(ctx, ev) }) ||
		!step("fingate creates an event subscription for a signed request and signs its answer", func(ev Evidence) error { return p.subscribe(ctx, ev) }) {
		return
	}
	step("fingate refuses a second event subscription of "+client+" with HTTP 409", func(ev Evidence) error { return p.again(ctx, ev) })
	if !(step("Keycloak issues "+client+" a client-credentials token bound to its certificate", func(ev Evidence) error { return p.clientToken(ctx, ev) }) &&
		step("fingate creates an account-access consent awaiting authorisation", func(ev Evidence) error { return p.createConsent(ctx, ev) })) {
		return
	}
	defer step("the test customer "+fgtUser+" is removed from the realm", func(Evidence) error {
		return p.kcadm(context.WithoutCancel(ctx), "user-down", fgtUser, nil)
	})
	_ = step("the test customer "+fgtUser+" exists in the realm with a password made for this run", func(ev Evidence) error { return p.userUp(ctx, ev) }) &&
		step("Keycloak accepts a pushed authorisation request naming the consent", func(ev Evidence) error { return p.par(ctx, ev) }) &&
		step(fgtUser+" signs in and authorises "+fgtAccount+" on the consent page", func(ev Evidence) error { return p.authorise(ctx, ev) }) &&
		step("the code exchange returns tokens naming the consent, bound to the certificate", func(ev Evidence) error { return p.exchange(ctx, ev) }) &&
		step("the consent is Authorised", func(ev Evidence) error { return p.authorised(ctx, ev) }) &&
		step("polling returns the event of the consent, signed with the key "+fgpKey+", addressed to "+client+" and linking the consent", func(ev Evidence) error { return p.event(ctx, ev) }) &&
		step("an acknowledged event is not returned again", func(ev Evidence) error { return p.ack(ctx, ev) })
}

// relay waits for the Deployment of fingate-relay in the namespace of the Organization to
// report an available replica.
func (p *fgeRun) relay(ctx context.Context, ev Evidence) error {
	if _, err := poll(ctx, p.fx.wait, p.fx.every, func() (bool, string, error) {
		out, err := p.c.kubectl(p.region, ctx, nil, "-n", p.c.org, "get", "deployments", "-l", fgeRelay,
			"-o", "jsonpath={.items[*].status.availableReplicas}")
		if err != nil {
			return false, "listing the relay Deployment: " + err.Error(), nil
		}
		f := strings.Fields(string(out))
		if len(f) != 1 {
			return false, fmt.Sprintf("%d relay Deployments report available replicas, want 1", len(f)), nil
		}
		if n, err := strconv.Atoi(f[0]); err != nil || n < 1 {
			return false, "the relay Deployment has no available replica", nil
		}
		return true, "", nil
	}); err != nil {
		return fmt.Errorf("the relay of %s in %s never became available: %w", fgtBP, p.c.org, err)
	}
	ev["selector"] = fgeRelay
	return nil
}

func (p *fgeRun) eventsToken(ctx context.Context, ev Evidence) error {
	client := fgtClientID(p.c.org)
	want := strings.Join(fgeScopes, " ")
	form := url.Values{"grant_type": {"client_credentials"}, "client_id": {client}, "scope": {want}}
	var t fgtTokens
	if _, err := poll(ctx, p.fx.wait, p.fx.every, func() (bool, string, error) {
		var detail string
		t, detail = p.token(ctx, form)
		return detail == "", detail, nil
	}); err != nil {
		return fmt.Errorf("no client-credentials token with the scopes %s from Keycloak for %s: %w", want, client, err)
	}
	c, err := p.checkAT(t.Access)
	if err != nil {
		return err
	}
	scope, _ := c["scope"].(string)
	for _, s := range fgeScopes {
		if !slices.Contains(strings.Fields(scope), s) {
			return fmt.Errorf("the access token has the scope %q, want it to contain %s", scope, want)
		}
	}
	p.eventsAT, p.clientAT = t.Access, t.Access
	ev["client"], ev["scope"] = client, scope
	return nil
}

type fgeSubscription struct {
	Data struct {
		ID         string   `json:"EventSubscriptionId"`
		Version    string   `json:"Version"`
		EventTypes []string `json:"EventTypes"`
	} `json:"Data"`
	Links struct {
		Self string `json:"Self"`
	} `json:"Links"`
}

// subscribe creates the subscription of the partner to the resource update events, signed
// with the run's realm key. It names no callback: the events are polled.
func (p *fgeRun) subscribe(ctx context.Context, ev Evidence) error {
	p.body = []byte(`{"Data":{"Version":"4.0","EventTypes":["` + fgeType + `"]}}`)
	var res fgtResponse
	// fingate may still hold the key set it read before this run's key was published.
	if _, err := poll(ctx, p.fx.wait, p.fx.every, func() (bool, string, error) {
		var err error
		res, err = p.call(ctx, fgeSubs, p.body, fgpRandom(), fgpTAN)
		if err != nil {
			return false, err.Error(), nil
		}
		if res.status == http.StatusBadRequest && strings.Contains(string(res.body), "the signature of the request is refused") {
			return false, "fingate does not yet know the key of the run: " + fgtHint(res.body), nil
		}
		return true, "", nil
	}); err != nil {
		return fmt.Errorf("fingate never accepted the signature of the run's key: %w", err)
	}
	if res.status != http.StatusCreated {
		return fmt.Errorf("the subscription answered HTTP %d, want 201: %s", res.status, fgtHint(res.body))
	}
	var s fgeSubscription
	if err := json.Unmarshal(res.body, &s); err != nil {
		return errors.New("the subscription answer is not JSON")
	}
	id := s.Data.ID
	switch {
	case !strings.HasPrefix(id, "sub-"):
		return fmt.Errorf("the subscription is named %q, want the prefix sub-", id)
	case s.Data.Version != "4.0":
		return fmt.Errorf("the subscription has the version %q, want 4.0", s.Data.Version)
	case !slices.Equal(s.Data.EventTypes, []string{fgeType}):
		return fmt.Errorf("the subscription names the event types %q, want only %s", s.Data.EventTypes, fgeType)
	case s.Links.Self != p.audience+fgeSubs+"/"+id:
		return fmt.Errorf("the subscription links Self %q, want %q", s.Links.Self, p.audience+fgeSubs+"/"+id)
	}
	if err := p.signed(res); err != nil {
		return err
	}
	p.sub = id
	ev["subscription"] = id
	return nil
}

func (p *fgeRun) again(ctx context.Context, ev Evidence) error {
	res, err := p.call(ctx, fgeSubs, p.body, fgpRandom(), fgpTAN)
	if err != nil {
		return err
	}
	if res.status != http.StatusConflict {
		return fmt.Errorf("a second subscription answered HTTP %d, want 409: %s", res.status, fgtHint(res.body))
	}
	ev["status"] = res.status
	return nil
}

// pollEvents polls the events of the partner with the events token and returns the
// security event tokens of the answer by their jti.
func (p *fgeRun) pollEvents(ctx context.Context, body []byte) (map[string]string, error) {
	res, err := p.fingate(ctx, http.MethodPost, p.audience+fgeEvents, "Bearer "+p.eventsAT, body)
	if err != nil {
		return nil, err
	}
	if res.status != http.StatusOK {
		return nil, fmt.Errorf("the poll answered HTTP %d, want 200: %s", res.status, fgtHint(res.body))
	}
	if mt := res.header.Get("Content-Type"); !strings.HasPrefix(mt, "application/json") {
		return nil, fmt.Errorf("the poll answered the media type %q, want application/json", mt)
	}
	var out struct {
		Sets map[string]string `json:"sets"`
	}
	if err := json.Unmarshal(res.body, &out); err != nil {
		return nil, errors.New("the poll answer is not JSON")
	}
	return out.Sets, nil
}

type fgeSubjectOf struct {
	Type string `json:"subject_type"`
	RID  string `json:"http://openbanking.org.uk/rid"`
	RTY  string `json:"http://openbanking.org.uk/rty"`
	RLK  []struct {
		Version string `json:"version"`
		Link    string `json:"link"`
	} `json:"http://openbanking.org.uk/rlk"`
}

type fgeClaims struct {
	Iss    string   `json:"iss"`
	Aud    string   `json:"aud"`
	Jti    string   `json:"jti"`
	Txn    string   `json:"txn"`
	Sub    string   `json:"sub"`
	Iat    *float64 `json:"iat"`
	Toe    *float64 `json:"toe"`
	Events map[string]struct {
		Subject fgeSubjectOf `json:"subject"`
	} `json:"events"`
}

// readSET verifies the security event token set polled under jti: a compact JWS signed
// PS256 with fingate's transit key, issued by the host of the installation to the partner,
// with one resource update event whose subject links the resource the token names in sub.
func (p *fgeRun) readSET(jti, set string) (fgeClaims, fgeSubjectOf, error) {
	var c fgeClaims
	parts := strings.Split(set, ".")
	if len(parts) != 3 {
		return c, fgeSubjectOf{}, fmt.Errorf("the event %s is not a compact JWS", jti)
	}
	head, err1 := base64.RawURLEncoding.DecodeString(parts[0])
	claims, err2 := base64.RawURLEncoding.DecodeString(parts[1])
	sig, err3 := base64.RawURLEncoding.DecodeString(parts[2])
	if errors.Join(err1, err2, err3) != nil {
		return c, fgeSubjectOf{}, fmt.Errorf("the event %s is not base64url", jti)
	}
	var h struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
		Typ string `json:"typ"`
	}
	if json.Unmarshal(head, &h) != nil || h.Alg != "PS256" || h.Kid != fgpKid || h.Typ != "JWT" {
		return c, fgeSubjectOf{}, fmt.Errorf("the event %s has the header %s, want alg PS256, kid %s and typ JWT", jti, head, fgpKid)
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if rsa.VerifyPSS(p.bank, crypto.SHA256, sum[:], sig, &rsa.PSSOptions{SaltLength: rsa.PSSSaltLengthEqualsHash}) != nil {
		return c, fgeSubjectOf{}, fmt.Errorf("the signature of the event %s does not verify with the public key of %s", jti, fgpKey)
	}
	if json.Unmarshal(claims, &c) != nil {
		return c, fgeSubjectOf{}, fmt.Errorf("the claims of the event %s are not a JSON object with a single aud", jti)
	}
	e, ok := c.Events[fgeType]
	s := e.Subject
	switch {
	case c.Iss != p.host:
		return c, s, fmt.Errorf("the event %s is issued by %q, want %s", jti, c.Iss, p.host)
	case c.Aud != fgtClientID(p.c.org):
		return c, s, fmt.Errorf("the event %s is addressed to %q, want %s", jti, c.Aud, fgtClientID(p.c.org))
	case c.Jti != jti || c.Txn != jti:
		return c, s, fmt.Errorf("the event polled as %s names the jti %q and the txn %q", jti, c.Jti, c.Txn)
	case c.Iat == nil || c.Toe == nil:
		return c, s, fmt.Errorf("the event %s names no iat or no toe", jti)
	case !ok || len(c.Events) != 1:
		return c, s, fmt.Errorf("the event %s does not hold exactly one event of the type %s", jti, fgeType)
	case s.Type != fgeSubject:
		return c, s, fmt.Errorf("the event %s has the subject type %q, want %s", jti, s.Type, fgeSubject)
	case len(s.RLK) != 1 || s.RLK[0].Version != fgeVersion || s.RLK[0].Link != c.Sub:
		return c, s, fmt.Errorf("the event %s links %+v, want one link of version %s to its sub %s", jti, s.RLK, fgeVersion, c.Sub)
	}
	return c, s, nil
}

// event polls until the event of the authorised consent is returned, and checks every
// event returned on the way.
func (p *fgeRun) event(ctx context.Context, ev Evidence) error {
	link := p.audience + fgeAAC + url.PathEscape(p.fgtRun.consent)
	if _, err := poll(ctx, p.fx.wait, p.fx.every, func() (bool, string, error) {
		sets, err := p.pollEvents(ctx, []byte(`{"maxEvents":50,"returnImmediately":true}`))
		if err != nil {
			return false, err.Error(), nil
		}
		for jti, set := range sets {
			c, s, err := p.readSET(jti, set)
			if err != nil {
				return false, "", err
			}
			if s.RID != p.fgtRun.consent {
				continue
			}
			if s.RTY != fgeRTY || c.Sub != link {
				return false, "", fmt.Errorf("the event %s of the consent names the type %q and the link %q, want %s and %s", jti, s.RTY, c.Sub, fgeRTY, link)
			}
			p.jti = jti
			return true, "", nil
		}
		return false, fmt.Sprintf("%d events polled, none of the consent %s", len(sets), p.fgtRun.consent), nil
	}); err != nil {
		return fmt.Errorf("polling never returned the event of the consent %s: %w", p.fgtRun.consent, err)
	}
	ev["jti"], ev["link"] = p.jti, link
	return nil
}

func (p *fgeRun) ack(ctx context.Context, ev Evidence) error {
	body, err := json.Marshal(map[string]any{"returnImmediately": true, "ack": []string{p.jti}})
	if err != nil {
		return err
	}
	if _, err := p.pollEvents(ctx, body); err != nil {
		return fmt.Errorf("acknowledging the event %s: %w", p.jti, err)
	}
	sets, err := p.pollEvents(ctx, []byte(`{"returnImmediately":true}`))
	if err != nil {
		return err
	}
	if _, ok := sets[p.jti]; ok {
		return fmt.Errorf("the event %s is returned again after its acknowledgement", p.jti)
	}
	ev["acknowledged"] = p.jti
	return nil
}
