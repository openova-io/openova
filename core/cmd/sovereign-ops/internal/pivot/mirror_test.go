package pivot

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

const mirrorFix = "registry.t42.omani.works"

// kitCLIConfig is the kit's OpenTofu CLI configuration as Flux substitutes it
// with REGISTRY_HOST host and the contract's path of the mirror.
func kitCLIConfig(t *testing.T, host string) string {
	t.Helper()
	var cm struct{ Data map[string]string }
	readYAML(t, "clusters/_template/infrastructure/providers/base/opentofu-cli-config.yaml", &cm)
	return substituteHost(t, cm.Data[".tofurc"], host)
}

func substituteHost(t *testing.T, text, host string) string {
	t.Helper()
	out := strings.NewReplacer("${REGISTRY_HOST:=ghcr.io}", host,
		"${REGISTRY_PATH_TOFU_PROVIDERS:=openova-io/tofu-providers-2}", "openova-io/tofu-providers-2", "$$", "$").Replace(text)
	if !strings.Contains(out, `"`+host+"/") {
		t.Fatalf("the CLI configuration does not follow REGISTRY_HOST: %s", text)
	}
	return out
}

// flip sets the world after upstream-flip: the Sovereign consumes the registry
// host, and the CLI configuration of the run is text, none when empty.
func (w *world) flip(host, text string) {
	w.t.Helper()
	vars := w.cms["flux-system/sovereign-variables"]
	vars["SOVEREIGN_CONSUME"], vars["REGISTRY_HOST"] = "local", host
	w.cfg.cliConfig = ""
	if text != "" {
		w.cfg.cliConfig = filepath.Join(w.t.TempDir(), ".tofurc")
		must(w.t, os.WriteFile(w.cfg.cliConfig, []byte(text), 0o600))
	}
}

// planned tells whether a plan ran.
func (w *world) planned() bool {
	for _, a := range w.tofuArgs {
		if a[0] == "plan" {
			return true
		}
	}
	return false
}

// TestPlanGateProviderSource: once the Sovereign consumes its own registry the
// plan gate plans only with a CLI configuration that names that registry and
// no other source; before that a run needs none.
func TestPlanGateProviderSource(t *testing.T) {
	good := kitCLIConfig(t, mirrorFix)
	for _, c := range []struct{ name, host, text, err string }{
		{"the kit's configuration", mirrorFix, good, ""},
		{"a source only named in a comment", mirrorFix, "# direct {} is not used\n" + good, ""},
		{"no configuration", mirrorFix, "", "has no --tofu-cli-config; the plan does not run, because OpenTofu would ask the public provider registry"},
		{"the origin's mirror", mirrorFix, kitCLIConfig(t, "ghcr.io"), "takes providers from ghcr.io, not from the Sovereign's own registry " + mirrorFix},
		{"a direct block", mirrorFix, strings.Replace(good, "provider_installation {", "provider_installation {\n  direct {}", 1), "has a direct block"},
		{"no mirror", mirrorFix, "disable_checkpoint = true\n", "names no oci_mirror; the plan does not run"},
		{"no host of the registry", "", good, "has no value REGISTRY_HOST"},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newWorld(t, "huawei", "supplied")
			w.setOwnKey(ownKeyFix)
			w.flip(c.host, c.text)
			_, err := w.run()
			if c.err == "" {
				must(t, err)
			} else if err == nil || !strings.HasPrefix(err.Error(), "plan-gate: ") || !strings.Contains(err.Error(), c.err) {
				t.Fatalf("want the refusal %q of the plan gate, got %v", c.err, err)
			}
			if w.planned() != (c.err == "") || (w.status()["pivot.plan-gate"] == "done") != (c.err == "") {
				t.Errorf("a plan ran: %v, the status %v", w.planned(), w.status())
			}
		})
	}
	t.Run("a configuration that cannot be read", func(t *testing.T) {
		w := newWorld(t, "huawei", "supplied")
		w.setOwnKey(ownKeyFix)
		w.flip(mirrorFix, good)
		must(t, os.Remove(w.cfg.cliConfig))
		if _, err := w.run(); err == nil || !strings.Contains(err.Error(), "the OpenTofu CLI configuration cannot be read") || w.planned() {
			t.Fatalf("want the refusal, got %v", err)
		}
	})
}

// TestRotationProviderSource: the plan of a rotation holds the same rule.
func TestRotationProviderSource(t *testing.T) {
	w, id, clock := newRotWorld(t, "minted")
	w.tofuArgs = nil
	w.flip(mirrorFix, "")
	_, _, err := w.rotate(id, clock, "credential-rotation-a")
	if err == nil || !strings.Contains(err.Error(), "has no --tofu-cli-config") || w.planned() {
		t.Fatalf("want the refusal and no plan, got %v (a plan ran: %v)", err, w.planned())
	}
	if strings.Contains(strings.Join(id.calls, " "), "revoke") {
		t.Errorf("the refused run revoked a key: %v", id.calls)
	}
	w, id, clock = newRotWorld(t, "minted")
	w.tofuArgs = nil
	w.flip(mirrorFix, kitCLIConfig(t, mirrorFix))
	if _, _, err := w.rotate(id, clock, "credential-rotation-a"); err != nil || !w.planned() {
		t.Fatalf("want a rotation with a plan, got %v (a plan ran: %v)", err, w.planned())
	}
}

// folderCheck looks into the folders of a run at the moment of its plan.
type folderCheck struct {
	tofuFake
	tree  string
	plans int
}

func (f *folderCheck) run(ctx context.Context, dir string, env []string, stdin []byte, args ...string) ([]byte, []byte, int, error) {
	t := f.w.t
	if args[0] == "plan" {
		f.plans++
		if !strings.HasPrefix(dir, f.tree+string(filepath.Separator)) {
			t.Errorf("the plan runs in %s, not below the tree folder", dir)
		}
		if out := strings.TrimPrefix(args[len(args)-1], "-out="); !strings.HasPrefix(out, f.w.cfg.workdir+string(filepath.Separator)) {
			t.Errorf("the plan file is %s, not in the work folder", out)
		}
		vars, err := os.ReadFile(filepath.Join(dir, "ownership-pivot.auto.tfvars.json")) // #nosec G304 -- the variables the run wrote
		if err != nil || !strings.Contains(string(vars), ownKeyFix["secret_key"]) {
			t.Errorf("the plan does not see the variables: %v", err)
		}
		cache := ""
		for _, e := range env {
			if v, ok := strings.CutPrefix(e, "TF_PLUGIN_CACHE_DIR="); ok {
				cache = v
			}
		}
		if st, err := os.Stat(cache); err != nil || !st.IsDir() || !strings.HasPrefix(cache, f.tree+string(filepath.Separator)) {
			t.Errorf("OpenTofu's provider folder %q is not a folder below the tree folder: %v", cache, err)
		}
		// No regular file of the tree folder holds a credential.
		must(t, filepath.WalkDir(f.tree, func(p string, d os.DirEntry, err error) error {
			if err != nil || !d.Type().IsRegular() {
				return err
			}
			b, err := os.ReadFile(p) // #nosec G304 G122 -- a file of the test's folder
			f.w.noSecret(string(b), "the file "+p+" of the tree folder")
			return err
		}))
	}
	return f.tofuFake.run(ctx, dir, env, stdin, args...)
}

// TestTreeFolder: with --tree-dir the pack's tree, where init unpacks the
// providers, is in that folder and holds no credential; the variables and the
// plan file stay in the work folder, and both folders are empty at the end.
func TestTreeFolder(t *testing.T) {
	w := newWorld(t, "huawei", "supplied")
	w.setOwnKey(ownKeyFix)
	w.cfg.treeDir = t.TempDir()
	f := &folderCheck{tofuFake: tofuFake{w}, tree: w.cfg.treeDir}
	_, err := w.runWith(deps{cluster: w, tofu: f, identity: identityFake{w},
		login: func(context.Context) (store, string, error) { return w, baoTokenFix, nil },
		git:   w.git, peer: w.peerLogin, bringUp: w.upRegions(&w.upLog)})
	must(t, err)
	if f.plans != 1 {
		t.Errorf("%d plans ran, want 1", f.plans)
	}
	for _, dir := range []string{w.cfg.treeDir, w.cfg.workdir} {
		if left, err := os.ReadDir(dir); err != nil || len(left) != 0 {
			t.Errorf("after the run %s holds %v (%v)", dir, left, err)
		}
	}
	w.cfg.treeDir = filepath.Join(w.cfg.treeDir, "absent")
	if _, err := w.run(); err == nil || !strings.Contains(err.Error(), "make a folder in the tree folder") {
		t.Errorf("want the refusal of a tree folder that does not exist, got %v", err)
	}
}

// TestRealMirrorIsTheOnlySource runs the real OpenTofu after the switch with
// a module that needs a provider and a mirror that lacks it: init asks the
// mirror, fails, names it, and never takes the provider from the public
// registry, which the machine of the test may reach.
func TestRealMirrorIsTheOnlySource(t *testing.T) {
	r := newRealRig(t)
	_, err := r.run(t)
	must(t, err)
	srv := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(srv.Close)
	host := strings.TrimPrefix(srv.URL, "https://")
	r.w.flip(host, "")
	must(t, os.WriteFile(r.tofurc, []byte(kitCLIConfig(t, host)), 0o600))
	r.w.cfg.cliConfig = r.tofurc
	r.w.cms["flux-system/sovereign-release"]["GITOPS_REVISION"] = "provider"
	_, err = r.run(t)
	if err == nil || !strings.HasPrefix(err.Error(), "plan-gate: ") || !strings.Contains(err.Error(), "come only from the Sovereign's mirror "+host+" and never from the public registry") ||
		!strings.Contains(err.Error(), "hashicorp/random") {
		t.Fatalf("want a failed init that names the mirror %s and the provider, got %v", host, err)
	}
	// A module whose providers are all there plans with the same configuration.
	r.w.cms["flux-system/sovereign-release"]["GITOPS_REVISION"] = "in-place"
	_, err = r.run(t)
	must(t, err)
}

// replacementJob is what the console, the admission policies and the saga rely on
// in the CronJob of the replacement: its name, a run every ten minutes, one at a
// time, and the label on the Job and on its Pods. Without the label on the Pods
// a Job the console starts from this template is not admitted.
const replacementJob = `kind: CronJob
metadata:
  name: cloud-key-replacement
  namespace: catalyst
  labels:
    app.kubernetes.io/name: cloud-key-replacement
    app.kubernetes.io/part-of: sovereign-ops
spec:
  schedule: "*/10 * * * *"
  timeZone: Etc/UTC
  concurrencyPolicy: Forbid
`

// TestRotationManifest: the CronJob and the Job of the rotation pass the flags
// of the plan and mount what they name, as the Job of the step does.
func TestRotationManifest(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(repoRoot, "clusters/_template/infrastructure/base/credential-rotation.yaml"))
	must(t, err)
	seen := 0
	var config string
	for _, doc := range strings.Split(string(b), "\n---\n") {
		var o struct {
			Kind     string
			Metadata struct{ Name string }
			Data     map[string]string
			Spec     struct {
				JobTemplate jobSpec
			}
		}
		must(t, yaml.Unmarshal([]byte(doc), &o))
		var job jobSpec
		switch o.Kind {
		case "ConfigMap":
			config = o.Data[".tofurc"]
			continue
		case "CronJob":
			job = o.Spec.JobTemplate
		case "Job":
			must(t, yaml.Unmarshal([]byte(doc), &job))
		default:
			continue
		}
		seen++
		if o.Metadata.Name == "cloud-key-replacement" {
			tpl := o.Spec.JobTemplate
			for what, l := range map[string]map[string]string{"Job": tpl.Metadata.Labels, "Pods": tpl.Spec.Template.Metadata.Labels} {
				if l["app.kubernetes.io/managed-by"] != "flux" {
					t.Errorf("the %s of the replacement carry the labels %v", what, l)
				}
			}
			if args := tpl.Spec.Template.Spec.Containers[0].Args; !slices.Contains(args, "--first") || !slices.Contains(args, "--request-id=$(JOB_NAME)") {
				t.Errorf("the replacement runs %q", args)
			}
		}
		job.planFolders(t, o.Kind+" credential-rotation")
	}
	if seen != 3 {
		t.Fatalf("%d Jobs in the manifest, want 3", seen)
	}
	if !strings.Contains(string(b), replacementJob) {
		t.Errorf("the CronJob the console starts a replacement from is not in the manifest as it needs it:\n%s", replacementJob)
	}
	path := filepath.Join(t.TempDir(), ".tofurc")
	must(t, os.WriteFile(path, []byte(substituteHost(t, config, mirrorFix)), 0o600))
	w := newWorld(t, "huawei", "supplied")
	w.flip(mirrorFix, "")
	w.cfg.cliConfig = path
	p := &pivot{cfg: w.cfg, d: deps{cluster: w}}
	if host, err := p.ownMirror(context.Background()); err != nil || host != mirrorFix {
		t.Errorf("the manifest's CLI configuration is refused: %q, %v", host, err)
	}
}
