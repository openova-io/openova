package auth

// An agent token is the token catalyst-api issues to an agent of an Organization for the
// platform's tool servers. It is accepted when every check holds, in this order:
//
//	format       as for a realm token
//	algorithm    the header's alg is RS256
//	signature    the header's kid names a key of catalyst-api's key set and is the RFC 7638
//	             thumbprint of that key, and the signature verifies with it
//	type         the claim typ is "agent"
//	issuer       iss equals the configured agent issuer, https://console.<Sovereign domain>
//	audience     aud, a string or a list, contains AgentAudience
//	expiry       exp is present and in the future
//	not-before   nbf, when present, is a number and not in the future
//	organization org_id is the Organization cortex serves
//	agent        agent is a name of 2 to 63 lower-case letters, digits and hyphens
//	acting       acting_person, when present, names an email and the tier admin
//	standing     of a token with acting_person: catalyst-api, asked at every call (URLStanding),
//	             says that the person still holds a role such a token is issued for
//
// The principals of an accepted token: an agent that acts for a person reads what that person
// reads as a member, user:<email in lower case> and org:members; any other agent is the
// principal agent:<org_id>/<agent> only. Agent tokens carry no groups.

import (
	"context"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"regexp"
	"strings"
	"time"
)

// AgentAudience is the value the aud claim of an agent token for a platform tool server contains.
const AgentAudience = "platform-tools"

var (
	agentName = regexp.MustCompile(`^[a-z][a-z0-9-]{1,62}$`)
	slug      = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	// personEmail is the form catalyst-api writes into acting_person.email (agenttoken's personEmail).
	personEmail = regexp.MustCompile(`^[^@\s]{1,64}@[^@\s]{1,189}$`)
)

// AgentConfig configures an AgentChecker.
type AgentConfig struct {
	Issuer       string           // catalyst-api's agent token issuer, an https address
	Organization string           // the slug of the Organization cortex serves
	Keys         KeySource        // catalyst-api's key set
	Standing     Standing         // asked at every call of a token that acts for a person
	Now          func() time.Time // nil: time.Now
}

// AgentChecker checks agent tokens. It is safe for concurrent use.
type AgentChecker struct {
	c        *Checker
	org      string
	standing Standing
}

// NewAgent checks the configuration and returns an AgentChecker.
func NewAgent(cfg AgentConfig) (*AgentChecker, error) {
	if !slug.MatchString(cfg.Organization) {
		return nil, fmt.Errorf("auth: Organization %q is not a slug", cfg.Organization)
	}
	if cfg.Standing == nil {
		return nil, errors.New("auth: nothing says whether the person of an agent token still holds a role")
	}
	c, err := New(Config{Issuer: cfg.Issuer, Keys: cfg.Keys, Now: cfg.Now})
	if err != nil {
		return nil, err
	}
	return &AgentChecker{c: c, org: cfg.Organization, standing: cfg.Standing}, nil
}

// URLKeySource reads the key set at address.
func URLKeySource(client *http.Client, address string) KeySource {
	return func(ctx context.Context) ([]byte, error) { return get(ctx, client, address) }
}

// KeyID returns the RFC 7638 thumbprint of key: SHA-256 of {"e":..,"kty":"RSA","n":..},
// base64url without padding. catalyst-api writes it as the kid of an agent token.
func KeyID(key *rsa.PublicKey) string {
	n := base64.RawURLEncoding.EncodeToString(key.N.Bytes())
	e := base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes())
	sum := sha256.Sum256([]byte(`{"e":"` + e + `","kty":"RSA","n":"` + n + `"}`))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// Check applies the checks in order and returns the caller of an accepted agent token.
func (a *AgentChecker) Check(ctx context.Context, compact string) (Caller, error) {
	raw, key, kid, err := a.c.signed(ctx, compact, []string{"RS256"})
	if err != nil {
		return Caller{}, err
	}
	if k, ok := key.(*rsa.PublicKey); !ok || KeyID(k) != kid {
		return Caller{}, fail("signature", "key %q is not named by its RFC 7638 thumbprint", kid)
	}
	var typ string
	if claim(raw, "typ", &typ) != nil || typ != "agent" {
		return Caller{}, fail("type", "typ %q is not agent", typ)
	}
	if err := a.c.registered(raw, AgentAudience); err != nil {
		return Caller{}, err
	}
	if _, present := raw["nbf"]; present {
		if nbf, ok := date(raw, "nbf"); !ok || a.c.cfg.Now().Before(nbf) {
			return Caller{}, fail("not-before", "nbf is not a number or is in the future")
		}
	}
	var org, agent string
	if claim(raw, "org_id", &org) != nil || org != a.org {
		return Caller{}, fail("organization", "org_id %q is not the Organization %q", org, a.org)
	}
	if claim(raw, "agent", &agent) != nil || !agentName.MatchString(agent) {
		return Caller{}, fail("agent", "agent %q is not an agent name", agent)
	}
	subject := "agent:" + org + "/" + agent
	if _, present := raw["acting_person"]; !present {
		return Caller{Subject: subject, Principals: []string{subject}}, nil
	}
	var person struct {
		Email string `json:"email"`
		Tier  string `json:"tier"`
	}
	if claim(raw, "acting_person", &person) != nil || !personEmail.MatchString(person.Email) || person.Tier != "admin" {
		return Caller{}, fail("acting", "acting_person must name an email and the tier admin")
	}
	if err := a.standing(ctx, compact); err != nil {
		return Caller{}, fail("standing", "the token does not stand now: %v", err)
	}
	return Caller{Subject: subject, Principals: []string{"user:" + strings.ToLower(person.Email), "org:members"}}, nil
}
