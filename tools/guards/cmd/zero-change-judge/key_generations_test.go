package main

// The object-storage key of the AWS pack on a state from before its
// generations, on every step of a replacement, and on the way back to the form
// before. `tofu test` starts every file from an empty state and cannot hold such
// a state, so this test takes the pack's own blocks from main.tf and
// variables.tf (the key, its user and the bucket), puts OpenTofu's built-in
// terraform_data in the place of the cloud's types (a move and a for_each work
// alike on every type), makes the older state with an apply, and reads the plans
// of the blocks on it. The way back takes its moved block from the pack's
// README. No provider is downloaded and no cloud is called.
//
// It needs OpenTofu (TOFU, else tofu on PATH) and skips without it, unless
// OPENTOFU_RUNTIME_TOOLS=required, as in the round (manifests/zero-change-judge.json).

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"
)

const (
	awsPack = "../../../../infra/providers/aws"
	// olderForm is the pack's form before the generations, in the types of this test.
	olderForm = `
resource "terraform_data" "bucket" {
  input = "bucket"
}

resource "terraform_data" "user" {
  input = "user"
}

resource "terraform_data" "obj" {
  input = terraform_data.user.input
}
`
)

// packBlocks returns the top-level blocks of a pack's file whose text matches
// want, each from its first line to its closing brace in the first column.
func packBlocks(t *testing.T, file, want string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(awsPack, file)) // #nosec G304 -- a file of the repository
	if err != nil {
		t.Fatal(err)
	}
	re, out := regexp.MustCompile(want), ""
	for _, block := range regexp.MustCompile(`(?ms)^[a-z]+ [^\n]*\{\n.*?^\}\n`).FindAllString(string(b), -1) {
		if re.MatchString(block) {
			out += block
		}
	}
	return out
}

type keyRig struct{ tofu, dir string }

func (r keyRig) run(t *testing.T, args ...string) (int, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, r.tofu, args...) // #nosec G204 -- the OpenTofu binary the test is given
	cmd.Dir = r.dir
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + r.dir, "TF_IN_AUTOMATION=1", "CHECKPOINT_DISABLE=1"}
	out, err := cmd.CombinedOutput()
	if ee, ok := err.(*exec.ExitError); ok {
		return ee.ExitCode(), string(out)
	}
	if err != nil {
		t.Fatalf("tofu %v did not run: %v", args, err)
	}
	return 0, string(out)
}

func (r keyRig) must(t *testing.T, args ...string) string {
	t.Helper()
	code, out := r.run(t, args...)
	if code != 0 {
		t.Fatalf("tofu %v exits %d:\n%s", args, code, out)
	}
	return out
}

func (r keyRig) write(t *testing.T, text string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(r.dir, "main.tf"), []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

// actions plans with vars and returns each object of the plan with its action,
// and where it moved from.
func (r keyRig) actions(t *testing.T, vars ...string) string {
	t.Helper()
	r.must(t, append([]string{"plan", "-input=false", "-no-color", "-out=plan"}, vars...)...)
	var plan struct {
		ResourceChanges []struct {
			Address         string `json:"address"`
			PreviousAddress string `json:"previous_address"`
			Change          struct {
				Actions []string `json:"actions"`
			} `json:"change"`
		} `json:"resource_changes"`
	}
	if err := json.Unmarshal([]byte(r.must(t, "show", "-json", "plan")), &plan); err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, c := range plan.ResourceChanges {
		line := c.Address + " " + strings.Join(c.Change.Actions, ",")
		if c.PreviousAddress != "" {
			line += " from " + c.PreviousAddress
		}
		out = append(out, line)
	}
	sort.Strings(out)
	return strings.Join(out, "\n")
}

// wants plans with vars and wants the user and the bucket kept as they are, and
// these actions on the keys and their records, and no other.
func (r keyRig) wants(t *testing.T, what string, vars []string, actions ...string) {
	t.Helper()
	want := append([]string{"terraform_data.bucket no-op", "terraform_data.user no-op"}, actions...)
	sort.Strings(want)
	if got := r.actions(t, vars...); got != strings.Join(want, "\n") {
		t.Errorf("%s: the plan is\n%s\nwant\n%s", what, got, strings.Join(want, "\n"))
	}
}

func (r keyRig) apply(t *testing.T, vars []string) {
	t.Helper()
	r.must(t, append([]string{"apply", "-input=false", "-auto-approve", "-no-color"}, vars...)...)
}

// packKeys returns the pack's blocks of the key, its user and the bucket in the
// types of this test.
func packKeys(t *testing.T) string {
	t.Helper()
	pack := packBlocks(t, "main.tf", `(?m)^(resource "aws_(iam_access_key|iam_user|s3_bucket)" "obj"|resource "terraform_data" "object_storage_key_made_beside"|  (from|to) +=.*aws_iam_access_key\.obj)`) +
		packBlocks(t, "variables.tf", `^variable "object_storage_key_`)
	for _, c := range []struct{ of, to string }{
		{`resource "aws_s3_bucket" "obj" \{\n  bucket +=.*\n  force_destroy +=.*\n`, "resource \"terraform_data\" \"bucket\" {\n  input = \"bucket\"\n"},
		{`resource "aws_iam_user" "obj" \{\n  name +=.*\n`, "resource \"terraform_data\" \"user\" {\n  input = \"user\"\n"},
		{`  user +=\s*aws_iam_user\.obj\.name\n`, "  input = terraform_data.user.input\n"},
	} {
		re := regexp.MustCompile(c.of)
		if len(re.FindAllString(pack, -1)) != 1 {
			t.Fatalf("the pack's blocks of the key are not where this test reads them, %s in:\n%s", c.of, pack)
		}
		pack = re.ReplaceAllLiteralString(pack, c.to)
	}
	pack = strings.ReplaceAll(pack, "aws_iam_access_key", "terraform_data")
	if strings.Count(pack, "\nvariable ") != 2 || strings.Contains(pack, "aws_") {
		t.Fatalf("the pack's blocks of the key are not where this test reads them:\n%s", pack)
	}
	return pack
}

// guideWayBack returns the moved block of the pack's README for the way back to
// the form before the generations, in the types of this test.
func guideWayBack(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(awsPack, "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	blocks := regexp.MustCompile("(?s)```hcl\n(moved \\{\n[^`]*?aws_iam_access_key\\.obj[^`]*?\\}\n)```").FindAllStringSubmatch(string(b), -1)
	if len(blocks) != 1 {
		t.Fatalf("the pack's README gives %d moved blocks for the key, want the one of the way back", len(blocks))
	}
	return strings.ReplaceAll(blocks[0][1], "aws_iam_access_key", "terraform_data")
}

// judged plans as scripts/check-zero-change-plan.sh does and judges the lines
// of the plan that the script hands on.
func (r keyRig) judged(t *testing.T) (status, why string, evidence map[string]any) {
	t.Helper()
	code, out := r.run(t, "plan", "-detailed-exitcode", "-lock=false", "-input=false", "-no-color")
	return judgePlan(spec{}, code, strings.Split(out, "\n"))
}

// The round plans: without "required" the test below would be skipped there
// where OpenTofu is missing, and the guard would be green without it.
func TestTheRoundPlansWithOpenTofu(t *testing.T) {
	b, err := os.ReadFile("../../manifests/zero-change-judge.json")
	if err != nil {
		t.Fatal(err)
	}
	var m struct {
		Test struct{ Env map[string]string }
	}
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	if env := m.Test.Env; env["OPENTOFU_RUNTIME_TOOLS"] != "required" || !strings.HasPrefix(env["PATH"], "$RUNNER_TEMP/opentofu:") {
		t.Errorf("the guard's manifest runs its tests with %v, want OPENTOFU_RUNTIME_TOOLS=required and the pinned OpenTofu first on PATH", env)
	}
}

func TestObjectStorageKeyOfAnOlderState(t *testing.T) {
	tofu := os.Getenv("TOFU")
	if tofu == "" {
		tofu, _ = exec.LookPath("tofu")
	}
	if tofu == "" {
		if os.Getenv("OPENTOFU_RUNTIME_TOOLS") == "required" {
			t.Fatal("tofu is not on PATH and TOFU is empty, and OPENTOFU_RUNTIME_TOOLS=required")
		}
		t.Skip("tofu is not on PATH (set TOFU, or OPENTOFU_RUNTIME_TOOLS=required to fail)")
	}
	pack, wayBack := packKeys(t), guideWayBack(t)
	const (
		first, second, record = `terraform_data.obj["1"] `, `terraform_data.obj["2"] `, `terraform_data.object_storage_key_made_beside["2"] `
		older                 = "terraform_data.obj "
		moved                 = first + "no-op from terraform_data.obj"
		movedBack             = older + `no-op from terraform_data.obj["1"]`
	)
	// The steps of a replacement; one is what an installation has that sets nothing.
	var one []string
	both := []string{"-var=object_storage_key_generations=[1,2]"}
	two := []string{"-var=object_storage_key_generations=[2]", "-var=object_storage_key_in_use=2"}

	r := keyRig{tofu, t.TempDir()}
	r.write(t, olderForm)
	r.must(t, "init", "-input=false", "-no-color")
	r.apply(t, nil)
	r.write(t, olderForm+wayBack)
	r.wants(t, "the way back where the generations were never applied", nil, older+"no-op")

	r.write(t, pack)
	r.wants(t, "an older state with the defaults", one, moved)
	r.wants(t, "an older state with a second key", both, moved, second+"create", record+"create")
	r.refuses(t, "2", "From generation 1, apply object_storage_key_generations = [1, 2] first, move every reader to generation 2, and only then apply [2].")

	// The check for a plan without changes, on what OpenTofu prints for the move.
	status, why, evidence := r.judged(t)
	if got, _ := evidence["moved"].([]string); status != pass || len(got) != 1 || got[0] != `# terraform_data.obj has moved to terraform_data.obj["1"]` {
		t.Errorf("a plan of the move alone is judged %s %q %v, want a pass that names the address", status, why, evidence)
	}
	r.write(t, pack+"\noutput \"o\" {\n  value = 1\n}\n")
	if status, why, _ = r.judged(t); status != fail || !strings.Contains(why, "changes to outputs") {
		t.Errorf("the move beside a changed output is judged %s %q, want a fail", status, why)
	}
	r.write(t, strings.Replace(pack, `input = "bucket"`, `input = "other"`, 1))
	if status, why, _ = r.judged(t); status != fail || !strings.Contains(why, "1 to change") {
		t.Errorf("the move beside a changed bucket is judged %s %q, want a fail", status, why)
	}
	r.write(t, pack)

	r.apply(t, one)
	r.wants(t, "the first key again", one, first+"no-op")
	if status, why, evidence = r.judged(t); status != pass || evidence["moved"] != nil {
		t.Errorf("the plan after the move is applied is judged %s %q %v, want a pass without a move", status, why, evidence)
	}
	r.write(t, olderForm)
	r.wants(t, "the way back without the block of the guide, which is why the guide asks for it", nil, older+"create", first+"delete")
	r.write(t, olderForm+wayBack)
	r.wants(t, "the way back of the guide", nil, movedBack)

	// Both keys. An apply that runs again with the same inputs, as a retry does
	// that keeps them, ends neither; giving the second key up leaves the first.
	r.write(t, pack)
	r.apply(t, both)
	r.wants(t, "both keys again", both, first+"no-op", second+"no-op", record+"no-op")
	r.wants(t, "the step back from both keys", one, first+"no-op", second+"delete", record+"delete")
	r.write(t, olderForm+wayBack)
	r.wants(t, "the way back of the guide from both keys", nil, movedBack, second+"delete", record+"delete")

	// The second key alone; from each, the third alone is refused.
	const third = "From generation 2, apply object_storage_key_generations = [2, 3] first, move every reader to generation 3, and only then apply [3]."
	r.write(t, pack)
	r.refuses(t, "3", third)
	r.wants(t, "the end of the first key", two, first+"delete", second+"no-op", record+"no-op")
	r.apply(t, two)
	r.wants(t, "the second key again", two, second+"no-op", record+"no-op")
	r.refuses(t, "3", third)
	r.wants(t, "the second key without its inputs, which is why the guide has them stored", one, first+"create", second+"delete", record+"delete")
	r.write(t, olderForm+strings.Replace(wayBack, `["1"]`, `["2"]`, 1))
	r.wants(t, "the way back of the guide with the generation in use", nil, older+`no-op from terraform_data.obj["2"]`, record+"delete")
}

// refuses plans generation alone, the key in use, and wants the plan refused
// with the sentence that names it and with next, the step to take instead.
func (r keyRig) refuses(t *testing.T, generation, next string) {
	t.Helper()
	code, out := r.run(t, "plan", "-input=false", "-no-color", "-var=object_storage_key_generations=["+generation+"]", "-var=object_storage_key_in_use="+generation)
	said := strings.Join(strings.Fields(strings.NewReplacer("│", " ", "╷", " ", "╵", " ").Replace(out)), " ")
	want := "Generation " + generation + " of the object-storage key must first be made beside the one in use, in an apply of its own. " + next
	if code != 1 || !strings.Contains(said, want) {
		t.Errorf("the plan of generation %s alone exits %d, want 1 with %q:\n%s", generation, code, want, out)
	}
}
