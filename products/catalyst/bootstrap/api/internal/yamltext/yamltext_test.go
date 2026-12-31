package yamltext

import (
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

func TestTemplate_TheDocumentHoldsExactlyTheValue(t *testing.T) {
	tpl, err := Template("x").Parse("a: {{yaml .}}\nb:\n  - {{yaml .}}\n")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"", "Acme", "Acme: Bau", "Acme # Co", "- Acme", "Acme\nBau", "\r\n\t", `"quoted" \ 'single'`, "{{.}}", "<&>", "true", "null", "1.10", "0x1f", "~",
		"*a", "&a", "!a", "%a", "@a", "`a", "شركة", "\U0001F600", "\x00\x1f\u007f\u0085\u009f\u00a0\u2028\u2029\ufeff\ufffe\uffff",
	} {
		var out strings.Builder
		if err := tpl.Execute(&out, want); err != nil {
			t.Fatal(err)
		}
		var got struct {
			A *string  `json:"a"`
			B []string `json:"b"`
		}
		if err := yaml.UnmarshalStrict([]byte(out.String()), &got); err != nil {
			t.Errorf("%q does not parse: %v\n%s", want, err, out.String())
			continue
		}
		if got.A == nil || *got.A != want || len(got.B) != 1 || got.B[0] != want {
			t.Errorf("document holds %+v, want %q twice", got, want)
		}
	}
}
