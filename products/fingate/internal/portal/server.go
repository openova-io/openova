package portal

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/openova-io/openova/products/fingate/internal/token"
)

// Role is the realm role a user of the open-banking realm holds to use the portal.
const Role = "partner-developer"

// MaxBody is the largest request body the portal reads.
const MaxBody = 64 << 10

// Verifier verifies an access token of the realm: signature, issuer, audience and lifetime.
type Verifier interface {
	Verify(ctx context.Context, compact string) (token.Claims, error)
}

// Config configures the portal's HTTP interface.
type Config struct {
	Catalogue *Catalogue
	Requests  Requests
	Verifier  Verifier
	Issuer    string // the realm's issuer; the screens sign in there
	ClientID  string // the screens' public client of the realm, and the audience tokens must name
	TrialURL  string // the address the trial console sends to; empty: none is configured
	UI        fs.FS  // the built screens; nil: the portal serves no screens
	Admin     AdminConfig
	Now       func() time.Time
}

type server struct{ cfg Config }

// Handler returns the portal: the screens at / and the interface under /portal/v1/.
func Handler(cfg Config) http.Handler {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	s := &server{cfg: cfg}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /portal/v1/config", s.config)
	mux.HandleFunc("GET /portal/v1/catalogue", s.signedIn(s.catalogue))
	mux.HandleFunc("GET /portal/v1/trial/{api}/{operation}", s.signedIn(s.sample))
	mux.HandleFunc("GET /portal/v1/requests", s.signedIn(s.mine))
	mux.HandleFunc("POST /portal/v1/requests", s.signedIn(s.create))
	s.adminRoutes(mux)
	mux.HandleFunc("/portal/", func(w http.ResponseWriter, _ *http.Request) {
		fail(w, http.StatusNotFound, "the portal has no such route")
	})
	if cfg.UI != nil {
		files := http.FileServerFS(cfg.UI)
		csp := "default-src 'self'; connect-src 'self'" + origin(cfg.Issuer) + origin(cfg.TrialURL) +
			"; frame-ancestors 'none'; base-uri 'none'; form-action 'self'"
		mux.Handle("/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet && r.Method != http.MethodHead {
				w.Header().Set("Allow", "GET, HEAD")
				fail(w, http.StatusMethodNotAllowed, "the screens are read with GET")
				return
			}
			w.Header().Set("Content-Security-Policy", csp)
			w.Header().Set("X-Content-Type-Options", "nosniff")
			files.ServeHTTP(w, r)
		}))
	}
	return mux
}

// origin returns " <scheme>://<host>" of an address, or nothing when it is not an address.
func origin(address string) string {
	u, err := url.Parse(address)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return ""
	}
	return " " + u.Scheme + "://" + u.Host
}

func (s *server) config(w http.ResponseWriter, _ *http.Request) {
	reply(w, http.StatusOK, map[string]string{"issuer": s.cfg.Issuer, "clientId": s.cfg.ClientID, "trialUrl": s.cfg.TrialURL})
}

type subjectKey struct{}

// signedIn passes only requests whose bearer token the realm signed for the portal and whose
// user holds the realm role.
func (s *server) signedIn(next http.HandlerFunc) http.HandlerFunc {
	return s.holding([]string{Role}, "the user does not hold the realm role "+Role, next)
}

// holding passes only requests whose bearer token the realm signed for the portal and whose user
// holds one of roles; refusal is the sentence a user who holds none of them is answered.
func (s *server) holding(roles []string, refusal string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		compact, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || compact == "" {
			w.Header().Set("WWW-Authenticate", `Bearer`)
			fail(w, http.StatusUnauthorized, "sign in: the request carries no bearer token")
			return
		}
		claims, err := s.cfg.Verifier.Verify(r.Context(), compact)
		if err != nil {
			w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
			fail(w, http.StatusUnauthorized, "the token is not accepted: "+err.Error())
			return
		}
		if claims.Subject == "" {
			fail(w, http.StatusUnauthorized, "the token names no subject")
			return
		}
		if !slices.ContainsFunc(realmRoles(compact), func(held string) bool { return slices.Contains(roles, held) }) {
			fail(w, http.StatusForbidden, refusal)
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), subjectKey{}, claims.Subject)))
	}
}

// realmRoles reads realm_access.roles of a token whose signature is already verified.
func realmRoles(compact string) []string {
	parts := strings.Split(compact, ".")
	if len(parts) != 3 {
		return nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil
	}
	var c struct {
		RealmAccess struct {
			Roles []string `json:"roles"`
		} `json:"realm_access"`
	}
	if json.Unmarshal(raw, &c) != nil {
		return nil
	}
	return c.RealmAccess.Roles
}

func (s *server) catalogue(w http.ResponseWriter, _ *http.Request) {
	reply(w, http.StatusOK, s.cfg.Catalogue)
}

func (s *server) sample(w http.ResponseWriter, r *http.Request) {
	sample, ok := s.cfg.Catalogue.Sample(r.PathValue("api"), r.PathValue("operation"))
	if !ok {
		fail(w, http.StatusNotFound, fmt.Sprintf("the documents hold no operation %q in %q", r.PathValue("operation"), r.PathValue("api")))
		return
	}
	reply(w, http.StatusOK, sample)
}

func (s *server) mine(w http.ResponseWriter, r *http.Request) {
	list, err := s.cfg.Requests.Mine(r.Context(), r.Context().Value(subjectKey{}).(string))
	if err != nil {
		fail(w, http.StatusServiceUnavailable, "the requests cannot be read now; try again shortly")
		return
	}
	if list == nil {
		list = []Request{}
	}
	reply(w, http.StatusOK, map[string]any{"requests": list})
}

func (s *server) create(w http.ResponseWriter, r *http.Request) {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxBody))
	dec.DisallowUnknownFields()
	var sub Submission
	if err := dec.Decode(&sub); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			fail(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("the request is larger than %d bytes", MaxBody))
			return
		}
		fail(w, http.StatusBadRequest, "the request is not a readable form: "+err.Error())
		return
	}
	if dec.More() {
		fail(w, http.StatusBadRequest, "the request holds more than one form")
		return
	}
	if broken := sub.Check(s.cfg.Now()); len(broken) > 0 {
		reply(w, http.StatusUnprocessableEntity, map[string]any{
			"error": fmt.Sprintf("the request breaks %d rule(s)", len(broken)), "errors": broken})
		return
	}
	created, err := s.cfg.Requests.Create(r.Context(), r.Context().Value(subjectKey{}).(string), sub)
	if err != nil {
		fail(w, http.StatusServiceUnavailable, "the request cannot be stored now; try again shortly")
		return
	}
	reply(w, http.StatusCreated, created)
}

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, status int, sentence string) {
	reply(w, status, map[string]string{"error": sentence})
}
