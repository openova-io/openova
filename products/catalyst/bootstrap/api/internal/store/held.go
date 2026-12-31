package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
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
	was := s.seen[rec.ID]
	final, err := s.path(rec.ID)
	if was == nil || err != nil {
		return nil // never seen: the record arrives here
	}
	now, err := os.Stat(final)
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%w: its record was removed", ErrEnded)
	}
	if err != nil || (os.SameFile(was, now) && was.ModTime().Equal(now.ModTime())) {
		return nil
	}
	var there struct {
		Status string `json:"status"`
	}
	if raw, err := os.ReadFile(final); err != nil || json.Unmarshal(raw, &there) != nil || there.Status == rec.Status {
		return nil
	}
	switch there.Status {
	case "wiping", "wiped", StatusReleased:
		return fmt.Errorf("%w: its record says %q", ErrEnded, there.Status)
	}
	return nil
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
