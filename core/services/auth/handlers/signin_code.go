package handlers

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/valkey-io/valkey-go"
)

// codeVerdict is what the store answers to one attempt to sign in with a code.
type codeVerdict int64

const (
	codeNone      codeVerdict = iota // no code waits for this address
	codeAccepted                     // the right code; it is used up now
	codeWrong                        // a wrong code; the right one still waits
	codeExhausted                    // the last wrong attempt; the code is gone
)

// codeKey and attemptsKey name the code of an address and the count of its
// wrong attempts. The first word differs, so no address, whatever it holds,
// turns the key of a code into the key of a count.
func codeKey(email string) string     { return "magic:" + email }
func attemptsKey(email string) string { return "magic-attempts:" + email }

// putCodeScript lays a code and its count, at zero, in one step and with one
// life. The count goes first: a write that is refused half way leaves a count
// without a code, never a new code without a count of its own.
//
// KEYS: the code, its count. ARGV: the code, the life of both in milliseconds.
const putCodeScript = `
redis.call('SET', KEYS[2], '0', 'PX', ARGV[2])
redis.call('SET', KEYS[1], ARGV[1], 'PX', ARGV[2])
return 1
`

// useCodeScript reads the code, compares it and uses it up, or counts the wrong
// attempt. The store runs a script as one step, so of any number of requests
// that bring the right code at the same moment one is accepted, and no wrong
// one escapes the count. It answers {verdict, wrong attempts so far}.
//
// It adds to a count that is there and never begins one: the count keeps the
// life it was laid with and ends with its code. A code whose count is missing
// or is no number cannot be counted, so it is taken away: no code waits.
//
// KEYS: the code, its count. ARGV: the code presented, the attempts allowed.
const useCodeScript = `
local code = redis.call('GET', KEYS[1])
if not code then return {0, 0} end
if not string.match(redis.call('GET', KEYS[2]) or '', '^%d+$') then
  redis.call('DEL', KEYS[1], KEYS[2])
  return {0, 0}
end
if code == ARGV[1] then
  redis.call('DEL', KEYS[1], KEYS[2])
  return {1, 0}
end
local attempts = redis.call('INCR', KEYS[2])
if attempts >= tonumber(ARGV[2]) then
  redis.call('DEL', KEYS[1], KEYS[2])
  return {3, attempts}
end
return {2, attempts}
`

// countCallerScript counts one request of a caller and gives the count its end
// in the same step, also to a count that was left without one. It answers
// {requests so far, milliseconds until the count ends}.
//
// KEYS: the count. ARGV: its life in milliseconds.
const countCallerScript = `
local n = redis.call('INCR', KEYS[1])
if redis.call('PTTL', KEYS[1]) < 0 then redis.call('PEXPIRE', KEYS[1], ARGV[1]) end
return {n, redis.call('PTTL', KEYS[1])}
`

func millis(d time.Duration) string { return strconv.FormatInt(d.Milliseconds(), 10) }

// putCode makes code the one that waits for email. An earlier code and its
// count are gone with the same step.
func putCode(ctx context.Context, c valkey.Client, email, code string, life time.Duration) error {
	return c.Do(ctx, c.B().Eval().Script(putCodeScript).Numkeys(2).
		Key(codeKey(email), attemptsKey(email)).
		Arg(code, millis(life)).Build()).Error()
}

// useCode presents code for email. The second value is the number of wrong
// attempts so far.
func useCode(ctx context.Context, c valkey.Client, email, code string) (codeVerdict, int64, error) {
	verdict, attempts, err := twoNumbers(c.Do(ctx, c.B().Eval().Script(useCodeScript).Numkeys(2).
		Key(codeKey(email), attemptsKey(email)).
		Arg(code, strconv.Itoa(magicMaxAttempts)).Build()))
	return codeVerdict(verdict), attempts, err
}

// countCaller counts one request under key and returns how many there were in
// the running window and how long that window still lasts.
func countCaller(ctx context.Context, c valkey.Client, key string, window time.Duration) (int64, time.Duration, error) {
	n, left, err := twoNumbers(c.Do(ctx, c.B().Eval().Script(countCallerScript).Numkeys(1).
		Key(key).Arg(millis(window)).Build()))
	return n, time.Duration(left) * time.Millisecond, err
}

func twoNumbers(r valkey.ValkeyResult) (int64, int64, error) {
	out, err := r.AsIntSlice()
	if err != nil {
		return 0, 0, err
	}
	if len(out) != 2 {
		return 0, 0, fmt.Errorf("valkey: %d values instead of 2", len(out))
	}
	return out[0], out[1], nil
}
