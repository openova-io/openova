// Package broker serves the HTTP routes of the access controller (ADR-0033).
// This file is port 8081, where a session pod's agent reports ready and closed
// and puts the chunks of its recording (ingest.go), and where catalyst-api
// sends a reviewer's disposition of a finding (ACC-204), with a token of the
// audience access-disposition that a token review names catalyst-api's.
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
	"unicode/utf8"

	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/log"

	accessv1 "github.com/openova-io/openova/core/controllers/access/api/v1alpha1"
	"github.com/openova-io/openova/core/controllers/access/internal/events"
	"github.com/openova-io/openova/core/controllers/access/internal/recording"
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
	// Recorded is what the recorder wrote of each stream, stated once with
	// closed; nil until then, and when it cannot say that this is all of it.
	Recorded *[]accessv1.RecordingStream
}

// maxClosed is the longest body of ready and closed: a closed states three
// streams at most for each connection of the session.
const maxClosed = 1 << 20

// validStreams says whether every stream is one a recorder can have written.
func validStreams(streams []accessv1.RecordingStream) bool {
	seen := map[string]bool{}
	for _, st := range streams {
		if seen[st.Name] || !recording.ValidStream(st.Name) || !hexDigest.MatchString(st.Chain) || st.Chunks < 1 || st.Bytes < 0 || st.Unconfirmed != 0 {
			return false
		}
		seen[st.Name] = true
	}
	return true
}

// tokenAccessor is the form of an OpenBao token accessor the broker accepts.
var tokenAccessor = regexp.MustCompile(`^[A-Za-z0-9.-]{1,128}$`)

type entry struct {
	sig     Signal
	waiters []chan struct{}
}

// Signals holds the reports until the session reconciler has written them;
// Wake carries the session of each report to it (a channel source). It also
// keeps the action review gave each finding (key "<session uid>/<finding
// id>") until the session's status records it (ACC-204).
type Signals struct {
	mu      sync.Mutex
	m       map[types.UID]*entry
	decided map[string]string
	Wake    chan event.GenericEvent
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
	// Broker writes and announces a reviewer's disposition (ACC-204); until it
	// is set the route answers 503. Disposer is the user name of the one
	// account that may send one, catalyst-api's; empty, none may.
	Broker       *Broker
	Disposer     string
	Authenticate func(ctx context.Context, token string) (string, error) // nil: a token review for DispositionAudience
}

// DispositionAudience is the audience of the token catalyst-api sends with a
// reviewer's disposition: a token of the default audience is refused.
const DispositionAudience = "access-disposition"

// errDisposed is a finding another disposition reached first.
var errDisposed = errors.New("the finding has a disposition already")

// dispositionRoute is {name}/findings/{id}/disposition, after the namespace.
var dispositionRoute = regexp.MustCompile(`^([a-z0-9][-a-z0-9.]{0,252})/findings/([A-Za-z0-9._:-]{1,128})/disposition$`)

// ServeHTTP answers POST /internal/v1/sessions/{uid}/ready and .../closed,
// PUT .../streams/{stream}/chunks/{seq}, and POST
// /internal/v1/sessions/{namespace}/{name}/findings/{id}/disposition.
func (h *Internal) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	rest, ok := strings.CutPrefix(r.URL.Path, "/internal/v1/sessions/")
	uid, route, _ := strings.Cut(rest, "/")
	if m := chunkRoute.FindStringSubmatch(route); ok && uid != "" && m != nil {
		h.chunk(w, r, types.UID(uid), m[1], m[2])
		return
	}
	if m := dispositionRoute.FindStringSubmatch(route); ok && uid != "" && m != nil {
		h.dispose(w, r, types.NamespacedName{Namespace: uid, Name: m[1]}, m[2])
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
	var body struct {
		CredentialID, Reason, TokenAccessor *string
		Streams                             *[]accessv1.RecordingStream
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxClosed))
	dec.DisallowUnknownFields()
	err := dec.Decode(&body)
	var report func(*Signal)
	switch {
	case err != nil:
	case body.TokenAccessor != nil && !tokenAccessor.MatchString(*body.TokenAccessor):
	case body.Streams != nil && (route != "closed" || !validStreams(*body.Streams)):
	case route == "ready" && body.Reason == nil && body.CredentialID != nil && *body.CredentialID != "" && len(*body.CredentialID) <= 256:
		report = func(s *Signal) { s.Ready, s.CredentialID = true, *body.CredentialID }
	case route == "closed" && body.CredentialID == nil && body.Reason != nil && slices.Contains(accessv1.EndReasons, *body.Reason):
		report = func(s *Signal) {
			s.Closed, s.Reason = true, *body.Reason
			if body.Streams != nil {
				s.Recorded = body.Streams
			}
		}
	}
	if report != nil && body.TokenAccessor != nil {
		ready := report
		report = func(s *Signal) { ready(s); s.TokenAccessor = *body.TokenAccessor }
	}
	if report == nil {
		fail(w, http.StatusBadRequest, "bad-body", "ready takes {credentialID, tokenAccessor?}, closed takes {reason, tokenAccessor?, streams?}, one of the end reasons and the streams the recorder wrote")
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

// The decisions a reviewer may record on a finding.
var decisions = []string{"confirmed", "dismissed"}

// dispose records a reviewer's decision on one finding of a session, sent by
// catalyst-api on behalf of the reviewer it names in by: once only, never by
// the session's own subject. It announces finding_disposed first, then writes
// the disposition, and answers 204; a session that keeps a finding without a
// disposition is not deleted (the reconciler's expire).
func (h *Internal) dispose(w http.ResponseWriter, r *http.Request, key types.NamespacedName, id string) {
	if r.Method != http.MethodPost {
		fail(w, http.StatusMethodNotAllowed, "method-not-allowed", "POST only")
		return
	}
	if !h.disposer(w, r) {
		return
	}
	var body struct{ By, Decision, Comment string }
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil || body.By == "" || len(body.By) > 254 || !slices.Contains(decisions, body.Decision) ||
		utf8.RuneCountInString(body.Comment) > 300 {
		fail(w, http.StatusBadRequest, "bad-body", "a disposition takes {by, decision: confirmed or dismissed, comment of at most 300 characters}")
		return
	}
	ctx, b := r.Context(), h.Broker
	var s accessv1.AccessSession
	err := b.Reader.Get(ctx, key, &s)
	switch {
	case apierrors.IsNotFound(err):
		fail(w, http.StatusNotFound, "not-found", "no such session")
		return
	case err != nil:
		fail(w, http.StatusServiceUnavailable, "unavailable", "the session could not be read")
		return
	}
	f := findingOf(&s, id)
	switch {
	case f == nil:
		fail(w, http.StatusNotFound, "not-found", "the session has no such finding")
		return
	case strings.EqualFold(body.By, s.Spec.Subject.Email):
		fail(w, http.StatusForbidden, "own-session", "no one disposes of a finding of their own session")
		return
	case f.Disposition != nil:
		fail(w, http.StatusConflict, "disposed", "the finding has a disposition already")
		return
	}
	if err := b.send(ctx, events.SubjectFindingDisposed, string(s.UID)+"/disposition/"+id, events.FindingDisposed{SessionUID: string(s.UID),
		Namespace: s.Namespace, Session: s.Name, FindingID: id, By: body.By, Decision: body.Decision}); err != nil {
		log.FromContext(ctx).Error(err, "finding_disposed was not sent", "session", key, "finding", id)
		fail(w, http.StatusServiceUnavailable, "unavailable", "the disposition could not be announced; try again")
		return
	}
	at := metav1.NewTime(b.Now())
	err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var cur accessv1.AccessSession
		if err := b.Reader.Get(ctx, key, &cur); apierrors.IsNotFound(err) || err == nil && cur.UID != s.UID {
			return errSessionGone
		} else if err != nil {
			return err
		}
		f := findingOf(&cur, id)
		switch {
		case f == nil:
			return errSessionGone
		case f.Disposition != nil && (f.Disposition.By != body.By || f.Disposition.Decision != body.Decision):
			return errDisposed // another reviewer's, written since the read
		case f.Disposition != nil:
			return nil
		}
		f.Disposition = &accessv1.FindingDisposition{By: body.By, At: at, Decision: body.Decision, Comment: body.Comment}
		return b.Client.Status().Update(ctx, &cur)
	})
	switch {
	case errors.Is(err, errSessionGone):
		fail(w, http.StatusNotFound, "not-found", "the session or its finding is gone")
	case errors.Is(err, errDisposed):
		fail(w, http.StatusConflict, "disposed", "the finding has a disposition already")
	case err != nil:
		log.FromContext(ctx).Error(err, "the disposition was not written", "session", key, "finding", id)
		fail(w, http.StatusServiceUnavailable, "unavailable", "the disposition could not be written; try again")
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

// disposer answers a caller that is not the disposing account; nil Broker or
// an empty Disposer refuse every caller.
func (h *Internal) disposer(w http.ResponseWriter, r *http.Request) bool {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if token = strings.TrimSpace(token); !ok || token == "" {
		w.Header().Set("WWW-Authenticate", `Bearer realm="`+DispositionAudience+`"`)
		fail(w, http.StatusUnauthorized, "unauthenticated", "a disposition needs a bearer token of the audience "+DispositionAudience)
		return false
	}
	if h.Broker == nil {
		fail(w, http.StatusServiceUnavailable, "unavailable", "the dispositions are not served yet")
		return false
	}
	auth := h.Authenticate
	if auth == nil {
		auth = h.tokenReview
	}
	user, err := auth(r.Context(), token)
	switch {
	case errors.Is(err, errUnauthenticated):
		w.Header().Set("WWW-Authenticate", `Bearer realm="`+DispositionAudience+`", error="invalid_token"`)
		fail(w, http.StatusUnauthorized, "unauthenticated", "the token is not a token of the audience "+DispositionAudience)
	case err != nil:
		log.FromContext(r.Context()).Error(err, "the token of a disposition could not be reviewed")
		fail(w, http.StatusServiceUnavailable, "unavailable", "the token could not be reviewed")
	case h.Disposer == "" || user != h.Disposer:
		fail(w, http.StatusForbidden, "not-disposer", "only catalyst-api's account sends a disposition")
	default:
		return true
	}
	return false
}

// tokenReview has the API server review the token for DispositionAudience.
func (h *Internal) tokenReview(ctx context.Context, token string) (string, error) {
	tr := &authenticationv1.TokenReview{Spec: authenticationv1.TokenReviewSpec{Token: token, Audiences: []string{DispositionAudience}}}
	if err := h.Broker.Client.Create(ctx, tr); err != nil {
		return "", err
	}
	if !tr.Status.Authenticated || !slices.Contains(tr.Status.Audiences, DispositionAudience) {
		return "", errUnauthenticated
	}
	return tr.Status.User.Username, nil
}

// findingOf is the finding of the session s with this id, nil without one.
func findingOf(s *accessv1.AccessSession, id string) *accessv1.ReviewFinding {
	if s.Status.Review == nil {
		return nil
	}
	for i := range s.Status.Review.Findings {
		if s.Status.Review.Findings[i].ID == id {
			return &s.Status.Review.Findings[i]
		}
	}
	return nil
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

// Decided returns the action kept for a finding.
func (x *Signals) Decided(key string) (string, bool) {
	x.mu.Lock()
	defer x.mu.Unlock()
	a, ok := x.decided[key]
	return a, ok
}

// Decide keeps the action given to a finding.
func (x *Signals) Decide(key, action string) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.decided == nil {
		x.decided = map[string]string{}
	}
	x.decided[key] = action
}

// Forget drops the action kept for a finding the status records.
func (x *Signals) Forget(key string) {
	x.mu.Lock()
	defer x.mu.Unlock()
	delete(x.decided, key)
}

// ForgetSession drops the actions kept for the findings of a session that ended.
func (x *Signals) ForgetSession(uid string) {
	x.mu.Lock()
	defer x.mu.Unlock()
	for k := range x.decided {
		if strings.HasPrefix(k, uid+"/") {
			delete(x.decided, k)
		}
	}
}
