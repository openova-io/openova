package switched

import (
	"context"
	"errors"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

var (
	silent = map[string]string(nil)
	origin = map[string]string{"SOVEREIGN_CONSUME": "origin"}
	local  = map[string]string{"SOVEREIGN_CONSUME": "local"}
)

func writes(cs *fake.Clientset) int {
	n := 0
	for _, a := range cs.Actions() {
		if a.GetVerb() != "get" {
			n++
		}
	}
	return n
}

func saw(t *testing.T, r *Record, cs *fake.Clientset, data map[string]string) {
	t.Helper()
	if err := r.Saw(context.Background(), cs, data); err != nil {
		t.Fatal(err)
	}
}

func TestTheSwitchIsRememberedByTheNextProcess(t *testing.T) {
	ctx, cs := context.Background(), fake.NewSimpleClientset()
	first := New("writer")
	saw(t, first, cs, origin)
	if err := first.Silent(ctx, cs, silent); err != nil || writes(cs) != 0 {
		t.Fatalf("before the switch: %v and %d writes, want none", err, writes(cs))
	}
	saw(t, first, cs, local)
	saw(t, first, cs, local)
	if n := writes(cs); n != 1 {
		t.Fatalf("the switch seen twice made %d writes, want 1", n)
	}
	for name, r := range map[string]*Record{"the same process": first, "the next process": New("writer")} {
		if err := r.Silent(ctx, cs, silent); !errors.Is(err, ErrHeld) {
			t.Errorf("%s: %v, want ErrHeld", name, err)
		}
		if err := r.Silent(ctx, cs, map[string]string{"MAIL_MODE": "local"}); !errors.Is(err, ErrHeld) {
			t.Errorf("%s, a document without the key: %v, want ErrHeld", name, err)
		}
		if err := r.Silent(ctx, cs, local); err != nil {
			t.Errorf("%s: a document that says local is %v", name, err)
		}
	}
	if err := New("another").Silent(ctx, cs, silent); err != nil {
		t.Errorf("another writer's record: %v", err)
	}
}

func TestTheWayBackIsRememberedToo(t *testing.T) {
	ctx, cs := context.Background(), fake.NewSimpleClientset()
	saw(t, New("writer"), cs, local)
	back := New("writer")
	saw(t, back, cs, origin)
	if err := back.Silent(ctx, cs, silent); err != nil {
		t.Fatalf("after the way back: %v", err)
	}
	saw(t, back, cs, local)
	if err := New("writer").Silent(ctx, cs, silent); !errors.Is(err, ErrHeld) {
		t.Fatalf("after the second switch: %v, want ErrHeld", err)
	}
}

// Another replica sees the switch after this one has found none on record.
func TestNoSwitchIsNotKept(t *testing.T) {
	ctx, cs := context.Background(), fake.NewSimpleClientset()
	r := New("writer")
	if err := r.Silent(ctx, cs, silent); err != nil {
		t.Fatal(err)
	}
	saw(t, New("writer"), cs, local)
	if err := r.Silent(ctx, cs, silent); !errors.Is(err, ErrHeld) {
		t.Fatalf("got %v, want ErrHeld", err)
	}
}

func TestARecordThatCannotBeReachedIsNeverNoSwitch(t *testing.T) {
	ctx, cs := context.Background(), fake.NewSimpleClientset()
	fail := true
	cs.PrependReactor("*", "leases", func(k8stesting.Action) (bool, runtime.Object, error) {
		return fail, nil, errors.New("boom")
	})
	r := New("writer")
	if err := r.Silent(ctx, cs, silent); err == nil || errors.Is(err, ErrHeld) {
		t.Fatalf("Silent = %v, want the error of the read", err)
	}
	if err := r.Saw(ctx, cs, local); err == nil {
		t.Fatal("a record that was not written is no error")
	}
	fail = false
	saw(t, r, cs, local) // the failed one was not kept as done
	if l, err := cs.CoordinationV1().Leases(r.namespace).Get(ctx, r.name, metav1.GetOptions{}); err != nil || l.Annotations[AnnotationConsume] != "local" {
		t.Fatalf("the Lease is %+v, %v", l, err)
	}
}
