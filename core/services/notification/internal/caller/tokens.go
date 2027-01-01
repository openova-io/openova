package caller

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/openova-io/openova/core/services/shared/tokenreview"
)

const (
	// maxToken is the longest token looked at. A service account token has
	// about 1 KiB.
	maxToken = 16 << 10
	// leeway is the clock difference allowed between two Sovereigns.
	leeway = 30 * time.Second
	// callersPath follows the public address in the audience of a child.
	callersPath = "/callers/"
	// saPrefix starts the subject of every service account token.
	saPrefix = "system:serviceaccount:"
)

// platformNamespaces are the namespaces whose service accounts are platform
// services. The namespace of an Organization is its slug, and no Organization
// can take one of these. A namespace that is missing here is counted as an
// Organization of that name: it has the same rights and its own limit.
var platformNamespaces = func() map[string]bool {
	m := map[string]bool{}
	for _, ns := range strings.Fields(`
		catalyst catalyst-infra catalyst-system chargeback crossplane-system flux-system
		gitea grafana guacamole harbor keycloak kube-system kyverno machine-ops
		model-gateway model-serving monitoring newapi notification oidc-gate openbao
		openova-system org-services seaweedfs sso-bridge trivy-system velero
	`) {
		m[ns] = true
	}
	return m
}()

// Authenticate names the caller behind a bearer token (without the word
// Bearer). The audience is read before anything is verified, and only to
// choose the verifier: an audience below the public address goes to the
// registered keys of exactly that child, everything else to a TokenReview. The
// chosen verifier then checks everything. An error never holds a part of the
// token. An error that is none of the package's refusals means that nobody
// could be asked: 503.
func (t *Tokens) Authenticate(ctx context.Context, bearer string) (Caller, error) {
	audiences, ok := unverifiedAudiences(bearer)
	if !ok {
		return Caller{}, ErrUnauthenticated
	}
	if t.cfg.PublicURL != "" {
		prefix := strings.TrimRight(t.cfg.PublicURL, "/") + callersPath
		for _, aud := range audiences {
			if !strings.HasPrefix(aud, prefix) {
				continue
			}
			// A token for two receivers could be replayed by the other one.
			if len(audiences) != 1 {
				return Caller{}, ErrUnauthenticated
			}
			return t.child(ctx, bearer, aud, strings.TrimPrefix(aud, prefix))
		}
	}
	return t.own(ctx, bearer)
}

// child verifies a token of a child Sovereign with the keys registered for
// the id its audience names, and with no other key.
func (t *Tokens) child(ctx context.Context, bearer, audience, id string) (Caller, error) {
	if !t.cfg.OfferOutside || !validID(id) {
		return Caller{}, ErrUnauthenticated
	}
	reg, err := t.children.Get(ctx, id)
	if errors.Is(err, ErrNotFound) {
		return Caller{}, ErrUnauthenticated
	}
	if err != nil {
		return Caller{}, fmt.Errorf("read the registration: %w", err)
	}
	if reg.Subject == "" { // an empty expectation would switch the check off
		return Caller{}, ErrUnauthenticated
	}
	parser := jwt.NewParser(
		jwt.WithValidMethods([]string{jwt.SigningMethodRS256.Alg(), jwt.SigningMethodES256.Alg()}),
		jwt.WithAudience(audience),
		jwt.WithSubject(reg.Subject),
		jwt.WithExpirationRequired(),
		jwt.WithIssuedAt(),
		jwt.WithLeeway(leeway),
		jwt.WithTimeFunc(t.clock.Now),
	)
	token, err := parser.ParseWithClaims(bearer, &jwt.RegisteredClaims{}, func(token *jwt.Token) (any, error) {
		kid, _ := token.Header["kid"].(string)
		set := jwt.VerificationKeySet{}
		for _, k := range reg.Keys {
			parsed, err := parseJWK(k.JWK)
			if err == nil && kid != "" && parsed.kid == kid {
				set.Keys = append(set.Keys, parsed.public)
			}
		}
		if len(set.Keys) == 0 {
			return nil, ErrUnauthenticated
		}
		return set, nil
	})
	if err != nil || !token.Valid {
		return Caller{}, ErrUnauthenticated
	}
	// Only a caller that proved who it is learns that it is suspended.
	if reg.Suspended != nil && *reg.Suspended {
		return Caller{}, ErrSuspended
	}
	return Caller{ID: id, Kind: Sovereign, DisplayName: reg.DisplayName}, nil
}

// own asks this Sovereign's API server. A product is one service account in the
// namespace of its Organization, never a field of the request, so each has its
// own notices, its own types and its own quota. The id holds a slash, so
// it never equals the id of a child.
func (t *Tokens) own(ctx context.Context, bearer string) (Caller, error) {
	username, err := t.inside.Review(ctx, bearer)
	if errors.Is(err, tokenreview.ErrTokenRejected) {
		return Caller{}, ErrUnauthenticated
	}
	if err != nil {
		return Caller{}, fmt.Errorf("review the token: %w", err)
	}
	account, isAccount := strings.CutPrefix(username, saPrefix)
	namespace, name, split := strings.Cut(account, ":")
	if !isAccount || !split || namespace == "" || name == "" {
		return Caller{}, ErrForbidden
	}
	c := Caller{ID: "organization/" + namespace + "/" + name, Kind: Organization, Account: accountOf(bearer, namespace, name), DisplayName: namespace}
	if platformNamespaces[namespace] {
		c = Caller{ID: "service/" + namespace + "/" + name, Kind: Service, DisplayName: name}
	}
	for _, admin := range t.cfg.AdminSubjects {
		c.Admin = c.Admin || admin == username
	}
	return c, nil
}

// accountOf reads the identity of the service account from a token that the API
// server has accepted: it verified the signature over this claim and that the
// account with this identity still exists. Empty when the claim is missing or
// speaks of another account than the review named.
func accountOf(reviewed, namespace, name string) string {
	var claims struct {
		Kubernetes struct {
			Namespace string `json:"namespace"`
			Account   struct {
				Name string `json:"name"`
				UID  string `json:"uid"`
			} `json:"serviceaccount"`
		} `json:"kubernetes.io"`
	}
	k := &claims.Kubernetes
	if !payload(reviewed, &claims) || k.Namespace != namespace || k.Account.Name != name {
		return ""
	}
	return k.Account.UID
}

// unverifiedAudiences reads the audiences of a token that nobody has checked
// yet. It reports false for a string that is not a signed token.
func unverifiedAudiences(bearer string) ([]string, bool) {
	var claims struct {
		Audience jwt.ClaimStrings `json:"aud"`
	}
	if !payload(bearer, &claims) {
		return nil, false
	}
	return claims.Audience, true
}

// payload decodes the claims of a token and verifies nothing.
func payload(bearer string, claims any) bool {
	if len(bearer) > maxToken || strings.Count(bearer, ".") != 2 {
		return false
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.Split(bearer, ".")[1])
	return err == nil && json.Unmarshal(raw, claims) == nil
}
