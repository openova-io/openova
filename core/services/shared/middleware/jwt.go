package middleware

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/golang-jwt/jwt/v5"
	"github.com/openova-io/openova/core/services/shared/endedsessions"
	"github.com/openova-io/openova/core/services/shared/respond"
)

// contextKey is a private type for context keys to avoid collisions.
type contextKey int

const claimsKey contextKey = iota

// SessionCheckUnavailable is the error of a request that is refused because
// the record of ended sessions cannot be read; the session may still be good.
const SessionCheckUnavailable = "session-check-unavailable"

// RefuseEnded asks the record about a verified token. For a session that was
// ended, or one that cannot be checked, it answers the request itself and
// returns true.
func RefuseEnded(w http.ResponseWriter, r *http.Request, ended *endedsessions.Record, raw string, claims jwt.MapClaims) bool {
	err := ended.Check(r.Context(), endedsessions.OfToken(raw, claims))
	switch {
	case err == nil:
		return false
	case errors.Is(err, endedsessions.ErrEnded):
		respond.Error(w, http.StatusUnauthorized, "session ended")
	default:
		slog.Error("the record of ended sessions cannot be read", "error", err)
		RespondSessionCheckUnavailable(w)
	}
	return true
}

// RespondSessionCheckUnavailable tells the caller to come back: nothing was
// decided about the session.
func RespondSessionCheckUnavailable(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "5")
	respond.Error(w, http.StatusServiceUnavailable, SessionCheckUnavailable)
}

// JWTAuth returns middleware that validates a Bearer token using HS256 and
// refuses a session that ended before the token's expiry.
// On success, the parsed claims are stored in the request context.
func JWTAuth(secret []byte, ended *endedsessions.Record) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			auth := r.Header.Get("Authorization")
			if auth == "" || !strings.HasPrefix(auth, "Bearer ") {
				respond.Error(w, http.StatusUnauthorized, "missing or invalid authorization header")
				return
			}

			tokenStr := strings.TrimPrefix(auth, "Bearer ")
			token, err := jwt.Parse(tokenStr, hmacKey(secret))
			if err != nil || !token.Valid {
				respond.Error(w, http.StatusUnauthorized, "invalid token")
				return
			}

			claims, ok := token.Claims.(jwt.MapClaims)
			if !ok {
				respond.Error(w, http.StatusUnauthorized, "invalid claims")
				return
			}

			if RefuseEnded(w, r, ended, tokenStr, claims) {
				return
			}

			ctx := context.WithValue(r.Context(), claimsKey, claims)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// ClaimsFromContext retrieves JWT claims from the request context.
func ClaimsFromContext(ctx context.Context) (jwt.MapClaims, bool) {
	claims, ok := ctx.Value(claimsKey).(jwt.MapClaims)
	return claims, ok
}

// UserIDFromContext extracts the "sub" claim from the context.
func UserIDFromContext(ctx context.Context) string {
	claims, ok := ClaimsFromContext(ctx)
	if !ok {
		return ""
	}
	sub, _ := claims["sub"].(string)
	return sub
}

// RoleFromContext extracts the "role" claim from the context.
func RoleFromContext(ctx context.Context) string {
	claims, ok := ClaimsFromContext(ctx)
	if !ok {
		return ""
	}
	role, _ := claims["role"].(string)
	return role
}

// WithClaims returns a copy of ctx that carries the given JWT claims.
// Used by tests to construct a context shaped like what JWTAuth would
// install, without having to mint a real signed token. The context
// key remains private, so production code paths cannot accidentally
// bypass JWTAuth — only test code that imports this package can build
// the right context.
func WithClaims(ctx context.Context, claims jwt.MapClaims) context.Context {
	return context.WithValue(ctx, claimsKey, claims)
}

// hmacKey is the key of a platform token, which only an HMAC signature takes.
func hmacKey(secret []byte) jwt.Keyfunc {
	return func(t *jwt.Token) (any, error) {
		if _, ok := t.Method.(*jwt.SigningMethodHMAC); !ok {
			return nil, jwt.ErrSignatureInvalid
		}
		return secret, nil
	}
}

// ProvenEmail is the address a session token proves, or "". The auth service
// issues a session only to somebody who read the code in that mailbox (or
// whose identity provider vouches for it), so a session of an address, still
// in its few minutes, is the proof of that address. A personal access token is
// none: it lives long and is made to be handed on.
func ProvenEmail(secret []byte, token string) string {
	if len(secret) == 0 || token == "" {
		return ""
	}
	claims := jwt.MapClaims{}
	parsed, err := jwt.ParseWithClaims(token, claims, hmacKey(secret), jwt.WithExpirationRequired())
	if err != nil || !parsed.Valid || claims["typ"] != "session" {
		return ""
	}
	email, _ := claims["email"].(string)
	return email
}
