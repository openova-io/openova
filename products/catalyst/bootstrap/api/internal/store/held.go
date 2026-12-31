package store

import "errors"

// ErrNotHeld is what SaveHeld returns for a record its caller no longer holds.
var ErrNotHeld = errors.New("store: the record is no longer held here (removed or replaced); it is not saved")

// SaveHeld saves rec as Save does, but only while held answers true. held is
// asked under the lock that Delete takes. A removal first ends the hold and
// then calls Delete, so a writer that began before the removal either saves
// before Delete takes the file away, or finds the hold ended and saves nothing.
// held must not call this Store.
func (s *Store) SaveHeld(rec Record, held func() bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !held() {
		return ErrNotHeld
	}
	return s.save(rec)
}
