package notifycallers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"os"
	"sort"
	"sync"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/kubeconfigroute"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/lifecycle"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// PrimaryCluster names the first region's cluster in a registration; another
// region goes by its own name.
const PrimaryCluster = "primary"

// RemoveTries bounds the tries to remove a caller.
const RemoveTries = 5

const (
	registerTimeout = time.Minute
	// registerTries is how often, over about two hours, a registration is tried
	// at the short pauses. A child that cannot be read for that long is compared
	// again at growing pauses for as long as it exists (compareDelay).
	registerTries = 60
	// lateDoublings bounds those pauses to about an hour.
	lateDoublings = 5
)

var (
	// ErrNoKubeconfig says that no cluster of the child can be read from here.
	ErrNoKubeconfig = errors.New("no kubeconfig of this Sovereign is stored here")
	// ErrGone says that the child is wiped or released, or its record deleted.
	ErrGone = errors.New("the deployment is wiped, released or deleted")
)

// RetryDelay is the pause after the try-th failure: 5 seconds, doubled up to
// 2 minutes, with a fifth of jitter. A test shortens it.
var RetryDelay = func(try int) time.Duration {
	d := 2 * time.Minute
	if try < 5 {
		d = 5 * time.Second << try
	}
	return d - d/10 + rand.N(d/5) //nolint:gosec // the spread of a repeat, no secret
}

// Pause waits RetryDelay(try) and reports whether the caller tries again: false
// when ctx has ended.
func Pause(ctx context.Context, try int) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(RetryDelay(try)):
		return true
	}
}

// compareDelay is the pause before the registration of a child is compared with
// its regions again: RetryDelay, and after registerTries failures that pause
// doubled up to about an hour. Its jitter keeps the children apart.
func compareDelay(try int) time.Duration {
	return RetryDelay(try) << min(max(try+2-registerTries, 0), lateDoublings)
}

// Child is one child Sovereign as the API's records hold it.
type Child struct {
	ID   string
	FQDN string
	// MailMode is the MAIL_MODE the create decided. It names the account of the
	// child that calls (subject).
	MailMode string
	// Regions are the regions the create asked for, the first one first.
	Regions []provisioner.RegionSpec
	// Gone reports whether the child is wiped, being wiped or released, or its
	// record is deleted. It says so before Remove is called, and it reads the
	// record as it is now: a release puts another one in its place.
	Gone func() bool
	// Kubeconfigs gives the kubeconfig file of each cluster that is stored now.
	Kubeconfigs func() map[string]string
}

// Ended reports whether a deployment of this status has no right to send
// notices through this Sovereign.
func Ended(status string) bool {
	return status == "wiping" || status == "wiped" || status == lifecycle.StatusReleased
}

// subject is the account of the child that calls this service: its notification
// service in the MAIL_MODE parent, which forwards, and else its API, which
// keeps its own mail server and sends the codes itself (ADR-0045). The service
// keeps one subject for each caller.
func (c Child) subject() string {
	switch c.MailMode {
	case "parent", "relay":
		return Subject
	}
	return APISubject
}

// OwnService is the client of the notification service this Sovereign runs
// itself, or nil. An API that is itself a caller of its parent's service
// (IsCaller) may register nobody there, so it has none. A variable for tests.
var OwnService = func() *Client {
	if IsCaller(os.Getenv) {
		return nil
	}
	return FromEnv(os.Getenv)
}

// Registrar keeps the registrations of the child Sovereigns. The service trusts
// a child by the public signing keys of the child's clusters; the registrar
// reads them with the kubeconfig each region sends once, and puts them.
//
// The state is the stored kubeconfigs, so after a restart the same registration
// is put again.
type Registrar struct {
	Log *slog.Logger
	// Keys reads the published signing keys (/openid/v1/jwks) of the cluster
	// behind a kubeconfig file.
	Keys func(ctx context.Context, path string) ([]byte, error)
}

// runs holds the running registration loops by child: the child as it was last
// given, and whether the loop goes round once more for it. wake is closed with
// again, so a new login is not held back by a long pause.
type runs struct {
	mu  sync.Mutex
	run map[string]*run
}

type run struct {
	child Child
	again bool
	wake  chan struct{}
}

var registrations = runs{run: map[string]*run{}}

// begin reports whether the caller starts the loop of the child; a loop that
// runs is told to go round once more instead.
func (r *runs) begin(child Child) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	running, ok := r.run[child.ID]
	if !ok {
		r.run[child.ID] = &run{child: child, again: true}
		return true
	}
	if !running.again {
		close(running.wake)
	}
	running.child, running.again = child, true
	return false
}

// next gives the child to go round for and the channel that is closed when it
// is given anew, or ends the loop.
func (r *runs) next(id string) (Child, <-chan struct{}, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	running := r.run[id]
	if !running.again {
		delete(r.run, id)
		return Child{}, nil, false
	}
	running.again, running.wake = false, make(chan struct{})
	return running.child, running.wake, true
}

// Idle reports whether no registration runs.
func Idle() bool {
	registrations.mu.Lock()
	defer registrations.mu.Unlock()
	return len(registrations.run) == 0
}

// Register starts the registration of the child and returns at once: it never
// holds up the kubeconfig PUT that asks for it. On a Sovereign without a
// notification service it does nothing.
func (r Registrar) Register(child Child) {
	if OwnService() == nil || !registrations.begin(child) {
		return
	}
	go func() {
		for {
			now, wake, more := registrations.next(child.ID)
			if !more {
				return
			}
			r.registerUntilDone(now, wake)
		}
	}()
}

// registerUntilDone compares the registration with the stored regions until it
// holds them all, the child is gone, or the child is given anew. It has no last
// try: a region that answers after hours is registered without a new login.
func (r Registrar) registerUntilDone(child Child, wake <-chan struct{}) {
	ctx := context.Background()
	for try := 0; ; try++ {
		state, err := r.Put(ctx, child)
		switch {
		case err == nil:
			// A region without a kubeconfig is registered when it hands one in.
			r.Log.Info("notification caller registered", "id", child.ID, "clusters", state.Clusters, "missing", state.Missing)
			return
		case errors.Is(err, ErrGone), errors.Is(err, ErrNoKubeconfig):
			return
		case try+1 >= registerTries:
			r.Log.Error("notification caller still not registered; it is compared again, at once with POST /api/v1/deployments/{id}/notification-caller",
				"id", child.ID, "tries", try+1, "missing", state.Missing, "err", err)
		default:
			r.Log.Warn("notification caller not registered yet", "id", child.ID, "try", try+1, "missing", state.Missing, "err", err)
		}
		select {
		case <-wake:
			return
		case <-time.After(compareDelay(try)):
		}
	}
}

// State is a registration compared with the regions of the child.
type State struct {
	// Clusters are the clusters whose keys the service holds.
	Clusters []string
	// Missing are the regions that handed no kubeconfig in, and the cluster
	// whose keys could not be read. It is never nil.
	Missing []string
}

// Put reads the keys of every region and puts the whole set. The set is all or
// nothing: the service replaces the keys it holds, so a set without a region
// that did not answer would lock that region out.
//
// One cluster may be stored under two names: a repeated call at first boot
// stores the first region under its own name as well. The service refuses a set
// that holds one key twice, so each key goes in once, under the first name, and
// Put gives the names it registered.
func (r Registrar) Put(ctx context.Context, child Child) (State, error) {
	state := State{Missing: []string{}}
	client := OwnService()
	if client == nil {
		return state, fmt.Errorf("this Sovereign runs no notification service (%s)", EnvURL)
	}
	if child.Gone() {
		return state, ErrGone
	}
	ctx, cancel := context.WithTimeout(ctx, registerTimeout)
	defer cancel()
	paths := child.Kubeconfigs()
	if len(paths) == 0 {
		return state, ErrNoKubeconfig
	}
	if paths[PrimaryCluster] == "" {
		state.Missing = append(state.Missing, PrimaryCluster)
	}
	state.Missing = append(state.Missing, kubeconfigroute.Unreported(child.Regions, paths)...)
	names := make([]string, 0, len(paths))
	for name := range paths {
		names = append(names, name)
	}
	sort.Slice(names, func(a, b int) bool {
		if first := names[a] == PrimaryCluster; first || names[b] == PrimaryCluster {
			return first
		}
		return names[a] < names[b]
	})
	reg := Registration{DisplayName: child.FQDN, Subject: child.subject()}
	clusters := make([]string, 0, len(names))
	// A cluster publishes its key in the same bytes at every read.
	taken := map[string]bool{}
	for _, cluster := range names {
		document, err := r.Keys(ctx, paths[cluster])
		if err != nil {
			state.Missing = append(state.Missing, cluster)
			return state, fmt.Errorf("signing keys of cluster %s: %w", cluster, err)
		}
		keys, err := KeysOf(cluster, document)
		if err != nil {
			state.Missing = append(state.Missing, cluster)
			return state, err
		}
		before := len(reg.Keys)
		for _, key := range keys {
			if !taken[string(key.JWK)] {
				taken[string(key.JWK)] = true
				reg.Keys = append(reg.Keys, key)
			}
		}
		if len(reg.Keys) > before {
			clusters = append(clusters, cluster)
		}
	}
	// The child may have gone while its keys were read. Its removal waits for
	// this PUT, or this PUT is not made.
	defer lockCaller(child.ID)()
	if child.Gone() {
		return state, ErrGone
	}
	if err := client.Put(ctx, child.ID, reg); err != nil {
		return state, err
	}
	state.Clusters = clusters
	return state, nil
}

// callerLocks holds one lock per child. Under it a registration looks whether
// the child is gone and writes, and a removal deletes.
var callerLocks sync.Map

// lockCaller takes the lock of the child and gives the function that frees it.
func lockCaller(id string) func() {
	mu, _ := callerLocks.LoadOrStore(id, &sync.Mutex{})
	mu.(*sync.Mutex).Lock()
	return mu.(*sync.Mutex).Unlock
}

// Remove takes the child's right to send away and returns at once. The child
// is gone (Child.Gone) before the call, so no registration writes after it. A
// failure is logged with the call that removes the caller by hand; it never
// stops what ended the child.
func (r Registrar) Remove(id string) { r.remove(id, func() {}) }

// remove is Remove that calls ended once the service holds no caller of the child.
func (r Registrar) remove(id string, ended func()) {
	client := OwnService()
	if client == nil {
		return
	}
	go func() {
		ctx := context.Background()
		for try := 0; ; try++ {
			unlock := lockCaller(id)
			err := client.Remove(ctx, id)
			unlock()
			if err == nil {
				r.Log.Info("notification caller removed", "id", id)
				ended()
				return
			}
			if try+1 >= RemoveTries {
				r.Log.Error("notification caller not removed; remove it with DELETE /v1/callers/{id} of the notification service",
					"id", id, "tries", try+1, "err", err)
				return
			}
			Pause(ctx, try)
		}
	}()
}

// Released ends the registration of a released child that chose its own mail
// service and keeps it for one that stays with the parent (ADR-0044 N9). A
// child that did not say keeps it too: its sign-in codes may still go through
// this parent (ADR-0045). It returns at once and calls ended when the caller is
// removed: not after RemoveTries failures, nor without a notification service.
func (r Registrar) Released(id, mailService string, ended func()) {
	switch mailService {
	case lifecycle.MailServiceOwn:
		r.remove(id, ended)
	case "":
		r.Log.Warn("the released child did not say which mail service it uses: its notification caller stays; remove it with DELETE /v1/callers/{id} of the notification service when it has its own", "id", id)
	}
}

// Refused answers a request to register a child that is not a sovereign-admin's
// or names no deployment, and reports whether it did.
func Refused(w http.ResponseWriter, sovereignAdmin, found bool) bool {
	switch {
	case !sovereignAdmin:
		answer(w, http.StatusForbidden, map[string]any{"error": "forbidden", "message": "only a sovereign-admin registers a notification caller",
			"status": http.StatusForbidden, "code": "403"})
	case !found:
		answer(w, http.StatusNotFound, map[string]any{"error": "not-found", "message": "no such deployment",
			"status": http.StatusNotFound, "code": "404"})
	default:
		return false
	}
	return true
}

// Serve answers a request to register the child now: it reads the keys of every
// region again and puts the whole set. It writes nothing on the child and may
// be repeated. The answer names each region that is missing.
func (r Registrar) Serve(w http.ResponseWriter, req *http.Request, child Child) {
	if OwnService() == nil {
		answer(w, http.StatusServiceUnavailable, map[string]any{"error": "unavailable", "message": "this Sovereign runs no notification service"})
		return
	}
	state, err := r.Put(req.Context(), child)
	switch {
	case errors.Is(err, ErrGone):
		answer(w, http.StatusConflict, map[string]any{"error": "wiped", "message": ErrGone.Error()})
	case errors.Is(err, ErrNoKubeconfig):
		answer(w, http.StatusConflict, map[string]any{"error": "no-kubeconfig",
			"message": ErrNoKubeconfig.Error() + ": put the public keys of its clusters with PUT /v1/callers/" + child.ID + " of the notification service"})
	case err != nil:
		r.Log.Error("notification caller not registered", "id", child.ID, "err", err)
		answer(w, http.StatusBadGateway, map[string]any{"error": "not-registered", "missing": state.Missing,
			"message": "the keys of a cluster could not be read or the notification service did not take them; the log of this API names the cause"})
	default:
		answer(w, http.StatusOK, map[string]any{"id": child.ID, "clusters": state.Clusters, "missing": state.Missing})
	}
}

func answer(w http.ResponseWriter, status int, body map[string]any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body) // the caller went away: nobody to tell
}
