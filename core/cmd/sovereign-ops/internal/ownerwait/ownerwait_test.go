package ownerwait

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

var at = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

func same(s string) string { return s }

func TestAWaitIsRecordedThroughItsWrappers(t *testing.T) {
	cause := errors.New("cause")
	err := fmt.Errorf("a sub-step: %w", &Error{Reason: OwnKeyRequired, Provider: "somecloud", Fields: []string{"a", "b"}, Err: fmt.Errorf("no key: %w", cause)})
	if !errors.Is(err, cause) {
		t.Fatal("the wait hides its cause")
	}
	got := Patch(err, "ownership-pivot", at, func(s string) string { return strings.ReplaceAll(s, "cause", "***") }, nil)
	var w Wait
	if e := json.Unmarshal([]byte(got[KeyWait]), &w); e != nil {
		t.Fatal(e)
	}
	want := Wait{Reason: OwnKeyRequired, Step: "ownership-pivot", Provider: "somecloud", Detail: "no key: ***", CheckedAt: "2026-01-02T03:04:05Z"}
	if w != want {
		t.Errorf("wait = %+v, want %+v", w, want)
	}
	if got[KeyStep] != "ownership-pivot" {
		t.Errorf("%s = %q", KeyStep, got[KeyStep])
	}
	if got[KeyRequest] != `{"provider":"somecloud","fields":["a","b"]}` {
		t.Errorf("%s = %q", KeyRequest, got[KeyRequest])
	}
}

func TestAWaitWithoutAKeyLeavesTheRequestAlone(t *testing.T) {
	got := Patch(&Error{Reason: BootstrapKeyStillValid, Provider: "somecloud", Err: errors.New(strings.Repeat("ü", 2*maxDetail))}, "parent-release", at, same, nil)
	if _, there := got[KeyRequest]; there {
		t.Errorf("the wait writes %s: %q", KeyRequest, got[KeyRequest])
	}
	var w Wait
	if e := json.Unmarshal([]byte(got[KeyWait]), &w); e != nil || len([]rune(w.Detail)) != maxDetail {
		t.Errorf("detail of %d characters, error %v", len([]rune(w.Detail)), e)
	}
}

func TestAnyOtherEndRemovesTheWait(t *testing.T) {
	held := map[string]string{KeyWait: "{}", KeyStep: "ownership-pivot"}
	for name, err := range map[string]error{"success": nil, "another error": errors.New("no network")} {
		got := Patch(err, "ownership-pivot", at, same, held)
		if len(got) != 2 || got[KeyWait] != "" || got[KeyStep] != "" {
			t.Errorf("%s: patch %v", name, got)
		}
		if got := Patch(err, "ownership-pivot", at, same, map[string]string{}); got != nil {
			t.Errorf("%s: a status without a wait is written: %v", name, got)
		}
	}
}

func TestAPackWithoutACloudKeyRequestsNone(t *testing.T) {
	if got := RequestValue("somecloud", nil); got != "" {
		t.Errorf("request %q", got)
	}
}

func TestAPatchThatIsNotWrittenIsSaid(t *testing.T) {
	cause := errors.New("cause")
	clean := func(s string) string { return strings.ReplaceAll(s, "value", "***") }
	for name, c := range map[string]struct {
		err      error
		patch    map[string]string
		refusals int
		tries    int
		said     bool
	}{
		"nothing to write":           {err: cause},
		"written at the first try":   {err: cause, patch: map[string]string{"a": "b"}, tries: 1},
		"written at the last try":    {err: cause, patch: map[string]string{"a": "b"}, refusals: 2, tries: 3},
		"never written, run failed":  {err: cause, patch: map[string]string{"a": "b"}, refusals: 9, tries: 3, said: true},
		"never written, run passed":  {patch: map[string]string{"a": "b"}, refusals: 9, tries: 3, said: true},
		"written late, run passed":   {patch: map[string]string{"a": "b"}, refusals: 1, tries: 2},
		"nothing to write, all well": {},
	} {
		t.Run(name, func(t *testing.T) {
			tries := 0
			evidence, err := Record(context.Background(), []string{"done"}, c.err, c.patch, clean, func(map[string]string) error {
				if tries++; tries <= c.refusals {
					return errors.New("refused value")
				}
				return nil
			})
			if tries != c.tries {
				t.Errorf("%d tries, want %d", tries, c.tries)
			}
			if !errors.Is(err, c.err) {
				t.Errorf("the run ends with %v, want the kind of %v", err, c.err)
			}
			all := strings.Join(evidence, " ")
			if err != nil {
				all += err.Error()
			}
			if strings.Contains(all, "refused ***") != c.said || strings.Contains(all, "value") {
				t.Errorf("said: %q", all)
			}
		})
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	tries := 0
	if _, err := Record(ctx, nil, cause, map[string]string{"a": "b"}, clean, func(map[string]string) error { tries++; return cause }); tries != 1 || !errors.Is(err, cause) {
		t.Errorf("an ended run: %d tries, %v", tries, err)
	}
}
