package render

// SEC-330 — an Application's release carries the store's listener stage of
// the Sovereign (global.openbaoListenerStage), the value every chart that
// reads secrets-lib's openova.openbao.address derives its address and scheme
// from.

import (
	"reflect"
	"testing"

	"sigs.k8s.io/yaml"
)

func releaseGlobal(t *testing.T, in Inputs) (map[string]interface{}, bool) {
	t.Helper()
	res, err := Render(in)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	var hr struct {
		Spec struct {
			Values map[string]interface{} `json:"values"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal(res.HelmReleaseYAML, &hr); err != nil {
		t.Fatalf("decode the release: %v", err)
	}
	g, ok := hr.Spec.Values["global"]
	if !ok {
		return nil, false
	}
	m, isMap := g.(map[string]interface{})
	if !isMap {
		t.Fatalf("values.global is %T, want a map", g)
	}
	return m, true
}

func TestRender_ListenerStageIsWrittenOverTheParameters(t *testing.T) {
	t.Parallel()
	for _, stage := range []string{"both-clients-plain", "both-clients-tls", "tls"} {
		in := baseInputs()
		in.OpenBaoListenerStage = stage
		user := map[string]interface{}{"imageRegistry": "harbor.example", "openbaoListenerStage": "tls"}
		in.Values["global"] = user
		g, ok := releaseGlobal(t, in)
		want := map[string]interface{}{"imageRegistry": "harbor.example", "openbaoListenerStage": stage}
		if !ok || !reflect.DeepEqual(g, want) {
			t.Errorf("stage %s: values.global = %v, want %v", stage, g, want)
		}
		if user["openbaoListenerStage"] != "tls" || len(user) != 2 {
			t.Errorf("stage %s: the Application's own parameters were changed: %v", stage, user)
		}
	}
}

func TestRender_ListenerStageReplacesANonMapGlobal(t *testing.T) {
	t.Parallel()
	in := baseInputs()
	in.OpenBaoListenerStage = "tls"
	in.Values["global"] = "not-a-map"
	g, ok := releaseGlobal(t, in)
	if !ok || !reflect.DeepEqual(g, map[string]interface{}{"openbaoListenerStage": "tls"}) {
		t.Errorf("values.global = %v, want only the stage", g)
	}
}

func TestRender_NoListenerStageWritesNothing(t *testing.T) {
	t.Parallel()
	if g, ok := releaseGlobal(t, baseInputs()); ok {
		t.Errorf("with no stage given values.global = %v, want none", g)
	}
}

func TestRender_UnknownListenerStageFails(t *testing.T) {
	t.Parallel()
	in := baseInputs()
	in.OpenBaoListenerStage = "plain"
	if _, err := Render(in); err == nil {
		t.Error("an unknown listener stage rendered, want an error")
	}
}
