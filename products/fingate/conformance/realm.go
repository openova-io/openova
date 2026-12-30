package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

// The names of one run. The suite reaches Keycloak and the resource server under these names; the
// workflow points them at the runner.
const (
	realmName      = "conformance"
	namespace      = "conformance"
	partnerID      = "suite"
	resourceHost   = "rs.fingate.test"
	ledgerHost     = "ledger.fingate.test"
	ssoBase        = "https://sso.fingate.test:9443"
	issuer         = ssoBase + "/realms/" + realmName
	resourceBase   = "https://" + resourceHost + ":7443"
	suiteBase      = "https://nginx:8443"
	thirdPartyRole = "open-banking-third-party"
)

// realmProfile is the realm profile of the chart (platform/keycloak/chart/templates/
// fapi-realm-profile.yaml): the client profiles and policies and the browser flow.
type realmProfile struct {
	ClientProfiles json.RawMessage
	ClientPolicies json.RawMessage
	BrowserFlow    flowDoc
}

// flowDoc is the browser flow of the profile: steps that name an authenticator or a sub-flow.
type flowDoc struct {
	Alias       string     `json:"alias"`
	Description string     `json:"description"`
	Steps       []flowStep `json:"steps"`
}

type flowStep struct {
	Flow          string     `json:"flow"`
	Authenticator string     `json:"authenticator"`
	Requirement   string     `json:"requirement"`
	Steps         []flowStep `json:"steps"`
}

var blockRE = regexp.MustCompile(`^  ([a-z-]+\.json): \|$`)

// parseProfile reads the three JSON documents out of the ConfigMap template of the profile. A
// document is the block of lines indented by four spaces under its key.
func parseProfile(raw []byte) (*realmProfile, error) {
	blocks := map[string]*strings.Builder{}
	var cur *strings.Builder
	for _, line := range strings.Split(string(raw), "\n") {
		if m := blockRE.FindStringSubmatch(line); m != nil {
			cur = &strings.Builder{}
			blocks[m[1]] = cur
			continue
		}
		switch {
		case cur == nil:
		case strings.HasPrefix(line, "    "):
			cur.WriteString(line[4:] + "\n")
		case strings.TrimSpace(line) == "":
			cur.WriteString("\n")
		default:
			cur = nil
		}
	}
	doc := func(key string) ([]byte, error) {
		b, ok := blocks[key]
		if !ok {
			return nil, fmt.Errorf("realm profile: no %s", key)
		}
		if !json.Valid([]byte(b.String())) {
			return nil, fmt.Errorf("realm profile: %s is not JSON", key)
		}
		return []byte(b.String()), nil
	}
	p := &realmProfile{}
	var err error
	if p.ClientProfiles, err = doc("client-profiles.json"); err != nil {
		return nil, err
	}
	if p.ClientPolicies, err = doc("client-policies.json"); err != nil {
		return nil, err
	}
	flow, err := doc("browser-flow.json")
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(flow))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p.BrowserFlow); err != nil {
		return nil, fmt.Errorf("realm profile: browser-flow.json: %w", err)
	}
	if p.BrowserFlow.Alias == "" || len(p.BrowserFlow.Steps) == 0 {
		return nil, fmt.Errorf("realm profile: browser-flow.json has no alias or no steps")
	}
	return p, nil
}

var requirements = map[string]bool{"REQUIRED": true, "ALTERNATIVE": true, "CONDITIONAL": true, "DISABLED": true}

// flows converts the browser flow into the authentication flows of a realm import: the flow
// itself, top level, and each sub-flow, not top level; an execution's priority is its position.
func (d flowDoc) flows() ([]map[string]any, error) {
	var out []map[string]any
	seen := map[string]bool{}
	var add func(alias, description string, top bool, steps []flowStep) error
	add = func(alias, description string, top bool, steps []flowStep) error {
		if seen[alias] {
			return fmt.Errorf("browser flow: the flow %q is named twice", alias)
		}
		seen[alias] = true
		executions := []map[string]any{}
		var subs []flowStep
		for i, s := range steps {
			if !requirements[s.Requirement] {
				return fmt.Errorf("browser flow %q: step %d has the requirement %q", alias, i, s.Requirement)
			}
			e := map[string]any{"requirement": s.Requirement, "priority": 10 * (i + 1), "userSetupAllowed": false}
			switch {
			case s.Flow != "" && s.Authenticator == "" && len(s.Steps) > 0:
				e["authenticatorFlow"] = true
				e["flowAlias"] = s.Flow
				subs = append(subs, s)
			case s.Authenticator != "" && s.Flow == "" && len(s.Steps) == 0:
				e["authenticatorFlow"] = false
				e["authenticator"] = s.Authenticator
			default:
				return fmt.Errorf("browser flow %q: step %d names neither one authenticator nor one sub-flow with steps", alias, i)
			}
			executions = append(executions, e)
		}
		out = append(out, map[string]any{"alias": alias, "description": description, "providerId": "basic-flow",
			"topLevel": top, "builtIn": false, "authenticationExecutions": executions})
		for _, s := range subs {
			if err := add(s.Flow, "", false, s.Steps); err != nil {
				return err
			}
		}
		return nil
	}
	if err := add(d.Alias, d.Description, true, d.Steps); err != nil {
		return nil, err
	}
	return out, nil
}

// suiteApp is one application of the suite's partner: a Keycloak client, a registrar row and a
// client of a plan's configuration.
type suiteApp struct {
	App        string            // the application's identifier
	ClientID   string            // registrar.ClientID of the application
	Auth       string            // tls_client_auth or private_key_jwt
	Alias      string            // the suite alias of the plans that use it
	Thumbprint string            // token.Thumbprint of its certificate
	PublicJWK  map[string]string // the key that signs its request objects and assertions
	PrivateJWK map[string]string
	CertPEM    string
	KeyPEM     string
}

func (a suiteApp) redirectURI() string { return suiteBase + "/test/a/" + a.Alias + "/callback" }

// realmUser is a customer of the sandbox ledger, signing in with a password.
type realmUser struct {
	Name, Password string
}

// clientRep is the Keycloak client of one application: the representation the organization
// controller writes for a partner client, with what the suite needs on top (each addition is a
// line of docs/ledger/plan/found/PRD-505.md).
func clientRep(a suiteApp) (map[string]any, error) {
	jwks, err := json.Marshal(map[string]any{"keys": []map[string]string{a.PublicJWK}})
	if err != nil {
		return nil, err
	}
	auth := "client-x509"
	if a.Auth == "private_key_jwt" {
		auth = "client-jwt"
	}
	return map[string]any{
		"clientId":                  a.ClientID,
		"name":                      a.ClientID,
		"enabled":                   true,
		"protocol":                  "openid-connect",
		"publicClient":              false,
		"bearerOnly":                false,
		"consentRequired":           false,
		"standardFlowEnabled":       true,
		"implicitFlowEnabled":       true, // the suite asks for code id_token
		"directAccessGrantsEnabled": false,
		"serviceAccountsEnabled":    true, // the suite's client-credentials call of openbanking_uk
		"fullScopeAllowed":          false,
		"redirectUris":              []string{a.redirectURI()},
		"webOrigins":                []string{},
		"clientAuthenticatorType":   auth,
		"defaultClientScopes":       []string{"basic", "acr", "accounts"},
		"optionalClientScopes":      []string{},
		"attributes": map[string]string{
			"tls.client.certificate.bound.access.tokens": "true",
			"pkce.code.challenge.method":                 "S256",
			"require.pushed.authorization.requests":      "true",
			"oauth2.device.authorization.grant.enabled":  "false",
			"oidc.ciba.grant.enabled":                    "false",
			"access.token.lifespan":                      "300",
			"access.token.signed.response.alg":           "PS256",
			"id.token.signed.response.alg":               "PS256",
			"request.object.signature.alg":               "PS256",
			"token.endpoint.auth.signing.alg":            "PS256",
			"x509.subjectdn":                             "CN=" + a.ClientID,
			"x509.allow.regex.pattern.comparison":        "false",
			"use.jwks.url":                               "false",
			"use.jwks.string":                            "true",
			"jwks.string":                                string(jwks),
			"openova.io/partner-client":                  "conformance",
		},
	}, nil
}

func scope(name string, inToken bool, mappers ...map[string]any) map[string]any {
	return map[string]any{"name": name, "protocol": "openid-connect",
		"attributes":      map[string]string{"include.in.token.scope": fmt.Sprint(inToken), "display.on.consent.screen": "false"},
		"protocolMappers": mappers}
}

func mapper(name, kind string, config map[string]string) map[string]any {
	return map[string]any{"name": name, "protocol": "openid-connect", "protocolMapper": kind, "config": config}
}

// buildRealm returns the realm import of one run.
func buildRealm(p *realmProfile, apps []suiteApp, users []realmUser) (map[string]any, error) {
	flows, err := p.BrowserFlow.flows()
	if err != nil {
		return nil, err
	}
	var profiles, policies any
	if err := json.Unmarshal(p.ClientProfiles, &profiles); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(p.ClientPolicies, &policies); err != nil {
		return nil, err
	}
	clients := []map[string]any{}
	roles := map[string]any{}
	for _, a := range apps {
		c, err := clientRep(a)
		if err != nil {
			return nil, err
		}
		clients = append(clients, c)
		roles[a.ClientID] = []map[string]any{{"name": thirdPartyRole, "clientRole": true}}
	}
	people := []map[string]any{}
	for _, u := range users {
		people = append(people, map[string]any{"username": u.Name, "enabled": true, "email": u.Name + "@fingate.test",
			"emailVerified": true, "firstName": u.Name, "lastName": "Customer",
			"credentials": []map[string]any{{"type": "password", "value": u.Password, "temporary": false}}})
	}
	key := func(name, alg, priority string) map[string]any {
		return map[string]any{"name": name, "providerId": "rsa-generated", "subComponents": map[string]any{},
			"config": map[string][]string{"priority": {priority}, "algorithm": {alg}, "keySize": {"2048"}}}
	}
	both := map[string]string{"access.token.claim": "true", "id.token.claim": "true", "introspection.token.claim": "true"}
	return map[string]any{
		"realm":                       realmName,
		"enabled":                     true,
		"sslRequired":                 "external",
		"defaultSignatureAlgorithm":   "PS256",
		"attributes":                  map[string]string{"parRequestUriLifespan": "10"},
		"clientProfiles":              profiles,
		"clientPolicies":              policies,
		"browserFlow":                 p.BrowserFlow.Alias,
		"authenticationFlows":         flows,
		"defaultDefaultClientScopes":  []string{"basic", "acr"},
		"defaultOptionalClientScopes": []string{},
		"clientScopes": []map[string]any{
			scope("basic", false,
				mapper("sub", "oidc-sub-mapper", map[string]string{"access.token.claim": "true", "introspection.token.claim": "true"}),
				mapper("auth_time", "oidc-usersessionmodel-note-mapper", map[string]string{"user.session.note": "AUTH_TIME",
					"claim.name": "auth_time", "jsonType.label": "long", "access.token.claim": "true", "id.token.claim": "true",
					"introspection.token.claim": "true"})),
			scope("acr", false, mapper("acr loa level", "oidc-acr-mapper", both)),
			scope("accounts", true,
				mapper("fingate audience", "oidc-audience-mapper", map[string]string{"included.custom.audience": "https://" + resourceHost,
					"access.token.claim": "true", "id.token.claim": "false", "introspection.token.claim": "true"}),
				mapper("open-banking consent", "fapi-consent-claim", map[string]string{"access.token.claim": "true", "id.token.claim": "true"})),
		},
		"clients":    clients,
		"roles":      map[string]any{"client": roles},
		"users":      people,
		"components": map[string]any{"org.keycloak.keys.KeyProvider": []map[string]any{key("rsa-ps256", "PS256", "200"), key("rsa-rs256", "RS256", "100")}},
	}, nil
}

// discoveryOverride is what Keycloak adds to its discovery document for the suite: the acr values
// of the openbanking_uk profile and the claims the consent step puts in the tokens.
func discoveryOverride() map[string]any {
	return map[string]any{
		"acr_values_supported": []string{"urn:openbanking:psd2:sca", "urn:openbanking:psd2:ca"},
		"claims_supported":     []string{"aud", "sub", "iss", "auth_time", "acr", "openbanking_intent_id"},
	}
}
