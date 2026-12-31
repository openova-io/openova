package broker

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	accessv1 "github.com/openova-io/openova/core/controllers/access/api/v1alpha1"
	"github.com/openova-io/openova/core/controllers/access/internal/events"
	"github.com/openova-io/openova/core/controllers/access/internal/kinds"
	"github.com/openova-io/openova/core/controllers/pkg/natsbus"
)

// AnnotationOpening holds the id of the session's opening event.
const AnnotationOpening = "access.openova.io/opening-id"

type openRequest struct {
	Namespace        string `json:"namespace"`
	Grant            string `json:"grant"`
	Target           string `json:"target"`
	Account          string `json:"account"`
	BreakGlassReason string `json:"breakGlassReason"`
}

// opening is what the checks allow, or their refusal. account is the grant's,
// or for break-glass the one the body names.
type opening struct {
	target                 *accessv1.AccessTarget
	grant, reason, account string
	notAfter               time.Time
	status                 int
	code, sentence         string
	location               string // the broker of the target's region, which opens it (ACC-250)
}

func refuse(status int, code, format string, a ...any) opening {
	return opening{status: status, code: code, sentence: fmt.Sprintf(format, a...)}
}

// open is POST /api/v1/sessions: the checks, session_opened (and
// break_glass_used) acknowledged by the stream, and only then the session.
func (b *Broker) open(w http.ResponseWriter, r *http.Request) {
	id, _ := identityOf(r)
	var req openRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	dec.DisallowUnknownFields()
	err := dec.Decode(&req)
	b.opening.Lock()
	defer b.opening.Unlock()
	o := b.check(r.Context(), id, req)
	switch {
	case r.Header.Get(HeaderNotice) != "true":
		o = refuse(http.StatusBadRequest, "notice-not-accepted", "the notice that the session is recorded and reviewed was not accepted")
	case err != nil || req.Namespace == "" || (req.Grant == "" && req.Target == "") || (req.Grant != "" && req.BreakGlassReason != ""):
		o = refuse(http.StatusBadRequest, "bad-body", "the body names a namespace and either a grant, or a target and a break-glass reason")
	}
	if o.location != "" {
		w.Header().Set("Location", o.location)
		answer(w, o.status, map[string]string{"error": o.code, "message": o.sentence, "location": o.location})
		return
	}
	if o.code != "" {
		fail(w, o.status, o.code, o.sentence)
		return
	}
	openingID, t := natsbus.NewID(), o.target
	s := &accessv1.AccessSession{ObjectMeta: metav1.ObjectMeta{Namespace: req.Namespace, Annotations: map[string]string{AnnotationOpening: openingID}},
		Spec: accessv1.AccessSessionSpec{TargetRef: accessv1.LocalRef{Name: t.Name}, Subject: accessv1.Subject{Email: id.Email}, Account: o.account,
			NotAfter: metav1.NewTime(o.notAfter.UTC().Truncate(time.Second)), Controls: t.SessionControls(o.reason != ""), ClientAddress: id.Address}}
	s.Spec.RetentionDays, s.Spec.ReviewerGroups = t.Retention()
	if o.grant != "" {
		s.Spec.GrantRef = &accessv1.LocalRef{Name: o.grant}
	} else {
		s.Spec.BreakGlass = &accessv1.BreakGlass{Reason: o.reason}
	}
	if err := b.send(r.Context(), events.SubjectSessionOpened, openingID, events.SessionOpened{OpeningID: openingID, Namespace: s.Namespace,
		Target: t.Name, Kind: t.Spec.Kind, Grant: o.grant, Subject: id.Email, Account: o.account, ClientAddress: id.Address, BreakGlass: o.reason != "",
		NotAfter: events.Time(s.Spec.NotAfter.Time)}); err != nil {
		fail(w, http.StatusServiceUnavailable, "audit-unavailable", "the opening of the session was not recorded, so it was not opened: "+err.Error())
		return
	}
	if o.reason != "" {
		err = b.send(r.Context(), events.SubjectBreakGlassUsed, "", events.BreakGlassUsed{OpeningID: openingID, Namespace: s.Namespace,
			Target: t.Name, Subject: id.Email, Reason: o.reason, ClientAddress: id.Address})
	}
	for try := 0; err == nil; try++ { // a name drawn twice is drawn once more
		s.Name = newName()
		if err = b.Client.Create(r.Context(), s); !apierrors.IsAlreadyExists(err) || try == 1 {
			break
		}
	}
	bg := context.WithoutCancel(r.Context())
	if back := (accessv1.AccessSession{}); err != nil && s.Name != "" && b.Reader.Get(bg, client.ObjectKeyFromObject(s), &back) == nil &&
		back.Annotations[AnnotationOpening] == openingID {
		s, err = &back, nil // created though the call failed: the reconciler sends its closing record
	}
	if err != nil { // the opening gets its closing record: no opening is left open
		_ = b.send(bg, events.SubjectSessionClosed, "", events.SessionClosed{OpeningID: openingID,
			Namespace: s.Namespace, Subject: id.Email, EndedAt: events.Time(b.Now()), EndReason: accessv1.EndStartFailed})
		fail(w, http.StatusServiceUnavailable, "not-opened", "the session was not opened: "+err.Error())
		return
	}
	answer(w, http.StatusCreated, map[string]string{"namespace": s.Namespace, "name": s.Name, "uid": string(s.UID),
		"phase": accessv1.PhasePending, "notAfter": events.Time(s.Spec.NotAfter.Time)})
}

// check applies the session-open rule and the break-glass rule.
func (b *Broker) check(ctx context.Context, id Identity, req openRequest) opening {
	var o opening
	if req.Grant != "" {
		var g accessv1.AccessGrant
		err := b.Reader.Get(ctx, types.NamespacedName{Namespace: req.Namespace, Name: req.Grant}, &g)
		switch {
		case client.IgnoreNotFound(err) != nil:
			return refuse(http.StatusServiceUnavailable, "unavailable", "the grant could not be read: %v", err)
		case err != nil || g.Spec.Subject.Email != id.Email:
			return refuse(http.StatusForbidden, "no-active-grant", "you hold no grant %s/%s", req.Namespace, req.Grant)
		case g.Status.Phase != accessv1.PhaseActive:
			return refuse(http.StatusForbidden, "no-active-grant", "your grant %s/%s is %s, not Active", req.Namespace, req.Grant, g.Status.Phase)
		case req.Target != "" && req.Target != g.Spec.TargetRef.Name:
			return refuse(http.StatusForbidden, "not-in-grant", "your grant %s/%s names the target %s, not %s", req.Namespace, req.Grant, g.Spec.TargetRef.Name, req.Target)
		case req.Account != "" && req.Account != g.Spec.Account:
			return refuse(http.StatusForbidden, "not-in-grant", "your grant %s/%s names the account %q, not %q", req.Namespace, req.Grant, g.Spec.Account, req.Account)
		}
		req.Target, o.grant, o.notAfter, o.account = g.Spec.TargetRef.Name, g.Name, g.Spec.Window.NotAfter.Time, g.Spec.Account
	} else if o.reason, o.account = strings.TrimSpace(req.BreakGlassReason), req.Account; !id.In(b.BreakGlassGroup) {
		return refuse(http.StatusForbidden, "break-glass-not-allowed", "only a member of %s may open a session without a grant", b.BreakGlassGroup)
	} else if n := utf8.RuneCountInString(o.reason); n < 10 || n > 500 {
		return refuse(http.StatusBadRequest, "break-glass-reason", "a session without a grant needs a reason of 10 to 500 characters")
	}
	var t accessv1.AccessTarget
	err := b.Reader.Get(ctx, types.NamespacedName{Namespace: req.Namespace, Name: req.Target}, &t)
	longest, derr := t.MaxDuration()
	switch {
	case client.IgnoreNotFound(err) != nil:
		return refuse(http.StatusServiceUnavailable, "unavailable", "the target could not be read: %v", err)
	case err != nil:
		return refuse(http.StatusServiceUnavailable, "target-not-ready", "the target %s/%s does not exist", req.Namespace, req.Target)
	case !kinds.Owns(&t, b.Regions.Self):
		return b.elsewhere(&t, o.grant)
	case o.grant == "" && !t.BreakGlassAllowed():
		return refuse(http.StatusForbidden, "break-glass-not-allowed", "the target %s/%s allows no session without a grant", req.Namespace, req.Target)
	case !meta.IsStatusConditionTrue(t.Status.Conditions, accessv1.ConditionReady) || derr != nil:
		return refuse(http.StatusServiceUnavailable, "target-not-ready", "the target %s/%s is not Ready", req.Namespace, req.Target)
	case !t.OffersAccount(o.account):
		return refuse(http.StatusForbidden, "account-not-offered", "the target %s/%s of kind %s offers %s, not the account %q", req.Namespace, req.Target, t.Spec.Kind, offered(&t), o.account)
	}
	if end := b.Now().Add(longest); o.grant == "" || end.Before(o.notAfter) {
		o.notAfter = end
	}
	var list accessv1.AccessSessionList
	if err := b.Reader.List(ctx, &list, client.InNamespace(req.Namespace)); err != nil {
		return refuse(http.StatusServiceUnavailable, "unavailable", "the sessions could not be read: %v", err)
	}
	open := 0
	for _, s := range list.Items {
		if o.grant != "" && s.Spec.GrantRef != nil && s.Spec.GrantRef.Name == o.grant && !ended(&s) {
			open++
		}
	}
	if o.grant != "" && open >= b.MaxPerGrant {
		return refuse(http.StatusConflict, "session-limit", "your grant has %d open sessions, the most it may have", open)
	}
	o.target = &t
	return o
}

// elsewhere refuses a target another region's cluster runs: a session object is
// never created here for it (ACC-250). The refusal names the connect page of
// that region's broker, which the page opens in place of this one.
func (b *Broker) elsewhere(t *accessv1.AccessTarget, grant string) opening {
	o := refuse(http.StatusMisdirectedRequest, "other-region", "the target %s/%s is in the region %s, whose broker opens its sessions", t.Namespace, t.Name, t.Spec.Region)
	host, _ := b.Regions.Elsewhere(t)
	if host == "" {
		o.sentence += "; no address of that broker is known here"
		return o
	}
	q := url.Values{"namespace": {t.Namespace}}
	if grant != "" {
		q.Set("grant", grant)
	} else {
		q.Set("target", t.Name)
		q.Set("breakGlass", "1")
	}
	o.location = (&url.URL{Scheme: "https", Host: host, Path: "/connect", RawQuery: q.Encode()}).String()
	return o
}

// offered names the accounts a target offers, for a refusal's sentence.
func offered(t *accessv1.AccessTarget) string {
	if t.Spec.Kind == accessv1.KindSSH && t.Spec.SSH != nil && len(t.Spec.SSH.Principals) > 0 {
		return "the accounts " + strings.Join(t.Spec.SSH.Principals, ", ")
	}
	if t.Spec.Kind == accessv1.KindDatabase && t.Spec.Database != nil && len(t.Spec.Database.Modes) > 0 {
		return "the modes " + strings.Join(t.Spec.Database.Modes, ", ")
	}
	return "no account"
}

// send returns once the stream acknowledged the event.
func (b *Broker) send(ctx context.Context, subject, id string, data any) error {
	ce, err := events.Envelope(subject, b.Source, data)
	if err != nil {
		return err
	}
	if id != "" {
		ce.ID = id
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return b.Events.SendCloudEvent(ctx, ce)
}

// newName draws s- and 10 characters of 0123456789abcdefghjkmnpqrstvwxyz.
func newName() string {
	const alphabet = "0123456789abcdefghjkmnpqrstvwxyz"
	raw := make([]byte, 10)
	_, _ = rand.Read(raw)
	for i, c := range raw {
		raw[i] = alphabet[c%32]
	}
	return "s-" + string(raw)
}

// end is POST .../end: by the subject, reason user; by the break-glass group, operator.
func (b *Broker) end(w http.ResponseWriter, _ *http.Request, id Identity, s *accessv1.AccessSession) {
	if !ended(s) {
		reason := "user"
		if s.Spec.Subject.Email != id.Email {
			reason = accessv1.EndOperator
		}
		b.report(s, reason)
		b.mu.Lock()
		if t := b.entry(s.UID).tunnel; t != nil {
			go t.close(statusClosed)
		}
		b.mu.Unlock()
	}
	answer(w, http.StatusAccepted, map[string]string{"namespace": s.Namespace, "name": s.Name})
}

// events is the session's event stream: a frame per change of phase, a comment
// every 20 seconds, the end after StreamFor.
func (b *Broker) events(w http.ResponseWriter, r *http.Request, _ Identity, s *accessv1.AccessSession) {
	fl, ok := w.(http.Flusher)
	if !ok {
		fail(w, http.StatusInternalServerError, "no-stream", "this server cannot stream the state of the session")
		return
	}
	l := b.join(s.UID)
	defer b.leave(s.UID)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	over := make(chan struct{})
	defer b.After(StreamFor, func() { close(over) })()
	for sent := ""; ; {
		b.mu.Lock()
		wake := l.wake
		b.mu.Unlock()
		var fresh accessv1.AccessSession
		if err := b.Reader.Get(r.Context(), client.ObjectKeyFromObject(s), &fresh); apierrors.IsNotFound(err) {
			return
		} else if err == nil {
			s = &fresh
		}
		phase := s.Status.Phase
		if phase == "" {
			phase = accessv1.PhasePending
		}
		if line, _ := json.Marshal(map[string]string{"phase": phase, "endReason": s.Status.EndReason}); string(line) != sent {
			sent = string(line)
			_, _ = fmt.Fprintf(w, "event: phase\ndata: %s\n\n", line)
			fl.Flush()
		}
		if phase == accessv1.PhaseClosed || phase == accessv1.PhaseFailed {
			return
		}
		tick := make(chan struct{})
		stopTick := b.After(keepAlive, func() { close(tick) })
		select {
		case <-r.Context().Done():
		case <-over:
		case <-tick:
			if !isClosed(over) {
				_, _ = fmt.Fprint(w, ": keep-alive\n\n")
			}
		case <-wake:
		}
		stopTick()
		last := isClosed(over) // read once: an end during the flush is the next round's, with its retry line
		if last {
			_, _ = fmt.Fprint(w, "retry: 1000\n\n")
		}
		if fl.Flush(); r.Context().Err() != nil || last {
			return
		}
	}
}

// join counts an event stream of a session in; leave counts it out, and with
// none left a tunnel of the session runs on for Presence only.
func (b *Broker) join(uid types.UID) *live {
	b.mu.Lock()
	defer b.mu.Unlock()
	l := b.entry(uid)
	l.streams++
	l.disarm(clockPresence)
	return l
}

func (b *Broker) leave(uid types.UID) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if l := b.entry(uid); l.streams > 0 {
		if l.streams--; l.streams == 0 && l.tunnel != nil {
			b.armPresence(uid, l)
		}
	}
}

func isClosed(c chan struct{}) bool {
	select {
	case <-c:
		return true
	default:
		return false
	}
}
