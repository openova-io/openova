package ownerkey

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"maps"
	"mime"
	"net"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/openova-io/openova/core/controllers/pkg/cloudkey"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/audit"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/clusterwrite"
)

const (
	maxBody      = 16 << 10
	perMinute    = 5
	storeMount   = "secret"
	auditEntered = "cloud-key-entered"
	auditCheck   = "cloud-key-check-requested"
	auditShared  = "cloud-key-marked-shared"
	auditUnused  = "cloud-key-marked-unused"
)

// The records of the cloud key below catalyst/cloud/<provider>/ of the secret store.
const (
	pathOwn    = "sovereign"
	pathNext   = "sovereign-next"
	pathShared = "sovereign-shared"
)

// The lists of fingerprints in the entry pathShared.
const (
	listShared   = "fingerprints" // something else uses the key
	listReplaced = "replaced"     // the Sovereign ended it
	listUnused   = "unused"       // the owner says that nothing else uses it
)

var providerName = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)

// Store is the secret store. No value of a key is ever taken out of it:
// UpdateKVv2, which reads, serves the lists of fingerprints, and of a key that
// waits its time and its fingerprint.
type Store interface {
	PutKVv2(ctx context.Context, mount, path string, data map[string]any) error
	UpdateKVv2(ctx context.Context, mount, path string, change func(held map[string]any) (map[string]any, error)) error
}

// Cloud is the cloud whose key the Sovereign runs on.
type Cloud struct {
	Provider string
	Fields   []string // the fields every key of the cloud has
	Minted   bool     // the platform mints the key: no owner enters one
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
	// Replacement is the job that replaces the key after the cutover.
	Replacement Replacement
	// Cloud answers which cloud the Sovereign runs on.
	Cloud func(ctx context.Context) (Cloud, error)
	// Pages answers where the owner makes a key at the cloud; empty when nobody says.
	Pages func(ctx context.Context, provider string) Pages
	// Audit publishes one audit event.
	Audit func(ctx context.Context, ev audit.Event)
}

// Route shows the owner what the Sovereign needs for its cloud key, takes a new
// key and starts what works with it. The key is write only: no answer, log line or audit event holds
// a value of the key or its length, and no text of a parser or
// of the store is passed on, because either may quote the body. A fingerprint is
// in one answer alone: the notice that asks about the old key names it.
type Route struct {
	log  *slog.Logger
	deps Deps
	now  func() time.Time

	mu   sync.Mutex
	seen []time.Time // the acts admitted in the last minute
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
	refuseTier     = refusal{http.StatusForbidden, "owner-only", "Only an owner of the Sovereign may see and supply its cloud key."}
	refuseRate     = refusal{http.StatusTooManyRequests, "too-many-tries", "Too many tries in one minute. Wait a minute, then try again."}
	refuseNoStore  = refusal{http.StatusServiceUnavailable, "store-unavailable", "The secret store is not connected. Nothing was stored."}
	refuseStatus   = refusal{http.StatusServiceUnavailable, "status-unavailable", "The cutover status could not be read. Nothing was stored."}
	refuseClosed   = refusal{http.StatusConflict, "not-requested", "The Sovereign does not ask for a cloud key now. Nothing was stored."}
	refuseSettled  = refusal{http.StatusConflict, "nothing-to-check", "Nothing about the cloud key is open."}
	refuseNoJob    = refusal{http.StatusServiceUnavailable, "replacement-not-installed", "This Sovereign has no job that replaces the cloud key yet. Update the Sovereign, then try again. Nothing was stored."}
	refuseJob      = refusal{http.StatusServiceUnavailable, "replacement-unavailable", "The job that replaces the cloud key did not answer. Try again."}
	refuseRunning  = refusal{http.StatusConflict, "key-in-use", "The Sovereign is working with a stored key right now. Try again when that has ended."}
	refuseBody     = refusal{http.StatusBadRequest, "invalid-body", "Send every requested field once, each filled in, and nothing else."}
	refuseSame     = refusal{http.StatusUnprocessableEntity, "bootstrap-key", "This is, in whole or in part, the key the Sovereign uses already. Create a new key at the cloud and supply every part of that one."}
	refuseCurrent  = refusal{http.StatusUnprocessableEntity, "is-current-key", "This is the key the Sovereign uses now. It was not stored again. Create a new key at the cloud."}
	refuseOld      = refusal{http.StatusUnprocessableEntity, "is-old-key", "This is the key that is being replaced. It was not stored again. Create a new key at the cloud."}
	refuseReplaced = refusal{http.StatusUnprocessableEntity, "is-replaced-key", "This key was replaced already, and a replaced key does not come back. Nothing was stored."}
	refuseNoRecord = refusal{http.StatusServiceUnavailable, "cannot-compare", "The key could not be compared with the key the Sovereign uses now. Nothing was stored."}
	refuseWhich    = refusal{http.StatusBadRequest, "invalid-body", "Name the key to mark: current or old."}
	refuseOnlyOld  = refusal{http.StatusBadRequest, "invalid-body", "Only the old key can be named as one that nothing else uses."}
	refuseNotAsked = refusal{http.StatusConflict, "not-asked", "The Sovereign does not ask about the old key now. Nothing was noted."}
	refuseOther    = refusal{http.StatusConflict, "not-the-old-key", "The old key is another one by now. Nothing was noted. Load the page again."}
	refuseMarked   = refusal{http.StatusConflict, "is-shared-key", "The old key is marked as used by something else, and that mark stays. The Sovereign does not end it."}
	refuseNoKey    = refusal{http.StatusConflict, "no-such-key", "The Sovereign knows no such key. Nothing was marked."}
	refuseCloud    = refusal{http.StatusServiceUnavailable, "cloud-unavailable", "The cloud of this Sovereign could not be read. Nothing was stored."}
	refuseStore    = refusal{http.StatusBadGateway, "store-failed", "The secret store did not take it. Try again."}
)

// Read handles GET /api/v1/sovereign/cloud-key: the state of the cloud key and
// the notice, for the owner alone.
func (rt *Route) Read(w http.ResponseWriter, r *http.Request) {
	if no := mayAct(auth.ClaimsFromContext(r.Context())); no != nil {
		answer(w, no.status, map[string]string{"error": no.code, "detail": no.detail})
		return
	}
	status, err := rt.deps.Status(r.Context())
	if err != nil {
		rt.log.Error("cloud key: the cutover status is unreadable", "err", err)
		answer(w, refuseStatus.status, map[string]string{"error": refuseStatus.code, "detail": refuseStatus.detail})
		return
	}
	view := KeyViewOf(status)
	if pivotFailed(status) && (view.Notice == nil || !view.Notice.TakesKey) {
		if c, no := rt.supplied(r.Context(), status); no == nil {
			view.Notice = &Notice{record: record{Reason: ReasonPivotFailed, Provider: c.Provider, Fields: c.Fields}, TakesKey: true, Steps: []string{}}
		}
	}
	rt.offer(r.Context(), status, &view)
	rt.guardOld(r.Context(), status, &view)
	if view.Notice != nil {
		view.Notice.show(rt.deps.Pages(r.Context(), view.Notice.Provider))
	}
	answer(w, http.StatusOK, view)
}

// Put handles PUT /api/v1/sovereign/cloud-key and, for one release, its first
// address PUT /api/v1/sovereign/cutover/own-cloud-key.
func (rt *Route) Put(w http.ResponseWriter, r *http.Request) {
	rt.act(w, r, auditEntered, rt.store)
}

// Check handles POST /api/v1/sovereign/cloud-key/check: the owner has done
// something at the cloud and asks the Sovereign to look now.
func (rt *Route) Check(w http.ResponseWriter, r *http.Request) {
	rt.act(w, r, auditCheck, rt.check)
}

// MarkShared handles POST /api/v1/sovereign/cloud-key/shared: the owner says
// that something else uses the key in use, or the one before it. There is no
// way back for a key: only a new key gets a new answer.
func (rt *Route) MarkShared(w http.ResponseWriter, r *http.Request) {
	rt.act(w, r, auditShared, func(r *http.Request) (done, *refusal) { return rt.mark(r, listShared) })
}

// MarkUnused handles POST /api/v1/sovereign/cloud-key/unused: the owner says
// that nothing else uses the old key, whose last use the cloud does not tell.
// The Sovereign then switches it off and deletes it later, after the same waits
// and checks as ever; a mark that something else uses the key wins over it.
func (rt *Route) MarkUnused(w http.ResponseWriter, r *http.Request) {
	rt.act(w, r, auditUnused, func(r *http.Request) (done, *refusal) { return rt.mark(r, listUnused) })
}

// done is what came of one act: the cloud, the answer, and which key it was about.
type done struct {
	provider, result, key string
	// staysShared: the owner said that nothing else uses the key, and it was
	// named as shared before.
	staysShared bool
}

// act runs one act of the owner behind the session, the tier and the rate
// limit, and records it once, whatever came of it.
func (rt *Route) act(w http.ResponseWriter, r *http.Request, auditType string, do func(*http.Request) (done, *refusal)) {
	claims := auth.ClaimsFromContext(r.Context())
	var did done
	no := mayAct(claims)
	if no == nil && !rt.admit() {
		no = &refuseRate
	}
	if no == nil {
		did, no = do(r)
	}
	if no != nil {
		outcome := "denied"
		if no.status >= http.StatusInternalServerError {
			outcome = "error"
		}
		rt.record(r, claims, auditType, did, outcome, no.code)
		answer(w, no.status, map[string]string{"error": no.code, "detail": no.detail})
		return
	}
	rt.record(r, claims, auditType, did, "ok", did.result)
	said := map[string]any{"result": did.result}
	if did.staysShared {
		said["staysShared"] = true
	}
	answer(w, http.StatusOK, said)
}

// mayAct admits an owner of the Sovereign. The tier of a session bound to one
// Organization is its tier there.
func mayAct(claims *auth.Claims) *refusal {
	if claims == nil || strings.TrimSpace(claims.Email) == "" {
		return &refuseSession
	}
	if !clusterwrite.OwnerTier(claims) || strings.TrimSpace(claims.Org) != "" {
		return &refuseTier
	}
	return nil
}

// ask is the key the Sovereign asks for now, and where it goes.
type ask struct {
	provider string
	fields   []string
	path     string
	start    func(ctx context.Context) error
	waits    bool // the old key is switched off: the key is taken after its end
}

// asked reads which key the Sovereign can take now. A cutover of an earlier
// release reads the one it asked for at .../sovereign. Every other key goes to
// .../sovereign-next: the pivot tries it first when it has failed, and after
// the cutover the replacement moves every reader to it.
func (rt *Route) asked(ctx context.Context, status map[string]string) (ask, *refusal) {
	view := ViewOf(status)
	if q := view.OwnerKeyRequest; q != nil && providerName.MatchString(q.Provider) {
		a := ask{provider: q.Provider, fields: q.Fields, path: pathOwn, start: rt.deps.Fire}
		if pivotRuns(status, view.OwnerWait) {
			return a, &refuseRunning
		}
		return a, nil
	}
	a := ask{path: pathNext, start: rt.deps.Replacement.Start}
	failed := pivotFailed(status)
	if n := KeyViewOf(status).Notice; n != nil && n.TakesKey {
		a.provider, a.fields = n.Provider, n.Fields
	} else if failed || status["cutoverComplete"] == "true" {
		c, no := rt.supplied(ctx, status)
		if no != nil {
			return ask{}, no
		}
		a.provider, a.fields = c.Provider, c.Fields
	} else {
		return ask{}, &refuseClosed
	}
	if failed {
		a.start = rt.deps.Fire
		return a, nil
	}
	// A replacement that is not finished finds the key at its next look, and
	// decides by the state of the old key when it takes it.
	running, no := rt.running(ctx)
	a.waits = status[stateKey] == stateDisabled
	if running || a.waits {
		a.start = func(context.Context) error { return nil }
	}
	return a, no
}

// offer adds what the owner can do after the cutover without being asked, and
// the key that he entered and that is not taken yet.
func (rt *Route) offer(ctx context.Context, status map[string]string, view *KeyView) {
	if status["cutoverComplete"] != "true" || view.State == "" {
		return
	}
	if view.Notice == nil || !view.Notice.TakesKey {
		if a, no := rt.asked(ctx, status); no == nil {
			view.Enter = &Request{Provider: a.provider, Fields: a.fields}
		}
	}
	store := rt.deps.Store()
	if store == nil || view.State != stateReplacing && view.State != stateDisabled {
		return
	}
	c, err := rt.deps.Cloud(ctx)
	if err != nil || !providerName.MatchString(c.Provider) {
		return
	}
	if err := store.UpdateKVv2(ctx, storeMount, keyPath(c.Provider, pathNext), func(held map[string]any) (map[string]any, error) {
		view.Waiting = waitingOf(held, status)
		return nil, nil
	}); err != nil {
		rt.log.Warn("cloud key: whether a key waits cannot be read", "provider", c.Provider, "kind", storeKind(ctx, err))
	}
}

// guardOld reads the mark of the old key itself where the notice offers its end,
// which it does only for the key that the status calls old:
// the owner may have marked it after the notice was written. A mark that cannot
// be read counts as one.
func (rt *Route) guardOld(ctx context.Context, status map[string]string, view *KeyView) {
	if view.Notice == nil || !view.Notice.MayDeleteOldKey && !view.Notice.CanConfirmUnused {
		return
	}
	store, print := rt.deps.Store(), printsOf(status).Old
	if store == nil || print == "" {
		view.keepOld()
		return
	}
	marked, err := listed(ctx, store, view.Notice.Provider, listShared, print)
	if err != nil {
		rt.log.Warn("cloud key: the mark of the old key cannot be read", "provider", view.Notice.Provider, "kind", storeKind(ctx, err))
	}
	if marked {
		view.CanMarkShared = slices.DeleteFunc(view.CanMarkShared, func(key string) bool { return key == keyOld })
	}
	if marked || err != nil {
		view.keepOld()
	}
}

func keyPath(provider, name string) string { return "catalyst/cloud/" + provider + "/" + name }

// listed tells whether one list of the entry pathShared holds the fingerprint.
func listed(ctx context.Context, store Store, provider, name, print string) (bool, error) {
	found := false
	err := store.UpdateKVv2(ctx, storeMount, keyPath(provider, pathShared), func(held map[string]any) (map[string]any, error) {
		list, err := printList(held, name)
		found = slices.Contains(list, print)
		return nil, err
	})
	return found, err
}

// supplied answers the cloud of a key that an owner may enter. The fields are
// those of the key of the bring-up where the status records them.
func (rt *Route) supplied(ctx context.Context, status map[string]string) (Cloud, *refusal) {
	c, err := rt.deps.Cloud(ctx)
	if err != nil || !c.Minted && !providerName.MatchString(c.Provider) {
		rt.log.Error("cloud key: the cloud of this Sovereign is unreadable", "err", err)
		return Cloud{}, &refuseCloud
	}
	var names map[string]string
	if parse(status[bootstrapSecretKeysKey], &names) && len(names) > 0 {
		c.Fields = slices.Sorted(maps.Keys(names))
	}
	if c.Minted || !fieldNames(c.Fields) {
		return Cloud{}, &refuseClosed
	}
	return c, nil
}

func (rt *Route) running(ctx context.Context) (bool, *refusal) {
	running, err := rt.deps.Replacement.Running(ctx)
	if errors.Is(err, ErrNoReplacement) {
		return false, &refuseNoJob
	}
	if err != nil {
		rt.log.Error("cloud key: the replacement cannot be read", "err", err)
		return false, &refuseJob
	}
	return running, nil
}

// store judges the request and writes the key with the owner's answer whether
// something else uses it too. A nil refusal is "stored". That something else uses
// a key goes one way: its fingerprint is on the lasting list before the key is
// written, and no later answer takes it off.
func (rt *Route) store(r *http.Request) (done, *refusal) {
	ctx := r.Context()
	store := rt.deps.Store()
	if store == nil {
		return done{}, &refuseNoStore
	}
	status, err := rt.deps.Status(ctx)
	if err != nil {
		rt.log.Error("own cloud key refused: the cutover status is unreadable", "err", err)
		return done{}, &refuseStatus
	}
	a, no := rt.asked(ctx, status)
	did := done{provider: a.provider}
	if no != nil {
		return did, no
	}
	creds, word, ok := readKey(r, a.fields)
	if !ok {
		return did, &refuseBody
	}
	// A key without a fingerprint cannot be told apart: its mark says nothing,
	// and every reader of it takes the key as shared.
	print, known := cloudkey.Fingerprint(a.provider, creds), printsOf(status)
	said := print != "" && word != nil && *word // the owner says that something else uses it
	shared := word == nil || *word
	if said {
		// First of all: a key that is not taken below, whatever the reason, may
		// still be in use, and what its owner says of it stands.
		if no := rt.keepShared(ctx, store, a.provider, print); no != nil {
			return did, no
		}
	}
	if print != "" {
		switch print {
		case known.Current:
			return did, &refuseCurrent
		case known.Old:
			return did, &refuseOld
		}
		// A replaced key does not come back, whatever the owner's answer to it is.
		before, err := listed(ctx, store, a.provider, listReplaced, print)
		if err != nil {
			rt.log.Error("own cloud key refused: the list of the replaced keys is unreadable", "provider", a.provider, "kind", storeKind(ctx, err))
			return did, &refuseNoRecord
		}
		if before {
			return did, &refuseReplaced
		}
	}
	same, err := rt.isBootstrapKey(ctx, status, creds, a.path == pathOwn)
	if err != nil {
		rt.log.Error("own cloud key refused: no comparison with the bootstrap key", "provider", a.provider, "err", err)
		return did, &refuseNoRecord
	}
	if same {
		return did, &refuseSame
	}
	switch {
	case print == "", said:
	case shared:
		if no := rt.keepShared(ctx, store, a.provider, print); no != nil {
			return did, no
		}
	default:
		if shared, err = listed(ctx, store, a.provider, listShared, print); err != nil {
			rt.log.Error("own cloud key refused: the list of the shared keys is unreadable", "provider", a.provider, "kind", storeKind(ctx, err))
			return did, &refuseNoRecord
		}
		did.staysShared = shared
	}
	if err := store.PutKVv2(ctx, storeMount, keyPath(a.provider, a.path), map[string]any{
		"credentials": creds, "mode": "supplied", "origin": "owner", "shared": shared, "fingerprint": print,
		"storedAt": rt.now().UTC().Format(time.RFC3339),
	}); err != nil {
		// Not the error: the store may have quoted the body in it.
		rt.log.Error("own cloud key refused: the secret store did not take it", "provider", a.provider, "kind", storeKind(ctx, err))
		return did, &refuseStore
	}
	// The key lies in the store: a start that fails costs time, not the key,
	// and "Check now" starts it again.
	if err := a.start(ctx); err != nil {
		rt.log.Warn("own cloud key stored; nothing works with it yet", "provider", a.provider, "err", err)
		did.result = "stored-not-started"
		return did, nil
	}
	did.result = "stored"
	if a.waits {
		did.result = "waiting"
	}
	return did, nil
}

// keepShared puts the fingerprint of an entered key on the lasting list of the
// keys that something else uses.
func (rt *Route) keepShared(ctx context.Context, store Store, provider, print string) *refusal {
	err := store.UpdateKVv2(ctx, storeMount, keyPath(provider, pathShared), func(held map[string]any) (map[string]any, error) {
		return withPrint(held, listShared, print)
	})
	switch {
	case err == nil:
		return nil
	case errors.Is(err, errReplaced):
		return &refuseReplaced
	}
	rt.log.Error("own cloud key refused: its mark was not stored", "provider", provider, "kind", storeKind(ctx, err))
	return &refuseStore
}

// check starts one run of the replacement; a run that works already is enough.
func (rt *Route) check(r *http.Request) (done, *refusal) {
	ctx := r.Context()
	status, err := rt.deps.Status(ctx)
	if err != nil {
		rt.log.Error("cloud key: the cutover status is unreadable", "err", err)
		return done{}, &refuseStatus
	}
	n := KeyViewOf(status).Notice
	if n == nil {
		return done{}, &refuseSettled
	}
	did := done{provider: n.Provider}
	running, no := rt.running(ctx)
	if no != nil {
		return did, no
	}
	if running {
		did.result = "running"
		return did, nil
	}
	if err := rt.deps.Replacement.Start(ctx); err != nil {
		rt.log.Error("cloud key: the replacement did not start", "provider", n.Provider, "err", err)
		return did, &refuseJob
	}
	did.result = "started"
	return did, nil
}

// mark adds the fingerprint of the named key to one of the two lists of the
// owner and starts one run, so that a key marked as shared that is switched off
// already comes back at once. The mark stands without that run: every run
// reads the lists before it ends a key. "Nothing else uses it" names its key by
// the fingerprint the owner was shown: a page that stayed open while the old key
// became another one confirms nothing.
func (rt *Route) mark(r *http.Request, name string) (done, *refusal) {
	ctx := r.Context()
	store := rt.deps.Store()
	if store == nil {
		return done{}, &refuseNoStore
	}
	var body struct {
		Key         string  `json:"key"`
		Fingerprint *string `json:"fingerprint"`
	}
	if !readBody(r, &body) || body.Key != keyCurrent && body.Key != keyOld || name != listUnused && body.Fingerprint != nil {
		return done{}, &refuseWhich
	}
	did := done{key: body.Key}
	if name == listUnused && body.Key != keyOld {
		return did, &refuseOnlyOld
	}
	status, err := rt.deps.Status(ctx)
	if err != nil {
		rt.log.Error("cloud key: the cutover status is unreadable", "err", err)
		return did, &refuseStatus
	}
	if n := KeyViewOf(status).Notice; name == listUnused && (n == nil || !n.CanConfirmUnused) {
		return did, &refuseNotAsked
	}
	print := printsOf(status).of(body.Key)
	if print == "" {
		return did, &refuseNoKey
	}
	if name == listUnused && (body.Fingerprint == nil || *body.Fingerprint != print) {
		return did, &refuseOther
	}
	c, err := rt.deps.Cloud(ctx)
	if err != nil || !providerName.MatchString(c.Provider) {
		rt.log.Error("cloud key: the cloud of this Sovereign is unreadable", "err", err)
		return did, &refuseCloud
	}
	did.provider = c.Provider
	if err := store.UpdateKVv2(ctx, storeMount, keyPath(c.Provider, pathShared), func(held map[string]any) (map[string]any, error) {
		return withPrint(held, name, print)
	}); errors.Is(err, errReplaced) {
		return did, &refuseReplaced
	} else if errors.Is(err, errMarked) {
		return did, &refuseMarked
	} else if err != nil {
		rt.log.Error("cloud key: the mark was not stored", "provider", c.Provider, "kind", storeKind(ctx, err))
		return did, &refuseStore
	}
	did.result = "marked"
	running, err := rt.deps.Replacement.Running(ctx)
	if err == nil && !running {
		err = rt.deps.Replacement.Start(ctx)
	}
	if err != nil {
		rt.log.Warn("cloud key marked; no run was started", "list", name, "provider", c.Provider, "err", err)
		did.result = "marked-not-started"
	}
	return did, nil
}

var (
	errReplaced = errors.New("the key was replaced already")
	errMarked   = errors.New("the key is marked as shared")
)

// withPrint is the entry with the fingerprint added to one of its lists and
// everything else in it kept; nil when the list holds the fingerprint already.
func withPrint(held map[string]any, name, print string) (map[string]any, error) {
	if gone, err := printList(held, listReplaced); err != nil {
		return nil, err
	} else if slices.Contains(gone, print) {
		return nil, errReplaced
	}
	if name == listUnused {
		if shared, err := printList(held, listShared); err != nil {
			return nil, err
		} else if slices.Contains(shared, print) {
			return nil, errMarked
		}
	}
	marked, err := printList(held, name)
	if err != nil || slices.Contains(marked, print) {
		return nil, err
	}
	next := map[string]any{}
	maps.Copy(next, held)
	next[name] = append(marked, print)
	return next, nil
}

// printList reads one list of fingerprints. One that cannot be read is an
// error, never an empty one.
func printList(held map[string]any, name string) ([]string, error) {
	raw, ok := held[name]
	if !ok || raw == nil {
		return nil, nil
	}
	list, ok := raw.([]any)
	if !ok {
		return nil, errors.New("a list of fingerprints has another form")
	}
	prints := make([]string, 0, len(list)+1)
	for _, v := range list {
		p, ok := v.(string)
		if !ok {
			return nil, errors.New("a list of fingerprints has another form")
		}
		prints = append(prints, p)
	}
	return prints, nil
}

// pivotFailed tells whether the cutover ended at the step that takes the cloud key.
func pivotFailed(status map[string]string) bool {
	return status["cutoverComplete"] != "true" && status["failedStep"] == pivotStep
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
// error may quote the body. shared is nil where the body does not say whether
// something else uses the key, which means that something does: the product never
// ends such a key.
func readKey(r *http.Request, fields []string) (creds map[string]string, shared *bool, ok bool) {
	var body struct {
		Credentials map[string]string `json:"credentials"`
		Shared      *bool             `json:"cloudCredentialShared"`
	}
	if !readBody(r, &body) {
		return nil, nil, false
	}
	if len(body.Credentials) != len(fields) {
		return nil, nil, false
	}
	out := make(map[string]string, len(fields))
	for _, f := range fields {
		v := strings.TrimSpace(body.Credentials[f]) // a pasted key often ends in a line break
		if v == "" || strings.ContainsFunc(v, unicode.IsControl) {
			return nil, nil, false
		}
		out[f] = v
	}
	return out, body.Shared, len(out) == len(body.Credentials)
}

// readBody reads one JSON value of a limited size without unknown members.
func readBody(r *http.Request, into any) bool {
	if ct, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || ct != "application/json" {
		return false
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	if err != nil || len(raw) > maxBody {
		return false
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if dec.Decode(into) != nil {
		return false
	}
	_, err = dec.Token()
	return errors.Is(err, io.EOF)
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
// never "different". No error holds a value. A cutover of an earlier release
// records the fields before it asks for a key (needRecord).
func (rt *Route) isBootstrapKey(ctx context.Context, status, creds map[string]string, needRecord bool) (bool, error) {
	var names map[string]string
	recorded := parse(status[bootstrapSecretKeysKey], &names) && len(names) > 0
	if !recorded && needRecord {
		return false, errors.New("the status holds no record of the bootstrap key's fields")
	}
	data, err := rt.deps.Bootstrap(ctx)
	if err != nil {
		return false, err
	}
	if !recorded {
		return holdsPart(data, creds)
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

// holdsPart compares without the record of the fields, which only a cutover of
// an earlier release wrote: a part of the key anywhere in the Secret is that key.
func holdsPart(data map[string][]byte, creds map[string]string) (bool, error) {
	held := map[string]bool{}
	for _, v := range data {
		if s := strings.TrimSpace(string(v)); s != "" {
			held[s] = true
		}
	}
	if len(held) == 0 {
		return false, errors.New("the bootstrap Secret holds nothing to compare with")
	}
	for field, v := range creds {
		if !placeField(field) && held[v] {
			return true, nil
		}
	}
	return false, nil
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

// record writes one log line and one audit event: who, which cloud, the outcome.
func (rt *Route) record(r *http.Request, claims *auth.Claims, auditType string, did done, result, outcome string) {
	actor, deployment, tier := "unauthenticated", "", ""
	if claims != nil {
		actor, deployment, tier = clusterwrite.Actor(claims, r), claims.DeploymentID, claims.Tier
	}
	rt.log.Info("cloud key", "act", auditType, "actor", actor, "provider", did.provider, "key", did.key, "outcome", outcome)
	detail := "provider=" + did.provider + " outcome=" + outcome
	if did.key != "" {
		detail += " key=" + did.key
	}
	rt.deps.Audit(r.Context(), audit.Event{
		AuditType: auditType, Timestamp: rt.now().UTC(), Actor: actor, SovereignID: deployment,
		Result: result, Tier: tier, Detail: detail,
	})
}

func answer(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
