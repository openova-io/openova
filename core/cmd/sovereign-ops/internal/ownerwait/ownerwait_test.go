package ownerwait

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
)

func TestAnOldWaitIsRemoved(t *testing.T) {
	refused := fmt.Errorf("credential-install: %w", &KeyRefused{Provider: "aws", Fields: []string{"a", "b"}, Err: errors.New("refused")})
	request := `{"fields":["a","b"],"provider":"aws"}`
	for name, c := range map[string]struct {
		status map[string]string
		err    error
		want   map[string]string
	}{
		"nothing stands":         {map[string]string{"release.access-revoke": "done"}, nil, nil},
		"a wait and its request": {map[string]string{KeyWait: "{}", KeyStep: "ownership-pivot", KeyRequest: "{}"}, nil, map[string]string{KeyWait: "", KeyStep: "", KeyRequest: ""}},
		"the request alone":      {map[string]string{KeyRequest: "{}"}, nil, map[string]string{KeyRequest: ""}},
		"the time of a dead key": {map[string]string{KeyBootstrapDeadAt: "2026-01-02T03:04:05Z"}, nil, nil},
		"every key is refused":   {map[string]string{KeyWait: "{}"}, refused, map[string]string{KeyWait: "", KeyRequest: request}},
		"refused once more":      {map[string]string{KeyRequest: request}, refused, nil},
		"a cloud not taken over": {map[string]string{KeyRequest: request}, fmt.Errorf("release-call: %w", &PivotOwed{Err: errors.New("r1")}), map[string]string{KeyPivotOwed: "true"}},
		"the pivot has run":      {map[string]string{KeyPivotOwed: "true"}, nil, map[string]string{KeyPivotOwed: ""}},
		"the pivot has failed":   {map[string]string{KeyPivotOwed: "true"}, errors.New("no answer"), nil},
		"another error":          {map[string]string{KeyRequest: request, KeyStep: "s"}, errors.New("no answer"), map[string]string{KeyStep: ""}},
	} {
		if got := Patch(c.status, c.err); !reflect.DeepEqual(got, c.want) {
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

// TestNoCutoverStepCanWaitForTheOwner: outside this package the code of
// sovereign-ops names none of the wait's keys as text, and names them through
// this package only to empty them or to ask whether the request stands.
func TestNoCutoverStepCanWaitForTheOwner(t *testing.T) {
	text := regexp.MustCompile(`"` + "(" + KeyWait + "|" + KeyStep + "|" + KeyRequest + `)"`)
	named := regexp.MustCompile(`ownerwait\.Key(Wait|Step|Request)\b(: ""|\] != "")?`)
	files := 0
	err := filepath.WalkDir("../..", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") || path == "../../internal/ownerwait/ownerwait.go" {
			return err
		}
		raw, err := os.ReadFile(filepath.Clean(path))
		if err != nil {
			return err
		}
		files++
		if m := text.Find(raw); m != nil {
			t.Errorf("%s names %s: a step could wait for the owner", path, m)
		}
		for _, m := range named.FindAllSubmatch(raw, -1) {
			if len(m[2]) == 0 {
				t.Errorf("%s uses %s for more than to empty it or to see whether it stands", path, m[0])
			}
		}
		return nil
	})
	if err != nil || files < 50 {
		t.Fatalf("%d files read: %v", files, err)
	}
	for k, v := range Patch(map[string]string{KeyWait: "{}", KeyStep: "s", KeyRequest: "{}"}, nil) {
		if v != "" {
			t.Errorf("Patch writes %q to %s", v, k)
		}
	}
}
