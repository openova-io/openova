package store

import (
	"bytes"
	"sort"
	"strings"
	"testing"
	"time"
)

// TestEventID_SortsInWriteOrder: the ids one process makes are ULIDs that
// sort in the order they were made, inside one millisecond too, and the
// first 10 characters are the time.
func TestEventID_SortsInWriteOrder(t *testing.T) {
	u := &ulidSource{entropy: bytes.NewReader(bytes.Repeat([]byte{0xff, 0xfe}, 64))}
	at := time.Date(2026, 12, 4, 9, 0, 4, 0, time.UTC)
	var got []string
	for i := 0; i < 5; i++ {
		id, err := u.next(at) // the same millisecond every time
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, id)
	}
	later, err := u.next(at.Add(time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	got = append(got, later)
	if !sort.StringsAreSorted(got) {
		t.Errorf("ids are not in the order they were made: %v", got)
	}
	for i, id := range got {
		if len(id) != 26 || strings.Trim(id, crockford) != "" {
			t.Errorf("id %d %q is not 26 characters of the ULID alphabet", i, id)
		}
		if i > 0 && id == got[i-1] {
			t.Errorf("id %d repeats the one before it", i)
		}
	}
	if got[0][:10] != got[4][:10] || got[0][:10] == later[:10] {
		t.Errorf("the time part: %s %s %s", got[0][:10], got[4][:10], later[:10])
	}
	// The random part that overflows carries into the byte before it.
	v := &ulidSource{entropy: bytes.NewReader(bytes.Repeat([]byte{0xff}, 10))}
	a, _ := v.next(at)
	b, _ := v.next(at)
	if a >= b {
		t.Errorf("after an all-ones random part the next id %s does not sort after %s", b, a)
	}
	// The ids of the process, made as fast as it can.
	prev := NewEventID()
	for i := 0; i < 2000; i++ {
		id := NewEventID()
		if id <= prev {
			t.Fatalf("id %d %s does not sort after the one before it, %s", i, id, prev)
		}
		prev = id
	}
}
