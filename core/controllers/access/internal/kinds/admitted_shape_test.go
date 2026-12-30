package kinds

import (
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"

	accessv1 "github.com/openova-io/openova/core/controllers/access/api/v1alpha1"
)

// admittedShape is the fixture on which the admission policy
// access-session-pods of bp-guacamole (ACC-108) is evaluated, from the folder
// of this package. The evaluation admits it when the access controller
// creates it and refuses each single deviation of it. admittedDatabaseShape is
// the same for a session of kind database (ACC-132), the pod with the
// containers db-proxy and tool, and admittedWebShape for a session of kind web
// (ACC-211), the pod with the container browser.
var (
	admittedFolder        = filepath.Join("..", "..", "..", "..", "cmd", "cert-manager-dynadot-webhook", "accesssessionpods", "testdata")
	admittedShape         = filepath.Join(admittedFolder, "session-pod.json")
	admittedDatabaseShape = filepath.Join(admittedFolder, "session-pod-database.json")
	admittedWebShape      = filepath.Join(admittedFolder, "session-pod-web.json")
	// admittedDatabaseDesktopShape is the pod of kind database whose tool is
	// the desktop (ACC-213).
	admittedDatabaseDesktopShape = filepath.Join(admittedFolder, "session-pod-database-desktop.json")
)

var updateAdmittedShape = flag.Bool("update-admitted-shape", false, "rewrite the fixtures of the admission policy's evaluation from Pod")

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
	checkAdmitted(t, admittedShape, pod)
}

// TestDatabasePodShape_IsTheAdmittedShape: the same for the session pod of
// kind database, with the placeholders db-proxy-image and tool-psql-image for
// its two more images.
func TestDatabasePodShape_IsTheAdmittedShape(t *testing.T) {
	e := dbEnv
	e.Images = map[string]string{"guacd": "guacd-image", "agent": "agent-image", "dbProxy": "db-proxy-image", "toolPsql": "tool-psql-image"}
	s := sshSession("ro")
	p, err := (database{}).Plan(dbTarget(accessv1.DatabaseTarget{Cluster: "orders-pg", Database: "orders", Modes: []string{"ro"}}, "55m"), s, HostPod{}, e)
	if err != nil {
		t.Fatal(err)
	}
	pod, err := Pod(accessv1.KindDatabase, p, s, e, t0)
	if err != nil {
		t.Fatal(err)
	}
	checkAdmitted(t, admittedDatabaseShape, pod)
}

// TestDatabaseDesktopPodShape_IsTheAdmittedShape (ACC-213): the same for the
// session pod of kind database whose tool is desktop, with the placeholder
// tool-db-desktop-image for the tool's image.
func TestDatabaseDesktopPodShape_IsTheAdmittedShape(t *testing.T) {
	e := dbEnv
	e.Images = map[string]string{"guacd": "guacd-image", "agent": "agent-image", "dbProxy": "db-proxy-image", "toolDbDesktop": "tool-db-desktop-image"}
	s := sshSession("ro")
	p, err := (database{}).Plan(dbTarget(accessv1.DatabaseTarget{Cluster: "orders-pg", Database: "orders", Modes: []string{"ro"}, Tools: []string{"desktop"}}, "55m"), s, HostPod{}, e)
	if err != nil {
		t.Fatal(err)
	}
	pod, err := Pod(accessv1.KindDatabase, p, s, e, t0)
	if err != nil {
		t.Fatal(err)
	}
	checkAdmitted(t, admittedDatabaseDesktopShape, pod)
}

// TestWebPodShape_IsTheAdmittedShape: the same for the session pod of kind
// web, with the placeholder browser-image for its one more image.
func TestWebPodShape_IsTheAdmittedShape(t *testing.T) {
	e := env
	e.Images = map[string]string{"guacd": "guacd-image", "agent": "agent-image", "browser": "browser-image"}
	s := sshSession("")
	p, err := (web{}).Plan(webTarget(accessv1.WebTarget{URL: "https://app.acme.example/", AllowedHosts: []string{"app.acme.example"}}), s, HostPod{}, e)
	if err != nil {
		t.Fatal(err)
	}
	pod, err := Pod(accessv1.KindWeb, p, s, e, t0)
	if err != nil {
		t.Fatal(err)
	}
	checkAdmitted(t, admittedWebShape, pod)
}

// TestWebSignInPodShape: the session pod of kind web with a sign-in (ACC-212)
// is the admitted web shape with two changes: the agent's read-only mount of
// tmp at FillMount, appended last (signedIn of the evaluation admits that
// shape), and the browser's arguments, which carry the launcher's -fill and
// which the policy does not read.
func TestWebSignInPodShape(t *testing.T) {
	e := env
	e.Images = map[string]string{"guacd": "guacd-image", "agent": "agent-image", "browser": "browser-image"}
	s := sshSession("")
	w := accessv1.WebTarget{URL: "https://app.acme.example/", AllowedHosts: []string{"app.acme.example"}, SignIn: signIn()}
	p, err := (web{}).Plan(webTarget(w), s, HostPod{}, e)
	if err != nil {
		t.Fatal(err)
	}
	pod, err := Pod(accessv1.KindWeb, p, s, e, t0)
	if err != nil {
		t.Fatal(err)
	}
	pod.Annotations[AnnotationConfig] = "{}"
	b, err := os.ReadFile(filepath.Clean(admittedWebShape))
	if err != nil {
		t.Fatal(err)
	}
	shape := &corev1.Pod{}
	if err := json.Unmarshal(b, shape); err != nil {
		t.Fatal(err)
	}
	var fill []string
	for _, c := range pod.Spec.Containers {
		if c.Name == "browser" {
			fill = c.Args
		}
	}
	for i := range shape.Spec.Containers {
		c := &shape.Spec.Containers[i]
		switch c.Name {
		case "agent":
			c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{Name: "tmp", MountPath: FillMount, ReadOnly: true})
		case "browser":
			if slices.Contains(c.Args, "-fill") || !slices.Contains(fill, "-fill") {
				t.Fatalf("the browser's arguments are %q without a sign-in and %q with one", c.Args, fill)
			}
			c.Args = fill
		}
	}
	got, _ := json.Marshal(pod)
	want, _ := json.Marshal(shape)
	var have, wanted any
	_ = json.Unmarshal(got, &have)
	_ = json.Unmarshal(want, &wanted)
	if !reflect.DeepEqual(have, wanted) {
		t.Fatalf("the pod of a sign-in is not the admitted web shape with the fill mount and -fill:\n%s\nwant\n%s", got, want)
	}
}

// checkAdmitted compares pod with the fixture at path, after it rewrites the
// fixture under -update-admitted-shape.
func checkAdmitted(t *testing.T, path string, pod *corev1.Pod) {
	t.Helper()
	pod.Annotations[AnnotationConfig] = "{}"
	got, err := json.MarshalIndent(pod, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if *updateAdmittedShape {
		if err := os.WriteFile(path, append(got, '\n'), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	b, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatalf("the fixture of the admission policy's evaluation: %v", err)
	}
	var want, have any
	if err := json.Unmarshal(b, &want); err != nil {
		t.Fatalf("%s is not JSON: %v", path, err)
	}
	_ = json.Unmarshal(got, &have)
	if !reflect.DeepEqual(want, have) {
		t.Fatalf("the session pod is not the pod the admission policy is evaluated on (%s); run this test with -update-admitted-shape "+
			"and run the evaluation (go test ./accesssessionpods/ in core/cmd/cert-manager-dynadot-webhook). Pod builds:\n%s", path, got)
	}
}
