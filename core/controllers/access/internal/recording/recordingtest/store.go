// Package recordingtest is an in-memory recording store that keeps every
// version of a key, as a versioned bucket does, and an ed25519 signer that
// writes signatures in the transit engine's form, for the tests of the
// packages that keep recordings.
package recordingtest

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"fmt"
	"io"
	"maps"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/openova-io/openova/core/controllers/access/internal/recording"
)

// Version is one version of a key; a delete marker has no body.
type Version struct {
	ID           string
	Body         []byte
	Meta         map[string]string
	RetainUntil  time.Time
	DeleteMarker bool
}

// Store is a versioned bucket. Fail, while set, is the answer of every call.
// Listed, while set, changes what a list answers: a store whose filer restarts
// gives an empty or a short list and no error.
// With a clock (Now) it refuses a lock that ends in the past, as S3 does.
// Kept, while set, is the answer of every Delete that no lock refuses.
type Store struct {
	mu       sync.Mutex
	versions map[string][]Version // oldest first
	n        int
	Fail     error
	Listed   func([]recording.Object) []recording.Object
	Now      func() time.Time
	Kept     error
}

func (s *Store) add(key string, v Version) {
	if s.versions == nil {
		s.versions = map[string][]Version{}
	}
	s.n++
	v.ID = fmt.Sprintf("v%d", s.n)
	s.versions[key] = append(s.versions[key], v)
}

// Put adds a version; the metadata names are kept in lower case, as S3 gives them back.
func (s *Store) Put(_ context.Context, key string, body []byte, meta map[string]string, retainUntil time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Fail != nil {
		return s.Fail
	}
	if s.Now != nil && !retainUntil.After(s.Now()) {
		return fmt.Errorf("InvalidRequest: the retain until date %s is not in the future", retainUntil.UTC().Format(time.RFC3339))
	}
	m := map[string]string{}
	for k, v := range meta {
		m[strings.ToLower(k)] = v
	}
	s.add(key, Version{Body: bytes.Clone(body), Meta: m, RetainUntil: retainUntil})
	return nil
}

// List gives the oldest version of each key that is not a delete marker.
func (s *Store) List(_ context.Context, prefix string) ([]recording.Object, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Fail != nil {
		return nil, s.Fail
	}
	var out []recording.Object
	for key, vs := range s.versions {
		for _, v := range vs {
			if strings.HasPrefix(key, prefix) && !v.DeleteMarker {
				out = append(out, recording.Object{Key: key, VersionID: v.ID, Size: int64(len(v.Body))})
				break
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	if s.Listed != nil {
		out = s.Listed(out)
	}
	return out, nil
}

// ListVersions gives every version of the keys, delete markers too.
func (s *Store) ListVersions(_ context.Context, prefix string) ([]recording.Object, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Fail != nil {
		return nil, s.Fail
	}
	var out []recording.Object
	for key, vs := range s.versions {
		for _, v := range vs {
			if strings.HasPrefix(key, prefix) {
				out = append(out, recording.Object{Key: key, VersionID: v.ID, Size: int64(len(v.Body))})
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	if s.Listed != nil {
		out = s.Listed(out)
	}
	return out, nil
}

// Delete removes one version; while its lock holds it is refused, as a lock
// in compliance mode refuses everybody.
func (s *Store) Delete(_ context.Context, key, versionID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	if s.Now != nil {
		now = s.Now()
	}
	for i, v := range s.versions[key] {
		switch {
		case s.Fail != nil:
			return s.Fail
		case v.ID != versionID:
			continue
		case v.RetainUntil.After(now):
			return fmt.Errorf("AccessDenied: %s is locked until %s", key, v.RetainUntil.UTC().Format(time.RFC3339))
		case s.Kept != nil:
			return s.Kept
		}
		if s.versions[key] = append(s.versions[key][:i:i], s.versions[key][i+1:]...); len(s.versions[key]) == 0 {
			delete(s.versions, key)
		}
		return nil
	}
	return s.Fail // a version that is not there is deleted, as S3 answers
}

// Get reads one version, the newest when versionID is empty.
func (s *Store) Get(_ context.Context, key, versionID string) (io.ReadCloser, map[string]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Fail != nil {
		return nil, nil, s.Fail
	}
	all := s.versions[key]
	if versionID == "" {
		if len(all) == 0 || all[len(all)-1].DeleteMarker {
			return nil, nil, fmt.Errorf("%w %s", recording.ErrNoObject, key)
		}
		versionID = all[len(all)-1].ID
	}
	for _, v := range all {
		if v.ID == versionID && !v.DeleteMarker {
			return io.NopCloser(bytes.NewReader(v.Body)), maps.Clone(v.Meta), nil
		}
	}
	return nil, nil, fmt.Errorf("%s has no version %s", key, versionID)
}

// Versions are the versions of a key, oldest first.
func (s *Store) Versions(key string) []Version {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Version(nil), s.versions[key]...)
}

// Keys are the keys with at least one version.
func (s *Store) Keys() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.versions))
	for k := range s.versions {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Rewrite changes the bytes of a stored version in place, which a lock
// forbids: the tests use it to stand for a store that did not keep its lock.
func (s *Store) Rewrite(key string, version int, body []byte, meta map[string]string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v := &s.versions[key][version]
	if body != nil {
		v.Body = bytes.Clone(body)
	}
	maps.Copy(v.Meta, meta)
}

// Remove drops every version of a key, which a lock forbids.
func (s *Store) Remove(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.versions, key)
}

// MarkDeleted adds a delete marker over a key, which a versioned bucket allows.
func (s *Store) MarkDeleted(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.add(key, Version{DeleteMarker: true})
}

// Signer signs as the transit key does: "vault:v1:" and the base64 of the
// ed25519 signature. Fail, while set, is the answer of every call.
type Signer struct {
	Key  ed25519.PrivateKey
	Fail error
}

// NewSigner is a signer with a fixed key.
func NewSigner() *Signer {
	return &Signer{Key: ed25519.NewKeyFromSeed(bytes.Repeat([]byte{7}, ed25519.SeedSize))}
}

// Sign signs data.
func (s *Signer) Sign(_ context.Context, data []byte) (string, error) {
	if s.Fail != nil {
		return "", s.Fail
	}
	return "vault:v1:" + base64.StdEncoding.EncodeToString(ed25519.Sign(s.Key, data)), nil
}

// Verify checks a signature of Sign.
func (s *Signer) Verify(_ context.Context, data []byte, signature string) (bool, error) {
	if s.Fail != nil {
		return false, s.Fail
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(signature, "vault:v1:"))
	return err == nil && strings.HasPrefix(signature, "vault:v1:") && ed25519.Verify(s.Key.Public().(ed25519.PublicKey), data, raw), nil
}
