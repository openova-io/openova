// This file is port 8080's public routes, the broker (ACC-107), reached
// through the sign-on gate at guacamole.<sovereign FQDN>. Every check reads
// the API server afresh (Reader). The broker creates sessions and writes no
// status: it reports ends and tunnels to the session reconciler (Signals).
package broker

import (
	"cmp"
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	accessv1 "github.com/openova-io/openova/core/controllers/access/api/v1alpha1"
	"github.com/openova-io/openova/core/controllers/access/internal/events"
	"github.com/openova-io/openova/core/controllers/access/internal/kinds"
	"github.com/openova-io/openova/core/controllers/access/internal/recording"
)

// The gate passes the person's ID token as the bearer (oauth2-proxy
// --pass-authorization-header, slot 13c). The broker verifies it on every
// request (Tokens) and takes the e-mail and groups from its claims, never from
// headers a peer of port 8080 can send (decision A7); X-Forwarded-For gives
// the browser's address only. The page sends HeaderNotice once the person
// accepted the notice.
const (
	HeaderFor    = "X-Forwarded-For"
	HeaderNotice = "X-Access-Notice-Accepted"
)

const (
	Reconnect = 60 * time.Second // an Active session without a tunnel ends after it (the reconnect rule)
	StreamFor = 60 * time.Second // one event stream; the page opens the next through the gate
	Presence  = 30 * time.Second // a tunnel runs this long with no event stream of its session open
	keepAlive = 20 * time.Second // the comment lines of an event stream
)

// Broker serves the public routes; main sets every exported field.
type Broker struct {
	Reader          client.Reader // the API server, not the cache
	Client          client.Client // creates sessions
	Events          events.Sender
	Source          string
	Signals         *Signals
	Tokens          *Tokens
	Origin          string        // https://guacamole.<sovereign FQDN>
	Regions         kinds.Regions // this region and each region's broker host; the own host is an origin too (ACC-250)
	BreakGlassGroup string
	MaxPerGrant     int
	Idle            time.Duration
	Now             func() time.Time
	After           func(d time.Duration, f func()) (stop func() bool) // runs f once after d
	DialAgent       func(ctx context.Context, s *accessv1.AccessSession, q url.Values) (*websocket.Conn, error)
	Page            http.Handler
	Store           recording.Store    // the recordings bucket (ACC-111); nil refuses every replay
	Verifier        recording.Verifier // the transit key that verifies a manifest's signature
	Live            *Ingest            // the ingest in this process, which signals each chunk stored (ACC-230); nil refuses every observation

	mu      sync.Mutex
	opening sync.Mutex // one opening at a time: the limit check reads holds at the create
	live    map[types.UID]*live
	mux     *http.ServeMux
	once    sync.Once
}

// Identity is the caller: the lower-cased e-mail and the realm groups of the
// verified token, and the browser's address (the first entry of
// X-Forwarded-For, else the peer).
type Identity struct {
	Email, Address string
	Groups         []string
}

type identityKey struct{}

func identityOf(r *http.Request) (Identity, bool) {
	id, ok := r.Context().Value(identityKey{}).(Identity)
	return id, ok
}

// In reports whether the person is a member of group.
func (id Identity) In(group string) bool { return group != "" && slices.Contains(id.Groups, group) }

// ServeHTTP admits a person whose token verifies (else 401; 503 when the keys
// are unreadable) and whose request carries no Origin but the broker's own
// (else 403); a POST and an upgrade must carry it.
func (b *Broker) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b.once.Do(func() {
		b.mux = http.NewServeMux()
		b.mux.Handle("GET /connect", b.Page)
		b.mux.Handle("GET /connect/", b.Page)
		b.mux.Handle("GET /replay/{uid}", b.Page)
		b.mux.HandleFunc("GET /api/v1/recordings/{uid}", b.manifest)
		b.mux.HandleFunc("GET /api/v1/recordings/{uid}/streams/{stream}", b.stream)
		b.mux.HandleFunc("POST /api/v1/sessions", b.open)
		b.mux.HandleFunc("GET /api/v1/sessions/{namespace}/{name}/events", b.session(b.events, false))
		b.mux.HandleFunc("GET /api/v1/sessions/{namespace}/{name}/tunnel", b.session(b.tunnel, false))
		b.mux.HandleFunc("POST /api/v1/sessions/{namespace}/{name}/end", b.session(b.end, true))
	})
	origin := r.Header.Get("Origin")
	id, err := b.Tokens.Verify(r)
	switch {
	case errors.Is(err, errKeys):
		fail(w, http.StatusServiceUnavailable, "keys-unavailable", "the sign-in could not be checked, so the request is refused: "+err.Error())
	case err != nil:
		fail(w, http.StatusUnauthorized, "not-signed-in", "the request did not come through the sign-on gate: "+err.Error())
	case (origin != "" || r.Method == http.MethodPost || websocket.IsWebSocketUpgrade(r)) && !b.ownOrigin(origin):
		fail(w, http.StatusForbidden, "origin-not-allowed", "the request came from a page of another site")
	default:
		first, _, _ := strings.Cut(r.Header.Get(HeaderFor), ",")
		if ip := net.ParseIP(strings.TrimSpace(first)); ip != nil {
			id.Address = ip.String()
		} else if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
			id.Address = host
		}
		b.mux.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), identityKey{}, id)))
	}
}

// ownOrigin is the broker's host, or this region's own broker host.
func (b *Broker) ownOrigin(origin string) bool {
	own := b.Regions.Own()
	return origin == b.Origin || (own != "" && origin == "https://"+own)
}

// session reads the session the path names and passes it on when the caller
// is its subject, or for the end a member of the break-glass group.
func (b *Broker) session(next func(http.ResponseWriter, *http.Request, Identity, *accessv1.AccessSession), operatorMay bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, _ := identityOf(r)
		var s accessv1.AccessSession
		err := b.Reader.Get(r.Context(), types.NamespacedName{Namespace: r.PathValue("namespace"), Name: r.PathValue("name")}, &s)
		switch {
		case apierrors.IsNotFound(err):
			fail(w, http.StatusNotFound, "not-found", "no such session")
		case err != nil:
			fail(w, http.StatusServiceUnavailable, "unavailable", "the session could not be read: "+err.Error())
		case s.Spec.Subject.Email != id.Email && (!operatorMay || !id.In(b.BreakGlassGroup)):
			fail(w, http.StatusForbidden, "not-subject", "the session is another person's")
		default:
			next(w, r, id, &s)
		}
	}
}

func answer(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func ended(s *accessv1.AccessSession) bool {
	p := s.Status.Phase
	return p == accessv1.PhaseClosing || p == accessv1.PhaseClosed || p == accessv1.PhaseFailed
}

// errKeys marks a token that could not be checked: the realm's keys were unreadable.
var errKeys = errors.New("the realm's keys could not be read")

// The key document is read again after keysFor, at most once each keysEvery, failed or not. While reads
// fail, a cached key verifies until keysStale after the last good read: keysFor, plus the 15 minutes a
// token lives (oidc-gate instances.yaml), plus 5, so a token issued before the outage verifies to its own
// exp and a key the realm dropped is trusted no longer. Keycloak's is a few KiB; one over keysMax is refused.
const keysFor, keysEvery, keysStale, keysMax = 10 * time.Minute, 10 * time.Second, 30 * time.Minute, 1 << 20

// Tokens verifies the ID token the gate passes as the bearer: the RS256 signature against the realm's
// keys (the issuer's key document, cached), iss, aud, exp, nbf, and email_verified true, as the gate's
// default --insecure-oidc-allow-unverified-email=false requires at sign-in (the realm's email scope always
// sets it). The pattern of products/catalyst/bootstrap/api/internal/auth/jwks.go.
type Tokens struct {
	Issuer, Audience, KeysURL string
	RegionAudience            string // the client of this region's own gate; empty: none (ACC-250)
	Client                    *http.Client
	Now                       func() time.Time

	mu             sync.Mutex
	keys           map[string]*rsa.PublicKey
	fetched, tried time.Time     // the last good read; the last read
	reading        chan struct{} // closed when the read in flight ends
	err            error         // of the last read
}

// Verify returns the person the request's token names, with its claims' groups.
func (k *Tokens) Verify(r *http.Request) (Identity, error) {
	raw, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	part := strings.Split(raw, ".")
	if !ok || len(part) != 3 {
		return Identity{}, errors.New("the request carries no token of the sign-on gate")
	}
	var h struct{ Alg, Kid string }
	var c struct {
		Iss, Email string
		Aud        audience
		Exp, Nbf   int64
		Verified   bool `json:"email_verified"`
		Groups     []string
	}
	sig, err := base64.RawURLEncoding.DecodeString(part[2])
	if err != nil || decode(part[0], &h) != nil || h.Alg != "RS256" {
		return Identity{}, errors.New("the token is not an RS256 token")
	}
	key, err := k.key(r.Context(), h.Kid)
	if err != nil {
		return Identity{}, err
	}
	sum := sha256.Sum256([]byte(part[0] + "." + part[1]))
	if rsa.VerifyPKCS1v15(key, crypto.SHA256, sum[:], sig) != nil || decode(part[1], &c) != nil {
		return Identity{}, errors.New("the token's signature is not the realm's")
	}
	switch exp := time.Unix(c.Exp, 0); {
	case c.Iss != k.Issuer:
		return Identity{}, fmt.Errorf("the token was issued by %q, not %q", c.Iss, k.Issuer)
	case !slices.Contains(c.Aud, k.Audience) && (k.RegionAudience == "" || !slices.Contains(c.Aud, k.RegionAudience)):
		return Identity{}, fmt.Errorf("the token is not for %q", k.Audience)
	case !k.Now().Before(exp):
		return Identity{}, fmt.Errorf("the sign-in expired at %s", exp.UTC().Format(time.RFC3339))
	case k.Now().Before(time.Unix(c.Nbf, 0)):
		return Identity{}, fmt.Errorf("the token is valid only from %s", time.Unix(c.Nbf, 0).UTC().Format(time.RFC3339))
	case c.Email == "":
		return Identity{}, errors.New("the token names no e-mail")
	case !c.Verified:
		return Identity{}, errors.New("the token's e-mail is not verified")
	default:
		return Identity{Email: strings.ToLower(c.Email), Groups: c.Groups}, nil
	}
}

// audience is the aud claim: one string or a list.
type audience []string

func (a *audience) UnmarshalJSON(b []byte) error {
	if one := ""; json.Unmarshal(b, &one) == nil {
		*a = audience{one}
		return nil
	}
	return json.Unmarshal(b, (*[]string)(a))
}

func decode(s string, v any) error {
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err == nil {
		err = json.Unmarshal(b, v)
	}
	return err
}

// key returns the realm's key kid. A request that needs the key document read (the cache old or without
// kid) shares the read in flight, or reads it outside the lock; others never wait. With the last read
// failed, a kid the cache lacks is errKeys, never trusted.
func (k *Tokens) key(ctx context.Context, kid string) (*rsa.PublicKey, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	need := func() bool { return k.keys[kid] == nil || k.Now().Sub(k.fetched) >= keysFor }
	for need() && k.reading != nil && ctx.Err() == nil {
		wait := k.reading
		k.mu.Unlock()
		select {
		case <-wait:
		case <-ctx.Done():
		}
		k.mu.Lock()
	}
	now := k.Now()
	if need() && now.Sub(k.tried) >= keysEvery && ctx.Err() == nil {
		k.reading, k.tried = make(chan struct{}), now
		k.mu.Unlock()
		keys, err := k.fetch(context.WithoutCancel(ctx))
		k.mu.Lock()
		if close(k.reading); err == nil {
			k.keys, k.fetched = keys, now
		}
		k.reading, k.err = nil, err
	}
	switch {
	case ctx.Err() != nil || now.Sub(k.fetched) >= keysStale || k.keys[kid] == nil && k.err != nil:
		return nil, fmt.Errorf("%w: %v", errKeys, cmp.Or(ctx.Err(), k.err))
	case k.keys[kid] == nil:
		return nil, fmt.Errorf("the token's key %q is not one of the realm's", kid)
	}
	return k.keys[kid], nil
}

func (k *Tokens) fetch(ctx context.Context) (map[string]*rsa.PublicKey, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, k.KeysURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := k.Client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	var body struct {
		Keys []struct{ Kid, Kty, Use, N, E string }
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s answered %s", k.KeysURL, resp.Status)
	} else if b, _ := io.ReadAll(io.LimitReader(resp.Body, keysMax+1)); len(b) > keysMax {
		return nil, fmt.Errorf("the key document is larger than %d bytes, so it is refused", keysMax)
	} else if err := json.Unmarshal(b, &body); err != nil {
		return nil, err
	}
	keys := map[string]*rsa.PublicKey{}
	for _, e := range body.Keys {
		n, nerr := base64.RawURLEncoding.DecodeString(e.N)
		x, xerr := base64.RawURLEncoding.DecodeString(e.E)
		if e.Kty == "RSA" && e.Use != "enc" && nerr == nil && xerr == nil {
			keys[e.Kid] = &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: int(new(big.Int).SetBytes(x).Int64())}
		}
	}
	return keys, nil
}
