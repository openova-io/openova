package rotation

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"
)

// KeyCloud is a cloud as the measurement sees it. K is a key's credentials; the
// calls that change a key are signed with another key of the same user.
type KeyCloud[K any] interface {
	// List reads the keys of the user of signer. It changes nothing.
	List(ctx context.Context, signer K) ([]ListedKey, error)
	// Make makes one more key of the user of signer.
	Make(ctx context.Context, signer K) (id string, made K, err error)
	SwitchOff(ctx context.Context, signer K, id string) error
	SwitchOn(ctx context.Context, signer K, id string) error
	Delete(ctx context.Context, signer K, id string) error
	// Answer makes one read-only call signed with key and returns what the cloud
	// answered. No answer at all is an error.
	Answer(ctx context.Context, key K) (accepted bool, answer string, err error)
}

// ListedKey is one key as the cloud lists it. LastUsed is the zero time where
// the cloud reports none.
type ListedKey struct {
	ID       string
	Active   bool
	LastUsed time.Time
}

// ErrUnsure ends a measurement that found no value it can stand behind. Nothing
// is recorded then, so no Sovereign ends a key on that cloud.
var ErrUnsure = errors.New("the measurement is not sure; nothing is to be recorded")

const (
	useRounds  = 3                // how often a key is used and then left alone
	useFor     = 40 * time.Minute // how long a round uses the key
	tick       = time.Minute      // between two uses, and between two readings
	restFor    = 6 * time.Hour    // how long a report must stand still after a round
	restLimit  = 24 * time.Hour   // when the cloud should have reported a round
	answerGap  = 150 * time.Second
	answersOf  = 3 // equal answers in a row
	answerWait = 20 * time.Minute
	maxMisses  = 10 // readings in a row that may fail
	cleanLimit = 5 * time.Minute
)

// measurement is one run. gate is the key it was given, which it never ends;
// own is the key it made.
type measurement[K any] struct {
	cloud        KeyCloud[K]
	clock        Clock
	gate, own    K
	gateID, id   string
	uses         []time.Time
	lastTry      time.Time
	reads        []reading
	off, deleted string
}

// reading is what the cloud reported at a time.
type reading struct{ at, used time.Time }

// MeasureCloud measures what a cloud does with a key, on a key it makes itself
// with gate and deletes at the end. gate must be the only key of its user, or
// the run ends before it changed anything: a key that something else uses is
// never touched. After a failure the key that the run made is ended and gate
// stays as it is.
func MeasureCloud[K any](ctx context.Context, cloud KeyCloud[K], clock Clock, gate K, gateID string) (*Measured, []string, error) {
	m := &measurement[K]{cloud: cloud, clock: clock, gate: gate, gateID: gateID}
	keys, err := cloud.List(ctx, gate)
	if err != nil {
		return nil, nil, fmt.Errorf("read the keys of the user, nothing was changed: %w", err)
	}
	if gateID == "" || len(keys) != 1 || keys[0].ID != gateID || !keys[0].Active {
		return nil, nil, fmt.Errorf("the user of the key holds %d keys; it must hold exactly the one that is given, switched on, so nothing was changed: %s", len(keys), ends(keys))
	}
	id, own, err := cloud.Make(ctx, gate)
	if err != nil || id == "" || id == gateID {
		return nil, nil, m.lostKey(ctx, err)
	}
	m.id, m.own = id, own
	got, evidence, err := m.run(ctx)
	if err == nil {
		return got, evidence, nil
	}
	if cerr := m.clean(ctx); cerr != nil {
		return nil, evidence, fmt.Errorf("%w; the key that this run made, its id ends in %s, could not be deleted and is to be deleted by hand; the given key is unchanged: %v", err, end(id), cerr)
	}
	return nil, append(evidence, "the key that this run made is deleted; the given key is unchanged"), err
}

// lostKey names a key that the cloud may hold although Make failed. It is not
// touched: nothing proves that this run made it.
func (m *measurement[K]) lostKey(ctx context.Context, cause error) error {
	if cause == nil {
		cause = errors.New("the answer names no new key")
	}
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanLimit)
	defer cancel()
	keys, err := m.cloud.List(cctx, m.gate)
	if err != nil {
		return fmt.Errorf("make a key: %w; whether the cloud holds a new one cannot be read: %v", cause, err)
	}
	if len(keys) > 1 {
		return fmt.Errorf("make a key: %w; the user holds a second key now, which this run cannot prove to be its own and leaves: %s", cause, ends(keys))
	}
	return fmt.Errorf("make a key: %w; the user holds no new key", cause)
}

func (m *measurement[K]) run(ctx context.Context) (*Measured, []string, error) {
	if err := m.listed(ctx, true); err != nil {
		return nil, nil, err
	}
	if err := m.works(ctx); err != nil {
		return nil, nil, err
	}
	for n := 0; n < useRounds; n++ {
		if err := m.round(ctx); err != nil {
			return nil, nil, fmt.Errorf("the last use, round %d of %d: %w", n+1, useRounds, err)
		}
	}
	delay, rounding, err := accuracy(m.uses, m.reads)
	if err != nil {
		return nil, nil, err
	}
	evidence := []string{fmt.Sprintf("last use: %d uses in %d rounds, %d readings; reported at most %s late and %s too early", len(m.uses), useRounds, len(m.reads), delay, rounding)}

	if err := m.cloud.SwitchOff(ctx, m.gate, m.id); err != nil {
		return nil, evidence, fmt.Errorf("switch the made key off: %w", err)
	}
	if err := m.listed(ctx, false); err != nil {
		return nil, evidence, err
	}
	if m.off, err = m.refusedAs(ctx); err != nil {
		return nil, evidence, fmt.Errorf("a key that is switched off: %w", err)
	}
	// The way back of the replacement: a key that is switched off works again.
	if err := m.cloud.SwitchOn(ctx, m.gate, m.id); err != nil {
		return nil, evidence, fmt.Errorf("switch the made key on again: %w", err)
	}
	if err := m.works(ctx); err != nil {
		return nil, evidence, fmt.Errorf("a key that is switched on again: %w", err)
	}
	evidence = append(evidence, "a key that is switched off is answered "+m.off+", and works after it is switched on again")

	if err := m.end(ctx); err != nil {
		return nil, evidence, err
	}
	if m.deleted, err = m.refusedAs(ctx); err != nil {
		return nil, evidence, fmt.Errorf("a key that is deleted: %w", err)
	}
	evidence = append(evidence, "a key that is deleted is answered "+m.deleted)
	got := &Measured{Day: m.clock.Now().UTC().Format(time.DateOnly), Caller: true, OffAnswer: m.off, DeletedAnswer: m.deleted,
		LastUseDelaySeconds: seconds(delay), LastUseRoundingSeconds: seconds(rounding)}
	if why := got.Why(m.clock.Now()); why != "" {
		return nil, evidence, fmt.Errorf("%w: %s", ErrUnsure, why)
	}
	return got, append(evidence, got.Line()), nil
}

// seconds rounds up: a shorter time than the measured one is never recorded.
func seconds(d time.Duration) int64 { return int64((d + time.Second - 1) / time.Second) }

// listed holds the cloud's list to the given key, on, and the made one.
func (m *measurement[K]) listed(ctx context.Context, active bool) error {
	keys, err := m.cloud.List(ctx, m.gate)
	if err != nil {
		return err
	}
	var gate, own bool
	for _, k := range keys {
		gate = gate || k.ID == m.gateID && k.Active
		own = own || k.ID == m.id && k.Active == active
	}
	if len(keys) != 2 || !gate || !own {
		return fmt.Errorf("%w: the cloud does not list the given key and the made one as they should be: %s", ErrUnsure, ends(keys))
	}
	return nil
}

// use makes one call with the made key.
func (m *measurement[K]) use(ctx context.Context) (bool, string, error) {
	m.lastTry = m.clock.Now()
	at := m.lastTry
	ok, answer, err := m.cloud.Answer(ctx, m.own)
	if err == nil && ok {
		m.uses = append(m.uses, at)
	}
	return ok, answer, err
}

// works waits until the cloud accepts the made key three times in a row.
func (m *measurement[K]) works(ctx context.Context) error {
	for n, until := 0, m.clock.Now().Add(answerWait); ; {
		ok, answer, err := m.use(ctx)
		if n++; err != nil || !ok {
			n = 0
		}
		if n == answersOf {
			return nil
		}
		if !m.clock.Now().Before(until) {
			return fmt.Errorf("%w: the cloud does not accept the made key (%s, %v)", ErrUnsure, answer, err)
		}
		if err := m.clock.Sleep(ctx, tick); err != nil {
			return err
		}
	}
}

// refusedAs is the answer that the cloud gives to the made key three times in a
// row over five minutes, while it goes on accepting the given one: without that
// a refusal says nothing about the made key.
func (m *measurement[K]) refusedAs(ctx context.Context) (string, error) {
	last := "no answer"
	for n, until := 0, m.clock.Now().Add(answerWait); ; {
		ok, answer, err := m.cloud.Answer(ctx, m.own)
		control, _, cerr := m.cloud.Answer(ctx, m.gate)
		switch {
		case err != nil || cerr != nil || !control || ok || !refusal.MatchString(answer):
			n = 0
		case answer != last:
			n = 1
		default:
			n++
		}
		if err == nil {
			last = answer
		}
		if n == answersOf {
			return last, nil
		}
		if !m.clock.Now().Before(until) {
			return "", fmt.Errorf("%w: the cloud gave no lasting refusal, the last answer was %s", ErrUnsure, last)
		}
		if err := m.clock.Sleep(ctx, answerGap); err != nil {
			return "", err
		}
	}
}

// round uses the made key for a while and then leaves it alone until the cloud's
// report of it stands still.
func (m *measurement[K]) round(ctx context.Context) error {
	start, misses := m.clock.Now(), 0
	for m.clock.Now().Before(start.Add(useFor)) {
		if _, _, err := m.use(ctx); err != nil && ctx.Err() != nil {
			return ctx.Err()
		}
		if _, err := m.read(ctx, &misses); err != nil {
			return err
		}
		if err := m.clock.Sleep(ctx, tick); err != nil {
			return err
		}
	}
	var last time.Time
	moved := m.clock.Now()
	for limit := moved.Add(restLimit); ; {
		used, err := m.read(ctx, &misses)
		if err != nil {
			return err
		}
		now := m.clock.Now()
		if !used.IsZero() && !used.Equal(last) {
			last, moved = used, now
		}
		// A report from before the round says nothing about it, however long it
		// stands. One step back is what a cloud that rounds may answer.
		if !last.Before(start.Add(-time.Hour)) && now.Sub(moved) >= restFor {
			return nil
		}
		if !now.Before(limit) {
			return fmt.Errorf("%w: the cloud did not report the uses for %s", ErrUnsure, restLimit)
		}
		if err := m.clock.Sleep(ctx, tick); err != nil {
			return err
		}
	}
}

// read reads the cloud's report about the made key. A few readings in a row may
// fail: one that is missing makes the measured delay longer, never shorter.
func (m *measurement[K]) read(ctx context.Context, misses *int) (time.Time, error) {
	keys, err := m.cloud.List(ctx, m.gate)
	if err != nil {
		if *misses++; *misses > maxMisses || ctx.Err() != nil {
			return time.Time{}, fmt.Errorf("read the last use: %w", err)
		}
		return time.Time{}, nil
	}
	*misses = 0
	i := slices.IndexFunc(keys, func(k ListedKey) bool { return k.ID == m.id })
	if i < 0 || len(keys) != 2 || !keys[i].Active {
		return time.Time{}, fmt.Errorf("%w: something else changes the keys of the user: %s", ErrUnsure, ends(keys))
	}
	used := keys[i].LastUsed
	if used.IsZero() {
		return used, nil
	}
	if used.After(m.lastTry.Add(tick)) {
		return used, fmt.Errorf("%w: the cloud reports a use later than the last one of this run", ErrUnsure)
	}
	if n := len(m.reads); n > 0 && used.Before(m.reads[n-1].used) {
		return used, fmt.Errorf("%w: the cloud's report went back from a later use to an earlier one", ErrUnsure)
	}
	m.reads = append(m.reads, reading{m.clock.Now(), used})
	return used, nil
}

// accuracy is, from the uses and what the cloud reported at each time, how much
// earlier than a use the reported time may be, and how late a use is reported.
// Each is one tick longer than what was seen, the time between two readings.
func accuracy(uses []time.Time, reads []reading) (delay, rounding time.Duration, err error) {
	if len(uses) == 0 || len(reads) == 0 {
		return 0, 0, fmt.Errorf("%w: the cloud reported no use", ErrUnsure)
	}
	rounding = max(uses[len(uses)-1].Sub(reads[len(reads)-1].used), 0)
	// While the key is used every minute, two reported times that follow one
	// another are as far apart as the cloud rounds. Across the rest between two
	// rounds they say nothing: the uses on both sides are counted.
	for i := 1; i < len(reads); i++ {
		from, to := reads[i-1].used, reads[i].used
		latest := from
		for _, u := range uses {
			if u.After(latest) && u.Before(to) {
				latest = u
			}
		}
		rounding = max(rounding, latest.Sub(from))
	}
	rounding += tick
	for _, u := range uses {
		i := slices.IndexFunc(reads, func(r reading) bool { return !r.used.Add(rounding).Before(u) && !r.at.Before(u) })
		if i < 0 {
			return 0, 0, fmt.Errorf("%w: a use was never reported", ErrUnsure)
		}
		delay = max(delay, reads[i].at.Sub(u))
	}
	return delay + tick, rounding, nil
}

// end switches the made key off and deletes it, signed with the given key, and
// reads that the user holds only the given key.
func (m *measurement[K]) end(ctx context.Context) error {
	if m.id == "" || m.id == m.gateID {
		return errors.New("no key was made; none is ended")
	}
	if err := m.cloud.SwitchOff(ctx, m.gate, m.id); err != nil {
		return fmt.Errorf("switch the made key off: %w", err)
	}
	if err := m.cloud.Delete(ctx, m.gate, m.id); err != nil {
		return fmt.Errorf("delete the made key: %w", err)
	}
	return m.alone(ctx)
}

func (m *measurement[K]) alone(ctx context.Context) error {
	keys, err := m.cloud.List(ctx, m.gate)
	if err != nil {
		return err
	}
	if len(keys) != 1 || keys[0].ID != m.gateID || !keys[0].Active {
		return fmt.Errorf("%w: the user does not hold the given key alone: %s", ErrUnsure, ends(keys))
	}
	return nil
}

// clean ends the made key after a failure, also after the run was stopped.
func (m *measurement[K]) clean(ctx context.Context) error {
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanLimit)
	defer cancel()
	var err error
	for n := 0; n < answersOf; n++ {
		if m.alone(cctx) == nil {
			return nil
		}
		if err = m.end(cctx); err == nil {
			return nil
		}
		if serr := m.clock.Sleep(cctx, 10*time.Second); serr != nil {
			break
		}
	}
	return err
}

// end is what a line shows of a key's id.
func end(id string) string {
	if len(id) <= 4 {
		return "?"
	}
	return id[len(id)-4:]
}

func ends(keys []ListedKey) string {
	s := "the ids end in"
	for _, k := range keys {
		s += " " + end(k.ID)
		if !k.Active {
			s += " (off)"
		}
	}
	return s
}
