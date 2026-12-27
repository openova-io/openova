package bootstrapkit

// Flux substitutes variables in the text kustomize built, where a string that
// needs no quotes has none (fluxcd/pkg/kustomize, kustomize_varsub.go: AsYAML,
// envsubst, YAMLToJSON). A field that is only a variable therefore becomes
// null where the variable is empty or has no value, also when the manifest
// quotes it, and the API server refuses the null where the schema wants a
// string. The refusal is of the whole Kustomization, with every object in it.
// The test renders the infrastructure Kustomizations as a fresh single-region
// Sovereign applies them, with every variable without a value empty, and names
// each field the substitution turned into null.

import (
	"fmt"
	"reflect"
	"sort"
	"strings"
	"testing"
)

// nulled lists the fields that hold a value in built and null in applied.
func nulled(at string, built, applied any) []string {
	if built == nil {
		return nil
	}
	if applied == nil {
		return []string{at}
	}
	var out []string
	switch b := built.(type) {
	case map[string]any:
		a, _ := applied.(map[string]any)
		for k, v := range b {
			if av, ok := a[k]; ok {
				out = append(out, nulled(at+"."+k, v, av)...)
			}
		}
	case []any:
		a, _ := applied.([]any)
		for i := 0; i < len(b) && i < len(a); i++ {
			name := fmt.Sprint(i)
			if m, ok := b[i].(map[string]any); ok && m["name"] != nil {
				name = fmt.Sprint(m["name"])
			}
			out = append(out, nulled(at+"["+name+"]", b[i], a[i])...)
		}
	}
	sort.Strings(out)
	return out
}

func TestInfrastructure_UnitNoFieldBecomesNullWhereAVariableIsEmpty(t *testing.T) {
	root := repoRoot(t)
	vars := cldToday(t, root)
	// bp-openbao writes this one to openbao-client-vars at every stage.
	vars["OPENBAO_CLIENT_ADDRESS"] = "https://openbao.openbao.svc.cluster.local:8202"
	paths := append([]string{"clusters/_template/infrastructure/admission"}, cldPaths...)
	objects := cldObjects(t, root, paths, vars)
	for _, o := range objects {
		if fields := nulled("", o.built, o.applied); len(fields) > 0 {
			t.Errorf("%s: an empty variable makes null of %s", mcID(o.applied), strings.Join(fields, ", "))
		}
	}
	t.Logf("%d objects judged", len(objects))
}

// The judge sees the fault it is for: an environment value that is only an
// empty variable, and neither a value with text beside the variable nor a null
// the manifest itself holds.
func TestInfrastructure_UnitTheNullJudgeCanFail(t *testing.T) {
	built := map[string]any{"env": []any{
		map[string]any{"name": "A", "value": "${EMPTY}"},
		map[string]any{"name": "B", "value": "x${EMPTY}"},
	}, "own": nil}
	applied := map[string]any{"env": []any{
		map[string]any{"name": "A", "value": nil},
		map[string]any{"name": "B", "value": "x"},
	}, "own": nil}
	if got, want := nulled("", built, applied), []string{".env[A].value"}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}
