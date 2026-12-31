// Package lease says which program may remove an installation: a lease per
// deployment, with a fencing token, kept in a file beside the deployment records.
//
// A program takes the lease before it removes anything (Try, Follow), renews it
// while it works and gives it back (End). A program that ends without giving it
// back leaves it standing; another one takes it over once it saw no renewal for
// the whole TTL. That is measured on the observer's own clock, from its own first
// look: the clocks of two machines are never compared.
//
// The holder counts its own time from the start of its last renewal and gives up a
// quarter of the TTL before anybody else may begin: the context of its hold ends,
// which ends a running OpenTofu and every cloud call, and Check refuses the next
// step. Every take-over raises the token, and Write, through which the store saves
// and deletes a record, refuses a program whose lease or whose copy of the record
// is no longer the current one. So a late holder never writes over its successor.
//
// The file holds no credential. It stays when the record goes: without it a program
// with an old copy could save a removed record again.
package lease

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

// TTL is how long a lease stands without a renewal. New copies it; only a test
// changes it, before its first store.
var TTL = time.Minute

// folder is the directory of the leases below the records. The store reads no
// directory, so a lease is never taken for a record.
const folder = "wipes"

var (
	// ErrLost is the end of a hold whose lease ran out or went to another program.
	ErrLost = errors.New("this program no longer holds the lease on the removal of the deployment")
	// ErrMoved refuses a program whose copy of the record is from before another
	// program held the lease.
	ErrMoved = errors.New("another program has changed the deployment record since this one read it")
)

// HeldError refuses a program while another holder has the lease.
type HeldError struct{ Holder string }

func (e *HeldError) Error() string {
	return "the program " + e.Holder + " holds the lease on the removal of the deployment"
}

// Busy says that err is the refusal of a lease or a record that another program
// holds or has changed, not a failure of the volume.
func Busy(err error) bool {
	var held *HeldError
	return errors.As(err, &held) || errors.Is(err, ErrMoved) || errors.Is(err, ErrLost)
}

// state is the content of a lease file.
type state struct {
	Token     uint64    `json:"token"`            // raised by every take-over
	Holder    string    `json:"holder,omitempty"` // "": given back
	Seq       uint64    `json:"seq"`              // raised by every write
	RenewedAt time.Time `json:"renewedAt"`        // for a reader; never compared
}

func (s state) same(o state) bool {
	return s.Token == o.Token && s.Holder == o.Holder && s.Seq == o.Seq
}

// known is what this program knows of one lease.
type known struct {
	base  state     // as it stood when this program last had the current record
	seen  state     // the last one seen
	since time.Time // since when seen has not changed
}

// Leases are the leases beside one folder of records, seen by one program. A nil
// *Leases belongs to a program without a store: it is alone and holds everything.
type Leases struct {
	dir, me string
	ttl     time.Duration

	mu    sync.Mutex
	known map[string]*known
	holds map[string]*Hold
}

// New returns the leases beside the records in dir for a program of its own.
func New(dir string) *Leases {
	host, _ := os.Hostname()
	return &Leases{
		dir: dir, ttl: TTL,
		me:    cmp.Or(strings.TrimSpace(os.Getenv("CATALYST_POD_NAME")), host, "unnamed") + "/" + rand.Text()[:8],
		known: map[string]*known{}, holds: map[string]*Hold{},
	}
}

// Look notes how the lease of id stands. The store calls it before it reads the
// record: a change after that is seen by Try and by Write.
func (l *Leases) Look(id string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	cur, err := l.read(id)
	if err != nil {
		cur = state{Seq: math.MaxUint64} // unread: the copy counts as an old one
	}
	l.look(id, cur)
}

func (l *Leases) look(id string, cur state) *known {
	k := l.known[id]
	if k == nil {
		k = &known{base: cur, seen: cur, since: time.Now()}
		l.known[id] = k
	} else if !k.seen.same(cur) {
		k.seen, k.since = cur, time.Now()
	}
	return k
}

// free says whether nobody holds the lease cur any more.
func (l *Leases) free(id string, k *known, cur state) bool {
	return cur.Holder == "" || (cur.Holder == l.me && l.holds[id] == nil) || time.Since(k.since) >= l.ttl
}

// Try takes the lease of id, or answers a *HeldError at once.
func (l *Leases) Try(id string) (*Hold, error) {
	if l == nil {
		return nil, nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.holds[id] != nil {
		return nil, &HeldError{Holder: l.me}
	}
	var h *Hold
	err := l.locked(func() error {
		start := time.Now()
		cur, err := l.read(id)
		if err != nil {
			return err
		}
		k := l.look(id, cur)
		if !l.free(id, k, cur) {
			return &HeldError{Holder: cur.Holder}
		}
		next := state{Token: cur.Token + 1, Holder: l.me, Seq: cur.Seq + 1}
		if err := l.write(id, next); err != nil {
			return err
		}
		h = &Hold{l: l, id: id, token: next.Token, moved: !k.base.same(cur), until: start.Add(l.ttl * 3 / 4)}
		if !h.moved {
			k.base = next
		}
		k.seen, k.since = next, start
		return nil
	})
	if err != nil {
		return nil, err
	}
	l.holds[id] = h
	h.start()
	return h, nil
}

// Follow takes the lease of id as soon as nobody else holds it and then calls got,
// with the reason it waited, "" when it did not. waiting hears each new reason. No
// event tells that a program ended, so the lease is looked at again until then.
func (l *Leases) Follow(id string, waiting func(why string), got func(h *Hold, waited string)) {
	said := ""
	var look func()
	look = func() {
		h, err := l.Try(id)
		if err == nil {
			got(h, said)
			return
		}
		if why := err.Error(); why != said {
			said = why
			waiting(why)
		}
		time.AfterFunc(l.ttl/6, look)
	}
	look()
}

// Write calls write, which changes the record of id on the volume, unless another
// program holds the lease or held it since this one last had the current record.
// No take-over happens during write.
func (l *Leases) Write(id string, write func() error) error {
	if l == nil {
		return write()
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.locked(func() error {
		start := time.Now()
		cur, err := l.read(id)
		if err != nil {
			return err
		}
		k := l.look(id, cur)
		if h := l.holds[id]; h != nil {
			if h.moved {
				return ErrMoved
			}
			if err := h.renewed(start, cur); err != nil {
				return err
			}
			return write()
		}
		if !l.free(id, k, cur) {
			return &HeldError{Holder: cur.Holder}
		}
		if !k.base.same(cur) {
			return ErrMoved
		}
		return write()
	})
}

// Hold is a lease this program holds. The nil *Hold is that of a program without a
// store and is never lost.
type Hold struct {
	l     *Leases
	id    string
	token uint64
	moved bool // guarded by l.mu

	ctx    context.Context // ends when the lease is lost or given back
	cancel context.CancelCauseFunc

	mu           sync.Mutex
	until        time.Time // the end of the lease as its holder counts it
	beat, expiry *time.Timer
	over         bool // lost or given back
}

func (h *Hold) start() {
	h.ctx, h.cancel = context.WithCancelCause(context.Background())
	h.mu.Lock()
	defer h.mu.Unlock()
	h.beat = time.AfterFunc(h.l.ttl/6, h.renew)
	h.expiry = time.AfterFunc(time.Until(h.until), h.expire)
}

// renew is the heartbeat. A failed write is tried again at the next beat, until
// the lease runs out.
func (h *Hold) renew() {
	h.l.mu.Lock()
	err := h.l.locked(func() error {
		start := time.Now()
		cur, err := h.l.read(h.id)
		if err != nil {
			return err
		}
		return h.renewed(start, cur)
	})
	h.l.mu.Unlock()
	if errors.Is(err, ErrLost) {
		h.lose()
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.over {
		h.beat = time.AfterFunc(h.l.ttl/6, h.renew)
	}
}

// renewed writes the lease cur, read at start, once more; the caller holds l.mu and
// the lock of the volume.
func (h *Hold) renewed(start time.Time, cur state) error {
	h.mu.Lock()
	over := h.over || !time.Now().Before(h.until)
	h.mu.Unlock()
	if over || !h.owns(cur) {
		return ErrLost
	}
	cur.Seq++
	if err := h.l.write(h.id, cur); err != nil {
		return err
	}
	k := h.l.look(h.id, cur)
	if !h.moved {
		k.base = cur
	}
	h.mu.Lock()
	h.until = start.Add(h.l.ttl * 3 / 4)
	h.mu.Unlock()
	return nil
}

func (h *Hold) owns(cur state) bool { return cur.Holder == h.l.me && cur.Token == h.token }

func (h *Hold) expire() {
	h.mu.Lock()
	left := time.Until(h.until)
	if left > 0 && !h.over {
		h.expiry = time.AfterFunc(left, h.expire)
	}
	h.mu.Unlock()
	if left <= 0 {
		h.lose()
	}
}

func (h *Hold) lose() {
	h.mu.Lock()
	h.over = true
	h.mu.Unlock()
	h.cancel(ErrLost)
}

// Check is asked before each destroying step: it reads the lease again and answers
// ErrLost once it is no longer this program's. A lease that cannot be read is an
// error too.
func (h *Hold) Check() error {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	over := h.over || !time.Now().Before(h.until)
	h.mu.Unlock()
	if !over {
		cur, err := h.l.read(h.id)
		if err != nil {
			return err
		}
		over = !h.owns(cur)
	}
	if over {
		h.lose()
		return ErrLost
	}
	return nil
}

// Moved says that another program held the lease since this one read the record:
// the copy here is old, and nothing is saved, until Reread.
func (h *Hold) Moved() bool {
	if h == nil {
		return false
	}
	h.l.mu.Lock()
	defer h.l.mu.Unlock()
	return h.moved
}

// Reread says that the caller has read the record again under this hold.
func (h *Hold) Reread() {
	h.l.mu.Lock()
	defer h.l.mu.Unlock()
	h.moved = false
	if k := h.l.known[h.id]; h.owns(k.seen) {
		k.base = k.seen
	}
}

// End gives the lease back. The caller has stopped its work, also after a loss.
func (h *Hold) End() {
	if h == nil {
		return
	}
	h.mu.Lock()
	h.over = true
	h.beat.Stop()
	h.expiry.Stop()
	h.mu.Unlock()
	h.cancel(context.Canceled)
	l := h.l
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.holds[h.id] != h {
		return // given back before
	}
	delete(l.holds, h.id)
	// Not written: this program may take it again at once, any other after the TTL.
	_ = l.locked(func() error {
		cur, err := l.read(h.id)
		if err != nil || !h.owns(cur) {
			return err
		}
		cur.Holder, cur.Seq = "", cur.Seq+1
		if err := l.write(h.id, cur); err != nil {
			return err
		}
		if k := l.look(h.id, cur); !h.moved {
			k.base = cur
		}
		return nil
	})
}

type holdKey struct{}

// Context is parent for the work done under h: it ends when the lease is lost, and
// Check finds h in it.
func (h *Hold) Context(parent context.Context) (context.Context, context.CancelFunc) {
	if h == nil {
		return context.WithCancel(parent)
	}
	ctx, cancel := context.WithCancelCause(context.WithValue(parent, holdKey{}, h))
	stop := context.AfterFunc(h.ctx, func() { cancel(context.Cause(h.ctx)) })
	return ctx, func() { stop(); cancel(nil) }
}

// Check is Hold.Check of the hold ctx works under; without one it is nil.
func Check(ctx context.Context) error {
	h, _ := ctx.Value(holdKey{}).(*Hold)
	return h.Check()
}

func (l *Leases) path(id string) (string, error) {
	if id == "" || strings.HasPrefix(id, ".") || filepath.Base(id) != id {
		return "", fmt.Errorf("lease: %q is no deployment id", id)
	}
	return filepath.Join(l.dir, folder, id+".json"), nil
}

// read returns the lease of id; one that was never taken is the zero state.
func (l *Leases) read(id string) (state, error) {
	path, err := l.path(id)
	if err != nil {
		return state{}, err
	}
	raw, err := os.ReadFile(path) // #nosec G304 -- a checked id below the store's own folder
	if errors.Is(err, fs.ErrNotExist) {
		return state{}, nil
	}
	var s state
	if err == nil {
		err = json.Unmarshal(raw, &s)
	}
	if err != nil {
		return state{}, fmt.Errorf("lease: read %q: %w", path, err)
	}
	return s, nil
}

// write replaces the lease of id; the caller holds the lock of the volume.
func (l *Leases) write(id string, s state) error {
	path, err := l.path(id)
	if err != nil {
		return err
	}
	s.RenewedAt = time.Now().UTC()
	data, err := json.Marshal(s)
	if err != nil {
		return err
	}
	if err := os.Mkdir(filepath.Dir(path), 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("lease: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+id+".*.tmp")
	if err != nil {
		return fmt.Errorf("lease: %w", err)
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	_, err = tmp.Write(data)
	if err = errors.Join(err, tmp.Sync(), tmp.Close()); err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	if err != nil {
		return fmt.Errorf("lease: write %q: %w", path, err)
	}
	return nil
}

// locked calls fn while no other program changes a lease or a record. The kernel
// frees the lock of a program that ended.
func (l *Leases) locked(fn func() error) error {
	f, err := os.OpenFile(filepath.Join(l.dir, "."+folder+".lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("lease: %w", err)
	}
	defer func() { _ = f.Close() }() // frees the lock
	err = syscall.EINTR
	for errors.Is(err, syscall.EINTR) {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
	}
	if err != nil {
		return fmt.Errorf("lease: lock the records: %w", err)
	}
	return fn()
}
