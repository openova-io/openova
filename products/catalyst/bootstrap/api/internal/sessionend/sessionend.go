// Package sessionend ends the requests of a session when the key that signs
// the sessions is replaced.
//
// The session is checked once, when a request arrives. A shell, a log stream
// or an event stream then stays open for as long as its reader wants, so the
// check alone would leave it open after the key it was checked with is gone.
// Serve gives each request a context that ends with that key: the handlers
// follow the context they already have, and none of them needs a check of its
// own.
//
// What the user sees: an event stream ends with one last event, session-ended,
// and a WebSocket with the close code 1008; both name the reason. Signing in
// again opens them again.
package sessionend

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/gorilla/websocket"
)

// ErrKeyRenewed is the cause of the context of a request whose session was
// signed with a key that has been replaced.
var ErrKeyRenewed = errors.New("the console's key was renewed: sign in again")

// Event is the name of the last event of a stream that Serve ended.
const Event = "session-ended"

// lastWrite bounds the writes of an ended request: a reader that takes no
// data cannot hold its connection open.
const lastWrite = 5 * time.Second

// Serve serves the request with a context that ends with key, the context of
// the signing key the session was checked with
// (handoverjwt.Signer.InUse). It returns when next does.
func Serve(next http.Handler, w http.ResponseWriter, r *http.Request, key context.Context) {
	if key == nil {
		next.ServeHTTP(w, r)
		return
	}
	ctx, cancel := context.WithCancelCause(r.Context())
	defer cancel(nil)
	rc := http.NewResponseController(w)
	ended := make(chan struct{})
	stop := context.AfterFunc(key, func() {
		defer close(ended)
		cancel(ErrKeyRenewed)
		_ = rc.SetWriteDeadline(time.Now().Add(lastWrite)) // not every writer has one
	})
	defer func() {
		if stop() {
			return // the key is still in use
		}
		<-ended
		p := recover()
		stream := strings.HasPrefix(w.Header().Get("Content-Type"), "text/event-stream")
		// A proxied stream (internal/opsproxy) reports its end by this panic.
		if aborted := p == http.ErrAbortHandler; p != nil && (!aborted || !stream) { //nolint:errorlint // the value net/http compares with
			panic(p)
		}
		if stream {
			_, _ = w.Write([]byte("\n\nevent: " + Event + "\ndata: {\"reason\":\"" + ErrKeyRenewed.Error() + "\"}\n\n"))
			_ = rc.Flush()
		}
		_ = rc.SetWriteDeadline(time.Time{}) // the connection may carry another request
	}()
	next.ServeHTTP(w, r.WithContext(ctx))
}

// CloseFrame is the close message of a WebSocket: code and reason, or, when
// ctx ended with the key of its session, the code 1008 and that reason.
func CloseFrame(ctx context.Context, code int, reason string) []byte {
	if errors.Is(context.Cause(ctx), ErrKeyRenewed) {
		code, reason = websocket.ClosePolicyViolation, ErrKeyRenewed.Error()
	}
	return websocket.FormatCloseMessage(code, reason)
}
