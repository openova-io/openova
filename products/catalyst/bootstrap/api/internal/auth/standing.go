package auth

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/openova-io/openova/core/services/shared/endedsessions"
	"github.com/openova-io/openova/core/services/shared/sessions"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store/supportsessions"
)

// ErrNoStanding refuses a session whose person was deleted, was disabled or
// lost the role the session was given for.
var ErrNoStanding = errors.New("auth: the person of this session may no longer hold it")

const (
	// standingLife is how long one answer of the sign-in server is used: a
	// person who is deleted or loses the role is refused at the first request
	// after it.
	standingLife = 30 * time.Second
	// standingRetry is when a question about a support session that was never
	// answered is asked again.
	standingRetry = 5 * time.Second
	// standingTimeout bounds one question, all its reads together.
	standingTimeout = 3 * time.Second
	// standingForget is when the answer of a session nobody uses is dropped.
	standingForget = time.Hour
	// platformRolePrefix begins the name of each realm role that gives a right
	// on this API.
	platformRolePrefix = "catalyst-"
	// refusalEnded is the reason of a session the register calls ended.
	refusalEnded = "the session ended"
)

// Person is whom a session was given to and what it claims for that person.
// The two ids name a user of two sign-in clients, which may be of two realms:
// an id is looked up only in the realm that gave it.
type Person struct {
	Email string
	// CodeUser is the user of a sign-in by code (claim pin_uid).
	CodeUser string
	// RealmUser is the user of a hand-over (claim keycloak_uid) or the subject
	// of a realm token. A realm token without a subject leaves it empty: Email
	// then names the user.
	RealmUser string
	// RealmToken: the sign-in server itself wrote the token.
	RealmToken bool
	// Admin: this API wrote the session with the rights of a sovereign-admin
	// for a user it names.
	Admin bool
	// Initiator is the address of the sovereign-admin who opened a support
	// session; Email and the ids then name the support user.
	Initiator string
	// Roles are the platform's realm roles of a realm token, sorted, one space
	// between two.
	Roles string
}

// personStamp is the stamp of a token with the claims of this API's own
// sessions that say whom the session was given to; see Person.
type personStamp struct {
	sessions.Stamp

	CodeUser      string `json:"pin_uid"`
	HandoverUser  string `json:"keycloak_uid"`
	SovereignTier string `json:"sovereign_tier"`
	Support       bool   `json:"support_session"`
	InitiatedBy   string `json:"initiated_by"`
}

// readPersonStamp reads the personStamp of a compact JWT. It verifies no
// signature.
func readPersonStamp(rawToken string) (personStamp, error) {
	var s personStamp
	err := sessions.ReadClaims(rawToken, &s)
	return s, err
}

// person reads whom the session was given to. ok is false for a token that is
// no person's sign-in: an agent's token, or the short owner session of the
// operator's own tools.
func (s personStamp) person() (p Person, ok bool) {
	p.Email = strings.ToLower(strings.TrimSpace(s.Email))
	switch s.Kind {
	case sessions.TypSession:
		p.CodeUser, p.RealmUser = s.CodeUser, s.HandoverUser
		// A session that names no user (a test tool's, a support session
		// whose realm did not answer) never rested on a role at the sign-in
		// server; the person who opened a support session is judged either way.
		p.Admin = (p.CodeUser != "" || p.RealmUser != "") &&
			(adminTier(s.Tier) || adminTier(s.SovereignTier))
		if s.Support {
			p.Initiator = strings.ToLower(strings.TrimSpace(s.InitiatedBy))
		}
	case sessions.TypAccess:
		p.RealmToken, p.RealmUser = true, s.Subject
		var roles []string
		for _, role := range s.RealmAccess.Roles {
			if strings.HasPrefix(role, platformRolePrefix) {
				roles = append(roles, role)
			}
		}
		slices.Sort(roles)
		p.Roles = strings.Join(slices.Compact(roles), " ")
	default:
		return p, false
	}
	return p, true
}

func adminTier(tier string) bool { return tier == "admin" || tier == "owner" }

// Standing knows whether the person of a session may still hold it. It asks
// the sign-in server when a request needs the answer and keeps the answer for
// standingLife (cache-aside); a support session is asked about at the
// requests of others too (follow). While the sign-in server
// cannot be asked, the last answer stands, and a session it never answered
// about is admitted: its signature, its expiry and the record of ended
// sessions still hold, and an outage of the sign-in server must not close the
// console that repairs it. A support session is the exception: it repairs
// nothing and waits for the first answer. A nil Standing refuses nothing.
//
// What ended is a fact in the register, which outlasts the program: an answer
// that changes back, a new grant or a restart brings no session back.
type Standing struct {
	ask        func(context.Context, Person) (refusal string, err error)
	endSupport func(ctx context.Context, email string) error // nil: not wired
	users      Users                                         // nil: not wired
	register   *supportsessions.Register
	now        func() time.Time

	mu       sync.Mutex
	answers  map[standingKey]*standingAnswer
	sweeping bool
	again    bool                 // one more sweep was asked for meanwhile
	swept    time.Time            // start of the last sweep
	endings  map[string]time.Time // first ending at the sign-in server, by session id
	recorded map[supportsessions.Removal]bool
}

// Users joins the two names of a user of the sign-in server where the
// sovereign-admins are. "" is the answer for a user it does not have.
type Users interface {
	UserIDByEmail(ctx context.Context, email string) (string, error)
	UserEmail(ctx context.Context, userID string) (string, error)
}

// standingKey is one session and what it claims, never the person alone: a
// refusal must not meet that person's next sign-in.
type standingKey struct {
	session string
	person  Person
}

type standingAnswer struct {
	used time.Time // guarded by Standing.mu

	mu      sync.Mutex // held while asking: requests of one session ask once
	asked   time.Time
	known   bool // the sign-in server answered at least once
	refusal string
}

// NewStanding returns a Standing that asks with ask: refusal says why the
// person may not hold the session any more and is empty when nothing speaks
// against it; err means that nobody can say. endSupport ends every session of
// a user at the sign-in server of the support users; ending none is no error.
// users joins the id of a person, by which an access may be given, with the
// address that a support session names. register keeps what ended.
func NewStanding(
	ask func(ctx context.Context, p Person) (refusal string, err error),
	endSupport func(ctx context.Context, email string) error,
	users Users,
	register *supportsessions.Register,
) *Standing {
	return &Standing{
		ask: ask, endSupport: endSupport, users: users, register: register, now: time.Now,
		answers: map[standingKey]*standingAnswer{}, endings: map[string]time.Time{},
		recorded: map[supportsessions.Removal]bool{},
	}
}

// CheckStanding refuses the session of rawToken with ErrNoStanding when its
// person may no longer hold it. A session this API gave is then ended in the
// record as well, for every replica and for good. It answers
// ErrSessionCheckUnavailable when nobody can say. The caller has verified the
// token.
func CheckStanding(ctx context.Context, standing *Standing, record *endedsessions.Record, rawToken string) error {
	if standing == nil {
		return nil
	}
	s, err := readPersonStamp(rawToken)
	if err != nil {
		return err
	}
	p, ok := s.person()
	if !ok {
		return nil
	}
	session := s.EndedSession(rawToken)
	held := supportsessions.Session{ID: session.ID, Email: p.Email, CodeUser: p.CodeUser, RealmUser: p.RealmUser,
		Initiator: p.Initiator, Admin: p.Admin, IssuedAt: session.IssuedAt, Expires: session.Expires}
	refusal, err := standing.judge(ctx, held, p)
	if err != nil {
		return err
	}
	if refusal == "" {
		standing.follow(ctx, record, false)
		return nil
	}
	// A support session is followed at once when this is its end.
	first := refusal != refusalEnded && p.Initiator != ""
	// The record names a realm token by the browser's sign-in, which outlives
	// a role that was taken away: ending it would refuse the person's next
	// token too, the one without the role.
	if !p.RealmToken {
		if refusal != refusalEnded {
			if err := standing.register.End(held); err != nil {
				slog.Warn("session refused, but its end is not written down", "reason", refusal, "err", err)
				first = false
			}
		}
		if err := record.End(ctx, session); err != nil {
			slog.Warn("session refused, but not ended in the record", "reason", refusal, "err", err)
		}
	}
	standing.follow(ctx, record, first)
	return fmt.Errorf("%w: %s", ErrNoStanding, refusal)
}

// judge says why the session s of p is refused, or "". A support session is in
// the register before it is admitted for the first time.
func (st *Standing) judge(ctx context.Context, s supportsessions.Session, p Person) (refusal string, err error) {
	kept, ended, err := st.register.Look(st.now(), s)
	if err == nil && !ended {
		var known bool
		refusal, known = st.refusal(ctx, standingKey{session: s.ID, person: p})
		switch {
		case p.Initiator == "":
			return refusal, nil
		case !known:
			return "", fmt.Errorf("%w: the sign-in server never answered about this support session", ErrSessionCheckUnavailable)
		case !kept:
			ended, err = st.keep(ctx, s, refusal != "")
		}
	}
	switch {
	case err != nil:
		return "", fmt.Errorf("%w: %w", ErrSessionCheckUnavailable, err)
	case ended:
		return refusalEnded, nil
	}
	return refusal, nil
}

// refusal is the kept or a new answer of the sign-in server; known is false
// while it never gave one.
func (st *Standing) refusal(ctx context.Context, key standingKey) (refusal string, known bool) {
	a := st.answer(key)
	a.mu.Lock()
	defer a.mu.Unlock()
	life := standingLife
	if !a.known && key.person.Initiator != "" {
		life = standingRetry
	}
	if !a.asked.IsZero() && st.now().Sub(a.asked) < life {
		return a.refusal, a.known
	}
	// The answer serves every request of the session: a browser that goes away
	// does not cut the question.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), standingTimeout)
	defer cancel()
	asked := st.now()
	refusal, err := st.ask(ctx, key.person)
	if err != nil {
		slog.Warn("cannot ask whether a person may still hold a session; the last answer stands", "err", err)
	} else {
		a.refusal, a.known = refusal, true
	}
	a.asked = asked
	return a.refusal, a.known
}

// answer returns the kept answer of key, a new one when there is none.
func (st *Standing) answer(key standingKey) *standingAnswer {
	st.mu.Lock()
	defer st.mu.Unlock()
	now := st.now()
	a := st.answers[key]
	if a == nil {
		for k, old := range st.answers {
			if now.Sub(old.used) > standingForget {
				delete(st.answers, k)
			}
		}
		a = &standingAnswer{}
		st.answers[key] = a
	}
	a.used = now
	return a
}
