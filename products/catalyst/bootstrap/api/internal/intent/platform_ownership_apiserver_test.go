package intent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
)

// apiServer is a real API server behind the kubectl command in $KUBECTL. The
// workflow intent-lock-apiserver runs this test with it.
type apiServer struct {
	t       *testing.T
	kubectl []string
}

func (s apiServer) run(in []byte, args ...string) ([]byte, error) {
	args = append(append([]string{}, s.kubectl[1:]...), args...)
	cmd := exec.Command(s.kubectl[0], args...) //nolint:gosec // the kubectl of the check, from its own environment
	var stderr bytes.Buffer
	cmd.Stdin, cmd.Stderr = bytes.NewReader(in), &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("%w: %s", err, stderr.String())
	}
	return out, nil
}

func (s apiServer) must(in []byte, args ...string) []byte {
	s.t.Helper()
	out, err := s.run(in, args...)
	if err != nil {
		s.t.Fatalf("kubectl %v: %v", args, err)
	}
	return out
}

func (s apiServer) Read(_ context.Context, namespace, name string) (*unstructured.Unstructured, error) {
	b, err := s.run(nil, "get", "applications.apps.openova.io", name, "-n", namespace, "--show-managed-fields", "-o", "json")
	if err != nil {
		return nil, err
	}
	obj := &unstructured.Unstructured{}
	return obj, obj.UnmarshalJSON(b)
}

func (s apiServer) Replace(_ context.Context, namespace, name string, patch []byte) error {
	_, err := s.run(nil, "patch", "applications.apps.openova.io", name, "-n", namespace, "--type=merge", "--field-manager="+oldValueWriter, "-p", string(patch))
	return err
}

func (s apiServer) read(name string) *unstructured.Unstructured {
	s.t.Helper()
	obj, err := s.Read(context.Background(), "default", name)
	if err != nil {
		s.t.Fatal(err)
	}
	return obj
}

// serverFlux applies each committed file the way kustomize-controller does, and
// the cache then holds what the API server answers.
type serverFlux struct {
	*flux
	s apiServer
}

func (f serverFlux) Commit(ctx context.Context, c gitwrite.Change) (gitwrite.Result, error) {
	res, err := f.Writer.Commit(ctx, c)
	if err != nil || !res.Committed {
		return res, err
	}
	for _, file := range c.Files {
		f.apply(file.Content)
	}
	return res, nil
}

func (f serverFlux) apply(file []byte) {
	f.s.t.Helper()
	f.s.must(file, "apply", "--server-side", "--force-conflicts", "--field-manager="+fluxWriter, "-f", "-")
	obj, _ := parseFile(file)
	f.cache.set(f.s.read(obj.GetName()))
}

// TestAValueOfTheOldWriterLeavesWithTheFile sets values the way the API did
// before CTL-650, removes them through the function behind the console, and
// reads the API server.
func TestAValueOfTheOldWriterLeavesWithTheFile(t *testing.T) {
	kubectl := strings.Fields(os.Getenv("KUBECTL"))
	if len(kubectl) == 0 {
		t.Skip("KUBECTL names no API server; the workflow intent-lock-apiserver runs this test")
	}
	s := apiServer{t, kubectl}
	crd, err := os.ReadFile(filepath.Join(repoRoot, "products/catalyst/chart/crds/application.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	s.must(crd, "apply", "--server-side", "-f", "-")
	t.Cleanup(func() { s.must(nil, "delete", "crd", "applications.apps.openova.io") })
	s.must(nil, "wait", "--for=condition=Established", "--timeout=60s", "crd/applications.apps.openova.io")

	type value struct {
		path []string
		is   interface{}
	}
	param := func(is interface{}, path ...string) value {
		return value{append([]string{"spec", "parameters"}, path...), is}
	}
	forms := []struct {
		name string
		old  []value
	}{
		{"none", nil},
		{"one parameter", []value{param("old", "extra")}},
		{"a tree of parameters", []value{param(map[string]interface{}{"host": "db", "options": map[string]interface{}{"size": "1Gi"}}, "backup")}},
		{"the topology mode of the parameters", []value{param(map[string]interface{}{"mode": "singleton"}, "topology")}},
		{"the placement as a word, with regions", []value{{[]string{"spec", "placement"}, "single-region"}, {[]string{"spec", "regions"}, []interface{}{"region-a"}}}},
		{"the placement with targets", []value{{[]string{"spec", "placement"}, map[string]interface{}{"mode": "singleton", "targets": []interface{}{map[string]interface{}{"region": "region-a", "role": "Primary"}}}}}},
		{"a field of the resource browser", []value{{[]string{"spec", "healthCheck"}, map[string]interface{}{"path": "/", "port": "http"}}}},
		{"several", []value{param("old", "extra"), param(int64(3), "count"), {[]string{"spec", "placement"}, map[string]interface{}{"mode": "singleton"}}}},
	}

	// running creates an entry, and the old writer's Update of it with old.
	running := func(t *testing.T, name string, old []value) (serverFlux, Deps, []*unstructured.Unstructured) {
		s := apiServer{t, kubectl}
		f, _, d := newAppTest(t, replicasAtMost(5))
		sf := serverFlux{f, s}
		d.Git, d.Owners = sf, s
		render := platformApp(t, name)
		render.SetNamespace("default")
		render.Object["spec"] = map[string]interface{}{"bootstrap": true,
			"blueprintRef": map[string]interface{}{"name": "bp-wordpress", "version": "1.3.0"},
			"parameters":   map[string]interface{}{"replicas": int64(2)}}
		b, err := render.MarshalJSON()
		if err != nil {
			t.Fatal(err)
		}
		s.must(b, "apply", "--server-side", "--field-manager=catalyst-api/spine-application-producer", "-f", "-")
		if len(old) > 0 {
			obj := s.read(name)
			obj.SetManagedFields(nil)
			for _, v := range old {
				if err := unstructured.SetNestedField(obj.Object, v.is, v.path...); err != nil {
					t.Fatal(err)
				}
			}
			if b, err = obj.MarshalJSON(); err != nil {
				t.Fatal(err)
			}
			s.must(b, "replace", "--field-manager="+oldValueWriter, "-f", "-")
			if oldValues(s.read(name).GetManagedFields()) < 0 {
				t.Fatalf("the old writer owns nothing: %v", s.read(name).GetManagedFields())
			}
		}
		f.cache.set(s.read(name))
		return sf, d, []*unstructured.Unstructured{render}
	}
	remove := func(old []value) func(*unstructured.Unstructured) error {
		return func(obj *unstructured.Unstructured) error {
			for _, v := range old {
				unstructured.RemoveNestedField(obj.Object, v.path...)
			}
			return nil
		}
	}
	left := func(obj *unstructured.Unstructured, old []value) (n int) {
		for _, v := range old {
			if _, there, _ := unstructured.NestedFieldNoCopy(obj.Object, v.path...); there {
				n++
			}
		}
		return n
	}
	// only is what the entry holds when nothing of the old writer is left.
	only := func(t *testing.T, obj *unstructured.Unstructured) {
		t.Helper()
		if replicas(obj) != "2" {
			t.Fatalf("spec %v; want the other value kept", obj.Object["spec"])
		}
		b, _ := json.Marshal(obj.Object["spec"])
		if strings.Contains(string(b), "null") || strings.Contains(string(b), `""`) {
			t.Fatalf("spec %s holds an empty value", b)
		}
	}

	for i, form := range forms {
		t.Run(form.name, func(t *testing.T) {
			ctx := context.Background()

			// Before: the file is applied, the values leave it, and they stay.
			name := fmt.Sprintf("before-%d", i)
			sf, d, rendered := running(t, name, form.old)
			live := sf.cache.Get(testCluster, "application", "default", name)
			if _, _, err := writeAbsent(ctx, d, []*unstructured.Unstructured{live}, "Adopt"); err != nil {
				t.Fatal(err)
			}
			file, _ := platformFile(t, sf.flux, name)
			_ = remove(form.old)(file)
			b, err := intentFile(file, "without")
			if err != nil {
				t.Fatal(err)
			}
			sf.Put(OfferRepo, PlatformApplicationPath(d.FQDN, name), b)
			sf.apply(b)
			if n := left(sf.s.read(name), form.old); n != len(form.old) {
				t.Fatalf("%d of %d values stay without the change of owner; this test proves nothing", n, len(form.old))
			}
			// The registration gives them to Flux and removes none itself; the
			// next apply of the same file does.
			if _, _, err := CommitPlatformApplications(ctx, d, rendered); err != nil {
				t.Fatal(err)
			}
			if n := left(sf.s.read(name), form.old); n != len(form.old) {
				t.Fatalf("%d of %d values stay; the change of owner removed some itself", n, len(form.old))
			}
			sf.apply(b)
			if n := left(sf.s.read(name), form.old); n != 0 {
				t.Fatalf("%d values stay after the next apply", n)
			}
			only(t, sf.s.read(name))

			// The registration first, then the removal in the console.
			name = fmt.Sprintf("registered-%d", i)
			sf, d, rendered = running(t, name, form.old)
			if _, _, err := CommitPlatformApplications(ctx, d, rendered); err != nil {
				t.Fatal(err)
			}
			first := sf.s.read(name)
			if oldValues(first.GetManagedFields()) >= 0 || left(first, form.old) != len(form.old) {
				t.Fatalf("%v; want every value kept, with Flux as its owner", first)
			}
			sf.cache.set(first)
			if _, _, err := CommitPlatformApplications(ctx, d, rendered); err != nil {
				t.Fatal(err)
			}
			if again := sf.s.read(name); !reflect.DeepEqual(again, first) {
				t.Fatalf("a second run changed %v to %v", first, again)
			}
			out, err := UpdatePlatformApplication(ctx, d, first, "", remove(form.old), testUser)
			if err != nil || (len(form.old) > 0 && !out.Applied) {
				t.Fatalf("outcome %+v, err %v", out, err)
			}
			if n := left(sf.s.read(name), form.old); n != 0 {
				t.Fatalf("%d values stay", n)
			}
			only(t, sf.s.read(name))

			// The removal in the console before any registration.
			name = fmt.Sprintf("first-%d", i)
			sf, d, _ = running(t, name, form.old)
			out, err = UpdatePlatformApplication(ctx, d, sf.s.read(name), "", remove(form.old), testUser)
			if err != nil || !out.Applied {
				t.Fatalf("outcome %+v, err %v", out, err)
			}
			if n := left(sf.s.read(name), form.old); n != 0 {
				t.Fatalf("%d values stay", n)
			}
			only(t, sf.s.read(name))
		})
	}
}
