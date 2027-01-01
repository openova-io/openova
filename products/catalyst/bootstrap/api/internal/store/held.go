package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// ErrNotHeld is what SaveHeld returns for a record its caller no longer holds.
var ErrNotHeld = errors.New("store: the record is no longer held here (removed or replaced); it is not saved")

// SaveHeld saves rec as Save does, but only while held answers true. held is
// asked under the lock that Delete takes. A removal first ends the hold and
// then calls Delete, so a writer that began before the removal either saves
// before Delete takes the file away, or finds the hold ended and saves nothing.
// held must not call this Store.
//
// A record that another process ended or removed since this Store last saw it is
// not written over (ErrEnded): the copy here is from before.
func (s *Store) SaveHeld(rec Record, held func() bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !held() {
		return ErrNotHeld
	}
	if err := s.ended(rec); err != nil {
		return err
	}
	return s.save(rec)
}

// ErrEnded is what SaveHeld returns when another process has removed the
// installation of the record, or is removing it, since this one read it.
var ErrEnded = errors.New("store: another process has ended the deployment since this one read its record; it is not saved")

// ended is ErrEnded when the file of rec is not the one this Store last wrote or
// read and is gone, or tells of an end that rec does not know.
func (s *Store) ended(rec Record) error {
	moved, gone := s.moved(rec.ID)
	if gone {
		return fmt.Errorf("%w: its record was removed", ErrEnded)
	}
	final, err := s.path(rec.ID)
	if !moved || err != nil {
		return nil
	}
	var there struct {
		Status string `json:"status"`
	}
	if raw, err := os.ReadFile(filepath.Clean(final)); err != nil || json.Unmarshal(raw, &there) != nil || there.Status == rec.Status {
		return nil
	}
	switch there.Status {
	case "wiping", "wiped", StatusReleased:
		return fmt.Errorf("%w: its record says %q", ErrEnded, there.Status)
	}
	return nil
}

// Moved reports whether another process wrote or removed the file of record id
// since this Store last wrote or read it.
func (s *Store) Moved(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	moved, _ := s.moved(id)
	return moved
}

// moved is Moved with s.mu held; gone: the file is no longer there. A record
// this Store never saw arrives here and has not moved.
func (s *Store) moved(id string) (moved, gone bool) {
	was := s.seen[id]
	final, err := s.path(id)
	if was == nil || err != nil {
		return false, false
	}
	now, err := os.Stat(final)
	if err != nil {
		gone = errors.Is(err, os.ErrNotExist)
		return gone, gone
	}
	return !os.SameFile(was, now) || !was.ModTime().Equal(now.ModTime()), false
}

// see notes the file of record id as the one this Store knows. Called with s.mu held.
func (s *Store) see(id, path string) {
	info, err := os.Stat(path)
	if err != nil {
		return
	}
	if s.seen == nil {
		s.seen = map[string]os.FileInfo{}
	}
	s.seen[id] = info
}

// Again is Load for a caller that puts what it reads in the place of its own copy.
func (s *Store) Again(id string) (Record, error) {
	s.mu.Lock()
	if final, err := s.path(id); err == nil {
		s.see(id, final) // before the read: a later change counts as one
	}
	s.mu.Unlock()
	return s.Load(id)
}
