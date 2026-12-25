package ownerkey

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/audit"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/clusterwrite"
)

const (
	maxBody    = 16 << 10
	perMinute  = 5
	storeMount = "secret"
	auditType  = "cutover-own-cloud-key"
)

var providerName = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)

// Store is the write side of the secret store. The route holds nothing that reads.
type Store interface {
	PutKVv2(ctx context.Context, mount, path string, data map[string]any) error
}

// Deps is what the route needs of the platform; each is asked per request.
type Deps struct {
	// Status reads the cutover status ConfigMap.
	Status func(ctx context.Context) (map[string]string, error)
	// Bootstrap reads the Secret that holds the key of the bring-up.
	Bootstrap func(ctx context.Context) (map[string][]byte, error)
	// Store answers the secret store, nil when none is wired.
	Store func() Store
	// Fire starts the cutover engine; an engine that runs already is no error.
	Fire func(ctx context.Context) error
	// Audit publishes one audit event.
	Audit func(ctx context.Context, ev audit.Event)
}

// Route takes the owner's own cloud key and writes it to the path the
// ownership pivot reads. Write only: no answer, log line or audit event holds
// a value of the key, its length or a digest of it, and no text of a parser or
// of the store is passed on, because either may quote the body.
type Route struct {
	log  *slog.Logger
	deps Deps
	now  func() time.Time

	mu   sync.Mutex
	seen []time.Time // the writes admitted in the last minute
}

// New builds the route.
func New(log *slog.Logger, deps Deps) *Route {
	return &Route{log: log, deps: deps, now: time.Now}
}

// refusal is one fixed answer: nothing in it comes from the request.
type refusal struct {
	status int
	code   string
	detail string
}

var (
	refuseSession  = refusal{http.StatusUnauthorized, "unauthenticated", "Sign in again."}
	refuseTier     = refusal{http.StatusForbidden, "owner-only", "Only an owner of the Sovereign may supply its cloud key."}
	refuseRate     = refusal{http.StatusTooManyRequests, "too-many-tries", "Too many tries in one minute. Wait a minute, then try again."}
	refuseNoStore  = refusal{http.StatusServiceUnavailable, "store-unavailable", "The secret store is not connected. Nothing was stored."}
	refuseStatus   = refusal{http.StatusServiceUnavailable, "status-unavailable", "The cutover status could not be read. Nothing was stored."}
	refuseClosed   = refusal{http.StatusConflict, "not-requested", "The cutover does not ask for a cloud key now. Nothing was stored."}
	refuseRunning  = refusal{http.StatusConflict, "key-in-use", "The cutover is working with the stored key right now. Try again when this step has ended."}
	refuseBody     = refusal{http.StatusBadRequest, "invalid-body", "Send every requested field once, each filled in, and nothing else."}
	refuseSame     = refusal{http.StatusUnprocessableEntity, "bootstrap-key", "This is, in whole or in part, the key the Sovereign was built with. Create a new key at the cloud and supply every part of that one."}
	refuseNoRecord = refusal{http.StatusServiceUnavailable, "cannot-compare", "The key could not be compared with the key the Sovereign was built with. Nothing was stored."}
	refuseStore    = refusal{http.StatusBadGateway, "store-failed", "The secret store did not take the key. Try again."}
)

// Put handles PUT /api/v1/sovereign/cutover/own-cloud-key.
func (rt *Route) Put(w http.ResponseWriter, r *http.Request) {
	claims := auth.ClaimsFromContext(r.Context())
	if claims == nil || strings.TrimSpace(claims.Email) == "" {
		rt.refuse(w, r, claims, "", refuseSession)
		return
	}
	// The tier of a session bound to one Organization is its tier there.
	if !clusterwrite.OwnerTier(claims) || strings.TrimSpace(claims.Org) != "" {
		rt.refuse(w, r, claims, "", refuseTier)
		return
	}
	if !rt.admit() {
		rt.refuse(w, r, claims, "", refuseRate)
		return
	}
	provider, no := rt.store(r)
	if no != nil {
		rt.refuse(w, r, claims, provider, *no)
		return
	}
	rt.record(r, claims, provider, "ok", "stored")
	// The key lies in the store: a start that fails costs time, not the key.
	// The reconciler, or the owner's "Check now", starts the chain later.
	if err := rt.deps.Fire(r.Context()); err != nil {
		rt.log.Warn("own cloud key stored; the cutover engine did not start", "provider", provider, "err", err)
	}
	answer(w, http.StatusOK, map[string]string{"result": "stored"})
}

// store judges the request and writes the key; a nil refusal is "stored".
func (rt *Route) store(r *http.Request) (string, *refusal) {
	ctx := r.Context()
	store := rt.deps.Store()
	if store == nil {
		return "", &refuseNoStore
	}
	status, err := rt.deps.Status(ctx)
	if err != nil {
		rt.log.Error("own cloud key refused: the cutover status is unreadable", "err", err)
		return "", &refuseStatus
	}
	view := ViewOf(status)
	req := view.OwnerKeyRequest
	if req == nil || !providerName.MatchString(req.Provider) {
		return "", &refuseClosed
	}
	if pivotRuns(status, view.OwnerWait) {
		return req.Provider, &refuseRunning
	}
	creds, ok := readKey(r, req.Fields)
	if !ok {
		return req.Provider, &refuseBody
	}
	same, err := rt.isBootstrapKey(ctx, status, creds)
	if err != nil {
		rt.log.Error("own cloud key refused: no comparison with the bootstrap key", "provider", req.Provider, "err", err)
		return req.Provider, &refuseNoRecord
	}
	if same {
		return req.Provider, &refuseSame
	}
	if err := store.PutKVv2(ctx, storeMount, "catalyst/cloud/"+req.Provider+"/sovereign", map[string]any{
		"credentials": creds, "mode": "supplied", "storedAt": rt.now().UTC().Format(time.RFC3339),
	}); err != nil {
		// Not the error: the store may have quoted the body in it.
		rt.log.Error("own cloud key refused: the secret store did not take it", "provider", req.Provider, "kind", storeKind(ctx, err))
		return req.Provider, &refuseStore
	}
	return req.Provider, nil
}

// pivotRuns tells whether the pivot works with a key it accepted: a key that
// changes under it would leave half of the platform on the old one.
func pivotRuns(status map[string]string, wait *Wait) bool {
	if wait != nil && strings.HasPrefix(wait.Reason, "own-key-") {
		return false
	}
	return status["currentStep"] == pivotStep && status["failedStep"] != pivotStep
}

// readKey reads exactly the requested fields. It answers no reason: a parser's
// error may quote the body.
func readKey(r *http.Request, fields []string) (map[string]string, bool) {
	if ct, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || ct != "application/json" {
		return nil, false
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	if err != nil || len(raw) > maxBody {
		return nil, false
	}
	var body struct {
		Credentials map[string]string `json:"credentials"`
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if dec.Decode(&body) != nil {
		return nil, false
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, false
	}
	if len(body.Credentials) != len(fields) {
		return nil, false
	}
	out := make(map[string]string, len(fields))
	for _, f := range fields {
		v := strings.TrimSpace(body.Credentials[f]) // a pasted key often ends in a line break
		if v == "" || strings.ContainsFunc(v, unicode.IsControl) {
			return nil, false
		}
		out[f] = v
	}
	return out, len(out) == len(body.Credentials)
}

// storeKind says of a refused write only what kind of failure it was.
func storeKind(ctx context.Context, err error) string {
	var net net.Error
	switch {
	case ctx.Err() != nil:
		return "the request ended"
	case errors.As(err, &net) && net.Timeout():
		return "timeout"
	case errors.As(err, &net):
		return "not reached"
	default:
		return "refused"
	}
}

// placeField tells whether a field of a key says only where the key works.
// Two keys of one project share it. Every other field identifies the key, also
// one this code does not know. The ownership pivot has the same rule.
func placeField(name string) bool {
	return strings.HasSuffix(name, "project") || strings.HasSuffix(name, "project_id") || strings.HasSuffix(name, "region")
}

// isBootstrapKey compares the key with the one of the bring-up, as the pivot
// does: one equal identifying field makes it that key, for the end of the
// bootstrap key would end that part too. What cannot be compared is an error,
// never "different". No error holds a value.
func (rt *Route) isBootstrapKey(ctx context.Context, status, creds map[string]string) (bool, error) {
	var names map[string]string
	if !parse(status[bootstrapSecretKeysKey], &names) || len(names) == 0 {
		return false, errors.New("the status holds no record of the bootstrap key's fields")
	}
	data, err := rt.deps.Bootstrap(ctx)
	if err != nil {
		return false, err
	}
	same, compared := false, false
	for field, key := range names {
		if placeField(field) {
			continue
		}
		held := strings.TrimSpace(string(data[key]))
		if held == "" {
			return false, errors.New("the bootstrap Secret does not hold every recorded field")
		}
		compared = true
		same = same || creds[field] == held
	}
	if !compared {
		return false, errors.New("the status records no field that identifies the bootstrap key")
	}
	return same, nil
}

// admit is the rate limit: a few writes a minute for the whole process.
func (rt *Route) admit() bool {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	now := rt.now()
	kept := rt.seen[:0]
	for _, t := range rt.seen {
		if now.Sub(t) < time.Minute {
			kept = append(kept, t)
		}
	}
	rt.seen = kept
	if len(rt.seen) >= perMinute {
		return false
	}
	rt.seen = append(rt.seen, now)
	return true
}

func (rt *Route) refuse(w http.ResponseWriter, r *http.Request, claims *auth.Claims, provider string, no refusal) {
	result := "denied"
	if no.status >= http.StatusInternalServerError {
		result = "error"
	}
	rt.record(r, claims, provider, result, no.code)
	answer(w, no.status, map[string]string{"error": no.code, "detail": no.detail})
}

// record writes one log line and one audit event: who, which cloud, the outcome.
func (rt *Route) record(r *http.Request, claims *auth.Claims, provider, result, outcome string) {
	actor, deployment, tier := "unauthenticated", "", ""
	if claims != nil {
		actor, deployment, tier = clusterwrite.Actor(claims, r), claims.DeploymentID, claims.Tier
	}
	rt.log.Info("own cloud key", "actor", actor, "provider", provider, "outcome", outcome)
	rt.deps.Audit(r.Context(), audit.Event{
		AuditType: auditType, Timestamp: rt.now().UTC(), Actor: actor, SovereignID: deployment,
		Result: result, Tier: tier, Detail: "provider=" + provider + " outcome=" + outcome,
	})
}

func answer(w http.ResponseWriter, status int, body map[string]string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
