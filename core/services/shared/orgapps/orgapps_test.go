package orgapps

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestCheck(t *testing.T) {
	list := func(n int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = fmt.Sprintf("%063d", i)
		}
		return out
	}
	for name, tc := range map[string]struct {
		apps []string
		want string
	}{
		"none":            {nil, ""},
		"a slug":          {[]string{"rocket-chat"}, ""},
		"an id":           {[]string{"0b9f0e3c-3f3e-4a55-9d5e-0a4f1f1e2d3c"}, ""},
		"at the limit":    {list(Max), ""},
		"one above it":    {list(Max + 1), TooMany()},
		"an empty entry":  {[]string{"wordpress", ""}, NotAName},
		"a long entry":    {[]string{strings.Repeat("a", 64)}, NotAName},
		"another sign":    {[]string{"word press"}, NotAName},
		"a control sign":  {[]string{"wordpress\n"}, NotAName},
		"a sign to widen": {[]string{"\x00"}, NotAName},
	} {
		if got := Check(tc.apps); got != tc.want {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
	raw, err := json.Marshal(list(Max))
	if err != nil || len(raw) > 18<<10 {
		t.Errorf("the longest list has %d bytes (%v), want at most 18 KiB", len(raw), err)
	}
}
