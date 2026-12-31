package endedsessions

import (
	"crypto/sha256"
	"encoding/hex"
	"time"
)

// personalAccessToken is the typ claim of a token that a person made for a
// program. It is not a sign-in: it has its own end, and a sign-out leaves it.
const personalAccessToken = "pat"

// SignInLife is the longest time a sign-in at the Organization services can be
// carried on without its user: the life of its refresh token. The end of a
// sign-in is remembered as long, so that no copy of a token brings it back.
const SignInLife = 30 * 24 * time.Hour

// SignIn names a session by the id that all its tokens carry (the sid claim),
// so that ending it ends every one of them.
func SignIn(sid string) string { return "sid:" + sid }

// OfToken returns the session of a token of the Organization services from its
// verified claims. The session is named by the sign-in that all its tokens
// share, else by the token's own id, else by the token's digest: every token
// has a name under which it can be ended. The names are those of the API.
func OfToken(raw string, claims map[string]any) Session {
	s := Session{IssuedAt: seconds(claims["iat"]), Expires: seconds(claims["exp"])}
	sid, jti := text(claims["sid"]), text(claims["jti"])
	switch {
	case sid != "":
		s.ID = SignIn(sid)
	case jti != "":
		s.ID = "jti:" + jti
	default:
		sum := sha256.Sum256([]byte(raw))
		s.ID = "token:" + hex.EncodeToString(sum[:])
	}
	if text(claims["typ"]) != personalAccessToken {
		s.Persons = []string{text(claims["email"]), text(claims["sub"])}
	}
	return s
}

func text(claim any) string {
	s, _ := claim.(string)
	return s
}

func seconds(claim any) time.Time {
	n, ok := claim.(float64)
	if !ok {
		return time.Time{}
	}
	return time.Unix(int64(n), 0)
}
