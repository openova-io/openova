package boot

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

var errAway = errors.New("connection refused")

// clock records the waits instead of waiting.
type clock struct{ waits []time.Duration }

func (c *clock) sleep(_ context.Context, d time.Duration) error {
	c.waits = append(c.waits, d)
	return nil
}

func TestUntilReturnsWhatTheStoreAnswersOnceItIsBack(t *testing.T) {
	c, tries := &clock{}, 0
	got, err := Until(context.Background(), Wait{First: time.Second, Longest: 4 * time.Second, Budget: time.Minute, Sleep: c.sleep}, "store",
		func(context.Context) (string, error) {
			if tries++; tries < 6 {
				return "", errAway
			}
			return "connected", nil
		})
	if err != nil || got != "connected" {
		t.Fatalf("got %q, %v", got, err)
	}
	want := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 4 * time.Second, 4 * time.Second}
	if !slices.Equal(c.waits, want) {
		t.Errorf("waits %v, want %v", c.waits, want)
	}
}

func TestUntilStopsAtTheBudgetWithTheLastError(t *testing.T) {
	c := &clock{}
	_, err := Until(context.Background(), Wait{First: 2 * time.Second, Longest: 4 * time.Second, Budget: 7 * time.Second, Sleep: c.sleep}, "the cache",
		func(context.Context) (int, error) { return 0, errAway })
	if !errors.Is(err, errAway) || !strings.Contains(err.Error(), "the cache: not reached after 4 attempts in 7s") {
		t.Fatalf("err = %v", err)
	}
	if want := []time.Duration{2 * time.Second, 4 * time.Second, time.Second}; !slices.Equal(c.waits, want) {
		t.Errorf("waits %v, want %v", c.waits, want)
	}
}

func TestUntilWithTheZeroWaitTriesOnce(t *testing.T) {
	tries := 0
	_, err := Until(context.Background(), Wait{}, "store", func(context.Context) (int, error) { tries++; return 0, errAway })
	if !errors.Is(err, errAway) || tries != 1 {
		t.Errorf("tries = %d, err = %v", tries, err)
	}
}

func TestUntilEndsWithItsContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	tries := 0
	_, err := Until(ctx, Wait{First: time.Hour, Longest: time.Hour, Budget: 2 * time.Hour}, "store",
		func(context.Context) (int, error) {
			tries++
			time.AfterFunc(10*time.Millisecond, cancel)
			return 0, errAway
		})
	if !errors.Is(err, context.Canceled) || !errors.Is(err, errAway) || tries != 1 {
		t.Errorf("tries = %d, err = %v", tries, err)
	}
}

func TestUntilLimitsEachAttempt(t *testing.T) {
	_, _ = Until(context.Background(), Wait{}, "store", func(ctx context.Context) (int, error) {
		end, ok := ctx.Deadline()
		if !ok || time.Until(end) > attemptLimit {
			t.Errorf("an attempt has no limit of %s (deadline %v, %v)", attemptLimit, end, ok)
		}
		return 0, nil
	})
}

func TestGateAnswers503UntilTheServiceHandsOverItsHandler(t *testing.T) {
	gate := &Gate{}
	ask := func(path string) (int, string) {
		rec := httptest.NewRecorder()
		gate.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		return rec.Code, rec.Body.String()
	}
	for _, path := range []string{"/healthz", "/billing/quote"} {
		if code, _ := ask(path); code != http.StatusServiceUnavailable {
			t.Errorf("%s answers %d before Handle, want 503", path, code)
		}
	}
	gate.Handle(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "service "+r.URL.Path) }))
	if code, body := ask("/healthz"); code != http.StatusOK || body != "service /healthz" {
		t.Errorf("after Handle: %d %q", code, body)
	}
}
