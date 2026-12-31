package orgaccess

import "github.com/golang-jwt/jwt/v5"

// MemberClaims is the subset of the marketplace member-session token
// (core/services/auth issueTokenPair / console.html HMAC) that the handover to
// an Organization console consumes. The token is HS256-signed with
// org-services-secrets/JWT_SECRET, the very secret the middleware
// OrgServicesAuthFrom verifies with.
type MemberClaims struct {
	jwt.RegisteredClaims
	Email string `json:"email"`
	Role  string `json:"role"`
	Typ   string `json:"typ"`
	// Sid is the sign-in at the Organization services that gave the token.
	Sid string `json:"sid"`
}

// ParseMember returns the claims of the member token raw when secret signed it
// and it has not expired; a token without an expiry is refused.
func ParseMember(secret []byte, raw string) (MemberClaims, error) {
	var claims MemberClaims
	_, err := jwt.ParseWithClaims(raw, &claims,
		func(*jwt.Token) (any, error) { return secret, nil },
		jwt.WithValidMethods([]string{"HS256"}),
		jwt.WithExpirationRequired(),
	)
	return claims, err
}

// Named returns the claims by which the record of ended sessions names the
// session of a member token.
func (c MemberClaims) Named() jwt.MapClaims {
	named := jwt.MapClaims{"sid": c.Sid, "jti": c.ID, "typ": c.Typ, "email": c.Email, "sub": c.Subject}
	if c.IssuedAt != nil {
		named["iat"] = float64(c.IssuedAt.Unix())
	}
	return named
}
