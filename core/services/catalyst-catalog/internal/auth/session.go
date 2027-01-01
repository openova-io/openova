package auth

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"sync"

	"github.com/openova-io/openova/core/services/shared/endedsessions"
	"github.com/openova-io/openova/core/services/shared/sessions"
)

// ErrCheckUnavailable means that nobody can say whether the token is a
// session: the document of the control-plane API, the realm's key set or the
// record of ended sessions cannot be read. The request is refused, but the
// session is not called invalid.
var ErrCheckUnavailable = errors.New("auth: the session check is not available")

// SessionCheck decides whether a token is a session. The rules and the key are
// the control-plane API's own: it publishes them (sessions.Document) and this
// service reads them from a mounted file.
type SessionCheck struct {
	// Standing is asked at every request whose token acts for a person. Without
	// it such a token is refused.
	Standing Standing

	file  string
	ended *endedsessions.Record

	mu       sync.Mutex
	document []byte
	verifier sessions.Verifier
}

// NewSessionCheck returns the check that the document in file states, with the
// record of ended sessions. The file is read at every request, so a document
// that arrives or changes later is used without a restart.
func NewSessionCheck(file string, ended *endedsessions.Record) *SessionCheck {
	return &SessionCheck{file: file, ended: ended}
}

// Session returns the claims of token when it is a session, ErrInvalidSession
// when it is none, and ErrCheckUnavailable when that cannot be told. An agent
// token that acts for a person is good only while that person has the role: with
// ErrPersonRefused, and with ErrCheckUnavailable when the role cannot be read,
// the claims are returned for the log line of the refusal.
func (s *SessionCheck) Session(ctx context.Context, token string) (*Claims, error) {
	verifier, err := s.current()
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrCheckUnavailable, err)
	}
	if err := verifier.Verify(ctx, token); err != nil {
		if errors.Is(err, endedsessions.ErrUnavailable) || errors.Is(err, sessions.ErrKeysUnavailable) {
			return nil, fmt.Errorf("%w: %w", ErrCheckUnavailable, err)
		}
		return nil, fmt.Errorf("%w: %w", ErrInvalidSession, err)
	}
	claims, err := ParseClaims(token)
	if err != nil || claims.ActingPerson == nil {
		return claims, err
	}
	if s.Standing == nil {
		return claims, fmt.Errorf("%w: nothing says whether the person of an agent token has the role", ErrCheckUnavailable)
	}
	return claims, s.Standing(ctx, token)
}

// current is the check of the document as it is mounted now. It is built again
// only when the document changed, so the realm's key set stays cached.
func (s *SessionCheck) current() (sessions.Verifier, error) {
	if s == nil || s.ended == nil {
		return sessions.Verifier{}, errors.New("no record of ended sessions is configured")
	}
	document, err := os.ReadFile(s.file)
	if err != nil {
		return sessions.Verifier{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.document != nil && bytes.Equal(document, s.document) {
		return s.verifier, nil
	}
	verifier, err := sessions.NewVerifier(document, s.ended)
	if err != nil {
		return sessions.Verifier{}, err
	}
	s.document, s.verifier = document, verifier
	return verifier, nil
}
