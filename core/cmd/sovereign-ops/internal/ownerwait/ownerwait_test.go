package ownerwait

import (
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
