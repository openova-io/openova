package rotation

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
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
	// answered. kind is one of Calls; without one it is the call whose answer
	// tells later whether an ended key is refused. No answer at all is an error.
	Answer(ctx context.Context, key K, kind string) (accepted bool, answer string, err error)
}

// ListedKey is one key as the cloud lists it. LastUsed is the zero time where
// there is none: NoUse then says whether the cloud answered that it knows no use
// of the key. Without it the last use could not be read.
type ListedKey struct {
	ID       string
	Active   bool
	LastUsed time.Time
	NoUse    bool
}

// Subject is what a measurement works on: a user with two keys, both made for
// the measurement. Signer signs the calls and is never changed. Key is used,
// switched off and on, and deleted at the end.
type Subject[K any] struct {
	// Pack and Address say whose cloud it is; the record names both.
	Pack, Address string
	Signer, Key   K
	SignerID      string
	KeyID         string
}

// ErrUnsure ends a measurement that found no value it can stand behind. Nothing
// is recorded then, so no Sovereign ends a key on that cloud.
var ErrUnsure = errors.New("the measurement is not sure; nothing is to be recorded")

const (
	useRounds  = 2                // how often a key is used with one kind of call and then left alone
	useFor     = 40 * time.Minute // how long a round uses the key
	tick       = time.Minute      // between two uses, and between two readings
	restFor    = 6 * time.Hour    // how long a report must stand still after a round
	restLimit  = 24 * time.Hour   // when the cloud should have reported a round
	answerGap  = 150 * time.Second
	answersOf  = 3 // equal answers in a row
	answerWait = 20 * time.Minute
	stepBack   = time.Hour // how much earlier than a use a cloud that rounds may report it
	maxMisses  = 10        // readings in a row that may fail
	cleanLimit = 5 * time.Minute
)

// measurement is one run.
type measurement[K any] struct {
	Subject[K]
	cloud        KeyCloud[K]
	clock        Clock
	began        time.Time   // when the run began
	uses         []time.Time // with the kind of call that is measured now
	reads        []reading   // since that kind began
	lastTry      time.Time   // of any kind
	newest       time.Time   // the latest use the cloud reported
	made         string      // a key that this run made and did not delete yet
	switched     bool        // the measured key may be off by this run
	off, deleted string
}

// reading is what the cloud reported at a time.
type reading struct{ at, used time.Time }

// MeasureCloud measures what a cloud does with a key. The user must hold exactly
// the two keys of on, both switched on, and the cloud must have seen no use of
// the one that is measured; otherwise the run ends before it changed or used
// anything. After a failure the measured key is switched on again and stays,
// because something else may use it after all, and a key that the run made is
// deleted. The signing key is never changed.
func MeasureCloud[K any](ctx context.Context, cloud KeyCloud[K], clock Clock, on Subject[K]) (*Measured, []string, error) {
	m := &measurement[K]{Subject: on, cloud: cloud, clock: clock, began: clock.Now()}
	if err := m.fits(ctx); err != nil {
		return nil, nil, fmt.Errorf("nothing was changed: %w", err)
	}
	got, evidence, err := m.run(ctx)
	if err == nil {
		return got, evidence, nil
	}
	left, cerr := m.restore(ctx)
	if cerr != nil {
		return nil, evidence, fmt.Errorf("%w; the signing key is unchanged, but this run could not set the rest right, which is to be done by hand: %v", err, cerr)
	}
	return nil, append(evidence, left+"; the signing key is unchanged"), err
}

// RehearseCloud is MeasureCloud up to its first change, and one call of each kind
// signed with the signing key. It changes nothing and does not use the key that
// is to be measured, so the same two keys serve a measurement afterwards.
func RehearseCloud[K any](ctx context.Context, cloud KeyCloud[K], clock Clock, on Subject[K]) ([]string, error) {
	m := &measurement[K]{Subject: on, cloud: cloud, clock: clock}
	if err := m.fits(ctx); err != nil {
		return nil, fmt.Errorf("nothing was changed: %w", err)
	}
	evidence := []string{"the user holds the two given keys and no other one, and the cloud reports no use of the one to measure"}
	for _, kind := range append([]string{""}, Calls...) {
		name := "the call that later tells an ended key"
		if kind != "" {
			name = "a call of the kind " + kind
		}
		ok, answer, err := cloud.Answer(ctx, on.Signer, kind)
		if err != nil {
			return evidence, fmt.Errorf("nothing was changed: %s: %w", name, err)
		}
		if !ok {
			return evidence, fmt.Errorf("nothing was changed: %s is answered %s; the user lacks the right to make it", name, answer)
		}
		evidence = append(evidence, name+" is accepted")
	}
	return append(evidence, fmt.Sprintf("a measurement would use the key whose id ends in %s with each kind of call (%s), at least %s in all, then switch it off, on and off again and delete it, and make one more key and delete that; nothing was changed and nothing is to be recorded",
		end(on.KeyID), strings.Join(Calls, ", "), time.Duration(useRounds*len(Calls))*(useFor+restFor))), nil
}

// fits holds the user to the two given keys before anything is changed.
func (m *measurement[K]) fits(ctx context.Context) error {
	if m.SignerID == "" || m.KeyID == "" || m.SignerID == m.KeyID {
		return errors.New("the measurement needs two different keys of one user")
	}
	keys, err := m.cloud.List(ctx, m.Signer)
	if err != nil {
		return fmt.Errorf("read the keys of the user: %w", err)
	}
	if len(keys) == 1 {
		return fmt.Errorf("the user of the key holds no other one: a key that is the only one of its user may be somebody's key in use, so it is not measured with; %s", ends(keys))
	}
	if err := m.holds(keys, true); err != nil {
		return err
	}
	for _, k := range keys {
		switch {
		case k.ID != m.KeyID:
		case !k.LastUsed.IsZero():
			return errors.New("the cloud reports a use of the key to measure; the measurement takes only a key that nothing has used, so make a new one for it")
		case !k.NoUse:
			return fmt.Errorf("%w: the last use of the key to measure could not be read, so nothing says that it is not in use", ErrUnsure)
		}
	}
	return nil
}

// holds says whether keys are the two given ones, the signing key on and the
// measured one as active says.
func (m *measurement[K]) holds(keys []ListedKey, active bool) error {
	var signer, own bool
	for _, k := range keys {
		signer = signer || k.ID == m.SignerID && k.Active
		own = own || k.ID == m.KeyID && k.Active == active
	}
	if len(keys) != 2 || !signer || !own {
		return fmt.Errorf("%w: the cloud does not list exactly the two given keys, each as it should be: %s", ErrUnsure, ends(keys))
	}
	return nil
}

func (m *measurement[K]) run(ctx context.Context) (*Measured, []string, error) {
	var evidence []string
	var delay, rounding time.Duration
	for _, kind := range Calls {
		late, early, err := m.reported(ctx, kind)
		if err != nil {
			return nil, evidence, fmt.Errorf("the last use, calls of the kind %s: %w", kind, err)
		}
		evidence = append(evidence, fmt.Sprintf("last use, calls of the kind %s: %d uses in %d rounds, %d readings; reported at most %s late and %s too early", kind, len(m.uses), useRounds, len(m.reads), late, early))
		delay, rounding = max(delay, late), max(rounding, early)
	}

	if err := m.works(ctx, ""); err != nil {
		return nil, evidence, err
	}
	m.switched = true
	if err := m.cloud.SwitchOff(ctx, m.Signer, m.KeyID); err != nil {
		return nil, evidence, fmt.Errorf("switch the measured key off: %w", err)
	}
	err := m.listed(ctx, false)
	if err != nil {
		return nil, evidence, err
	}
	if m.off, err = m.refusedAs(ctx); err != nil {
		return nil, evidence, fmt.Errorf("a key that is switched off: %w", err)
	}
	// The way back of the replacement: a key that is switched off works again.
	if err := m.cloud.SwitchOn(ctx, m.Signer, m.KeyID); err != nil {
		return nil, evidence, fmt.Errorf("switch the measured key on again: %w", err)
	}
	if err := m.works(ctx, ""); err != nil {
		return nil, evidence, fmt.Errorf("a key that is switched on again: %w", err)
	}
	evidence = append(evidence, "a key that is switched off is answered "+m.off+", and works after it is switched on again")

	if err := m.end(ctx, m.KeyID); err != nil {
		return nil, evidence, err
	}
	if m.deleted, err = m.refusedAs(ctx); err != nil {
		return nil, evidence, fmt.Errorf("a key that is deleted: %w", err)
	}
	evidence = append(evidence, "a key that is deleted is answered "+m.deleted)
	if err := m.makes(ctx); err != nil {
		return nil, evidence, err
	}
	evidence = append(evidence, "the user makes a key of its own and deletes it")
	got := &Measured{Version: RecordVersion, Pack: m.Pack, Address: m.Address, Day: m.clock.Now().UTC().Format(time.DateOnly), Caller: true,
		Calls: Calls, OffAnswer: m.off, DeletedAnswer: m.deleted, LastUseDelaySeconds: seconds(delay), LastUseRoundingSeconds: seconds(rounding)}
	if why := got.Why(m.clock.Now(), m.Pack, m.Address); why != "" {
		return nil, evidence, fmt.Errorf("%w: %s", ErrUnsure, why)
	}
	return got, append(evidence, got.Line()), nil
}

// seconds rounds up: a shorter time than the measured one is never recorded.
func seconds(d time.Duration) int64 { return int64((d + time.Second - 1) / time.Second) }

// reported is how late, and how much too early, the cloud reports a use of the
// key with one kind of call.
func (m *measurement[K]) reported(ctx context.Context, kind string) (late, early time.Duration, err error) {
	m.uses, m.reads = nil, nil
	if err := m.works(ctx, kind); err != nil {
		return 0, 0, err
	}
	for n := 0; n < useRounds; n++ {
		if err := m.round(ctx, kind); err != nil {
			return 0, 0, fmt.Errorf("round %d of %d: %w", n+1, useRounds, err)
		}
	}
	return accuracy(m.uses, m.reads)
}

func (m *measurement[K]) listed(ctx context.Context, active bool) error {
	keys, err := m.cloud.List(ctx, m.Signer)
	if err != nil {
		return err
	}
	return m.holds(keys, active)
}

// use makes one call with the measured key.
func (m *measurement[K]) use(ctx context.Context, kind string) (bool, string, error) {
	m.lastTry = m.clock.Now()
	return m.cloud.Answer(ctx, m.Key, kind)
}

// works waits until the cloud accepts the measured key three times in a row.
// These uses are not counted: nothing reads the cloud's report between them.
func (m *measurement[K]) works(ctx context.Context, kind string) error {
	for n, until := 0, m.clock.Now().Add(answerWait); ; {
		ok, answer, err := m.use(ctx, kind)
		if n++; err != nil || !ok {
			n = 0
		}
		if n == answersOf {
			return nil
		}
		if !m.clock.Now().Before(until) {
			return fmt.Errorf("%w: the cloud does not accept the measured key (%s, %v)", ErrUnsure, answer, err)
		}
		if err := m.clock.Sleep(ctx, tick); err != nil {
			return err
		}
	}
}

// refusedAs is the answer that the cloud gives to the measured key three times in
// a row over five minutes, while it goes on accepting the signing one: without
// that a refusal says nothing about the measured key.
func (m *measurement[K]) refusedAs(ctx context.Context) (string, error) {
	last := "no answer"
	for n, until := 0, m.clock.Now().Add(answerWait); ; {
		ok, answer, err := m.cloud.Answer(ctx, m.Key, "")
		control, _, cerr := m.cloud.Answer(ctx, m.Signer, "")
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

// round uses the measured key for a while and then leaves it alone until the
// cloud's report of it stands still.
func (m *measurement[K]) round(ctx context.Context, kind string) error {
	start, misses := m.clock.Now(), 0
	for m.clock.Now().Before(start.Add(useFor)) {
		at := m.clock.Now()
		ok, _, err := m.use(ctx, kind)
		if err == nil && ok {
			m.uses = append(m.uses, at)
		}
		if err != nil && ctx.Err() != nil {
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
		// stands. One step back is what a cloud that rounds may answer. The rest
		// ends with a reading, never with one that is missing.
		if !used.IsZero() && !last.Before(start.Add(-stepBack)) && now.Sub(moved) >= restFor {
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

// read reads the cloud's report about the measured key. A few readings in a row
// may fail: one that is missing makes the measured delay longer, never shorter.
func (m *measurement[K]) read(ctx context.Context, misses *int) (time.Time, error) {
	keys, err := m.cloud.List(ctx, m.Signer)
	if err != nil {
		if *misses++; *misses > maxMisses || ctx.Err() != nil {
			return time.Time{}, fmt.Errorf("read the last use: %w", err)
		}
		return time.Time{}, nil
	}
	if err := m.holds(keys, true); err != nil {
		return time.Time{}, fmt.Errorf("something else changes the keys of the user: %w", err)
	}
	k := keys[slices.IndexFunc(keys, func(k ListedKey) bool { return k.ID == m.KeyID })]
	used := k.LastUsed
	if used.IsZero() && !k.NoUse { // the list came, the last use did not: nothing was read
		if *misses++; *misses > maxMisses {
			return used, fmt.Errorf("%w: the last use of the measured key could not be read %d times in a row", ErrUnsure, *misses)
		}
		return used, nil
	}
	*misses = 0
	if used.IsZero() {
		return used, nil
	}
	if used.Before(m.began.Add(-stepBack)) {
		return used, fmt.Errorf("%w: the cloud reports a use of the measured key from before this run, so something else uses it", ErrUnsure)
	}
	if used.After(m.lastTry.Add(tick)) {
		return used, fmt.Errorf("%w: the cloud reports a use later than the last one of this run", ErrUnsure)
	}
	if used.Before(m.newest) {
		return used, fmt.Errorf("%w: the cloud's report went back from a later use to an earlier one", ErrUnsure)
	}
	m.newest = used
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

// makes proves that the user makes a key of its own: it makes one and deletes it.
func (m *measurement[K]) makes(ctx context.Context) error {
	id, _, err := m.cloud.Make(ctx, m.Signer)
	if err != nil || id == "" || id == m.SignerID || id == m.KeyID {
		return m.lostKey(ctx, err)
	}
	m.made = id
	if err := m.end(ctx, id); err != nil {
		return err
	}
	m.made = ""
	return nil
}

// lostKey names a key that the cloud may hold although Make failed. It is not
// touched: nothing proves that this run made it.
func (m *measurement[K]) lostKey(ctx context.Context, cause error) error {
	if cause == nil {
		cause = errors.New("the answer names no new key")
	}
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanLimit)
	defer cancel()
	keys, err := m.cloud.List(cctx, m.Signer)
	if err != nil {
		return fmt.Errorf("make a key: %w; whether the cloud holds a new one cannot be read: %v", cause, err)
	}
	if len(keys) > 1 {
		return fmt.Errorf("make a key: %w; the user holds a second key now, which this run cannot prove to be its own and leaves: %s", cause, ends(keys))
	}
	return fmt.Errorf("make a key: %w; the user holds no new key", cause)
}

// end switches a key off and deletes it, signed with the signing key, and reads
// that the user holds only that one then. It ends the measured key and the one
// that this run made, and no other.
func (m *measurement[K]) end(ctx context.Context, id string) error {
	if id == "" || id == m.SignerID || id != m.KeyID && id != m.made {
		return errors.New("the key is not one of this run; it is not ended")
	}
	if err := m.cloud.SwitchOff(ctx, m.Signer, id); err != nil {
		return fmt.Errorf("switch the key whose id ends in %s off: %w", end(id), err)
	}
	if err := m.cloud.Delete(ctx, m.Signer, id); err != nil {
		return fmt.Errorf("delete the key whose id ends in %s: %w", end(id), err)
	}
	return m.alone(ctx)
}

func (m *measurement[K]) alone(ctx context.Context) error {
	keys, err := m.cloud.List(ctx, m.Signer)
	if err != nil {
		return err
	}
	if len(keys) != 1 || keys[0].ID != m.SignerID || !keys[0].Active {
		return fmt.Errorf("%w: the user does not hold the signing key alone: %s", ErrUnsure, ends(keys))
	}
	return nil
}

// restore sets the keys right after a failure, also after the run was stopped,
// and says what became of them.
func (m *measurement[K]) restore(ctx context.Context) (string, error) {
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanLimit)
	defer cancel()
	for n := 1; ; n++ {
		left, err := m.restoreOnce(cctx)
		if err == nil || n == answersOf {
			return left, err
		}
		if serr := m.clock.Sleep(cctx, 10*time.Second); serr != nil {
			return "", err
		}
	}
}

func (m *measurement[K]) restoreOnce(ctx context.Context) (string, error) {
	keys, err := m.cloud.List(ctx, m.Signer)
	if err != nil {
		return "", fmt.Errorf("read the keys of the user: %w", err)
	}
	left := "the measured key does not exist any more"
	for _, k := range keys {
		switch k.ID {
		case m.SignerID:
		case m.made:
			if err := m.end(ctx, k.ID); err != nil {
				return "", err
			}
			left += ", and the key that this run made is deleted"
		case m.KeyID:
			// A list may still show a key as it was before the switch-off.
			if m.switched || !k.Active {
				if err := m.cloud.SwitchOn(ctx, m.Signer, k.ID); err != nil {
					return "", fmt.Errorf("switch the measured key, its id ends in %s, on again: %w", end(k.ID), err)
				}
			}
			left = fmt.Sprintf("the measured key, its id ends in %s, is switched on and stays; delete it once nothing uses it, and make a new one for the next run", end(k.ID))
		}
	}
	return left, nil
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
