package handlers

import (
	"context"
	"fmt"
	"strconv"
)

// codeVerdict is what the store answers to one attempt to sign in with a code.
type codeVerdict int64

const (
	codeNone      codeVerdict = iota // no code waits for this address
	codeAccepted                     // the right code; it is used up now
	codeWrong                        // a wrong code; the right one still waits
	codeExhausted                    // the last wrong attempt; the code is gone
)

// useCodeScript reads the code, compares it and uses it up, or counts the wrong
// attempt. The store runs a script as one step, so of any number of requests
// that bring the right code at the same moment one is accepted, and no wrong
// one escapes the count. It answers {verdict, wrong attempts so far}; 0 wrong
// attempts beside codeWrong means that this one could not be counted.
//
// KEYS: the code, its wrong attempts. ARGV: the code presented, the attempts
// allowed, the life of the count in seconds.
const useCodeScript = `
local code = redis.call('GET', KEYS[1])
if not code then return {0, 0} end
if code == ARGV[1] then
  redis.call('DEL', KEYS[1], KEYS[2])
  return {1, 0}
end
local attempts = redis.pcall('INCR', KEYS[2])
if type(attempts) ~= 'number' then return {2, 0} end
if attempts == 1 then redis.call('EXPIRE', KEYS[2], ARGV[3]) end
if attempts >= tonumber(ARGV[2]) then
  redis.call('DEL', KEYS[1], KEYS[2])
  return {3, attempts}
end
return {2, attempts}
`

// useCode presents code for email. The second value is the number of wrong
// attempts so far.
func (h *Handler) useCode(ctx context.Context, email, code string) (codeVerdict, int64, error) {
	key := "magic:" + email
	out, err := h.Valkey.Do(ctx, h.Valkey.B().Eval().Script(useCodeScript).Numkeys(2).
		Key(key, key+":attempts").
		Arg(code, strconv.Itoa(magicMaxAttempts), strconv.Itoa(magicCodeExpiresInSec())).
		Build()).AsIntSlice()
	if err != nil {
		return codeNone, 0, err
	}
	if len(out) != 2 {
		return codeNone, 0, fmt.Errorf("valkey: %d values instead of 2", len(out))
	}
	return codeVerdict(out[0]), out[1], nil
}
