package recording

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"strings"
	"time"
)

// Verify checks the recording under prefix (which ends with the session's
// UID and a slash) and gives its manifest. It reads the oldest version of
// each key, so a version written later over a chunk or the manifest changes
// nothing; a key that is not part of the recording, a signature that the
// transit key does not accept, a manifest with a field it does not know or
// whose Organization, creation day and session UID name another prefix, a
// signature of another key version than the manifest names, a chunk count,
// byte count or chain value that
// differs from the manifest, or a chunk whose chain metadata differs from
// the chain recomputed from the bytes is an *IntegrityError. Any other error
// (the store or OpenBao not answering) is returned as it is.
func Verify(ctx context.Context, st Store, v Verifier, prefix string) (*Manifest, error) {
	objs, err := st.List(ctx, prefix)
	if err != nil {
		return nil, err
	}
	l, err := parse(prefix, objs)
	if err != nil {
		return nil, err
	}
	if l.manifest == nil || l.sign == nil {
		return nil, broken("%s has no signed manifest", prefix)
	}
	b, _, err := read(ctx, st, *l.manifest, maxManifest)
	if err != nil {
		return nil, err
	}
	sig, _, err := read(ctx, st, *l.sign, maxSignature)
	if err != nil {
		return nil, err
	}
	switch ok, err := v.Verify(ctx, b, strings.TrimSpace(string(sig))); {
	case err != nil:
		return nil, err
	case !ok:
		return nil, broken("the transit key does not accept the signature of %s%s", prefix, ManifestKey)
	}
	m := &Manifest{}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(m); err != nil {
		return nil, broken("the manifest is not a manifest: %v", err)
	}
	// The manifest names its place: the Organization, the day the session was
	// created and its UID give the one prefix it may be read from, so a
	// recording copied whole under another Organization, day or session fails.
	place := ""
	if created, err := time.Parse(time.RFC3339, m.CreatedAt); err == nil {
		place, _ = Prefix(m.Organization, created, m.SessionUID)
	}
	if m.Schema != Schema || place == "" || place != prefix {
		return nil, broken("the manifest of schema %q names the place %q, not %s", m.Schema, place, prefix)
	}
	if v, _ := SignatureVersion(strings.TrimSpace(string(sig))); v != m.KeyVersion {
		return nil, broken("the signature is of key version %d, the manifest names %d", v, m.KeyVersion)
	}
	if len(m.Streams) != len(l.streams) {
		return nil, broken("the manifest names %d streams and the store holds %d", len(m.Streams), len(l.streams))
	}
	seen := map[string]bool{}
	for _, s := range m.Streams {
		chunks := l.streams[s.Name]
		if seen[s.Name] || int64(len(chunks)) != s.Chunks || s.Format != Format(s.Name) {
			return nil, broken("stream %s: the manifest says %d chunks of %s, the store holds %d", s.Name, s.Chunks, s.Format, len(chunks))
		}
		seen[s.Name] = true
		chain, size := Seed(m.SessionUID, s.Name), int64(0)
		for _, c := range chunks {
			if chain, size, err = check(ctx, st, c, chain, size); err != nil {
				return nil, err
			}
		}
		if hex.EncodeToString(chain[:]) != s.Chain || size != s.Bytes {
			return nil, broken("stream %s: the chunks give chain %x over %d bytes, the manifest says %s over %d", s.Name, chain, size, s.Chain, s.Bytes)
		}
	}
	return m, nil
}

// check streams one chunk through SHA-256 and gives the chain value after it.
func check(ctx context.Context, st Store, c Object, prev [32]byte, size int64) ([32]byte, int64, error) {
	body, meta, err := st.Get(ctx, c.Key, c.VersionID)
	if err != nil {
		return prev, size, err
	}
	defer func() { _ = body.Close() }()
	h := sha256.New()
	n, err := io.Copy(h, body)
	if err != nil {
		return prev, size, err
	}
	next := Next(prev, [32]byte(h.Sum(nil)))
	if meta["prev"] != hex.EncodeToString(prev[:]) || meta["chain"] != hex.EncodeToString(next[:]) {
		return prev, size, broken("the chunk %s carries chain %q after %q, its bytes give %x after %x", c.Key, meta["chain"], meta["prev"], next, prev)
	}
	return next, size + n, nil
}
