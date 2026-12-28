package auth

// session_rules.go: what a correctly signed token must say about itself
// before the API takes it for a session.
//
// Two keys sign tokens that reach this API, and each signs more than
// sessions. The API's own signer also signs hand-over tokens, calls to a
// parent and the answers of its OpenID provider; the realm's keys sign the
// tokens of every client of the realm. A valid signature therefore names the
// signer, not the purpose. The rules below name the purpose: one rule for
// each key, and each refuses what it does not name.

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

const (
	// TypSession is the claim typ of a session the API's own signer issued.
	TypSession = "session"
	// typAgent is the claim typ of an agent token (agenttoken.Typ).
	typAgent = "agent"
	// typAccess is the claim typ of an access token of the realm. An ID
	// token says "ID" and a refresh token "Refresh".
	typAccess = "Bearer"
	// audienceAPI is the audience of an agent token that may call this API
	// (agenttoken.AudienceAPI).
	audienceAPI = "catalyst-api"
	// ownerSessionLifetime is the longest life of an owner session that
	// names no kind; see operatorOwnerSession.
	ownerSessionLifetime = 2 * time.Hour
)

// stamp is what a token says about its issue: who issued it, for whom, as
// what kind and until when.
type stamp struct {
	Issuer   string          `json:"iss"`
	Kind     string          `json:"typ"`
	Client   string          `json:"azp"`
	Audience json.RawMessage `json:"aud"`
	Purpose  json.RawMessage `json:"purpose"`
	IssuedAt int64           `json:"iat"`
	Expires  int64           `json:"exp"`

	// ID names the token, RealmSession the sign-in server's session of a
	// realm token: what the record of ended sessions knows a session by.
	ID           string `json:"jti"`
	RealmSession string `json:"sid"`
	Subject      string `json:"sub"`

	Email       string      `json:"email"`
	Tier        string      `json:"tier"`
	RealmAccess RealmAccess `json:"realm_access"`

	// Whom the session was given to; see Person.
	CodeUser      string `json:"pin_uid"`
	HandoverUser  string `json:"keycloak_uid"`
	SovereignTier string `json:"sovereign_tier"`
	Support       bool   `json:"support_session"`
	InitiatedBy   string `json:"initiated_by"`
}

// readStamp reads the stamp of a compact JWT. It verifies no signature.
func readStamp(rawToken string) (stamp, error) {
	var s stamp
	parts := strings.Split(rawToken, ".")
	if len(parts) != 3 {
		return s, fmt.Errorf("auth: malformed JWT (expected 3 parts, got %d)", len(parts))
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return s, fmt.Errorf("auth: decode JWT payload: %w", err)
	}
	if err := json.Unmarshal(payload, &s); err != nil {
		return s, fmt.Errorf("auth: parse JWT payload: %w", err)
	}
	return s, nil
}

// alive refuses a token that states no expiry and one that is expired.
func (s stamp) alive(now time.Time) error {
	if s.Expires <= 0 {
		return errors.New("auth: the token states no expiry")
	}
	if !now.Before(time.Unix(s.Expires, 0)) {
		return fmt.Errorf("auth: JWT expired at %s", time.Unix(s.Expires, 0))
	}
	return nil
}

// issuedBy tells whether the token names one of the issuers. An empty
// configured issuer matches nothing: what is not configured is refused.
func (s stamp) issuedBy(issuers ...string) bool {
	got := strings.TrimRight(s.Issuer, "/")
	return got != "" && slices.ContainsFunc(issuers, func(want string) bool {
		return strings.TrimRight(want, "/") == got
	})
}

// ownSession is the rule for a session of the API's own signer: its own
// issuer, the kind "session" and an expiry.
func (s stamp) ownSession(issuer string, now time.Time) error {
	if err := s.alive(now); err != nil {
		return err
	}
	if !s.issuedBy(issuer) {
		return fmt.Errorf("auth: the token's issuer %q is not this API", s.Issuer)
	}
	if s.Kind == TypSession || s.operatorOwnerSession() {
		return nil
	}
	return fmt.Errorf("auth: a token of the kind %q is not a session", s.Kind)
}

// operatorOwnerSession names the one session without a kind that is
// accepted: the short owner session that the platform's operator tools sign
// with this installation's own key. It carries an email, the tier and the
// realm role of an owner, no audience and no purpose, and lives at most
// ownerSessionLifetime. No other token of the signer has that shape. A tool
// that stamps the kind "session" does not need this rule.
func (s stamp) operatorOwnerSession() bool {
	return s.Kind == "" && len(s.Audience) == 0 && len(s.Purpose) == 0 &&
		s.Email != "" && s.Tier == "owner" &&
		slices.Contains(s.RealmAccess.Roles, "catalyst-owner") &&
		s.IssuedAt > 0 && s.Expires > s.IssuedAt &&
		s.Expires-s.IssuedAt <= int64(ownerSessionLifetime/time.Second)
}

// ownToken is ownSession, and the agent token that names this API among its
// audiences (docs/contracts/model-contract.md section 2).
func (s stamp) ownToken(issuer string, now time.Time) error {
	if s.Kind != typAgent {
		return s.ownSession(issuer, now)
	}
	if err := s.alive(now); err != nil {
		return err
	}
	if !s.issuedBy(issuer) {
		return fmt.Errorf("auth: the token's issuer %q is not this API", s.Issuer)
	}
	if !slices.Contains(audienceOf(s.Audience), audienceAPI) {
		return errors.New("auth: the agent token is not meant for this API")
	}
	return nil
}

// realmToken is the rule for a token signed by the realm: the configured
// realm, an access token, issued to the console's own client, with an expiry.
func (s stamp) realmToken(issuers []string, client string, now time.Time) error {
	if err := s.alive(now); err != nil {
		return err
	}
	if !s.issuedBy(issuers...) {
		return fmt.Errorf("auth: the token's issuer %q is not the configured realm", s.Issuer)
	}
	if s.Kind != typAccess {
		return fmt.Errorf("auth: a realm token of the kind %q is not an access token", s.Kind)
	}
	if client == "" || s.Client != client {
		return fmt.Errorf("auth: the token was issued to the client %q, not to the console", s.Client)
	}
	return nil
}

// CheckOwnSession refuses a token of the API's own signer that is not a
// session of issuer. The caller has verified the signature.
func CheckOwnSession(rawToken, issuer string) error {
	s, err := readStamp(rawToken)
	if err != nil {
		return err
	}
	return s.ownSession(issuer, time.Now())
}
