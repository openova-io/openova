package quota

import (
	"context"
	"testing"
)

func TestForget(t *testing.T) {
	b := replica(t, slow())
	gone, stays := Ask{CallerID: fresh(t), Channel: "mail"}, Ask{CallerID: fresh(t) + "-stays", Channel: "mail"}
	sign := gone
	sign.Credential = true
	for _, a := range []Ask{gone, sign, stays} {
		take(t, b, a)
	}
	for range 2 {
		if err := b.Forget(context.Background(), []string{gone.CallerID}, []string{"mail"}); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		ask  Ask
		used int
	}{{gone, 0}, {sign, 0}, {stays, 1}} {
		u, err := b.Use(context.Background(), tc.ask.CallerID, "mail", tc.ask.Credential)
		if err != nil || u.Burst-u.Remaining != tc.used {
			t.Errorf("%s, credential %t: %d used, want %d (%v)", tc.ask.CallerID, tc.ask.Credential, u.Burst-u.Remaining, tc.used, err)
		}
	}
}

func TestForgetWithoutValkey(t *testing.T) {
	b := New(failing{}, slow(), &fixed{})
	take(t, b, Ask{CallerID: "a", Channel: "mail"})
	if err := b.Forget(context.Background(), []string{"a"}, []string{"mail"}); err == nil {
		t.Error("done although the shared counters could not be reached")
	}
	if len(b.local.full) != 0 {
		t.Error("the replica's own counter is left")
	}
	if err := b.Forget(context.Background(), []string{"a"}, nil); err != nil {
		t.Errorf("without a channel there is no counter: %v", err)
	}
}
