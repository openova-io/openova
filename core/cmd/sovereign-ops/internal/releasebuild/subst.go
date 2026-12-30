package releasebuild

import (
	"fmt"
	"regexp"
	"strings"

	"sigs.k8s.io/yaml"
)

var varName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*`)

// substitute is Flux's post-build substitution as the repository models it
// (tools/guards/cmd/image-path, scripts/check-kit-render-equivalence.sh):
// ${NAME}, ${NAME:-d}, ${NAME:=d} give the value when it is set and not
// empty, else the default; ${NAME-d}, ${NAME=d} give the value when it is
// set, else the default; a default may hold further ${...}; an unset name
// gives the empty text; "$$" gives "$"; "$NAME" without braces stays.
func substitute(text string, vars map[string]string) (string, error) {
	var b strings.Builder
	for i := 0; i < len(text); {
		switch {
		case strings.HasPrefix(text[i:], "$$"):
			b.WriteByte('$')
			i += 2
		case strings.HasPrefix(text[i:], "${"):
			end, err := closing(text, i+2)
			if err != nil {
				return "", err
			}
			v, err := evaluate(text[i+2:end], vars)
			if err != nil {
				return "", err
			}
			b.WriteString(v)
			i = end + 1
		default:
			b.WriteByte(text[i])
			i++
		}
	}
	return b.String(), nil
}

func closing(text string, i int) (int, error) {
	depth := 0
	for ; i < len(text); i++ {
		switch {
		case strings.HasPrefix(text[i:], "$$"):
			i++
		case strings.HasPrefix(text[i:], "${"):
			depth++
			i++
		case text[i] == '}':
			if depth == 0 {
				return i, nil
			}
			depth--
		}
	}
	return 0, fmt.Errorf("a ${ is not closed")
}

func evaluate(expr string, vars map[string]string) (string, error) {
	name := varName.FindString(expr)
	if name == "" {
		return "", fmt.Errorf("unsupported substitution ${%s}", expr)
	}
	rest := expr[len(name):]
	value, set := vars[name]
	if rest == "" {
		return value, nil
	}
	for _, op := range []string{":-", ":=", "-", "="} {
		if !strings.HasPrefix(rest, op) {
			continue
		}
		if set && (value != "" || !strings.HasPrefix(op, ":")) {
			return value, nil
		}
		return substitute(rest[len(op):], vars)
	}
	return "", fmt.Errorf("unsupported substitution ${%s}", expr)
}

// substitutionDisabled: Flux leaves an object as it is written when its label
// or annotation kustomize.toolkit.fluxcd.io/substitute is "disabled", as a
// ConfigMap that carries a shell script does.
func substitutionDisabled(doc []byte) bool {
	var o struct {
		Metadata struct {
			Labels      map[string]string `json:"labels"`
			Annotations map[string]string `json:"annotations"`
		} `json:"metadata"`
	}
	const key = "kustomize.toolkit.fluxcd.io/substitute"
	return yaml.Unmarshal(doc, &o) == nil && (o.Metadata.Labels[key] == "disabled" || o.Metadata.Annotations[key] == "disabled")
}

// stripCommentLines drops the lines that are only a YAML comment, which Flux
// never reads and which may hold a ${ that is not closed.
func stripCommentLines(text string) string {
	lines := strings.Split(text, "\n")
	out := lines[:0]
	for _, l := range lines {
		if !strings.HasPrefix(strings.TrimSpace(l), "#") {
			out = append(out, l)
		}
	}
	return strings.Join(out, "\n")
}

// parseVars reads a values file: one KEY=VALUE a line, the value is the rest
// of the line; empty lines and lines starting with # are skipped.
func parseVars(name string, text []byte, into map[string]string) error {
	for _, line := range strings.Split(string(text), "\n") {
		if strings.TrimSpace(line) == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok || varName.FindString(k) != k {
			return fmt.Errorf("%s: %q is not KEY=VALUE", name, line)
		}
		into[k] = v
	}
	return nil
}
