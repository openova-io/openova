package recording_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/core/controllers/access/internal/recording"
	"github.com/openova-io/openova/core/controllers/access/internal/recording/recordingtest"
)

const (
	uid    = "5b0f6f0e-6f1e-4c58-9d0c-0d6b1f1f3a11"
	prefix = "org/acme/2026/11/20/" + uid + "/"
	// The chain of "hello " then "world" on typescript-0, by sha256sum (chain_test.go).
	seedHex = "0e8a0b908b39d5328d0695a948508badd86994e9882f3301d9435b7dd5921717"
	c1Hex   = "da4a0b5fbede34b74a4510ce62f0a4ea6a13fef01b0daca6bafa98a9854305c6"
	c2Hex   = "a5df03b4ccc0cfdc7eac2a8cfe44c8ec886e73039144f5ddcc5664f9295a3840"
	// another is the UID of another session.
	another = "0d6b1f1f-0000-4c58-9d0c-5b0f6f0e3a11"
)

var (
	ctx    = context.Background()
	chunk  = time.Date(2027, 11, 21, 14, 0, 0, 0, time.UTC)
	retain = time.Date(2027, 11, 20, 15, 0, 0, 0, time.UTC)
)

// recorded is a store holding what the controller stores for one session:
// typescript-0 of two chunks and screen-0 of one.
func recorded(t *testing.T) *recordingtest.Store {
	t.Helper()
	st := &recordingtest.Store{}
	put := func(key, body, prev, chain string) {
		if err := st.Put(ctx, prefix+key, []byte(body), map[string]string{"chain": chain, "prev": prev}, chunk); err != nil {
			t.Fatal(err)
		}
	}
	put("typescript-0/00000001.chunk", "hello ", seedHex, c1Hex)
	put("typescript-0/00000002.chunk", "world", c1Hex, c2Hex)
	seed := recording.Seed(uid, "screen-0")
	next := recording.Next(seed, sha256.Sum256([]byte("4.size,1.0;")))
	put("screen-0/00000001.chunk", "4.size,1.0;", hex.EncodeToString(seed[:]), hex.EncodeToString(next[:]))
	return st
}

func session() recording.Manifest {
	return recording.Manifest{SessionUID: uid, Namespace: "acme", Organization: "acme", Session: "s-1", CreatedAt: "2026-11-20T09:00:00Z", KeyVersion: 1,
		Target: recording.Target{Name: "shell", Kind: "pod", DisplayName: "Shell"}, Subject: "jane.roe@example.org", EndReason: "user"}
}

// stored is what the recorder wrote, when it wrote what st holds now.
func stored(t *testing.T, st recording.Store) map[string]recording.Stored {
	t.Helper()
	s, err := recordingtest.Stored(ctx, st, prefix)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// built is the manifest Seal builds of m before its digest is recorded: Seal
// writes nothing and asks for the digest.
func built(t *testing.T, st *recordingtest.Store, sv recording.SignVerifier, m recording.Manifest) []byte {
	t.Helper()
	before := len(st.Versions(prefix + recording.ManifestKey))
	b, sig, err := recording.Seal(ctx, st, sv, prefix, "", stored(t, st), false, &m, retain)
	if !errors.Is(err, recording.ErrUnrecorded) || sig != "" || len(b) == 0 || len(st.Versions(prefix+recording.ManifestKey)) != before {
		t.Fatalf("a seal whose digest is not recorded: %v, %q, %d bytes", err, sig, len(b))
	}
	return b
}

// seal seals the recording as the controller does: the digest of the
// manifest built is recorded, then the manifest is written and signed.
func seal(t *testing.T, st *recordingtest.Store, sv recording.SignVerifier) ([]byte, string) {
	t.Helper()
	m := session()
	b, sig, err := recording.Seal(ctx, st, sv, prefix, recording.Digest(built(t, st, sv, session())), stored(t, st), false, &m, retain)
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	return b, sig
}

func TestSeal(t *testing.T) {
	st, signer := recorded(t), recordingtest.NewSigner()
	b, sig := seal(t, st, signer)
	m := session()
	again, sig2, err := recording.Seal(ctx, st, signer, prefix, recording.Digest(b), stored(t, st), false, &m, retain)
	if err != nil || !bytes.Equal(again, b) || sig2 != sig {
		t.Fatalf("sealed again: %v, %q", err, sig2)
	}
	for _, key := range []string{recording.ManifestKey, recording.SignatureKey} {
		v := st.Versions(prefix + key)
		if len(v) != 1 || !v[0].RetainUntil.Equal(retain) {
			t.Errorf("%s: %d versions, the first retained until %v; want one, until %v", key, len(v), v, retain)
		}
	}
	if got := string(st.Versions(prefix + recording.SignatureKey)[0].Body); got != sig+"\n" || !strings.HasPrefix(sig, "vault:v1:") {
		t.Errorf("manifest.sig is %q, the signature %q", got, sig)
	}
	if string(st.Versions(prefix + recording.ManifestKey)[0].Body) != string(b) {
		t.Error("manifest.json is not the bytes signed")
	}
	if ok, _ := signer.Verify(ctx, b, sig); !ok {
		t.Error("the signature is not of the manifest")
	}
	screen := st.Versions(prefix + "screen-0/00000001.chunk")[0].Meta["chain"]
	want := []recording.Stream{{Name: "screen-0", Format: "guacamole-protocol", Chunks: 1, Bytes: 11, Chain: screen},
		{Name: "typescript-0", Format: "typescript", Chunks: 2, Bytes: 11, Chain: c2Hex}}
	if !slices.Equal(m.Streams, want) || len(screen) != 64 || m.Schema != recording.Schema || m.RetainUntil != "2027-11-20T15:00:00Z" ||
		m.KeyVersion != 1 || m.CreatedAt != "2026-11-20T09:00:00Z" {
		t.Errorf("sealed manifest %+v", m)
	}
}

// A seal cut short after the manifest was stored completes with that
// manifest, even when the session's objects changed in between.
func TestSealResumes(t *testing.T) {
	st, signer := recorded(t), recordingtest.NewSigner()
	digest := recording.Digest(built(t, st, signer, session()))
	signer.Fail = errors.New("openbao is down")
	m := session()
	if _, _, err := recording.Seal(ctx, st, signer, prefix, digest, stored(t, st), false, &m, retain); err == nil {
		t.Fatal("a seal without a signature succeeded")
	}
	first := st.Versions(prefix + recording.ManifestKey)
	signer.Fail = nil
	m = session()
	m.Target.DisplayName = "Renamed"
	b, _, err := recording.Seal(ctx, st, signer, prefix, digest, stored(t, st), false, &m, retain.Add(time.Hour))
	if err != nil || len(first) != 1 || string(b) != string(first[0].Body) || m.Target.DisplayName != "Shell" {
		t.Fatalf("resumed seal: %v, %q, kept %+v", err, b, m.Target)
	}
	if _, err := recording.Verify(ctx, st, signer, prefix); err != nil {
		t.Fatalf("the resumed seal does not verify: %v", err)
	}
}

// ring signs with the test key and verifies with its public key as versions 1
// and 2, so a signature of the right key under another version verifies.
type ring struct {
	*recordingtest.Signer
	keys recording.PublicKeys
}

func (r ring) Verify(ctx context.Context, data []byte, sig string) (bool, error) {
	return r.keys.Verify(ctx, data, sig)
}

// A manifest or a signature in the store that the seal did not write is a
// tampered recording: nothing is signed and nothing is returned.
func TestSealTampered(t *testing.T) {
	signer := recordingtest.NewSigner()
	pub := signer.Key.Public().(ed25519.PublicKey)
	r := ring{signer, recording.PublicKeys{1: pub, 2: pub}}
	other := &recordingtest.Signer{Key: ed25519.NewKeyFromSeed(bytes.Repeat([]byte{9}, ed25519.SeedSize))}
	mallory := session()
	mallory.Subject = "mallory@example.org"
	for name, c := range map[string]struct {
		manifest bool // the genuine manifest is planted, not mallory's
		sig      func(b []byte) string
		digest   bool // the genuine digest was recorded
	}{
		"another person's manifest, no digest recorded": {},
		"another person's manifest":                     {digest: true},
		"a signature planted":                           {manifest: true, digest: true, sig: func([]byte) string { return "vault:v1:AAAA" }},
		"a signature of another key": {manifest: true, digest: true, sig: func(b []byte) string {
			s, _ := other.Sign(ctx, b)
			return s
		}},
		"a signature of another key version": {manifest: true, digest: true, sig: func(b []byte) string {
			s, _ := signer.Sign(ctx, b)
			return "vault:v2:" + strings.TrimPrefix(s, "vault:v1:")
		}},
	} {
		st := recorded(t)
		b, mb := built(t, st, r, session()), built(t, st, r, mallory)
		digest := ""
		if c.digest {
			digest = recording.Digest(b)
		}
		planted := mb
		if c.manifest {
			planted = b
		}
		_ = st.Put(ctx, prefix+recording.ManifestKey, planted, nil, retain)
		sigs := 0
		if c.sig != nil {
			_ = st.Put(ctx, prefix+recording.SignatureKey, []byte(c.sig(b)+"\n"), nil, retain)
			sigs = 1
		}
		m := session()
		got, sig, err := recording.Seal(ctx, st, r, prefix, digest, stored(t, st), false, &m, retain)
		var ie *recording.IntegrityError
		if !errors.As(err, &ie) || !ie.Tampered || got != nil || sig != "" || len(st.Versions(prefix+recording.SignatureKey)) != sigs {
			t.Errorf("%s: %v, %q, %d signatures", name, err, sig, len(st.Versions(prefix+recording.SignatureKey)))
		}
	}

	// A transit key that signs with another version than the manifest names
	// stores no signature.
	st, m := recorded(t), session()
	m.KeyVersion = 2
	digest := recording.Digest(built(t, st, r, m))
	if _, _, err := recording.Seal(ctx, st, r, prefix, digest, stored(t, st), false, &m, retain); err == nil || len(st.Versions(prefix+recording.SignatureKey)) != 0 {
		t.Errorf("signed with version 1 for a manifest of version 2: %v", err)
	}
}

func TestSealRefuses(t *testing.T) {
	for name, change := range map[string]func(*recordingtest.Store){
		"a gap": func(st *recordingtest.Store) { st.Remove(prefix + "typescript-0/00000001.chunk") },
		"no chain value": func(st *recordingtest.Store) {
			st.Rewrite(prefix+"typescript-0/00000002.chunk", 0, nil, map[string]string{"chain": ""})
		},
		"a stray key": func(st *recordingtest.Store) { _ = st.Put(ctx, prefix+"notes.txt", []byte("x"), nil, chunk) },
		"a stray stream": func(st *recordingtest.Store) {
			_ = st.Put(ctx, prefix+"audio-0/00000001.chunk", []byte("x"), nil, chunk)
		},
		"a short sequence": func(st *recordingtest.Store) { _ = st.Put(ctx, prefix+"screen-0/1.chunk", []byte("x"), nil, chunk) },
	} {
		st := recorded(t)
		wrote := stored(t, st)
		change(st)
		m := session()
		var ie *recording.IntegrityError
		if _, _, err := recording.Seal(ctx, st, recordingtest.NewSigner(), prefix, "", wrote, false, &m, retain); !errors.As(err, &ie) {
			t.Errorf("%s: sealed (%v)", name, err)
		}
		if len(st.Versions(prefix+recording.ManifestKey)) != 0 {
			t.Errorf("%s: a manifest was stored", name)
		}
	}
}

// link puts a chunk whose chain value fits the one before it.
func link(t *testing.T, st *recordingtest.Store, stream string, seq int, prev [32]byte, body string) [32]byte {
	t.Helper()
	next := recording.Next(prev, sha256.Sum256([]byte(body)))
	if err := st.Put(ctx, recording.ChunkKey(prefix, stream, seq), []byte(body),
		map[string]string{"prev": hex.EncodeToString(prev[:]), "chain": hex.EncodeToString(next[:])}, chunk); err != nil {
		t.Fatal(err)
	}
	return next
}

// A recording is sealed over what the recorder wrote and nothing else: what is
// in the store is read, and a content that differs, though its own chain fits,
// or a chunk the recorder cannot have written ends the seal for good. After an
// exact count one chunk is taken, its answer was lost on the way; after a count
// that may be behind every chunk whose chain runs on from it is.
func TestSealHoldsTheRecordersContent(t *testing.T) {
	const stream = "typescript-0"
	seed := recording.Seed(uid, stream)
	first := recording.Next(seed, sha256.Sum256([]byte("hello ")))
	second := recording.Next(first, sha256.Sum256([]byte("world")))
	wrote := func(n, bytes int64, chain [32]byte) recording.Stored {
		return recording.Stored{Chunks: n, Bytes: bytes, Chain: hex.EncodeToString(chain[:])}
	}
	two := wrote(2, 11, second)
	last, exact := two, two
	last.Final, exact.Exact = true, true
	for name, c := range map[string]struct {
		bodies []string // the chunks in the store, each chained to the one before it
		wrote  map[string]recording.Stored
		final  bool
		sealed int64 // the chunks of the manifest, 0 when the seal is refused
	}{
		"as written":                       {bodies: []string{"hello ", "world"}, wrote: map[string]recording.Stored{stream: two}, final: true, sealed: 2},
		"the last chunk differs":           {bodies: []string{"hello ", "wOrld"}, wrote: map[string]recording.Stored{stream: two}},
		"the first chunk differs":          {bodies: []string{"hellO ", "world"}, wrote: map[string]recording.Stored{stream: two}},
		"an acknowledged chunk differs":    {bodies: []string{"hellO ", "world"}, wrote: map[string]recording.Stored{stream: wrote(1, 6, first)}},
		"its last answer lost":             {bodies: []string{"hello ", "world"}, wrote: map[string]recording.Stored{stream: wrote(1, 6, first)}, sealed: 2},
		"its only answer lost":             {bodies: []string{"hello "}, sealed: 1},
		"a stream not counted yet":         {bodies: []string{"hello ", "world"}, sealed: 2},
		"the count two chunks behind":      {bodies: []string{"hello ", "world", "!", "!"}, wrote: map[string]recording.Stored{stream: two}, sealed: 4},
		"behind, the last counted differs": {bodies: []string{"hello ", "wOrld", "!", "!"}, wrote: map[string]recording.Stored{stream: two}},
		"one chunk after an exact count":   {bodies: []string{"hello ", "world", "!"}, wrote: map[string]recording.Stored{stream: exact}, sealed: 3},
		"two chunks after an exact count":  {bodies: []string{"hello ", "world", "!", "!"}, wrote: map[string]recording.Stored{stream: exact}},
		"a chunk after the stream's end":   {bodies: []string{"hello ", "world", "!"}, wrote: map[string]recording.Stored{stream: last}},
		"a chunk after the recorder's end": {bodies: []string{"hello ", "world", "!"}, wrote: map[string]recording.Stored{stream: two}, final: true},
		"a stream the recorder never had":  {bodies: []string{"hello "}, final: true},
	} {
		t.Run(name, func(t *testing.T) {
			st, prev := &recordingtest.Store{}, seed
			for i, b := range c.bodies {
				prev = link(t, st, stream, i+1, prev, b)
			}
			m := session()
			b, _, err := recording.Seal(ctx, st, recordingtest.NewSigner(), prefix, "", c.wrote, c.final, &m, retain)
			var ie *recording.IntegrityError
			switch {
			case c.sealed > 0:
				if !errors.Is(err, recording.ErrUnrecorded) || len(b) == 0 || len(m.Streams) != 1 || m.Streams[0].Chunks != c.sealed {
					t.Fatalf("not sealed: %v, %+v", err, m.Streams)
				}
			case !errors.As(err, &ie) || ie.Short || ie.Tampered || b != nil:
				t.Fatalf("not refused for good: %v", err)
			}
		})
	}
}

func TestVerify(t *testing.T) {
	valid := map[string]func(*recordingtest.Store){
		"as sealed": func(*recordingtest.Store) {},
		"a chunk written over": func(st *recordingtest.Store) {
			_ = st.Put(ctx, prefix+"typescript-0/00000001.chunk", []byte("HELLO "), map[string]string{"chain": c1Hex, "prev": seedHex}, chunk)
		},
		"the manifest written over": func(st *recordingtest.Store) {
			_ = st.Put(ctx, prefix+recording.ManifestKey, []byte("{}"), nil, retain)
		},
		"a delete marker": func(st *recordingtest.Store) { st.MarkDeleted(prefix + "typescript-0/00000002.chunk") },
	}
	broken := map[string]func(*recordingtest.Store){
		"a byte changed": func(st *recordingtest.Store) {
			st.Rewrite(prefix+"typescript-0/00000002.chunk", 0, []byte("w0rld"), nil)
		},
		"a chunk missing":     func(st *recordingtest.Store) { st.Remove(prefix + "typescript-0/00000001.chunk") },
		"the last chunk gone": func(st *recordingtest.Store) { st.Remove(prefix + "typescript-0/00000002.chunk") },
		"a chunk added":       func(st *recordingtest.Store) { _ = st.Put(ctx, prefix+"typescript-0/00000003.chunk", nil, nil, chunk) },
		"a stream added":      func(st *recordingtest.Store) { _ = st.Put(ctx, prefix+"screen-1/00000001.chunk", nil, nil, chunk) },
		"a stray key":         func(st *recordingtest.Store) { _ = st.Put(ctx, prefix+"notes.txt", nil, nil, chunk) },
		"chain metadata": func(st *recordingtest.Store) {
			st.Rewrite(prefix+"typescript-0/00000001.chunk", 0, nil, map[string]string{"chain": c2Hex})
		},
		"prev metadata": func(st *recordingtest.Store) {
			st.Rewrite(prefix+"typescript-0/00000002.chunk", 0, nil, map[string]string{"prev": seedHex})
		},
		"the signature": func(st *recordingtest.Store) {
			st.Rewrite(prefix+recording.SignatureKey, 0, []byte("vault:v1:AAAA\n"), nil)
		},
		"the manifest": func(st *recordingtest.Store) {
			b := st.Versions(prefix + recording.ManifestKey)[0].Body
			st.Rewrite(prefix+recording.ManifestKey, 0, []byte(strings.Replace(string(b), `"bytes": 11`, `"bytes": 12`, 1)), nil)
		},
		"no manifest":  func(st *recordingtest.Store) { st.Remove(prefix + recording.ManifestKey) },
		"no signature": func(st *recordingtest.Store) { st.Remove(prefix + recording.SignatureKey) },
	}
	for name, change := range valid {
		st, signer := recorded(t), recordingtest.NewSigner()
		seal(t, st, signer)
		change(st)
		m, err := recording.Verify(ctx, st, signer, prefix)
		if err != nil || m.SessionUID != uid || len(m.Streams) != 2 || m.Streams[1].Chain != c2Hex || m.Streams[1].Bytes != 11 {
			t.Errorf("%s: %v %+v", name, err, m)
		}
	}
	for name, change := range broken {
		st, signer := recorded(t), recordingtest.NewSigner()
		seal(t, st, signer)
		change(st)
		var ie *recording.IntegrityError
		if _, err := recording.Verify(ctx, st, signer, prefix); !errors.As(err, &ie) || !strings.HasPrefix(err.Error(), "integrity-failed: ") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A sealed recording copied whole under the prefix of another session, another
// Organization, another day or the platform is not a recording of that place:
// the manifest names its own.
func TestVerifyCopy(t *testing.T) {
	st, signer := recorded(t), recordingtest.NewSigner()
	seal(t, st, signer)
	keys := st.Keys()
	for _, other := range []string{
		"org/acme/2026/11/20/" + another + "/",
		"org/evil/2026/11/20/" + uid + "/",
		"org/acme/2026/11/21/" + uid + "/",
		"platform/2026/11/20/" + uid + "/",
	} {
		for _, key := range keys {
			v := st.Versions(key)[0]
			_ = st.Put(ctx, other+strings.TrimPrefix(key, prefix), v.Body, v.Meta, v.RetainUntil)
		}
		var ie *recording.IntegrityError
		if _, err := recording.Verify(ctx, st, signer, other); !errors.As(err, &ie) {
			t.Errorf("a copy under %s verifies: %v", other, err)
		}
	}
	if _, err := recording.Verify(ctx, st, signer, prefix); err != nil {
		t.Errorf("the recording in its own place: %v", err)
	}
}

// A manifest signed by any key but the transit key is not accepted, even when
// the manifest and every chunk are as recorded: an edited manifest re-signed
// by a key the writer holds must not pass.
func TestVerifyOtherKey(t *testing.T) {
	st := recorded(t)
	other := &recordingtest.Signer{Key: ed25519.NewKeyFromSeed(bytes.Repeat([]byte{9}, ed25519.SeedSize))}
	seal(t, st, other)
	var ie *recording.IntegrityError
	if _, err := recording.Verify(ctx, st, recordingtest.NewSigner(), prefix); !errors.As(err, &ie) || !strings.Contains(err.Error(), "signature") {
		t.Fatalf("a manifest signed by another key verifies: %v", err)
	}
	if _, err := recording.Verify(ctx, st, other, prefix); err != nil {
		t.Fatalf("the same recording under its own key: %v", err)
	}
}

// A manifest the transit key did sign is still checked against the chunks and
// its place: a chain or byte count they do not give, one stream named twice in
// place of another, another Organization, day, session, key version or schema,
// or a field the manifest does not have, is refused. "as signed" proves the
// re-signing itself verifies.
func TestVerifySignedManifest(t *testing.T) {
	for name, edit := range map[string]func(*recording.Manifest){
		"as signed":            func(*recording.Manifest) {},
		"another chain":        func(m *recording.Manifest) { m.Streams[1].Chain = c1Hex },
		"another size":         func(m *recording.Manifest) { m.Streams[1].Bytes++ },
		"a stream twice":       func(m *recording.Manifest) { m.Streams[0] = m.Streams[1] },
		"another Organization": func(m *recording.Manifest) { m.Organization = "evil" },
		"another day":          func(m *recording.Manifest) { m.CreatedAt = "2026-11-21T09:00:00Z" },
		"no creation time":     func(m *recording.Manifest) { m.CreatedAt = "" },
		"another session":      func(m *recording.Manifest) { m.SessionUID = another },
		"another key version":  func(m *recording.Manifest) { m.KeyVersion = 2 },
		"another schema":       func(m *recording.Manifest) { m.Schema = "openova.io/access-recording/v2" },
		"an unknown field":     nil,
	} {
		st, signer := recorded(t), recordingtest.NewSigner()
		b, _ := seal(t, st, signer)
		nb := bytes.Replace(b, []byte("{\n"), []byte("{\n  \"extra\": \"x\",\n"), 1)
		if edit != nil {
			var m recording.Manifest
			if err := json.Unmarshal(b, &m); err != nil {
				t.Fatal(err)
			}
			edit(&m)
			var err error
			if nb, err = m.Bytes(); err != nil {
				t.Fatal(err)
			}
		}
		sig, err := signer.Sign(ctx, nb)
		if err != nil {
			t.Fatal(err)
		}
		st.Rewrite(prefix+recording.ManifestKey, 0, nb, nil)
		st.Rewrite(prefix+recording.SignatureKey, 0, []byte(sig+"\n"), nil)
		var ie *recording.IntegrityError
		if _, err := recording.Verify(ctx, st, signer, prefix); (name == "as signed") != (err == nil) || err != nil && !errors.As(err, &ie) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// The store or OpenBao not answering is not a finding about the recording.
func TestVerifyErrors(t *testing.T) {
	st, signer := recorded(t), recordingtest.NewSigner()
	seal(t, st, signer)
	down := errors.New("connection refused")
	var ie *recording.IntegrityError
	signer.Fail = down
	if _, err := recording.Verify(ctx, st, signer, prefix); !errors.Is(err, down) || errors.As(err, &ie) {
		t.Errorf("verifier down: %v", err)
	}
	signer.Fail, st.Fail = nil, down
	if _, err := recording.Verify(ctx, st, signer, prefix); !errors.Is(err, down) || errors.As(err, &ie) {
		t.Errorf("store down: %v", err)
	}
}
