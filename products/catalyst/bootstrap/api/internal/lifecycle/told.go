package lifecycle

import (
	"regexp"
	"sync"
)

// Told remembers, in memory, what the last two passes of a standing loop told.
// A deployment's record keeps its newest events only, and a standing loop runs
// without an end: the same lines from every pass would push the installation's
// own history out. The zero value is ready for use.
type Told struct {
	mu        sync.Mutex // a pass tells from several goroutines
	quiet     bool
	prev, cur map[string]struct{}
}

// NextPass begins a pass; a quiet one repeats nothing the pass before told.
func (t *Told) NextPass(quiet bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.quiet, t.prev, t.cur = quiet, t.cur, map[string]struct{}{}
}

// dialSource is the local port of a failed dial, another one each time.
var dialSource = regexp.MustCompile(`:\d+->`)

// Repeats notes a line of the current pass and says whether it is to be left out.
func (t *Told) Repeats(level, msg string) bool {
	key := level + " " + dialSource.ReplaceAllString(msg, "->")
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.cur == nil {
		return false // told outside a loop
	}
	t.cur[key] = struct{}{}
	_, before := t.prev[key]
	return t.quiet && before
}
