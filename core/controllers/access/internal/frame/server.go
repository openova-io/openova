package frame

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/openova-io/openova/core/controllers/access/internal/recording"
)

// Audience is the audience of the token the access controller calls the
// renderer with: a projected token of the controller's account, reviewed by
// the API server.
const Audience = "access-frame"

// ErrUnauthenticated is a token the API server did not authenticate for Audience.
var ErrUnauthenticated = errors.New("the token is not authenticated for the audience " + Audience)

// The named answers of a call that is not let in.
const (
	CodeUnauthenticated = "unauthenticated"
	CodeForbidden       = "forbidden"
	CodeUnavailable     = "unavailable"
)

// TokenReview has the API server review a token for Audience; it gives the
// user name of the token's account.
func TokenReview(c client.Client) func(context.Context, string) (string, error) {
	return func(ctx context.Context, token string) (string, error) {
		tr := &authenticationv1.TokenReview{Spec: authenticationv1.TokenReviewSpec{Token: token, Audiences: []string{Audience}}}
		if err := c.Create(ctx, tr); err != nil {
			return "", err
		}
		if !tr.Status.Authenticated || !slices.Contains(tr.Status.Audiences, Audience) {
			return "", ErrUnauthenticated
		}
		return tr.Status.User.Username, nil
	}
}

// Server answers the access controller alone. It draws one thing at a time:
// a frame, or a step of an index between frames. Frames wait in a bounded
// queue and a frame asked for when it is full is refused as renderer-busy;
// so is an index asked for when its queue is full.
type Server struct {
	Store   recording.Store
	Browser Browser
	// Authenticate gives the user name of a token authenticated for
	// Audience, ErrUnauthenticated when it is not. nil refuses every call.
	Authenticate func(ctx context.Context, token string) (string, error)
	// Caller is the one user name let in:
	// system:serviceaccount:<namespace>:<account>. Empty refuses every call.
	Caller string
	Logf   func(string, ...any)
	// FrameTimeout cuts a render; 0 is 5 s.
	FrameTimeout time.Duration
	// StepTimeout cuts a step of an index; 0 is 1 min.
	StepTimeout time.Duration
	// Queue is the frames and the indexes that may wait; 0 is 4.
	Queue int
	// Every is the bytes between two states; 0 is Every.
	Every int64
	// Now is the clock; nil is time.Now.
	Now func() time.Time

	once    sync.Once
	frames  chan *frameReq
	wake    chan struct{}
	mu      sync.Mutex
	queue   []indexReq
	pending map[indexReq]bool
	// failed holds the indexes failed for good (see permanent) in this
	// process, beside the marker that holds them past a restart. It only
	// grows, by one entry per recording whose sealed bytes fail.
	failed map[indexReq]*Error
}

type frameReq struct {
	ctx                    context.Context
	prefix, digest, stream string
	ms                     int64
	done                   chan frameResult
}

type frameResult struct {
	png []byte
	err error
}

type indexReq struct{ prefix, digest string }

func (s *Server) init() {
	s.once.Do(func() {
		s.frames = make(chan *frameReq, s.queueCap())
		s.wake = make(chan struct{}, 1)
		s.pending = map[indexReq]bool{}
		s.failed = map[indexReq]*Error{}
	})
}

func (s *Server) queueCap() int {
	if s.Queue > 0 {
		return s.Queue
	}
	return 4
}

func (s *Server) frameTimeout() time.Duration {
	if s.FrameTimeout > 0 {
		return s.FrameTimeout
	}
	return 5 * time.Second
}

func (s *Server) stepTimeout() time.Duration {
	if s.StepTimeout > 0 {
		return s.StepTimeout
	}
	return time.Minute
}

func (s *Server) every() int64 {
	if s.Every > 0 {
		return s.Every
	}
	return Every
}

func (s *Server) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Server) logf(format string, a ...any) {
	if s.Logf != nil {
		s.Logf(format, a...)
	}
}

// Run draws until ctx is done: every waiting frame first, then one step of
// the index being built.
func (s *Server) Run(ctx context.Context) {
	s.init()
	var job *indexJob
	var cur indexReq
	end := func(err error) {
		var fe *Error
		switch {
		case err != nil && permanent(err):
			fe = errorOf(err)
			s.logf("the index of %s%s failed for good and is not built again: %v", cur.prefix, cur.digest, err)
			// A manifest that does not verify fails newIndexJob, which
			// leaves no job: every index request answers that failure
			// itself before it queues anything, so it needs no marker.
			if job != nil {
				sctx, cancel := context.WithTimeout(ctx, s.stepTimeout())
				if werr := writeFailed(sctx, s.Store, cur.prefix, cur.digest, job.retain, fe); werr != nil {
					s.logf("the failure marker of %s%s was not put, the failure is held until the renderer restarts: %v", cur.prefix, cur.digest, werr)
				}
				cancel()
			}
		case err != nil:
			s.logf("the index of %s%s was not completed, it starts again at the next request: %v", cur.prefix, cur.digest, err)
		}
		if job != nil {
			job.close()
		}
		job = nil
		s.mu.Lock()
		if fe != nil {
			s.failed[cur] = fe
		}
		delete(s.pending, cur)
		s.mu.Unlock()
	}
	for {
		select {
		case <-ctx.Done():
			if job != nil {
				job.close()
			}
			return
		case f := <-s.frames:
			s.serveFrame(f)
			continue
		default:
		}
		if job == nil {
			if req, ok := s.pop(); ok {
				cur = req
				sctx, cancel := context.WithTimeout(ctx, s.stepTimeout())
				j, err := newIndexJob(sctx, s.Store, s.Browser, req.prefix, req.digest, s.every(), s.now())
				cancel()
				if err != nil || j == nil {
					end(err)
					continue
				}
				job = j
			}
		}
		if job != nil {
			sctx, cancel := context.WithTimeout(ctx, s.stepTimeout())
			done, err := job.step(sctx)
			cancel()
			if err != nil || done {
				end(err)
			}
			continue
		}
		select {
		case <-ctx.Done():
			return
		case f := <-s.frames:
			s.serveFrame(f)
		case <-s.wake:
		}
	}
}

func (s *Server) pop() (indexReq, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.queue) == 0 {
		return indexReq{}, false
	}
	req := s.queue[0]
	s.queue = s.queue[1:]
	return req, true
}

// serveFrame draws one frame within what is left of the request's
// FrameTimeout, which counts from the request's arrival.
func (s *Server) serveFrame(f *frameReq) {
	if f.ctx.Err() != nil { // the caller has gone, or its time is spent
		return
	}
	png, err := Frame(f.ctx, s.Store, s.Browser, f.prefix, f.digest, f.stream, f.ms, s.now())
	var e *Error
	if errors.As(err, &e) && e.Code == CodeIndexing {
		// No index: the recording's may have failed for good.
		if fe, rerr := s.recall(f.ctx, indexReq{prefix: f.prefix, digest: f.digest}); rerr != nil {
			err = rerr
		} else if fe != nil {
			err = fe
		}
	}
	if err != nil && f.ctx.Err() != nil {
		err = context.DeadlineExceeded
	}
	f.done <- frameResult{png: png, err: err}
}

// recall gives the failure of an index failed for good, held in the process
// or by its marker, nil when the index has not failed so.
func (s *Server) recall(ctx context.Context, req indexReq) (*Error, error) {
	s.mu.Lock()
	fe := s.failed[req]
	s.mu.Unlock()
	if fe != nil {
		return fe, nil
	}
	fe, err := readFailed(ctx, s.Store, req.prefix, req.digest)
	if err != nil || fe == nil {
		return nil, err
	}
	s.mu.Lock()
	s.failed[req] = fe
	s.mu.Unlock()
	return fe, nil
}

// Handler serves /healthz, POST /v1/index and POST /v1/frame.
func (s *Server) Handler() http.Handler {
	s.init()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok\n") })
	mux.HandleFunc("POST /v1/index", s.index)
	mux.HandleFunc("POST /v1/frame", s.frame)
	return mux
}

type indexArgs struct {
	Prefix string `json:"prefix"`
	Digest string `json:"digest"`
}

type frameArgs struct {
	Prefix   string `json:"prefix"`
	Digest   string `json:"digest"`
	Stream   string `json:"stream"`
	OffsetMs int64  `json:"offsetMs"`
}

// index answers complete (200) when the index is there, indexing (202) when
// it is queued or being built, and renderer-busy when the queue is full. An
// index failed for good answers its failure, and is neither queued nor built.
func (s *Server) index(w http.ResponseWriter, r *http.Request) {
	var q indexArgs
	if !s.authorize(w, r) || !s.decode(w, r, &q) {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), s.frameTimeout())
	defer cancel()
	_, retain, err := manifest(ctx, s.Store, q.Prefix, q.Digest)
	if err != nil {
		s.fail(w, err)
		return
	}
	idx, err := readIndex(ctx, s.Store, q.Prefix, q.Digest)
	if err != nil {
		s.fail(w, err)
		return
	}
	if idx != nil {
		writeJSON(w, http.StatusOK, map[string]string{"state": "complete"})
		return
	}
	if !retain.After(s.now()) {
		s.fail(w, named(CodeExpired, http.StatusGone, "the recording's retention has ended"))
		return
	}
	// recall holds a failure read from the marker in s.failed, so the one
	// check under the lock answers it, and a failure since the recall too.
	req := indexReq{prefix: q.Prefix, digest: q.Digest}
	if _, err := s.recall(ctx, req); err != nil {
		s.fail(w, err)
		return
	}
	s.mu.Lock()
	switch fe := s.failed[req]; {
	case fe != nil:
		s.mu.Unlock()
		s.fail(w, fe)
		return
	case s.pending[req]:
	case len(s.queue) >= s.queueCap():
		s.mu.Unlock()
		s.fail(w, named(CodeBusy, http.StatusServiceUnavailable, "the renderer has %d indexes waiting; ask again later", len(s.queue)))
		return
	default:
		s.queue, s.pending[req] = append(s.queue, req), true
	}
	s.mu.Unlock()
	select {
	case s.wake <- struct{}{}:
	default:
	}
	writeJSON(w, http.StatusAccepted, map[string]string{"state": "indexing"})
}

// frame answers one PNG, or a named error.
func (s *Server) frame(w http.ResponseWriter, r *http.Request) {
	// The limit counts from the arrival: the token's review, the body's read
	// and a frame waiting behind a step of an index are all within the same
	// 5 s as one drawn at once.
	caller := r.Context()
	ctx, cancel := context.WithTimeout(caller, s.frameTimeout())
	defer cancel()
	r = r.WithContext(ctx)
	var q frameArgs
	if !s.authorize(w, r) || !s.decode(w, r, &q) {
		return
	}
	f := &frameReq{ctx: ctx, prefix: q.Prefix, digest: q.Digest, stream: q.Stream, ms: q.OffsetMs, done: make(chan frameResult, 1)}
	select {
	case s.frames <- f:
	default:
		s.fail(w, named(CodeBusy, http.StatusServiceUnavailable, "the renderer has %d frames waiting; ask again", s.queueCap()))
		return
	}
	select {
	case res := <-f.done:
		if res.err != nil {
			s.fail(w, res.err)
			return
		}
		w.Header().Set("Content-Type", "image/png")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(res.png)
	case <-ctx.Done():
		if caller.Err() == nil {
			s.fail(w, context.DeadlineExceeded)
		}
	}
}

// authorize lets in the one caller: its token reviewed for Audience.
func (s *Server) authorize(w http.ResponseWriter, r *http.Request) bool {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if token = strings.TrimSpace(token); !ok || token == "" {
		w.Header().Set("WWW-Authenticate", `Bearer realm="`+Audience+`"`)
		s.fail(w, named(CodeUnauthenticated, http.StatusUnauthorized, "the renderer needs the bearer token of the access controller"))
		return false
	}
	if s.Authenticate == nil || s.Caller == "" {
		s.fail(w, named(CodeUnavailable, http.StatusServiceUnavailable, "the renderer has no caller configured"))
		return false
	}
	user, err := s.Authenticate(r.Context(), token)
	switch {
	case errors.Is(err, ErrUnauthenticated):
		w.Header().Set("WWW-Authenticate", `Bearer realm="`+Audience+`", error="invalid_token"`)
		s.fail(w, named(CodeUnauthenticated, http.StatusUnauthorized, "the token is not a token of the audience %s", Audience))
	case err != nil && errors.Is(r.Context().Err(), context.DeadlineExceeded):
		s.fail(w, context.DeadlineExceeded) // the frame's time was spent on the review
	case err != nil:
		s.logf("a token could not be reviewed: %v", err)
		s.fail(w, named(CodeUnavailable, http.StatusServiceUnavailable, "the token could not be reviewed"))
	case user != s.Caller:
		s.fail(w, named(CodeForbidden, http.StatusForbidden, "only the access controller's account calls the renderer"))
	default:
		return true
	}
	return false
}

// decode reads one JSON object of known fields, at most 4 KiB.
func (s *Server) decode(w http.ResponseWriter, r *http.Request, v any) bool {
	b, err := io.ReadAll(io.LimitReader(r.Body, 4<<10+1))
	if err == nil && len(b) > 4<<10 {
		err = errors.New("the body is over 4 KiB")
	}
	if err == nil {
		dec := json.NewDecoder(bytes.NewReader(b))
		dec.DisallowUnknownFields()
		if err = dec.Decode(v); err == nil && dec.More() {
			err = errors.New("the body holds more than one object")
		}
	}
	if err != nil {
		s.fail(w, named(CodeInvalid, http.StatusBadRequest, "the body is not the call's arguments: %v", err))
		return false
	}
	return true
}

// fail answers a named error; one not named is logged and answered as
// render-failed without its detail.
func (s *Server) fail(w http.ResponseWriter, err error) {
	e := errorOf(err)
	if e.Code == CodeFailed {
		s.logf("a render failed: %v", err)
	}
	writeJSON(w, e.Status, map[string]string{"error": e.Code, "message": e.Message})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
