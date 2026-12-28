package restore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"
)

// result is the answer of the scripted OpenTofu to one call.
type result struct {
	code   int
	stderr string
	err    error
}

// script is OpenTofu over the bucket of a Sovereign: workspace list names
// the states of pulls, state pull prints the selected one, destroy prints
// out of its folder, and a call whose recorded line begins with a key of
// fail answers that result. It records every call as "<folder>: <args>",
// with the inputs folder as <in>; an init also records the state key of the
// back end the folder holds and each file of the back end that is missing
// or empty, and a destroy a folder without main.tf.
type script struct {
	in       string
	pulls    map[string]string
	fail     map[string]result
	out      map[string]string
	selected string
	calls    []string
}

var (
	backendKey   = regexp.MustCompile(`key\s+= "([^"]+)"`)
	backendFiles = regexp.MustCompile(`(?:shared_credentials_files\s+= \[|file\()"([^"]+)"`)
)

func (s *script) run(_ context.Context, dir string, args ...string) ([]byte, []byte, int, error) {
	line := filepath.Base(dir) + ": " + strings.ReplaceAll(strings.Join(args, " "), s.in, "<in>")
	switch args[0] {
	case "init":
		tf, err := os.ReadFile(filepath.Join(dir, tfFile)) // #nosec G304 -- the test's own folder
		if m := backendKey.FindSubmatch(tf); err == nil && m != nil {
			line += " @" + string(m[1])
		}
		for _, m := range backendFiles.FindAllSubmatch(tf, -1) {
			if b, err := os.ReadFile(string(m[1])); err != nil || len(b) == 0 { // #nosec G304 -- a file the back end names
				line += " (no " + filepath.Base(string(m[1])) + ")"
			}
		}
	case "destroy":
		if _, err := os.Stat(filepath.Join(dir, "main.tf")); err != nil {
			line += " (no main.tf)"
		}
	}
	s.calls = append(s.calls, line)
	for prefix, r := range s.fail {
		if strings.HasPrefix(line, prefix) {
			return nil, []byte(r.stderr), r.code, r.err
		}
	}
	switch strings.Join(args[:min(2, len(args))], " ") {
	case "workspace list":
		names := []string{"* default"}
		for n := range s.pulls {
			names = append(names, "  "+n)
		}
		sort.Strings(names[1:])
		return []byte(strings.Join(names, "\n") + "\n"), nil, 0, nil
	case "workspace select":
		s.selected = args[2]
	case "state pull":
		return []byte(s.pulls[s.selected]), nil, 0, nil
	case "destroy -auto-approve":
		return []byte(s.out[filepath.Base(dir)]), nil, 0, nil
	}
	return nil, nil, 0, nil
}

// estate is a released Sovereign on Huawei Cloud as its owner holds it: the
// module with a pack of two bootstrap units and a day-2 unit outside the
// pack, the exported var-files, the key backup and the bucket's key pair,
// and a bucket with the states of both units, an empty one of the day-2
// unit, the state of the permanent canary Workspace every Sovereign has
// (clusters/_template/infrastructure/base/state-canary.yaml: one
// terraform_data), and the base, which holds the state's own bucket and its
// policy.
type estate struct {
	c    decom
	s    *script
	root string
	tmp  string
	log  bytes.Buffer
}

const (
	poolState   = `{"version":4,"resources":[{"mode":"managed","type":"huaweicloud_cce_node_pool","name":"pool","instances":[{"attributes":{"name":"p"}}]}]}`
	accessState = `{"version":4,"resources":[{"mode":"managed","type":"huaweicloud_identity_user","name":"u","instances":[{"index_key":0},{"index_key":1}]}]}`
	baseDoc     = `{"version":4,"resources":[
{"mode":"managed","type":"huaweicloud_obs_bucket","name":"state","instances":[{"attributes":{"bucket":"sovereign-state"}}]},
{"mode":"managed","type":"huaweicloud_obs_bucket_policy","name":"state","instances":[{"attributes":{"bucket":"sovereign-state"}}]},
{"module":"module.net","mode":"managed","type":"huaweicloud_vpc","name":"main","instances":[{"index_key":"a","attributes":{"name":"v"}}]},
{"mode":"managed","type":"huaweicloud_obs_bucket","name":"logs","instances":[{"attributes":{"bucket":"sovereign-logs"}}]},
{"mode":"data","type":"huaweicloud_availability_zones","name":"z","instances":[{"attributes":{}}]}],
"outputs":{"sovereign_fqdn":{"value":"t1.omani.works","type":"string"}}}`
	ownerFQDN = "t1.omani.works"
	// canaryDoc is the state of the canary as OpenTofu pulls it: one
	// terraform_data of the built-in provider, with the marker of CLD-G05.
	canaryDoc = `{"version":4,"serial":1,"lineage":"c","resources":[{"mode":"managed","type":"terraform_data","name":"canary","provider":"provider[\"terraform.io/builtin/terraform\"]",
"instances":[{"attributes":{"id":"6c1e","input":{"value":"cld-g05-plaintext-marker","type":"string"},"output":{"value":"cld-g05-plaintext-marker","type":"string"},"triggers_replace":null}}]}]}`
)

func newEstate(t *testing.T) *estate {
	t.Helper()
	e := &estate{root: t.TempDir(), tmp: t.TempDir()}
	backup, creds := inputs(t, b64(key32(t)))
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	t.Setenv("TMPDIR", e.tmp)
	for rel, body := range map[string]string{
		"providers/huawei/main.tf":                         "# the base\n",
		"providers/huawei/pack.yaml":                       "spec:\n  bootstrapUnits: [provisioner-access, nodepool]\n",
		"providers/huawei/day2/provisioner-access/main.tf": "# a unit\n",
		"providers/huawei/day2/nodepool/main.tf":           "# a unit\n",
		"providers/huawei/day2/waf/main.tf":                "# a claim\n",
		"providers/_shared/shared.tf":                      "# beside the module\n",
		"inputs/" + baseInputs:                             `{"sovereign_fqdn":"` + ownerFQDN + `","region":"me-east-215"}`,
		"inputs/" + secretInputs:                           `{"secret":"x"}`,
		"inputs/provisioner-access-inputs.json":            `{}`,
		"inputs/nodepool-inputs.json":                      `{"size":3}`,
	} {
		write(t, e.at(rel), body)
	}
	e.c = decom{config: config{backup: backup, bucket: bucket, endpoint: "http://127.0.0.1:1", creds: creds, region: "us-east-1", bao: self(t)},
		module: e.at("providers/huawei"), inputs: e.at("inputs"), fqdn: ownerFQDN}
	e.s = &script{in: e.c.inputs, fail: map[string]result{}, out: map[string]string{}, pulls: map[string]string{
		"sovereign-base": baseDoc, "catalyst-infra-nodepool": poolState, "catalyst-infra-provisioner-access": accessState, "catalyst-infra-waf": "",
		"catalyst-infra-state-canary": canaryDoc,
	}}
	return e
}

func (e *estate) at(rel string) string { return filepath.Join(e.root, filepath.FromSlash(rel)) }

func (e *estate) run() ([]string, error) {
	return decommission(context.Background(), e.c, realDeps(e.s), &e.log)
}

// clean is whether the run left nothing in the temporary folder and no
// back end in the owner's module.
func (e *estate) clean(t *testing.T) {
	t.Helper()
	if left, err := os.ReadDir(e.tmp); err != nil || len(left) != 0 {
		t.Errorf("the run left %v in the temporary folder (%v)", left, err)
	}
	if _, err := os.Stat(filepath.Join(e.c.module, tfFile)); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the run wrote into the owner's module: %v", err)
	}
}

func write(t *testing.T, file, body string) {
	t.Helper()
	must(t, os.MkdirAll(filepath.Dir(file), 0o700))
	must(t, os.WriteFile(file, []byte(body), 0o600))
}

const destroyArgs = "destroy -auto-approve -input=false -no-color -var-file=<in>/"

func TestDecommissionDestroysTheUnitsInReverseThenTheBase(t *testing.T) {
	e := newEstate(t)
	e.s.out["huawei"] = "module.net.huaweicloud_vpc.main[\"a\"]: Destroying...\n\x1b[1mDestroy complete! Resources: 2 destroyed.\x1b[0m\n"
	ev, err := e.run()
	if err != nil {
		t.Fatalf("decommission: %v (evidence %q)", err, ev)
	}
	want := []string{
		"list: init -input=false -no-color -backend-config=workspace_key_prefix=tofu-state @terraform.tfstate",
		"list: workspace list",
		"list: workspace select catalyst-infra-nodepool", "list: state pull",
		"list: workspace select catalyst-infra-provisioner-access", "list: state pull",
		"list: workspace select catalyst-infra-state-canary", "list: state pull",
		"list: workspace select catalyst-infra-waf", "list: state pull",
		"list: workspace select sovereign-base", "list: state pull",
		"nodepool: init -input=false -no-color @tofu-state/catalyst-infra-nodepool/terraform.tfstate",
		"nodepool: " + destroyArgs + "nodepool-inputs.json -var-file=<in>/" + secretInputs,
		"provisioner-access: init -input=false -no-color @tofu-state/catalyst-infra-provisioner-access/terraform.tfstate",
		"provisioner-access: " + destroyArgs + "provisioner-access-inputs.json -var-file=<in>/" + secretInputs,
		"huawei: init -input=false -no-color @tofu-state/sovereign-base/terraform.tfstate",
		"huawei: state rm -no-color huaweicloud_obs_bucket.state huaweicloud_obs_bucket_policy.state",
		"huawei: " + destroyArgs + baseInputs + " -var-file=<in>/" + secretInputs,
	}
	if got := strings.Join(e.s.calls, "\n"); got != strings.Join(want, "\n") {
		t.Errorf("OpenTofu ran\n%s\nwant\n%s", got, strings.Join(want, "\n"))
	}
	for _, w := range []string{
		"restored as the transit key tofu-state",
		"the bucket's states: catalyst-infra-nodepool (1 resources), catalyst-infra-provisioner-access (2 resources), catalyst-infra-state-canary (1 resources), catalyst-infra-waf (0 resources), sovereign-base (4 resources)",
		"the canary's state catalyst-infra-state-canary stays: terraform_data.canary makes nothing in a cloud",
		"the state catalyst-infra-nodepool is destroyed: exit 0",
		"the state catalyst-infra-provisioner-access is destroyed: exit 0",
		"the bucket sovereign-state of the state stays: huaweicloud_obs_bucket.state, huaweicloud_obs_bucket_policy.state left out of the state sovereign-base",
		"the state sovereign-base is destroyed: Destroy complete! Resources: 2 destroyed.",
	} {
		if !strings.Contains(strings.Join(ev, "\n"), w) {
			t.Errorf("the evidence %q lacks %q", ev, w)
		}
	}
	if !strings.Contains(e.log.String(), "--- tofu destroy of the state sovereign-base\nmodule.net.huaweicloud_vpc.main[\"a\"]: Destroying...\nDestroy complete!") {
		t.Errorf("the log %q lacks the base's destroy", e.log.String())
	}
	stopped(t, ev)
	e.clean(t)
}

// TestDecommissionRefusesBeforeAnythingStarts: each case leaves the run
// without a call of OpenTofu, an OpenBao or a work folder.
func TestDecommissionRefusesBeforeAnythingStarts(t *testing.T) {
	pack := func(units string, folders ...string) func(*testing.T, *estate) {
		return func(t *testing.T, e *estate) {
			write(t, e.at("providers/huawei/pack.yaml"), "spec:\n  bootstrapUnits: "+units+"\n")
			for _, f := range folders {
				must(t, os.MkdirAll(e.at("providers/huawei/day2/"+f), 0o700))
			}
		}
	}
	file := func(rel, body string) func(*testing.T, *estate) {
		return func(t *testing.T, e *estate) { write(t, e.at(rel), body) }
	}
	for _, tc := range []struct {
		name, want string
		set        func(*testing.T, *estate)
	}{
		{"in a Pod", "this process runs in a Pod", func(t *testing.T, _ *estate) { t.Setenv("KUBERNETES_SERVICE_HOST", "10.0.0.1") }},
		{"no base inputs", "read the base inputs: ", func(t *testing.T, e *estate) { must(t, os.Remove(e.at("inputs/"+baseInputs))) }},
		{"base inputs a list", "/inputs/" + baseInputs + " is not a JSON object of OpenTofu variables", file("inputs/"+baseInputs, `[1]`)},
		{"base inputs null", "/inputs/" + baseInputs + " is not a JSON object of OpenTofu variables", file("inputs/"+baseInputs, `null`)},
		{"no secret inputs", "read the base secret inputs: ", func(t *testing.T, e *estate) { must(t, os.Remove(e.at("inputs/"+secretInputs))) }},
		{"secret inputs not JSON", "/inputs/" + secretInputs + " is not a JSON object of OpenTofu variables", file("inputs/"+secretInputs, `x`)},
		{"no FQDN", "name no sovereign_fqdn", file("inputs/"+baseInputs, `{}`)},
		{"an empty FQDN", "name no sovereign_fqdn", file("inputs/"+baseInputs, `{"sovereign_fqdn":""}`)},
		{"an FQDN that is a number", "name no sovereign_fqdn", file("inputs/"+baseInputs, `{"sovereign_fqdn":1}`)},
		{"another Sovereign", "--confirm-fqdn t1.omani.works is not the Sovereign of the inputs, t2.omani.works", file("inputs/"+baseInputs, `{"sovereign_fqdn":"t2.omani.works"}`)},
		{"a second cloud whose pack does not read", "(group ~r1): the pack.yaml of the module: ", func(t *testing.T, e *estate) {
			twoClouds(emptied)(t, e)
			write(t, e.at("providers/aws/pack.yaml"), "spec: [")
		}},
		{"a second cloud of a provider the release does not know", "the cloud of provider aws (group ~r1): the providers folder of the release holds no provider of that name", func(t *testing.T, e *estate) {
			twoClouds(emptied)(t, e)
			must(t, os.RemoveAll(e.at("providers/aws")))
		}},
		{"the module of the second cloud", "--module is of provider aws and the first cloud of the Sovereign is of provider huawei", func(t *testing.T, e *estate) {
			twoClouds(emptied)(t, e)
			e.c.module = e.at("providers/aws")
		}},
		{"more regions counted than described", "count 2 regions of the Sovereign and describe 1, and regions_total_json names no provider", file("inputs/"+baseInputs, `{"sovereign_fqdn":"t1.omani.works","regions":[{}],"region_count_total":2,"regions_total_json":""}`)},
		{"more regions counted than named", "count 3 regions of the Sovereign and regions_total_json names 2", file("inputs/"+baseInputs, `{"sovereign_fqdn":"t1.omani.works","region_count_total":3,"regions_total_json":"[{\"provider\":\"huawei\"},{\"provider\":\"huawei\"}]"}`)},
		{"a region without a provider", "name no usable provider of the region at position 1", file("inputs/"+baseInputs, `{"sovereign_fqdn":"t1.omani.works","regions_total_json":"[{\"provider\":\"huawei\"},{}]"}`)},
		{"regions that are no list", "a regions_total_json that is no list of regions", file("inputs/"+baseInputs, `{"sovereign_fqdn":"t1.omani.works","regions_total_json":"{"}`)},
		{"regions that are no string", "a regions_total_json that is not a string", file("inputs/"+baseInputs, `{"sovereign_fqdn":"t1.omani.works","regions_total_json":[]}`)},
		{"a count that is no number", "a region_count_total that is not a number", file("inputs/"+baseInputs, `{"sovereign_fqdn":"t1.omani.works","region_count_total":"2"}`)},
		{"own regions that are no list", "regions that are not a list", file("inputs/"+baseInputs, `{"sovereign_fqdn":"t1.omani.works","region_count_total":2,"regions":3}`)},
		{"a pack.yaml that does not read", "read the pack.yaml of the module: ", func(t *testing.T, e *estate) {
			must(t, os.Remove(e.at("providers/huawei/pack.yaml")))
			must(t, os.Mkdir(e.at("providers/huawei/pack.yaml"), 0o700))
		}},
		{"a pack.yaml that is not YAML", "the pack.yaml of the module: ", file("providers/huawei/pack.yaml", "spec: [")},
		{"a unit named in capitals", `bootstrap unit "Nodepool" twice or under a name`, pack("[Nodepool]", "Nodepool")},
		{"a unit named with a trailing dash", `bootstrap unit "nodepool-" twice or under a name`, pack("[nodepool-]", "nodepool-")},
		{"a unit without a name", `bootstrap unit "" twice or under a name`, pack(`[""]`)},
		{"a unit named as the base", `bootstrap unit "sovereign-base" twice or under a name`, pack("[sovereign-base]", "sovereign-base")},
		{"a unit twice", `bootstrap unit "nodepool" twice or under a name`, pack("[nodepool, nodepool]")},
		{"a unit without a folder", "lists the bootstrap unit dns and the module holds no folder day2/dns", pack("[dns]")},
		{"a unit that is a file", "lists the bootstrap unit file and the module holds no folder day2/file", func(t *testing.T, e *estate) {
			pack("[file]")(t, e)
			write(t, e.at("providers/huawei/day2/file"), "x")
		}},
		{"a unit folder that is a link", "lists the bootstrap unit nodepool and the module holds no folder day2/nodepool (a link is none", func(t *testing.T, e *estate) {
			must(t, os.RemoveAll(e.at("providers/huawei/day2/nodepool")))
			must(t, os.Symlink(e.at("providers/huawei/day2/waf"), e.at("providers/huawei/day2/nodepool")))
		}},
		{"no _shared beside the module", "has no folder _shared beside it", func(t *testing.T, e *estate) { must(t, os.RemoveAll(e.at("providers/_shared"))) }},
		{"a _shared that is a file", "has no folder _shared beside it", func(t *testing.T, e *estate) {
			must(t, os.RemoveAll(e.at("providers/_shared")))
			write(t, e.at("providers/_shared"), "x")
		}},
		{"no key backup", "read the key backup: ", func(t *testing.T, e *estate) { must(t, os.Remove(e.c.backup)) }},
		{"an empty key backup", "/tofu-state.backup is empty", func(t *testing.T, e *estate) { must(t, os.WriteFile(e.c.backup, []byte(" \n"), 0o600)) }},
		{"no access key", "read the bucket's access key: ", func(t *testing.T, e *estate) { must(t, os.Remove(filepath.Join(e.c.creds, "access-key"))) }},
		{"an empty secret key", "/secret-key is empty", func(t *testing.T, e *estate) {
			must(t, os.WriteFile(filepath.Join(e.c.creds, "secret-key"), nil, 0o600))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEstate(t)
			tc.set(t, e)
			ev, err := e.run()
			if err == nil || !strings.Contains(err.Error(), tc.want) || ev != nil {
				t.Fatalf("want %q, got %v (evidence %q)", tc.want, err, ev)
			}
			if len(e.s.calls) != 0 {
				t.Errorf("OpenTofu ran %q", e.s.calls)
			}
			e.clean(t)
		})
	}
}

// TestDecommissionRefusesBeforeTheFirstDestroy: each case stops while the
// command reads the bucket, with its OpenBao stopped and its folder gone.
func TestDecommissionRefusesBeforeTheFirstDestroy(t *testing.T) {
	at := "s3://" + bucket + "/tofu-state/catalyst-infra-nodepool/terraform.tfstate"
	one := `{"resources":[{"mode":"managed","type":"t","name":"n","instances":[{}]}]}`
	for _, tc := range []struct {
		name, want string
		set        func(*testing.T, *estate)
	}{
		{"no base", "the bucket sovereign-state holds no state sovereign-base under tofu-state/", func(_ *testing.T, e *estate) { delete(e.s.pulls, baseState) }},
		{"a base that pulls as nothing", "the bucket holds no state at s3://" + bucket + "/tofu-state/sovereign-base/terraform.tfstate: it pulled as nothing", func(_ *testing.T, e *estate) {
			e.s.pulls[baseState] = ""
		}},
		{"a base that pulls as an empty document", "/sovereign-base/terraform.tfstate: it pulled as nothing", func(_ *testing.T, e *estate) { e.s.pulls[baseState] = `{"version":4}` }},
		{"the state of another Sovereign", "the state sovereign-base names the Sovereign t2.omani.works, not --confirm-fqdn t1.omani.works", func(_ *testing.T, e *estate) {
			e.s.pulls[baseState] = strings.ReplaceAll(baseDoc, `"value":"t1.omani.works"`, `"value":"t2.omani.works"`)
		}},
		{"a base with resources and no sovereign_fqdn", "the state sovereign-base has no output sovereign_fqdn, so the bucket is not shown to hold the states of --confirm-fqdn t1.omani.works, and 3 states hold", func(_ *testing.T, e *estate) {
			e.s.pulls[baseState] = strings.ReplaceAll(baseDoc, `"sovereign_fqdn"`, `"name"`)
		}},
		{"a base without resources or sovereign_fqdn beside units", "the state sovereign-base has no output sovereign_fqdn", func(_ *testing.T, e *estate) {
			e.s.pulls[baseState] = `{"version":4,"serial":9,"lineage":"l","resources":[]}`
		}},
		{"a claim's state with resources", "the bucket holds the state catalyst-infra-dns with 1 resources, which is neither", func(_ *testing.T, e *estate) { e.s.pulls["catalyst-infra-dns"] = one }},
		{"a day-2 unit outside the pack with resources", "the bucket holds the state catalyst-infra-waf with 1 resources", func(_ *testing.T, e *estate) { e.s.pulls["catalyst-infra-waf"] = one }},
		{"a claim's state that holds what the canary holds", "the bucket holds the state catalyst-infra-dns with 1 resources, which is neither", func(_ *testing.T, e *estate) {
			e.s.pulls["catalyst-infra-dns"] = canaryDoc
		}},
		{"a canary state with a cloud resource", "the canary's state catalyst-infra-state-canary holds huaweicloud_obs_bucket.c, which is not a terraform_data", func(_ *testing.T, e *estate) {
			e.s.pulls[canaryState] = strings.Replace(canaryDoc, `"resources":[`, `"resources":[{"mode":"managed","type":"huaweicloud_obs_bucket","name":"c","instances":[{"attributes":{"bucket":"b"}}]},`, 1)
		}},
		{"a canary state with a type that only begins with terraform_data", "the canary's state catalyst-infra-state-canary holds terraform_data_x.canary, which is not a terraform_data", func(_ *testing.T, e *estate) {
			e.s.pulls[canaryState] = strings.Replace(canaryDoc, `"type":"terraform_data"`, `"type":"terraform_data_x"`, 1)
		}},
		{"a canary state with a terraform_data in a module", "the canary's state catalyst-infra-state-canary holds module.m.terraform_data.canary, which is not", func(_ *testing.T, e *estate) {
			e.s.pulls[canaryState] = strings.Replace(canaryDoc, `"mode":"managed"`, `"module":"module.m","mode":"managed"`, 1)
		}},
		{"a unit without inputs", "read the inputs of the unit nodepool: ", func(t *testing.T, e *estate) { must(t, os.Remove(e.at("inputs/nodepool-inputs.json"))) }},
		{"a unit whose inputs are a list", "/inputs/provisioner-access-inputs.json is not a JSON object of OpenTofu variables", func(t *testing.T, e *estate) {
			write(t, e.at("inputs/provisioner-access-inputs.json"), "[]")
		}},
		{"a state that is not JSON", "the state at " + at + ": it did not open to a state document", func(_ *testing.T, e *estate) { e.s.pulls["catalyst-infra-nodepool"] = "garbage" }},
		{"the list's init fails", "tofu init -input=false: exit 1: Error: no such bucket", func(_ *testing.T, e *estate) {
			e.s.fail["list: init"] = result{code: 1, stderr: "Error: no such bucket\n"}
		}},
		{"OpenTofu does not run", "tofu init -input=false: no tofu", func(_ *testing.T, e *estate) { e.s.fail["list: init"] = result{err: errors.New("no tofu")} }},
		{"the workspace list fails", "tofu workspace list: exit 1", func(_ *testing.T, e *estate) { e.s.fail["list: workspace list"] = result{code: 1} }},
		{"a select fails", "tofu workspace select: exit 1", func(_ *testing.T, e *estate) { e.s.fail["list: workspace select sovereign-base"] = result{code: 1} }},
		{"a state that does not decrypt", "the key backup does not open the state at " + at + ": tofu state pull: exit 1", func(_ *testing.T, e *estate) {
			e.s.fail["list: state pull"] = result{code: 1, stderr: "Error: decryption failed for all provided methods:\n"}
		}},
		{"a second cloud with no state of its destroy", "the cloud of provider aws (group ~r1) is not proven destroyed: the bucket holds no state sovereign-base-r1, and read the state its destroy left: ", twoClouds("")},
		{"a second cloud that still holds a resource", "/inputs/sovereign-base-r1.tfstate still holds 1 resources; its state and variables are the files <deployment id>~r1/ of the custody bundle secret/catalyst/tofu-phase0-archive", twoClouds(poolState2)},
		{"a second cloud whose file is no state", "sovereign-base-r1.tfstate is no state: it has no lineage", twoClouds(`{"version":4}`)},
		{"a second cloud whose file is not JSON", "sovereign-base-r1.tfstate: it did not open to a state document", twoClouds("x")},
		{"a unit of the second cloud not proven", "sovereign-base-r1-access.tfstate: no such file", func(t *testing.T, e *estate) {
			twoClouds(emptied)(t, e)
			write(t, e.at("providers/aws/pack.yaml"), "spec:\n  bootstrapUnits: [access]\n")
			must(t, os.MkdirAll(e.at("providers/aws/day2/access"), 0o700))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEstate(t)
			tc.set(t, e)
			ev, err := e.run()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want %q, got %v (evidence %q)", tc.want, err, ev)
			}
			for _, c := range e.s.calls {
				if !strings.HasPrefix(c, "list: ") {
					t.Errorf("OpenTofu ran %q before the refusal", c)
				}
			}
			stopped(t, ev)
			e.clean(t)
		})
	}
}

const (
	// emptied is a state after a complete destroy, and poolState2 one with a
	// resource left.
	emptied    = `{"version":4,"serial":7,"lineage":"l2","resources":[]}`
	poolState2 = `{"version":4,"serial":6,"lineage":"l2","resources":[{"mode":"managed","type":"aws_instance","name":"n","instances":[{}]}]}`
	twoInputs  = `{"sovereign_fqdn":"` + ownerFQDN + `","regions":[{}],"region_count_total":2,"regions_total_json":"[{\"provider\":\"huawei\"},{\"provider\":\"aws\"}]"}`
)

// twoClouds makes the estate one on two clouds, with left as the state the
// destroy of the second one left ("" is none).
func twoClouds(left string) func(*testing.T, *estate) {
	return func(t *testing.T, e *estate) {
		write(t, e.at("inputs/"+baseInputs), twoInputs)
		write(t, e.at("providers/aws/main.tf"), "# the second cloud's base\n")
		if left != "" {
			write(t, e.at("inputs/sovereign-base-r1.tfstate"), left)
		}
	}
}

// TestDecommissionGoesOnOnceEveryCloudIsProvenDestroyed: the refusal of a
// Sovereign on two clouds ends with the state the second one's destroy left,
// and a Sovereign of two regions on one cloud needs none.
func TestDecommissionGoesOnOnceEveryCloudIsProvenDestroyed(t *testing.T) {
	for name, set := range map[string]func(*testing.T, *estate){
		"two clouds": twoClouds(emptied),
		"one cloud, two regions": func(t *testing.T, e *estate) {
			write(t, e.at("inputs/"+baseInputs), `{"sovereign_fqdn":"`+ownerFQDN+`","regions":[{},{}],"region_count_total":0,"regions_total_json":""}`)
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEstate(t)
			set(t, e)
			ev, err := e.run()
			if err != nil {
				t.Fatalf("decommission: %v (evidence %q)", err, ev)
			}
			if got := strings.Join(destroyed(e.s.calls), " "); got != "nodepool provisioner-access huawei" {
				t.Errorf("destroyed in %q", got)
			}
			if told := strings.Contains(strings.Join(ev, "\n"), "of the cloud of provider aws (group ~r1) nothing is left in sovereign-base-r1"); told != (name == "two clouds") {
				t.Errorf("the evidence %q", ev)
			}
			stopped(t, ev)
		})
	}
}

// TestDecommissionCheckDestroysNothing: the check reads the bucket with the
// key backup, refuses what decommission refuses, and runs no destroy.
func TestDecommissionCheckDestroysNothing(t *testing.T) {
	e := newEstate(t)
	twoClouds(emptied)(t, e)
	e.c.check = true
	ev, err := e.run()
	if err != nil {
		t.Fatalf("decommission-check: %v (evidence %q)", err, ev)
	}
	for _, c := range e.s.calls {
		if !strings.HasPrefix(c, "list: ") {
			t.Errorf("OpenTofu ran %q", c)
		}
	}
	if !strings.Contains(strings.Join(ev, "\n"), "nothing is destroyed: decommission would destroy catalyst-infra-nodepool, catalyst-infra-provisioner-access, sovereign-base") {
		t.Errorf("the evidence %q", ev)
	}
	stopped(t, ev)
	e.clean(t)
	must(t, os.Remove(e.at("inputs/sovereign-base-r1.tfstate")))
	if _, err := e.run(); err == nil || !strings.Contains(err.Error(), "is not proven destroyed") {
		t.Errorf("the check of a second cloud nobody destroyed: %v", err)
	}
}

// destroyed is the folders OpenTofu destroyed in, in order.
func destroyed(calls []string) []string {
	var dirs []string
	for _, c := range calls {
		if dir, args, _ := strings.Cut(c, ": "); strings.HasPrefix(args, "destroy ") {
			dirs = append(dirs, dir)
		}
	}
	return dirs
}

func TestDecommissionOrdersTheDestroy(t *testing.T) {
	for _, tc := range []struct {
		name string
		set  func(*testing.T, *estate)
		want []string
		rm   bool
	}{
		{"the pack in its order", func(*testing.T, *estate) {}, []string{"nodepool", "provisioner-access", "huawei"}, true},
		{"the pack reversed", func(t *testing.T, e *estate) {
			write(t, e.at("providers/huawei/pack.yaml"), "spec:\n  bootstrapUnits: [nodepool, provisioner-access]\n")
		}, []string{"provisioner-access", "nodepool", "huawei"}, true},
		{"an empty unit needs no inputs", func(t *testing.T, e *estate) {
			e.s.pulls["catalyst-infra-nodepool"] = `{"version":4,"resources":[]}`
			must(t, os.Remove(e.at("inputs/nodepool-inputs.json")))
		}, []string{"provisioner-access", "huawei"}, true},
		{"a base without resources beside units", func(_ *testing.T, e *estate) {
			e.s.pulls[baseState] = `{"version":4,"serial":9,"lineage":"l","resources":[],"outputs":{"sovereign_fqdn":{"value":"t1.omani.works"}}}`
		}, []string{"nodepool", "provisioner-access"}, false},
		{"a base without the state's bucket", func(_ *testing.T, e *estate) {
			e.s.pulls[baseState] = strings.ReplaceAll(baseDoc, `"bucket":"sovereign-state"`, `"bucket":"another"`)
		}, []string{"nodepool", "provisioner-access", "huawei"}, false},
		{"a unit on the state's bucket", func(_ *testing.T, e *estate) {
			e.s.pulls[baseState] = strings.ReplaceAll(baseDoc, `"bucket":"sovereign-state"`, `"bucket":"another"`)
			e.s.pulls["catalyst-infra-nodepool"] = baseDoc
		}, []string{"nodepool", "provisioner-access", "huawei"}, true},
		{"a module without a pack", func(t *testing.T, e *estate) {
			must(t, os.Remove(e.at("providers/huawei/pack.yaml")))
			delete(e.s.pulls, "catalyst-infra-nodepool")
			delete(e.s.pulls, "catalyst-infra-provisioner-access")
		}, []string{"huawei"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEstate(t)
			tc.set(t, e)
			ev, err := e.run()
			if err != nil {
				t.Fatalf("decommission: %v (evidence %q)", err, ev)
			}
			if got := destroyed(e.s.calls); strings.Join(got, " ") != strings.Join(tc.want, " ") {
				t.Errorf("destroyed in %q, want %q", got, tc.want)
			}
			if rm := strings.Contains(strings.Join(e.s.calls, "\n"), "state rm"); rm != tc.rm {
				t.Errorf("state rm ran: %t, want %t (%q)", rm, tc.rm, e.s.calls)
			}
			stopped(t, ev)
			e.clean(t)
		})
	}
}

func TestDecommissionFindsNothingLeft(t *testing.T) {
	e := newEstate(t)
	e.s.pulls = map[string]string{baseState: `{"version":4,"resources":[{"mode":"data","type":"d","name":"n","instances":[{}]}]}`, "catalyst-infra-nodepool": "", canaryState: canaryDoc}
	ev, err := e.run()
	if err != nil {
		t.Fatalf("decommission: %v (evidence %q)", err, ev)
	}
	if got := strings.Join(ev, "\n"); !strings.Contains(got, "the bucket's states: catalyst-infra-nodepool (0 resources), catalyst-infra-state-canary (1 resources), sovereign-base (0 resources)\n"+
		"the canary's state catalyst-infra-state-canary stays: terraform_data.canary makes nothing in a cloud\nno state holds a resource to destroy: nothing is left to destroy") {
		t.Errorf("the evidence %q", ev)
	}
	for _, c := range e.s.calls {
		if !strings.HasPrefix(c, "list: ") {
			t.Errorf("OpenTofu ran %q", c)
		}
	}
	stopped(t, ev)
	e.clean(t)
}

// TestDecommissionStopsAtTheFirstFailure: nothing runs after a failed call,
// and the log holds what a failed destroy printed.
func TestDecommissionStopsAtTheFirstFailure(t *testing.T) {
	for _, tc := range []struct {
		name, at, want string
		r              result
	}{
		{"a unit's destroy", "nodepool: destroy", "tofu destroy of the state catalyst-infra-nodepool: exit 1: Error: deleting the node pool", result{code: 1, stderr: "\x1b[31m╷\n│ Error: deleting the node pool\n╵\n"}},
		{"a destroy that does not run", "provisioner-access: destroy", "tofu destroy of the state catalyst-infra-provisioner-access: killed", result{err: errors.New("killed")}},
		{"a unit's init", "provisioner-access: init", "tofu init -input=false: exit 1", result{code: 1}},
		{"the base's state rm", "huawei: state rm", "tofu state rm: exit 1", result{code: 1}},
		{"the base's destroy", "huawei: destroy", "tofu destroy of the state sovereign-base: exit 2", result{code: 2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEstate(t)
			e.s.fail[tc.at] = tc.r
			ev, err := e.run()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want %q, got %v (evidence %q)", tc.want, err, ev)
			}
			if last := e.s.calls[len(e.s.calls)-1]; !strings.HasPrefix(last, tc.at) {
				t.Errorf("OpenTofu ran %q after the failure", last)
			}
			if tc.r.stderr != "" && !strings.Contains(e.log.String(), "--- tofu destroy of the state catalyst-infra-nodepool\nError: deleting the node pool\n") {
				t.Errorf("the log %q lacks the failed destroy", e.log.String())
			}
			if tc.at == "huawei: destroy" && !strings.Contains(strings.Join(ev, "\n"), "the bucket sovereign-state of the state stays") {
				t.Errorf("the evidence %q lacks the state rm before the failed destroy", ev)
			}
			stopped(t, ev)
			e.clean(t)
		})
	}
}

func TestCopyTreeLeavesOutStatesAndToolFolders(t *testing.T) {
	src, dst := t.TempDir(), filepath.Join(t.TempDir(), "tree")
	for _, p := range []string{"m/main.tf", "m/day2/u/main.tf", "_shared/s.tf", "m/.terraform/x", ".git/HEAD", "m/terraform.tfstate", "m/terraform.tfstate.backup"} {
		write(t, filepath.Join(src, p), "x")
	}
	must(t, os.Symlink(filepath.Join(src, "m/main.tf"), filepath.Join(src, "m/link.tf")))
	must(t, copyTree(src, dst))
	var got []string
	must(t, filepath.WalkDir(dst, func(p string, e fs.DirEntry, err error) error {
		if err == nil && !e.IsDir() {
			rel, _ := filepath.Rel(dst, p)
			got = append(got, filepath.ToSlash(rel))
		}
		return err
	}))
	if strings.Join(got, " ") != "_shared/s.tf m/day2/u/main.tf m/main.tf" {
		t.Errorf("copied %q", got)
	}
}

func TestIndexOfAnInstance(t *testing.T) {
	for key, want := range map[string]string{"": "", "null": "", " null ": "", "0": "[0]", "12": "[12]", `"a"`: `["a"]`, `""`: `[""]`, `"a\"b"`: `["a\"b"]`} {
		if got := index(json.RawMessage(key)); got != want {
			t.Errorf("index(%s) = %s, want %s", key, got, want)
		}
	}
}

func TestDecommissionMainNeedsEveryInput(t *testing.T) {
	full := []string{"--key-backup", "b", "--bucket", "s", "--endpoint", "e", "--bucket-credentials", "c", "--module", "m", "--inputs", "i", "--confirm-fqdn", "f"}
	for i := 0; i < len(full); i += 2 {
		args := append(append([]string{}, full[:i]...), full[i+2:]...)
		if _, err := DecommissionMain(context.Background(), args, io.Discard); err == nil || !strings.HasPrefix(err.Error(), full[i]+" is required; "+decommissionUsage) {
			t.Errorf("without %s: %v", full[i], err)
		}
	}
	for _, f := range []string{"--region", "--bao", "--tofu"} {
		if _, err := DecommissionMain(context.Background(), append(full, f, ""), io.Discard); err == nil || !strings.HasPrefix(err.Error(), f+" is required") {
			t.Errorf("an empty %s: %v", f, err)
		}
	}
	if _, err := DecommissionMain(context.Background(), full, io.Discard); err == nil || strings.Contains(err.Error(), "is required") {
		t.Errorf("without the optional --tofu-cli-config: %v", err)
	}
	for _, extra := range [][]string{{"extra"}, {"--state-key", "k"}, {"--expect-resources", "1"}} {
		if _, err := DecommissionMain(context.Background(), append(full, extra...), io.Discard); err == nil || err.Error() != decommissionUsage {
			t.Errorf("with %q: %v", extra, err)
		}
	}
}

// callerEstate is the caller's folder of callerFolder with the module of a
// provider without a pack, the folder _shared beside it, and the base
// var-files.
func callerEstate(t *testing.T) string {
	t.Helper()
	caller := callerFolder(t)
	write(t, filepath.Join(caller, "providers", "local", "main.tf"), "# the base\n")
	write(t, filepath.Join(caller, "providers", "_shared", "shared.tf"), "# beside the module\n")
	write(t, filepath.Join(caller, "inputs", baseInputs), `{"sovereign_fqdn":"`+ownerFQDN+`"}`)
	write(t, filepath.Join(caller, "inputs", secretInputs), `{}`)
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	return caller
}

// TestDecommissionMainRunsFromTheCallersFolder runs DecommissionMain with
// relative paths and without --tofu-cli-config: OpenBao starts from bin/bao
// and opens the backup, and the test binary as OpenTofu, found on PATH,
// fails the init of the list, as it knows no folder without main.tf.
func TestDecommissionMainRunsFromTheCallersFolder(t *testing.T) {
	callerEstate(t)
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	ev, err := DecommissionMain(context.Background(), []string{"--key-backup", "tofu-state.backup", "--bucket", bucket, "--endpoint", "http://127.0.0.1:1",
		"--bucket-credentials", "creds", "--module", "providers/local", "--inputs", "inputs", "--confirm-fqdn", ownerFQDN, "--bao", "bin/bao", "--tofu", "drill-tofu"}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "tofu init -input=false: exit 2") {
		t.Fatalf("want the init of the test binary's exit 2, got %v (evidence %q)", err, ev)
	}
	if !strings.Contains(strings.Join(ev, "\n"), "restored as the transit key tofu-state") {
		t.Errorf("the evidence %q lacks the restored key", ev)
	}
	stopped(t, ev)
	if left, err := os.ReadDir(tmp); err != nil || len(left) != 0 {
		t.Errorf("the run left %v (%v)", left, err)
	}
}

// TestDecommissionMainRefusesAPathThatIsNotThere gives, for each path flag,
// a path that is not there: the command names the flag and the path of the
// caller's folder, and makes no work folder and starts nothing.
func TestDecommissionMainRefusesAPathThatIsNotThere(t *testing.T) {
	caller := callerEstate(t)
	good := map[string]string{"key-backup": "tofu-state.backup", "bucket-credentials": "creds", "tofu-cli-config": "mirror.tfrc", "bao": "bin/bao",
		"tofu": "drill-tofu", "module": "providers/local", "inputs": "inputs"}
	tested := 0
	for _, f := range decomFlags(&decom{}) {
		if f.names == text {
			continue
		}
		if _, ok := good[f.name]; !ok {
			t.Fatalf("--%s names a path, and the test gives it no value", f.name)
		}
		tested++
		missing := "missing"
		if f.names == program {
			missing = "./missing"
		}
		args := []string{"--bucket", bucket, "--endpoint", "http://127.0.0.1:1", "--confirm-fqdn", ownerFQDN}
		for name, v := range good {
			if name == f.name {
				v = missing
			}
			args = append(args, "--"+name, v)
		}
		tmp := t.TempDir()
		t.Setenv("TMPDIR", tmp)
		ev, err := DecommissionMain(context.Background(), args, io.Discard)
		want := "--" + f.name + ": stat " + filepath.Join(caller, "missing") + ": "
		if err == nil || !strings.HasPrefix(err.Error(), want) || ev != nil {
			t.Errorf("a missing --%s: want %q, got %v (evidence %q)", f.name, want, err, ev)
		}
		if made, err := os.ReadDir(tmp); err != nil || len(made) != 0 {
			t.Errorf("a missing --%s made %v (%v)", f.name, made, err)
		}
	}
	if tested != len(good) {
		t.Errorf("the table names %d path flags, want %d", tested, len(good))
	}
}

// signalHelper is the base name of the CLI configuration that makes the
// test binary, run as OpenTofu, the helper that records its signal.
const signalHelper = "signal-helper"

// TestExecRunnerInterruptsOpenTofuWhenTheRunStops runs the test binary as
// OpenTofu, which records the signal it receives, and stops the run once it
// listens: OpenTofu receives one interrupt, leads its own process group, and
// is killed only after stopGrace.
func TestExecRunnerInterruptsOpenTofuWhenTheRunStops(t *testing.T) {
	dir := t.TempDir()
	ready := filepath.Join(dir, "ready")
	must(t, syscall.Mkfifo(ready, 0o600))
	r := execRunner{bin: self(t), cliConfig: filepath.Join(dir, signalHelper)}
	if c := r.command(context.Background(), dir); c.WaitDelay != stopGrace || stopGrace < time.Minute {
		t.Fatalf("OpenTofu is killed %v after the interrupt, want stopGrace %v, at least a minute", c.WaitDelay, stopGrace)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, _, _, err := r.run(ctx, dir, "-test.run=^TestExecRunnerHelperRecordsItsSignal$")
		done <- err
	}()
	listens := make(chan error, 1)
	go func() {
		f, err := os.Open(ready) // #nosec G304 -- the test's own FIFO; the open waits for the helper to open it to write
		if err == nil {
			_, err = io.Copy(io.Discard, f)
			err = errors.Join(err, f.Close())
		}
		listens <- err
	}()
	select {
	case err := <-listens:
		must(t, err)
	case err := <-done:
		f, oerr := os.OpenFile(ready, os.O_RDWR, 0) // #nosec G304 -- the test's own FIFO, opened to end the wait of the reader
		if oerr == nil {
			t.Log(f.Close())
		}
		t.Fatalf("OpenTofu ended before it listened: %v", err)
	}
	cancel()
	if err := <-done; err == nil || !strings.Contains(err.Error(), "did not run") {
		t.Errorf("a run that stops: %v, want an error", err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "signal")) // #nosec G304 -- the test's own folder
	if err != nil || string(got) != "interrupt, own group true" {
		t.Errorf("OpenTofu received %q (%v), want an interrupt in its own process group", got, err)
	}
}

// TestExecRunnerHelperRecordsItsSignal is the OpenTofu of
// TestExecRunnerInterruptsOpenTofuWhenTheRunStops, and is skipped in any
// other run: it opens the FIFO ready once it listens for signals, and writes
// the first signal it receives, and whether it leads its own process group,
// to the file signal beside it.
func TestExecRunnerHelperRecordsItsSignal(t *testing.T) {
	cfg := os.Getenv("TF_CLI_CONFIG_FILE")
	if filepath.Base(cfg) != signalHelper {
		t.Skip("the OpenTofu of TestExecRunnerInterruptsOpenTofuWhenTheRunStops")
	}
	dir := filepath.Dir(cfg)
	got := make(chan os.Signal, 1)
	signal.Notify(got, os.Interrupt, syscall.SIGTERM)
	f, err := os.OpenFile(filepath.Join(dir, "ready"), os.O_WRONLY, 0) // #nosec G304 -- the FIFO of the test that runs this one
	must(t, err)
	must(t, f.Close())
	s := <-got
	must(t, os.WriteFile(filepath.Join(dir, "signal"), fmt.Appendf(nil, "%s, own group %t", s, syscall.Getpgrp() == os.Getpid()), 0o600))
}
