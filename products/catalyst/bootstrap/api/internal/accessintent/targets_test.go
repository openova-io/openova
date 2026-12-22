package accessintent

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// kindSpecs is a complete section of each kind of target.
func kindSpecs() map[string]any {
	return map[string]any{
		"pod":      map[string]any{"selector": map[string]any{"app": "db"}},
		"ssh":      map[string]any{"host": "vm1.example.org", "principals": []any{"ops", "reader"}},
		"database": map[string]any{"cluster": "orders", "database": "orders", "modes": []any{"ro", "rw"}},
		"rdp":      map[string]any{"host": "win1.example.org", "domain": "EXAMPLE", "library": []any{"svc-a"}},
		"web":      map[string]any{"url": "https://app.example.org/", "allowedHosts": []any{"app.example.org"}},
	}
}

// TestPutTargetKindRules: a target the definition's rules on spec refuse
// (the section of its kind and no other; 55m for database and rdp, an
// omitted maxDuration counting as the default 1h) is 422 with the
// definition's own sentence and commits nothing. Committed, it would never be
// applied, and neither a change nor a deletion of it would pass again.
func TestPutTargetKindRules(t *testing.T) {
	put := func(t *testing.T, spec map[string]any, text string) {
		t.Helper()
		e := newEnv(t)
		status, _, body := e.do(admin, "PUT", "/targets/shop/x", map[string]any{"spec": spec})
		if text == "" {
			if status != http.StatusAccepted || e.file(pluralTargets, "shop", "x") == nil {
				t.Errorf("PUT %v = %d %v, want 202 and a file", spec, status, body)
			}
			return
		}
		if status != http.StatusUnprocessableEntity || body["error"] != "schema-invalid" || !strings.Contains(message(body), text) || e.file(pluralTargets, "shop", "x") != nil {
			t.Errorf("PUT %v = %d %v, want 422 schema-invalid with %q and no file", spec, status, body, text)
		}
	}
	for kind := range kindSpecs() {
		t.Run(kind, func(t *testing.T) {
			short := map[string]any{"maxDuration": "55m"}
			put(t, map[string]any{"kind": kind, kind: kindSpecs()[kind], "policy": short}, "")
			put(t, map[string]any{"kind": kind, "policy": short}, fmt.Sprintf("spec.%s is required when spec.kind is %s", kind, kind))
			for other, section := range kindSpecs() {
				if other != kind {
					put(t, map[string]any{"kind": kind, kind: kindSpecs()[kind], other: section, "policy": short}, fmt.Sprintf("spec.%s is required when spec.kind is %s, and forbidden otherwise", other, other))
				}
			}
			tooLong := ""
			if kind == "database" || kind == "rdp" {
				tooLong = "spec.policy.maxDuration must be at most 55m when spec.kind is " + kind
			}
			put(t, map[string]any{"kind": kind, kind: kindSpecs()[kind]}, tooLong)
			put(t, map[string]any{"kind": kind, kind: kindSpecs()[kind], "policy": map[string]any{"maxDuration": "56m"}}, tooLong)
		})
	}
}
