// Package tryroute decides who may try the credentials of a provider pack
// (POST /api/v1/credentials/validate). The wizard is open before the sign-in,
// and for the pack of a cloud the route stays so: it asks that cloud's own API.
// A pack whose caller names the address (providers.AddressNamer) is tried by a
// signed-in person only, who may also create an installation.
package tryroute

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

// maxBody is what handler.ValidateCredentials reads of a body.
const maxBody = 1 << 20

// Guard puts session, the middlewares of the session routes in their order, in
// front of a request that tries a pack whose caller names the address. An
// installation that signs nobody in has no such person: it answers 401 too.
func Guard(session ...func(http.Handler) http.Handler) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		signedIn := http.Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if auth.ClaimsFromContext(r.Context()) == nil {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = io.WriteString(w, `{"error":"unauthenticated"}`)
				return
			}
			next.ServeHTTP(w, r)
		}))
		for i := len(session) - 1; i >= 0; i-- {
			signedIn = session[i](signedIn)
		}
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, err := io.ReadAll(io.LimitReader(r.Body, maxBody))
			if err != nil {
				http.Error(w, "invalid request body", http.StatusBadRequest)
				return
			}
			// The handler reads exactly what was judged here.
			r.Body = io.NopCloser(bytes.NewReader(body))
			if namesAddress(body) {
				signedIn.ServeHTTP(w, r)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// namesAddress reads the pack as the handler does. A body the handler refuses,
// or a pack nobody registered, connects to nothing.
func namesAddress(body []byte) bool {
	var req struct {
		Provider string `json:"provider"`
	}
	if json.Unmarshal(body, &req) != nil {
		return false
	}
	_, ok, err := providers.As[providers.AddressNamer](strings.ToLower(strings.TrimSpace(req.Provider)))
	return ok && err == nil
}
