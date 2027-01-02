package firstboot

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// A machine of a cloud pack boots from an image that carries the node content.
// A given machine gets the same content as the one layer of its signed
// artifact, over the standard input, after it was made fit.

const (
	machineContent = "machine-content"
	contentReady   = "content-ready"
	contentSums    = "/usr/local/share/node-content/SHA256SUMS"
	sumsLimit      = 1 << 20
)

var sha256Text = regexp.MustCompile(`^[0-9a-f]{64}$`)

// contentAllowed tells whether the content may lay a file at p: only where
// machine-remove takes it away again.
func contentAllowed(p string) bool {
	return p == "/usr/local/bin/sovereign-ops" || below(p, rancherDir) ||
		slices.ContainsFunc(clusterPlaces, func(c string) bool { return p == c || below(p, c) })
}

// content unpacks the node content from layer. The version file is the mark
// that the content is whole, so it is taken away first and written last, after
// the layer had the sum the caller names and every file the one the content
// itself names. A run that broke off leaves no mark, and the next one begins
// again.
func (m *machine) content(ctx context.Context, layer io.Reader, want, sum string) ([]string, error) {
	if !sha256Text.MatchString(sum) || want == "" || strings.ContainsAny(want, "\n/") {
		return nil, errors.New(machineUsage)
	}
	unlock, err := m.lock()
	if err != nil {
		return nil, err
	}
	defer unlock()
	rec, err := m.loadRecord()
	if err != nil {
		return nil, err
	}
	if rec == nil || !rec.Ready || rec.Kept {
		return nil, errors.New("the machine is not prepared, so nothing was laid on it: run machine-prepare until it answers " + machineReady)
	}
	if have := strings.TrimSpace(m.text(contentVersion)); have == want {
		// The caller sends the layer in any case: a pipe that is not read fails.
		_, err := io.Copy(io.Discard, layer)
		return []string{contentReady + ": " + want + " was there already"}, err
	} else if have != "" && m.active(ctx, "k3s") {
		return nil, fmt.Errorf("the cluster runs on the node content %s, so %s was not laid over it: a running installation gets a new release by its own update", have, want)
	}
	if err := m.clear(contentVersion); err != nil {
		return nil, err
	}
	whole := sha256.New()
	in := io.TeeReader(layer, whole)
	got, err := m.unpack(ctx, in)
	if err != nil {
		return nil, fmt.Errorf("the node content: %w (the next run begins again)", err)
	}
	if _, err := io.Copy(io.Discard, in); err != nil { // what stands behind the archive's end
		return nil, err
	}
	if s := hex.EncodeToString(whole.Sum(nil)); s != sum {
		return nil, fmt.Errorf("the node content arrived with the sum %s instead of %s, so it is not used (the next run begins again)", s, sum)
	}
	if err := checkSums(got.sums, m.text(contentSums)); err != nil {
		return nil, fmt.Errorf("the node content: %w", err)
	}
	if got.arch == "" {
		return nil, errors.New("the node content does not name the processor kind it is for (" + contentArch + "), so it is not used")
	}
	if v := strings.TrimSpace(string(got.version)); v != want {
		return nil, fmt.Errorf("the node content is %q, not %q", v, want)
	}
	if err := replaceFile(m.path(contentVersion), got.version, 0o644); err != nil {
		return nil, err
	}
	return []string{contentReady + ": " + want}, nil
}

// unpacked are the sums of the files of a layer, the processor kind it is for
// and its version file, which is not on the machine yet.
type unpacked struct {
	sums    map[string]string
	arch    string
	version []byte
}

func (m *machine) unpack(ctx context.Context, in io.Reader) (unpacked, error) {
	got := unpacked{sums: map[string]string{}}
	zr, err := gzip.NewReader(in)
	if err != nil {
		return got, err
	}
	tr := tar.NewReader(zr)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return got, nil
		}
		if err != nil {
			return got, err
		}
		if err := ctx.Err(); err != nil {
			return got, err
		}
		p := path.Clean("/" + h.Name)
		switch {
		case h.Typeflag == tar.TypeDir:
			continue // the folders of the files are made with them
		case h.Typeflag != tar.TypeReg:
			return got, fmt.Errorf("%s is no plain file", p)
		case !contentAllowed(p):
			return got, fmt.Errorf("%s lies where a removal would not take it away", p)
		case p == contentVersion:
			if got.version, err = io.ReadAll(io.LimitReader(tr, sumsLimit)); err != nil {
				return got, err
			}
			s := sha256.Sum256(got.version)
			got.sums[p] = hex.EncodeToString(s[:])
			continue
		case p == contentArch:
			// The artifact's layer is in the order of the names, so this file comes
			// before the programs and none of another kind is laid.
			data, err := io.ReadAll(io.LimitReader(tr, sumsLimit))
			if err != nil {
				return got, err
			}
			got.arch = strings.TrimSpace(string(data))
			if err := wrongArch(got.arch, m.arch); err != nil {
				return got, err
			}
			if got.sums[p], err = m.lay(p, bytes.NewReader(data), 0o644); err != nil {
				return got, err
			}
			continue
		}
		if got.sums[p], err = m.lay(p, tr, h.FileInfo().Mode().Perm()&0o755); err != nil {
			return got, err
		}
	}
}

// lay writes one file beside its place, brings it onto the disk and renames it,
// so a program that runs is replaced and never half written.
func (m *machine) lay(p string, data io.Reader, mode os.FileMode) (string, error) {
	to := m.path(p)
	// #nosec G301 -- folders of the system, read by its services
	if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
		return "", err
	}
	next := to + ".kube-next"
	f, err := os.OpenFile(filepath.Clean(next), os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600) // #nosec G304 -- a place contentAllowed took
	if err != nil {
		return "", err
	}
	sum := sha256.New()
	_, err = io.Copy(io.MultiWriter(f, sum), data)
	if err == nil {
		err = f.Chmod(mode)
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(next, to)
	}
	if err != nil {
		_ = os.Remove(next)
		return "", err
	}
	return hex.EncodeToString(sum.Sum(nil)), nil
}

// checkSums holds the files that arrived against the content's own list: every
// one is on it with its sum, and every one on it arrived.
func checkSums(got map[string]string, list string) error {
	want := map[string]string{}
	for _, l := range strings.Split(strings.TrimSpace(list), "\n") {
		if f := strings.Fields(l); len(f) == 2 {
			want[path.Clean("/"+f[1])] = f[0]
		}
	}
	for p, s := range want {
		if got[p] != s {
			return fmt.Errorf("%s is missing or has another sum than the content names", p)
		}
	}
	for p := range got {
		if _, ok := want[p]; !ok && p != contentSums {
			return fmt.Errorf("%s is not on the content's own list", p)
		}
	}
	if len(want) == 0 {
		return errors.New("it has no list of its files")
	}
	return nil
}
