package jobs

import (
	"errors"
	"io/fs"
	"os"
	"strings"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/products/vm-migration/internal/result"
)

const (
	workerImage  = "registry.example.test/vmcopy@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	libraryImage = "registry.example.test/vddk@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

// machine is the Inputs of vm-17 of migration mig-a.
func machine(args ...string) Inputs {
	return Inputs{
		Namespace:    "vm-migration-system",
		HashKey:      "mig-a/vm-17",
		Migration:    "mig-a",
		VM:           "vm-17",
		Host:         "host-9",
		Provider:     "dc1",
		Image:        workerImage,
		Pool:         "migration",
		LibraryImage: libraryImage,
		VolumeMode:   corev1.PersistentVolumeBlock,
		Disks:        []int32{2000, 2001},
		Args:         args,
	}
}

func loadGolden(t *testing.T, name string) *batchv1.Job {
	t.Helper()
	b, err := fs.ReadFile(os.DirFS("testdata"), name)
	if err != nil {
		t.Fatal(err)
	}
	var job batchv1.Job
	if err := yaml.UnmarshalStrict(b, &job); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return &job
}

func TestRenderMatchesGolden(t *testing.T) {
	filesystem := machine("sync", "--vm", "vm-17", "--cycle", "1")
	filesystem.VolumeMode = corev1.PersistentVolumeFilesystem
	filesystem.Disks = []int32{2000}
	filesystem.DeadlineSeconds = 7200

	ping := Inputs{
		Namespace:    "vm-migration-system",
		HashKey:      "dc1/3",
		Provider:     "dc1",
		Image:        workerImage,
		Pool:         "migration",
		LibraryImage: libraryImage,
		Disks:        []int32{2000},
		Args:         []string{"ping", "--provider-url", "https://vc.example.test/sdk", "--thumbprint", "AA:BB"},
	}

	probe := machine("probe", "--vm", "vm-17")
	probe.Host = ""

	cases := []struct {
		golden  string
		role    string
		step    string
		in      Inputs
		account string
	}{
		{"copy-block.yaml", RoleCopy, "c0", machine("sync", "--vm", "vm-17", "--cycle", "0"), "vm-migration-worker"},
		{"copy-filesystem.yaml", RoleCopy, "c1", filesystem, "vm-migration-worker"},
		{"convert.yaml", RoleConvert, "conv", machine("convert", "--disks", "2000,2001"), "vm-migration-hook"},
		{"source.yaml", RoleSource, "ping", ping, "vm-migration-worker"},
		{"probe.yaml", RoleProbe, "probe", probe, "vm-migration-hook"},
	}
	for _, c := range cases {
		t.Run(c.golden, func(t *testing.T) {
			want := loadGolden(t, c.golden)
			pod := want.Spec.Template.Spec
			if pod.AutomountServiceAccountToken == nil || *pod.AutomountServiceAccountToken {
				t.Fatalf("golden %s does not set automountServiceAccountToken false", c.golden)
			}
			if pod.ServiceAccountName != c.account {
				t.Fatalf("golden %s runs as %q, the role table says %q", c.golden, pod.ServiceAccountName, c.account)
			}
			got := Render(c.role, c.step, c.in)
			if got == nil {
				t.Fatalf("Render(%q) returned nil", c.role)
			}
			if !equality.Semantic.DeepEqual(got, want) {
				gotYAML, _ := yaml.Marshal(got)
				wantYAML, _ := yaml.Marshal(want)
				t.Fatalf("Render(%q, %q) differs from %s\n--- got\n%s\n--- want\n%s", c.role, c.step, c.golden, gotYAML, wantYAML)
			}
		})
	}
}

func volumeNames(job *batchv1.Job) []string {
	var names []string
	for _, v := range job.Spec.Template.Spec.Volumes {
		names = append(names, v.Name)
	}
	return names
}

func mountNames(job *batchv1.Job) []string {
	var names []string
	for _, m := range job.Spec.Template.Spec.Containers[0].VolumeMounts {
		names = append(names, m.Name)
	}
	return names
}

func TestRenderFetchHasNoLoginAndNoLibrary(t *testing.T) {
	job := Render(RoleCopy, "c0", machine("fetch", "--image-url", "https://images.example.test/a.qcow2"))
	if job == nil {
		t.Fatal("Render returned nil")
	}
	pod := job.Spec.Template.Spec
	if len(pod.InitContainers) != 0 {
		t.Fatalf("a fetch Job has init containers %v", pod.InitContainers)
	}
	if got, want := strings.Join(volumeNames(job), ","), "work,disk-2000,disk-2001"; got != want {
		t.Fatalf("volumes %q, want %q", got, want)
	}
	if got, want := strings.Join(mountNames(job), ","), "work"; got != want {
		t.Fatalf("mounts %q, want %q", got, want)
	}
	if got := len(pod.Containers[0].VolumeDevices); got != 2 {
		t.Fatalf("a fetch Job writes %d disks, want 2", got)
	}
	if pod.ServiceAccountName != "vm-migration-worker" {
		t.Fatalf("service account %q", pod.ServiceAccountName)
	}
}

func TestRenderCopyWithoutLibraryKeepsTheLogin(t *testing.T) {
	in := machine("sync", "--vm", "vm-17", "--cycle", "0")
	in.LibraryImage = ""
	job := Render(RoleCopy, "c0", in)
	pod := job.Spec.Template.Spec
	if len(pod.InitContainers) != 0 {
		t.Fatalf("init containers %v without a library image", pod.InitContainers)
	}
	if got, want := strings.Join(volumeNames(job), ","), "work,credentials,disk-2000,disk-2001"; got != want {
		t.Fatalf("volumes %q, want %q", got, want)
	}
	if got, want := strings.Join(mountNames(job), ","), "credentials,work"; got != want {
		t.Fatalf("mounts %q, want %q", got, want)
	}
}

// TestRenderRunsAsRootOnlyToWriteDisks: only a role that writes target disks
// runs as uid 0, every other container (the disk-library copy included) runs as
// 65532, and every container drops all capabilities, cannot escalate, has a
// read-only root file system and the default seccomp profile.
func TestRenderRunsAsRootOnlyToWriteDisks(t *testing.T) {
	cases := []struct {
		role string
		args []string
		root bool
	}{
		{RoleCopy, []string{"sync", "--vm", "vm-17"}, true},
		{RoleCopy, []string{"fetch", "--image-url", "https://images.example.test/a.qcow2"}, true},
		{RoleConvert, []string{"convert"}, true},
		{RoleSource, []string{"ping"}, false},
		{RoleProbe, []string{"probe"}, false},
	}
	for _, c := range cases {
		t.Run(c.role+"-"+c.args[0], func(t *testing.T) {
			pod := Render(c.role, "s", machine(c.args...)).Spec.Template.Spec
			all := append(append([]corev1.Container(nil), pod.InitContainers...), pod.Containers...)
			if c.role == RoleCopy && c.args[0] == "sync" && len(pod.InitContainers) != 1 {
				t.Fatalf("the sync Job has %d init containers, want the disk-library copy", len(pod.InitContainers))
			}
			for _, ct := range all {
				sc := ct.SecurityContext
				if sc == nil {
					t.Fatalf("container %s has no security context", ct.Name)
				}
				switch {
				case sc.Privileged == nil || *sc.Privileged:
					t.Fatalf("container %s may be privileged", ct.Name)
				case sc.AllowPrivilegeEscalation == nil || *sc.AllowPrivilegeEscalation:
					t.Fatalf("container %s may escalate", ct.Name)
				case sc.Capabilities == nil || len(sc.Capabilities.Drop) != 1 || sc.Capabilities.Drop[0] != "ALL" || len(sc.Capabilities.Add) != 0:
					t.Fatalf("container %s capabilities %+v, want drop ALL", ct.Name, sc.Capabilities)
				case sc.ReadOnlyRootFilesystem == nil || !*sc.ReadOnlyRootFilesystem:
					t.Fatalf("container %s has a writable root file system", ct.Name)
				case sc.SeccompProfile == nil || sc.SeccompProfile.Type != corev1.SeccompProfileTypeRuntimeDefault:
					t.Fatalf("container %s seccomp %+v, want RuntimeDefault", ct.Name, sc.SeccompProfile)
				case sc.RunAsUser == nil:
					t.Fatalf("container %s names no user", ct.Name)
				}
				wantRoot := c.root && ct.Name == Container
				if gotRoot := *sc.RunAsUser == 0; gotRoot != wantRoot {
					t.Fatalf("container %s runs as uid %d, root wanted: %v", ct.Name, *sc.RunAsUser, wantRoot)
				}
				if !wantRoot && (sc.RunAsGroup == nil || *sc.RunAsGroup != 65532 || *sc.RunAsUser != 65532 || sc.RunAsNonRoot == nil || !*sc.RunAsNonRoot) {
					t.Fatalf("container %s runs as %d:%v nonRoot %v, want 65532:65532 and runAsNonRoot", ct.Name, *sc.RunAsUser, sc.RunAsGroup, sc.RunAsNonRoot)
				}
			}
		})
	}
}

func TestRenderUnknownRoleIsNil(t *testing.T) {
	for _, role := range []string{"", "Copy", "admin"} {
		if job := Render(role, "x", machine("sync")); job != nil {
			t.Fatalf("Render(%q) = %s, want nil", role, job.Name)
		}
	}
}

func TestRenderDoesNotShareTheArgs(t *testing.T) {
	in := machine("sync", "--cycle", "0")
	job := Render(RoleCopy, "c0", in)
	in.Args[2] = "9"
	if got := job.Spec.Template.Spec.Containers[0].Args[2]; got != "0" {
		t.Fatalf("the Job follows a later change of the caller's args: %q", got)
	}
}

func TestNames(t *testing.T) {
	// sha256("abc") = ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad
	if got := Hash("abc"); got != "ba7816bf8f" {
		t.Fatalf("Hash(abc) = %q", got)
	}
	if got := JobName("abc", "conv"); got != "mig-ba7816bf8f-conv" {
		t.Fatalf("JobName = %q", got)
	}
	if got := ClaimName("abc", 2001); got != "mig-ba7816bf8f-d2001" {
		t.Fatalf("ClaimName = %q", got)
	}
	if got := DevicePath(corev1.PersistentVolumeBlock, 2000); got != "/dev/target/disk-2000" {
		t.Fatalf("block DevicePath = %q", got)
	}
	if got := DevicePath("", 2000); got != "/dev/target/disk-2000" {
		t.Fatalf("default DevicePath = %q", got)
	}
	if got := DevicePath(corev1.PersistentVolumeFilesystem, 2000); got != "/target/disk-2000/disk.img" {
		t.Fatalf("file-system DevicePath = %q", got)
	}
	if got := SecretProviderClass("dc1"); got != "source-dc1" {
		t.Fatalf("SecretProviderClass = %q", got)
	}
}

func finished(message string, code int32) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "p"},
		Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{
			{Name: "sidecar", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Message: "not json"}}},
			{Name: "vmcopy", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Message: message, ExitCode: code}}},
		}},
	}
}

func TestResultReadsASuccess(t *testing.T) {
	msg := `{"schema":"openova.io/vmcopy-result/v1","command":"ping","ok":true,"seconds":1.5,"disks":[],"data":{"product":"VMware vCenter Server 8.0","instanceUUID":"u-1"}}`
	r, err := Result(finished(msg, 0))
	if err != nil {
		t.Fatal(err)
	}
	if !r.OK || r.Command != "ping" || r.Seconds != 1.5 || r.Error != nil {
		t.Fatalf("result %+v", r)
	}
	if got, want := string(r.Data), `{"product":"VMware vCenter Server 8.0","instanceUUID":"u-1"}`; got != want {
		t.Fatalf("data %s, want %s", got, want)
	}
}

func TestResultReadsAFailure(t *testing.T) {
	msg := `{"schema":"openova.io/vmcopy-result/v1","command":"ping","ok":false,"seconds":0.2,"disks":[],"error":{"reason":"ThumbprintMismatch","message":"the server presented AA"}}`
	r, err := Result(finished(msg, 1))
	if err != nil {
		t.Fatal(err)
	}
	if r.OK || r.Error == nil || r.Error.Reason != result.ThumbprintMismatch || r.Error.Message != "the server presented AA" {
		t.Fatalf("result %+v, error %+v", r, r.Error)
	}
}

func TestResultWithoutAResult(t *testing.T) {
	running := &corev1.Pod{Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{
		{Name: "vmcopy", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}},
	}}}
	otherOnly := &corev1.Pod{Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{
		{Name: "sidecar", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Message: "{}"}}},
	}}}
	cases := map[string]*corev1.Pod{
		"no pod":                 nil,
		"no container status":    {},
		"only another container": otherOnly,
		"still running":          running,
		"empty message":          finished("", 137),
	}
	for name, pod := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := Result(pod)
			if !errors.Is(err, ErrNoResult) {
				t.Fatalf("error %v, want ErrNoResult", err)
			}
		})
	}
}

func TestResultRefusesAForeignMessage(t *testing.T) {
	cases := map[string]string{
		"not json":            "panic: runtime error",
		"another schema":      `{"schema":"openova.io/vmcopy-result/v2","command":"ping","ok":true}`,
		"no schema":           `{"command":"ping","ok":true}`,
		"not ok and no error": `{"schema":"openova.io/vmcopy-result/v1","command":"ping","ok":false}`,
	}
	for name, msg := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := Result(finished(msg, 1))
			if err == nil {
				t.Fatal("no error")
			}
			if errors.Is(err, ErrNoResult) {
				t.Fatalf("a message that is there is reported as missing: %v", err)
			}
		})
	}
}
