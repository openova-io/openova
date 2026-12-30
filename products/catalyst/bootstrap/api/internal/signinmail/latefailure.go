package signinmail

import (
	"encoding/json"
	"net/http"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
)

// lateFailures remembers the requests whose mail failed after Deliver had
// answered. Like the codes themselves it lives in this process.
var lateFailures = failures{until: map[string]time.Time{}, now: time.Now}

// failures holds request ids only, no address and no code, each until its code
// would have expired.
type failures struct {
	mu    sync.Mutex
	until map[string]time.Time
	now   func() time.Time // a test moves the clock
}

// add remembers one failure and forgets the expired ones.
func (f *failures) add(requestID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	now := f.now()
	for id, until := range f.until {
		if !now.Before(until) {
			delete(f.until, id)
		}
	}
	f.until[requestID] = now.Add(CodeTTL)
}

func (f *failures) has(requestID string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	until, ok := f.until[requestID]
	return ok && f.now().Before(until)
}

// HandleLateFailure answers GET /api/v1/auth/pin/issue/{requestId}: whether the
// mail of this request failed after the page was answered. The page has no
// session yet, so the random request id is what it asks with. An id nobody
// knows gets the same answer as a mail on its way: the route tells nothing
// about an address, a code or a request of somebody else.
func HandleLateFailure(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	// A failed write means the page is gone: there is nobody left to tell.
	_ = json.NewEncoder(w).Encode(map[string]bool{"failed": lateFailures.has(chi.URLParam(r, "requestId"))})
}
