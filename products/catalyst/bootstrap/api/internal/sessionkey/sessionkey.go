// Package sessionkey renews the key that signs the sessions of a Sovereign.
//
// The cutover step parent-release calls POST /api/v1/internal/session-key/renew
// (HandleRenew) once the parent has no access to the Sovereign any more and
// before it asks the parent to let go. This process makes the new key, stores
// it over the old one and signs with it from then on
// (internal/handoverjwt.Signer.Renew). The private key never leaves the
// process and its own volume.
//
// What is then proven: the route signs a probe session with the present key,
// sees the session check accept it, renews the key and sees the same check
// refuse it. The caller gets the refused probe, to present it at the front
// door itself. Every session of the console ends: a person whose session at the
// identity server is still open gets a new one without a code, everybody else
// signs in again.
//
// The renewal first marks the release on this API's own volume
// (internal/released.Mark), so that the parent's signature stays refused
// whatever becomes of the status document of the cutover.
//
// One API serves every region of a Sovereign, so there is one key; a second
// region only routes to it.
package sessionkey

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/openova-io/openova/core/services/shared/sessions"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/deploymentbearer"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/handoverjwt"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/released"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/sacaller"
)

const (
	// callerAccount is the ServiceAccount of the cutover steps that own the
	// Sovereign: ownershipPivot.serviceAccountName of the chart
	// bp-self-sovereign-cutover.
	callerAccount = "sovereign-ops"
	// cutoverNamespaceEnv and its default name the namespace of the cutover
	// Jobs, as internal/handler/cutover.go reads it.
	cutoverNamespaceEnv     = "CATALYST_CUTOVER_NAMESPACE"
	defaultCutoverNamespace = "catalyst"

	// signersKey is the key of the published Secret with the set of keys that
	// verifiers outside this process accept (cmd/api/main.go,
	// handoverSignersJWKSKey).
	signersKey = "signers.jwks"

	// probeLife outlives the Job of the caller, so that a refused probe was
	// refused for its signature and not for its age.
	probeLife = time.Hour
	probeSub  = "session-key-renewal"
)

// Clients returns the cluster client of the TokenReview and of the published
// Secret.
type Clients func() (kubernetes.Interface, error)

// Write stores a strategic merge patch on the published Secret, and on no
// other: the one writer of that Secret in this process (cmd/api/main.go,
// patchHandoverSecret).
type Write func(ctx context.Context, core kubernetes.Interface, patch []byte) error

// Route serves the renewal.
type Route struct {
	signer   *handoverjwt.Signer
	clients  Clients
	write    Write
	sessions func() *auth.Config
	log      *slog.Logger
	now      func() time.Time
}

// New returns the route. signer is the session signer of this process and
// sessions the configuration of the session check of its routes.
func New(signer *handoverjwt.Signer, clients Clients, write Write, sessions func() *auth.Config, log *slog.Logger) *Route {
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return &Route{signer: signer, clients: clients, write: write, sessions: sessions, log: log, now: time.Now}
}

// Renewal is the answer of the route.
type Renewal struct {
	// Replaced and Key are the key identifiers (RFC 7638 thumbprints of the
	// public keys) of the replaced key and of the one in use.
	Replaced string `json:"replaced"`
	Key      string `json:"key"`
	// Probe is a session of the replaced key without a person or a role. The
	// session check refused it before it was answered. ExpiresAt is its end:
	// a refusal after it proves nothing.
	Probe     string    `json:"probe"`
	ExpiresAt time.Time `json:"expiresAt"`
}

// HandleRenew serves POST /api/v1/internal/session-key/renew.
//
//   - 503 not-a-sovereign: SOVEREIGN_FQDN is empty.
//   - 503 signer-unavailable, 503 session-check-unavailable: this process
//     signs or checks no session.
//   - 401 missing-bearer, 502 token-review-failed, 403 unauthorized-sa: the
//     caller is not the ServiceAccount of the cutover step.
//   - 500 renewal-failed: the step is not done. Until the new key is stored
//     the present one stays in use; the call can be repeated, and each
//     repeat makes one more key.
//   - 200 Renewal.
func (rt *Route) HandleRenew(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	bearer := deploymentbearer.Token(r.Header.Get("Authorization"))
	if bearer == "" {
		writeError(w, http.StatusUnauthorized, "missing-bearer", "Authorization: Bearer <serviceaccount-token> header is required")
		return
	}
	if strings.TrimSpace(os.Getenv("SOVEREIGN_FQDN")) == "" {
		writeError(w, http.StatusServiceUnavailable, "not-a-sovereign", "SOVEREIGN_FQDN is empty: this process does not serve a Sovereign")
		return
	}
	if rt.signer == nil {
		writeError(w, http.StatusServiceUnavailable, "signer-unavailable", "this process has no session signer")
		return
	}
	core, err := rt.clients()
	if err != nil {
		writeError(w, http.StatusBadGateway, "token-review-failed", err.Error())
		return
	}
	user, err := sacaller.Validate(r.Context(), core, released.CallerAudience, bearer)
	if err != nil {
		writeError(w, http.StatusBadGateway, "token-review-failed", err.Error())
		return
	}
	if want := caller(); user != want {
		rt.log.Warn("session key: refused a caller", "caller", user)
		writeError(w, http.StatusForbidden, "unauthorized-sa", fmt.Sprintf("token resolved to %q, not %q", user, want))
		return
	}
	cfg := rt.sessions()
	if cfg == nil {
		writeError(w, http.StatusServiceUnavailable, "session-check-unavailable", "this process checks no session")
		return
	}
	done, err := rt.renew(r.Context(), core, cfg)
	if err != nil {
		rt.log.Error("session key: the renewal failed", "caller", user, "err", err)
		writeError(w, http.StatusInternalServerError, "renewal-failed", err.Error())
		return
	}
	rt.log.Info("session key: renewed; every session signed before is refused", "caller", user, "replaced", done.Replaced, "key", done.Key)
	writeJSON(w, http.StatusOK, done)
}

func (rt *Route) renew(ctx context.Context, core kubernetes.Interface, cfg *auth.Config) (Renewal, error) {
	probe, expires, err := rt.probe(cfg.LocalIssuer)
	if err != nil {
		return Renewal{}, err
	}
	if _, err := cfg.ValidateToken(ctx, probe); err != nil {
		return Renewal{}, fmt.Errorf("the session check refuses a session of the present key, so its refusal afterwards would prove nothing: %w", err)
	}
	if err := released.Mark(); err != nil {
		return Renewal{}, fmt.Errorf("mark the release on the volume: %w", err)
	}
	replaced, key, err := rt.signer.Renew(func(keys ...[]byte) error {
		return rt.publish(ctx, core, cfg, keys...)
	})
	if err != nil {
		return Renewal{}, err
	}
	if _, err := cfg.ValidateToken(ctx, probe); err == nil {
		return Renewal{}, errors.New("the session check still accepts a session of the replaced key")
	}
	return Renewal{Replaced: replaced, Key: key, Probe: probe, ExpiresAt: expires}, nil
}

// probe signs a session with the present key that names no person, no role
// and no Organization.
func (rt *Route) probe(issuer string) (string, time.Time, error) {
	id, err := uuid.NewRandom()
	if err != nil {
		return "", time.Time{}, fmt.Errorf("generate jti: %w", err)
	}
	now := rt.now().UTC().Truncate(time.Second)
	expires := now.Add(probeLife)
	token, err := rt.signer.SignCustomClaims(jwt.MapClaims{
		"iss": issuer,
		"sub": probeSub,
		"typ": sessions.TypSession,
		"jti": id.String(),
		"iat": now.Unix(),
		"exp": expires.Unix(),
	})
	return token, expires, err
}

// caller is the TokenReview user name of the cutover step.
func caller() string {
	ns := strings.TrimSpace(os.Getenv(cutoverNamespaceEnv))
	if ns == "" {
		ns = defaultCutoverNamespace
	}
	return "system:serviceaccount:" + ns + ":" + callerAccount
}

// publish writes the set of keys that verifiers outside this process accept:
// keys, the newest last. Every other key leaves the set: those of earlier
// renewals and the parent's, whose signature opens nothing after the release
// (internal/released). The parent's key stays in public.jwk; where that entry
// holds a key of this process, the newest takes its place. A Sovereign without
// the Secret has published no key.
//
// With the same write goes the session check for the services that take a
// session themselves (sessions.DocumentKey): it names the one key in use, so
// they refuse a session of the replaced key as this process does.
func (rt *Route) publish(ctx context.Context, core kubernetes.Interface, cfg *auth.Config, keys ...[]byte) error {
	ns, name, key := Target()
	cur, err := core.CoreV1().Secrets(ns).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read the published keys %s/%s: %w", ns, name, err)
	}
	data := map[string]string{}
	set := make([]json.RawMessage, 0, len(keys))
	for _, k := range keys {
		set = append(set, k)
		if sameKey(cur.Data[key], k) {
			data[key] = string(keys[len(keys)-1])
		}
	}
	doc, err := json.Marshal(map[string][]json.RawMessage{"keys": set})
	if err != nil {
		return err
	}
	data[signersKey] = string(doc)
	check, err := json.Marshal(cfg.Verifier().Document())
	if err != nil {
		return err
	}
	data[sessions.DocumentKey] = string(check)
	patch, err := json.Marshal(map[string]any{"stringData": data})
	if err != nil {
		return err
	}
	if err := rt.write(ctx, core, patch); err != nil {
		return fmt.Errorf("write the published keys %s/%s: %w", ns, name, err)
	}
	return nil
}

// Target names the Secret that holds the published keys, and its key for the
// one public key this Sovereign was born with.
func Target() (ns, name, key string) {
	value := func(env, def string) string {
		if v := strings.TrimSpace(os.Getenv(env)); v != "" {
			return v
		}
		return def
	}
	pod := "catalyst-system"
	if b, err := os.ReadFile("/var/run/secrets/kubernetes.io/serviceaccount/namespace"); err == nil && len(b) > 0 {
		pod = strings.TrimSpace(string(b))
	}
	return value("CATALYST_HANDOVER_PUBKEY_SECRET_NAMESPACE", pod),
		value("CATALYST_HANDOVER_PUBKEY_SECRET_NAME", "catalyst-handover-jwt-public"),
		value("CATALYST_HANDOVER_PUBKEY_SECRET_KEY", "public.jwk")
}

// sameKey compares two JWKs by the RSA key they hold.
func sameKey(a, b []byte) bool {
	type rsaKey struct{ N, E string }
	var x, y rsaKey
	return json.Unmarshal(a, &x) == nil && json.Unmarshal(b, &y) == nil && x == y && x.N != ""
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func writeError(w http.ResponseWriter, status int, code, detail string) {
	writeJSON(w, status, map[string]string{"error": code, "detail": detail})
}
