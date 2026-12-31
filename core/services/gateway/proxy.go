package main

import (
	"maps"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"slices"
	"sort"
	"strings"

	"github.com/golang-jwt/jwt/v5"
	"github.com/openova-io/openova/core/services/shared/endedsessions"
	"github.com/openova-io/openova/core/services/shared/middleware"
	"github.com/openova-io/openova/core/services/shared/respond"
)

// Route defines a path prefix to upstream mapping.
type Route struct {
	PathPrefix  string // e.g., "/api/auth/"
	Upstream    string // e.g., "http://auth:8081"
	StripPrefix string // prefix to strip before forwarding, e.g., "/api"
	Public      bool   // if true, skip JWT validation
}

// ProxyHandler routes incoming requests to upstream services based on path prefix.
type ProxyHandler struct {
	routes         []Route // sorted by PathPrefix length descending (longest first)
	jwtSecret      []byte
	ended          *endedsessions.Record
	proxies        map[string]*httputil.ReverseProxy
	trustedProxies []*net.IPNet
}

// NewProxyHandler creates a ProxyHandler with pre-built reverse proxies for each upstream.
func NewProxyHandler(routes []Route, jwtSecret []byte, ended *endedsessions.Record, trustedProxies []*net.IPNet) *ProxyHandler {
	// Sort routes by prefix length descending for longest-prefix-first matching.
	sorted := make([]Route, len(routes))
	copy(sorted, routes)
	sort.Slice(sorted, func(i, j int) bool {
		return len(sorted[i].PathPrefix) > len(sorted[j].PathPrefix)
	})

	proxies := make(map[string]*httputil.ReverseProxy)
	for _, route := range sorted {
		if _, exists := proxies[route.Upstream]; exists {
			continue
		}
		target, err := url.Parse(route.Upstream)
		if err != nil {
			panic("invalid upstream URL: " + route.Upstream + ": " + err.Error())
		}
		// Rewrite, and not a Director: it runs after the headers that the caller
		// named in Connection were taken out, so what the gateway states about
		// the caller arrives whatever the caller sent.
		proxies[route.Upstream] = &httputil.ReverseProxy{Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			pr.Out.Host = pr.In.Host
			for name, values := range pr.In.Header {
				if isIdentityHeader(name) {
					pr.Out.Header[name] = values
				}
			}
			// The caller's address, then the peer that brought the request.
			chain := pr.In.Header.Values("X-Forwarded-For")
			if peer, _, err := net.SplitHostPort(pr.In.RemoteAddr); err == nil {
				chain = append(slices.Clone(chain), peer)
			}
			pr.Out.Header.Set("X-Forwarded-For", strings.Join(chain, ", "))
		}}
	}

	return &ProxyHandler{
		routes:         sorted,
		jwtSecret:      jwtSecret,
		ended:          ended,
		proxies:        proxies,
		trustedProxies: trustedProxies,
	}
}

// isIdentityHeader: name, in canonical form, says who the caller is. Only the
// gateway writes such a header.
func isIdentityHeader(name string) bool {
	return strings.HasPrefix(name, "X-User-")
}

// isAddressHeader: name, in canonical form, is one that a service may read the
// caller's address from and that nothing in front of the gateway writes.
func isAddressHeader(name string) bool {
	return name == "X-Real-Ip" || name == "True-Client-Ip"
}

// ServeHTTP matches the request path, which is the canonical one
// (withCanonicalPath), to a route and proxies the request. A path that is not
// served answers as an unknown one, with or without a token.
func (ph *ProxyHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if notServed(r.URL.Path) {
		respond.Error(w, http.StatusNotFound, "no route matched")
		return
	}
	// The caller's own word about who it is and where it calls from goes no
	// further, on any route. A service that finds no identity header knows that
	// the caller is unknown; the address it reads is in X-Forwarded-For, which is
	// written below.
	maps.DeleteFunc(r.Header, func(name string, _ []string) bool { return isIdentityHeader(name) || isAddressHeader(name) })
	for _, route := range ph.routes {
		if !strings.HasPrefix(r.URL.Path, route.PathPrefix) {
			continue
		}

		// JWT validation for non-public routes.
		if !route.Public {
			claims, err := ph.validateJWT(r)
			if err != nil {
				respond.Error(w, http.StatusUnauthorized, "invalid or missing token")
				return
			}
			if middleware.RefuseEnded(w, r, ph.ended, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), claims) {
				return
			}
			// Set identity headers for the upstream service.
			if sub, _ := claims["sub"].(string); sub != "" {
				r.Header.Set("X-User-ID", sub)
			}
			if role, _ := claims["role"].(string); role != "" {
				r.Header.Set("X-User-Role", role)
			}
			// Forward the Authorization header so upstream services can validate if needed.
		}

		// The caller's address as this gateway counts it (clientIP) replaces
		// the chain the request came with.
		if xff := clientIP(r, ph.trustedProxies); xff != "" {
			r.Header.Set("X-Forwarded-For", xff)
		}
		// X-Request-ID is already set by the RequestID middleware.

		// The service gets the path that was judged, without the prefix.
		proxy := ph.proxies[route.Upstream]
		proxy.ServeHTTP(w, requestAt(r, strings.TrimPrefix(r.URL.Path, route.StripPrefix)))
		return
	}

	respond.Error(w, http.StatusNotFound, "no route matched")
}

// validateJWT parses and validates the Bearer token from the Authorization header.
func (ph *ProxyHandler) validateJWT(r *http.Request) (jwt.MapClaims, error) {
	auth := r.Header.Get("Authorization")
	if auth == "" || !strings.HasPrefix(auth, "Bearer ") {
		return nil, jwt.ErrSignatureInvalid
	}

	return verifyJWT(ph.jwtSecret, strings.TrimPrefix(auth, "Bearer "))
}

// verifyJWT checks a token signed with secret by an HMAC method and returns
// its claims.
func verifyJWT(secret []byte, tokenStr string) (jwt.MapClaims, error) {
	token, err := jwt.Parse(tokenStr, func(t *jwt.Token) (any, error) {
		if _, ok := t.Method.(*jwt.SigningMethodHMAC); !ok {
			return nil, jwt.ErrSignatureInvalid
		}
		return secret, nil
	})
	if err != nil || !token.Valid {
		return nil, jwt.ErrSignatureInvalid
	}

	claims, ok := token.Claims.(jwt.MapClaims)
	if !ok {
		return nil, jwt.ErrSignatureInvalid
	}
	return claims, nil
}
