package main

// The object-storage key of the AWS pack on a state from before its
// generations. `tofu test` starts every file from an empty state and cannot
// hold such a state, so this test takes the pack's own blocks from main.tf and
// variables.tf, puts OpenTofu's built-in terraform_data in the place of the
// cloud's key (a move and a for_each work alike on every type), makes the older
// state with an apply, and reads the plans of the blocks on it. No provider is
// downloaded and no cloud is called.
//
// It needs OpenTofu (TOFU, else tofu on PATH) and skips without it, unless
// OPENTOFU_RUNTIME_TOOLS=required.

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
	awsPack    = "../../../../infra/providers/aws"
	olderState = "resource \"terraform_data\" \"obj\" {\n  input = \"user\"\n}\n"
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
	pack := packBlocks(t, "main.tf", `(?m)^(resource "aws_iam_access_key" "obj"|resource "terraform_data" "object_storage_key_made_beside"|  (from|to) +=.*aws_iam_access_key\.obj)`) +
		packBlocks(t, "variables.tf", `^variable "object_storage_key_`)
	if !strings.Contains(pack, "aws_iam_user.obj.name") || strings.Count(pack, "\nvariable ") != 2 {
		t.Fatalf("the pack's blocks of the key are not where this test reads them:\n%s", pack)
	}
	pack = strings.ReplaceAll(pack, "aws_iam_access_key", "terraform_data")
	pack = regexp.MustCompile(`user +=\s*aws_iam_user\.obj\.name`).ReplaceAllString(pack, `input = "user"`)

	r := keyRig{tofu, t.TempDir()}
	r.write(t, olderState)
	r.must(t, "init", "-input=false", "-no-color")
	r.must(t, "apply", "-input=false", "-auto-approve", "-no-color")
	r.write(t, pack)

	const kept = `terraform_data.obj["1"] no-op from terraform_data.obj`
	if got := r.actions(t); got != kept {
		t.Errorf("the plan of an older state with the defaults is\n%s\nwant the key kept as generation 1 and nothing else:\n%s", got, kept)
	}
	want := kept + "\n" + `terraform_data.obj["2"] create` + "\n" + `terraform_data.object_storage_key_made_beside["2"] create`
	if got := r.actions(t, "-var=object_storage_key_generations=[1,2]"); got != want {
		t.Errorf("the plan of an older state with a second key is\n%s\nwant\n%s", got, want)
	}
	r.refuses(t, "2", "From generation 1, apply object_storage_key_generations = [1, 2] first, move every reader to generation 2, and only then apply [2].")

	// The rest of the way: both keys, then the second alone; from each, the
	// third alone is refused.
	const third = "From generation 2, apply object_storage_key_generations = [2, 3] first, move every reader to generation 3, and only then apply [3]."
	r.must(t, "apply", "-input=false", "-auto-approve", "-no-color", "-var=object_storage_key_generations=[1,2]")
	r.refuses(t, "3", third)
	second := []string{"-var=object_storage_key_generations=[2]", "-var=object_storage_key_in_use=2"}
	want = `terraform_data.obj["1"] delete` + "\n" + `terraform_data.obj["2"] no-op` + "\n" + `terraform_data.object_storage_key_made_beside["2"] no-op`
	if got := r.actions(t, second...); got != want {
		t.Errorf("the plan that ends the first key is\n%s\nwant\n%s", got, want)
	}
	r.must(t, append([]string{"apply", "-input=false", "-auto-approve", "-no-color"}, second...)...)
	r.refuses(t, "3", third)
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
