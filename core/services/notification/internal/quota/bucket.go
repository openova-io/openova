package quota

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"sync"
	"time"

	"github.com/valkey-io/valkey-go"
)

const (
	// evalTimeout is how long one notice waits for Valkey before the replica
	// decides alone.
	evalTimeout = 250 * time.Millisecond
	// reconnectEvery is the pause between two attempts to reach Valkey.
	reconnectEvery = 5 * time.Second
	// keyPrefix starts every key. The part in braces keeps all of them in one
	// slot, because one script takes from two buckets.
	keyPrefix = "{notification-quota}:"
	// maxLocal is the number of local buckets from which full ones are removed.
	maxLocal = 1024
)

// takeScript takes one token from every bucket of KEYS, or from none. A
// bucket is one number: the time in milliseconds at which it is full again.
// ARGV holds burst and milliseconds per token for each key. The time is the
// server's, so that all replicas share it. It answers {1, 0} or {0, wait}.
const takeScript = `
local t = redis.call('TIME')
local now = tonumber(t[1]) * 1000 + math.floor(tonumber(t[2]) / 1000)
local wait, full = 0, {}
for i, key in ipairs(KEYS) do
  local burst, every = tonumber(ARGV[2 * i - 1]), tonumber(ARGV[2 * i])
  local at = tonumber(redis.call('GET', key) or now)
  at = math.min(math.max(at, now), now + burst * every)
  full[i] = at + every
  wait = math.max(wait, full[i] - now - burst * every)
end
if wait > 0 then return {0, wait} end
for i, key in ipairs(KEYS) do
  redis.call('SET', key, string.format('%.0f', full[i]), 'PX', full[i] - now)
end
return {1, 0}
`

// Take asks Valkey. When Valkey does not answer, this replica decides with a
// small bucket of its own: the service stays up and the limit is approximate.
func (b *Buckets) Take(ctx context.Context, a Ask) (Decision, error) {
	class, rate := ClassNotice, b.limits.Notices
	if a.Credential {
		class, rate = ClassCredential, b.limits.Credentials
	}
	if a.Allowance != "" {
		class += "-" + a.Allowance
	}
	keys := []string{keyPrefix + class + ":" + a.Channel + ":" + a.CallerID}
	rates := []Rate{rate}
	if len(a.RecipientHash) > 0 {
		keys = append(keys, keyPrefix+"recipient:"+hex.EncodeToString(a.RecipientHash))
		rates = append(rates, b.limits.Recipient)
	}
	args := make([]string, 0, 2*len(rates))
	for _, r := range append(rates, b.limits.Local) {
		if r.Burst < 1 || r.Every < time.Millisecond {
			return Decision{}, errors.New("quota: a limit is not set")
		}
	}
	for _, r := range rates {
		args = append(args, strconv.Itoa(r.Burst), strconv.FormatInt(r.Every.Milliseconds(), 10))
	}

	evalCtx, cancel := context.WithTimeout(ctx, evalTimeout)
	defer cancel()
	out, err := b.store.Eval(evalCtx, takeScript, keys, args)
	if err == nil && len(out) != 2 {
		err = fmt.Errorf("quota: %d numbers from the script, not 2", len(out))
	}
	if ctx.Err() != nil {
		return Decision{}, ctx.Err() // the caller left; it says nothing about Valkey
	}
	b.local.report(ctx, err)
	if err != nil {
		return b.local.take(class+":"+a.CallerID, b.limits.Local, b.clock.Now()), nil
	}
	return Decision{Allowed: out[0] == 1, RetryAfter: time.Duration(out[1]) * time.Millisecond}, nil
}

// useScript answers in how many milliseconds the bucket is full again.
const useScript = `
local t = redis.call('TIME')
local now = tonumber(t[1]) * 1000 + math.floor(tonumber(t[2]) / 1000)
local full = tonumber(redis.call('GET', KEYS[1]) or now)
return {math.max(full - now, 0)}`

// Use reads the bucket that Take uses, also the one of this replica alone while
// Valkey does not answer.
func (b *Buckets) Use(ctx context.Context, callerID, channel string, credential bool) (Use, error) {
	class, rate := ClassNotice, b.limits.Notices
	if credential {
		class, rate = ClassCredential, b.limits.Credentials
	}
	if rate.Burst < 1 || rate.Every < time.Millisecond || b.limits.Local.Burst < 1 || b.limits.Local.Every < time.Millisecond {
		return Use{}, errors.New("quota: a limit is not set")
	}
	evalCtx, cancel := context.WithTimeout(ctx, evalTimeout)
	defer cancel()
	out, err := b.store.Eval(evalCtx, useScript, []string{keyPrefix + class + ":" + channel + ":" + callerID}, nil)
	if err == nil && len(out) != 1 {
		err = fmt.Errorf("quota: %d numbers from the script, not 1", len(out))
	}
	if ctx.Err() != nil {
		return Use{}, ctx.Err()
	}
	b.local.report(ctx, err)
	if err != nil {
		now := b.clock.Now()
		b.local.mu.Lock()
		defer b.local.mu.Unlock()
		return used(b.limits.Local, b.local.full[class+":"+callerID].Sub(now)), nil
	}
	return used(rate, time.Duration(out[0])*time.Millisecond), nil
}

// used counts the tokens that a bucket misses when it is full again after rest.
func used(r Rate, rest time.Duration) Use {
	missing := (max(rest, 0) + r.Every - 1) / r.Every
	return Use{Rate: r, Remaining: max(r.Burst-int(missing), 0)}
}

// local holds the buckets of one replica for the time without Valkey.
type local struct {
	mu   sync.Mutex
	full map[string]time.Time // when each bucket is full again
	down bool
}

// report logs the change between shared and local limits, not every notice.
func (l *local) report(ctx context.Context, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if down := err != nil; down != l.down {
		l.down = down
		if down {
			slog.WarnContext(ctx, "valkey does not answer; each replica limits alone", "error", err)
		} else {
			slog.InfoContext(ctx, "valkey answers again; limits are shared")
		}
	}
}

func (l *local) take(key string, r Rate, now time.Time) Decision {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.full) >= maxLocal {
		for k, at := range l.full {
			if !at.After(now) {
				delete(l.full, k)
			}
		}
	}
	at := l.full[key]
	if at.Before(now) {
		at = now
	}
	at = at.Add(r.Every)
	if wait := at.Sub(now) - time.Duration(r.Burst)*r.Every; wait > 0 {
		return Decision{RetryAfter: wait}
	}
	if l.full == nil {
		l.full = map[string]time.Time{}
	}
	l.full[key] = at
	return Decision{Allowed: true}
}

// Valkey is the Script over the platform's client. It connects in the
// background, so that the service starts, and stays up, without Valkey.
type Valkey struct {
	connect func() (valkey.Client, error)

	mu      sync.Mutex
	client  valkey.Client
	lastErr error
	next    time.Time // no attempt before this time
	dialing bool
	closed  bool
}

var _ Script = (*Valkey)(nil)

// NewValkey returns the adapter and starts the first attempt. connect is
// db.ConnectValkey or db.ConnectValkeyWithAuth with its arguments.
func NewValkey(connect func() (valkey.Client, error)) *Valkey {
	v := &Valkey{connect: connect, lastErr: errors.New("valkey: not connected yet")}
	_, _ = v.get()
	return v
}

// Eval runs the script, or fails at once while there is no connection.
func (v *Valkey) Eval(ctx context.Context, script string, keys, args []string) ([]int64, error) {
	client, err := v.get()
	if err != nil {
		return nil, err
	}
	return client.Do(ctx, client.B().Eval().Script(script).Numkeys(int64(len(keys))).Key(keys...).Arg(args...).Build()).AsIntSlice()
}

// Close ends the connection.
func (v *Valkey) Close() {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.closed = true
	if v.client != nil {
		v.client.Close()
	}
}

func (v *Valkey) get() (valkey.Client, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.client != nil {
		return v.client, nil
	}
	if !v.dialing && !v.closed && !time.Now().Before(v.next) {
		v.dialing = true
		go v.dial()
	}
	return nil, v.lastErr
}

func (v *Valkey) dial() {
	client, err := v.connect()
	v.mu.Lock()
	defer v.mu.Unlock()
	v.dialing, v.next = false, time.Now().Add(reconnectEvery)
	switch {
	case err != nil:
		v.lastErr = fmt.Errorf("valkey: %w", err)
	case v.closed:
		client.Close()
	default:
		v.client = client
	}
}
