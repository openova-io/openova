// Package yamltext writes a value into a YAML document as text: the document
// holds exactly the value, whatever it is.
package yamltext

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"text/template"
)

// Template returns an empty text template whose function "yaml" writes its
// argument with String.
func Template(name string) *template.Template {
	return template.New(name).Funcs(template.FuncMap{"yaml": String})
}

// String returns s as one double-quoted YAML scalar on one line.
func String(s string) (string, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(s); err != nil {
		return "", fmt.Errorf("encode a value: %w", err)
	}
	var out strings.Builder
	for _, r := range strings.TrimSuffix(buf.String(), "\n") {
		// These signs are written as escapes.
		if (r >= 0x7f && r <= 0x9f) || r == 0xfeff || r == 0xfffe || r == 0xffff {
			fmt.Fprintf(&out, `\u%04x`, r)
			continue
		}
		out.WriteRune(r)
	}
	return out.String(), nil
}
