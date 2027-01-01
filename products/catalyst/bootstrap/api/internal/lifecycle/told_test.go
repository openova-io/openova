package lifecycle

import "testing"

// A failed dial names another local port each time and is still a repeat; a new
// fault, and anything before the longest pause, is told.
func TestTold_KnowsARepeat(t *testing.T) {
	var m Told
	for i, s := range []struct {
		quiet bool
		msg   string
		want  bool
	}{
		{false, "dial tcp 192.0.2.1:41000->192.0.2.2:6443: refused", false},
		{false, "dial tcp 192.0.2.1:41001->192.0.2.2:6443: refused", false},
		{true, "dial tcp 192.0.2.1:41002->192.0.2.2:6443: refused", true},
		{true, "dial tcp 192.0.2.1:41003->192.0.2.3:6443: refused", false},
		{true, "dial tcp 192.0.2.1:41004->192.0.2.2:6443: refused", false},
	} {
		m.NextPass(s.quiet)
		if got := m.Repeats("warn", s.msg); got != s.want {
			t.Errorf("pass %d: %q is a repeat = %t, want %t", i+1, s.msg, got, s.want)
		}
	}
}
