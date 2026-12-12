// Package broker serves the HTTP routes of the access controller (ADR-0033).
// This file is port 8081, where a session pod's agent reports ready and closed
// and puts the chunks of its recording (ingest.go).
// Who may call: a report names a session by UID and is taken only from the
// address of that session's own pod (status.podIP, else the pod status.podRef
// names), read from the TCP peer, never a header; any other caller gets 403.
// On the network, allow-guacamole admits only pods of guacamole (and the
// kubelet's probes), and the session's own policy lets its pod send here.
// One writer: the handler records the report and wakes the session reconciler,
// which writes the status; it answers 204 once that is written, else 503 after
// Wait, so the agent tries again and no report is lost to a restart.
package broker

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"

	accessv1 "github.com/openova-io/openova/core/controllers/access/api/v1alpha1"
)

// Signal is what the agent of one session reported. TokenAccessor names the
// OpenBao token of the session pod's mount (kind database, ACC-132): the
// reconciler revokes it at close, and with it the lease of the session's
// database user.
type Signal struct {
	Ready, Closed        bool
	CredentialID, Reason string
	TokenAccessor        string
	Connections          int32 // the tunnels the broker opened (ACC-107)
}

// tokenAccessor is the form of an OpenBao token accessor the broker accepts.
var tokenAccessor = regexp.MustCompile(`^[A-Za-z0-9.-]{1,128}$`)

type entry struct {
	sig     Signal
	waiters []chan struct{}
}

// Signals holds the reports until the session reconciler has written them;
// Wake carries the session of each report to it (a channel source).
type Signals struct {
	mu   sync.Mutex
	m    map[types.UID]*entry
	Wake chan event.GenericEvent
}

// NewSignals makes an empty store.
func NewSignals() *Signals {
	return &Signals{m: map[types.UID]*entry{}, Wake: make(chan event.GenericEvent, 128)}
}

// Post records a report of s and wakes the reconciler; the channel closes
// once the reconciler has written it.
func (x *Signals) Post(s *accessv1.AccessSession, report func(*Signal)) <-chan struct{} {
	done := make(chan struct{})
	x.mu.Lock()
	if x.m[s.UID] == nil {
		x.m[s.UID] = &entry{}
	}
	e := x.m[s.UID]
	report(&e.sig)
	e.waiters = append(e.waiters, done)
	x.mu.Unlock()
	select { // a full queue drops the wake-up: the post then times out and the agent tries again
	case x.Wake <- event.GenericEvent{Object: s}:
	default:
	}
	return done
}

// Get returns what the agent of a session has reported.
func (x *Signals) Get(uid types.UID) Signal {
	x.mu.Lock()
	defer x.mu.Unlock()
	if e := x.m[uid]; e != nil {
		return e.sig
	}
	return Signal{}
}

// Applied says the reconciler wrote the status that reflects seen: the
// reports it covers are answered, unless a newer one came in. With final the
// entry is dropped.
func (x *Signals) Applied(uid types.UID, seen Signal, final bool) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if e := x.m[uid]; e != nil && e.sig == seen {
		for _, w := range e.waiters {
			close(w)
		}
		e.waiters = nil
		if final {
			delete(x.m, uid)
		}
	}
}

// Internal is the handler of port 8081.
type Internal struct {
	Reader  client.Reader // the manager's cache: sessions and session pods
	Signals *Signals
	Wait    time.Duration
	Ingest  *Ingest // the chunks of the recordings (ingest.go)
}

// ServeHTTP answers POST /internal/v1/sessions/{uid}/ready and .../closed,
// and PUT .../streams/{stream}/chunks/{seq}.
func (h *Internal) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	rest, ok := strings.CutPrefix(r.URL.Path, "/internal/v1/sessions/")
	uid, route, _ := strings.Cut(rest, "/")
	if m := chunkRoute.FindStringSubmatch(route); ok && uid != "" && m != nil {
		h.chunk(w, r, types.UID(uid), m[1], m[2])
		return
	}
	if !ok || uid == "" || (route != "ready" && route != "closed") {
		fail(w, http.StatusNotFound, "not-found", "no such route")
		return
	}
	if r.Method != http.MethodPost {
		fail(w, http.StatusMethodNotAllowed, "method-not-allowed", "POST only")
		return
	}
	var body struct{ CredentialID, Reason, TokenAccessor *string }
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	dec.DisallowUnknownFields()
	err := dec.Decode(&body)
	var report func(*Signal)
	switch {
	case err != nil:
	case body.TokenAccessor != nil && !tokenAccessor.MatchString(*body.TokenAccessor):
	case route == "ready" && body.Reason == nil && body.CredentialID != nil && *body.CredentialID != "" && len(*body.CredentialID) <= 256:
		report = func(s *Signal) { s.Ready, s.CredentialID = true, *body.CredentialID }
	case route == "closed" && body.CredentialID == nil && body.Reason != nil && slices.Contains(accessv1.EndReasons, *body.Reason):
		report = func(s *Signal) { s.Closed, s.Reason = true, *body.Reason }
	}
	if report != nil && body.TokenAccessor != nil {
		ready := report
		report = func(s *Signal) { ready(s); s.TokenAccessor = *body.TokenAccessor }
	}
	if report == nil {
		fail(w, http.StatusBadRequest, "bad-body", "ready takes {credentialID, tokenAccessor?}, closed takes {reason, tokenAccessor?}, one of the end reasons")
		return
	}
	s, podIP, err := h.find(r.Context(), types.UID(uid))
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	switch {
	case err != nil:
		fail(w, http.StatusServiceUnavailable, "unavailable", err.Error())
	case s == nil:
		fail(w, http.StatusNotFound, "not-found", "no session has this UID")
	case podIP == "":
		fail(w, http.StatusServiceUnavailable, "not-started", "the session's pod has no address yet")
	case host != podIP:
		fail(w, http.StatusForbidden, "address-mismatch", "the caller is not the session's pod")
	default:
		timer := time.NewTimer(h.Wait)
		defer timer.Stop()
		select {
		case <-h.Signals.Post(s, report):
			w.WriteHeader(http.StatusNoContent)
		case <-timer.C:
			fail(w, http.StatusServiceUnavailable, "not-applied", "the session was not updated in time; try again")
		case <-r.Context().Done():
		}
	}
}

// find returns the session of a UID and the address its pod has.
func (h *Internal) find(ctx context.Context, uid types.UID) (*accessv1.AccessSession, string, error) {
	var list accessv1.AccessSessionList
	if err := h.Reader.List(ctx, &list); err != nil {
		return nil, "", err
	}
	i := slices.IndexFunc(list.Items, func(s accessv1.AccessSession) bool { return s.UID == uid })
	if i < 0 {
		return nil, "", nil
	}
	s := &list.Items[i]
	if s.Status.PodIP != "" || s.Status.PodRef == nil {
		return s, s.Status.PodIP, nil
	}
	var p corev1.Pod
	if err := h.Reader.Get(ctx, types.NamespacedName{Namespace: s.Status.PodRef.Namespace, Name: s.Status.PodRef.Name}, &p); client.IgnoreNotFound(err) != nil {
		return nil, "", err
	}
	if p.Labels["access.openova.io/session-uid"] != string(uid) {
		return s, "", nil
	}
	return s, p.Status.PodIP, nil
}

func fail(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": code, "message": msg})
}

// Server runs the internal port as a runnable of the manager, on the copy
// that holds the lease, where the reconciler that writes the reports runs.
type Server struct {
	Addr    string
	Handler http.Handler
}

// NeedLeaderElection is true: only the leader's reconciler writes reports.
func (s Server) NeedLeaderElection() bool { return true }

// Start serves until ctx ends.
func (s Server) Start(ctx context.Context) error {
	srv := &http.Server{Addr: s.Addr, Handler: s.Handler, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		<-ctx.Done()
		shut, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shut)
	}()
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
