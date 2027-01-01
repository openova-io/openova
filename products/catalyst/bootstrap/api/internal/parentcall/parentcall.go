// Package parentcall proves to a Sovereign that a hand-over request comes from
// its parent.
//
// At hand-over the parent sends four documents to the new Sovereign: the
// deployment record, the job records, the provisioning archive and the
// kubeconfig of each peer region. No session exists at that moment, so a cookie
// cannot carry the caller's identity. What does exist on the Sovereign is the
// parent's public key, which verifies the token of the sign-in hand-over. The
// same key verifies these four calls: the parent signs one short-lived token
// per request, for one Sovereign (audience) and one route (purpose), and the
// route answers 401 to everything else before a byte of the body is read. After
// the release of the Sovereign the parent's token opens none of them
// (internal/released): that gate is asked before the body is read and again
// after it, and only then does the handler see the request. Each call with a
// valid token leaves one line in the API's log, whatever its answer (line.go).
package parentcall

import (
	"bytes"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/handoverjwt"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/released"
)

// Purpose names the one route a token opens.
type Purpose string

// The four calls of a hand-over.
const (
	TofuArchive         Purpose = "handover-tofu-archive"
	DeploymentsImport   Purpose = "handover-deployments-import"
	JobsImport          Purpose = "handover-jobs-import"
	SecondaryKubeconfig Purpose = "handover-secondary-kubeconfig"
)

// ttl is how long a token is valid. Every attempt of a retried call signs its
// own token, so the value covers one request, not the retry budget.
const ttl = 5 * time.Minute

// leeway is the clock difference between the two machines that is accepted.
const leeway = 30 * time.Second

// maxBody is the largest body of the four calls: the provisioning archive.
const maxBody = 64 << 20

// bodyTime is how long the body of one call may take to arrive. A variable
// for the tests only.
var bodyTime = 2 * time.Minute

type claims struct {
	jwt.RegisteredClaims
	Purpose Purpose `json:"purpose"`
}

// Client returns a copy of base whose requests carry a token for the route
// named by purpose on the Sovereign fqdn. A nil signer sends the requests
// without a token: the Sovereign refuses them and the caller logs the refusal.
func Client(base *http.Client, signer *handoverjwt.Signer, fqdn string, purpose Purpose) *http.Client {
	c := *base
	next := base.Transport
	if next == nil {
		next = http.DefaultTransport
	}
	c.Transport = &transport{next: next, signer: signer, fqdn: normalise(fqdn), purpose: purpose}
	return &c
}

type transport struct {
	next    http.RoundTripper
	signer  *handoverjwt.Signer
	fqdn    string
	purpose Purpose
}

// RoundTrip signs a token for the request. A request that follows a redirect
// gets none: the token is for the address the parent chose.
func (t *transport) RoundTrip(r *http.Request) (*http.Response, error) {
	if t.signer == nil || r.Response != nil {
		return t.next.RoundTrip(r)
	}
	now := time.Now()
	token, err := t.signer.SignCustomClaims(claims{
		RegisteredClaims: jwt.RegisteredClaims{
			Audience:  jwt.ClaimStrings{t.fqdn},
			IssuedAt:  jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(now.Add(ttl)),
		},
		Purpose: t.purpose,
	})
	if err != nil {
		if r.Body != nil {
			_ = r.Body.Close()
		}
		return nil, fmt.Errorf("parentcall: sign the token for %s: %w", t.purpose, err)
	}
	signed := r.Clone(r.Context())
	signed.Header.Set("Authorization", "Bearer "+token)
	return t.next.RoundTrip(signed)
}

// Verifier is the Sovereign's side.
type Verifier struct {
	// OwnFQDN returns the Sovereign's own name, the audience a token must have.
	OwnFQDN func() string
	// ParentKey reads the parent's public key.
	ParentKey func() (*rsa.PublicKey, error)
	// Gate says whether the parent may still act here. nil is the gate of the
	// cluster this pod runs in.
	Gate released.Check
	Log  *slog.Logger
}

// Only lets a request through when it carries the parent's token for purpose.
func (v Verifier) Only(purpose Purpose) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, ok := bearer(r)
			if !ok {
				v.refuse(w, r, purpose, http.StatusUnauthorized, "missing-parent-token",
					"this route takes a token signed by the parent", nil)
				return
			}
			key, err := v.ParentKey()
			if err != nil {
				v.refuse(w, r, purpose, http.StatusServiceUnavailable, keyNotRead,
					"the parent's public key cannot be read here", err)
				return
			}
			if err := verify(raw, key, normalise(v.OwnFQDN()), purpose); err != nil {
				v.refuse(w, r, purpose, http.StatusUnauthorized, "invalid-parent-token",
					"the token is not a valid token of the parent for this route", err)
				return
			}
			v.signed(w, r, func(w http.ResponseWriter) { v.pass(w, r, purpose, next) })
		})
	}
}

// pass gives a call of the parent to next while the parent may still act here:
// before its body is read and after it.
func (v Verifier) pass(w http.ResponseWriter, r *http.Request, purpose Purpose, next http.Handler) {
	if !v.open(w, r, purpose) {
		return
	}
	body, err := readBody(w, r)
	if tooLarge := (*http.MaxBytesError)(nil); errors.As(err, &tooLarge) {
		v.refuse(w, r, purpose, http.StatusRequestEntityTooLarge, "body-too-large",
			fmt.Sprintf("the body of this call may hold %d bytes", tooLarge.Limit), err)
		return
	} else if err != nil {
		v.refuse(w, r, purpose, http.StatusRequestTimeout, "body-incomplete",
			"the body did not arrive in time: repeat the call", err)
		return
	}
	if !v.open(w, r, purpose) {
		return
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	next.ServeHTTP(w, r)
}

// CodeReleased is the error of the 401 a Sovereign gives once it refuses its
// parent. It never takes a call of that parent again.
const CodeReleased = "released-from-parent"

// open asks whether the parent may still act here and refuses the call when it
// may not, or when that cannot be known.
func (v Verifier) open(w http.ResponseWriter, r *http.Request, purpose Purpose) bool {
	gate := v.Gate
	if gate == nil {
		gate = released.InCluster
	}
	err := gate(r.Context())
	switch {
	case err == nil:
		return true
	case errors.Is(err, released.ErrReleased):
		v.refuse(w, r, purpose, http.StatusUnauthorized, CodeReleased,
			released.ErrReleased.Error(), nil)
	default:
		v.refuse(w, r, purpose, http.StatusServiceUnavailable, "release-state-unavailable",
			"whether this Sovereign is released from its parent cannot be read now: repeat the call", err)
	}
	return false
}

// readBody reads the whole body within bodyTime.
func readBody(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	rc := http.NewResponseController(w)
	timed := rc.SetReadDeadline(time.Now().Add(bodyTime)) == nil // not every writer has one
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if timed && err == nil {
		err = rc.SetReadDeadline(time.Time{}) // the connection may carry another request
	}
	return body, err
}

func verify(raw string, key *rsa.PublicKey, own string, purpose Purpose) error {
	// The JWT library skips the audience check for an empty expected value.
	if own == "" {
		return errors.New("this installation has no name of its own")
	}
	var c claims
	if _, err := jwt.ParseWithClaims(raw, &c,
		func(*jwt.Token) (any, error) { return key, nil },
		jwt.WithValidMethods([]string{jwt.SigningMethodRS256.Alg()}),
		jwt.WithAudience(own),
		jwt.WithExpirationRequired(),
		jwt.WithLeeway(leeway),
	); err != nil {
		return err
	}
	if c.Purpose != purpose {
		return fmt.Errorf("the token's purpose is %q", c.Purpose)
	}
	return nil
}

// refuse answers in the API's error shape. The reason goes to the log only.
func (v Verifier) refuse(w http.ResponseWriter, r *http.Request, purpose Purpose, status int, code, detail string, reason error) {
	if v.Log != nil {
		v.Log.Warn(refusedMessage, "purpose", string(purpose), "path", r.URL.Path,
			"status", status, "error", code, "reason", reason)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": code, "detail": detail})
}

func bearer(r *http.Request) (string, bool) {
	scheme, token, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	token = strings.TrimSpace(token)
	return token, ok && strings.EqualFold(scheme, "Bearer") && token != ""
}

func normalise(fqdn string) string {
	return strings.ToLower(strings.TrimSuffix(strings.TrimSpace(fqdn), "."))
}
