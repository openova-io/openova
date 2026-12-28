package parentcall

import (
	"strings"
	"testing"
)

func TestRefusal(t *testing.T) {
	for body, want := range map[string]string{
		`{"ok":false,"error":"sealed"}`: "sealed",
		" upstream connect error\n":     "upstream connect error",
		"":                              "the receiver gave no reason",
		strings.Repeat("x", 9000):       strings.Repeat("x", 4096),
	} {
		if got := Refusal(strings.NewReader(body)).Error(); got != want {
			t.Errorf("Refusal(%.30q) = %.60q", body, got)
		}
	}
}
