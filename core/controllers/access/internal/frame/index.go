// Package frame draws the screen of a sealed access-session recording at an
// offset of the recording's clock, with the vendored Guacamole player in a
// headless Chromium the renderer drives over the DevTools protocol.
//
// The index of a recording is states of the player exported along each
// screen stream, put under Root and the manifest's digest beside the
// recording, never in it, and locked until the recording's retain-until date.
// A state is cut at the first end of a sync after every Every bytes where no
// image or video stream is open (see scanner), so a replay from it draws what
// the full replay draws; when no such sync comes within maxStep bytes of the
// last state, the index fails as unindexable. The index document, which names
// every state with its hash and place, is put last: until it is there the
// index is not complete and a frame is refused as indexing. A frame imports
// the last state at or before its offset and replays at most maxStep bytes
// and the frame the offset needs, each chunk checked against the recording's
// chain. An index that fails for good leaves one marker beside it, put once
// (see permanent): the next request answers that failure and no index of the
// recording is built again.
package frame

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/openova-io/openova/core/controllers/access/internal/recording"
)

const (
	// Schema names the form of the index document.
	Schema = "openova.io/access-frame-index/v1"
	// Every is the bytes of instructions between two states of a stream.
	Every = 4 << 20
	// Root is the prefix of every index, outside every recording's prefix.
	Root = recording.FrameRoot
	// indexName is the index document's name under the index's base.
	indexName = "index.json"
	// FailedSchema names the form of the marker of an index failed for good.
	FailedSchema = "openova.io/access-frame-failed/v1"
	// failedName is the marker's name under the index's base.
	failedName = "failed.json"

	maxManifest = 1 << 20
	maxIndex    = 8 << 20
	maxState    = 256 << 20
	maxFailed   = 64 << 10
	// maxStep bounds the bytes between two states, or from the start of a
	// stream to its first, when the sync after Every bytes is not clean.
	maxStep = 64 << 20
)

// Base is the prefix of the index of the recording under prefix whose
// manifest has the digest.
func Base(prefix, digest string) string { return Root + prefix + digest + "/" }

// IndexKey is the key of the index document, put last.
func IndexKey(prefix, digest string) string { return Base(prefix, digest) + indexName }

// FailedKey is the key of the marker of an index failed for good.
func FailedKey(prefix, digest string) string { return Base(prefix, digest) + failedName }

// StateKey is the key of a state of a stream: its offset in the stream and
// the SHA-256 of its bytes.
func StateKey(prefix, digest, stream string, offset int64, sum string) string {
	return fmt.Sprintf("%s%s/state-%016d-%s.json", Base(prefix, digest), stream, offset, sum)
}

// Index is the index document of one recording.
type Index struct {
	Schema         string        `json:"schema"`
	ManifestSHA256 string        `json:"manifestSHA256"`
	Prefix         string        `json:"prefix"`
	Streams        []IndexStream `json:"streams"`
}

// IndexStream is the index of one screen stream: the timestamp of its first
// sync, which is the recording's clock's zero, the clock at its last sync,
// its bytes and its states in order.
type IndexStream struct {
	Name       string  `json:"name"`
	FirstSync  int64   `json:"firstSync"`
	DurationMs int64   `json:"durationMs"`
	Bytes      int64   `json:"bytes"`
	States     []State `json:"states"`
}

// State is one exported state of the player: its key, hash and size, the
// stream's offset and the recording's clock after the sync it follows, and
// the place to go on from: the chunk (from 0), the byte in it and the chain
// value before that chunk.
type State struct {
	Key    string `json:"key"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
	Offset int64  `json:"offset"`
	Ms     int64  `json:"ms"`
	Chunk  int    `json:"chunk"`
	At     int    `json:"at"`
	Prev   string `json:"prev"`
}

// Failed is the marker of an index that failed for good: its code and the
// message answered.
type Failed struct {
	Schema         string `json:"schema"`
	ManifestSHA256 string `json:"manifestSHA256"`
	Prefix         string `json:"prefix"`
	Code           string `json:"code"`
	Message        string `json:"message"`
}

// Error is a named answer of the renderer.
type Error struct {
	Code    string
	Status  int
	Message string
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

func named(code string, status int, format string, a ...any) *Error {
	return &Error{Code: code, Status: status, Message: fmt.Sprintf(format, a...)}
}

// The named answers.
const (
	CodeInvalid    = "invalid-arguments"
	CodeIndexing   = "indexing"
	CodeOutOfRange = "out-of-range"
	CodeNoStream   = "no-stream"
	CodeIntegrity  = "integrity-failed"
	CodeIndex      = "index-broken"
	CodeExpired    = "retention-ended"
	CodeBusy       = "renderer-busy"
	CodeTimeout    = "timeout"
	CodeFailed     = "render-failed"
	// CodeUnindexable is a stream from which no state can be cut that draws
	// as its full replay does.
	CodeUnindexable = "unindexable"
)

// indexBroken is an index that does not hold: the frame fails closed.
func indexBroken(format string, a ...any) *Error {
	return named(CodeIndex, http.StatusUnprocessableEntity, format, a...)
}

// one gives the oldest version of the one object at key, nil if there is none.
func one(ctx context.Context, st recording.Store, key string) (*recording.Object, error) {
	objs, err := st.List(ctx, key)
	if err != nil {
		return nil, err
	}
	for _, o := range objs {
		if o.Key == key {
			return &o, nil
		}
	}
	return nil, nil
}

// fetch reads an object, refusing more than limit bytes.
func fetch(ctx context.Context, st recording.Store, o recording.Object, limit int64) ([]byte, error) {
	rc, _, err := st.Get(ctx, o.Key, o.VersionID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rc.Close() }()
	b, err := io.ReadAll(io.LimitReader(rc, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("%s holds more than %d bytes", o.Key, limit)
	}
	return b, nil
}

// manifest gives the sealed manifest under prefix whose digest is digest,
// and the date the recording is kept until. The caller verified the
// signature over the manifest of that digest; the bytes read here must be
// the ones of that digest and name the session of the prefix.
func manifest(ctx context.Context, st recording.Store, prefix, digest string) (*recording.Manifest, time.Time, error) {
	if !recording.ValidPrefix(prefix) || len(digest) != 64 || strings.Trim(digest, "0123456789abcdef") != "" {
		return nil, time.Time{}, named(CodeInvalid, http.StatusBadRequest, "the prefix or the digest is not of the recording form")
	}
	o, err := one(ctx, st, prefix+recording.ManifestKey)
	if err != nil {
		return nil, time.Time{}, err
	}
	if o == nil {
		return nil, time.Time{}, named(CodeIntegrity, http.StatusUnprocessableEntity, "%s has no manifest", prefix)
	}
	b, err := fetch(ctx, st, *o, maxManifest)
	if err != nil {
		return nil, time.Time{}, err
	}
	if recording.Digest(b) != digest {
		return nil, time.Time{}, named(CodeIntegrity, http.StatusUnprocessableEntity, "the manifest of %s is not the one of digest %s", prefix, digest)
	}
	m := &recording.Manifest{}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(m); err != nil {
		return nil, time.Time{}, named(CodeIntegrity, http.StatusUnprocessableEntity, "the manifest is not a manifest: %v", err)
	}
	if !strings.HasSuffix(prefix, "/"+m.SessionUID+"/") {
		return nil, time.Time{}, named(CodeIntegrity, http.StatusUnprocessableEntity, "the manifest names the session %q, not the one of %s", m.SessionUID, prefix)
	}
	retain, err := time.Parse(time.RFC3339, m.RetainUntil)
	if err != nil {
		return nil, time.Time{}, named(CodeIntegrity, http.StatusUnprocessableEntity, "the manifest's retain-until %q is not a date", m.RetainUntil)
	}
	return m, retain, nil
}

// readIndex gives the index document of the recording, nil if it is not
// there, which is an index not complete.
func readIndex(ctx context.Context, st recording.Store, prefix, digest string) (*Index, error) {
	o, err := one(ctx, st, IndexKey(prefix, digest))
	if err != nil || o == nil {
		return nil, err
	}
	b, err := fetch(ctx, st, *o, maxIndex)
	if err != nil {
		return nil, err
	}
	idx := &Index{}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(idx); err != nil {
		return nil, indexBroken("the index document is not an index: %v", err)
	}
	if idx.Schema != Schema || idx.ManifestSHA256 != digest || idx.Prefix != prefix {
		return nil, indexBroken("the index document is of %q, %s and %s, not of this recording", idx.Schema, idx.ManifestSHA256, idx.Prefix)
	}
	return idx, nil
}

// readFailed gives the failure the recording's marker names, nil if there is
// no marker. A marker not of this recording, or naming a failure that is not
// one for good, is an index that does not hold.
func readFailed(ctx context.Context, st recording.Store, prefix, digest string) (*Error, error) {
	o, err := one(ctx, st, FailedKey(prefix, digest))
	if err != nil || o == nil {
		return nil, err
	}
	b, err := fetch(ctx, st, *o, maxFailed)
	if err != nil {
		return nil, err
	}
	f := &Failed{}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(f); err != nil {
		return nil, indexBroken("the failure marker is not a marker: %v", err)
	}
	e := named(f.Code, http.StatusUnprocessableEntity, "%s", f.Message)
	if f.Schema != FailedSchema || f.ManifestSHA256 != digest || f.Prefix != prefix || !permanent(e) {
		return nil, indexBroken("the failure marker is of %q, %s, %s and %q, not of this recording", f.Schema, f.ManifestSHA256, f.Prefix, f.Code)
	}
	return e, nil
}

// writeFailed puts the recording's marker once, locked until the recording's
// retain-until date: a writer that finds one there puts nothing. The bucket
// has no put that fails on a key already there (recording.S3.Put); the one
// writer is the renderer's runner, and a second version a racing writer put
// is never read, as the oldest version of a key is the one read.
func writeFailed(ctx context.Context, st recording.Store, prefix, digest string, retain time.Time, e *Error) error {
	o, err := one(ctx, st, FailedKey(prefix, digest))
	if err != nil || o != nil {
		return err
	}
	b, err := json.Marshal(Failed{Schema: FailedSchema, ManifestSHA256: digest, Prefix: prefix, Code: e.Code, Message: e.Message})
	if err != nil {
		return err
	}
	b = append(b, '\n')
	sum := sha256.Sum256(b)
	return st.Put(ctx, FailedKey(prefix, digest), b, map[string]string{"sha256": hex.EncodeToString(sum[:])}, retain)
}
