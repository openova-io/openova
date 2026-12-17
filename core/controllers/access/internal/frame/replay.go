package frame

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"

	"github.com/openova-io/openova/core/controllers/access/internal/recording"
)

// maxChunk bounds the bytes read of one chunk: the broker stores at most
// 4 MiB in one (broker.MaxChunk); a larger one is not the broker's.
const maxChunk = 8 << 20

// maxFrame bounds the instructions of one frame held before its sync.
const maxFrame = 64 << 20

// cursor is a place in a stream: the chunk being read (from 0), the byte in
// it, the chain before that chunk and the offset in the whole stream.
type cursor struct {
	Chunk int
	At    int
	Prev  [32]byte
	Pos   int64
}

// syncEnd is the end of one sync instruction: the recording's clock there,
// in milliseconds from the first sync and never going back, and the place
// after its semicolon; Clean is true when no drawing stream is open there, so
// a state cut there draws as a full replay does (scanner.clean).
type syncEnd struct {
	Ms    int64
	Cur   cursor
	Clean bool
}

// replayer reads one stream of a recording chunk by chunk, each chunk checked
// against the chain before it is used, and stops at the end of each sync.
// The bytes since the last sync wait in pending until the caller takes them.
type replayer struct {
	st      recording.Store
	objs    []recording.Object
	cur     cursor
	buf     []byte
	loaded  bool
	sc      scanner
	pending []byte

	first     int64
	haveFirst bool
	maxMs     int64
}

// chunks lists the chunks of a stream, in order, each key the one its place
// names: a gap or a stranger fails closed.
func chunks(ctx context.Context, st recording.Store, prefix, stream string) ([]recording.Object, error) {
	objs, err := st.List(ctx, prefix+stream+"/")
	if err != nil {
		return nil, err
	}
	for i, o := range objs {
		if o.Key != recording.ChunkKey(prefix, stream, i+1) {
			return nil, broken("the stream %s has %s where chunk %d is due", stream, o.Key, i+1)
		}
	}
	return objs, nil
}

func newReplayer(st recording.Store, objs []recording.Object, start cursor) *replayer {
	return &replayer{st: st, objs: objs, cur: start}
}

// resume places the replay after a state: the clock's origin and the clock there.
func (r *replayer) resume(firstSync, ms int64) {
	r.first, r.haveFirst, r.maxMs = firstSync, true, ms
}

// load reads the chunk under the cursor and checks it follows the chain.
func (r *replayer) load(ctx context.Context) error {
	o := r.objs[r.cur.Chunk]
	rc, meta, err := r.st.Get(ctx, o.Key, o.VersionID)
	if err != nil {
		return err
	}
	body, err := io.ReadAll(io.LimitReader(rc, maxChunk+1))
	_ = rc.Close()
	if err != nil {
		return err
	}
	next := recording.Next(r.cur.Prev, sha256.Sum256(body))
	if len(body) > maxChunk || meta["prev"] != hex.EncodeToString(r.cur.Prev[:]) || meta["chain"] != hex.EncodeToString(next[:]) {
		return broken("the chunk %s does not follow the chain", o.Key)
	}
	if r.cur.At > len(body) {
		return broken("the chunk %s is shorter than the place %d", o.Key, r.cur.At)
	}
	r.buf, r.loaded = body, true
	return nil
}

// next runs to the end of the next sync; io.EOF after the last chunk.
func (r *replayer) next(ctx context.Context) (syncEnd, error) {
	for {
		if r.cur.Chunk >= len(r.objs) {
			return syncEnd{}, io.EOF
		}
		if !r.loaded {
			if err := r.load(ctx); err != nil {
				return syncEnd{}, err
			}
		}
		start := r.cur.At
		for r.cur.At < len(r.buf) {
			c := r.buf[r.cur.At]
			r.cur.At++
			r.cur.Pos++
			end, err := r.sc.step(c)
			if err != nil {
				return syncEnd{}, broken("the stream is not the protocol at byte %d: %v", r.cur.Pos-1, err)
			}
			if !end {
				continue
			}
			ts, ok := r.sc.sync()
			r.sc.reset()
			if !ok {
				continue
			}
			if err := r.hold(r.buf[start:r.cur.At]); err != nil {
				return syncEnd{}, err
			}
			if !r.haveFirst {
				r.first, r.haveFirst = ts, true
			}
			if ms := ts - r.first; ms > r.maxMs {
				r.maxMs = ms
			}
			e := syncEnd{Ms: r.maxMs, Cur: r.cur, Clean: r.sc.clean()}
			if r.cur.At == len(r.buf) { // the next read starts the next chunk
				e.Cur = r.advance()
			}
			return e, nil
		}
		if err := r.hold(r.buf[start:]); err != nil {
			return syncEnd{}, err
		}
		r.advance()
	}
}

// advance moves the cursor to the start of the next chunk.
func (r *replayer) advance() cursor {
	r.cur.Prev = recording.Next(r.cur.Prev, sha256.Sum256(r.buf))
	r.cur.Chunk, r.cur.At, r.buf, r.loaded = r.cur.Chunk+1, 0, nil, false
	return r.cur
}

func (r *replayer) hold(b []byte) error {
	if len(r.pending)+len(b) > maxFrame {
		return broken("one frame of the stream holds more than %d bytes", maxFrame)
	}
	r.pending = append(r.pending, b...)
	return nil
}

// take gives the bytes since the last sync taken and forgets them.
func (r *replayer) take() []byte {
	b := r.pending
	r.pending = nil
	return b
}

// broken is a recording that does not hold: it fails closed.
func broken(format string, a ...any) error {
	return &recording.IntegrityError{Detail: fmt.Sprintf(format, a...)}
}
