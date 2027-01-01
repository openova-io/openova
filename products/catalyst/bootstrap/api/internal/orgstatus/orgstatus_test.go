package orgstatus

import (
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestNotReady(t *testing.T) {
	other := map[string]any{"type": "DNSReady", "status": "False", "message": "another step"}
	for name, tc := range map[string]struct {
		conditions []any
		want       string
	}{
		"no status yet":       {nil, ""},
		"another condition":   {[]any{other}, ""},
		"ready":               {[]any{map[string]any{"type": "Ready", "status": "True", "message": "all steps done"}}, ""},
		"not ready":           {[]any{other, map[string]any{"type": "Ready", "status": "False", "message": " no owner yet "}}, "no owner yet"},
		"without a message":   {[]any{map[string]any{"type": "Ready", "status": "False"}}, ""},
		"not a condition map": {[]any{"Ready"}, ""},
	} {
		obj := &unstructured.Unstructured{Object: map[string]any{}}
		if tc.conditions != nil {
			obj.Object["status"] = map[string]any{"conditions": tc.conditions}
		}
		if got := NotReady(obj); got != tc.want {
			t.Errorf("%s: got %q, want %q", name, got, tc.want)
		}
	}
}
