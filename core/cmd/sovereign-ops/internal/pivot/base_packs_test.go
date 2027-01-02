package pivot

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

var packsRoot = filepath.Join("..", "..", "..", "..", "..", "infra", "providers")

// packBase is the base Workspace of a pack of the repository as base-commit
// reads it, before the address and the revision are filled in.
func packBase(t *testing.T, pack string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(packsRoot, pack, "workspaces", "base.yaml")) // #nosec G304 -- a file of the repository
	if err != nil {
		t.Fatalf("the pack %s has no base Workspace, so base-commit stops on its Sovereign: %v", pack, err)
	}
	return string(b)
}

// TestEveryPackHasItsBaseWorkspace: base-commit takes workspaces/base.yaml of
// the Sovereign's own pack. Each pack of the repository holds one, of its own
// bootstrap module, which base-commit accepts for the base and for a unit and
// which reads the two input objects base-inputs writes.
func TestEveryPackHasItsBaseWorkspace(t *testing.T) {
	packs, err := filepath.Glob(filepath.Join(packsRoot, "*", "profile.yaml"))
	if err != nil || len(packs) == 0 {
		t.Fatalf("no pack profile under %s: %v", packsRoot, err)
	}
	for _, file := range packs {
		pack := filepath.Base(filepath.Dir(file))
		t.Run(pack, func(t *testing.T) {
			raw := packBase(t, pack)
			doc := []byte(strings.NewReplacer("${GITOPS_REPO_URL}", "https://git.example.test/r.git", "${GITOPS_REVISION}", "v1.4.0").Replace(raw))
			if bytes.Contains(doc, []byte("${")) {
				t.Errorf("a variable base-commit does not fill is left in:\n%s", doc)
			}
			if _, err := stamp(doc, deployment); err != nil {
				t.Errorf("base-commit refuses the base: %v", err)
			}
			if _, err := unitWorkspace(doc, unitFix, deployment); err != nil {
				t.Errorf("base-commit refuses the base as the model of a unit: %v", err)
			}
			var ws struct {
				Metadata struct{ Name, Namespace string }
				Spec     struct {
					ForProvider struct {
						Module   string
						VarFiles []struct {
							Source          string
							ConfigMapKeyRef struct{ Name, Key string }
							SecretKeyRef    struct{ Name, Key string }
						}
					}
				}
			}
			must(t, yaml.Unmarshal(doc, &ws))
			if ws.Metadata.Name != "sovereign-base" || ws.Metadata.Namespace != "catalyst-infra" {
				t.Errorf("the base is %s/%s", ws.Metadata.Namespace, ws.Metadata.Name)
			}
			if want := "git::https://git.example.test/r.git//infra/providers/" + pack + "?ref=v1.4.0"; ws.Spec.ForProvider.Module != want {
				t.Errorf("the base runs the module %s, want %s", ws.Spec.ForProvider.Module, want)
			}
			var files []string
			for _, f := range ws.Spec.ForProvider.VarFiles {
				files = append(files, f.Source+" "+f.ConfigMapKeyRef.Name+f.SecretKeyRef.Name+" "+f.ConfigMapKeyRef.Key+f.SecretKeyRef.Key)
			}
			if want := []string{"ConfigMapKey sovereign-base-inputs inputs.auto.tfvars.json", "SecretKey sovereign-base-secret-inputs secret.auto.tfvars.json"}; !slices.Equal(files, want) {
				t.Errorf("the base reads %q, want %q", files, want)
			}
		})
	}
}

// awsWorld is a Sovereign of the pack aws: its bootstrap key in the bring-up
// Secret under the keys the pack's module writes, its custody bundle with the
// variables of that module, and the pack's own base Workspace.
func awsWorld(t *testing.T) (w *world, own map[string]string) {
	t.Helper()
	boot := map[string]string{"aws_access_key": bootKey["access_key"], "aws_secret_key": bootKey["secret_key"]}
	own = map[string]string{"aws_access_key": ownKeyFix["access_key"], "aws_secret_key": ownKeyFix["secret_key"]}
	w = newWorld(t, "aws", "supplied")
	w.base = packBase(t, "aws")
	gone := filepath.Join(t.TempDir(), "not-mounted")
	w.cfg.bootstrapCreds, w.cfg.bucketCreds = gone, gone
	w.cfg.bootstrapSecret, w.cfg.bucketSecret = "flux-system/cloud-credentials", "flux-system/object-storage"
	w.secrets = map[string]map[string]string{
		"flux-system/cloud-credentials": {"aws-access-key-id": boot["aws_access_key"], "aws-secret-access-key": boot["aws_secret_key"]},
		"flux-system/object-storage":    {"s3-access-key": bucketKey["access-key"], "s3-secret-key": bucketKey["secret-key"]},
	}
	vars, err := json.Marshal(map[string]interface{}{"aws_access_key": boot["aws_access_key"], "aws_secret_key": boot["aws_secret_key"],
		"dynadot_key": dynadotFix, "admin_seed": seedFix, "regions": []string{selfFix},
		"variables": map[string]string{"SOVEREIGN_CONSUME": "origin", "LOCAL_REGISTRY_HOST": "registry.example.test"}})
	must(t, err)
	files, err := json.Marshal(map[string]string{"terraform.tfstate": base64.StdEncoding.EncodeToString(stateDoc(lineageFix, 9, 3)),
		"tofu.auto.tfvars.json": base64.StdEncoding.EncodeToString(vars)})
	must(t, err)
	w.kv[custodyPath]["files"] = string(files)
	return w, own
}

// TestOwnKeyOfEveryPack: what each pack's profile says of a key that replaces
// itself. Only the pack whose cloud lets it says caller, and the id is read
// from the field that holds it.
func TestOwnKeyOfEveryPack(t *testing.T) {
	for name, want := range map[string]ckPack{
		"aws":     {API: "caller", KeysPerIdentity: 2, KeyIDField: "aws_access_key"},
		"huawei":  {API: "none", KeysPerIdentity: 2, KeyIDField: "access_key"},
		"hetzner": {API: "none"},
	} {
		got, err := readOwnKey(filepath.Join(repoRoot, "infra/providers", name))
		must(t, err)
		if got != want {
			t.Errorf("%s: %+v, want %+v", name, got, want)
		}
	}
	_, own := awsWorld(t)
	pack, err := readOwnKey(filepath.Join(repoRoot, "infra/providers/aws"))
	must(t, err)
	if id := (&ckRun{pack: pack}).keyID(own); id == "" || id != own["aws_access_key"] {
		t.Errorf("the id of a key of the pack aws is read as %q", id)
	}
}

// TestRunOnThePackAws is a whole run on a Sovereign of the pack aws with the
// pack's own main.tf, profile, readers and base Workspace: it records the two
// fields of the bootstrap key and that no driver reads it, takes the
// bootstrap key where it has no other, puts the own key in its place in the plan's
// variables and commits the base of the pack's module.
func TestRunOnThePackAws(t *testing.T) {
	w, _ := awsWorld(t)
	_, err := w.run()
	must(t, err)
	w.holds("catalyst/cloud/aws/sovereign", map[string]string{"aws_access_key": bootKey["access_key"]})

	w, own := awsWorld(t)
	w.setOwnKey(own)
	ev, err := w.run()
	if err != nil || len(ev) != 5 {
		t.Fatalf("a run on the pack aws: %v %q", err, ev)
	}
	keys, err := BootstrapSecretKeys(w.status())
	if err != nil || len(keys) != 2 || keys["aws_access_key"] != "aws-access-key-id" || keys["aws_secret_key"] != "aws-secret-access-key" {
		t.Errorf("the run recorded the bootstrap keys %v (%v)", keys, err)
	}
	if got := w.status()[KeyBringUpReaders]; got != "[]" {
		t.Errorf("the run recorded the bring-up readers %q, want []", got)
	}
	if !bytes.Contains(w.planVars, []byte(own["aws_secret_key"])) || bytes.Contains(w.planVars, []byte(bootKey["secret_key"])) {
		t.Errorf("the plan's variables hold the own key and not the bootstrap key: %s", w.planVars)
	}
	if committed := w.gitFile("workspace-sovereign-base.yaml"); !bytes.Contains(committed, []byte("//infra/providers/aws?ref=v1.4.0")) {
		t.Errorf("the committed base does not run the module of the pack: %s", committed)
	}
	wantConsumeLocal(t, w)
}

// wantConsumeLocal checks the variables document of the committed base inputs:
// the bootstrap ran with SOVEREIGN_CONSUME origin, and a machine made from the
// committed inputs after the switch pulls from the Sovereign's own registry
// (SOV-677). Every other key is as the bootstrap had it.
func wantConsumeLocal(t *testing.T, w *world) {
	t.Helper()
	var cm struct{ Data map[string]string }
	must(t, yaml.Unmarshal(w.gitFile("sovereign-base-inputs.yaml"), &cm))
	var in struct{ Variables map[string]string }
	must(t, json.Unmarshal([]byte(cm.Data[inputsKey]), &in))
	if want := map[string]string{"SOVEREIGN_CONSUME": "local", "LOCAL_REGISTRY_HOST": "registry.example.test", "REGISTRY_PULL_USER": pullFix.user}; !maps.Equal(in.Variables, want) {
		t.Errorf("the committed inputs have the variables %v, want %v", in.Variables, want)
	}
}

// TestConsumeLocalKeepsAnInputWithoutTheKey: inputs that carry no variables
// document, or one without SOVEREIGN_CONSUME, stay as they are.
func TestConsumeLocalKeepsAnInputWithoutTheKey(t *testing.T) {
	for _, in := range []string{`{"a":"b"}`, `{"variables":{"K":"v"}}`, `{"variables":null}`} {
		var doc map[string]json.RawMessage
		must(t, json.Unmarshal([]byte(in), &doc))
		must(t, consumeLocal(doc))
		if got, err := json.Marshal(doc); err != nil || string(got) != in {
			t.Errorf("%s became %s (%v)", in, got, err)
		}
	}
}
