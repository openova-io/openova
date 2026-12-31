// Package sessions says which signed tokens are sessions of an installation.
// The control-plane API and every service that takes a session itself ask the
// same Verifier, so a token is a session everywhere or nowhere.
package sessions

// rules.go: what a correctly signed token must say about itself before it is
// taken for a session.
//
// Two keys sign tokens that reach a service, and each signs more than
// sessions. The control-plane API's own signer also signs hand-over tokens,
// calls to a parent and the answers of its OpenID provider; the realm's keys
// sign the tokens of every client of the realm. A valid signature therefore
// names the signer, not the purpose. The rules below name the purpose: one
// rule for each key, and each refuses what it does not name.

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/openova-io/openova/core/services/shared/endedsessions"
)

const (
	// TypSession is the claim typ of a session the API's own signer issued.
	TypSession = "session"
	// typAgent is the claim typ of an agent token (agenttoken.Typ).
	typAgent = "agent"
	// TypAccess is the claim typ of an access token of the realm. An ID
	// token says "ID" and a refresh token "Refresh".
	TypAccess = "Bearer"
	// audienceAPI is the audience of an agent token that may call the control-plane API
	// (agenttoken.AudienceAPI).
	audienceAPI = "catalyst-api"
	// ownerSessionLifetime is the longest life of an owner session that
	// names no kind; see operatorOwnerSession.
	ownerSessionLifetime = 2 * time.Hour
)

// Stamp is what a token says about its issue: who issued it, for whom, as
// what kind and until when.
type Stamp struct {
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

	Email       string `json:"email"`
	Tier        string `json:"tier"`
	RealmAccess struct {
		Roles []string `json:"roles"`
	} `json:"realm_access"`
}

// ReadStamp reads the stamp of a compact JWT. It verifies no signature.
func ReadStamp(rawToken string) (Stamp, error) {
	var s Stamp
	err := ReadClaims(rawToken, &s)
	return s, err
}

// ReadClaims decodes the payload of a compact JWT into claims, a pointer to a
// struct (which may embed Stamp). It verifies no signature.
func ReadClaims(rawToken string, claims any) error {
	parts := strings.Split(rawToken, ".")
	if len(parts) != 3 {
		return fmt.Errorf("sessions: malformed JWT (expected 3 parts, got %d)", len(parts))
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return fmt.Errorf("sessions: decode JWT payload: %w", err)
	}
	if err := json.Unmarshal(payload, claims); err != nil {
		return fmt.Errorf("sessions: parse JWT payload: %w", err)
	}
	return nil
}

// alive refuses a token that states no expiry and one that is expired.
func (s Stamp) alive(now time.Time) error {
	if s.Expires <= 0 {
		return errors.New("sessions: the token states no expiry")
	}
	if !now.Before(time.Unix(s.Expires, 0)) {
		return fmt.Errorf("sessions: JWT expired at %s", time.Unix(s.Expires, 0))
	}
	return nil
}

// issuedBy tells whether the token names one of the issuers. An empty
// configured issuer matches nothing: what is not configured is refused.
func (s Stamp) issuedBy(issuers ...string) bool {
	got := strings.TrimRight(s.Issuer, "/")
	return got != "" && slices.ContainsFunc(issuers, func(want string) bool {
		return strings.TrimRight(want, "/") == got
	})
}

// ownSession is the rule for a session of the API's own signer: its own
// issuer, the kind "session" and an expiry.
func (s Stamp) ownSession(issuer string, now time.Time) error {
	if err := s.alive(now); err != nil {
		return err
	}
	if !s.issuedBy(issuer) {
		return fmt.Errorf("sessions: the token's issuer %q is not the control-plane API", s.Issuer)
	}
	if s.Kind == TypSession || s.operatorOwnerSession() {
		return nil
	}
	return fmt.Errorf("sessions: a token of the kind %q is not a session", s.Kind)
}

// operatorOwnerSession names the one session without a kind that is
// accepted: the short owner session that the platform's operator tools sign
// with this installation's own key. It carries an email, the tier and the
// realm role of an owner, no audience and no purpose, and lives at most
// ownerSessionLifetime. No other token of the signer has that shape. A tool
// that stamps the kind "session" does not need this rule.
func (s Stamp) operatorOwnerSession() bool {
	return s.Kind == "" && len(s.Audience) == 0 && len(s.Purpose) == 0 &&
		s.Email != "" && s.Tier == "owner" &&
		slices.Contains(s.RealmAccess.Roles, "catalyst-owner") &&
		s.IssuedAt > 0 && s.Expires > s.IssuedAt &&
		s.Expires-s.IssuedAt <= int64(ownerSessionLifetime/time.Second)
}

// ownToken is ownSession, and the agent token that names this API among its
// audiences (docs/contracts/model-contract.md section 2).
func (s Stamp) ownToken(issuer string, now time.Time) error {
	if s.Kind != typAgent {
		return s.ownSession(issuer, now)
	}
	if err := s.alive(now); err != nil {
		return err
	}
	if !s.issuedBy(issuer) {
		return fmt.Errorf("sessions: the token's issuer %q is not the control-plane API", s.Issuer)
	}
	if !slices.Contains(Audience(s.Audience), audienceAPI) {
		return errors.New("sessions: the agent token is not meant for the control-plane API")
	}
	return nil
}

// realmToken is the rule for a token signed by the realm: the configured
// realm, an access token, issued to the console's own client, with an expiry.
func (s Stamp) realmToken(issuers []string, client string, now time.Time) error {
	if err := s.alive(now); err != nil {
		return err
	}
	if !s.issuedBy(issuers...) {
		return fmt.Errorf("sessions: the token's issuer %q is not the configured realm", s.Issuer)
	}
	if s.Kind != TypAccess {
		return fmt.Errorf("sessions: a realm token of the kind %q is not an access token", s.Kind)
	}
	if client == "" || s.Client != client {
		return fmt.Errorf("sessions: the token was issued to the client %q, not to the console", s.Client)
	}
	return nil
}

// CheckOwnSession refuses a token of the API's own signer that is not a
// session of issuer. The caller has verified the signature.
func CheckOwnSession(rawToken, issuer string) error {
	s, err := ReadStamp(rawToken)
	if err != nil {
		return err
	}
	return s.ownSession(issuer, time.Now())
}

// Audience reads the claim aud: one string or a list of strings. Any other
// shape gives no audience, and an agent token without one is refused.
func Audience(raw json.RawMessage) []string {
	var one string
	if json.Unmarshal(raw, &one) == nil && one != "" {
		return []string{one}
	}
	var many []string
	if json.Unmarshal(raw, &many) == nil && len(many) > 0 {
		return many
	}
	return nil
}

// EndedSession names the session of a stamp for the record of ended sessions.
//
// A realm token is named by the sign-in server's session (sid): its refresh
// gives a new token of the same session, and ending one token must end them
// all, so its entry is kept for the longest life of a session. A session that
// began with a sign-in at the Organization services carries that sign-in's id
// (see AuthOrgHandover of the control-plane API) and is one with it: ending
// either ends both, for as long as the sign-in's refresh token lives. Any other
// token is named by its id (jti), and one without an id by its own digest.
func (s Stamp) EndedSession(rawToken string) endedsessions.Session {
	session := endedsessions.Session{
		Persons: []string{s.Email, s.Subject},
		Expires: time.Unix(s.Expires, 0),
	}
	if s.IssuedAt > 0 {
		session.IssuedAt = time.Unix(s.IssuedAt, 0)
	}
	switch {
	case s.Kind == TypAccess && s.RealmSession != "":
		session.ID = endedsessions.SignIn(s.RealmSession)
		session.Expires = time.Now().Add(endedsessions.Lifetime)
	case s.Kind == TypSession && s.RealmSession != "":
		session.ID = endedsessions.SignIn(s.RealmSession)
		session.Expires = time.Now().Add(endedsessions.SignInLife)
	case s.ID != "":
		session.ID = "jti:" + s.ID
	default:
		sum := sha256.Sum256([]byte(rawToken))
		session.ID = "token:" + hex.EncodeToString(sum[:])
	}
	return session
}

// CheckNotEnded asks the record whether the session of rawToken was ended. The
// caller has verified the token.
func CheckNotEnded(ctx context.Context, record *endedsessions.Record, rawToken string) error {
	s, err := ReadStamp(rawToken)
	if err != nil {
		return err
	}
	return record.Check(ctx, s.EndedSession(rawToken))
}
