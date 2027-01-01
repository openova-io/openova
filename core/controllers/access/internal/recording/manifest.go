package recording

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Schema names the manifest's format.
const Schema = "openova.io/access-recording/v1"

// The largest manifest and signature a reader accepts.
const (
	maxManifest  = 1 << 20
	maxSignature = 4 << 10
)

// Manifest says what a session was and which streams it recorded. Every
// field is written; organization, grant and breakGlassReason may be empty,
// and an empty list is written as []. CreatedAt is the instant the session was
// created, in RFC 3339 UTC: with Organization and SessionUID it names the
// prefix the recording belongs under (Prefix). KeyVersion is the version of
// the transit key that signs it, the one its signature names.
type Manifest struct {
	Schema           string     `json:"schema"`
	SessionUID       string     `json:"sessionUID"`
	Namespace        string     `json:"namespace"`
	Organization     string     `json:"organization"`
	Session          string     `json:"session"`
	Target           Target     `json:"target"`
	Grant            string     `json:"grant"`
	Approvals        []Approval `json:"approvals"`
	Subject          string     `json:"subject"`
	Account          string     `json:"account"`
	CredentialID     string     `json:"credentialID"`
	CreatedAt        string     `json:"createdAt"`
	BreakGlassReason string     `json:"breakGlassReason"`
	ClientAddress    string     `json:"clientAddress"`
	StartedAt        string     `json:"startedAt"`
	EndedAt          string     `json:"endedAt"`
	EndReason        string     `json:"endReason"`
	Controls         Controls   `json:"controls"`
	ReviewerGroups   []string   `json:"reviewerGroups"`
	RetainUntil      string     `json:"retainUntil"`
	KeyVersion       int        `json:"keyVersion"`
	Sovereign        string     `json:"sovereign"`
	Region           string     `json:"region"`
	Streams          []Stream   `json:"streams"`
}

// Target is the target the session entered.
type Target struct {
	Name        string `json:"name"`
	Kind        string `json:"kind"`
	DisplayName string `json:"displayName"`
}

// Approval is one approval of the session's grant.
type Approval struct {
	By string `json:"by"`
	At string `json:"at"`
}

// Controls are the session's controls, as copied into it at creation.
type Controls struct {
	Keystrokes     bool `json:"keystrokes"`
	ClipboardCopy  bool `json:"clipboardCopy"`
	ClipboardPaste bool `json:"clipboardPaste"`
}

// Stream is one recorded stream: its chunks, their bytes and the chain value
// after the last chunk, in hex.
type Stream struct {
	Name   string `json:"name"`
	Format string `json:"format"`
	Chunks int64  `json:"chunks"`
	Bytes  int64  `json:"bytes"`
	Chain  string `json:"chain"`
}

// Bytes is the manifest as signed: keys sorted, two-space indent, a newline
// at the end, and no HTML escaping, so one manifest has one byte form.
func (m Manifest) Bytes() ([]byte, error) {
	if m.ReviewerGroups == nil {
		m.ReviewerGroups = []string{}
	}
	if m.Approvals == nil {
		m.Approvals = []Approval{}
	}
	if m.Streams == nil {
		m.Streams = []Stream{}
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// Signer signs a manifest with the transit key; Verifier checks a signature.
type Signer interface {
	Sign(ctx context.Context, data []byte) (string, error)
}

// Verifier checks a signature made by Signer.
type Verifier interface {
	Verify(ctx context.Context, data []byte, signature string) (bool, error)
}

// SignVerifier signs a manifest and checks a signature found in the store.
type SignVerifier interface {
	Signer
	Verifier
}

// IntegrityError says a recording is not what its manifest and chain say.
// Tampered says the store holds a manifest or a signature the seal did not
// write. Short says the store's list lacks a chunk: a list alone proves no
// loss, as a store that restarts may answer one empty or short and no error,
// so only a later list decides.
type IntegrityError struct {
	Detail   string
	Tampered bool
	Short    bool
}

func (e *IntegrityError) Error() string { return "integrity-failed: " + e.Detail }

func broken(format string, a ...any) error { return &IntegrityError{Detail: fmt.Sprintf(format, a...)} }

func tampered(format string, a ...any) error {
	return &IntegrityError{Detail: "tampered: " + fmt.Sprintf(format, a...), Tampered: true}
}

func short(format string, a ...any) error {
	return &IntegrityError{Detail: fmt.Sprintf(format, a...), Short: true}
}

// ErrUnrecorded says the manifest Seal built is not the one whose digest the
// caller recorded: the caller records Digest of the bytes Seal gave and
// seals again. Nothing was written.
var ErrUnrecorded = errors.New("the digest of the manifest built is not recorded yet")

// ErrNothingRecorded says the store lists no chunk and no manifest of the
// recording, and the caller knows of none. Nothing was written. One such list
// is no proof (IntegrityError.Short): the caller asks once more, later.
var ErrNothingRecorded = errors.New("the store lists no chunk of the recording")

// Digest is the SHA-256 of a manifest's bytes, in hex.
func Digest(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// signatureForm is a transit signature: vault:v<key version>:<base64>.
var signatureForm = regexp.MustCompile(`^vault:v([1-9][0-9]{0,8}):([A-Za-z0-9+/]+={0,2})$`)

// SignatureVersion is the key version a transit signature names.
func SignatureVersion(sig string) (int, bool) {
	m := signatureForm.FindStringSubmatch(sig)
	if m == nil {
		return 0, false
	}
	n, err := strconv.Atoi(m[1])
	return n, err == nil
}

var chunkName = regexp.MustCompile(`^([a-z-]+-[0-9]{1,4})/([0-9]{8})\.chunk$`)

// layout sorts the objects under prefix into streams, each a gapless run of
// chunks from 1, and the manifest and its signature. Any other key is refused.
type layout struct {
	streams        map[string][]Object
	manifest, sign *Object
}

func parse(prefix string, objs []Object) (layout, error) {
	l, seqs := layout{streams: map[string][]Object{}}, map[string][]int{}
	for i := range objs {
		rest, ok := strings.CutPrefix(objs[i].Key, prefix)
		switch m := chunkName.FindStringSubmatch(rest); {
		case !ok:
			return l, broken("the key %s is not under %s", objs[i].Key, prefix)
		case rest == ManifestKey:
			l.manifest = &objs[i]
		case rest == SignatureKey:
			l.sign = &objs[i]
		case m != nil && ValidStream(m[1]):
			n, _ := strconv.Atoi(m[2])
			l.streams[m[1]], seqs[m[1]] = append(l.streams[m[1]], objs[i]), append(seqs[m[1]], n)
		default:
			return l, broken("the key %s is not part of a recording", objs[i].Key)
		}
	}
	for name, s := range seqs {
		sort.Ints(s)
		sort.Slice(l.streams[name], func(i, j int) bool { return l.streams[name][i].Key < l.streams[name][j].Key })
		for i, n := range s {
			if n != i+1 {
				return l, short("stream %s has no chunk %d", name, i+1)
			}
		}
	}
	return l, nil
}

// Stored is what the recorder wrote of one stream, as far as the store
// acknowledged it: the chunks, their bytes and the chain value after the last.
// Final says that no chunk follows them. Exact says that no other chunk was
// acknowledged: one more may be in the store, as the recorder sends a chunk only
// after the answer to the one before it, so at most the last one was stored and
// its answer lost on the way. Without either the count may be behind, as a
// status written now and then is after a restart: any number of chunks may
// follow, and their chain running on is all that is known of them.
type Stored struct {
	Chunks, Bytes int64
	Chain         string
	Exact, Final  bool
}

// holds says whether the list has every chunk of stored, and no more chunks
// than the recorder can have written, where stored bounds them. final says that
// every stream is in stored and ends there.
func (l layout) holds(stored map[string]Stored, final bool) error {
	names := make([]string, 0, len(stored))
	for n := range stored {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		if got := int64(len(l.streams[n])); got < stored[n].Chunks {
			return short("the store lists %d of the %d chunks stored of stream %s", got, stored[n].Chunks, n)
		}
	}
	for _, n := range l.names() {
		s, got := stored[n], int64(len(l.streams[n]))
		most := s.Chunks
		switch {
		case final || s.Final:
		case s.Exact:
			most++
		default:
			continue
		}
		if got > most {
			return broken("the store lists %d chunks of stream %s, the recorder wrote %d and at most %d", got, n, stored[n].Chunks, most)
		}
	}
	return nil
}

// content reads every chunk of a stream and gives the stream as the manifest
// states it. The chunks the store acknowledged have the bytes and the chain
// value the recorder's have, or the recording is broken.
func (l layout) content(ctx context.Context, st Store, sessionUID, name string, s Stored) (Stream, error) {
	chain, size := Seed(sessionUID, name), int64(0)
	for i, c := range l.streams[name] {
		var err error
		if chain, size, err = check(ctx, st, c, chain, size); err != nil {
			return Stream{}, err
		}
		if int64(i+1) == s.Chunks && (size != s.Bytes || hex.EncodeToString(chain[:]) != s.Chain) {
			return Stream{}, broken("stream %s: its %d chunks give chain %x over %d bytes, the recorder wrote %s over %d", name, s.Chunks, chain, size, s.Chain, s.Bytes)
		}
	}
	return Stream{Name: name, Format: Format(name), Chunks: int64(len(l.streams[name])), Bytes: size, Chain: hex.EncodeToString(chain[:])}, nil
}

func (l layout) names() []string {
	out := make([]string, 0, len(l.streams))
	for n := range l.streams {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

func read(ctx context.Context, st Store, o Object, limit int64) ([]byte, map[string]string, error) {
	body, meta, err := st.Get(ctx, o.Key, o.VersionID)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = body.Close() }()
	b, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err == nil && int64(len(b)) > limit {
		err = broken("%s is larger than %d bytes", o.Key, limit)
	}
	return b, meta, err
}

// Seal writes the manifest of the recording under prefix and its signature,
// each locked until lockUntil, and gives the manifest's bytes. The manifest
// states m.RetainUntil as the end of the recording's keeping time, and
// lockUntil when the caller left that empty: the two differ only for a seal
// that comes after the keeping time, as a store takes no lock that ends in the
// past. A recording without a chunk is not sealed (ErrNothingRecorded).
//
// stored is what the recorder wrote of each stream, as far as the caller
// knows, and final that this is all of it. Seal reads every chunk and writes
// and signs only over what the recorder wrote: a list that lacks a chunk is an
// IntegrityError with Short set, a stream whose content differs or that has
// more chunks than the recorder can have written is an IntegrityError.
//
// digest is the Digest the caller recorded of the manifest it built, before
// any manifest was written. When the manifest built here does not have it,
// Seal writes nothing and gives the bytes with ErrUnrecorded: the caller
// records their Digest and seals again. So the store only ever takes a
// manifest whose digest was recorded first, and a seal cut short by a restart
// completes: a stored manifest is signed only when its bytes have that
// digest, and a stored signature is kept only when it is of the manifest's
// key version and the transit key accepts it over those bytes. Anything else
// in their place is a tampered recording: Seal signs nothing and gives an
// IntegrityError with Tampered set.
func Seal(ctx context.Context, st Store, sv SignVerifier, prefix, digest string, stored map[string]Stored, final bool, m *Manifest, lockUntil time.Time) ([]byte, string, error) {
	objs, err := st.List(ctx, prefix)
	if err != nil {
		return nil, "", err
	}
	l, err := parse(prefix, objs)
	if err != nil {
		return nil, "", err
	}
	if err := l.holds(stored, final); err != nil {
		return nil, "", err
	}
	var b []byte
	if l.manifest != nil {
		if b, _, err = read(ctx, st, *l.manifest, maxManifest); err != nil {
			return nil, "", err
		}
		if got := Digest(b); got != digest {
			return nil, "", tampered("the stored manifest has SHA-256 %s, not %q, the one of the manifest built", got, digest)
		}
		*m = Manifest{}
		if err := json.Unmarshal(b, m); err != nil {
			return nil, "", broken("the stored manifest is not JSON: %v", err)
		}
	} else {
		if len(l.streams) == 0 {
			return nil, "", ErrNothingRecorded
		}
		m.Schema, m.Streams = Schema, []Stream{}
		if m.RetainUntil == "" {
			m.RetainUntil = lockUntil.UTC().Format(time.RFC3339)
		}
		for _, name := range l.names() {
			s, err := l.content(ctx, st, m.SessionUID, name, stored[name])
			if err != nil {
				return nil, "", err
			}
			m.Streams = append(m.Streams, s)
		}
		if b, err = m.Bytes(); err != nil {
			return nil, "", err
		}
		if Digest(b) != digest {
			return b, "", ErrUnrecorded
		}
		if err := st.Put(ctx, prefix+ManifestKey, b, nil, lockUntil); err != nil {
			return nil, "", err
		}
	}
	if l.sign != nil {
		raw, _, err := read(ctx, st, *l.sign, maxSignature)
		if err != nil {
			return nil, "", err
		}
		sig := strings.TrimSpace(string(raw))
		if v, ok := SignatureVersion(sig); !ok || v != m.KeyVersion {
			return nil, "", tampered("the stored signature is not one of key version %d", m.KeyVersion)
		}
		ok, err := sv.Verify(ctx, b, sig)
		if err != nil {
			return nil, "", err
		}
		if !ok {
			return nil, "", tampered("the stored signature does not verify the manifest")
		}
		return b, sig, nil
	}
	sig, err := sv.Sign(ctx, b)
	if err != nil {
		return nil, "", err
	}
	if v, ok := SignatureVersion(sig); !ok || v != m.KeyVersion {
		return nil, "", fmt.Errorf("the transit key signed with key version %d, not %d, the one of the manifest", v, m.KeyVersion)
	}
	if err := st.Put(ctx, prefix+SignatureKey, []byte(sig+"\n"), nil, lockUntil); err != nil {
		return nil, "", err
	}
	return b, sig, nil
}
