package closure

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
)

// The platforms of an index are read by its digest; an image that is no index
// names none, and bytes of another digest are refused.
func TestPlatformsOfAnIndex(t *testing.T) {
	f := newFake(t)
	r := f.client("")
	both, _ := f.platforms("a/both", "both", "linux/amd64", "linux/arm64")
	if got, err := r.platforms(t.Context(), "a/both", both); err != nil || strings.Join(got, " ") != "linux/amd64 unknown/unknown linux/arm64 unknown/unknown" {
		t.Errorf("an index of two platforms with their attestations: %q %v", got, err)
	}
	one := f.image("a/one", "layer")
	if got, err := r.platforms(t.Context(), "a/one", one); err != nil || len(got) != 0 {
		t.Errorf("an image that is no index: %q %v", got, err)
	}
	f.locked(func() { f.tamper[both] = []byte(`{"manifests":[]}`) })
	if got, err := r.platforms(t.Context(), "a/both", both); err == nil {
		t.Errorf("bytes of another digest were read: %q", got)
	}
	if got, err := r.platforms(t.Context(), "a/gone", both); err == nil {
		t.Errorf("an image the registry does not hold was read: %q", got)
	}
}

// A missed answer is asked again after a wait that doubles, or after the
// Retry-After that is longer; the attempts, one wait and the waits of a run
// have a bound; a refusal is not asked again.
func TestAMissedAnswerIsAskedAgain(t *testing.T) {
	type answer struct {
		code  int
		after string
	}
	const s = time.Second
	down := slices.Repeat([]answer{{503, ""}}, 9)
	for _, c := range []struct {
		name    string
		answers []answer // the first ones; then the index
		left    time.Duration
		waits   []time.Duration
		asked   int
		fails   string
	}{
		{"503 once", []answer{{503, ""}}, indexWaits, []time.Duration{2 * s}, 2, ""},
		{"408, 500, 502", []answer{{408, ""}, {500, ""}, {502, ""}}, indexWaits, []time.Duration{2 * s, 4 * s, 8 * s}, 4, ""},
		{"429 with Retry-After", []answer{{429, "7"}}, indexWaits, []time.Duration{7 * s}, 2, ""},
		{"503 with Retry-After", []answer{{503, "9"}}, indexWaits, []time.Duration{9 * s}, 2, ""},
		{"a shorter Retry-After", []answer{{429, "1"}}, indexWaits, []time.Duration{2 * s}, 2, ""},
		{"429 without one", []answer{{429, ""}}, indexWaits, []time.Duration{2 * s}, 2, ""},
		{"stays 503", down, indexWaits, []time.Duration{2 * s, 4 * s, 8 * s}, 4, "HTTP 503 (asked 4 times)"},
		{"a Retry-After beyond the bound", []answer{{429, "3600"}}, indexWaits, nil, 1, "HTTP 429 (asked 1 times)"},
		{"the run has waited enough", down, 3 * s, []time.Duration{2 * s}, 2, "HTTP 503 (asked 2 times)"},
		{"404", []answer{{404, ""}}, indexWaits, nil, 1, errNotFound.Error()},
		{"403", []answer{{403, ""}}, indexWaits, nil, 1, "HTTP 403"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFake(t)
			both, _ := f.platforms("a/both", "both", "linux/amd64", "linux/arm64")
			asked := 0
			f.locked(func() {
				f.refuse = func(string, string) (int, string, string) {
					asked++
					if asked > len(c.answers) {
						return 0, "", ""
					}
					return c.answers[asked-1].code, c.answers[asked-1].after, ""
				}
			})
			var waits []time.Duration
			x := &IndexReader{left: c.left, sleep: func(_ context.Context, d time.Duration) error { waits = append(waits, d); return nil }}
			got, err := x.platforms(t.Context(), f.client(""), "a/both", both)
			f.locked(func() {
				if asked != c.asked || !slices.Equal(waits, c.waits) {
					t.Errorf("asked %d times after the waits %v, want %d and %v", asked, waits, c.asked, c.waits)
				}
			})
			if c.fails == "" && (err != nil || !slices.Contains(got, "linux/arm64")) {
				t.Errorf("%q %v", got, err)
			}
			if c.fails != "" && (err == nil || !strings.HasSuffix(err.Error(), c.fails)) {
				t.Errorf("the error is %v, want one that ends with %q", err, c.fails)
			}
		})
	}
}

// A connection that breaks is a missed answer too, and a run that ends does not
// wait.
func TestABrokenConnectionAndAnEndedRun(t *testing.T) {
	f := newFake(t)
	both, _ := f.platforms("a/both", "both", "linux/amd64")
	asked := 0
	f.locked(func() {
		f.refuse = func(string, string) (int, string, string) {
			if asked++; asked == 1 {
				panic(http.ErrAbortHandler)
			}
			return 0, "", ""
		}
	})
	waits := 0
	x := &IndexReader{left: indexWaits, sleep: func(context.Context, time.Duration) error { waits++; return nil }}
	if got, err := x.platforms(t.Context(), f.client(""), "a/both", both); err != nil || !slices.Contains(got, "linux/amd64") || waits != 1 {
		t.Errorf("after a broken connection: %q %v, %d waits", got, err, waits)
	}
	f.locked(func() { f.refuse = func(string, string) (int, string, string) { return 503, "", "" } })
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	x.sleep = func(ctx context.Context, d time.Duration) error { cancel(); return sleepFor(ctx, d) }
	if _, err := x.platforms(ctx, f.client(""), "a/both", both); !errors.Is(err, context.Canceled) {
		t.Errorf("a run that ended: %v", err)
	}
}
