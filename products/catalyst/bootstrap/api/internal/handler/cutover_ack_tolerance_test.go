package handler

import (
	"os"
	"testing"
)

// Test_cutoverAckTolerance covers the #4674 laggard-node tolerance knob.
func Test_cutoverAckTolerance(t *testing.T) {
	cases := map[string]int{"": 0, "0": 0, "1": 1, "2": 2, "-1": 0, "junk": 0}
	for in, want := range cases {
		os.Setenv(envCutoverAckTolerance, in)
		if got := cutoverAckTolerance(); got != want {
			t.Errorf("cutoverAckTolerance(%q)=%d want %d", in, got, want)
		}
	}
	os.Unsetenv(envCutoverAckTolerance)
}
