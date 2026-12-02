package compliance

import (
	"context"
	"errors"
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

// A value counts as delivered for MaxAge only: the same value recorded
// longer ago is a change again (a destination that lost it, or a KV bucket
// whose entries expire, receives it again), and the keys recorded longer ago
// are dropped, so a removed cluster leaves nothing behind.
func TestSent_MaxAge(t *testing.T) {
	now := time.Unix(1000, 0)
	s := Sent{MaxAge: time.Minute, Now: func() time.Time { return now }}
	if !s.Changed("a", "sovereign/a", 80) || s.Changed("a", "sovereign/a", 80) {
		t.Fatal("a first value must be a change and the same value at once not")
	}
	s.Changed("gone", "resource/x", 1) // a cluster removed after this value
	now = now.Add(59 * time.Second)
	if s.Changed("a", "sovereign/a", 80) {
		t.Fatal("the same value 59s later, MaxAge 1m: Changed = true, want false")
	}
	now = now.Add(time.Second)
	if !s.Changed("a", "sovereign/a", 80) {
		t.Fatal("the same value 1m later, MaxAge 1m: Changed = false, want true (sent again)")
	}
	if _, ok := s.last["gone"]; ok {
		t.Fatalf("the values of a cluster recorded 1m ago are kept: %v", s.last["gone"])
	}
	if s.Changed("a", "sovereign/a", 80) {
		t.Fatal("the value sent again counts as delivered for another MaxAge")
	}
	var zero Sent
	if zero.Changed("a", "k", 1); zero.Changed("a", "k", 1) {
		t.Fatalf("the zero Sent (MaxAge %v): an equal value at once is a change", DefaultSentMaxAge)
	}
}

// A value whose put failed is forgotten, so the same value next is a change
// and is put again; a value put is kept. The put runs within the timeout.
// One batch runs at a time.
func TestSent_PutAndBatch(t *testing.T) {
	var s Sent
	fail := errors.New("nats: timeout")
	s.Changed("a", "k", 1)
	if err := s.Put(context.Background(), time.Second, "a", "k", func(context.Context) error { return fail }); !errors.Is(err, fail) {
		t.Fatalf("Put returned %v, want the error of put", err)
	}
	if !s.Changed("a", "k", 1) {
		t.Fatal("the same value after a failed put: Changed = false, want true (put again)")
	}
	_ = s.Put(context.Background(), time.Second, "a", "k", func(ctx context.Context) error {
		if _, ok := ctx.Deadline(); !ok {
			t.Error("put ran without a deadline")
		}
		return nil
	})
	if s.Changed("a", "k", 1) {
		t.Fatal("the same value after a put that worked: Changed = true, want false")
	}
	end := s.Batch()
	second := make(chan struct{})
	go func() { defer close(second); s.Batch()() }()
	select {
	case <-second:
		t.Fatal("a second batch ran while the first had not ended")
	case <-time.After(50 * time.Millisecond):
	}
	end()
	<-second
}
