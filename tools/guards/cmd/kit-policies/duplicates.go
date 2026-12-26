package main

import (
	"fmt"
	"strings"
)

// duplicateQuery prints one line for every mapping of the documents that holds a key
// twice: the object, the path of the mapping and the keys.
const duplicateQuery = `(.kind + "/" + .metadata.name) as $o
	| .. | select(tag == "!!map")
	| select((keys | length) != (keys | unique | length))
	| $o + ": " + (path | join(".")) + ": " + (keys | group_by(.) | map(select(length > 1) | .[0]) | join(","))`

// duplicateKeys returns a finding for every mapping of a render that holds a key twice.
// helm template keeps one of the two in silence; the post-render of helm-controller
// refuses the whole release ("mapping key ... already defined"), so the chart renders
// here and installs nowhere. yq, unlike encoding/json, still sees both.
func (e *env) duplicateKeys(file, chart string, render []byte) ([]string, error) {
	b, err := e.cmd(render, "", nil, "yq", "-N", duplicateQuery, "-")
	if err != nil {
		return nil, err
	}
	var out []string
	for _, line := range strings.Split(string(b), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			out = append(out, fmt.Sprintf("kit-policies: DUPLICATE KEY %s; Flux refuses the whole release; rendered by %s (chart %s)", line, file, chart))
		}
	}
	return out, nil
}
