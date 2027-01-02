package provisioner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/cloudprofile"
)

// CLD-176: the bootstrap units of a pack, read from pack.yaml
// spec.bootstrapUnits, applied right after the bootstrap module, each in its
// own folder tofu-state/<unit> with its own state, destroyed before it in
// reverse order.

// unitTofu puts on PATH a tofu that logs "<where> <args>" to the returned
// file, where is "base" in a deployment's folder and the unit's name in
// tofu-state/<unit>. An apply writes a state first, as tofu does even when
// the apply then fails: $UNIT_TOFU_STATE in the deployment's folder, an
// empty one in a unit's. It fails "<where> <verb>" = $UNIT_TOFU_FAIL.
func unitTofu(t *testing.T) string {
	dir := t.TempDir()
	log := filepath.Join(dir, "tofu.log")
	writeScript(t, filepath.Join(dir, "tofu"), `#!/bin/sh
here=$(pwd -P)
where=base
[ "$(basename "$(dirname "$here")")" = tofu-state ] && where=$(basename "$here")
echo "$where $*" >> '`+log+`'
if [ "$1" = apply ] && [ "$where" = base ]; then
  [ -n "$UNIT_TOFU_STATE" ] && printf '%s' "$UNIT_TOFU_STATE" > terraform.tfstate
elif [ "$1" = apply ]; then
  echo '{"outputs":{}}' > terraform.tfstate
fi
[ "$where $1" = "$UNIT_TOFU_FAIL" ] && { echo "Error: refused" >&2; exit 1; }
[ "$1" = output ] && echo '{}'
exit 0
`)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("UNIT_TOFU_FAIL", "")
	t.Setenv("UNIT_TOFU_STATE", "")
	return log
}

// tofuLog returns the lines the stand-in tofu logged; none when it never ran.
func tofuLog(t *testing.T, log string) []string {
	raw, err := os.ReadFile(filepath.Clean(log))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
}

// unitPackModule writes a pack module named local: the files of the
// repository's local module, its pack.yaml with spec.bootstrapUnits = units
// (none when units is nil) and day2/<name>/main.tf = body for each of mods.
func unitPackModule(t *testing.T, units []string, mods map[string]string) string {
	module := filepath.Join(t.TempDir(), "local")
	err := os.MkdirAll(module, 0o700)
	if err == nil {
		err = stageTree(filepath.Join(ProvidersDir, "local"), module)
	}
	pack, rerr := os.ReadFile(filepath.Join(ProvidersDir, "local", cloudprofile.PackFile))
	if err = errors.Join(err, rerr); err != nil {
		t.Fatal(err)
	}
	if units != nil {
		pack = append(pack, []byte("  bootstrapUnits: ["+strings.Join(units, ", ")+"]\n")...)
	}
	writeFile(t, filepath.Join(module, cloudprofile.PackFile), string(pack))
	for name, body := range mods {
		writeFile(t, filepath.Join(module, unitModulesDir, name, "main.tf"), body)
	}
	return module
}

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// canonicalJSON re-encodes a JSON document with sorted keys and no spaces;
// "" stands for no document.
func canonicalJSON(t *testing.T, doc []byte) string {
	if len(doc) == 0 {
		return ""
	}
	var v any
	if err := json.Unmarshal(doc, &v); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, doc)
	}
	out, _ := json.Marshal(v)
	return string(out)
}

// The reader of spec.bootstrapUnits: the listed order, and every wrong
// declaration refused with the pack file named.
func TestBootstrapUnits_ThePackDeclaration(t *testing.T) {
	for _, tc := range []struct {
		name, units string // the spec.bootstrapUnits line; "-": no pack.yaml, "!": not YAML
		dirs, files []string
		want        string // the units, or the error with the module as <m>
	}{
		{name: "no pack declaration", units: "-", dirs: []string{"a-unit"}, want: "[]"},
		{name: "no unit listed", dirs: []string{"a-unit"}, want: "[]"},
		{name: "the listed order", units: "[b-unit, a-unit]", dirs: []string{"a-unit", "b-unit"}, want: "[b-unit a-unit]"},
		{name: "not a unit name", units: "[a-unit, A_unit]", dirs: []string{"a-unit", "A_unit"}, want: `pack declaration <m>/pack.yaml: bootstrap unit "A_unit" is not a unit name (lower-case letters, digits and hyphens)`},
		{name: "a name listed twice", units: "[a-unit, b-unit, a-unit]", dirs: []string{"a-unit", "b-unit"}, want: `pack declaration <m>/pack.yaml: bootstrap unit "a-unit" is listed twice`},
		{name: "no module", units: "[a-unit, b-unit]", dirs: []string{"a-unit"}, want: `pack declaration <m>/pack.yaml: bootstrap unit "b-unit" has no module day2/b-unit`},
		{name: "a file, not a module", units: "[a-unit]", files: []string{"a-unit"}, want: `pack declaration <m>/pack.yaml: bootstrap unit "a-unit" has no module day2/a-unit`},
		{name: "not YAML", units: "!", want: "parse pack declaration <m>/pack.yaml: "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			module := filepath.Join(t.TempDir(), "pack")
			switch tc.units {
			case "-":
			case "!":
				writeFile(t, filepath.Join(module, cloudprofile.PackFile), "spec: [unclosed\n")
			default:
				body := "kind: ProviderPack\nspec:\n  module: infra/providers/x\n"
				if tc.units != "" {
					body += "  bootstrapUnits: " + tc.units + "\n"
				}
				writeFile(t, filepath.Join(module, cloudprofile.PackFile), body)
			}
			for _, d := range tc.dirs {
				writeFile(t, filepath.Join(module, unitModulesDir, d, "main.tf"), "")
			}
			for _, f := range tc.files {
				writeFile(t, filepath.Join(module, unitModulesDir, f), "")
			}
			units, err := bootstrapUnits(module)
			got := fmt.Sprint(units)
			if err != nil {
				got = strings.ReplaceAll(err.Error(), module, "<m>")
			}
			// A YAML error ends with the parser's own words: the row names
			// the start of the error.
			parserWords := tc.units == "!" && err != nil && strings.HasPrefix(got, tc.want)
			if got != tc.want && !parserWords {
				t.Errorf("got %q, want %q", got, tc.want)
			}
			if err != nil && units != nil {
				t.Errorf("a refused declaration returned the units %v", units)
			}
		})
	}
	// The packs of the repository: Huawei applies provisioner-access; the
	// second provider keeps the rule in its bootstrap module, the local pack
	// and the given server have no provisioner rule.
	for pack, want := range map[string]string{"huawei": "[provisioner-access]", "hetzner": "[]", "local": "[]", "given-server": "[]"} {
		if units, err := bootstrapUnits(filepath.Join(ProvidersDir, pack)); err != nil || fmt.Sprint(units) != want {
			t.Errorf("pack %s: units %v, error %v; want %s", pack, units, err, want)
		}
	}
}

// unitBody declares a variable of each source: a fact, the deployment's
// variables file, both (the fact wins), a credential, a default left out, a
// default overridden by the file.
const unitBody = `
variable "from_fact" { type = string }
variable "from_base" { type = list(string) }
variable "fact_over_base" { type = string }
variable "secret" { type = string }
variable "with_default" {
  type    = string
  default = "d"
}
variable "default_given" {
  type    = number
  default = 1
}
`

const (
	unitState = `{"version":4,"outputs":{"day2_facts":{"value":{"from_fact":"f","fact_over_base":"fact","fact_only":"x"},"type":["map","string"]}}}`
	unitBase  = `{"from_base":["b"],"fact_over_base":"base","secret":"renewed","default_given":7,"base_only":"o"}`
	// unitVars is what a unit of unitBody gets from unitState and unitBase.
	unitVars = `{"default_given":7,"fact_over_base":"fact","from_base":["b"],"from_fact":"f","secret":"renewed"}`
)

// Apply and destroy of the bootstrap units by the engine: the order, the
// folder and its state, the variables of each unit, and each failure.
func TestBootstrapUnits_ApplyAndDestroy(t *testing.T) {
	apply := func(u string) []string {
		return []string{u + " init -input=false -no-color", u + " plan -input=false -no-color -out=tfplan", u + " apply -input=false -no-color -auto-approve tfplan"}
	}
	destroy := func(u string) []string {
		return []string{u + " init -input=false -no-color", u + " destroy -input=false -no-color -auto-approve"}
	}
	join := func(parts ...[]string) []string {
		var out []string
		for _, p := range parts {
			out = append(out, p...)
		}
		return out
	}
	missing := unitBody + "variable \"nowhere\" {}\nvariable \"elsewhere\" { type = string }\n"
	for _, tc := range []struct {
		name      string
		destroy   bool
		units     []string
		mods      map[string]string // unit name to its body; unitBody when absent
		state     string            // the bootstrap state; "-": none
		base      string            // the deployment's variables file; "-": none
		kept      map[string]string // destroy: the units with a state, to their kept variables file
		fail      string
		wantLog   []string
		wantVars  map[string]string // unit to its variables file; "": none written
		wantErr   string            // a prefix of the error; "": none
		wantEvent string
	}{
		{name: "apply: the units in the listed order", units: []string{"b-unit", "a-unit"}, wantLog: join(apply("b-unit"), apply("a-unit")),
			wantVars:  map[string]string{"b-unit": unitVars, "a-unit": unitVars},
			wantEvent: "tofu-apply: Applying bootstrap unit b-unit, with its own state tofu-state/b-unit/terraform.tfstate"},
		{name: "apply: no unit", wantLog: nil},
		{name: "apply: a variable no source holds stops before the unit's first command", units: []string{"b-unit", "c-unit"},
			mods: map[string]string{"c-unit": missing}, wantLog: apply("b-unit"), wantVars: map[string]string{"b-unit": unitVars, "c-unit": ""},
			wantErr: "bootstrap unit c-unit: no value for the variable(s) elsewhere, nowhere: neither a fact of the bootstrap module (output day2_facts) nor a value of the deployment's variables file"},
		{name: "apply: no bootstrap state, no fact", units: []string{"a-unit"}, state: "-", wantVars: map[string]string{"a-unit": ""},
			wantErr: "bootstrap unit a-unit: no value for the variable(s) from_fact: "},
		{name: "apply: the facts are not strings", units: []string{"a-unit"}, state: `{"outputs":{"day2_facts":{"value":{"from_fact":1}}}}`,
			wantErr: "the bootstrap output day2_facts is not a map of strings: "},
		{name: "apply: a bootstrap state that is not JSON", units: []string{"a-unit"}, state: "{", wantErr: "parse the bootstrap state: "},
		{name: "apply: no deployment variables file", units: []string{"a-unit"}, base: "-", wantVars: map[string]string{"a-unit": ""},
			wantErr: "bootstrap unit a-unit: no value for the variable(s) from_base, secret: "},
		{name: "apply: a failed plan stops the units", units: []string{"b-unit", "a-unit"}, fail: "b-unit plan",
			wantLog: apply("b-unit")[:2], wantErr: "bootstrap unit b-unit: tofu plan: "},
		{name: "apply: a failed apply stops the units", units: []string{"b-unit", "a-unit"}, fail: "b-unit apply",
			wantLog: apply("b-unit"), wantErr: "bootstrap unit b-unit: tofu apply: "},
		{name: "apply: a failed init names the unit", units: []string{"a-unit"}, fail: "a-unit init",
			wantLog: apply("a-unit")[:1], wantErr: "bootstrap unit a-unit: tofu init: "},
		{name: "destroy: reverse order, the renewed credential of the deployment wins over the kept one", destroy: true, units: []string{"b-unit", "a-unit"},
			kept:    map[string]string{"a-unit": `{"secret":"old","from_base":["old"]}`, "b-unit": `{"secret":"old"}`},
			wantLog: join(destroy("a-unit"), destroy("b-unit")), wantVars: map[string]string{"b-unit": unitVars, "a-unit": unitVars},
			wantEvent: "tofu-destroy: Destroying bootstrap unit a-unit"},
		{name: "destroy: the kept file gives what the deployment's file lacks", destroy: true, units: []string{"a-unit"},
			base: `{"fact_over_base":"base","default_given":7}`, kept: map[string]string{"a-unit": `{"secret":"old","from_base":["old"],"fact_over_base":"kept"}`},
			wantLog:  destroy("a-unit"),
			wantVars: map[string]string{"a-unit": `{"default_given":7,"fact_over_base":"fact","from_base":["old"],"from_fact":"f","secret":"old"}`}},
		{name: "destroy: a unit without state is skipped", destroy: true, units: []string{"b-unit", "a-unit"}, kept: map[string]string{"b-unit": `{}`},
			wantLog: destroy("b-unit"), wantVars: map[string]string{"b-unit": unitVars, "a-unit": ""},
			wantEvent: "tofu-destroy: bootstrap unit a-unit has no state — nothing to destroy"},
		{name: "destroy: no unit", destroy: true, wantLog: nil},
		{name: "destroy: a failed destroy stops the units", destroy: true, units: []string{"b-unit", "a-unit"}, fail: "a-unit destroy",
			kept: map[string]string{"a-unit": `{}`, "b-unit": `{}`}, wantLog: destroy("a-unit"), wantErr: "bootstrap unit a-unit: tofu destroy: "},
		{name: "destroy: a variable no source holds stops before the unit's first command", destroy: true, units: []string{"c-unit"},
			mods: map[string]string{"c-unit": missing}, kept: map[string]string{"c-unit": `{"nowhere":"k"}`},
			wantErr: "bootstrap unit c-unit: no value for the variable(s) elsewhere: "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log := unitTofu(t)
			t.Setenv("UNIT_TOFU_FAIL", tc.fail)
			mods := map[string]string{}
			for _, u := range tc.units {
				mods[u] = unitBody
				if body, ok := tc.mods[u]; ok {
					mods[u] = body
				}
			}
			module, deployDir := unitPackModule(t, nil, mods), t.TempDir()
			if tc.state != "-" {
				writeFile(t, filepath.Join(deployDir, stateFile), firstOf(tc.state, unitState))
			}
			if tc.base != "-" {
				writeFile(t, filepath.Join(deployDir, tfvarsFile), firstOf(tc.base, unitBase))
			}
			for u, kept := range tc.kept {
				writeFile(t, filepath.Join(deployDir, bootstrapUnitsDir, u, stateFile), `{"outputs":{}}`)
				writeFile(t, filepath.Join(deployDir, bootstrapUnitsDir, u, tfvarsFile), kept)
			}
			var events []string
			emit := func(phase, _, msg string) { events = append(events, phase+": "+msg) }
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			p := &Provisioner{}
			var err error
			if tc.destroy {
				err = p.destroyBootstrapUnits(ctx, module, deployDir, tc.units, emit)
			} else {
				err = p.applyBootstrapUnits(ctx, module, deployDir, tc.units, emit)
			}
			if (err == nil) != (tc.wantErr == "") || err != nil && !strings.HasPrefix(err.Error(), tc.wantErr) {
				t.Fatalf("error %v, want %q", err, tc.wantErr)
			}
			if got := tofuLog(t, log); fmt.Sprintf("%q", got) != fmt.Sprintf("%q", tc.wantLog) {
				t.Errorf("tofu ran\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(tc.wantLog, "\n"))
			}
			for u, want := range tc.wantVars {
				raw, rerr := os.ReadFile(filepath.Clean(filepath.Join(deployDir, bootstrapUnitsDir, u, tfvarsFile)))
				if rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
					t.Fatal(rerr)
				}
				if got := canonicalJSON(t, raw); got != canonicalJSON(t, []byte(want)) {
					t.Errorf("unit %s: variables %s, want %s", u, got, want)
				}
				if fi, serr := os.Stat(filepath.Join(deployDir, bootstrapUnitsDir, u, tfvarsFile)); want != "" && (serr != nil || fi.Mode().Perm() != 0o600) {
					t.Errorf("unit %s: the variables file is not owner-only: %v %v", u, fi, serr)
				}
			}
			if tc.wantEvent != "" && !strings.Contains(strings.Join(events, "\n"), tc.wantEvent) {
				t.Errorf("no event %q in\n%s", tc.wantEvent, strings.Join(events, "\n"))
			}
		})
	}
}

func firstOf(v, fallback string) string {
	if v != "" {
		return v
	}
	return fallback
}

// The engine runs the units through Provision and Destroy: Provision applies
// them right after the bootstrap module and before its outputs are read,
// Destroy destroys them before the bootstrap module; a failed unit stops both.
// Destroy leaves the deployment's folder standing, failed or not: the wipe
// handler removes it once the whole wipe is judged.
func TestBootstrapUnits_ProvisionAndDestroy(t *testing.T) {
	const wiring = `
variable "provisioner_cidrs" { type = list(string) }
variable "region_fact" { type = string }
`
	for _, tc := range []struct {
		name, fail                 string
		wantProvision, wantDestroy []string
		provisionErr, destroyErr   string
	}{
		{name: "both run the units",
			wantProvision: []string{"base init", "base plan", "base apply", "b-unit init", "b-unit plan", "b-unit apply", "a-unit init", "a-unit plan", "a-unit apply", "base output"},
			wantDestroy:   []string{"a-unit init", "a-unit destroy", "b-unit init", "b-unit destroy", "base init", "base destroy"}},
		{name: "a failed unit apply", fail: "b-unit apply",
			wantProvision: []string{"base init", "base plan", "base apply", "b-unit init", "b-unit plan", "b-unit apply"},
			wantDestroy:   []string{"b-unit init", "b-unit destroy", "base init", "base destroy"},
			provisionErr:  "bootstrap unit b-unit: tofu apply: "},
		{name: "a failed unit destroy", fail: "a-unit destroy",
			wantProvision: []string{"base init", "base plan", "base apply", "b-unit init", "b-unit plan", "b-unit apply", "a-unit init", "a-unit plan", "a-unit apply", "base output"},
			wantDestroy:   []string{"a-unit init", "a-unit destroy"},
			destroyErr:    "bootstrap unit a-unit: tofu destroy: "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(EnvEgressCIDRs, cpsEgress)
			withDouble(t, oneCloudRegion, nil)
			log := unitTofu(t)
			t.Setenv("UNIT_TOFU_STATE", `{"outputs":{"day2_facts":{"value":{"region_fact":"r-1"}}}}`)
			t.Setenv("UNIT_TOFU_FAIL", tc.fail)
			module := unitPackModule(t, []string{"b-unit", "a-unit"}, map[string]string{"b-unit": wiring, "a-unit": wiring})
			p := &Provisioner{WorkDir: t.TempDir(), ModulePath: module}
			req := mintedRequest()
			req.CloudCredentialMode = CredentialModeSupplied
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			events := make(chan Event, 4096)
			_, err := p.Provision(ctx, req, events)
			if (err == nil) != (tc.provisionErr == "") || err != nil && !strings.HasPrefix(err.Error(), tc.provisionErr) {
				t.Fatalf("Provision: error %v, want %q", err, tc.provisionErr)
			}
			if got := verbs(tofuLog(t, log)); fmt.Sprint(got) != fmt.Sprint(tc.wantProvision) {
				t.Errorf("Provision ran %v, want %v", got, tc.wantProvision)
			}
			deployDir := filepath.Join(p.WorkDir, req.workdirKey())
			raw, rerr := os.ReadFile(filepath.Clean(filepath.Join(deployDir, bootstrapUnitsDir, "b-unit", tfvarsFile)))
			if rerr != nil || canonicalJSON(t, raw) != `{"provisioner_cidrs":["`+cpsEgress+`"],"region_fact":"r-1"}` {
				t.Errorf("unit b-unit: variables %s (%v)", raw, rerr)
			}
			if err := os.Truncate(log, 0); err != nil {
				t.Fatal(err)
			}
			err = p.Destroy(ctx, req, make(chan Event, 4096))
			if (err == nil) != (tc.destroyErr == "") || err != nil && !strings.HasPrefix(err.Error(), tc.destroyErr) {
				t.Fatalf("Destroy: error %v, want %q", err, tc.destroyErr)
			}
			if got := verbs(tofuLog(t, log)); fmt.Sprint(got) != fmt.Sprint(tc.wantDestroy) {
				t.Errorf("Destroy ran %v, want %v", got, tc.wantDestroy)
			}
			if _, serr := os.Stat(deployDir); serr != nil {
				t.Errorf("Destroy error %v, the deployment's folder does not stand: %v", err, serr)
			}
		})
	}
}

// verbs keeps "<where> <verb>" of each logged line.
func verbs(lines []string) []string {
	var out []string
	for _, l := range lines {
		f := strings.Fields(l)
		if len(f) >= 2 {
			out = append(out, f[0]+" "+f[1])
		}
	}
	return out
}
