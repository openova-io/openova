package kinds

import (
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	accessv1 "github.com/openova-io/openova/core/controllers/access/api/v1alpha1"
)

// admittedShape is the fixture on which the admission policy
// access-session-pods of bp-guacamole (ACC-108) is evaluated, from the folder
// of this package. The evaluation admits it when the access controller
// creates it and refuses each single deviation of it.
var admittedShape = filepath.Join("..", "..", "..", "..", "cmd", "cert-manager-dynadot-webhook", "accesssessionpods", "testdata", "session-pod.json")

var updateAdmittedShape = flag.Bool("update-admitted-shape", false, "rewrite the fixture of the admission policy's evaluation from Pod")

// TestPodShape_IsTheAdmittedShape: the session pod that Pod builds is, field
// for field, the pod the admission policy is evaluated on. A change of the
// pod here turns this test red until the fixture is rewritten
// (-update-admitted-shape), and the rewritten fixture turns the evaluation red
// if the policy refuses it. Two fields are placeholders: the images (the
// policy names the chart's, the evaluation puts them in) and the agent's
// configuration (it holds this test's random authority; the policy reads no
// annotation).
func TestPodShape_IsTheAdmittedShape(t *testing.T) {
	e := env
	e.Images = map[string]string{"guacd": "guacd-image", "agent": "agent-image"}
	pod, err := Pod(accessv1.KindPod, podPlan(t), session, e, t0)
	if err != nil {
		t.Fatal(err)
	}
	pod.Annotations[AnnotationConfig] = "{}"
	got, err := json.MarshalIndent(pod, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if *updateAdmittedShape {
		if err := os.WriteFile(admittedShape, append(got, '\n'), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	b, err := os.ReadFile(filepath.Clean(admittedShape))
	if err != nil {
		t.Fatalf("the fixture of the admission policy's evaluation: %v", err)
	}
	var want, have any
	if err := json.Unmarshal(b, &want); err != nil {
		t.Fatalf("%s is not JSON: %v", admittedShape, err)
	}
	_ = json.Unmarshal(got, &have)
	if !reflect.DeepEqual(want, have) {
		t.Fatalf("the session pod is not the pod the admission policy is evaluated on (%s); run this test with -update-admitted-shape "+
			"and run the evaluation (go test ./accesssessionpods/ in core/cmd/cert-manager-dynadot-webhook). Pod builds:\n%s", admittedShape, got)
	}
}
