package pivot

import (
	"bytes"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// repoRoot is the repository's root, from this package's folder.
const repoRoot = "../../../../.."

// jobSpec is what the test reads of the Job of the step; JSON names match
// the fields without regard to case.
type jobSpec struct {
	Kind     string
	Metadata struct {
		Namespace string
		Labels    map[string]string
	}
	Spec struct {
		Template struct {
			Metadata struct{ Labels map[string]string }
			Spec     struct {
				ServiceAccountName string
				Containers         []struct {
					Command, Args []string
					Env           []struct {
						Name      string
						ValueFrom map[string]interface{}
					}
					EnvFrom      []interface{}
					VolumeMounts []struct {
						Name, MountPath string
						ReadOnly        bool
					}
				}
				Volumes []struct {
					Name      string
					EmptyDir  *struct{ Medium, SizeLimit string }
					ConfigMap *struct{ Name string }
					Projected *struct {
						Sources []struct {
							ServiceAccountToken *struct{ Audience, Path string }
						}
					}
					Secret *struct{ Items []struct{ Path string } }
				}
			}
		}
	}
}

func readYAML(t *testing.T, file string, v interface{}) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(repoRoot, file)) // #nosec G304 -- a file of the repository
	must(t, err)
	must(t, yaml.Unmarshal(b, v))
	return b
}

// planFolders holds a Job that plans the pack's module to the folders of the
// plan: --tree-dir is an emptyDir on the disk with a limit, --workdir one in
// memory, and --tofu-cli-config a file of a read-only ConfigMap volume.
func (j jobSpec) planFolders(t *testing.T, what string) {
	t.Helper()
	pod := j.Spec.Template.Spec
	if len(pod.Containers) != 1 || len(pod.Containers[0].Args) == 0 {
		t.Fatalf("%s is not one container with arguments", what)
	}
	c := pod.Containers[0]
	arg := func(name string) string {
		for _, a := range c.Args {
			if v, ok := strings.CutPrefix(a, name+"="); ok {
				return v
			}
		}
		t.Errorf("%s does not pass %s", what, name)
		return ""
	}
	// at is the index of the volume mounted at dir and whether it is read-only.
	at := func(dir string) (int, bool) {
		for _, m := range c.VolumeMounts {
			for i, v := range pod.Volumes {
				if m.MountPath == dir && v.Name == m.Name {
					return i, m.ReadOnly
				}
			}
		}
		return -1, false
	}
	if i, _ := at(arg("--tree-dir")); i < 0 || pod.Volumes[i].EmptyDir == nil || pod.Volumes[i].EmptyDir.Medium != "" || pod.Volumes[i].EmptyDir.SizeLimit == "" {
		t.Errorf("%s: the tree folder is not an emptyDir on the disk with a limit", what)
	}
	if i, _ := at(arg("--workdir")); i < 0 || pod.Volumes[i].EmptyDir == nil || pod.Volumes[i].EmptyDir.Medium != "Memory" {
		t.Errorf("%s: the work folder is not an emptyDir of medium Memory", what)
	}
	if i, ro := at(path.Dir(arg("--tofu-cli-config"))); i < 0 || !ro || pod.Volumes[i].ConfigMap == nil {
		t.Errorf("%s: the CLI configuration is not a file of a read-only ConfigMap volume", what)
	}
	if i, ro := at("/etc/opentofu/oci"); i < 0 || !ro || pod.Volumes[i].Secret == nil {
		t.Errorf("%s: the login of the provider mirror is not mounted read-only at /etc/opentofu/oci", what)
	}
}

// credentialName is an environment variable name the guard of the
// repository refuses for a value that may be a credential.
var credentialName = regexp.MustCompile(`(?i)key|token|secret|password|credential|signer|bearer|private`)

// TestOwnershipPivotJob holds the Job of the step, as the cutover chart must
// render it, to the rules of the command: the arguments are its flags; it
// logs in with a projected token of a service account the role sovereign-ops
// admits and holds no token; no credential is in the environment or an
// argument; the work folder is in memory; the two keys are files of read-only
// Secret volumes, the bootstrap key under the pack's credential keys.
func TestOwnershipPivotJob(t *testing.T) {
	const file = "tests/hermetic/handover/fixtures/ownership-pivot-job.yaml"
	var job jobSpec
	raw := readYAML(t, file, &job)
	w := &world{t: t}
	w.noSecret(string(raw), file)
	pod := job.Spec.Template.Spec
	if job.Kind != "Job" || len(pod.Containers) != 1 {
		t.Fatalf("%s is not a Job of one container", file)
	}
	job.planFolders(t, file)
	c := pod.Containers[0]
	if len(c.Command) != 0 || len(c.Args) == 0 || c.Args[0] != "ownership-pivot" {
		t.Fatalf("the container runs %v %v, not the image's entry point with the command ownership-pivot", c.Command, c.Args)
	}
	cfg := config{}
	var stderr bytes.Buffer
	fs, _, _ := flags(&cfg, &stderr)
	if err := fs.Parse(c.Args[1:]); err != nil || fs.NArg() != 0 {
		t.Fatalf("the arguments %v are not the command's flags: %v %s", c.Args[1:], err, stderr.String())
	}
	for _, a := range c.Args {
		w.noSecret(a, "an argument")
	}

	// The service account is one the role sovereign-ops admits.
	var bao struct {
		StateKey struct {
			JobIdentities []struct{ ServiceAccount, Namespace string }
		}
	}
	readYAML(t, "platform/openbao/chart/values.yaml", &bao)
	admitted := false
	for _, id := range bao.StateKey.JobIdentities {
		admitted = admitted || (id.ServiceAccount == pod.ServiceAccountName && id.Namespace == job.Metadata.Namespace)
	}
	if !admitted || cfg.baoRole != "sovereign-ops" {
		t.Errorf("the Job runs as %s/%s with role %s; the role sovereign-ops admits %+v", job.Metadata.Namespace, pod.ServiceAccountName, cfg.baoRole, bao.StateKey.JobIdentities)
	}

	// No credential in the environment.
	if len(c.EnvFrom) != 0 {
		t.Error("the container takes its environment from an object (envFrom)")
	}
	for _, e := range c.Env {
		if credentialName.MatchString(e.Name) || e.ValueFrom["secretKeyRef"] != nil {
			t.Errorf("the environment variable %s may hold a credential", e.Name)
		}
	}

	// Each folder of a flag is a mount of the volume it needs.
	mountOf := func(dir string) (string, bool) {
		for _, m := range c.VolumeMounts {
			if m.MountPath == dir {
				return m.Name, m.ReadOnly
			}
		}
		t.Fatalf("no volume is mounted at %s", dir)
		return "", false
	}
	vols := map[string]int{}
	for i, v := range pod.Volumes {
		vols[v.Name] = i
	}
	work, _ := mountOf(cfg.workdir)
	if v := pod.Volumes[vols[work]]; v.EmptyDir == nil || v.EmptyDir.Medium != "Memory" {
		t.Errorf("the work folder %s is not an emptyDir of medium Memory", cfg.workdir)
	}
	jwt, _ := mountOf(path.Dir(cfg.jwtFile))
	if v := pod.Volumes[vols[jwt]]; v.Projected == nil || len(v.Projected.Sources) != 1 || v.Projected.Sources[0].ServiceAccountToken == nil ||
		v.Projected.Sources[0].ServiceAccountToken.Audience != "openbao" || v.Projected.Sources[0].ServiceAccountToken.Path != path.Base(cfg.jwtFile) {
		t.Errorf("%s is not the projected service account token of audience openbao, alone in its volume", cfg.jwtFile)
	}
	items := func(dir string) []string {
		name, ro := mountOf(dir)
		v := pod.Volumes[vols[name]]
		if v.Secret == nil || !ro {
			t.Fatalf("%s is not a read-only Secret volume", dir)
		}
		var out []string
		for _, it := range v.Secret.Items {
			out = append(out, it.Path)
		}
		sort.Strings(out)
		return out
	}
	if got := strings.Join(items(cfg.bucketCreds), ","); got != "access-key,secret-key" {
		t.Errorf("the bucket's key pair is %s, want the files access-key and secret-key", got)
	}
	var profile struct {
		Spec struct {
			Credentials struct{ Fields []struct{ Key string } }
		}
	}
	readYAML(t, "infra/providers/huawei/profile.yaml", &profile)
	var keys []string
	for _, f := range profile.Spec.Credentials.Fields {
		keys = append(keys, f.Key)
	}
	sort.Strings(keys)
	if got, want := strings.Join(items(cfg.bootstrapCreds), ","), strings.Join(keys, ","); got != want {
		t.Errorf("the bootstrap key's files are %s, want the credential keys of the huawei profile %s", got, want)
	}
}
