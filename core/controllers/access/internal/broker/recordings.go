package broker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/types"

	accessv1 "github.com/openova-io/openova/core/controllers/access/api/v1alpha1"
	"github.com/openova-io/openova/core/controllers/access/internal/events"
	"github.com/openova-io/openova/core/controllers/access/internal/recording"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// The replay of recordings (ACC-112). A reviewer reads a sealed recording
// only through the broker: after the whole recording verifies against its
// signed manifest, never a recording of their own session, and each read of a
// stream is an event the stream acknowledged before the first byte is sent.
// The bytes sent are checked again chunk by chunk against the chain: a chunk
// whose bytes no longer give its stored chain is never sent, and a stream
// whose chain or size breaks after its first chunk is cut there.
//
// The observation of a session still recording (ACC-230): ?follow=true reads
// a stream of a session whose recording is streaming, under the same rules of
// reviewer and own session, its chunks stored so far and then each chunk as
// the ingest in this process stores it, until the recording takes no more.
// The reader waits on the ingest's signal, never on a timer, so no read of the
// bucket comes while nothing is stored; the event says live true. The route is
// a GET that reads no body: a watcher sends nothing to the session.

// maxManifest bounds the read of a manifest before it is verified.
const maxManifest = 1 << 20

// manifest answers GET /api/v1/recordings/{uid}: the verified manifest.
func (b *Broker) manifest(w http.ResponseWriter, r *http.Request) {
	if !getOnly(w, r) {
		return
	}
	id, _ := identityOf(r)
	if m, _, ok := b.verified(w, r, id); ok {
		h := w.Header()
		h.Set("Cache-Control", "no-store")
		h.Set("X-Content-Type-Options", "nosniff")
		answer(w, http.StatusOK, m)
	}
}

// getOnly refuses any method but GET. The mux serves HEAD on a GET pattern,
// and a HEAD would verify the recording, record a replay and read every chunk
// for no byte the caller sees.
func getOnly(w http.ResponseWriter, r *http.Request) bool {
	if r.Method == http.MethodGet {
		return true
	}
	w.Header().Set("Allow", http.MethodGet)
	fail(w, http.StatusMethodNotAllowed, "method-not-allowed", "a recording is read with GET only")
	return false
}

// stream answers GET /api/v1/recordings/{uid}/streams/{stream}: the bytes of
// one stream, the replay event sent first.
func (b *Broker) stream(w http.ResponseWriter, r *http.Request) {
	if !getOnly(w, r) {
		return
	}
	id, _ := identityOf(r)
	if r.URL.Query().Get("follow") == "true" {
		b.follow(w, r, id)
		return
	}
	m, prefix, ok := b.verified(w, r, id)
	if !ok {
		return
	}
	name := r.PathValue("stream")
	i := slices.IndexFunc(m.Streams, func(s recording.Stream) bool { return s.Name == name })
	if i < 0 {
		fail(w, http.StatusNotFound, "no-stream", "the recording has no stream "+strconv.Quote(name))
		return
	}
	s := m.Streams[i]
	objs, err := b.Store.List(r.Context(), prefix+name+"/")
	if err == nil && int64(len(objs)) != s.Chunks {
		err = &recording.IntegrityError{Detail: "stream " + name + " now holds " + strconv.Itoa(len(objs)) + " chunks, the manifest says " + strconv.FormatInt(s.Chunks, 10)}
	}
	if err != nil {
		refuseRead(w, r, err)
		return
	}
	if err := b.send(r.Context(), events.SubjectRecordingReplayed, "", events.RecordingReplayed{SessionUID: m.SessionUID, Namespace: m.Namespace,
		Session: m.Session, Prefix: prefix, Stream: name, By: id.Email, ClientAddress: id.Address}); err != nil {
		unavailable(w, r, "audit-unavailable", "the replay could not be recorded, so it is refused", err)
		return
	}
	chain, size := recording.Seed(m.SessionUID, name), int64(0)
	for n, o := range objs {
		next, body, err := b.chunk(r.Context(), o, recording.ChunkKey(prefix, name, n+1), chain)
		size += int64(len(body))
		// Never more bytes than the Content-Length; and the last chunk ends on the
		// manifest's chain, which only the manifest's bytes, all of them, give.
		if err == nil && (size > s.Bytes || n == len(objs)-1 && hex.EncodeToString(next[:]) != s.Chain) {
			err = &recording.IntegrityError{Detail: "stream " + name + " no longer gives the chain and bytes of its manifest"}
		}
		switch {
		case err != nil && n == 0:
			refuseRead(w, r, err)
			return
		case err != nil:
			panic(http.ErrAbortHandler) // the reader sees the stream cut short of its Content-Length, never completed
		case n == 0:
			h := w.Header()
			h.Set("Content-Type", "application/octet-stream")
			h.Set("Content-Length", strconv.FormatInt(s.Bytes, 10))
			h.Set("Cache-Control", "no-store")
			h.Set("X-Content-Type-Options", "nosniff")
			w.WriteHeader(http.StatusOK)
		}
		if _, err := w.Write(body); err != nil || http.NewResponseController(w).Flush() != nil {
			return
		}
		chain = next
	}
}

// follow answers GET /api/v1/recordings/{uid}/streams/{stream}?follow=true:
// the stream of a session still recording, open until its recording takes no
// more chunks or the reader leaves. A chunk that does not give its chain cuts
// the stream; the response has no length, so the reader sees it end unfinished.
func (b *Broker) follow(w http.ResponseWriter, r *http.Request, id Identity) {
	uid, name := types.UID(r.PathValue("uid")), r.PathValue("stream")
	var wt *watch
	if b.Live != nil { // before the session is read: a recording closed after the read ends the watch
		wt = b.Live.watch(uid, name)
		defer b.Live.unwatch(uid, wt)
	}
	sess, prefix, ok := b.recordingOf(w, r)
	if !ok {
		return
	}
	if sess != nil {
		if _, groups := sess.Retention(); !mayReplay(w, id, sess.Spec.Subject.Email, groups) {
			return
		}
		if rec := sess.Status.Recording; rec == nil || rec.Prefix != prefix || rec.State != accessv1.RecordingStreaming || rec.SealedAt != nil {
			sess = nil
		}
	}
	switch {
	case sess == nil:
		fail(w, http.StatusConflict, "not-live", "the session is not recording now; a recording is replayed once it is sealed")
		return
	case b.Store == nil || wt == nil:
		fail(w, http.StatusServiceUnavailable, "unavailable", "no recordings bucket is bound to this broker")
		return
	case !recording.ValidStream(name):
		fail(w, http.StatusNotFound, "no-stream", "the recording has no stream "+strconv.Quote(name))
		return
	}
	objs, err := b.Store.List(r.Context(), prefix+name+"/")
	if err != nil {
		refuseRead(w, r, err)
		return
	}
	if err := b.send(r.Context(), events.SubjectRecordingReplayed, "", events.RecordingReplayed{SessionUID: string(sess.UID), Namespace: sess.Namespace,
		Session: sess.Name, Prefix: prefix, Stream: name, By: id.Email, ClientAddress: id.Address, Live: true}); err != nil {
		unavailable(w, r, "audit-unavailable", "the observation could not be recorded, so it is refused", err)
		return
	}
	h, rc := w.Header(), http.NewResponseController(w)
	h.Set("Content-Type", "application/octet-stream")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	if rc.Flush() != nil {
		return
	}
	chain, sent, ended := recording.Seed(string(sess.UID), name), 0, false
	for {
		for ; sent < len(objs); sent++ {
			next, body, err := b.chunk(r.Context(), objs[sent], recording.ChunkKey(prefix, name, sent+1), chain)
			if err != nil {
				panic(http.ErrAbortHandler)
			}
			if _, err := w.Write(body); err != nil || rc.Flush() != nil {
				return
			}
			chain = next
		}
		if ended {
			return
		}
		select {
		case <-wt.more:
		case <-r.Context().Done():
			return
		}
		ended = b.Live.ended(wt) // read before the list: once ended, every chunk the recording took is stored
		if objs, err = b.Store.List(r.Context(), prefix+name+"/"); err != nil {
			panic(http.ErrAbortHandler)
		}
	}
}

// chunk reads the chunk o, which must be key, and gives the chain value after
// it and its bytes when its chain metadata is the chain recomputed from them.
func (b *Broker) chunk(ctx context.Context, o recording.Object, key string, prev [32]byte) ([32]byte, []byte, error) {
	if o.Key != key {
		return prev, nil, &recording.IntegrityError{Detail: "the chunk " + key + " is missing"}
	}
	rc, meta, err := b.Store.Get(ctx, o.Key, o.VersionID)
	if err != nil {
		return prev, nil, err
	}
	defer func() { _ = rc.Close() }()
	body, err := io.ReadAll(io.LimitReader(rc, MaxChunk+1))
	if err != nil {
		return prev, nil, err
	}
	next := recording.Next(prev, sha256.Sum256(body))
	if len(body) > MaxChunk || meta["prev"] != hex.EncodeToString(prev[:]) || meta["chain"] != hex.EncodeToString(next[:]) {
		return prev, nil, &recording.IntegrityError{Detail: "the chunk " + key + " no longer gives its chain"}
	}
	return next, body, nil
}

// verified gives the manifest and the prefix of the recording the path names
// once the caller may replay it and the whole recording verifies; else it
// answers the refusal.
func (b *Broker) verified(w http.ResponseWriter, r *http.Request, id Identity) (*recording.Manifest, string, bool) {
	sess, prefix, ok := b.recordingOf(w, r)
	if !ok {
		return nil, "", false
	}
	// The caller is checked on the session before any read of the bucket, so a
	// person who may not replay the recording learns nothing of the bucket, not
	// even that it does not answer; then on the manifest as stored, before the
	// recording is read whole; and again on the manifest as verified. For a
	// session no longer kept the manifest is the only record of who may replay.
	if sess != nil {
		if _, groups := sess.Retention(); !mayReplay(w, id, sess.Spec.Subject.Email, groups) {
			return nil, "", false
		}
	}
	if b.Store == nil || b.Verifier == nil {
		fail(w, http.StatusServiceUnavailable, "unavailable", "no recordings bucket is bound to this broker")
		return nil, "", false
	}
	objs, err := b.Store.List(r.Context(), prefix)
	if err != nil {
		refuseRead(w, r, err)
		return nil, "", false
	}
	indexOf := func(key string) int {
		return slices.IndexFunc(objs, func(o recording.Object) bool { return o.Key == prefix+key })
	}
	// The seal puts the manifest, has it signed, then puts the signature: only
	// while the session's status says the seal of this prefix is still going is
	// a recording without its manifest or its signature one not sealed yet. A
	// session sealed, failed, gone or unreadable makes it a recording that does
	// not verify, so removing a seal object never passes a changed recording off
	// as one being sealed.
	sealing := sess != nil && sess.Status.Recording != nil && sess.Status.Recording.Prefix == prefix && sess.Status.Recording.State == accessv1.RecordingStreaming
	unsealed := func(missing string) {
		if sealing {
			fail(w, http.StatusNotFound, "not-sealed", "the recording is being sealed, so it cannot be replayed yet")
		} else {
			fail(w, http.StatusConflict, "integrity-failed", "the recording does not verify, so it is not replayed: "+missing)
		}
	}
	// The manifest goes last when a recording is removed, so without it the
	// entry that stays says what became of the recording.
	if indexOf(recording.ManifestKey) < 0 && !sealing {
		if removed, err := b.removed(w, r, id, prefix); err != nil {
			refuseRead(w, r, err)
			return nil, "", false
		} else if removed {
			return nil, "", false
		}
	}
	if len(objs) == 0 {
		fail(w, http.StatusNotFound, "not-found", "no recording of the session "+strconv.Quote(r.PathValue("uid")))
		return nil, "", false
	}
	i := indexOf(recording.ManifestKey)
	if i < 0 {
		unsealed("it has no manifest")
		return nil, "", false
	}
	m := &recording.Manifest{}
	if err := b.readManifest(r.Context(), objs[i], m); err != nil {
		refuseRead(w, r, err)
		return nil, "", false
	}
	if !mayReplay(w, id, m.Subject, m.ReviewerGroups) {
		return nil, "", false
	}
	// From the end of its keeping time on a recording is not replayed, also
	// while the store still holds it: its removal takes the chunks first.
	if until, err := time.Parse(time.RFC3339, m.RetainUntil); err == nil && !until.After(b.Now()) {
		fail(w, http.StatusGone, "retention-ended", "the recording was kept until "+m.RetainUntil+"; its keeping time has ended, so it is no longer replayed")
		return nil, "", false
	}
	// A manifest with no signature is never verified.
	if indexOf(recording.SignatureKey) < 0 {
		unsealed("it has a manifest and no signature")
		return nil, "", false
	}
	if m, err = recording.Verify(r.Context(), b.Store, b.Verifier, prefix); err != nil {
		refuseRead(w, r, err)
		return nil, "", false
	}
	return m, prefix, mayReplay(w, id, m.Subject, m.ReviewerGroups)
}

// removed answers for a recording that the controller removed, or is removing,
// once its keeping time had ended (ACC-643), and is false when no entry says
// so. The entry names no person, so a reviewer who was the subject reads the
// same sentence, which has nothing of the recording in it.
func (b *Broker) removed(w http.ResponseWriter, r *http.Request, id Identity, prefix string) (bool, error) {
	for _, key := range []string{recording.RemovedKey(prefix), recording.BeganKey(prefix)} {
		var e recording.Removal
		if found, err := recording.ReadJSON(r.Context(), b.Store, key, &e); err != nil {
			return false, err
		} else if !found {
			continue
		}
		if mayReplay(w, id, "", e.ReviewerGroups) {
			says := "the recording is being removed"
			if e.RemovedAt != "" {
				says = "the recording was removed on " + e.RemovedAt
			}
			fail(w, http.StatusGone, "retention-ended", says+", because its keeping time ended on "+e.RetainUntil)
		}
		return true, nil
	}
	return false, nil
}

func (b *Broker) readManifest(ctx context.Context, o recording.Object, m *recording.Manifest) error {
	rc, _, err := b.Store.Get(ctx, o.Key, o.VersionID)
	if err != nil {
		return err
	}
	defer func() { _ = rc.Close() }()
	body, err := io.ReadAll(io.LimitReader(rc, maxManifest+1))
	if err == nil && (len(body) > maxManifest || json.Unmarshal(body, m) != nil) {
		err = &recording.IntegrityError{Detail: "the manifest is not a manifest"}
	}
	return err
}

// mayReplay: a member of one of the recording's reviewer groups, and never
// the person whose session it is.
func mayReplay(w http.ResponseWriter, id Identity, subject string, groups []string) bool {
	switch {
	case strings.EqualFold(id.Email, subject):
		fail(w, http.StatusForbidden, "own-session", "the recording is of your own session; no person replays their own")
	case len(groups) == 0:
		fail(w, http.StatusForbidden, "not-reviewer", "the recording names no reviewer group, so no person replays it")
	case !slices.ContainsFunc(groups, id.In):
		fail(w, http.StatusForbidden, "not-reviewer", "only a member of "+strings.Join(groups, ", ")+" replays this recording")
	default:
		return true
	}
	return false
}

// recordingOf gives the session with the path's UID, nil when it is no longer
// kept or cannot be read, and the prefix of its recording: ?prefix= when
// given (a recording kept longer than its session), else the prefix in the
// session's status.
func (b *Broker) recordingOf(w http.ResponseWriter, r *http.Request) (*accessv1.AccessSession, string, bool) {
	uid, given := r.PathValue("uid"), r.URL.Query().Get("prefix")
	var sess *accessv1.AccessSession
	var list accessv1.AccessSessionList
	if err := b.Reader.List(r.Context(), &list); err != nil {
		if given == "" {
			unavailable(w, r, "unavailable", "the sessions could not be read", err)
			return nil, "", false
		}
		log.FromContext(r.Context()).Error(err, "the sessions could not be read; the recording is read by its ?prefix=")
	}
	for i := range list.Items {
		if string(list.Items[i].UID) == uid {
			sess = &list.Items[i]
		}
	}
	prefix := given
	if prefix == "" && sess != nil && sess.Status.Recording != nil {
		prefix = sess.Status.Recording.Prefix
	}
	if !recording.ValidPrefix(prefix) || !strings.HasSuffix(prefix, "/"+uid+"/") {
		hint := ""
		if given == "" {
			hint = "; for a session no longer kept, give its recording's ?prefix="
		}
		fail(w, http.StatusNotFound, "not-found", "no recording of the session "+strconv.Quote(uid)+hint)
		return nil, "", false
	}
	return sess, prefix, true
}

// refuseRead answers a recording that does not verify with 409, and a store
// or key that does not answer with 503.
func refuseRead(w http.ResponseWriter, r *http.Request, err error) {
	var ie *recording.IntegrityError
	if errors.As(err, &ie) {
		fail(w, http.StatusConflict, "integrity-failed", "the recording does not verify, so it is not replayed: "+ie.Detail)
		return
	}
	unavailable(w, r, "unavailable", "the recording could not be read", err)
}

// unavailable answers 503 with a fixed sentence: the error of the bucket, the
// bus or the key goes to the log only, never to the caller.
func unavailable(w http.ResponseWriter, r *http.Request, code, sentence string, err error) {
	log.FromContext(r.Context()).Error(err, sentence, "path", r.URL.Path)
	fail(w, http.StatusServiceUnavailable, code, sentence)
}
