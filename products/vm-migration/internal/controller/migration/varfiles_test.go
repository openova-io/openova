package migration

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	migrationv1alpha1 "github.com/openova-io/openova/products/vm-migration/api/v1alpha1"
)

func TestVarFileConfigMaps(t *testing.T) {
	cm := func(name string) json.RawMessage {
		return json.RawMessage(`{"source":"ConfigMapKey","format":"JSON","configMapKeyRef":{"name":"` + name + `","key":"k.json"}}`)
	}
	inline := json.RawMessage(`{"source":"Inline","format":"HCL","inline":"x = 1"}`)
	refused := json.RawMessage(`{"source":"SecretKey","format":"JSON","secretKeyRef":{"name":"sovereign-base-secret-inputs","key":"secret.auto.tfvars.json"}}`)
	cases := []struct {
		name  string
		files []json.RawMessage
		want  []string
		err   string
	}{
		{name: "none"},
		{name: "the local pack's", files: []json.RawMessage{cm("infrastructure-facts"), cm("sovereign-base-inputs"), cm("machine-access")},
			want: []string{"infrastructure-facts", "sovereign-base-inputs", "machine-access"}},
		{name: "one ConfigMap read twice, and an inline file", files: []json.RawMessage{cm("a"), inline, cm("a")}, want: []string{"a"}},
		{name: "a Secret", files: []json.RawMessage{cm("a"), refused},
			err: "landing.varFiles[1] reads a Secret: the migration controller holds no credential, so a landing variable file is a ConfigMap or inline"},
		{name: "a ConfigMap without a name", files: []json.RawMessage{json.RawMessage(`{"source":"ConfigMapKey","configMapKeyRef":{"key":"k"}}`)},
			err: "landing.varFiles[0] reads a ConfigMap and names none"},
		{name: "not an object", files: []json.RawMessage{json.RawMessage(`"infrastructure-facts"`)}, err: "landing.varFiles[0] is not a variable file"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := VarFileConfigMaps(tc.files)
			if tc.err != "" {
				if err == nil || !strings.HasPrefix(err.Error(), tc.err) {
					t.Fatalf("VarFileConfigMaps = %v, %v; want the error %q", got, err, tc.err)
				}
				return
			}
			if err != nil || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("VarFileConfigMaps = %v, %v; want %v", got, err, tc.want)
			}
		})
	}
}

// TestTheVariableFilesAreCopiedBeforeTheWorkspace: the landing Workspace is
// made after a labelled copy of each variable file, equal to its source, is
// in its namespace, which is where a Workspace reads a ConfigMap.
func TestTheVariableFilesAreCopiedBeforeTheWorkspace(t *testing.T) {
	h := newHarness(t)
	h.localPack()
	h.install(newWorld())
	h.migration(migName, nil)
	h.reconcile(migName)
	ws := h.workspace(h.wsName(migName))
	if ws == nil {
		t.Fatalf("no landing Workspace; the machine is %+v", h.machine(migName, vmID))
	}
	for _, name := range packVarFiles {
		source, copied := h.configMap(InfraNamespace, name), h.configMap(ws.GetNamespace(), name)
		if copied == nil || copied.Labels[LabelCopyOf] != InfraNamespace || !reflect.DeepEqual(copied.Data, source.Data) {
			t.Errorf("the copy of %s in %s is %+v; want the labelled data %v of the source", name, ws.GetNamespace(), copied, source.Data)
		}
	}
	files, _, _ := unstructured.NestedSlice(ws.Object, "spec", "forProvider", "varFiles")
	if len(files) != len(packVarFiles) {
		t.Errorf("the Workspace reads %d variable files; want the pack's %d", len(files), len(packVarFiles))
	}
}

// TestAMissingVariableFileKeepsTheMachinePending: without its source no copy
// and no Workspace is made, and the machine says which file it waits for;
// once the writer has written it, the machine lands.
func TestAMissingVariableFileKeepsTheMachinePending(t *testing.T) {
	h := newHarness(t)
	h.localPack()
	inputs := h.configMap(InfraNamespace, "sovereign-base-inputs")
	h.del(inputs)
	h.install(newWorld())
	h.migration(migName, nil)
	res := h.reconcile(migName)
	m := h.machine(migName, vmID)
	want := migrationv1alpha1.MachineError{Phase: migrationv1alpha1.MachinePhasePending,
		Message: "the ConfigMap " + InfraNamespace + "/sovereign-base-inputs that the landing variable files read does not exist"}
	if m.Phase != migrationv1alpha1.MachinePhasePending || m.Error == nil || *m.Error != want {
		t.Fatalf("the machine is %s with %+v; want Pending with %+v", m.Phase, m.Error, want)
	}
	if ws := h.workspace(h.wsName(migName)); ws != nil {
		t.Fatal("a landing Workspace was made without its variable files")
	}
	if res.RequeueAfter <= 0 || res.RequeueAfter > waitPoll {
		t.Fatalf("the pass asks to be woken in %s; want at most %s", res.RequeueAfter, waitPoll)
	}
	h.wantJobs(migName)
	inputs.ResourceVersion = ""
	h.create(inputs)
	h.now = h.now.Add(time.Minute)
	h.reconcile(migName)
	if m := h.machine(migName, vmID); h.workspace(h.wsName(migName)) == nil || m.Error != nil {
		t.Fatalf("with the file written the machine is %s with %+v and the Workspace is missing", m.Phase, m.Error)
	}
}

// TestAConfigMapThatIsNoCopyIsNotOverwritten: a ConfigMap of the same name
// without the copy label is someone else's; it stays as it is and the
// machine says why it waits.
func TestAConfigMapThatIsNoCopyIsNotOverwritten(t *testing.T) {
	h := newHarness(t)
	h.localPack()
	theirs := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: testNS, Name: "machine-access"}, Data: map[string]string{"mine": "yes"}}
	h.create(theirs)
	h.install(newWorld())
	h.migration(migName, nil)
	h.reconcile(migName)
	m := h.machine(migName, vmID)
	if m.Phase != migrationv1alpha1.MachinePhasePending || m.Error == nil ||
		!strings.Contains(m.Error.Message, "the ConfigMap "+testNS+"/machine-access is not a copy of "+InfraNamespace+"/machine-access") {
		t.Fatalf("the machine is %s with %+v; want Pending, saying the ConfigMap is not a copy", m.Phase, m.Error)
	}
	if got := h.configMap(testNS, "machine-access"); !reflect.DeepEqual(got.Data, theirs.Data) || got.Labels[LabelCopyOf] != "" {
		t.Fatalf("the ConfigMap is now %+v; want it left as it was", got)
	}
	if h.workspace(h.wsName(migName)) != nil {
		t.Fatal("a landing Workspace was made while a variable file is someone else's")
	}
}
