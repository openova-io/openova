// Package supportsessions keeps, on the API's own volume, what must outlast the
// program about the end of sessions: each support session that was used, whether
// it ended, and each removal of a person's access.
//
// Every fact is a file of its own that is written once and never changed, so
// two writers cannot undo each other and no process needs a copy: each replica
// over the directory reads the same facts. Only a withdrawn removal and a fact
// whose time is over are deleted. The name of a file carries all that a check
// needs, so a check is one listing of the directory.
//
// A directory that cannot be read is an error, never "nothing ended". One file
// whose name the register did not write is skipped, logged and counted: it must
// not shut everybody out. The files hold addresses and ids, never a token.
package supportsessions

import (
	"cmp"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/openova-io/openova/core/services/shared/endedsessions"
)

const (
	// Undecided is how long a removal that was begun may wait for its outcome.
	// After it the removal holds without one: the program stopped in between, and
	// nobody can say that the access is still there.
	Undecided = time.Minute
	// skew is how far the clock that dated a support session may be ahead of
	// the clock that dated the removal.
	skew = 2 * time.Minute
	// leftover is the age at which a half-written file is removed.
	leftover = time.Hour
)

// The kinds of facts, each the last part of a file name.
const (
	kindSession = "session" // a support session was used
	kindOpener  = "opener"  // who opened it: the digest of the user's id is the nonce
	kindEnded   = "ended"   // a session ended
	kindSettled = "settled" // a support session's sign-ins elsewhere ended too
	kindPending = "pending" // a removal is about to be made
	kindRemoved = "removed" // the removal was made
	kindTold    = "told"    // every other place was told of the removal
)

var kinds = []string{kindSession, kindOpener, kindEnded, kindSettled, kindPending, kindRemoved, kindTold}

var foreignFiles = promauto.NewGauge(prometheus.GaugeOpts{
	Name: "catalyst_support_sessions_foreign_files",
	Help: "Files in the register of support sessions whose name the register did not write; they are skipped.",
})

// Session is a session and whom it was given to.
type Session struct {
	ID string `json:"id"`
	// Email, CodeUser and RealmUser name the person of the session, for a
	// support session the support user.
	Email     string `json:"email,omitempty"`
	CodeUser  string `json:"codeUser,omitempty"`
	RealmUser string `json:"realmUser,omitempty"`
	// Initiator is the address of the sovereign-admin who opened a support
	// session, "" for any other session.
	Initiator string    `json:"initiator,omitempty"`
	Admin     bool      `json:"admin,omitempty"`
	IssuedAt  time.Time `json:"issuedAt"`
	Expires   time.Time `json:"expires"`
}

// Kept is a support session that is not settled yet.
type Kept struct {
	Session
	Ended bool
}

// Removal is one removal of a person's access.
type Removal struct {
	Person string
	nonce  string
}

// Register is the register in one directory.
type Register struct {
	dir string

	mu      sync.Mutex
	made    bool
	foreign int // files skipped at the last listing
}

// Directory returns the register that lies in dir. It makes dir itself at its
// first use, but not the folder above it: a volume that is not mounted is an
// error. A dir that is gone later is one too.
func Directory(dir string) *Register { return &Register{dir: dir} }

// Look says whether s is kept and whether it ended: by itself, or because the
// access of its person, or of the sovereign-admin who opened it, was removed
// after it was given.
func (r *Register) Look(now time.Time, s Session) (kept, ended bool, err error) {
	facts, err := r.facts()
	if err != nil {
		return false, false, err
	}
	id, persons, ahead := digest(s.ID), []string{}, time.Duration(0)
	for _, person := range []string{s.Email, s.CodeUser, s.RealmUser, s.Initiator} {
		if person = clean(person); person != "" {
			persons = append(persons, digest(person))
		}
	}
	if s.Initiator != "" {
		ahead = skew
	}
	confirmed := map[string]bool{} // by nonce; then the pending one says nothing more
	for _, f := range facts {
		confirmed[f.nonce] = confirmed[f.nonce] || f.kind == kindRemoved
		if f.kind == kindOpener && f.of == id {
			persons = append(persons, f.nonce)
		}
	}
	for _, f := range facts {
		switch f.kind {
		case kindSession:
			kept = kept || f.of == id
		case kindEnded:
			ended = ended || f.of == id
		case kindPending, kindRemoved:
			if f.kind == kindPending && confirmed[f.nonce] {
				continue
			}
			// A token states its issue in whole seconds: one of the same
			// second may have been given before the removal.
			ended = ended || f.holds(now) && slices.Contains(persons, f.of) &&
				s.IssuedAt.Unix() <= f.removedAt().Add(ahead).Unix()
		}
	}
	return kept, ended, nil
}

// Keep keeps the support session s. opener is the id at the sign-in server of
// the user who opened it, "" for one without a user there: a removal may name
// the person by that id, which stays when the address changes.
func (r *Register) Keep(s Session, opener string) error {
	if opener = clean(opener); opener != "" {
		if err := r.write(fact{of: digest(s.ID), at: s.Expires, nonce: digest(opener), kind: kindOpener}, nil); err != nil {
			return err
		}
	}
	return r.write(fact{of: digest(s.ID), at: s.Expires, nonce: "0", kind: kindSession}, s)
}

// End ends the session s for good.
func (r *Register) End(s Session) error {
	return r.write(fact{of: digest(s.ID), at: s.Expires, nonce: "0", kind: kindEnded}, nil)
}

// Settle says that nothing is left to do about the ended support session s.
func (r *Register) Settle(s Session) error {
	return r.write(fact{of: digest(s.ID), at: s.Expires, nonce: "0", kind: kindSettled}, nil)
}

// Begin writes down that the access of person is about to be removed. Confirm
// or Withdraw follows; without either the removal holds after Undecided.
func (r *Register) Begin(now time.Time, person string) (Removal, error) {
	if person = clean(person); person == "" {
		return Removal{}, errors.New("no person named")
	}
	var nonce [8]byte
	_, _ = rand.Read(nonce[:]) // never fails
	m := Removal{Person: person, nonce: hex.EncodeToString(nonce[:])}
	return m, r.write(m.fact(now, kindPending), m.Person)
}

// Confirm says that the removal was made: each session of the person given
// until now is ended.
func (r *Register) Confirm(now time.Time, m Removal) error {
	return r.write(m.fact(now, kindRemoved), nil)
}

// Told says that every other place knows of the removal.
func (r *Register) Told(now time.Time, m Removal) error {
	return r.write(m.fact(now, kindTold), nil)
}

// Withdraw takes back a removal that was not made.
func (r *Register) Withdraw(m Removal) error {
	facts, err := r.facts()
	if err != nil {
		return err
	}
	for _, f := range facts {
		if f.nonce == m.nonce && f.kind == kindPending {
			err = errors.Join(err, os.Remove(r.path(f)))
		}
	}
	return errors.Join(err, r.sync())
}

// Open returns the support sessions that are not settled and the removals that
// hold and were not told, and deletes each fact whose time is over.
func (r *Register) Open(now time.Time) (sessions []Kept, removals []Removal, err error) {
	facts, err := r.facts()
	if err != nil {
		return nil, nil, err
	}
	has := map[string]bool{}
	for _, f := range facts {
		has[f.of+f.nonce+f.kind] = true
	}
	for _, f := range facts {
		if f.over(now) {
			_ = os.Remove(r.path(f)) // tried again at the next call
			continue
		}
		switch f.kind {
		case kindSession:
			if has[f.of+f.nonce+kindSettled] {
				continue
			}
			s := Kept{Ended: has[f.of+f.nonce+kindEnded]}
			if readErr := r.read(f, &s.Session); readErr != nil {
				err = errors.Join(err, readErr)
				continue
			}
			sessions = append(sessions, s)
		case kindPending:
			if has[f.of+f.nonce+kindTold] || !has[f.of+f.nonce+kindRemoved] && !f.holds(now) {
				continue
			}
			m := Removal{nonce: f.nonce}
			if readErr := r.read(f, &m.Person); readErr != nil {
				if !errors.Is(readErr, fs.ErrNotExist) { // withdrawn meanwhile
					err = errors.Join(err, readErr)
				}
				continue
			}
			removals = append(removals, m)
		}
	}
	return sessions, removals, err
}

// fact is the name of a file.
type fact struct {
	of    string    // digest of the session's id or of the person
	at    time.Time // the token's expiry; for a removal the time of writing
	nonce string    // tells two removals of one person apart
	kind  string
}

func (m Removal) fact(now time.Time, kind string) fact {
	return fact{of: digest(m.Person), at: now, nonce: m.nonce, kind: kind}
}

// holds says whether the removal f ends sessions.
func (f fact) holds(now time.Time) bool {
	return f.kind == kindRemoved || f.kind == kindPending && !now.Before(f.at.Add(Undecided))
}

// removedAt is the time until which the removal f covers sessions. One without
// an outcome may have been made at any time of its wait.
func (f fact) removedAt() time.Time {
	if f.kind == kindPending {
		return f.at.Add(Undecided)
	}
	return f.at
}

// over says whether no session that f speaks about can be left, nor a sign-in
// that was made with one in its last moment.
func (f fact) over(now time.Time) bool {
	return now.After(f.at.Add(endedsessions.Lifetime + 2*skew))
}

func (f fact) String() string {
	return fmt.Sprintf("%s.%d.%s.%s", f.of, f.at.Unix(), f.nonce, f.kind)
}

// parseFact reads the name of a file; ok is false for one that is no fact.
func parseFact(name string) (f fact, ok bool) {
	part := strings.Split(name, ".")
	if len(part) != 4 {
		return fact{}, false
	}
	at, err := strconv.ParseInt(part[1], 10, 64)
	f = fact{of: part[0], at: time.Unix(at, 0), nonce: part[2], kind: part[3]}
	return f, err == nil && len(f.of) == hex.EncodedLen(sha256.Size) && f.nonce != "" && slices.Contains(kinds, f.kind)
}

// facts lists the directory. A half-written file is removed once it is old.
func (r *Register) facts() ([]fact, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(r.dir)
	if err != nil {
		return nil, err
	}
	facts, foreign := make([]fact, 0, len(entries)), 0
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "new-") {
			if info, err := entry.Info(); err == nil && time.Since(info.ModTime()) > leftover {
				_ = os.Remove(filepath.Join(r.dir, entry.Name()))
			}
			continue
		}
		if f, ok := parseFact(entry.Name()); ok {
			facts = append(facts, f)
		} else {
			foreign++
		}
	}
	r.skipped(foreign)
	return facts, nil
}

// skipped counts the files that are no facts and logs each change of the count.
func (r *Register) skipped(foreign int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if foreign == r.foreign {
		return
	}
	r.foreign = foreign
	foreignFiles.Set(float64(foreign))
	slog.Warn("files in the register of support sessions have a name that it did not write; they are skipped", "files", foreign, "folder", r.dir)
}

func (r *Register) ready() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.made {
		return nil
	}
	if err := os.Mkdir(r.dir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	r.made = true
	return nil
}

func (r *Register) path(f fact) string { return filepath.Join(r.dir, f.String()) }

func (r *Register) read(f fact, into any) error {
	content, err := os.ReadFile(r.path(f))
	if err != nil {
		return err
	}
	return json.Unmarshal(content, into)
}

// write makes the file in one step and returns once it lies on the disk.
func (r *Register) write(f fact, content any) error {
	if err := r.ready(); err != nil {
		return err
	}
	file, err := os.CreateTemp(r.dir, "new-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(file.Name()) }()
	err = json.NewEncoder(file).Encode(content)
	if err = errors.Join(err, file.Sync(), file.Close()); err != nil {
		return err
	}
	return cmp.Or(os.Rename(file.Name(), r.path(f)), r.sync())
}

// sync puts the names of the directory on the disk.
func (r *Register) sync() error {
	dir, err := os.Open(r.dir)
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}

func clean(person string) string { return strings.ToLower(strings.TrimSpace(person)) }

func digest(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}
