package broker

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/gorilla/websocket"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"

	accessv1 "github.com/openova-io/openova/core/controllers/access/api/v1alpha1"
)

// The Guacamole status codes of a close frame, as the browser library reads them.
const (
	statusIdle   = "522" // SESSION_TIMEOUT: the idle rule ended the session
	statusClosed = "523" // SESSION_CLOSED: the session ended
	statusBad    = "768" // CLIENT_BAD_REQUEST: the browser sent no instruction
	statusSignIn = "769" // CLIENT_UNAUTHORIZED: no signed-in page holds the session
	maxPending   = 1 << 20
)

const clockReconnect, clockIdle, clockPresence = 0, 1, 2 // the clocks of a session

// live is what the broker holds of one session between requests; b.mu.
type live struct {
	s         *accessv1.AccessSession // the last copy seen
	wake      chan struct{}           // closed at each change of the session
	tunnel    *relay
	reserved  bool // a tunnel is being opened
	conns     int32
	streams   int // open event streams
	lastInput time.Time
	gen       [3]int // of each clock: a fired clock runs only if not re-armed or disarmed since
	stop      [3]func() bool
}

func (l *live) disarm(k int) {
	if l.gen[k]++; l.stop[k] != nil {
		l.stop[k]()
		l.stop[k] = nil
	}
}

func (b *Broker) entry(uid types.UID) *live {
	if b.live == nil {
		b.live = map[types.UID]*live{}
	}
	if b.live[uid] == nil {
		b.live[uid] = &live{wake: make(chan struct{})}
	}
	return b.live[uid]
}

// arm runs f under b.mu after d, unless clock k is re-armed or disarmed first.
func (b *Broker) arm(uid types.UID, l *live, k int, d time.Duration, f func(l *live)) {
	l.disarm(k)
	gen := l.gen[k]
	l.stop[k] = b.After(d, func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		if l := b.live[uid]; l != nil && l.gen[k] == gen {
			l.stop[k] = nil
			f(l)
		}
	})
}

// Changed takes each session the informer adds, updates or deletes (all of
// them at the start) and wakes its event streams. An Active session without a
// tunnel starts the reconnect clock, so after a restart every open session
// gets its tunnel back or ends; a session that left Active loses its tunnel.
func (b *Broker) Changed(s *accessv1.AccessSession, deleted bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	l := b.entry(s.UID)
	l.s = s.DeepCopy()
	close(l.wake)
	l.wake = make(chan struct{})
	switch {
	case deleted || ended(s):
		for k := range l.stop {
			l.disarm(k)
		}
		if l.tunnel != nil {
			go l.tunnel.close(statusClosed)
		}
		if deleted {
			delete(b.live, s.UID)
		}
	case s.Status.Phase == accessv1.PhaseActive && l.tunnel == nil && !l.reserved && l.stop[clockReconnect] == nil:
		b.armReconnect(s.UID, l)
	}
}

// armReconnect: no tunnel within Reconnect ends the session, reason user.
func (b *Broker) armReconnect(uid types.UID, l *live) {
	b.arm(uid, l, clockReconnect, Reconnect, func(l *live) {
		if l.tunnel == nil && !l.reserved && l.s.Status.Phase == accessv1.PhaseActive {
			b.report(l.s, "user")
		}
	})
}

// armIdle: no key or mouse instruction from the browser for Idle ends it, reason idle.
func (b *Broker) armIdle(uid types.UID, l *live) {
	b.arm(uid, l, clockIdle, max(l.lastInput.Add(b.Idle).Sub(b.Now()), 0), func(l *live) {
		switch {
		case l.tunnel == nil:
		case l.lastInput.Add(b.Idle).After(b.Now()):
			b.armIdle(uid, l)
		default:
			b.report(l.s, "idle")
			go l.tunnel.close(statusIdle)
		}
	})
}

// armPresence: no event stream for Presence closes the tunnel; a page whose
// sign-in ended cannot open the next stream.
func (b *Broker) armPresence(uid types.UID, l *live) {
	b.arm(uid, l, clockPresence, Presence, func(l *live) {
		if l.streams == 0 && l.tunnel != nil {
			go l.tunnel.close(statusSignIn)
		}
	})
}

// report asks the reconciler to end a session; the first reason wins.
func (b *Broker) report(s *accessv1.AccessSession, reason string) {
	b.Signals.Post(s, func(sig *Signal) {
		if !sig.Closed {
			sig.Closed, sig.Reason = true, reason
		}
	})
}

// DialAgent opens hop 2: the agent's WebSocket on 8443 of the session pod, for its UID.
func DialAgent(ctx context.Context, s *accessv1.AccessSession, q url.Values) (*websocket.Conn, error) {
	u := url.URL{Scheme: "ws", Host: net.JoinHostPort(s.Status.PodIP, "8443"), Path: "/tunnel", RawQuery: q.Encode()}
	c, resp, err := websocket.DefaultDialer.DialContext(ctx, u.String(), http.Header{"X-Access-Session-UID": {string(s.UID)}})
	if resp != nil {
		_ = resp.Body.Close()
		if err != nil {
			err = fmt.Errorf("%w (the agent answered %s)", err, resp.Status)
		}
	}
	return c, err
}

// tunnel is GET .../tunnel: hop 1, the browser's WebSocket, relayed to the
// agent while the session is Active and, at every tunnel, its grant is Active,
// of its subject and on its target (for break-glass: the caller is still in
// the break-glass group and the target still allows it), and the target exists.
func (b *Broker) tunnel(w http.ResponseWriter, r *http.Request, id Identity, s *accessv1.AccessSession) {
	var g accessv1.AccessGrant
	var tg accessv1.AccessTarget
	var err error
	if s.Spec.GrantRef != nil {
		err = b.Reader.Get(r.Context(), types.NamespacedName{Namespace: s.Namespace, Name: s.Spec.GrantRef.Name}, &g)
	}
	terr := b.Reader.Get(r.Context(), types.NamespacedName{Namespace: s.Namespace, Name: s.Spec.TargetRef.Name}, &tg)
	q := url.Values{} // the screen's size, which the agent checks
	for _, k := range []string{"width", "height", "dpi", "timezone"} {
		q.Set(k, r.URL.Query().Get(k))
	}
	switch byGrant := s.Spec.GrantRef != nil; {
	case !websocket.IsWebSocketUpgrade(r):
		fail(w, http.StatusBadRequest, "not-a-tunnel", "the tunnel is a WebSocket")
	case ended(s):
		fail(w, http.StatusGone, "closed", "the session has ended")
	case s.Status.Phase != accessv1.PhaseActive:
		fail(w, http.StatusConflict, "not-ready", "the session is not Active yet")
	case !byGrant && !id.In(b.BreakGlassGroup):
		fail(w, http.StatusForbidden, "break-glass-not-allowed", "only a member of "+b.BreakGlassGroup+" may use a session without a grant")
	case apierrors.IsNotFound(err):
		fail(w, http.StatusForbidden, "grant-ended", "the session's grant no longer exists")
	case err != nil:
		fail(w, http.StatusServiceUnavailable, "unavailable", "the grant could not be read: "+err.Error())
	case byGrant && g.Status.Phase != accessv1.PhaseActive:
		fail(w, http.StatusForbidden, "grant-ended", "the session's grant is "+g.Status.Phase+", not Active")
	case byGrant && (g.Spec.Subject.Email != s.Spec.Subject.Email || g.Spec.TargetRef.Name != s.Spec.TargetRef.Name):
		fail(w, http.StatusForbidden, "not-in-grant", "the session's target is not the one its grant names for its subject")
	case apierrors.IsNotFound(terr):
		fail(w, http.StatusForbidden, "target-deleted", "the session's target no longer exists")
	case terr != nil:
		fail(w, http.StatusServiceUnavailable, "unavailable", "the target could not be read: "+terr.Error())
	case !byGrant && !tg.BreakGlassAllowed():
		fail(w, http.StatusForbidden, "break-glass-not-allowed", "the session's target no longer allows a session without a grant")
	case b.Live != nil && tg.Reviewed() && b.Live.ReviewFull(s.UID): // ACC-202: never a terminal no one reads
		fail(w, http.StatusConflict, "not-reviewable", "the session cannot be reviewed: it holds as many live terminal streams as its review reads")
	default:
		switch { // ACC-202: what it types and prints is reviewed, unless the target is switched off
		case b.Live != nil && tg.Reviewed():
			b.Live.BeginReview(s, tg.Spec.Kind)
		case b.Live != nil:
			b.Live.EndReview(s.UID)
		}
		b.relay(w, r, s, q)
	}
}

type relay struct {
	browser, agent *websocket.Conn
	wmu            sync.Mutex
	once           sync.Once
}

func (t *relay) send(msg []byte) error {
	t.wmu.Lock()
	defer t.wmu.Unlock()
	return t.browser.WriteMessage(websocket.TextMessage, msg)
}

// close ends both sockets; the browser gets status in its close frame.
func (t *relay) close(status string) {
	t.once.Do(func() {
		_ = t.browser.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, status), time.Now().Add(time.Second))
		_ = t.browser.Close()
		_ = t.agent.Close()
	})
}

// relay holds the session's one tunnel until it ends: the tunnel's id first,
// guacd's bytes unchanged, the browser's but internal ones; pings echoed. No
// timer cuts it: armPresence closes it (769) once no page of the session has
// presented a valid token for StreamFor plus Presence, 90 seconds.
func (b *Broker) relay(w http.ResponseWriter, r *http.Request, s *accessv1.AccessSession, q url.Values) {
	b.mu.Lock()
	l := b.entry(s.UID)
	busy := l.tunnel != nil || l.reserved
	if !busy {
		l.reserved = true
		l.disarm(clockReconnect)
		if l.s == nil {
			l.s = s.DeepCopy()
		}
	}
	b.mu.Unlock()
	if busy {
		fail(w, http.StatusConflict, "tunnel-open", "the session has a tunnel open already")
		return
	}
	t, err := &relay{}, error(nil)
	if t.agent, err = b.DialAgent(r.Context(), s, q); err != nil {
		fail(w, http.StatusBadGateway, "agent-unavailable", "the session's pod did not take the tunnel: "+err.Error())
	} else if t.browser, err = (&websocket.Upgrader{Subprotocols: []string{"guacamole"}, CheckOrigin: func(*http.Request) bool { return true }}).Upgrade(w, r, nil); err != nil {
		_ = t.agent.Close() // the Origin was checked by ServeHTTP
	}
	b.mu.Lock()
	l.reserved = false
	if err == nil && !ended(l.s) {
		l.tunnel, l.conns = t, max(l.conns, s.Status.Connections)+1
		if l.lastInput.IsZero() {
			l.lastInput = b.Now()
		}
		if b.armIdle(s.UID, l); l.streams == 0 {
			b.armPresence(s.UID, l)
		}
	}
	n, open := l.conns, l.tunnel == t
	b.mu.Unlock()
	if !open {
		if err == nil {
			t.close(statusClosed)
		}
		b.finish(s.UID, nil)
		return
	}
	b.Signals.Post(s, func(sig *Signal) { sig.Connections = max(sig.Connections, n) })
	t.browser.SetReadLimit(maxPending)
	_ = t.send(fmt.Appendf(nil, "0.,%d.%s;", utf8.RuneCountInString(string(s.UID)), s.UID))
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			if _, msg, err := t.agent.ReadMessage(); err != nil || t.send(msg) != nil {
				t.close(statusClosed)
				return
			}
		}
	}()
	for pending := []byte(nil); ; {
		_, msg, err := t.browser.ReadMessage()
		if err != nil {
			break
		}
		fwd, pings, input, keys, rest, err := split(append(pending, msg...))
		if err != nil || len(rest) >= maxPending {
			t.close(statusBad)
			break
		}
		pending = append([]byte(nil), rest...)
		for _, p := range pings {
			_ = t.send(p)
		}
		if input {
			b.mu.Lock()
			l.lastInput = b.Now()
			b.mu.Unlock()
		}
		if len(fwd) > 0 && t.agent.WriteMessage(websocket.TextMessage, fwd) != nil {
			break
		}
		for _, k := range keys { // reviewed once guacd has them
			if b.Live != nil {
				b.Live.Key(s, k.sym, k.pressed)
			}
		}
	}
	if b.Live != nil { // a key held or a line half typed ends with the tunnel that carried it
		b.Live.CutReview(s.UID)
	}
	t.close("")
	<-done
	b.finish(s.UID, t)
}

// finish drops the tunnel t; an Active session then waits Reconnect for the next.
func (b *Broker) finish(uid types.UID, t *relay) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if l := b.live[uid]; l != nil && l.tunnel == t {
		l.tunnel = nil
		l.disarm(clockIdle)
		l.disarm(clockPresence)
		if l.s.Status.Phase == accessv1.PhaseActive && !l.reserved {
			b.armReconnect(uid, l)
		}
	}
}

// key is a key event the browser sent: its keysym, and whether it was pressed.
type key struct {
	sym     int
	pressed bool
}

// split takes the whole instructions at the head of buf: the bytes for guacd
// (all but the internal ones, of empty opcode), the pings to echo, whether one
// was key or mouse input, the key events in order, and what is left (a frame
// may end mid-instruction).
func split(buf []byte) (fwd []byte, pings [][]byte, input bool, keys []key, rest []byte, err error) {
	for len(buf) > 0 {
		n, op, arg, err := instruction(buf)
		if err != nil || n == 0 {
			return fwd, pings, input, keys, buf, err
		}
		switch {
		case op == "" && arg[0] == "ping":
			pings = append(pings, buf[:n])
		case op != "":
			fwd = append(fwd, buf[:n]...)
			input = input || op == "key" || op == "mouse"
		}
		if sym, err := strconv.Atoi(arg[0]); op == "key" && err == nil {
			keys = append(keys, key{sym: sym, pressed: arg[1] == "1"})
		}
		buf = buf[n:]
	}
	return fwd, pings, input, keys, buf, nil
}

// instruction reads <length>.<value>,...; at the head of b (lengths in
// characters): its size in bytes (0 while incomplete), opcode, first two
// arguments.
func instruction(b []byte) (int, string, [2]string, error) {
	var op, first, second string
	bad := errors.New("not a Guacamole instruction")
	for i, elem := 0, 0; ; elem++ {
		j := i
		for j < len(b) && j-i < 9 && b[j] >= '0' && b[j] <= '9' {
			j++
		}
		if j == len(b) {
			return 0, "", [2]string{}, nil
		}
		if j == i || b[j] != '.' {
			return 0, "", [2]string{}, bad
		}
		size, _ := strconv.Atoi(string(b[i:j]))
		k := j + 1
		for c := 0; c < size; c++ {
			if k >= len(b) || !utf8.FullRune(b[k:]) {
				return 0, "", [2]string{}, nil
			}
			_, w := utf8.DecodeRune(b[k:])
			k += w
		}
		if k >= len(b) {
			return 0, "", [2]string{}, nil
		}
		switch elem {
		case 0:
			op = string(b[j+1 : k])
		case 1:
			first = string(b[j+1 : k])
		case 2:
			second = string(b[j+1 : k])
		}
		if b[k] == ';' {
			return k + 1, op, [2]string{first, second}, nil
		} else if b[k] != ',' {
			return 0, "", [2]string{}, bad
		}
		i = k + 1
	}
}
