package auth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/openova-io/openova/core/services/shared/endedsessions"
)

// ErrSessionCheckUnavailable means that nobody can say whether the session was
// ended: the server's record of ended sessions cannot be read. The request is
// refused, but the session is not called invalid and its cookie stays.
var ErrSessionCheckUnavailable = endedsessions.ErrUnavailable

// endedSession names the session of a stamp for the record of ended sessions.
//
// A realm token is named by the sign-in server's session (sid): its refresh
// gives a new token of the same session, and ending one token must end them
// all, so its entry is kept for the longest life of a session. A session that
// began with a sign-in at the Organization services carries that sign-in's id
// (see AuthOrgHandover) and is one with it: ending either ends both, for as
// long as the sign-in's refresh token lives. Any other token
// is named by its id (jti), and one without an id by its own digest.
func (s stamp) endedSession(rawToken string) endedsessions.Session {
	session := endedsessions.Session{
		Persons: []string{s.Email, s.Subject},
		Expires: time.Unix(s.Expires, 0),
	}
	if s.IssuedAt > 0 {
		session.IssuedAt = time.Unix(s.IssuedAt, 0)
	}
	switch {
	case s.Kind == typAccess && s.RealmSession != "":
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
	s, err := readStamp(rawToken)
	if err != nil {
		return err
	}
	return record.Check(ctx, s.endedSession(rawToken))
}

// EndSessions ends every session that the request carries, on every replica: a
// browser of the console can hold two, the realm's token in the Authorization
// header and the session cookie. A token that is not a valid session (any
// more) has nothing to end. The error is ErrSessionCheckUnavailable when a
// session could not be ended because the record cannot be reached.
//
// The person's sessions at the sign-in server end too: they would sign the
// person in again without a word. That call is best effort (a log line says
// why it failed): the browser goes to the end-session address afterwards.
func (c *Config) EndSessions(r *http.Request) error {
	if c == nil {
		return nil
	}
	var failed error
	for _, raw := range c.sessionTokens(r) {
		_, err := c.ValidateToken(r.Context(), raw)
		if err == nil || errors.Is(err, ErrSessionCheckUnavailable) {
			c.endRealmSessions(r.Context(), raw)
		}
		if err == nil {
			err = c.endSession(r.Context(), raw)
		}
		if errors.Is(err, ErrSessionCheckUnavailable) {
			failed = err
		}
	}
	return failed
}

func (c *Config) endSession(ctx context.Context, rawToken string) error {
	s, err := readStamp(rawToken)
	if err != nil {
		return err
	}
	return c.Ended.End(ctx, s.endedSession(rawToken))
}

// realmSessionsTimeout bounds the sign-in server's part of a sign-out.
const realmSessionsTimeout = 4 * time.Second

func (c *Config) endRealmSessions(ctx context.Context, rawToken string) {
	s, err := readStamp(rawToken)
	if err != nil || s.Email == "" || c.EndRealmSessions == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, realmSessionsTimeout)
	defer cancel()
	if err := c.EndRealmSessions(ctx, s.Email); err != nil {
		slog.Warn("sign-out: the person's sessions at the sign-in server were not ended", "err", err)
	}
}

// EndPerson ends all sessions of a person, named by email address or by the
// sign-in server's subject, on every replica: a right that was taken away must
// not live on in a session that was given before.
func (c *Config) EndPerson(ctx context.Context, person string) error {
	if c == nil {
		return nil
	}
	return c.Ended.EndPerson(ctx, person)
}

// sessionTokens returns each different session token of the request: the one
// ReadSessionToken chooses, and that of every session cookie (a browser can
// send two cookies of the name, one of the host and one of the parent domain).
func (c *Config) sessionTokens(r *http.Request) []string {
	var tokens []string
	add := func(token string) {
		if token != "" && !slices.Contains(tokens, token) {
			tokens = append(tokens, token)
		}
	}
	add(c.ReadSessionToken(r))
	for _, cookie := range r.Cookies() {
		if cookie.Name == SessionCookieName {
			add(c.cookieToken(cookie.Value))
		}
	}
	return tokens
}

// ReturnHost is the host a sign-out may send the browser back to. The host a
// request names comes from a header that a caller can write, so it is used
// only when it is a console of this installation: its own, or that of a
// registered Organization. Any other becomes the installation's own console.
func ReturnHost(r *http.Request, requested string, organizationConsole bool) string {
	own := ownConsoleHost(r)
	if organizationConsole || own == "" {
		return requested
	}
	return own
}

// OwnPage reports whether origin is a page of this installation beside its own
// console: https, on the default port, one name under the console's domain (the
// storefront, the admin page and the consoles listed under that domain).
func OwnPage(r *http.Request, origin string) bool {
	page, err := url.Parse(origin)
	if err != nil || page.Scheme != "https" || page.Host == "" || origin != "https://"+page.Host || page.Port() != "" {
		return false
	}
	domain, isConsole := strings.CutPrefix(ownConsoleHost(r), "console.")
	label, rest, _ := strings.Cut(strings.ToLower(page.Host), ".")
	return isConsole && label != "" && strings.Contains(domain, ".") && rest == domain
}

// ownConsoleHost is the host of this installation's own console: on a
// Sovereign console.<its domain>, elsewhere the host of the configured
// sign-in callback, else the host the request was routed by.
func ownConsoleHost(r *http.Request) string {
	if fqdn := strings.ToLower(strings.TrimSpace(os.Getenv("SOVEREIGN_FQDN"))); fqdn != "" {
		return "console." + fqdn
	}
	if callback, err := url.Parse(os.Getenv("CATALYST_KC_REDIRECT_URI")); err == nil && callback.Hostname() != "" {
		return strings.ToLower(callback.Hostname())
	}
	routed := url.URL{Host: r.Host}
	return strings.ToLower(routed.Hostname())
}
