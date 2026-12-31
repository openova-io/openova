package broker

// This file is the ingest of a recording on port 8081 (ACC-111): a session
// pod's agent puts each chunk of each stream, in order, and the controller,
// the only holder of the key that writes a recording, stores it locked and
// chained to the one before it. The pod never holds a storage credential.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"sync"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/event"

	accessv1 "github.com/openova-io/openova/core/controllers/access/api/v1alpha1"
	"github.com/openova-io/openova/core/controllers/access/internal/recording"
	"github.com/openova-io/openova/core/controllers/access/internal/review"
)

// The largest chunk the ingest takes, the header of its SHA-256, and the one
// of the recorder's chain value before the chunk.
const (
	MaxChunk     = 4 << 20
	HeaderDigest = "X-Chunk-SHA256"
	HeaderPrev   = "X-Chunk-Prev"
)

// Ingest keeps, for each session, what each of its streams stored last
// (read back from the store after a restart) and since when its chunks fail
// to be stored, and wakes the session reconciler at most once per Every so it
// writes the progress into the status.
type Ingest struct {
	Store recording.Store
	Wake  chan<- event.GenericEvent
	Every time.Duration
	Now   func() time.Time
	// Review reads what a reviewed session types and what its terminal
	// prints (ACC-202); nil reviews nothing.
	Review *review.Matcher

	mu      sync.Mutex
	m       map[types.UID]*recState
	watches map[types.UID]map[*watch]struct{}
}

type recState struct {
	session      *accessv1.AccessSession // name and namespace, for a wake-up
	closed       bool
	drained      bool // closed, and every chunk taken before is stored
	failingSince time.Time
	woke         time.Time
	timer        *time.Timer
	streams      map[string]*streamState
}

// streamState is what a stream stored last. Its lock is held while one chunk
// of the stream is checked and stored, so the chunks of a stream are stored
// one at a time and in order.
type streamState struct {
	mu          sync.Mutex
	loaded      bool
	seq         int
	prev, chain [32]byte
	bytes       int64
}

// Progress is a session's recording as the ingest stored it.
type Progress struct {
	Streams      []accessv1.RecordingStream
	FailingSince time.Time
}

func (x *Ingest) now() time.Time {
	if x.Now != nil {
		return x.Now()
	}
	return time.Now()
}

// state gives the stream's state.
func (x *Ingest) state(s *accessv1.AccessSession, stream string) *streamState {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.m == nil {
		x.m = map[types.UID]*recState{}
	}
	r := x.m[s.UID]
	if r == nil {
		r = &recState{session: &accessv1.AccessSession{ObjectMeta: metav1.ObjectMeta{Namespace: s.Namespace, Name: s.Name, UID: s.UID}},
			streams: map[string]*streamState{}}
		x.m[s.UID] = r
	}
	if r.streams[stream] == nil {
		r.streams[stream] = &streamState{}
	}
	return r.streams[stream]
}

func (x *Ingest) isClosed(uid types.UID) bool {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.m[uid] != nil && x.m[uid].closed
}

// stored records the outcome of a put: a failure starts the failing time
// unless it runs already, a success ends it. Either wakes the reconciler, a
// failure at once, progress at most once per Every.
func (x *Ingest) stored(uid types.UID, err error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	r, now := x.m[uid], x.now()
	if r == nil {
		return // forgotten: the session is final
	}
	if failing := err != nil; failing == r.failingSince.IsZero() {
		r.failingSince = time.Time{}
		if failing {
			r.failingSince = now
		}
		if r.timer != nil {
			r.timer.Stop()
		}
		x.send(r, now)
		return
	}
	if r.timer != nil {
		return // a wake-up is due already
	}
	if wait := r.woke.Add(x.Every).Sub(now); wait > 0 {
		r.timer = time.AfterFunc(wait, func() { x.wake(uid) })
		return
	}
	x.send(r, now)
}

func (x *Ingest) wake(uid types.UID) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if r := x.m[uid]; r != nil {
		x.send(r, x.now())
	}
}

// send wakes the reconciler; a full queue drops the wake-up, and the
// reconciler reads the progress at its next pass all the same.
func (x *Ingest) send(r *recState, now time.Time) {
	r.woke, r.timer = now, nil
	if r.session == nil {
		return // closed before any chunk came: nothing to report
	}
	select {
	case x.Wake <- event.GenericEvent{Object: r.session}:
	default:
	}
}

// Get gives the progress of a session's recording, its streams by name.
func (x *Ingest) Get(uid types.UID) Progress {
	x.mu.Lock()
	r := x.m[uid]
	if r == nil {
		x.mu.Unlock()
		return Progress{}
	}
	p, streams := Progress{FailingSince: r.failingSince}, map[string]*streamState{}
	for name, st := range r.streams {
		streams[name] = st
	}
	x.mu.Unlock()
	for name, st := range streams {
		st.mu.Lock()
		if st.loaded && st.seq > 0 {
			p.Streams = append(p.Streams, accessv1.RecordingStream{Name: name, Chunks: int64(st.seq), Bytes: st.bytes, Chain: hex.EncodeToString(st.chain[:])})
		}
		st.mu.Unlock()
	}
	sort.Slice(p.Streams, func(i, j int) bool { return p.Streams[i].Name < p.Streams[j].Name })
	return p
}

// Close takes no more chunks of the session and returns once the chunks
// being stored are stored, so the seal that follows lists every chunk: a put
// reads the closed mark only once it holds its stream's lock, and Close takes
// each stream's lock after it sets the mark.
func (x *Ingest) Close(uid types.UID) {
	x.mu.Lock()
	if x.m == nil {
		x.m = map[types.UID]*recState{}
	}
	if x.m[uid] == nil {
		x.m[uid] = &recState{streams: map[string]*streamState{}}
	}
	r := x.m[uid]
	r.closed = true
	streams := make([]*streamState, 0, len(r.streams))
	for _, st := range r.streams {
		streams = append(streams, st)
	}
	x.mu.Unlock()
	for _, st := range streams { // the lock waits for the put that holds it
		st.mu.Lock()
		st.mu.Unlock() //nolint:staticcheck // the lock is taken only to wait
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	r.drained = true
	x.end(uid)
}

// Forget drops what is kept of a session that is final, and ends the watches
// of its streams.
func (x *Ingest) Forget(uid types.UID) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if r := x.m[uid]; r != nil && r.timer != nil {
		r.timer.Stop()
	}
	delete(x.m, uid)
	x.end(uid)
	if x.Review != nil {
		x.Review.Forget(uid)
	}
}

// BeginReview starts the review of a session of a reviewed target of the
// kind; a finding's offset counts from when the session went active.
func (x *Ingest) BeginReview(s *accessv1.AccessSession, kind string) {
	if x.Review == nil {
		return
	}
	start := x.now()
	if s.Status.StartedAt != nil {
		start = s.Status.StartedAt.Time
	}
	x.Review.Begin(s.UID, review.Session{Namespace: s.Namespace, Name: s.Name, Kind: kind, Start: start, Keys: s.Spec.Controls.Keystrokes})
}

// EndReview drops the review of a session whose target is switched to review
// mode off: what it types and prints from then on is not read, and a finding
// not recorded yet is not recorded.
func (x *Ingest) EndReview(uid types.UID) {
	if x.Review != nil {
		x.Review.Forget(uid)
	}
}

// CutReview drops the line and the modifier keys of a session whose tunnel
// ended, and frees its live terminal streams: the next tunnel types from a
// fresh line.
func (x *Ingest) CutReview(uid types.UID) {
	if x.Review != nil {
		x.Review.Cut(uid)
	}
}

// ReviewFull reports whether a session holds as many live terminal streams as
// its review reads, so that a new tunnel's terminal would go unread.
func (x *Ingest) ReviewFull(uid types.UID) bool {
	return x.Review != nil && x.Review.Full(uid)
}

// Key reads one key event the session's browser sent.
func (x *Ingest) Key(s *accessv1.AccessSession, sym int, pressed bool) {
	if x.Review != nil && x.Review.Key(s.UID, sym, pressed) {
		x.found(s)
	}
}

// found wakes the reconciler at once, so it records a new finding: a wake-up
// due later is dropped for this one. A full queue drops the wake-up, and the
// reconciler records the finding at its next pass.
func (x *Ingest) found(s *accessv1.AccessSession) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if r := x.m[s.UID]; r != nil && r.session != nil {
		if r.timer != nil {
			r.timer.Stop()
		}
		x.send(r, x.now())
		return
	}
	select {
	case x.Wake <- event.GenericEvent{Object: &accessv1.AccessSession{ObjectMeta: metav1.ObjectMeta{Namespace: s.Namespace, Name: s.Name, UID: s.UID}}}:
	default:
	}
}

// A watch is a reader that follows a stream as it is stored (ACC-230): more
// gets a signal after each chunk of the stream is stored, and once more when
// the recording takes no more chunks, which ended then says. A signal not yet
// taken absorbs the next ones, so the ingest never waits for a reader and the
// reader never asks the store before a chunk is stored.
type watch struct {
	stream string
	more   chan struct{}
	ended  bool // read and written under the Ingest's lock
}

func (w *watch) signal() {
	select {
	case w.more <- struct{}{}:
	default:
	}
}

// watch registers a reader of the session's stream; the reader reads the
// session after this, so a recording closed before that read is seen closed
// there, and one closed after it ends the watch.
func (x *Ingest) watch(uid types.UID, stream string) *watch {
	x.mu.Lock()
	defer x.mu.Unlock()
	w := &watch{stream: stream, more: make(chan struct{}, 1)}
	if x.watches == nil {
		x.watches = map[types.UID]map[*watch]struct{}{}
	}
	if x.watches[uid] == nil {
		x.watches[uid] = map[*watch]struct{}{}
	}
	x.watches[uid][w] = struct{}{}
	if r := x.m[uid]; r != nil && r.drained {
		w.ended = true
		w.signal()
	}
	return w
}

func (x *Ingest) unwatch(uid types.UID, w *watch) {
	x.mu.Lock()
	defer x.mu.Unlock()
	delete(x.watches[uid], w)
	if len(x.watches[uid]) == 0 {
		delete(x.watches, uid)
	}
}

// ended reports whether the recording the watch follows takes no more chunks;
// every chunk it took is stored by then.
func (x *Ingest) ended(w *watch) bool {
	x.mu.Lock()
	defer x.mu.Unlock()
	return w.ended
}

// notify signals the watches of the stream that a chunk of it is stored.
func (x *Ingest) notify(uid types.UID, stream string) {
	x.mu.Lock()
	defer x.mu.Unlock()
	for w := range x.watches[uid] {
		if w.stream == stream {
			w.signal()
		}
	}
}

// end ends every watch of the session; the caller holds the lock.
func (x *Ingest) end(uid types.UID) {
	for w := range x.watches[uid] {
		w.ended = true
		w.signal()
	}
}

// load reads the stream's last chunk back from the store: its sequence, the
// chain value it carries and the one before it, and the stream's bytes. A
// store that restarts may answer a short list and no error, so the chunk after
// the last listed is asked for by its key until there is none, and a stream
// with fewer chunks than the session's status says are stored, or with as many
// and another chain value, is refused. What it reads stands only once a chunk
// of the recorder fits it (chunk).
func (x *Ingest) load(ctx context.Context, st *streamState, s *accessv1.AccessSession, stream string) error {
	uid, prefix := s.UID, s.Status.Recording.Prefix
	objs, err := x.Store.List(ctx, prefix+stream+"/")
	if err != nil {
		return err
	}
	st.seq, st.bytes, st.prev, st.chain = 0, 0, [32]byte{}, recording.Seed(string(uid), stream)
	for i, o := range objs {
		if o.Key != recording.ChunkKey(prefix, stream, i+1) {
			return fmt.Errorf("stream %s: the key %s is where chunk %d belongs", stream, o.Key, i+1)
		}
		st.seq, st.bytes = i+1, st.bytes+o.Size
	}
	if st.seq > 0 {
		if _, err := x.last(ctx, st, objs[st.seq-1], stream, st.seq); err != nil {
			return err
		}
	}
	for {
		size, err := x.last(ctx, st, recording.Object{Key: recording.ChunkKey(prefix, stream, st.seq+1)}, stream, st.seq+1)
		if errors.Is(err, recording.ErrNoObject) {
			break
		}
		if err != nil {
			return err
		}
		st.seq, st.bytes = st.seq+1, st.bytes+size
	}
	for _, known := range s.Status.Recording.Streams {
		switch {
		case known.Name != stream:
		case int64(st.seq) < known.Chunks:
			return fmt.Errorf("stream %s: the store lists %d of the %d chunks stored", stream, st.seq, known.Chunks)
		case int64(st.seq) == known.Chunks && hex.EncodeToString(st.chain[:]) != known.Chain:
			return fmt.Errorf("stream %s: chunk %d in the store is not the one stored", stream, st.seq)
		}
	}
	st.loaded = true
	return nil
}

// last takes the chain values chunk seq carries as the stream's last, and
// gives the chunk's size.
func (x *Ingest) last(ctx context.Context, st *streamState, o recording.Object, stream string, seq int) (int64, error) {
	body, meta, err := x.Store.Get(ctx, o.Key, o.VersionID)
	if err != nil {
		return 0, err
	}
	defer func() { _ = body.Close() }()
	chain, err1 := hex.DecodeString(meta["chain"])
	prev, err2 := hex.DecodeString(meta["prev"])
	if err := errors.Join(err1, err2); err != nil || len(chain) != 32 || len(prev) != 32 {
		return 0, fmt.Errorf("stream %s: chunk %d carries no chain value", stream, seq)
	}
	size, err := int64(0), error(nil)
	if o.VersionID == "" { // not from the list, which gives the size
		size, err = io.Copy(io.Discard, io.LimitReader(body, MaxChunk))
	}
	st.chain, st.prev = [32]byte(chain), [32]byte(prev)
	return size, err
}

var (
	chunkRoute = regexp.MustCompile(`^streams/([^/]+)/chunks/([^/]+)$`)
	hexDigest  = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// chunk answers PUT /internal/v1/sessions/{uid}/streams/{stream}/chunks/{seq}:
// 204 once the chunk is stored, or when it is the chunk stored last, sent
// again; 409 for a chunk out of order, whose bytes are not its digest, or
// whose recorder wrote other chunks before it than the store has; 503 while
// the store does not take it, so the agent tries again.
func (h *Internal) chunk(w http.ResponseWriter, r *http.Request, uid types.UID, stream, rawSeq string) {
	seq, err := strconv.Atoi(rawSeq)
	switch {
	case r.Method != http.MethodPut:
		fail(w, http.StatusMethodNotAllowed, "method-not-allowed", "PUT only")
		return
	case !recording.ValidStream(stream):
		fail(w, http.StatusBadRequest, "bad-stream", "a stream is screen-<n>, typescript-<n> or typescript-timing-<n>")
		return
	case err != nil || seq < 1 || seq > 99999999 || strconv.Itoa(seq) != rawSeq:
		fail(w, http.StatusBadRequest, "bad-seq", "the sequence of a chunk is a decimal from 1")
		return
	case h.Ingest == nil:
		fail(w, http.StatusServiceUnavailable, "store-unavailable", "the controller has no recording store")
		return
	}
	s, podIP, err := h.find(r.Context(), uid)
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	switch {
	case err != nil:
		fail(w, http.StatusServiceUnavailable, "unavailable", err.Error())
		return
	case s == nil:
		fail(w, http.StatusNotFound, "not-found", "no session has this UID")
		return
	case podIP == "":
		fail(w, http.StatusServiceUnavailable, "not-started", "the session's pod has no address yet")
		return
	case host != podIP:
		fail(w, http.StatusForbidden, "address-mismatch", "the caller is not the session's pod")
		return
	case s.Status.Recording == nil || s.Status.Recording.Prefix == "":
		fail(w, http.StatusConflict, "no-recording", "the session keeps no recording")
		return
	case s.Status.Recording.State != accessv1.RecordingStreaming || s.Status.Recording.SealedAt != nil:
		fail(w, http.StatusConflict, "recording-closed", "the session's recording is sealed or failed and takes no more chunks")
		return
	}
	want := r.Header.Get(HeaderDigest)
	if !hexDigest.MatchString(want) {
		fail(w, http.StatusBadRequest, "bad-digest", HeaderDigest+" is the chunk's SHA-256 in lower-case hex")
		return
	}
	before := r.Header.Get(HeaderPrev) // an agent older than the header sends none
	if before != "" && !hexDigest.MatchString(before) {
		fail(w, http.StatusBadRequest, "bad-digest", HeaderPrev+" is the chain value before the chunk in lower-case hex")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxChunk))
	var tooLarge *http.MaxBytesError
	switch {
	case errors.As(err, &tooLarge):
		fail(w, http.StatusRequestEntityTooLarge, "too-large", fmt.Sprintf("a chunk is at most %d bytes", MaxChunk))
		return
	case err != nil:
		fail(w, http.StatusBadRequest, "bad-body", err.Error())
		return
	}
	digest := sha256.Sum256(body)
	if hex.EncodeToString(digest[:]) != want {
		fail(w, http.StatusConflict, "digest-mismatch", "the chunk's bytes are not the digest "+HeaderDigest+" names")
		return
	}
	st := h.Ingest.state(s, stream)
	st.mu.Lock()
	defer st.mu.Unlock()
	prefix := s.Status.Recording.Prefix
	if h.Ingest.isClosed(uid) { // read under the stream's lock, which Close takes after the mark
		fail(w, http.StatusConflict, "recording-closed", "the session's recording is sealed or failed and takes no more chunks")
		return
	}
	fresh := !st.loaded
	if fresh {
		if err := h.Ingest.load(r.Context(), st, s, stream); err != nil {
			h.Ingest.stored(uid, err)
			fail(w, http.StatusServiceUnavailable, "store-unavailable", "the recording store could not be read: "+err.Error())
			return
		}
	}
	follows := func(chain [32]byte) bool { return before == "" || before == hex.EncodeToString(chain[:]) }
	again := seq == st.seq && recording.Next(st.prev, digest) == st.chain && follows(st.prev)
	if fresh && !again && (seq != st.seq+1 || !follows(st.chain)) {
		// What was read back is not what the recorder wrote so far: it does
		// not become the stream's state, and the next chunk reads it again.
		defer func() { st.loaded = false }()
	}
	switch {
	case again:
		w.WriteHeader(http.StatusNoContent) // the chunk stored last, sent again: its answer was lost
		return
	case fresh && seq > st.seq+1:
		// The agent goes on only after an answer, so the chunks between were
		// stored and what was just read is short: it is read again.
		err := fmt.Errorf("stream %s: the store lists %d chunks, and chunk %d is sent", stream, st.seq, seq)
		h.Ingest.stored(uid, err)
		fail(w, http.StatusServiceUnavailable, "store-unavailable", "the recording store could not be read: "+err.Error())
		return
	case seq != st.seq+1:
		fail(w, http.StatusConflict, "out-of-order", fmt.Sprintf("stream %s takes chunk %d next, not %d", stream, st.seq+1, seq))
		return
	case !follows(st.chain):
		fail(w, http.StatusConflict, "chain-mismatch", fmt.Sprintf("the %d chunks stored of stream %s are not the ones the recorder wrote", st.seq, stream))
		return
	}
	days, _ := s.Retention()
	next := recording.Next(st.chain, digest)
	err = h.Ingest.Store.Put(r.Context(), recording.ChunkKey(prefix, stream, seq), body,
		map[string]string{"chain": hex.EncodeToString(next[:]), "prev": hex.EncodeToString(st.chain[:])},
		recording.ChunkLock(s.CreationTimestamp.Time, days))
	h.Ingest.stored(uid, err)
	if err != nil {
		fail(w, http.StatusServiceUnavailable, "store-unavailable", "the chunk was not stored: "+err.Error())
		return
	}
	st.seq, st.prev, st.chain, st.bytes = seq, st.chain, next, st.bytes+int64(len(body))
	h.Ingest.notify(uid, stream)
	// What the terminal printed is reviewed once it is stored, so a chunk
	// sent again is never read twice.
	if h.Ingest.Review != nil && recording.Format(stream) == "typescript" && h.Ingest.Review.Terminal(uid, stream, body) {
		h.Ingest.found(s)
	}
	w.WriteHeader(http.StatusNoContent)
}
