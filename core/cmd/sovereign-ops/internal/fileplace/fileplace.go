// Package fileplace is the subcommand file-place: it places one file at a
// path on the node, and only a file whose SHA-256 is the pinned one.
//
//	sovereign-ops file-place --from /usr/local/share/coraza/filter.wasm --sha256 <hex> --to /host/dir/filter.wasm [--every 1h]
//	sovereign-ops file-place --self --to /shared/sovereign-ops
//
// The source is hashed before anything is written: a source of another
// SHA-256 leaves the destination and its directory as they were. The bytes
// are then copied to a hidden temporary file beside the destination, hashed
// again as they are copied, and renamed over the destination only when that
// hash is the pinned one too. A reader of the destination sees the old file
// or the new one, never a part and never a file of another SHA-256. A
// destination that already has the pinned SHA-256 and mode is left as it is.
//
// --self places this program itself (mode 0555), so that a container whose
// image holds only a data file can run file-place from a shared volume.
// --every repeats the placement at that interval until the process is
// stopped, so that a file changed or removed on the node is put back.
package fileplace

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const usage = "usage: file-place (--from <file> --sha256 <hex> | --self) --to <file> [--every <duration>]"

// The modes of a placed file: data is read-only for everyone, --self is
// read-only and executable.
const (
	ModeData fs.FileMode = 0o444
	ModeSelf fs.FileMode = 0o555
)

// config is what the flags of file-place say.
type config struct {
	from, to, sum string
	self          bool
	every         time.Duration
}

// parse reads the flags. Exactly one of --from and --self is needed; --from
// needs --sha256 (64 hexadecimal digits), and --self takes none: its pin is
// the running program's own SHA-256.
func parse(args []string, stderr io.Writer) (config, error) {
	var c config
	set := flag.NewFlagSet("file-place", flag.ContinueOnError)
	set.SetOutput(stderr)
	set.StringVar(&c.from, "from", "", "the file to place")
	set.StringVar(&c.sum, "sha256", "", "the SHA-256 the file must have, 64 hexadecimal digits")
	set.BoolVar(&c.self, "self", false, "place this program itself, mode 0555, instead of --from")
	set.StringVar(&c.to, "to", "", "the path to place the file at; its directory must exist")
	set.DurationVar(&c.every, "every", 0, "place again at this interval until stopped; 0 places once")
	err := set.Parse(args)
	bad := err != nil || set.NArg() != 0 || c.to == "" || c.every < 0 || c.self == (c.from != "")
	if c.self {
		bad = bad || c.sum != ""
	} else {
		bad = bad || !validSum(c.sum)
	}
	if bad {
		return c, errors.New(usage)
	}
	c.sum = strings.ToLower(c.sum)
	return c, nil
}

// validSum says whether s is a SHA-256 written as 64 hexadecimal digits.
func validSum(s string) bool {
	b, err := hex.DecodeString(s)
	return err == nil && len(b) == sha256.Size
}

// Main runs file-place once, or every --every until ctx ends. A pass that
// fails ends the run with its error.
func Main(ctx context.Context, args []string, stderr io.Writer) ([]string, error) {
	c, err := parse(args, stderr)
	if err != nil {
		return nil, err
	}
	mode := ModeData
	if c.self {
		if c.from, err = os.Executable(); err != nil {
			return nil, err
		}
		if c.sum, _, err = Sum(c.from); err != nil {
			return nil, err
		}
		mode = ModeSelf
	}
	for {
		evidence, err := Place(c.from, c.to, c.sum, mode)
		if err != nil || c.every == 0 {
			return evidence, err
		}
		_, _ = fmt.Fprintln(stderr, strings.Join(evidence, "; "))
		select {
		case <-ctx.Done():
			return evidence, nil
		case <-time.After(c.every):
		}
	}
}

// Sum returns the SHA-256 (lower-case hexadecimal) and the size of the file
// at path.
func Sum(path string) (string, int64, error) {
	f, err := os.Open(filepath.Clean(path))
	if err != nil {
		return "", 0, err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

// Place puts the file from at to with mode, only when its SHA-256 is want
// (lower-case hexadecimal). See the package comment for the order of steps.
func Place(from, to, want string, mode fs.FileMode) ([]string, error) {
	to = filepath.Clean(to)
	if fi, err := os.Lstat(to); err == nil && fi.Mode().IsRegular() && fi.Mode().Perm() == mode {
		if got, _, err := Sum(to); err == nil && got == want {
			return []string{fmt.Sprintf("unchanged %s sha256:%s", to, want)}, nil
		}
	}
	got, _, err := Sum(from)
	if err != nil {
		return nil, err
	}
	if got != want {
		return nil, fmt.Errorf("%s has sha256:%s, not the pinned sha256:%s: nothing placed at %s", from, got, want, to)
	}
	dir, base := filepath.Dir(to), filepath.Base(to)
	if err := removeLeftovers(dir, base); err != nil {
		return nil, err
	}
	tmp, n, got, err := copyHidden(from, dir, base, mode)
	if err != nil {
		return nil, err
	}
	if got != want {
		_ = os.Remove(tmp)
		return nil, fmt.Errorf("%s changed while it was copied: sha256:%s, not the pinned sha256:%s: nothing placed at %s", from, got, want, to)
	}
	if err := os.Rename(tmp, to); err != nil {
		_ = os.Remove(tmp)
		return nil, err
	}
	if err := syncDir(dir); err != nil {
		return nil, err
	}
	return []string{fmt.Sprintf("placed %s sha256:%s %d bytes", to, want, n)}, nil
}

// copyHidden copies from to a new hidden file .<base>.<random> in dir with
// mode, synced to disk, and returns its path, size and SHA-256. The file is
// removed when the copy fails.
func copyHidden(from, dir, base string, mode fs.FileMode) (string, int64, string, error) {
	src, err := os.Open(filepath.Clean(from))
	if err != nil {
		return "", 0, "", err
	}
	defer func() { _ = src.Close() }()
	tmp, err := os.CreateTemp(dir, "."+base+".")
	if err != nil {
		return "", 0, "", err
	}
	h := sha256.New()
	n, err := io.Copy(tmp, io.TeeReader(src, h))
	if err == nil {
		err = tmp.Chmod(mode)
	}
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
		return "", 0, "", err
	}
	return tmp.Name(), n, hex.EncodeToString(h.Sum(nil)), nil
}

// removeLeftovers removes the hidden files .<base>.* in dir that a pass cut
// short left behind.
func removeLeftovers(dir, base string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "."+base+".") && e.Type().IsRegular() {
			if err := os.Remove(filepath.Join(dir, e.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

// syncDir makes the rename in dir durable.
func syncDir(dir string) error {
	d, err := os.Open(filepath.Clean(dir))
	if err != nil {
		return err
	}
	err = d.Sync()
	if cerr := d.Close(); err == nil {
		err = cerr
	}
	return err
}
