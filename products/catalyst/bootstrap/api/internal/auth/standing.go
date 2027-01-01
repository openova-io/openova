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
)

// ErrNoStanding refuses a session whose person was deleted, was disabled or
// lost the role the session was given for.
var ErrNoStanding = errors.New("auth: the person of this session may no longer hold it")

const (
	// standingLife is how long one answer of the sign-in server is used: a
	// person who is deleted or loses the role is refused at the first request
	// after it.
	standingLife = 30 * time.Second
	// standingTimeout bounds one question, all its reads together.
	standingTimeout = 3 * time.Second
	// standingForget is when the answer of a session nobody uses is dropped.
	standingForget = time.Hour
	// platformRolePrefix begins the name of each realm role that gives a right
	// on this API.
	platformRolePrefix = "catalyst-"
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
// standingLife (cache-aside, no store); a support session is asked about at the
// requests of others too (follow). While the sign-in server
// cannot be asked, the last answer stands, and a session it never answered
// about is admitted: its signature, its expiry and the record of ended
// sessions still hold, and an outage of the sign-in server must not close the
// console that repairs it. A nil Standing refuses nothing.
type Standing struct {
	ask        func(context.Context, Person) (refusal string, err error)
	endSupport func(ctx context.Context, email string) error // nil: not wired
	now        func() time.Time

	mu      sync.Mutex
	answers map[standingKey]*standingAnswer
	support map[standingKey]*supportSession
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
	refusal string
}

// NewStanding returns a Standing that asks with ask: refusal says why the
// person may not hold the session any more and is empty when nothing speaks
// against it; err means that nobody can say. endSupport ends every session of
// a support user at the sign-in server; ending none is no error.
func NewStanding(
	ask func(ctx context.Context, p Person) (refusal string, err error),
	endSupport func(ctx context.Context, email string) error,
) *Standing {
	return &Standing{
		ask: ask, endSupport: endSupport, now: time.Now,
		answers: map[standingKey]*standingAnswer{}, support: map[standingKey]*supportSession{},
	}
}

// CheckStanding refuses the session of rawToken with ErrNoStanding when its
// person may no longer hold it. A session this API gave is then ended in the
// record as well, for every replica and for good. The caller has verified the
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
	key := standingKey{session: session.ID, person: p}
	refusal := standing.refusal(ctx, key)
	standing.follow(ctx, key, refusal, session.Expires)
	if refusal == "" {
		return nil
	}
	// The record names a realm token by the browser's sign-in, which outlives
	// a role that was taken away: ending it would refuse the person's next
	// token too, the one without the role.
	if !p.RealmToken {
		if err := record.End(ctx, session); err != nil {
			slog.Warn("session refused, but not ended in the record", "reason", refusal, "err", err)
		}
	}
	return fmt.Errorf("%w: %s", ErrNoStanding, refusal)
}

func (st *Standing) refusal(ctx context.Context, key standingKey) string {
	a := st.answer(key)
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.asked.IsZero() && st.now().Sub(a.asked) < standingLife {
		return a.refusal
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
		a.refusal = refusal
	}
	a.asked = asked
	return a.refusal
}

// supportSession is one support session whose support user may hold sessions at
// the sign-in server. Its fields are guarded by Standing.mu.
type supportSession struct {
	last    time.Time // no sign-in made with the session is left after it
	looked  time.Time
	looking bool
	refused bool
	ended   int
}

// follow remembers the support session of key, whose own request got refusal,
// and looks at every remembered one that was not looked at for standingLife. A
// support user is an administrator to each application that signs in at the
// sign-in server, and a browser that uses only those sends no request here: so
// the requests of everybody else carry the look. No timer asks.
func (st *Standing) follow(ctx context.Context, key standingKey, refusal string, expires time.Time) {
	if st.endSupport == nil {
		return
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	now := st.now()
	if key.person.Initiator != "" && key.person.Email != "" {
		s := st.support[key]
		if s == nil {
			// A sign-in made at the session's last moment lives for Lifetime more.
			s = &supportSession{last: expires.Add(endedsessions.Lifetime), looked: now}
			st.support[key] = s
		}
		if refusal != "" && !s.refused {
			s.refused, s.looked = true, time.Time{}
		}
	}
	for k, s := range st.support {
		switch {
		case s.looking || now.Sub(s.looked) < standingLife:
		case !now.Before(s.last):
			delete(st.support, k)
		default:
			s.looking, s.looked = true, now
			// The request neither waits for the look nor cuts it.
			go st.look(context.WithoutCancel(ctx), k, s)
		}
	}
}

// look ends the sessions of the support user once the session of key is
// refused. The session is forgotten after the second ending, which meets a
// sign-in that was under way at the first.
func (st *Standing) look(ctx context.Context, key standingKey, s *supportSession) {
	refused := st.refusal(ctx, key) != ""
	ended := refused && st.endSupportSessions(ctx, key.person.Email)
	st.mu.Lock()
	defer st.mu.Unlock()
	s.looking, s.refused = false, refused
	switch {
	case ended:
		s.ended++
	case !refused:
		s.ended = 0
	}
	if s.ended == 2 {
		delete(st.support, key)
	}
}

func (st *Standing) endSupportSessions(ctx context.Context, email string) bool {
	ctx, cancel := context.WithTimeout(ctx, realmSessionsTimeout)
	defer cancel()
	if err := st.endSupport(ctx, email); err != nil {
		slog.Warn("the sessions of a support user at the sign-in server are not ended yet; trying again", "err", err)
		return false
	}
	return true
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
