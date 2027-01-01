package broker

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	accessv1 "github.com/openova-io/openova/core/controllers/access/api/v1alpha1"
	"github.com/openova-io/openova/core/controllers/access/internal/recording"
	"github.com/openova-io/openova/core/controllers/access/internal/recording/recordingtest"
)

const (
	// recUID is the UID of jane's session s-1, recorded and sealed.
	recUID = "5b0f6f0e-6f1e-4c58-9d0c-0d6b1f1f3a11"
	// recPrefix is the place of its recording in the bucket.
	recPrefix = "org/acme/2026/11/20/" + recUID + "/"
	// screen is a screen stream of one minute: a frame, then syncs at 1 s and 61 s.
	screen = "4.size,1.0,3.640,3.480;4.sync,4.1000;4.sync,5.61000;"
	// screen2 is a second screen stream, of two minutes.
	screen2  = "4.size,1.0,3.640,3.480;4.sync,4.1000;4.sync,6.121000;"
	replayed = "catalyst.access.recording_replayed.v1"
	viewers  = "sovereign-viewers"
)

// watched is the bucket as the broker sees it: each call in the rig's log,
// after a second writer's hook on that call; forged, while set, is the body of
// the next read of the manifest in place of the stored one.
type watched struct {
	*recordingtest.Store
	g      *rig
	on     func(call string)
	forged []byte
}

func (w *watched) note(call string) {
	if w.on != nil {
		w.on(call)
	}
	w.g.set(func() { w.g.log = append(w.g.log, call) })
}

func (w *watched) List(ctx context.Context, prefix string) ([]recording.Object, error) {
	w.note("list " + strings.TrimPrefix(prefix, recPrefix))
	return w.Store.List(ctx, prefix)
}

func (w *watched) Get(ctx context.Context, key, versionID string) (io.ReadCloser, map[string]string, error) {
	w.note("get " + strings.TrimPrefix(key, recPrefix))
	rc, meta, err := w.Store.Get(ctx, key, versionID)
	if err == nil && w.forged != nil && strings.HasSuffix(key, "/"+recording.ManifestKey) {
		_ = rc.Close()
		rc, w.forged = io.NopCloser(bytes.NewReader(w.forged)), nil
	}
	return rc, meta, err
}

// sealedSession is jane's session s-1 with the recording sealed in its status.
func sealedSession() *accessv1.AccessSession { return recorded("s-1", recUID) }

// sessionIn is sealedSession with its recording in the state given.
func sessionIn(state string) *accessv1.AccessSession {
	s := sealedSession()
	s.Status.Recording.State = state
	return s
}

// otherPrefix is another place in the bucket ending in the UID of s-1.
const otherPrefix = "org/acme/2026/11/21/" + recUID + "/"

// unseal removes the seal objects of the recording, its manifest and its
// signature, as a delete without a version id leaves the listing of a locked
// bucket.
func unseal(w *watched) {
	w.Remove(recPrefix + recording.ManifestKey)
	w.Remove(recPrefix + recording.SignatureKey)
}

// keepingEnded is the end of the keeping time of the rig's recording.
var keepingEnded = time.Date(2027, 11, 20, 15, 0, 0, 0, time.UTC)

// at sets the broker's clock alone: the caller's token is judged by the rig's.
func (g *rig) at(now time.Time) { g.b.Now = func() time.Time { return now } }

// removal leaves of the recording what its removal leaves: the entry, and
// while it is under way one chunk; the session is long gone.
func removal(ended bool) func(g *rig, w *watched) {
	return func(g *rig, w *watched) {
		_ = g.c.Delete(context.Background(), sealedSession())
		g.at(keepingEnded.Add(48 * time.Hour))
		for _, k := range w.Keys() {
			if ended || !strings.HasSuffix(k, "screen-0/00000001.chunk") {
				w.Remove(k)
			}
		}
		e := recording.Removal{Reminder: recording.Reminder{Prefix: recPrefix, SessionUID: recUID, ReviewerGroups: []string{admins}},
			RetainUntil: "2027-11-20T15:00:00Z", BeganAt: "2027-11-21T14:00:00Z"}
		_ = recording.PutJSON(context.Background(), w.Store, recording.BeganKey(recPrefix), e, keepingEnded)
		if e.RemovedAt = "2027-11-21T14:00:30Z"; ended {
			_ = recording.PutJSON(context.Background(), w.Store, recording.RemovedKey(recPrefix), e, keepingEnded)
		}
	}
}

// copyTo stores the first version of key of the recording again at prefix.
func copyTo(w *watched, prefix, key string) {
	v := w.Versions(recPrefix + key)[0]
	_ = w.Put(context.Background(), prefix+key, v.Body, v.Meta, v.RetainUntil)
}

// link is the chain value after a chunk of body that follows prev, and the
// chain metadata the controller stores with it.
func link(prev [32]byte, body string) ([32]byte, map[string]string) {
	next := recording.Next(prev, sha256.Sum256([]byte(body)))
	return next, map[string]string{"prev": hex.EncodeToString(prev[:]), "chain": hex.EncodeToString(next[:])}
}

// replayRig is the rig with jane's session s-1 recorded as the controller
// stores it, typescript-0 "hello " "world" and screen-0, and sealed for the
// reviewers of sovereign-admins.
func replayRig(t *testing.T) (*rig, *watched) {
	t.Helper()
	return replayRigOf(t, "hello ", "world")
}

// replayRigOf is replayRig with the chunks of typescript-0 given.
func replayRigOf(t *testing.T, typescript ...string) (*rig, *watched) {
	t.Helper()
	return sealedRig(t, map[string][]string{"typescript-0": typescript, "screen-0": {screen}}, nil)
}

// sealedRig is the rig with jane's session s-1 recorded as the chunks of
// streams and sealed; seal, when given, changes the manifest before it is
// signed.
func sealedRig(t *testing.T, streams map[string][]string, seal func(m *recording.Manifest)) (*rig, *watched) {
	t.Helper()
	ctx := context.Background()
	if p, err := recording.Prefix("acme", time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC), recUID); err != nil || p != recPrefix {
		t.Fatalf("the place of the recording: %q %v", p, err)
	}
	st := &recordingtest.Store{}
	kept, retain := time.Date(2027, 11, 21, 14, 0, 0, 0, time.UTC), time.Date(2027, 11, 20, 15, 0, 0, 0, time.UTC)
	for name, chunks := range streams {
		chain := recording.Seed(recUID, name)
		for i, c := range chunks {
			next, meta := link(chain, c)
			if err := st.Put(ctx, recording.ChunkKey(recPrefix, name, i+1), []byte(c), meta, kept); err != nil {
				t.Fatal(err)
			}
			chain = next
		}
	}
	signer := recordingtest.NewSigner()
	manifest := func() *recording.Manifest {
		m := &recording.Manifest{SessionUID: recUID, Namespace: "acme", Organization: "acme", Session: "s-1", CreatedAt: "2026-11-20T09:00:00Z",
			KeyVersion: 1, Target: recording.Target{Name: "shell", Kind: "pod"}, Subject: jane, EndReason: "user", ReviewerGroups: []string{admins}}
		if seal != nil {
			seal(m)
		}
		return m
	}
	if len(streams) == 0 {
		// Seal refuses a recording without a chunk. A bucket may still hold one
		// that Seal wrote before it did: the same two objects, written here.
		m := manifest()
		m.Schema, m.RetainUntil = recording.Schema, retain.Format(time.RFC3339)
		b, err1 := m.Bytes()
		sig, err2 := signer.Sign(ctx, b)
		if err := errors.Join(err1, err2, st.Put(ctx, recPrefix+recording.ManifestKey, b, nil, retain),
			st.Put(ctx, recPrefix+recording.SignatureKey, []byte(sig+"\n"), nil, retain)); err != nil {
			t.Fatalf("a sealed recording without a chunk: %v", err)
		}
	} else {
		stored, err := recordingtest.Stored(ctx, st, recPrefix)
		if err != nil {
			t.Fatal(err)
		}
		b, _, err := recording.Seal(ctx, st, signer, recPrefix, "", stored, true, manifest(), retain)
		if !errors.Is(err, recording.ErrUnrecorded) {
			t.Fatalf("Seal: %v", err)
		}
		if _, _, err := recording.Seal(ctx, st, signer, recPrefix, recording.Digest(b), stored, true, manifest(), retain); err != nil {
			t.Fatalf("Seal: %v", err)
		}
	}
	g := newRig(t)
	g.put(sealedSession())
	w := &watched{Store: st, g: g}
	g.b.Store, g.b.Verifier = w, signer
	return g, w
}

// read is GET path as who of groups through the real handler, with the
// forged identity headers of do: the status, the error code, the body, and
// the error of reading the body (a cut stream).
func (g *rig) read(t *testing.T, path, who, groups, origin string) (int, string, string, error) {
	t.Helper()
	resp := g.request(t, path, who, groups, origin)
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	var e struct{ Error, Message string }
	if resp.StatusCode != http.StatusOK {
		if json.Unmarshal(b, &e) != nil || e.Message == "" {
			t.Errorf("%s: a refusal %d without a sentence: %q", path, resp.StatusCode, b)
		}
	}
	return resp.StatusCode, e.Error, string(b), err
}

// request is the response to GET path as who of groups, its body unread.
func (g *rig) request(t *testing.T, path, who, groups, origin string) *http.Response {
	t.Helper()
	return g.requestAs(t, http.MethodGet, path, who, groups, origin)
}

// requestAs is request with the method given.
func (g *rig) requestAs(t *testing.T, method, path, who, groups, origin string) *http.Response {
	t.Helper()
	hr, _ := http.NewRequest(method, g.srv.URL+path, nil)
	hr.Header = http.Header{HeaderFor: {"203.0.113.24, 10.0.0.1"}, "X-Forwarded-Email": {jane}, "X-Forwarded-Groups": {admins}}
	if origin != "" {
		hr.Header.Set("Origin", origin)
	}
	if who != "" {
		hr.Header.Set("Authorization", "Bearer "+g.mint(who, groups, ""))
	}
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(hr)
	if err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	return resp
}

// storedManifest is the bytes of the sealed manifest as stored.
func storedManifest(t *testing.T, w *watched) []byte {
	t.Helper()
	key := recPrefix + recording.ManifestKey
	rc, _, err := w.Store.Get(context.Background(), key, w.Versions(key)[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rc.Close() }()
	b, err := io.ReadAll(rc)
	if err != nil || len(b) == 0 {
		t.Fatalf("the stored manifest: %q %v", b, err)
	}
	return b
}

// listFails is the API server when it does not answer a list of sessions.
type listFails struct {
	client.Reader
	err error
}

func (l listFails) List(context.Context, client.ObjectList, ...client.ListOption) error { return l.err }

// recorded is a session of jane beside s-1, with a recording of its own.
func recorded(name, uid string) *accessv1.AccessSession {
	s := session(name, jane, accessv1.PhaseClosed)
	s.UID = types.UID(uid)
	s.Status.Recording = &accessv1.RecordingStatus{State: accessv1.RecordingSealed, Prefix: "org/acme/2026/11/20/" + uid + "/"}
	return s
}

// TestReplay_EveryCaller: a row per caller and state of the recording, through
// the real handler. Only a reviewer who is not the subject reads, only a
// recording that verifies is read, and each read of a stream is an event sent
// before the first byte.
func TestReplay_EveryCaller(t *testing.T) {
	const manifestRoute = "/api/v1/recordings/" + recUID
	const stream = manifestRoute + "/streams/typescript-0"
	unavailable := errors.New("connection refused")
	for name, c := range map[string]struct {
		path, who, groups, origin string
		seal                      func(m *recording.Manifest) // the manifest as sealed
		edit                      func(g *rig, w *watched)
		status                    int
		code, body, says          string // says: in the refusal's sentence
		events                    int
		stored                    bool // a caller refused on the manifest as stored, not on the session
	}{
		"a reviewer reads the stream":  {path: stream, who: omar, groups: admins, status: 200, body: "hello world", events: 1},
		"a reviewer of several groups": {path: stream, who: omar, groups: viewers + "," + admins, status: 200, body: "hello world", events: 1},
		"a recording kept longer than its session, by its prefix": {path: stream + "?prefix=" + recPrefix, who: omar, groups: admins,
			edit: func(g *rig, _ *watched) { _ = g.c.Delete(context.Background(), sealedSession()) }, status: 200, body: "hello world", events: 1},
		"the manifest":            {path: manifestRoute, who: omar, groups: admins, status: 200},
		"no token":                {path: stream, status: 401, code: "not-signed-in"},
		"another host":            {path: stream, who: omar, groups: admins, origin: "https://evil.example.org", status: 403, code: "origin-not-allowed"},
		"the subject, a reviewer": {path: stream, who: jane, groups: admins, status: 403, code: "own-session"},
		"the subject, in capitals in the session, the manifest and the token": {path: stream, who: "Jane.Roe@Example.org", groups: admins,
			seal: func(m *recording.Manifest) { m.Subject = "Jane.Roe@Example.org" }, edit: func(g *rig, _ *watched) {
				s := sealedSession()
				s.Spec.Subject.Email = "Jane.Roe@Example.org"
				g.put(s)
			}, status: 403, code: "own-session"},
		"the subject reads the manifest": {path: manifestRoute, who: jane, groups: admins, status: 403, code: "own-session"},
		"a viewer":                       {path: stream, who: omar, groups: viewers, status: 403, code: "not-reviewer"},
		"a viewer reads the manifest":    {path: manifestRoute, who: omar, groups: viewers, status: 403, code: "not-reviewer"},
		"a viewer, the bucket not answering": {path: stream, who: omar, groups: viewers, edit: func(_ *rig, w *watched) { w.Fail = unavailable },
			status: 403, code: "not-reviewer"},
		"no reviewer group": {path: stream, who: omar, groups: admins, seal: func(m *recording.Manifest) { m.ReviewerGroups = nil },
			status: 403, code: "not-reviewer", says: "the recording names no reviewer group, so no person replays it", stored: true},
		"the manifest names no reviewer group": {path: manifestRoute, who: omar, groups: admins, seal: func(m *recording.Manifest) { m.ReviewerGroups = nil },
			status: 403, code: "not-reviewer", says: "the recording names no reviewer group, so no person replays it", stored: true},
		"a manifest and no signature, the seal still going": {path: stream, who: omar, groups: admins, edit: func(g *rig, w *watched) {
			g.put(sessionIn(accessv1.RecordingStreaming))
			w.Remove(recPrefix + recording.SignatureKey)
		}, status: 404, code: "not-sealed", says: "being sealed"},
		"a manifest and no signature, the session sealed": {path: stream, who: omar, groups: admins,
			edit: func(_ *rig, w *watched) { w.Remove(recPrefix + recording.SignatureKey) }, status: 409, code: "integrity-failed", says: "no signature"},
		"a manifest and no signature, the session gone": {path: stream + "?prefix=" + recPrefix, who: omar, groups: admins, edit: func(g *rig, w *watched) {
			_ = g.c.Delete(context.Background(), sealedSession())
			w.Remove(recPrefix + recording.SignatureKey)
		}, status: 409, code: "integrity-failed", says: "no signature"},
		"a manifest and no signature, the sessions not readable": {path: stream + "?prefix=" + recPrefix, who: omar, groups: admins, edit: func(g *rig, w *watched) {
			g.b.Reader = listFails{g.c, unavailable}
			w.Remove(recPrefix + recording.SignatureKey)
		}, status: 409, code: "integrity-failed", says: "no signature"},
		"the sessions not readable, no prefix": {path: stream, who: omar, groups: admins, edit: func(g *rig, _ *watched) { g.b.Reader = listFails{g.c, unavailable} },
			status: 503, code: "unavailable"},
		"the sessions not readable, by its prefix": {path: stream + "?prefix=" + recPrefix, who: omar, groups: admins,
			edit: func(g *rig, _ *watched) { g.b.Reader = listFails{g.c, unavailable} }, status: 200, body: "hello world", events: 1},
		"the keeping time ended, the recording still in the store": {path: stream, who: omar, groups: admins, edit: func(g *rig, _ *watched) { g.at(keepingEnded) },
			status: 410, code: "retention-ended", says: "the recording is no longer kept for replay: its keeping time ended on 2027-11-20T15:00:00Z"},
		"one second before the keeping time ends": {path: stream, who: omar, groups: admins, edit: func(g *rig, _ *watched) { g.at(keepingEnded.Add(-time.Second)) },
			status: 200, body: "hello world", events: 1},
		"a viewer, the keeping time ended": {path: stream, who: omar, groups: viewers, edit: func(g *rig, _ *watched) { g.at(keepingEnded) }, status: 403, code: "not-reviewer"},
		"a recording being removed": {path: manifestRoute + "?prefix=" + recPrefix, who: omar, groups: admins, edit: removal(false),
			status: 410, code: "retention-ended", says: "the recording is no longer kept for replay: its keeping time ended on 2027-11-20T15:00:00Z"},
		"a removed recording, by its old link": {path: stream + "?prefix=" + recPrefix, who: omar, groups: admins, edit: removal(true),
			status: 410, code: "retention-ended", says: "the recording is no longer kept for replay: its keeping time ended on 2027-11-20T15:00:00Z"},
		"a viewer, the recording removed":      {path: stream + "?prefix=" + recPrefix, who: omar, groups: viewers, edit: removal(true), status: 403, code: "not-reviewer"},
		"no group":                             {path: stream, who: omar, status: 403, code: "not-reviewer"},
		"a group named like the reviewers one": {path: stream, who: omar, groups: admins + "-x", status: 403, code: "not-reviewer"},
		"another session's prefix": {path: stream + "?prefix=org/acme/2026/11/20/0d6b1f1f-0000-4c58-9d0c-5b0f6f0e3a11/", who: omar, groups: admins,
			status: 404, code: "not-found"},
		"a prefix out of the bucket's form": {path: stream + "?prefix=org/acme/../" + recUID + "/", who: omar, groups: admins, status: 404, code: "not-found"},
		"an unknown session":                {path: "/api/v1/recordings/uid-x/streams/typescript-0", who: omar, groups: admins, status: 404, code: "not-found"},
		"a session no longer kept, no prefix": {path: stream, who: omar, groups: admins,
			edit: func(g *rig, _ *watched) { _ = g.c.Delete(context.Background(), sealedSession()) }, status: 404, code: "not-found"},
		"a session not yet recorded": {path: stream, who: omar, groups: admins, edit: func(g *rig, _ *watched) {
			s := sealedSession()
			s.Status.Recording = nil
			g.put(s)
		}, status: 404, code: "not-found"},
		"no manifest, the seal still going": {path: stream, who: omar, groups: admins, edit: func(g *rig, w *watched) {
			g.put(sessionIn(accessv1.RecordingStreaming))
			unseal(w)
		}, status: 404, code: "not-sealed", says: "being sealed"},
		"no manifest, the session sealed": {path: stream, who: omar, groups: admins, edit: func(_ *rig, w *watched) { unseal(w) },
			status: 409, code: "integrity-failed", says: "no manifest"},
		"the manifest of a recording without its manifest, the session sealed": {path: manifestRoute, who: omar, groups: admins,
			edit: func(_ *rig, w *watched) { unseal(w) }, status: 409, code: "integrity-failed", says: "no manifest"},
		"the manifest removed, its signature kept, the session sealed": {path: stream, who: omar, groups: admins,
			edit: func(_ *rig, w *watched) { w.Remove(recPrefix + recording.ManifestKey) }, status: 409, code: "integrity-failed", says: "no manifest"},
		"no manifest, the seal failed": {path: stream, who: omar, groups: admins, edit: func(g *rig, w *watched) {
			g.put(sessionIn(accessv1.RecordingFailed))
			unseal(w)
		}, status: 409, code: "integrity-failed", says: "no manifest"},
		"no manifest, the session gone": {path: stream + "?prefix=" + recPrefix, who: omar, groups: admins, edit: func(g *rig, w *watched) {
			_ = g.c.Delete(context.Background(), sealedSession())
			unseal(w)
		}, status: 409, code: "integrity-failed", says: "no manifest"},
		"no manifest, the sessions not readable": {path: stream + "?prefix=" + recPrefix, who: omar, groups: admins, edit: func(g *rig, w *watched) {
			g.b.Reader = listFails{g.c, unavailable}
			unseal(w)
		}, status: 409, code: "integrity-failed", says: "no manifest"},
		"a prefix of the session that holds nothing": {path: stream + "?prefix=" + otherPrefix, who: omar, groups: admins, status: 404, code: "not-found"},
		"a manifest and no signature at another prefix of the session, its own seal going": {path: stream + "?prefix=" + otherPrefix, who: omar, groups: admins,
			edit: func(g *rig, w *watched) {
				g.put(sessionIn(accessv1.RecordingStreaming))
				copyTo(w, otherPrefix, recording.ManifestKey)
			}, status: 409, code: "integrity-failed", says: "no signature"},
		"the manifest of a recording that does not verify": {path: manifestRoute, who: omar, groups: admins,
			edit: func(_ *rig, w *watched) {
				w.Rewrite(recording.ChunkKey(recPrefix, "typescript-0", 1), 0, []byte("HELLO "), nil)
			}, status: 409, code: "integrity-failed"},
		"an unknown stream": {path: "/api/v1/recordings/" + recUID + "/streams/audio-0", who: omar, groups: admins, status: 404, code: "no-stream"},
		"a chunk changed after the seal": {path: stream, who: omar, groups: admins,
			edit: func(_ *rig, w *watched) {
				w.Rewrite(recording.ChunkKey(recPrefix, "typescript-0", 1), 0, []byte("HELLO "), nil)
			}, status: 409, code: "integrity-failed"},
		"a chunk of another stream changed after the seal": {path: stream, who: omar, groups: admins,
			edit: func(_ *rig, w *watched) {
				w.Rewrite(recording.ChunkKey(recPrefix, "screen-0", 1), 0, []byte("4.size,1.0;"), nil)
			},
			status: 409, code: "integrity-failed"},
		"a chunk removed after the seal": {path: stream, who: omar, groups: admins,
			edit: func(_ *rig, w *watched) { w.Remove(recording.ChunkKey(recPrefix, "typescript-0", 2)) }, status: 409, code: "integrity-failed"},
		"a manifest that is not one": {path: stream, who: omar, groups: admins, edit: func(_ *rig, w *watched) { w.forged = []byte("{") },
			status: 409, code: "integrity-failed"},
		"a manifest over its bound, whole once cut at it": {path: stream, who: omar, groups: admins, edit: func(_ *rig, w *watched) {
			w.forged = append(storedManifest(t, w), bytes.Repeat([]byte(" "), maxManifest)...)
		}, status: 409, code: "integrity-failed"},
		"other sessions recorded beside it": {path: stream, who: omar, groups: admins, edit: func(g *rig, _ *watched) {
			g.put(recorded("s-0", "0d6b1f1f-0000-4c58-9d0c-5b0f6f0e3a10"), recorded("s-2", "0d6b1f1f-0000-4c58-9d0c-5b0f6f0e3a12"))
		}, status: 200, body: "hello world", events: 1},
		"the bucket does not answer": {path: stream, who: omar, groups: admins, edit: func(_ *rig, w *watched) { w.Fail = unavailable },
			status: 503, code: "unavailable"},
		"the bucket fails at the relist, after the verification": {path: stream, who: omar, groups: admins, edit: func(_ *rig, w *watched) {
			w.on = func(call string) {
				if call == "list typescript-0/" {
					w.Fail = unavailable
				}
			}
		}, status: 503, code: "unavailable"},
		"the bucket fails at the first chunk, the replay recorded": {path: stream, who: omar, groups: admins, edit: func(g *rig, w *watched) {
			w.on = func(call string) {
				sent := false
				g.set(func() { sent = slices.Contains(g.log, "send "+replayed) })
				if sent && strings.HasSuffix(call, ".chunk") {
					w.Fail = unavailable
				}
			}
		}, status: 503, code: "unavailable", events: 1},
		"no key to verify with": {path: stream, who: omar, groups: admins, edit: func(g *rig, _ *watched) { g.b.Verifier = nil },
			status: 503, code: "unavailable"},
		"no bucket": {path: stream, who: omar, groups: admins, edit: func(g *rig, _ *watched) { g.b.Store = nil }, status: 503, code: "unavailable"},
		"the replay cannot be recorded": {path: stream, who: omar, groups: admins,
			edit: func(g *rig, _ *watched) { g.ev.fail[replayed] = unavailable }, status: 503, code: "audit-unavailable"},
	} {
		t.Run(name, func(t *testing.T) {
			g, w := sealedRig(t, map[string][]string{"typescript-0": {"hello ", "world"}, "screen-0": {screen}}, c.seal)
			if c.edit != nil {
				c.edit(g, w)
			}
			status, code, body, err := g.read(t, c.path, c.who, c.groups, c.origin)
			if status != c.status || code != c.code || err != nil {
				t.Fatalf("%d %q (%v), want %d %q: %s", status, code, err, c.status, c.code, body)
			}
			if c.says != "" && !strings.Contains(body, c.says) {
				t.Fatalf("the refusal %s, want it to say %q", body, c.says)
			}
			if c.body != "" && (status == 200) != strings.Contains(body, c.body) || strings.HasPrefix(c.path, stream) && status == 200 && body != c.body {
				t.Fatalf("the body %q, want %q", body, c.body)
			}
			if c.path == manifestRoute && status == 200 { // the manifest answered is the one sealed, whole
				var got, want map[string]any
				if json.Unmarshal([]byte(body), &got) != nil || json.Unmarshal(storedManifest(t, w), &want) != nil || !reflect.DeepEqual(got, want) {
					t.Fatalf("the manifest %s, want %s", body, storedManifest(t, w))
				}
			}
			if status != 200 && (strings.Contains(body, "hello") || strings.Contains(body, "HELLO") || strings.Contains(body, `"subject":`)) {
				t.Fatalf("a refusal carries bytes of the recording or its manifest: %q", body)
			}
			if strings.Contains(body, unavailable.Error()) || strings.Contains(c.path, "?prefix=") && strings.Contains(body, "?prefix=") {
				t.Fatalf("the refusal tells the store's own error, or to give the ?prefix= given: %q", body)
			}
			sent := g.ev.data(replayed)
			if len(sent) != c.events {
				t.Fatalf("%d replay events, want %d", len(sent), c.events)
			}
			if c.code == "own-session" || c.code == "not-reviewer" {
				g.set(func() { // refused on the session, the bucket is not read; on the manifest as stored, no chunk is
					chunk := func(call string) bool { return strings.HasPrefix(call, "get ") && strings.HasSuffix(call, ".chunk") }
					if slices.ContainsFunc(g.log, func(call string) bool { return strings.HasPrefix(call, "get "+recording.RemovalRoot) }) {
						return // refused on the entry of a removed recording, the one thing read
					}
					if c.stored != slices.Contains(g.log, "get "+recording.ManifestKey) || !c.stored && len(g.log) != 0 || slices.ContainsFunc(g.log, chunk) {
						t.Errorf("a refused caller: the calls %q", g.log)
					}
				})
			}
			if c.events == 1 {
				delete(sent[0], "@id")
				want := map[string]any{"sessionUID": recUID, "namespace": "acme", "session": "s-1", "prefix": recPrefix, "stream": "typescript-0",
					"by": "omar.said@example.org", "clientAddress": "203.0.113.24", "live": false}
				if b1, _ := json.Marshal(sent[0]); string(b1) != string(must(json.Marshal(want))) {
					t.Fatalf("the replay event %s, want %v", b1, want)
				}
			}
		})
	}
}

func must(b []byte, _ error) []byte { return b }

// TestReplay_EventBeforeTheFirstByte: the stream's chunks are read only after
// the replay event is sent; its bytes are answered with their length, as bytes
// a browser neither keeps nor sniffs, and so is the manifest. A HEAD, which
// would carry no byte, is refused before the recording is read or the replay
// recorded.
func TestReplay_EventBeforeTheFirstByte(t *testing.T) {
	g, _ := replayRig(t)
	for _, path := range []string{"/api/v1/recordings/" + recUID, "/api/v1/recordings/" + recUID + "/streams/typescript-0"} {
		resp := g.requestAs(t, http.MethodHead, path, omar, admins, "")
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed || resp.Header.Get("Allow") != http.MethodGet {
			t.Fatalf("HEAD %s: %d, Allow %q", path, resp.StatusCode, resp.Header.Get("Allow"))
		}
	}
	g.set(func() {
		if len(g.log) != 0 || len(g.ev.sent) != 0 {
			t.Errorf("a HEAD read the bucket or sent an event: %q", g.log)
		}
	})
	resp := g.request(t, "/api/v1/recordings/"+recUID, omar, admins, "")
	_ = resp.Body.Close()
	if got := []string{resp.Header.Get("Cache-Control"), resp.Header.Get("X-Content-Type-Options")}; resp.StatusCode != 200 || !slices.Equal(got, []string{"no-store", "nosniff"}) {
		t.Fatalf("the manifest: %d, %q", resp.StatusCode, got)
	}
	resp = g.request(t, "/api/v1/recordings/"+recUID+"/streams/typescript-0", omar, admins, "")
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	h := resp.Header
	if got, want := []any{resp.StatusCode, string(body), err, resp.ContentLength, h.Get("Content-Type"), h.Get("Cache-Control"), h.Get("X-Content-Type-Options")},
		[]any{200, "hello world", error(nil), int64(len("hello ") + len("world")), "application/octet-stream", "no-store", "nosniff"}; !slices.Equal(got, want) {
		t.Fatalf("the answer %v, want %v", got, want)
	}
	want := []string{"list typescript-0/", "send " + replayed, "get typescript-0/00000001.chunk", "get typescript-0/00000002.chunk"}
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.log) < len(want) || !slices.Equal(g.log[len(g.log)-len(want):], want) || slices.Index(g.log, "send "+replayed) != len(g.log)-3 {
		t.Fatalf("the calls %q end not in %q", g.log, want)
	}
}

// TestReplay_SecondWriter: a writer that changes the bucket or the manifest
// while a replay is served never gets a changed byte or a refused reader
// through.
func TestReplay_SecondWriter(t *testing.T) {
	const stream = "/api/v1/recordings/" + recUID + "/streams/typescript-0"
	const relisted, firstRead = "list typescript-0/", "get typescript-0/00000001.chunk"
	ctx, zeros := context.Background(), strings.Repeat("0", 64)
	first, last, third := recording.ChunkKey(recPrefix, "typescript-0", 1), recording.ChunkKey(recPrefix, "typescript-0", 2), recording.ChunkKey(recPrefix, "typescript-0", 3)
	seed := recording.Seed(recUID, "typescript-0")
	afterFirst, _ := link(seed, "hello ")
	// Each row writes once: at the relist, after the verification and before
	// the replay event; or at the read of the first chunk once the event is sent
	// (the verification read it before). A refusal is answered before the first
	// byte; a change found after it cuts the stream short of its Content-Length.
	for name, c := range map[string]struct {
		at     string
		write  func(w *watched)
		status int
		body   string
	}{
		"the first chunk's bytes": {at: relisted, write: func(w *watched) { w.Rewrite(first, 0, []byte("HELLO "), nil) }, status: 409},
		"the first chunk's bytes and links, more bytes than the stream's": {at: relisted, write: func(w *watched) {
			_, meta := link(seed, "hello world, and more")
			w.Rewrite(first, 0, []byte("hello world, and more"), meta)
		}, status: 409},
		"a chunk added": {at: relisted, write: func(w *watched) { _ = w.Put(ctx, third, []byte("!"), nil, time.Time{}) }, status: 409},
		"the last chunk replaced by a third of the same bytes and links": {at: relisted, write: func(w *watched) {
			_, meta := link(afterFirst, "world")
			w.Remove(last)
			_ = w.Put(ctx, third, []byte("world"), meta, time.Time{})
		}, status: 200, body: "hello "},
		"the last chunk's bytes": {at: firstRead, write: func(w *watched) { w.Rewrite(last, 0, []byte("WORLD"), nil) }, status: 200, body: "hello "},
		"the last chunk's bytes and chain": {at: firstRead, write: func(w *watched) { w.Rewrite(last, 0, []byte("WORLD"), map[string]string{"chain": zeros}) },
			status: 200, body: "hello "},
		"the last chunk's bytes and links, as many bytes": {at: firstRead, write: func(w *watched) {
			_, meta := link(afterFirst, "WORLD")
			w.Rewrite(last, 0, []byte("WORLD"), meta)
		}, status: 200, body: "hello "},
		"the last chunk's previous link alone": {at: firstRead, write: func(w *watched) { w.Rewrite(last, 0, nil, map[string]string{"prev": zeros}) },
			status: 200, body: "hello "},
		"the bucket fails at the last chunk": {at: "get typescript-0/00000002.chunk", write: func(w *watched) { w.Fail = errors.New("connection refused") },
			status: 200, body: "hello "},
	} {
		t.Run(name, func(t *testing.T) {
			g, w := replayRig(t)
			var wrote atomic.Bool
			w.on = func(call string) {
				sent := false
				g.set(func() { sent = slices.Contains(g.log, "send "+replayed) })
				if call == c.at && (c.at == relisted || sent) && wrote.CompareAndSwap(false, true) {
					c.write(w)
				}
			}
			status, code, body, err := g.read(t, stream, omar, admins, "")
			switch {
			case !wrote.Load():
				t.Fatalf("the second writer never wrote: %d %q", status, body)
			case c.status == 409 && (status != 409 || code != "integrity-failed" || strings.Contains(strings.ToLower(body), "hello")):
				t.Fatalf("refused before the first byte: %d %q %q", status, code, body)
			case c.status == 200 && (status != 200 || body != c.body || err == nil):
				t.Fatalf("cut after %q: %d %q %v", c.body, status, body, err)
			}
		})
	}
	// the manifest read first names another subject; the one verified is jane's.
	// Her session is no longer kept, so only the manifest says whose it is.
	g, w := replayRig(t)
	_ = g.c.Delete(ctx, sealedSession())
	forged := map[string]any{}
	_ = json.Unmarshal(storedManifest(t, w), &forged)
	forged["subject"] = "someone.else@example.org"
	w.forged = must(json.Marshal(forged))
	if status, code, _, _ := g.read(t, stream+"?prefix="+recPrefix, jane, admins, ""); status != 403 || code != "own-session" || len(g.ev.data(replayed)) != 0 {
		t.Fatalf("a manifest read that names another subject: %d %q", status, code)
	}
}

// TestReplay_ChunkBound: a chunk over the bound the broker takes in is never
// served, though its chain holds and the recording verifies: it was not
// written by the broker.
func TestReplay_ChunkBound(t *testing.T) {
	for n, status := range map[int]int{MaxChunk: 200, MaxChunk + 1: 409} {
		g, _ := replayRigOf(t, strings.Repeat("x", n))
		got, code, body, err := g.read(t, "/api/v1/recordings/"+recUID+"/streams/typescript-0", omar, admins, "")
		if got != status || err != nil || status == 200 && len(body) != n || status == 409 && code != "integrity-failed" {
			t.Fatalf("a chunk of %d bytes: %d %q, %d bytes %v, want %d", n, got, code, len(body), err, status)
		}
	}
}

// TestReplay_InABrowser: the player page in a browser plays a screen stream to
// a reviewer, seeks in it and plays another stream chosen; the answer of a
// stream chosen and replaced before it arrived, bytes or a refusal, never
// touches the stream that plays; and the page refuses the subject with the
// broker's sentence.
func TestReplay_InABrowser(t *testing.T) {
	g, _ := sealedRig(t, map[string][]string{"typescript-0": {"hello ", "world"}, "screen-0": {screen}, "screen-1": {screen2}}, nil)
	g.b.Now = time.Now
	g.clk.now = time.Now() // the stand-in gate's tokens live a minute from now
	var who atomic.Value
	who.Store(omar)
	// held is the next read of screen-0, answered once released, as the person as.
	type held struct {
		as              string
		release, served chan struct{}
	}
	var hold atomic.Pointer[held]
	stop := make(chan struct{})
	gate := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		as := who.Load().(string)
		if h := hold.Load(); h != nil && strings.HasSuffix(r.URL.Path, "/streams/screen-0") && hold.CompareAndSwap(h, nil) {
			defer close(h.served)
			select {
			case <-h.release:
			case <-stop:
			}
			as = h.as
		}
		r.Header.Set("Authorization", "Bearer "+g.mint(as, admins, ""))
		g.b.ServeHTTP(w, r)
	}))
	t.Cleanup(gate.Close)
	t.Cleanup(func() { close(stop) }) // runs first: a read still held is answered
	g.b.Origin = gate.URL
	const view = `(function () { var $ = function (id) { return document.getElementById(id); };
		return [$('seek').max, $('time').textContent, $('play').disabled, $('seek').disabled, $('stream').hidden, $('stream').disabled,
			$('stream').options.length, $('display').childElementCount]; })()`
	const oneMinute, twoMinutes = "60000,0:00 / 1:00,false,false,false,false,2,1", "120000,0:00 / 2:00,false,false,false,false,2,1"
	p := browser(t, gate.URL+"/replay/"+recUID)
	p.state(t, "ready")
	if got := p.eval(t, view); got != oneMinute {
		t.Fatalf("ready: the range, the time, play and the range disabled, the streams hidden and disabled, their count, the screens: %q, want %q", got, oneMinute)
	}
	p.eval(t, `document.getElementById('play').click()`)
	p.state(t, "playing")
	p.eval(t, `document.getElementById('play').click()`)
	p.state(t, "paused")

	// Seek: the range moved to half the stream, the recording seeks there and the time says so.
	p.eval(t, `(function () { var s = document.getElementById('seek'); s.value = '30000'; s.dispatchEvent(new Event('input')); })()`)
	got := ""
	for deadline := time.Now().Add(15 * time.Second); got != "0:30 / 1:00" && time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		got = p.eval(t, `document.getElementById('time').textContent`)
	}
	if got != "0:30 / 1:00" {
		t.Fatalf("seeked to 30 s: the time %q", got)
	}

	// Each recording made from here counts its aborts: a recording replaced is aborted, not left parsing.
	p.eval(t, `(function () { var R = Guacamole.SessionRecording; window.aborted = 0;
		var S = function (b, a) { var r = new R(b, a), abort = r.abort;
			r.abort = function () { window.aborted++; return abort.apply(r, arguments); }; return r; };
		Guacamole.SessionRecording = Object.assign(S, R); })()`)

	// Choose a stream: the choice is closed while it loads, then the stream chosen plays.
	choose := `(function (name) { var s = document.getElementById('stream'); s.value = name; s.dispatchEvent(new Event('change')); })`
	if got := p.eval(t, choose+`('screen-1') || document.getElementById('stream').disabled`); got != "true" {
		t.Fatalf("the stream choice while screen-1 loads: disabled %q", got)
	}
	p.state(t, "ready")
	if got := p.eval(t, view); got != twoMinutes {
		t.Fatalf("screen-1 chosen: %q, want %q", got, twoMinutes)
	}

	// A stream chosen and replaced before its answer arrives: its late answer, the
	// bytes (for omar) or a refusal (for jane), is dropped and the stream that plays stays.
	reads := `performance.getEntriesByType('resource').filter(function (e) { return /\/streams\/screen-0$/.test(e.name); }).length`
	for _, as := range []string{omar, jane} {
		before := p.eval(t, reads)
		h := &held{as: as, release: make(chan struct{}), served: make(chan struct{})}
		hold.Store(h)
		p.eval(t, choose+`('screen-0'), `+choose+`('screen-1')`)
		p.state(t, "ready")
		if got := p.eval(t, view); got != twoMinutes {
			t.Fatalf("screen-0 replaced by screen-1 (%s): %q, want %q", as, got, twoMinutes)
		}
		close(h.release)
		select {
		case <-h.served:
		case <-time.After(10 * time.Second):
			t.Fatalf("the read of screen-0 (%s) never arrived at the gate", as)
		}
		for deadline := time.Now().Add(10 * time.Second); p.eval(t, reads) == before; time.Sleep(50 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("the late answer of screen-0 (%s) never reached the page", as)
			}
		}
		for end := time.Now().Add(time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
			if state, got := p.eval(t, `document.getElementById('state').textContent`), p.eval(t, view); state != "ready" || got != twoMinutes {
				t.Fatalf("the late answer of screen-0 (%s) touched the page: %q %q", as, state, got)
			}
		}
	}
	if got := p.eval(t, `window.aborted`); got != "2" {
		t.Fatalf("screen-1 replaced twice: %s aborts of the recording replaced, want 2", got)
	}
	var sent []map[string]any
	g.set(func() { sent = g.ev.data(replayed) })
	streams := []any{}
	for _, e := range sent {
		if e["by"] != omar {
			t.Fatalf("a replay event by %v", e["by"])
		}
		streams = append(streams, e["stream"])
	}
	if want := []any{"screen-0", "screen-1", "screen-1", "screen-0", "screen-1"}; !slices.Equal(streams, want) {
		t.Fatalf("the streams replayed %v, want %v", streams, want)
	}
	who.Store(jane)
	p.call(t, "Page.navigate", map[string]any{"url": gate.URL + "/replay/" + recUID})
	p.state(t, "refused: the recording is of your own session; no person replays their own")
	who.Store(omar)
	p.call(t, "Page.navigate", map[string]any{"url": gate.URL + "/replay/uid-x"})
	p.state(t, `refused: no recording of the session "uid-x"; for a session no longer kept, give its recording's ?prefix=`)
	if got := p.eval(t, `[document.getElementById('play').disabled, document.getElementById('display').childElementCount]`); got != "true,0" {
		t.Fatalf("refused: the play button disabled, the screen empty: %q", got)
	}

	// A recording kept longer than its session: the page passes its ?prefix= to the broker.
	if err := g.c.Delete(context.Background(), sealedSession()); err != nil {
		t.Fatal(err)
	}
	p.call(t, "Page.navigate", map[string]any{"url": gate.URL + "/replay/" + recUID + "?prefix=" + recPrefix})
	p.state(t, "ready")

	// The fixtures, each a recording of its own read by omar: no screen stream; one
	// screen stream, the choice hidden; a stream the library cannot parse; and a
	// stream cut after its first byte, which the page names in its own sentence.
	open := func(streams map[string][]string, on func(w *watched)) {
		f, fw := sealedRig(t, streams, nil)
		f.b.Now = time.Now
		f.clk.now = time.Now()
		if on != nil {
			on(fw)
		}
		fg := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			r.Header.Set("Authorization", "Bearer "+f.mint(omar, admins, ""))
			f.b.ServeHTTP(w, r)
		}))
		t.Cleanup(fg.Close)
		f.b.Origin = fg.URL
		p.call(t, "Page.navigate", map[string]any{"url": fg.URL + "/replay/" + recUID})
	}
	open(map[string][]string{"typescript-0": {"hello "}}, nil)
	p.state(t, "refused: the recording has no screen stream")
	open(map[string][]string{"screen-0": {screen}}, nil)
	p.state(t, "ready")
	if got, want := p.eval(t, view), "60000,0:00 / 1:00,false,false,true,false,1,1"; got != want {
		t.Fatalf("one screen stream: %q, want %q (the choice hidden)", got, want)
	}
	open(map[string][]string{}, nil) // a manifest without streams: the page's own sentence, never a fault of the script
	p.state(t, "refused: the recording has no screen stream")
	// The library's error on the stream that plays clears the screen and opens the choice again: the other stream plays.
	open(map[string][]string{"screen-0": {"x.size,1.0;"}, "screen-1": {screen}}, nil)
	got = ""
	for deadline := time.Now().Add(15 * time.Second); !strings.HasPrefix(got, "refused: the recording could not be played (") && time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		got = p.eval(t, `document.getElementById('state').textContent`)
	}
	if !strings.HasPrefix(got, "refused: the recording could not be played (") {
		t.Fatalf("a stream the library cannot parse: the page says %q", got)
	}
	if got, want := p.eval(t, `(function () { var $ = function (id) { return document.getElementById(id); };
		return [$('stream').hidden, $('stream').disabled, $('display').childElementCount, $('play').disabled]; })()`), "false,false,0,true"; got != want {
		t.Fatalf("the library refused screen-0: the choice hidden and disabled, the screens, play disabled: %q, want %q", got, want)
	}
	p.eval(t, choose+`('screen-1')`)
	p.state(t, "ready")
	if got := p.eval(t, view); got != oneMinute {
		t.Fatalf("screen-1 chosen after screen-0 refused: %q, want %q", got, oneMinute)
	}
	open(map[string][]string{"screen-0": {"4.size,1.0,3.640,3.480;4.sync,4.1000;", "4.sync,5.61000;"}}, func(w *watched) {
		w.on = func(call string) {
			if call == "list screen-0/" { // verified, then read: the first chunk is sent, the second no longer gives its chain
				w.Rewrite(recording.ChunkKey(recPrefix, "screen-0", 2), 0, []byte("4.sync,5.99999;"), nil)
			}
		}
	})
	p.state(t, "refused: the stream was cut before its end, so it is not played")
}
