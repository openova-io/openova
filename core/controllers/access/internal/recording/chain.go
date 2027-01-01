// Package recording keeps the recording of an access session (ADR-0033) in
// the object-storage bucket of bp-guacamole's capability binding: each chunk
// of a stream locked in compliance mode and chained to the one before it,
// then a manifest of the streams signed by the transit key access-recordings
// of OpenBao. Only the access controller holds the key that writes a
// recording; the frame renderer has a key of its own that reads the bucket and
// writes only under frames/. A session pod sends its chunks to the
// controller's internal port.
package recording

import (
	"crypto/sha256"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// The objects of a recording, under its prefix, beside the chunks.
const (
	ManifestKey  = "manifest.json"
	SignatureKey = "manifest.sig"
	chainLabel   = "openova-access-recording-v1\n"
)

// Seed is the chain value before the first chunk of a stream:
// SHA-256("openova-access-recording-v1\n" + session UID + "\n" + stream).
func Seed(sessionUID, stream string) [32]byte {
	return sha256.Sum256([]byte(chainLabel + sessionUID + "\n" + stream))
}

// Next is the chain value after a chunk: SHA-256 of the previous value and the
// chunk's SHA-256, both raw 32 bytes.
func Next(prev, chunk [32]byte) [32]byte {
	return sha256.Sum256(append(prev[:], chunk[:]...))
}

var (
	streamName = regexp.MustCompile(`^(screen|typescript|typescript-timing)-[0-9]{1,4}$`)
	slug       = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
)

// ValidStream says whether name is a stream the agent ships: screen-<n>,
// typescript-<n> or typescript-timing-<n>.
func ValidStream(name string) bool { return streamName.MatchString(name) }

// Format is the format of a stream's bytes.
func Format(stream string) string {
	switch {
	case strings.HasPrefix(stream, "screen-"):
		return "guacamole-protocol"
	case strings.HasPrefix(stream, "typescript-timing-"):
		return "typescript-timing"
	}
	return "typescript"
}

// Prefix is the key prefix of a session's recording, ending with a slash:
// org/<slug>/ for a namespace of an Organization, else platform/, then the
// date the session was created (UTC) and its UID.
func Prefix(organization string, created time.Time, uid string) (string, error) {
	scope := "platform"
	if organization != "" {
		if !slug.MatchString(organization) {
			return "", fmt.Errorf("the organization %q is not a slug", organization)
		}
		scope = "org/" + organization
	}
	return scope + created.UTC().Format("/2006/01/02/") + uid + "/", nil
}

var prefixForm = regexp.MustCompile(`^(org/[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?|platform)/[0-9]{4}/[0-9]{2}/[0-9]{2}/[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}/$`)

// ValidPrefix says whether p is of the form Prefix gives, the recording of
// one session, so that a reader never lists a whole Organization or day.
func ValidPrefix(p string) bool { return prefixForm.MatchString(p) }

// Organization is the slug a prefix names, empty for platform/.
func Organization(prefix string) string {
	if rest, ok := strings.CutPrefix(prefix, "org/"); ok {
		return rest[:strings.IndexByte(rest+"/", '/')]
	}
	return ""
}

// ChunkKey is the key of chunk seq (from 1) of a stream.
func ChunkKey(prefix, stream string, seq int) string {
	return fmt.Sprintf("%s%s/%08d.chunk", prefix, stream, seq)
}
