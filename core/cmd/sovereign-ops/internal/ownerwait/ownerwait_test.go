package ownerwait

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
)

func TestAnOldWaitIsRemoved(t *testing.T) {
	for name, c := range map[string]struct{ status, want map[string]string }{
		"nothing stands":         {map[string]string{"release.access-revoke": "done"}, nil},
		"a wait and its request": {map[string]string{KeyWait: "{}", KeyStep: "ownership-pivot", KeyRequest: "{}"}, map[string]string{KeyWait: "", KeyStep: "", KeyRequest: ""}},
		"the request alone":      {map[string]string{KeyRequest: "{}"}, map[string]string{KeyRequest: ""}},
		"the time of a dead key": {map[string]string{KeyBootstrapDeadAt: "2026-01-02T03:04:05Z"}, nil},
	} {
		if got := Patch(c.status); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: patch %v, want %v", name, got, c.want)
		}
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
