package main

import (
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"path"
	"sort"
	"strings"

	"github.com/golang-jwt/jwt/v5"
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
	proxies        map[string]*httputil.ReverseProxy
	trustedProxies []*net.IPNet
}

// NewProxyHandler creates a ProxyHandler with pre-built reverse proxies for each upstream.
func NewProxyHandler(routes []Route, jwtSecret []byte, trustedProxies []*net.IPNet) *ProxyHandler {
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
		proxy := httputil.NewSingleHostReverseProxy(target)

		// Override the Director to handle path stripping and header propagation.
		defaultDirector := proxy.Director
		proxy.Director = func(r *http.Request) {
			defaultDirector(r)
			// Host is already set by the default director to the target.
		}

		proxies[route.Upstream] = proxy
	}

	return &ProxyHandler{
		routes:         sorted,
		jwtSecret:      jwtSecret,
		proxies:        proxies,
		trustedProxies: trustedProxies,
	}
}

// maxPathDecodings bounds how often notServed decodes a path again. No client
// of ours encodes a path twice; one that is still encoded after this many
// rounds is refused, so the work per request stays bounded.
const maxPathDecodings = 4

// notServed: p, the decoded path of a request, names a path that is for another
// service and not for a caller from outside: /api/<service>/internal of any
// service, /api/provisioning/backing-services, or a path below one of them. The
// service that needs such a path calls its owner by the Service name; the
// gateway carries only callers from outside, so it serves none of them.
//
// The path is walked segment by segment with its dot segments resolved, and the
// answer is true as soon as the walk stands on such a path: the path as it came
// and its cleaned form are both judged. For the judgement alone the spelling is
// folded (a second encoding, a backslash, letter case, a parameter or a dot
// behind a name), because a server behind the gateway may fold it.
func notServed(p string) bool {
	for round := 0; ; round++ {
		decoded, err := url.PathUnescape(p)
		if err != nil || decoded == p {
			break
		}
		if round == maxPathDecodings {
			return true
		}
		p = decoded
	}
	var walked []string
	for _, segment := range strings.Split(strings.ReplaceAll(strings.ToLower(p), `\`, "/"), "/") {
		if cut := strings.IndexAny(segment, ";?#"); cut >= 0 {
			segment = segment[:cut]
		}
		switch segment {
		case "", ".":
			continue
		case "..":
			if len(walked) > 0 {
				walked = walked[:len(walked)-1]
			}
			continue
		}
		walked = append(walked, strings.TrimRightFunc(segment, func(c rune) bool { return c == '.' || c <= ' ' }))
		if len(walked) == 3 && walked[0] == "api" &&
			(walked[2] == "internal" || walked[1] == "provisioning" && walked[2] == "backing-services") {
			return true
		}
	}
	return false
}

// cleanPath is p, a decoded path, without empty and dot segments. A slash at
// its end stays.
func cleanPath(p string) string {
	cleaned := path.Clean("/" + p)
	if strings.HasSuffix(p, "/") && cleaned != "/" {
		cleaned += "/"
	}
	return cleaned
}

// ServeHTTP matches the request path to a route and proxies the request. A path
// that is not served answers as an unknown one, with or without a token.
func (ph *ProxyHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if notServed(r.URL.Path) {
		respond.Error(w, http.StatusNotFound, "no route matched")
		return
	}
	// The path that is judged is the path that is forwarded: the route, its
	// token check and the service all read this one form, never the caller's own
	// encoding of it.
	r.URL.Path, r.URL.RawPath = cleanPath(r.URL.Path), ""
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
			// Set identity headers for the upstream service.
			if sub, _ := claims["sub"].(string); sub != "" {
				r.Header.Set("X-User-ID", sub)
			}
			if role, _ := claims["role"].(string); role != "" {
				r.Header.Set("X-User-Role", role)
			}
			// Forward the Authorization header so upstream services can validate if needed.
		}

		// Strip prefix from path before forwarding.
		if route.StripPrefix != "" {
			r.URL.Path = strings.TrimPrefix(r.URL.Path, route.StripPrefix)
		}

		// Propagate client IP to upstreams via X-Forwarded-For, but only
		// after stripping any forged value (clientIP consults the header
		// only when the direct peer is a trusted proxy).
		if xff := clientIP(r, ph.trustedProxies); xff != "" {
			r.Header.Set("X-Forwarded-For", xff)
		}
		// X-Request-ID is already set by the RequestID middleware.

		proxy := ph.proxies[route.Upstream]
		proxy.ServeHTTP(w, r)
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
