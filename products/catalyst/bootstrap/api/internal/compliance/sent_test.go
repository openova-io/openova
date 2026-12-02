package compliance

import (
	"testing"
	"time"
)

func TestSent(t *testing.T) {
	type score struct {
		ID        string
		Total     *int
		Results   map[string]string
		UpdatedAt time.Time
	}
	n := func(v int) *int { return &v }
	var s Sent // the zero value is ready
	steps := []struct {
		what    string
		cluster string
		key     string
		v       any
		want    bool
	}{
		{"the first value of a key", "a", "resource/x", score{"x", n(50), map[string]string{"p": "fail"}, time.Unix(1, 0)}, true},
		{"the same value computed later", "a", "resource/x", score{"x", n(50), map[string]string{"p": "fail"}, time.Unix(2, 0)}, false},
		{"a changed result", "a", "resource/x", score{"x", n(50), map[string]string{"p": "pass"}, time.Unix(3, 0)}, true},
		{"a changed total behind the pointer", "a", "resource/x", score{"x", n(100), map[string]string{"p": "pass"}, time.Unix(4, 0)}, true},
		{"the same key of another cluster", "b", "resource/x", score{"x", n(100), map[string]string{"p": "pass"}, time.Unix(5, 0)}, true},
		{"a value that is no struct", "a", "n", 7, true},
		{"the same value that is no struct", "a", "n", 7, false},
	}
	for _, st := range steps {
		if got := s.Changed(st.cluster, st.key, st.v); got != st.want {
			t.Fatalf("%s: Changed = %v, want %v", st.what, got, st.want)
		}
	}
	s.Forget("a", "resource/x")
	if !s.Changed("a", "resource/x", score{"x", n(100), map[string]string{"p": "pass"}, time.Unix(6, 0)}) {
		t.Fatal("a value of a forgotten key: Changed = false, want true")
	}
	if s.Changed("b", "resource/x", score{"x", n(100), map[string]string{"p": "pass"}, time.Unix(7, 0)}) {
		t.Fatal("forgetting the key of cluster a forgot it in cluster b")
	}
	s.Forget("unknown", "k") // a cluster with no value
}
