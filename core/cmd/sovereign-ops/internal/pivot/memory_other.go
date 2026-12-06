//go:build !linux

package pivot

import "errors"

// inMemory cannot tell on this system; the step runs in a Pod on Linux.
func inMemory(string) (bool, error) {
	return false, errors.New("whether it is in memory is known on Linux only")
}
