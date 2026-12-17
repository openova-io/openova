package frame

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/openova-io/openova/core/controllers/access/internal/recording"
)

// screenFormat is the format of the streams a frame is drawn from.
const screenFormat = "guacamole-protocol"

// feeder gathers whole frames and gives them to the player in pieces.
type feeder struct {
	p   Player
	buf []byte
}

func (f *feeder) add(ctx context.Context, b []byte) error {
	f.buf = append(f.buf, b...)
	if len(f.buf) >= piece {
		return f.flush(ctx)
	}
	return nil
}

func (f *feeder) flush(ctx context.Context) error {
	if len(f.buf) == 0 {
		return nil
	}
	err := f.p.Feed(ctx, f.buf)
	f.buf = nil
	return err
}

// replayTo feeds the frames up to the last clean sync at or before t of the
// recording's clock, and says whether it fed one. A frame ending at a sync
// that is not clean (scanner.clean) is not fed on its own: the vendored
// player draws an image only once its stream ends (Display.drawStream,
// all.min.js line 51, blocks its frame until the image is decoded) and
// display.flush (line 48) waits for every frame, so the screen at a sync with
// an image open is never drawn, and the console shows the picture of the last
// clean sync until the image ends. A video stream, and a stream that cannot
// be told, are held back the same way. The bytes after the last sync are not
// a frame. What is held stays under maxStep: every sync of an indexed stream
// is within maxStep bytes of the state the replay starts from.
func replayTo(ctx context.Context, r *replayer, f *feeder, t int64) (bool, error) {
	var held []byte
	fed := false
	for {
		e, err := r.next(ctx)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return false, err
		}
		if e.Ms > t {
			break
		}
		held = append(held, r.take()...)
		if e.Clean {
			if err := f.add(ctx, held); err != nil {
				return false, err
			}
			held, fed = nil, true
		}
	}
	return fed, f.flush(ctx)
}

// Frame draws the screen stream of the recording under prefix, whose
// manifest has the digest, at offsetMs of the recording's clock, as one PNG.
// The caller verified the manifest's signature; this checks every byte read
// against that manifest and the recording's chain, and fails closed. A
// recording whose retention ended by now is not drawn.
func Frame(ctx context.Context, st recording.Store, b Browser, prefix, digest, stream string, offsetMs int64, now time.Time) ([]byte, error) {
	if !recording.ValidStream(stream) || recording.Format(stream) != screenFormat || offsetMs < 0 {
		return nil, named(CodeInvalid, http.StatusBadRequest, "a frame needs a screen stream and an offset of zero or more")
	}
	m, retain, err := manifest(ctx, st, prefix, digest)
	if err != nil {
		return nil, err
	}
	if !retain.After(now) {
		return nil, named(CodeExpired, http.StatusGone, "the recording's retention has ended")
	}
	idx, err := readIndex(ctx, st, prefix, digest)
	if err != nil {
		return nil, err
	}
	if idx == nil {
		return nil, named(CodeIndexing, http.StatusConflict, "the index of the recording is not complete yet")
	}
	var ms *recording.Stream
	for i := range m.Streams {
		if m.Streams[i].Name == stream {
			ms = &m.Streams[i]
		}
	}
	if ms == nil {
		return nil, named(CodeNoStream, http.StatusNotFound, "the recording has no stream %s", stream)
	}
	var is *IndexStream
	for i := range idx.Streams {
		if idx.Streams[i].Name == stream {
			is = &idx.Streams[i]
		}
	}
	if is == nil || is.Bytes != ms.Bytes {
		return nil, indexBroken("the index does not hold the stream %s of the manifest", stream)
	}
	if offsetMs > is.DurationMs {
		return nil, named(CodeOutOfRange, http.StatusRequestedRangeNotSatisfiable, "the stream %s lasts %d ms", stream, is.DurationMs)
	}
	objs, err := chunks(ctx, st, prefix, stream)
	if err != nil {
		return nil, err
	}
	if int64(len(objs)) != ms.Chunks {
		return nil, broken("the stream %s has %d chunks, its manifest %d", stream, len(objs), ms.Chunks)
	}
	var from *State
	for i := range is.States {
		if is.States[i].Ms <= offsetMs {
			from = &is.States[i]
		}
	}
	p, err := b.Open(ctx)
	if err != nil {
		return nil, err
	}
	defer p.Close()
	r := newReplayer(st, objs, cursor{Prev: recording.Seed(m.SessionUID, stream)})
	if from != nil {
		state, cur, err := loadState(ctx, st, prefix, digest, stream, *from, len(objs), is.Bytes)
		if err != nil {
			return nil, err
		}
		if err := p.Import(ctx, state); err != nil {
			return nil, err
		}
		r = newReplayer(st, objs, cur)
		r.resume(is.FirstSync, from.Ms)
	}
	fed, err := replayTo(ctx, r, &feeder{p: p}, offsetMs)
	if err != nil {
		return nil, err
	}
	if from == nil && !fed {
		return nil, named(CodeOutOfRange, http.StatusRequestedRangeNotSatisfiable, "nothing of the stream %s is drawn at %d ms: no sync at or before it has every image and video stream closed", stream, offsetMs)
	}
	return p.PNG(ctx)
}

// loadState reads a state the index names, checked against its key, size
// and hash: a state missing or not the one named fails closed.
func loadState(ctx context.Context, st recording.Store, prefix, digest, stream string, s State, nchunks int, size int64) ([]byte, cursor, error) {
	prev, err := hex.DecodeString(s.Prev)
	if err != nil || len(prev) != 32 || s.Key != StateKey(prefix, digest, stream, s.Offset, s.SHA256) ||
		s.Chunk < 0 || s.Chunk > nchunks || s.At < 0 || (s.Chunk == nchunks && s.At != 0) ||
		s.Offset < 0 || s.Offset > size || s.Size < 0 || s.Size > maxState {
		return nil, cursor{}, indexBroken("the index names a state not of this stream: %s", s.Key)
	}
	o, err := one(ctx, st, s.Key)
	if err != nil {
		return nil, cursor{}, err
	}
	if o == nil {
		return nil, cursor{}, indexBroken("the state %s the index names is missing", s.Key)
	}
	b, err := fetch(ctx, st, *o, maxState)
	if err != nil {
		return nil, cursor{}, err
	}
	sum := sha256.Sum256(b)
	if int64(len(b)) != s.Size || hex.EncodeToString(sum[:]) != s.SHA256 {
		return nil, cursor{}, indexBroken("the state %s is not the one the index names", s.Key)
	}
	cur := cursor{Chunk: s.Chunk, At: s.At, Pos: s.Offset}
	copy(cur.Prev[:], prev)
	return b, cur, nil
}

// indexJob builds the index of one recording a step at a time, so frames
// are drawn between its steps.
type indexJob struct {
	st             recording.Store
	b              Browser
	prefix, digest string
	m              *recording.Manifest
	retain         time.Time
	todo           []recording.Stream
	idx            Index
	every          int64
	// maxStep and maxState are the constants of the same names; a test
	// lowers them.
	maxStep, maxState int64

	p   Player
	r   *replayer
	f   *feeder
	cur IndexStream
	cut int64
}

// newIndexJob starts the index of the recording, nil when it is complete.
func newIndexJob(ctx context.Context, st recording.Store, b Browser, prefix, digest string, every int64, now time.Time) (*indexJob, error) {
	m, retain, err := manifest(ctx, st, prefix, digest)
	if err != nil {
		return nil, err
	}
	idx, err := readIndex(ctx, st, prefix, digest)
	if err != nil || idx != nil {
		return nil, err
	}
	if !retain.After(now) {
		return nil, named(CodeExpired, http.StatusGone, "the recording was kept until %s", m.RetainUntil)
	}
	j := &indexJob{st: st, b: b, prefix: prefix, digest: digest, m: m, retain: retain, every: every, maxStep: maxStep, maxState: maxState,
		idx: Index{Schema: Schema, ManifestSHA256: digest, Prefix: prefix, Streams: []IndexStream{}}}
	for _, s := range m.Streams {
		if recording.ValidStream(s.Name) && recording.Format(s.Name) == screenFormat {
			j.todo = append(j.todo, s)
		}
	}
	return j, nil
}

// step does one bounded piece: it opens the next stream, replays to its next
// state, ends a stream, or puts the index document last. done is true once
// the index document is put. A state is cut at the first clean sync at least
// every bytes after the last; a sync more than maxStep bytes after it fails
// the index, so every frame replays at most maxStep bytes from its state.
func (j *indexJob) step(ctx context.Context) (bool, error) {
	if j.r == nil {
		if len(j.todo) == 0 {
			return true, j.finish(ctx)
		}
		return false, j.open(ctx)
	}
	for {
		e, err := j.r.next(ctx)
		if errors.Is(err, io.EOF) {
			return false, j.endStream()
		}
		if err != nil {
			return false, err
		}
		if err := j.f.add(ctx, j.r.take()); err != nil {
			return false, err
		}
		d := e.Cur.Pos - j.cut
		if d > j.maxStep {
			return false, named(CodeUnindexable, http.StatusUnprocessableEntity, "the stream %s has no sync where no image or video stream is open within %d bytes of its last state, so no state can be cut", j.cur.Name, j.maxStep)
		}
		if e.Clean && d >= j.every {
			return false, j.put(ctx, e)
		}
	}
}

func (j *indexJob) open(ctx context.Context) error {
	s := j.todo[0]
	objs, err := chunks(ctx, j.st, j.prefix, s.Name)
	if err != nil {
		return err
	}
	if int64(len(objs)) != s.Chunks {
		return broken("the stream %s has %d chunks, its manifest %d", s.Name, len(objs), s.Chunks)
	}
	p, err := j.b.Open(ctx)
	if err != nil {
		return err
	}
	j.p, j.f = p, &feeder{p: p}
	j.r = newReplayer(j.st, objs, cursor{Prev: recording.Seed(j.m.SessionUID, s.Name)})
	j.cur, j.cut = IndexStream{Name: s.Name, States: []State{}}, 0
	return nil
}

// put exports the player's state after the sync e and puts it.
func (j *indexJob) put(ctx context.Context, e syncEnd) error {
	if err := j.f.flush(ctx); err != nil {
		return err
	}
	state, err := j.p.Export(ctx)
	if err != nil {
		return err
	}
	if int64(len(state)) > j.maxState {
		return named(CodeUnindexable, http.StatusUnprocessableEntity, "a state of the stream %s is over %d bytes", j.cur.Name, j.maxState)
	}
	sum := sha256.Sum256(state)
	h := hex.EncodeToString(sum[:])
	key := StateKey(j.prefix, j.digest, j.cur.Name, e.Cur.Pos, h)
	if err := j.st.Put(ctx, key, state, map[string]string{"sha256": h}, j.retain); err != nil {
		return err
	}
	j.cur.States = append(j.cur.States, State{Key: key, SHA256: h, Size: int64(len(state)), Offset: e.Cur.Pos, Ms: e.Ms,
		Chunk: e.Cur.Chunk, At: e.Cur.At, Prev: hex.EncodeToString(e.Cur.Prev[:])})
	j.cut = e.Cur.Pos
	return nil
}

// endStream checks the stream ended where its manifest says.
func (j *indexJob) endStream() error {
	s := j.todo[0]
	if hex.EncodeToString(j.r.cur.Prev[:]) != s.Chain || j.r.cur.Pos != s.Bytes {
		return broken("the stream %s does not end where its manifest says", s.Name)
	}
	j.cur.FirstSync, j.cur.DurationMs, j.cur.Bytes = j.r.first, j.r.maxMs, s.Bytes
	j.idx.Streams = append(j.idx.Streams, j.cur)
	j.todo = j.todo[1:]
	j.close()
	return nil
}

// finish puts the index document, the last object of the index.
func (j *indexJob) finish(ctx context.Context) error {
	b, err := json.MarshalIndent(j.idx, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	sum := sha256.Sum256(b)
	return j.st.Put(ctx, IndexKey(j.prefix, j.digest), b, map[string]string{"sha256": hex.EncodeToString(sum[:])}, j.retain)
}

// close lets the stream's player go.
func (j *indexJob) close() {
	if j.p != nil {
		j.p.Close()
	}
	j.p, j.r, j.f = nil, nil, nil
}

// errorOf names an error for the answer. What is not named is a render that
// failed; its detail is logged by the server, never answered.
func errorOf(err error) *Error {
	var e *Error
	if errors.As(err, &e) {
		return e
	}
	var ie *recording.IntegrityError
	if errors.As(err, &ie) {
		return named(CodeIntegrity, http.StatusUnprocessableEntity, "%s", ie.Detail)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return named(CodeTimeout, http.StatusGatewayTimeout, "the render took longer than its limit and was cut")
	}
	return named(CodeFailed, http.StatusInternalServerError, "the render failed")
}

// permanent is the one place naming the failures of an index that hold for
// good, so the next request answers them and no index is built again: the
// recording's bytes are not the sealed ones or not the protocol, or its
// manifest does not verify (integrity-failed), or no state can be cut from
// them (unindexable). The same bytes fail the same way at every attempt. A
// bucket that does not answer, a step cut at its limit or a browser that
// failed is not one: that index starts again at the next request.
func permanent(err error) bool {
	c := errorOf(err).Code
	return c == CodeIntegrity || c == CodeUnindexable
}
