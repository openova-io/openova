package suite

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// The gate signs in to the identity provider as its administrator, with kcadm.sh in the
// Pod. Where the password lies there is the identity chart's to say: ConfigMap
// keycloak-admin-file names the file and kit slot 09 mounts it. These tests fail when a
// file of the gate names another path, or a variable the chart does not set, so that the
// next move of the file cannot stop the gate unseen.

const (
	gapChart = "platform/keycloak/chart/templates/generated-secrets.yaml"
	gapSlot  = "clusters/_template/bootstrap-kit/09-keycloak.yaml"
)

var (
	gapSetting = regexp.MustCompile(`(?m)^\s*(KC_BOOTSTRAP_ADMIN_PASSWORD\w*):\s*"?(/[^\s"]+)"?\s*$`)
	gapMount   = regexp.MustCompile(`(?m)^\s*mountPath:\s*(/\S+)\s*$`)
	gapVar     = regexp.MustCompile(`KC_BOOTSTRAP_ADMIN_PASSWORD\w*`)
	gapPath    = regexp.MustCompile(`(?:/[\w.-]+)*/admin-password\b`)
)

// gapFaults names what text reads of the administrator password that is neither the
// variable setting nor the file path. A text that signs in must read one of the two.
func gapFaults(text, setting, path string) []string {
	var out []string
	named := false
	for _, v := range gapVar.FindAllString(text, -1) {
		named = named || v == setting
		if v != setting {
			out = append(out, "reads the variable "+v+", which the identity chart does not set")
		}
	}
	for _, p := range gapPath.FindAllString(text, -1) {
		named = named || p == path
		if p != path {
			out = append(out, "names "+p+", which the identity chart does not mount")
		}
	}
	if strings.Contains(text, "config credentials") && !named {
		out = append(out, "signs in with kcadm.sh, but not with the password the identity chart mounts")
	}
	return out
}

func gapRead(t *testing.T, root, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Clean(filepath.Join(root, filepath.FromSlash(name))))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestGateReadsTheAdminPasswordTheIdentityChartMounts(t *testing.T) {
	root := filepath.Join("..", "..", "..", "..", "..")
	set := gapSetting.FindAllStringSubmatch(gapRead(t, root, gapChart), -1)
	if len(set) != 1 {
		t.Fatalf("%s sets the administrator password's file %d times, want once", gapChart, len(set))
	}
	setting, path := set[0][1], set[0][2]
	slot, mounted := gapRead(t, root, gapSlot), false
	for _, m := range gapMount.FindAllStringSubmatch(slot, -1) {
		mounted = mounted || filepath.ToSlash(filepath.Dir(path)) == m[1]
	}
	if !mounted || !strings.Contains(slot, "name: keycloak-admin-file") {
		t.Fatalf("%s does not mount the folder of %s or does not load ConfigMap keycloak-admin-file", gapSlot, path)
	}

	files, err := filepath.Glob(filepath.Join(root, ".github", "workflows", "*gate*.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"scripts", "products/catalyst/bootstrap/ui/e2e/gate", "core/marketplace/e2e/gate", "tests/acceptance/sovereign"} {
		err := filepath.WalkDir(filepath.Join(root, filepath.FromSlash(dir)), func(p string, d fs.DirEntry, err error) error {
			if os.IsNotExist(err) {
				return nil // a console without browser tests of the gate
			}
			if err != nil {
				return err
			}
			if d.IsDir() && d.Name() == "node_modules" {
				return filepath.SkipDir
			}
			if d.Type().IsRegular() && slices.Contains([]string{".sh", ".py", ".ts", ".go", ".yaml"}, filepath.Ext(p)) &&
				!strings.HasSuffix(p, "_test.go") {
				files = append(files, p)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	var signIns []string
	for _, f := range files {
		b, err := os.ReadFile(filepath.Clean(f))
		if err != nil {
			t.Fatal(err)
		}
		rel, _ := filepath.Rel(root, f)
		rel = filepath.ToSlash(rel)
		if strings.Contains(string(b), "config credentials") {
			signIns = append(signIns, rel)
		} else if strings.HasPrefix(rel, "scripts/") && !strings.Contains(rel, "gate") {
			continue // a script of the repository that is not the gate's and does not sign in
		}
		for _, fault := range gapFaults(string(b), setting, path) {
			t.Errorf("%s %s (%s=%s)", rel, fault, setting, path)
		}
	}
	for _, want := range []string{".github/workflows/foundation-gate.yaml", "scripts/gate-parent-job.sh", "products/catalyst/bootstrap/ui/e2e/gate/organizations/lib.ts"} {
		if !slices.Contains(signIns, want) {
			t.Errorf("%s was not read as a file that signs in with kcadm.sh; this test no longer sees the gate's sign-in", want)
		}
	}
}

func TestGapFaults(t *testing.T) {
	const setting, path = "KC_BOOTSTRAP_ADMIN_PASSWORD_FILE", "/run/x/admin-password"
	for _, c := range []struct {
		name, text string
		faults     int
	}{
		{"the chart's variable", `config credentials; cat "$KC_BOOTSTRAP_ADMIN_PASSWORD_FILE"`, 0},
		{"the chart's path", `config credentials; cat /run/x/admin-password`, 0},
		{"no sign-in", `kubectl get pods`, 0},
		{"another path", `cat "$KC_BOOTSTRAP_ADMIN_PASSWORD_FILE"; cat /opt/old/admin-password`, 1},
		{"a variable the Pod has not", `cat /run/x/admin-password; echo "$KC_BOOTSTRAP_ADMIN_PASSWORD"`, 1},
		{"a sign-in with neither", `config credentials --password "$PW"`, 1},
	} {
		if got := gapFaults(c.text, setting, path); len(got) != c.faults {
			t.Errorf("%s: %d faults, want %d: %v", c.name, len(got), c.faults, got)
		}
	}
}

// The gate's second browser user joins the same groups as the realm gives it: the realm
// puts every new user into its default groups, so a list without them never matches.
func TestGateUsersExpectTheRealmsDefaultGroups(t *testing.T) {
	root := filepath.Join("..", "..", "..", "..", "..")
	realm := gapRead(t, root, "platform/keycloak/chart/templates/configmap-sovereign-realm.yaml")
	block := regexp.MustCompile(`(?s)"defaultGroups":\s*\[(.*?)\]`).FindStringSubmatch(realm)
	if block == nil {
		t.Fatal("the realm names no default groups")
	}
	groups := regexp.MustCompile(`"/([\w-]+)"`).FindAllStringSubmatch(block[1], -1)
	users := regexp.MustCompile(`\b(\w+)\) want="([^"]+)"`)
	const hosted, parent = ".github/workflows/foundation-gate.yaml", "scripts/gate-parent-job.sh"
	for _, name := range []string{hosted, parent} {
		wants := users.FindAllStringSubmatch(gapRead(t, root, name), -1)
		if len(groups) == 0 || (name == hosted && len(wants) != 3) {
			t.Fatalf("%s: found %d default groups and %d users of the browser harness, want at least 1 and exactly 3", name, len(groups), len(wants))
		}
		for _, w := range wants {
			for _, g := range groups {
				if !slices.Contains(strings.Fields(w[2]), g[1]) {
					t.Errorf("%s expects its user %q in exactly %q, but the realm adds every new user to %s", name, w[1], w[2], g[1])
				}
			}
		}
	}
}
