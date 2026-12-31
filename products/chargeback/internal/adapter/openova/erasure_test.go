package openova

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/chargeback/internal/bus"
	"github.com/openova-io/openova/products/chargeback/internal/store"
)

const erasureRequested = `{"erasureId":"4c5a0c52-7c1b-4f0e-9d3a-1f2e3d4c5b6a","userId":"u-1","addressDigest":"` +
	`0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef","keepMonths":84}`

func TestDecodeErasureRequested(t *testing.T) {
	got, err := DecodeErasureRequested([]byte(strings.Replace(erasureRequested, "{", `{"later":1,`, 1)))
	want := store.ErasureRequest{ID: "4c5a0c52-7c1b-4f0e-9d3a-1f2e3d4c5b6a", KeepMonths: 84,
		AddressDigest: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"}
	if err != nil || got != want {
		t.Fatalf("got %+v, %v; want %+v", got, err, want)
	}
	for name, data := range map[string]string{
		"not JSON":     `{`,
		"two values":   erasureRequested + `{}`,
		"no id":        strings.Replace(erasureRequested, "erasureId", "x", 1),
		"no user":      strings.Replace(erasureRequested, "userId", "x", 1),
		"no digest":    strings.Replace(erasureRequested, "addressDigest", "x", 1),
		"an address":   strings.Replace(erasureRequested, "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", "a@b.example", 1),
		"no time":      strings.Replace(erasureRequested, "keepMonths", "x", 1),
		"keeping none": strings.Replace(erasureRequested, "84", "0", 1),
	} {
		if _, err := DecodeErasureRequested([]byte(data)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

type eraserFunc func(store.ErasureRequest) error

func (f eraserFunc) EraseCustomer(_ context.Context, r store.ErasureRequest) error { return f(r) }

// A request the store did not finish must come again; one nobody can read
// must not hold the others up.
func TestErasureRequestedHandler(t *testing.T) {
	calls := 0
	h := ErasureRequestedHandler(eraserFunc(func(store.ErasureRequest) error {
		calls++
		if calls == 1 {
			return errors.New("down")
		}
		return nil
	}))
	batch := []bus.Message{{Data: []byte(erasureRequested)}, {Data: []byte(`{}`)}, {Data: []byte(erasureRequested)}}
	if ack := h(context.Background(), batch); !reflect.DeepEqual(ack, []int{1, 2}) {
		t.Fatalf("ack %v, want [1 2]", ack)
	}
}
