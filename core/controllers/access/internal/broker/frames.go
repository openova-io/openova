package broker

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/log"

	accessv1 "github.com/openova-io/openova/core/controllers/access/api/v1alpha1"
	"github.com/openova-io/openova/core/controllers/access/internal/events"
	"github.com/openova-io/openova/core/controllers/access/internal/recording"
)

// FrameAudience is the audience of the token the access controller calls the
// frame renderer with; the renderer has the API server review it for this
// audience only.
const FrameAudience = "access-frame"

// The codes the frame renderer answers with, as its own package names them;
// the access controller does not link the renderer, so they are written here
// again.
const (
	FrameIndexing    = "indexing"
	FrameBusy        = "renderer-busy"
	FrameTimeout     = "timeout"
	FrameUnavailable = "renderer-unavailable"
	FrameFailed      = "render-failed"
)

// frameCodes are the codes of the renderer a review tool answers as they are;
// any other code is the renderer refusing the controller itself, which the
// tool answers as FrameUnavailable.
var frameCodes = []string{"invalid-arguments", FrameIndexing, "out-of-range", "no-stream", "integrity-failed",
	"index-broken", "unindexable", "retention-ended", FrameBusy, FrameTimeout, FrameFailed}

// maxFrame bounds the PNG the renderer answers; a frame of a remote desktop
// is far below it.
const maxFrame = 16 << 20

// FrameIndexer asks the frame renderer to index a sealed recording: complete
// is true when the index is there, false when it is being made.
type FrameIndexer interface {
	Index(ctx context.Context, prefix, digest string) (complete bool, err error)
}

// FrameRenderer is the frame renderer as the review tools call it: a frame
// of a screen stream at an offset of the recording's clock, as one PNG.
type FrameRenderer interface {
	FrameIndexer
	Frame(ctx context.Context, prefix, digest, stream string, offsetMs int64) ([]byte, error)
}

// FrameError is a named answer of the frame renderer, or FrameUnavailable
// when the renderer does not answer.
type FrameError struct {
	Code, Message string
	Status        int
}

func (e *FrameError) Error() string { return e.Code + ": " + e.Message }

// FrameClient calls the frame renderer at URL with the projected service
// account token in TokenFile, read again on each call as the kubelet renews
// it.
type FrameClient struct {
	URL       string
	TokenFile string
	// HTTP is the client of the calls; nil is one that cuts a call after
	// 75 seconds, above the renderer's own limit of a frame.
	HTTP *http.Client
}

var defaultFrameHTTP = &http.Client{Timeout: 75 * time.Second}

// Index asks the renderer to index the recording under prefix whose manifest
// has the digest.
func (c *FrameClient) Index(ctx context.Context, prefix, digest string) (bool, error) {
	b, status, err := c.post(ctx, "/v1/index", map[string]any{"prefix": prefix, "digest": digest})
	if err != nil {
		return false, err
	}
	var a struct {
		State string `json:"state"`
	}
	switch {
	case json.Unmarshal(b, &a) != nil:
	case status == http.StatusOK && a.State == "complete":
		return true, nil
	case status == http.StatusAccepted && a.State == FrameIndexing:
		return false, nil
	}
	return false, &FrameError{Code: FrameUnavailable, Status: status, Message: "the renderer answered an index with " + http.StatusText(status)}
}

// Frame asks the renderer for the frame of stream at offsetMs.
func (c *FrameClient) Frame(ctx context.Context, prefix, digest, stream string, offsetMs int64) ([]byte, error) {
	b, _, err := c.post(ctx, "/v1/frame", map[string]any{"prefix": prefix, "digest": digest, "stream": stream, "offsetMs": offsetMs})
	if err != nil {
		return nil, err
	}
	if !bytes.HasPrefix(b, []byte("\x89PNG\r\n\x1a\n")) {
		return nil, &FrameError{Code: FrameUnavailable, Status: http.StatusOK, Message: "the renderer answered a frame that is not a PNG"}
	}
	return b, nil
}

// post sends body to path with the token; a named refusal of the renderer is
// a *FrameError of its code, a renderer that does not answer one of
// FrameUnavailable.
func (c *FrameClient) post(ctx context.Context, path string, body any) ([]byte, int, error) {
	down := func(format string, a ...any) error {
		return &FrameError{Code: FrameUnavailable, Message: fmt.Sprintf(format, a...)}
	}
	if c == nil || c.URL == "" || c.TokenFile == "" {
		return nil, 0, down("no frame renderer is configured")
	}
	tok, err := os.ReadFile(c.TokenFile)
	if t := strings.TrimSpace(string(tok)); err != nil || t == "" {
		return nil, 0, down("the token for the renderer could not be read")
	}
	b, err := json.Marshal(body)
	if err != nil {
		return nil, 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSuffix(c.URL, "/")+path, bytes.NewReader(b))
	if err != nil {
		return nil, 0, down("the renderer's address %q is not one", c.URL)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(tok)))
	hc := c.HTTP
	if hc == nil {
		hc = defaultFrameHTTP
	}
	resp, err := hc.Do(req)
	if err != nil {
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, 0, &FrameError{Code: FrameTimeout, Message: "the renderer did not answer in time"}
		}
		return nil, 0, down("the renderer does not answer: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	out, err := io.ReadAll(io.LimitReader(resp.Body, maxFrame+1))
	switch {
	case err != nil:
		return nil, resp.StatusCode, down("the renderer's answer was cut: %v", err)
	case len(out) > maxFrame:
		return nil, resp.StatusCode, down("the renderer's answer is above %d bytes", maxFrame)
	case resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusAccepted:
		return out, resp.StatusCode, nil
	}
	var e struct{ Error, Message string }
	if json.Unmarshal(out, &e) != nil || e.Error == "" {
		return nil, resp.StatusCode, down("the renderer answered %d without a code", resp.StatusCode)
	}
	return nil, resp.StatusCode, &FrameError{Code: e.Error, Message: e.Message, Status: resp.StatusCode}
}

// maxOffsetSeconds bounds the offset of a frame, far above any session, so
// that its milliseconds do not overflow.
const maxOffsetSeconds = 1 << 31

// frame is the tool access_session_frame: the screen of a screen stream of a
// sealed recording at a second of the recording's clock, counted from the
// stream's first frame, as one PNG the frame renderer draws. The signed
// manifest is checked first (signedManifest; the renderer checks the chunks it
// replays against the chain), the read audited before the renderer reads a
// byte of the stream, and the renderer given frameLimit for the frame.
func (rv *Review) frame(ctx context.Context, agent string, raw json.RawMessage) toolResult {
	var a struct {
		UID           string `json:"uid"`
		Stream        string `json:"stream"`
		OffsetSeconds *int64 `json:"offsetSeconds"`
	}
	if r := decodeArgs(raw, &a); r != nil {
		return *r
	}
	switch {
	case !recording.ValidStream(a.Stream) || !strings.HasPrefix(a.Stream, "screen-"):
		return refusal("invalid-arguments", "stream is screen-<n>, a screen stream of the recording")
	case a.OffsetSeconds == nil || *a.OffsetSeconds < 0 || *a.OffsetSeconds > maxOffsetSeconds:
		return refusal("invalid-arguments", "offsetSeconds is the second of the stream to show, counted from its first frame, 0 or more")
	}
	s, refused := rv.session(ctx, a.UID)
	if refused != nil {
		return *refused
	}
	b, rec := rv.B, s.Status.Recording
	switch {
	case rec == nil || !recording.ValidPrefix(rec.Prefix) || !strings.HasSuffix(rec.Prefix, "/"+a.UID+"/"):
		return refusal("not-recorded", "the session has no recording")
	case b.Store == nil || b.Verifier == nil:
		return refusal("unavailable", "no recordings bucket is bound to the access controller")
	case rec.State != accessv1.RecordingSealed:
		return refusal("not-sealed", "the recording is "+strconv.Quote(rec.State)+"; a frame is drawn from a sealed recording only")
	case !isDigest(rec.ManifestSHA256):
		return refusal("integrity-failed", "the session names no digest of its recording's manifest, so the recording is not read")
	case rv.Frames == nil:
		return frameRefusal(FrameUnavailable, "no frame renderer is configured for the access controller")
	}
	m, err := signedManifest(ctx, b.Store, b.Verifier, rec.Prefix, rec.ManifestSHA256)
	if err == nil && m.SessionUID != a.UID {
		err = &recording.IntegrityError{Detail: "the manifest is of another session"}
	}
	if err != nil {
		return rv.refuseRead(ctx, err)
	}
	if !slices.ContainsFunc(m.Streams, func(st recording.Stream) bool { return st.Name == a.Stream }) {
		return refusal("no-stream", "the recording has no stream "+strconv.Quote(a.Stream))
	}
	if err := b.send(ctx, events.SubjectRecordingReplayed, "", events.RecordingReplayed{SessionUID: a.UID, Namespace: s.Namespace,
		Session: s.Name, Prefix: rec.Prefix, Stream: a.Stream, By: agent}); err != nil {
		return rv.unavailable(ctx, "audit-unavailable", "the read could not be recorded, so it is refused", err)
	}
	fctx, cancel := context.WithTimeout(ctx, frameLimit)
	defer cancel()
	png, err := rv.Frames.Frame(fctx, rec.Prefix, rec.ManifestSHA256, a.Stream, *a.OffsetSeconds*1000)
	var fe *FrameError
	if errors.As(err, &fe) && fe.Code == FrameIndexing {
		// The renderer has no index of the recording: it is asked for one.
		// One being made answers indexing; one already complete, made since
		// the frame was asked, answers the frame asked again.
		complete, ierr := rv.Frames.Index(fctx, rec.Prefix, rec.ManifestSHA256)
		switch {
		case ierr != nil:
			err = ierr
		case !complete:
			return frameRefusal(FrameIndexing, "the recording is being indexed for frames; ask again in a minute")
		default:
			png, err = rv.Frames.Frame(fctx, rec.Prefix, rec.ManifestSHA256, a.Stream, *a.OffsetSeconds*1000)
		}
	}
	if err != nil {
		return rv.frameFailed(ctx, err)
	}
	return toolResult{Content: []toolText{{Type: "image", Data: base64.StdEncoding.EncodeToString(png), MimeType: "image/png"}}}
}

// frameLimit is the time the renderer has for a frame from the tool's call
// to it; a frame not drawn by then answers FrameTimeout.
const frameLimit = 5 * time.Second

// maxSignature bounds the read of a manifest's signature, as the recording
// package bounds it.
const maxSignature = 4 << 10

// signedManifest reads the manifest of the recording under prefix and its
// signature, and nothing else: the manifest has the digest the session's
// status records, the transit key accepts the signature over it, it decodes
// with no field it does not know, it is of this schema, names the place
// prefix, and the signature is of the key version it names. Any of these not
// holding is an *recording.IntegrityError; the store or OpenBao not answering
// is returned as it is. The chunks are not read here: the renderer checks
// each chunk it replays against the recording's chain, so a frame costs two
// small reads and not a hash of the whole recording.
func signedManifest(ctx context.Context, st recording.Store, v recording.Verifier, prefix, digest string) (*recording.Manifest, error) {
	broken := func(format string, a ...any) error {
		return &recording.IntegrityError{Detail: fmt.Sprintf(format, a...)}
	}
	b, err := readSealed(ctx, st, prefix+recording.ManifestKey, maxManifest)
	if err != nil {
		return nil, err
	}
	raw, err := readSealed(ctx, st, prefix+recording.SignatureKey, maxSignature)
	if err != nil {
		return nil, err
	}
	if recording.Digest(b) != digest {
		return nil, broken("the manifest of %s does not have the digest the session records", prefix)
	}
	sig := strings.TrimSpace(string(raw))
	switch ok, err := v.Verify(ctx, b, sig); {
	case err != nil:
		return nil, err
	case !ok:
		return nil, broken("the transit key does not accept the signature of %s%s", prefix, recording.ManifestKey)
	}
	m := &recording.Manifest{}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(m); err != nil {
		return nil, broken("the manifest is not a manifest: %v", err)
	}
	place := ""
	if created, err := time.Parse(time.RFC3339, m.CreatedAt); err == nil {
		place, _ = recording.Prefix(m.Organization, created, m.SessionUID)
	}
	if m.Schema != recording.Schema || place == "" || place != prefix {
		return nil, broken("the manifest of schema %q names the place %q, not %s", m.Schema, place, prefix)
	}
	if kv, _ := recording.SignatureVersion(sig); kv != m.KeyVersion {
		return nil, broken("the signature is of key version %d, the manifest names %d", kv, m.KeyVersion)
	}
	return m, nil
}

// readSealed reads the oldest version of key, the one a locked bucket keeps
// as it was written; a key that is not there or a body above limit is an
// *recording.IntegrityError.
func readSealed(ctx context.Context, st recording.Store, key string, limit int64) ([]byte, error) {
	objs, err := st.List(ctx, key)
	if err != nil {
		return nil, err
	}
	i := slices.IndexFunc(objs, func(o recording.Object) bool { return o.Key == key })
	if i < 0 {
		return nil, &recording.IntegrityError{Detail: key + " is not in the store"}
	}
	body, _, err := st.Get(ctx, key, objs[i].VersionID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = body.Close() }()
	b, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err == nil && int64(len(b)) > limit {
		err = &recording.IntegrityError{Detail: fmt.Sprintf("%s is larger than %d bytes", key, limit)}
	}
	return b, err
}

// frameFailed answers a named refusal of the renderer with its code, a
// renderer that did not draw the frame within frameLimit as FrameTimeout, and
// a renderer that refuses the access controller itself or does not answer as
// FrameUnavailable, with the cause in the log only.
func (rv *Review) frameFailed(ctx context.Context, err error) toolResult {
	var fe *FrameError
	switch {
	case errors.As(err, &fe) && slices.Contains(frameCodes, fe.Code):
		return frameRefusal(fe.Code, fe.Message)
	case errors.Is(err, context.DeadlineExceeded):
		return frameRefusal(FrameTimeout, "the frame was not drawn within "+frameLimit.String())
	}
	log.FromContext(ctx).Error(err, "the frame renderer did not draw a frame")
	return frameRefusal(FrameUnavailable, "the frame renderer does not answer; ask again later")
}

// frameRefusal is a refusal that says whether asking again may answer.
func frameRefusal(code, sentence string) toolResult {
	again := slices.Contains([]string{FrameIndexing, FrameBusy, FrameTimeout, FrameUnavailable}, code)
	b, _ := json.Marshal(map[string]any{"error": code, "message": sentence, "retryable": again})
	return toolResult{Content: []toolText{{Type: "text", Text: string(b)}}, IsError: true}
}

// isDigest says whether d is a SHA-256 in lower-case hex, as
// recording.Digest writes it.
func isDigest(d string) bool {
	b, err := hex.DecodeString(d)
	return err == nil && len(b) == 32 && strings.ToLower(d) == d
}
