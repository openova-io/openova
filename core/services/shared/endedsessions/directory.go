package endedsessions

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// DirectoryEnv names the environment variable with the directory that holds the
// record of an installation without a shared store.
const DirectoryEnv = "CATALYST_SESSION_STORE_DIR"

// entrySuffix marks the files of the record; a file being written has another
// name and is not read.
const entrySuffix = ".entry"

// Directory returns the store that keeps each entry as one file in dir. It is
// for an installation whose API is one replica on its own volume: the entries
// outlive a restart, and no second replica exists that could miss them.
func Directory(dir string) Store { return directory{dir: dir, now: time.Now} }

type directory struct {
	dir string
	now func() time.Time
}

func (d directory) path(key string) string {
	return filepath.Join(d.dir, digest(key)+entrySuffix)
}

func (d directory) Read(_ context.Context, keys ...string) ([]string, error) {
	// Without this a volume that is not mounted would read as "nothing ended".
	if err := d.reachable(); err != nil {
		return nil, err
	}
	values := make([]string, len(keys))
	for i, key := range keys {
		content, err := os.ReadFile(d.path(key))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		until, value, err := parseEntry(string(content))
		if err != nil {
			return nil, err
		}
		if d.now().Before(until) {
			values[i] = value
		}
	}
	return values, nil
}

// Write replaces the entry in one step, so that a reader or a crash never
// meets half of it, and then removes the entries whose time is over.
func (d directory) Write(_ context.Context, key, value string, ttl time.Duration) error {
	if err := os.MkdirAll(d.dir, 0o700); err != nil {
		return err
	}
	file, err := os.CreateTemp(d.dir, "new-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(file.Name()) }()
	_, err = fmt.Fprintf(file, "%d %s", d.now().Add(ttl).UnixMilli(), value)
	if err = errors.Join(err, file.Sync(), file.Close()); err != nil {
		return err
	}
	if err := os.Rename(file.Name(), d.path(key)); err != nil {
		return err
	}
	d.removeExpired()
	return nil
}

func (d directory) reachable() error {
	info, err := os.Stat(d.dir)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%s is not a directory", d.dir)
	}
	return nil
}

// removeExpired keeps the directory from growing. What it cannot remove is
// ignored by Read and tried again at the next write.
func (d directory) removeExpired() {
	entries, err := filepath.Glob(filepath.Join(d.dir, "*"+entrySuffix))
	if err != nil {
		return
	}
	for _, path := range entries {
		content, err := os.ReadFile(path) //nolint:gosec // G304: an entry of the record's own directory
		if err != nil {
			continue
		}
		if until, _, err := parseEntry(string(content)); err == nil && !d.now().Before(until) {
			_ = os.Remove(path)
		}
	}
}

func parseEntry(content string) (until time.Time, value string, err error) {
	stamp, value, found := strings.Cut(content, " ")
	millis, err := strconv.ParseInt(stamp, 10, 64)
	if !found || err != nil {
		return time.Time{}, "", errors.New("unreadable entry in the record of ended sessions")
	}
	return time.UnixMilli(millis), value, nil
}
