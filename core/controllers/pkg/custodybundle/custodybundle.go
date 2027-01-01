// Package custodybundle is the one definition of how the archive of the
// provisioning work folders lies in a Sovereign's OpenBao after the hand-over.
//
// The bundle holds the cloud state of every provider of the deployment, so it
// grows with each region, while the store takes at most 1 MiB for one entry
// (`max_entry_size` of its Raft storage). It is therefore stored in parts, with
// an index that is written last:
//
//	catalyst/tofu-phase0-archive                 the index: whose bundle it is,
//	                                             how many parts, their digest
//	catalyst/tofu-phase0-archive/<digest>/<NNN>  one part, {"data": <base64>}
//
// The parts lie under the digest of the whole content. A bundle that is being
// written never changes a part of the one the index names, a repeat of the same
// bundle finds its parts in place, and a bundle without its index is no bundle.
//
// A Sovereign handed over before this form holds the whole bundle in the index
// entry itself, in the field "files"; Files reads that form as well.
//
// Remove takes the bundle away once the Sovereign has used it: the index first,
// so that what a cut removal leaves is no bundle, and then every part below
// Path, also one of an earlier hand-over that no index names any more.
package custodybundle

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// Path is the index entry, below the key-value mount.
const Path = "catalyst/tofu-phase0-archive"

const (
	// partBytes is what one part carries. As base64 it is about 350 KB: a third
	// of the store's limit for one entry, and below the 512 KiB from which its
	// Raft log cuts an entry into chunks.
	partBytes = 256 << 10
	// maxParts bounds what an index can make a reader fetch (1 GiB; a hand-over
	// takes at most 64 MiB).
	maxParts = 4096

	form = "parts/v1"

	fieldForm   = "form"
	fieldParts  = "parts"
	fieldBytes  = "bytes"
	fieldDigest = "sha256"
	fieldFiles  = "files"
	fieldData   = "data"
)

// Store is a key-value engine. Get returns nil and no error for an entry that
// does not exist.
type Store interface {
	Get(ctx context.Context, path string) (map[string]any, error)
	Put(ctx context.Context, path string, data map[string]any) error
}

// Write stores files (name to base64 content) and then the index entry: fields,
// and what a reader needs to find and check the parts. An error means that the
// index was not written, so whatever Path named before is still what it names.
func Write(ctx context.Context, s Store, fields map[string]any, files map[string]string) error {
	// Marshal sorts the names: the same files are the same bytes, and so the
	// same digest.
	raw, err := json.Marshal(files)
	if err != nil {
		return fmt.Errorf("marshal the files: %w", err)
	}
	sum := sha256.Sum256(raw)
	digest := hex.EncodeToString(sum[:])
	n := (len(raw) + partBytes - 1) / partBytes
	if n > maxParts {
		return fmt.Errorf("the bundle has %d bytes, more than %d parts hold", len(raw), maxParts)
	}
	for i := 0; i < n; i++ {
		data := base64.StdEncoding.EncodeToString(raw[i*partBytes : min((i+1)*partBytes, len(raw))])
		path := partPath(digest, i)
		// A part that is there already is kept: a hand-over that was cut goes on
		// where it stopped, and a repeat adds no version.
		have, err := s.Get(ctx, path)
		if err != nil {
			return fmt.Errorf("part %d of %d: %w", i+1, n, err)
		}
		if have[fieldData] == data {
			continue
		}
		if err := s.Put(ctx, path, map[string]any{fieldData: data}); err != nil {
			return fmt.Errorf("part %d of %d: %w", i+1, n, err)
		}
	}
	// The numbers are strings: one reader decodes a number as float64 and
	// another as json.Number.
	index := map[string]any{
		fieldForm:   form,
		fieldParts:  strconv.Itoa(n),
		fieldBytes:  strconv.Itoa(len(raw)),
		fieldDigest: digest,
	}
	for k, v := range fields {
		if _, taken := index[k]; taken || k == fieldFiles {
			return fmt.Errorf("the field %s belongs to the index itself", k)
		}
		index[k] = v
	}
	if err := s.Put(ctx, Path, index); err != nil {
		return fmt.Errorf("the index after %d parts: %w", n, err)
	}
	return nil
}

// Files returns the files (name to base64 content) of the bundle whose index
// entry is index. get reads one entry as Store.Get does. A bundle that is not
// whole is an error, never a shorter bundle.
func Files(ctx context.Context, index map[string]any, get func(context.Context, string) (map[string]any, error)) (map[string]string, error) {
	f, parted := index[fieldForm]
	if !parted {
		files, _ := index[fieldFiles].(string)
		return decode([]byte(files))
	}
	if f != form {
		return nil, fmt.Errorf("the custody bundle has the form %v, which this release does not read", f)
	}
	n, err := number(index, fieldParts, maxParts)
	if err != nil {
		return nil, err
	}
	size, err := number(index, fieldBytes, n*partBytes)
	if err != nil {
		return nil, err
	}
	digest, _ := index[fieldDigest].(string)
	if b, err := hex.DecodeString(digest); err != nil || len(b) != sha256.Size {
		return nil, fmt.Errorf("the index of the custody bundle holds no digest")
	}
	raw := make([]byte, 0, size)
	for i := 0; i < n; i++ {
		rec, err := get(ctx, partPath(digest, i))
		if err != nil {
			return nil, fmt.Errorf("read part %d of %d of the custody bundle: %w", i+1, n, err)
		}
		data, ok := rec[fieldData].(string)
		if !ok {
			return nil, fmt.Errorf("part %d of %d of the custody bundle is missing", i+1, n)
		}
		b, err := base64.StdEncoding.DecodeString(data)
		if err != nil {
			return nil, fmt.Errorf("part %d of %d of the custody bundle is not base64: %w", i+1, n, err)
		}
		raw = append(raw, b...)
	}
	if sum := sha256.Sum256(raw); len(raw) != size || hex.EncodeToString(sum[:]) != digest {
		return nil, fmt.Errorf("the %d parts of the custody bundle are not the %d bytes its index names", n, size)
	}
	return decode(raw)
}

// Remover is a key-value engine that lists and removes entries.
type Remover interface {
	// List returns the names directly below path, a folder's with a slash at
	// its end. Nothing below path is no error.
	List(ctx context.Context, path string) ([]string, error)
	// Remove deletes an entry with every older version of it. An entry that
	// does not exist is removed.
	Remove(ctx context.Context, path string) error
}

// Remove removes the bundle with all its parts, those of earlier hand-overs
// too. nil means that a last list found nothing below Path. A repeat after an
// error removes what is left.
func Remove(ctx context.Context, s Remover) error {
	if err := s.Remove(ctx, Path); err != nil {
		return fmt.Errorf("remove the index of the custody bundle: %w", err)
	}
	if err := removeBelow(ctx, s, Path); err != nil {
		return err
	}
	left, err := s.List(ctx, Path)
	if err != nil {
		return fmt.Errorf("list what is left of the custody bundle: %w", err)
	}
	if len(left) > 0 {
		return fmt.Errorf("the custody bundle still has %d entries after its removal", len(left))
	}
	return nil
}

func removeBelow(ctx context.Context, s Remover, folder string) error {
	names, err := s.List(ctx, folder)
	if err != nil {
		return fmt.Errorf("list the parts of the custody bundle: %w", err)
	}
	for _, name := range names {
		sub, isFolder := strings.CutSuffix(name, "/")
		if sub == "" {
			return errors.New("the list of the parts of the custody bundle holds an entry without a name")
		}
		if isFolder {
			err = removeBelow(ctx, s, folder+"/"+sub)
		} else if err = s.Remove(ctx, folder+"/"+sub); err != nil {
			err = fmt.Errorf("remove a part of the custody bundle: %w", err)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func partPath(digest string, i int) string { return fmt.Sprintf("%s/%s/%03d", Path, digest, i) }

func number(index map[string]any, field string, limit int) (int, error) {
	s, _ := index[field].(string)
	n, err := strconv.Atoi(s)
	if err != nil || n < 1 || n > limit {
		return 0, fmt.Errorf("the index of the custody bundle names no usable number of %s", field)
	}
	return n, nil
}

func decode(raw []byte) (map[string]string, error) {
	var files map[string]string
	if err := json.Unmarshal(raw, &files); err != nil {
		return nil, fmt.Errorf("the field files of the custody bundle is not a JSON object of files: %w", err)
	}
	return files, nil
}
