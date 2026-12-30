package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// deletedDir holds, below the records, what is kept of a deleted one. LoadAll
// reads no directory, so a kept record is never a deployment again.
const deletedDir = "deleted"

// KeepDeleted writes rec, what is kept of a record that is about to be
// deleted. The file is on the volume, or there is an error, when it returns.
func (s *Store) KeepDeleted(rec Record) error {
	if _, err := s.path(rec.ID); err != nil {
		return err
	}
	data, err := encode(rec)
	if err != nil {
		return fmt.Errorf("store: marshal the kept record %q: %w", rec.ID, err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	dir := filepath.Join(s.dir, deletedDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("store: create %q: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, "."+rec.ID+".*.json.tmp")
	if err != nil {
		return fmt.Errorf("store: create temp file for the kept record %q: %w", rec.ID, err)
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	_, err = tmp.Write(data)
	if err = errors.Join(err, tmp.Sync(), tmp.Close()); err == nil {
		err = os.Rename(tmp.Name(), filepath.Join(dir, rec.ID+".json"))
	}
	if err != nil {
		return fmt.Errorf("store: write the kept record %q: %w", rec.ID, err)
	}
	return nil
}

// Deleted returns every kept record. The error names each file that could not
// be read; the others are returned beside it.
func (s *Store) Deleted() ([]Record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	dir := filepath.Join(s.dir, deletedDir)
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	var out []Record
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".") || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		var rec Record
		raw, readErr := os.ReadFile(filepath.Join(dir, e.Name())) // #nosec G304 -- a name this directory listed
		if readErr == nil {
			readErr = json.Unmarshal(raw, &rec)
		}
		if readErr != nil {
			err = errors.Join(err, fmt.Errorf("store: read the kept record %q: %w", e.Name(), readErr))
			continue
		}
		out = append(out, rec)
	}
	return out, err
}
