package bootstrapkit

// NET-327: the bootstrap kit profile of a managed cluster. A cluster class
// whose kind is not reference (ADR-0037) installs the kit from a profile:
// clusters/_template/providers/<provider>/kit-profiles/<class>/kustomization.yaml,
// a selection over the slot files of the kit, made the same way as the
// overlays of the provider packs (CLD-144), that also lists the class's first
// boot (NET-324). This file writes the profiles and holds their rules.
//
// Which slots a profile leaves out is derived from the field kind of the class
// file and from what a slot installs (kpRoles), never written per provider:
//
//   - a slot of the cluster's control plane and node pools, or of its storage
//     class, is left out on every managed kind: the managed service runs them;
//   - a slot of the network plug-in comes from the class's first boot on kind
//     managed-byo-cilium (the first boot lists it with the class's values) and
//     is not decided on any other managed kind: no profile is written then;
//   - every other slot is kept, unchanged: no field of the class file decides
//     it. A slot new in the kit is therefore kept, and the test says so.
//
// One kept slot is patched: storage-ready waits for the storage driver's
// release that a provider pack names (SOV-642). A managed service brings the
// class itself, no such release comes, and the wait would never end.
//
// The profiles are written by
//
//	KIT_PROFILE_WRITE=1 go test -run TestKitProfile_CommittedIsGenerated
//
// in tests/e2e/bootstrap-kit; without the variable that test fails when a
// committed profile differs from what this file writes.

import (
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"testing/fstest"

	"gopkg.in/yaml.v3"
	"sigs.k8s.io/kustomize/api/types"
)

const (
	kpSelf        = "tests/e2e/bootstrap-kit/kit_profile_net327_test.go"
	kpGenerateVar = "KIT_PROFILE_WRITE"
	kpShared      = "platform/cluster-classes/*.yaml"
	kpPacks       = "infra/providers/*/cluster-classes/*.yaml"
	kpOnDisk      = ppProviders + "/*/kit-profiles/*/kustomization.yaml"
	kpReference   = "reference"
	kpByo         = "managed-byo-cilium"
)

// kpManaged is every managed kind of platform/cluster-classes/schema.json.
var kpManaged = []string{kpByo, "managed-native-cilium", "managed-chained", "managed-opaque"}

// kpRole is what a slot installs, as far as the class file decides its fate.
type kpRole string

const (
	kpNone         kpRole = ""
	kpNetwork      kpRole = "network plug-in"
	kpControlPlane kpRole = "control plane and node pools"
	kpStorage      kpRole = "storage class"
)

// kpRoles are the slot files whose fate the field kind of a class file
// decides, by what each installs. Every other slot file of the kit has no
// role: no field of the class file decides it, and every profile keeps it. A
// slot file named here that the kit no longer lists fails the derivation.
var kpRoles = map[string]kpRole{
	"01-cilium.yaml":                    kpNetwork,      // Cilium
	"01a-gateway-api.yaml":              kpNetwork,      // the Gateway API CRDs that Cilium's operator reads at start
	"50-cluster-autoscaler-source.yaml": kpControlPlane, // the source of a node autoscaler
}

// kpFate is what a profile does with one slot file of the kit.
type kpFate string

const (
	kpKept      kpFate = "kept"
	kpFirstBoot kpFate = "applied by the first boot"
	kpLeftOut   kpFate = "left out"
)

// kpDecide is the fate of a slot of role on a cluster class of kind, where
// inFirstBoot says that the class's first boot lists the slot. An error is a
// cell that the rule does not decide: no profile is written for such a class.
func kpDecide(role kpRole, kind string, inFirstBoot bool) (kpFate, error) {
	switch {
	case kind == kpReference:
		return "", fmt.Errorf("a class of kind %s installs the kit itself and has no profile", kpReference)
	case !kpIsManaged(kind):
		return "", fmt.Errorf("the kind %q is no kind of platform/cluster-classes/schema.json", kind)
	case inFirstBoot && kind != kpByo:
		return "", fmt.Errorf("only kind %s has a first boot, not %s", kpByo, kind)
	}
	switch role {
	case kpControlPlane, kpStorage:
		if inFirstBoot {
			return "", fmt.Errorf("the first boot applies a slot of the %s, which the managed service runs", role)
		}
		return kpLeftOut, nil
	case kpNetwork:
		if kind != kpByo {
			return "", fmt.Errorf("a slot of the %s is not decided for kind %s: no class of that kind exists", role, kind)
		}
		if !inFirstBoot {
			return "", fmt.Errorf("kind %s installs the %s from the class's first boot, which does not list this slot", kpByo, role)
		}
		return kpFirstBoot, nil
	case kpNone:
		if inFirstBoot {
			return kpFirstBoot, nil
		}
		return kpKept, nil
	}
	return "", fmt.Errorf("the role %q is unknown", role)
}

func kpIsManaged(kind string) bool {
	for _, k := range kpManaged {
		if k == kind {
			return true
		}
	}
	return false
}

// kpClass is a class file: the fields the profile reads.
type kpClass struct {
	File     string `yaml:"-"`
	Name     string `yaml:"name"`
	Kind     string `yaml:"kind"`
	Provider string `yaml:"provider"`
}

// kpClasses reads every class file of fsys.
func kpClasses(fsys fs.FS) ([]kpClass, error) {
	var files []string
	for _, g := range []string{kpShared, kpPacks} {
		m, err := fs.Glob(fsys, g)
		if err != nil {
			return nil, err
		}
		files = append(files, m...)
	}
	sort.Strings(files)
	var out []kpClass
	for _, f := range files {
		b, err := fs.ReadFile(fsys, f)
		if err != nil {
			return nil, err
		}
		var c kpClass
		if err := yaml.Unmarshal(b, &c); err != nil {
			return nil, fmt.Errorf("%s: %v", f, err)
		}
		c.File = f
		if c.Name != strings.TrimSuffix(path.Base(f), ".yaml") {
			return nil, fmt.Errorf("%s: its name is %q, not the file's name", f, c.Name)
		}
		out = append(out, c)
	}
	return out, nil
}

// kpProfile is the profile of one managed class.
type kpProfile struct {
	Class     kpClass
	Dir       string            // the folder of the profile
	FirstBoot string            // the folder of the class's first boot, or ""
	Kit       []string          // the slot files of the kit, in its order
	Fates     map[string]kpFate // slot file -> fate
	Roles     map[string]kpRole // slot file -> role
	Text      string            // the kustomization.yaml of the profile
}

// kpDir is the folder of the kit profile of class c.
func kpDir(c kpClass) string {
	return ppProviders + "/" + c.Provider + "/kit-profiles/" + c.Name
}

// kpFirstBootDir is the folder of the first boot of class c (NET-324).
func kpFirstBootDir(c kpClass) string {
	return ppProviders + "/" + c.Provider + "/cluster-classes/" + c.Name
}

// kpSlotsOf is the slot files of the kit that the kustomization.yaml of dir
// lists.
func kpSlotsOf(fsys fs.FS, dir string) (map[string]bool, error) {
	list, _, err := ppList(fsys, dir)
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, e := range list {
		p := path.Join(dir, e)
		if path.Dir(p) == ppKit {
			out[path.Base(p)] = true
		}
	}
	return out, nil
}

// kpProfileOf derives the profile of class c from the tree and the roles.
func kpProfileOf(fsys fs.FS, c kpClass, roles map[string]kpRole) (kpProfile, error) {
	p := kpProfile{Class: c, Dir: kpDir(c), Fates: map[string]kpFate{}, Roles: roles}
	if c.Kind == kpReference {
		return p, fmt.Errorf("%s: a class of kind %s installs the kit itself and has no profile", c.File, kpReference)
	}
	if c.File != "infra/providers/"+c.Provider+"/cluster-classes/"+c.Name+".yaml" {
		return p, fmt.Errorf("%s: a managed class belongs to one provider pack: infra/providers/<provider>/cluster-classes/<name>.yaml with that provider", c.File)
	}
	kit, _, err := ppList(fsys, ppKit)
	if err != nil {
		return p, err
	}
	p.Kit = kit
	inKit := map[string]bool{}
	for _, s := range kit {
		inKit[s] = true
	}
	for s := range roles {
		if !inKit[s] {
			return p, fmt.Errorf("the roles name %s, which the kit's list does not hold", s)
		}
	}
	inFirstBoot := map[string]bool{}
	if c.Kind == kpByo {
		p.FirstBoot = kpFirstBootDir(c)
		if inFirstBoot, err = kpSlotsOf(fsys, p.FirstBoot); err != nil {
			return p, fmt.Errorf("%s: kind %s needs the class's first boot %s: %v", c.File, kpByo, p.FirstBoot, err)
		}
		for s := range inFirstBoot {
			if !inKit[s] {
				return p, fmt.Errorf("the first boot %s lists %s, which the kit's list does not hold", p.FirstBoot, s)
			}
		}
	}
	for _, s := range kit {
		f, err := kpDecide(roles[s], c.Kind, inFirstBoot[s])
		if err != nil {
			return p, fmt.Errorf("%s, slot %s: %v", c.File, s, err)
		}
		p.Fates[s] = f
	}
	p.Text = kpText(p)
	return p, nil
}

// kpGateSlot is the storage gate, whose wait for the driver's release a profile
// takes away.
const kpGateSlot = "15b-storage-ready.yaml"

// kpReason is the line of the header that says why a slot is not listed.
func kpReason(p kpProfile, s string) string {
	switch p.Fates[s] {
	case kpFirstBoot:
		return fmt.Sprintf("%s (%s): from the first boot", s, kpRoleOr(p.Roles[s]))
	case kpLeftOut:
		return fmt.Sprintf("%s (%s): left out", s, p.Roles[s])
	}
	if s == kpGateSlot {
		return s + ": waits for no storage driver, the managed service brings the class"
	}
	return ""
}

func kpRoleOr(r kpRole) string {
	if r == kpNone {
		return "no role"
	}
	return string(r)
}

func kpText(p kpProfile) string {
	rel := kpRel(p.Dir, ppKit) + "/"
	lines := []string{
		"# Generated by " + kpSelf,
		"# (NET-327) from the class file",
		"#   " + p.Class.File,
		"# Do not edit. To write it again, run in tests/e2e/bootstrap-kit:",
		"#   " + kpGenerateVar + "=1 go test -run TestKitProfile_CommittedIsGenerated",
		"#",
		"# The bootstrap kit of a managed cluster of class " + p.Class.Name,
		"# (kind " + p.Class.Kind + "):",
	}
	if p.FirstBoot != "" {
		lines = append(lines, "# the class's first boot, then")
	}
	lines = append(lines, "# every slot file of the kit in the kit's order, unchanged, except:")
	for _, s := range p.Kit {
		if r := kpReason(p, s); r != "" {
			lines = append(lines, "#   "+r)
		}
	}
	lines = append(lines,
		"# A slot left out installs what the managed service runs itself. The",
		"# field kind of the class file decides these slots and no other: every",
		"# other slot is kept. A Flux Kustomization applies this folder with the",
		"# load option LoadRestrictionsNone. It is no overlay of provider-pack: it",
		"# holds no overlay-check.",
		"apiVersion: kustomize.config.k8s.io/v1beta1",
		"kind: Kustomization",
		"resources:",
	)
	if p.FirstBoot != "" {
		lines = append(lines, "  - "+kpRel(p.Dir, p.FirstBoot))
	}
	for _, s := range p.Kit {
		if p.Fates[s] == kpKept {
			lines = append(lines, "  - "+rel+s)
		}
	}
	if p.Fates[kpGateSlot] == kpKept {
		lines = append(lines,
			"patches:",
			"  - target:",
			"      kind: HelmRelease",
			"      name: "+spGate,
			"    patch: |-",
			"      - op: replace",
			"        path: /spec/dependsOn",
			"        value:",
			"          - name: bp-flux",
		)
	}
	return strings.Join(lines, "\n") + "\n"
}

// kpRel is the path of to relative to from; both are folders of the tree.
func kpRel(from, to string) string {
	r, err := filepath.Rel(filepath.FromSlash(from), filepath.FromSlash(to))
	if err != nil {
		panic(err)
	}
	return filepath.ToSlash(r)
}

// kpCommittedProblems compares every profile on disk with what kpProfileOf
// writes: a managed class without its profile, a profile that differs, and a
// profile folder that no managed class has are each a problem. A class whose
// profile cannot be derived is a problem too, with the reason.
func kpCommittedProblems(fsys fs.FS, roles map[string]kpRole) (problems []string, profiles []kpProfile, err error) {
	classes, err := kpClasses(fsys)
	if err != nil {
		return nil, nil, err
	}
	want := map[string]bool{}
	for _, c := range classes {
		if c.Kind == kpReference {
			continue
		}
		p, err := kpProfileOf(fsys, c, roles)
		if err != nil {
			problems = append(problems, err.Error())
			continue
		}
		profiles = append(profiles, p)
		want[p.Dir+"/kustomization.yaml"] = true
		b, err := fs.ReadFile(fsys, p.Dir+"/kustomization.yaml")
		switch {
		case err != nil:
			problems = append(problems, fmt.Sprintf("%s/kustomization.yaml: the profile of %s does not exist; run %s=1 go test -run TestKitProfile_CommittedIsGenerated", p.Dir, c.File, kpGenerateVar))
		case string(b) != p.Text:
			problems = append(problems, fmt.Sprintf("%s/kustomization.yaml differs from the profile that %s derives (%s); run %s=1 go test -run TestKitProfile_CommittedIsGenerated", p.Dir, c.File, kpDiff(string(b), p.Text), kpGenerateVar))
		}
	}
	onDisk, err := fs.Glob(fsys, kpOnDisk)
	if err != nil {
		return nil, nil, err
	}
	for _, f := range onDisk {
		if !want[f] {
			problems = append(problems, fmt.Sprintf("%s is the profile of no managed class file", f))
		}
	}
	sort.Strings(problems)
	return problems, profiles, nil
}

// kpDiff names the first lines that differ.
func kpDiff(got, want string) string {
	g, w := strings.Split(got, "\n"), strings.Split(want, "\n")
	for i := 0; i < len(g) || i < len(w); i++ {
		var a, b string
		if i < len(g) {
			a = g[i]
		}
		if i < len(w) {
			b = w[i]
		}
		if a != b {
			return fmt.Sprintf("line %d is %q, the derived line is %q", i+1, a, b)
		}
	}
	return "same lines"
}

// kpRead is the tree the profiles are derived from: clusters/_template and
// the class files.
func kpRead(t *testing.T) fstest.MapFS {
	t.Helper()
	tree, root := ppRead(t), repoRoot(t)
	for _, g := range []string{kpShared, kpPacks} {
		m, err := filepath.Glob(filepath.Join(root, filepath.FromSlash(g)))
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range m {
			b, err := os.ReadFile(filepath.Clean(f))
			if err != nil {
				t.Fatal(err)
			}
			rel, _ := filepath.Rel(root, f)
			tree[filepath.ToSlash(rel)] = &fstest.MapFile{Data: b}
		}
	}
	return tree
}

// kpObj is one object of an install, and the slot file it comes from.
type kpObj struct{ Kind, Namespace, Name, Slot string }

func (o kpObj) id() string { return o.Kind + " " + o.Namespace + "/" + o.Name }

func kpIDOf(d map[string]any) kpObj {
	return kpObj{Kind: fmt.Sprint(d["kind"]), Namespace: kpStr(ppGet(d, "metadata", "namespace")), Name: kpStr(ppGet(d, "metadata", "name"))}
}

func kpStr(v any) string {
	if v == nil {
		return ""
	}
	return fmt.Sprint(v)
}

// kpSlotObjects is the objects of one slot file of the kit.
func kpSlotObjects(fsys fs.FS, slot string) ([]kpObj, error) {
	docs, err := ppReadDocs(fsys, ppKit+"/"+slot)
	if err != nil {
		return nil, err
	}
	var out []kpObj
	for _, d := range docs {
		o := kpIDOf(d)
		o.Slot = slot
		out = append(out, o)
	}
	return out, nil
}

// kpInstallProblems holds the rules of every install of the kit: the
// reference class's (the kit and the overlay of one provider pack, two Flux
// Kustomizations side by side) and a managed cluster's (one profile). parts
// are the builds Flux applies side by side; leftOut are the objects of the
// slots the install leaves out.
func kpInstallProblems(parts [][]map[string]any, leftOut []kpObj) []string {
	var problems []string
	bad := func(format string, a ...any) { problems = append(problems, fmt.Sprintf(format, a...)) }
	have, gone, goneNS := map[string]int{}, map[string]kpObj{}, map[string]kpObj{}
	for _, o := range leftOut {
		gone[o.id()] = o
		if o.Kind == "Namespace" {
			goneNS[o.Name] = o
		}
	}
	var all []map[string]any
	for _, docs := range parts {
		for _, d := range docs {
			have[kpIDOf(d).id()]++
			all = append(all, d)
		}
	}
	// why names the left-out slot of an object that an install lacks.
	why := func(kind, ns, name string) string {
		if o, ok := gone[kpObj{Kind: kind, Namespace: ns, Name: name}.id()]; ok {
			return ", left out with the slot " + o.Slot
		}
		return ""
	}
	for _, d := range all {
		o := kpIDOf(d)
		if have[o.id()] > 1 {
			bad("%s is applied %d times: two writers of one object", o.id(), have[o.id()])
		}
		if s, ok := gone[o.id()]; ok {
			bad("%s of the left-out slot %s is in the install", o.id(), s.Slot)
		}
		for _, ns := range []string{o.Namespace, kpStr(ppGet(d, "spec", "targetNamespace")), kpStr(ppGet(d, "spec", "storageNamespace"))} {
			if s, ok := goneNS[ns]; ok && ns != "" {
				bad("%s lives in the Namespace %s of the left-out slot %s", o.id(), ns, s.Slot)
			}
		}
		if o.Kind == "HelmRelease" || o.Kind == "Kustomization" {
			deps, _ := ppGet(d, "spec", "dependsOn").([]any)
			for _, e := range deps {
				m, _ := e.(map[string]any)
				name, ns := kpStr(m["name"]), kpStr(m["namespace"])
				if ns == "" {
					ns = o.Namespace
				}
				if have[kpObj{Kind: o.Kind, Namespace: ns, Name: name}.id()] == 0 {
					bad("%s depends on %s %s/%s, which this install does not hold%s", o.id(), o.Kind, ns, name, why(o.Kind, ns, name))
				}
			}
		}
		if o.Kind == "HelmRelease" {
			for _, ref := range []any{ppGet(d, "spec", "chart", "spec", "sourceRef"), ppGet(d, "spec", "chartRef")} {
				m, _ := ref.(map[string]any)
				kind, name, ns := kpStr(m["kind"]), kpStr(m["name"]), kpStr(m["namespace"])
				if m == nil || kind == "GitRepository" {
					continue
				}
				if ns == "" {
					ns = o.Namespace
				}
				if have[kpObj{Kind: kind, Namespace: ns, Name: name}.id()] == 0 {
					bad("%s takes its chart from %s %s/%s, which this install does not hold%s", o.id(), kind, ns, name, why(kind, ns, name))
				}
			}
		}
		for _, list := range []any{ppGet(d, "spec", "valuesFrom"), ppGet(d, "spec", "postBuild", "substituteFrom")} {
			refs, _ := list.([]any)
			for _, e := range refs {
				m, _ := e.(map[string]any)
				kind, name := kpStr(m["kind"]), kpStr(m["name"])
				if w := why(kind, o.Namespace, name); w != "" {
					bad("%s reads %s %s/%s%s", o.id(), kind, o.Namespace, name, w)
				}
			}
		}
		problems = append(problems, kpNodePorts(o.id(), d)...)
	}
	sort.Strings(problems)
	return kpUnique(problems)
}

// kpNodePorts finds a node port in any form in an object: the value NodePort
// anywhere, or a key nodePort with a value other than zero or empty.
func kpNodePorts(id string, v any) []string {
	var out []string
	var walk func(at string, v any)
	walk = func(at string, v any) {
		switch x := v.(type) {
		case map[string]any:
			for k, e := range x {
				if strings.EqualFold(k, "nodePort") && kpStr(e) != "0" && kpStr(e) != "" {
					out = append(out, fmt.Sprintf("%s sets %s.%s to %v: a node port", id, at, k, e))
				}
				walk(at+"."+k, e)
			}
		case []any:
			for i, e := range x {
				walk(fmt.Sprintf("%s[%d]", at, i), e)
			}
		case string:
			// The key of the policy that forbids node ports is no node port.
			if strings.Contains(strings.ReplaceAll(x, "forbidNodePortService:", ""), "NodePort") {
				out = append(out, fmt.Sprintf("%s holds %q at %s: a node port", id, x, at))
			}
		}
	}
	walk("", v)
	return out
}

func kpUnique(s []string) []string {
	var out []string
	for i, x := range s {
		if i == 0 || x != s[i-1] {
			out = append(out, x)
		}
	}
	return out
}

// kpLeftOutObjects is the objects of the slots that profile p leaves out.
func kpLeftOutObjects(fsys fs.FS, p kpProfile) ([]kpObj, error) {
	var out []kpObj
	for _, s := range p.Kit {
		if p.Fates[s] != kpLeftOut {
			continue
		}
		objs, err := kpSlotObjects(fsys, s)
		if err != nil {
			return nil, err
		}
		out = append(out, objs...)
	}
	return out, nil
}

// TestKitProfile_DecideEveryCell: the rule of kpDecide in one table, every
// role by every kind by whether the first boot lists the slot. "refuse" is a
// cell the rule does not decide.
func TestKitProfile_DecideEveryCell(t *testing.T) {
	const refuse = kpFate("refuse")
	cp := map[bool]kpFate{false: kpLeftOut, true: refuse}
	want := map[kpRole]map[string]map[bool]kpFate{
		kpNone:         {kpByo: {false: kpKept, true: kpFirstBoot}},
		kpNetwork:      {kpByo: {false: refuse, true: kpFirstBoot}},
		kpControlPlane: {kpByo: cp},
		kpStorage:      {kpByo: cp},
	}
	for _, k := range kpManaged[1:] {
		want[kpNone][k] = map[bool]kpFate{false: kpKept, true: refuse}
		want[kpNetwork][k] = map[bool]kpFate{false: refuse, true: refuse}
		want[kpControlPlane][k] = map[bool]kpFate{false: kpLeftOut, true: refuse}
		want[kpStorage][k] = map[bool]kpFate{false: kpLeftOut, true: refuse}
	}
	for role := range want {
		for _, k := range []string{kpReference, "managed-unknown", ""} {
			want[role][k] = map[bool]kpFate{false: refuse, true: refuse}
		}
	}
	cells := 0
	for role, kinds := range want {
		for kind, fb := range kinds {
			for inFB, w := range fb {
				cells++
				got, err := kpDecide(role, kind, inFB)
				if err != nil {
					got = refuse
				}
				if got != w {
					t.Errorf("role %q, kind %q, first boot %t: %q (err %v); want %q", role, kind, inFB, got, err, w)
				}
			}
		}
	}
	if cells != 4*7*2 {
		t.Errorf("%d cells; want every one of 4 roles by 7 kinds by 2", cells)
	}
	if _, err := kpDecide("a role nobody wrote", kpByo, false); err == nil {
		t.Error("an unknown role is decided; want refused")
	}
}

// TestKitProfile_CommittedIsGenerated: every managed class file has its
// profile, and each committed profile is what this file derives from the
// class file and the kit. With KIT_PROFILE_WRITE=1 it writes the profiles.
func TestKitProfile_CommittedIsGenerated(t *testing.T) {
	tree := kpRead(t)
	problems, profiles, err := kpCommittedProblems(tree, kpRoles)
	if err != nil {
		t.Fatal(err)
	}
	if len(profiles) == 0 {
		t.Fatal("no managed class file: the profiles are proved on nothing")
	}
	for _, p := range profiles {
		for _, s := range p.Kit {
			if p.Fates[s] == kpKept {
				t.Logf("%s: %s kept: no field of the class file decides it", p.Class.Name, s)
			} else {
				t.Logf("%s: %s (field kind %s)", p.Class.Name, kpReason(p, s), p.Class.Kind)
			}
		}
	}
	if os.Getenv(kpGenerateVar) == "1" {
		root := repoRoot(t)
		for _, p := range profiles {
			dir := filepath.Join(root, filepath.FromSlash(p.Dir))
			if err := os.MkdirAll(dir, 0o750); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "kustomization.yaml"), []byte(p.Text), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Logf("wrote %s/kustomization.yaml", p.Dir)
		}
		// What writing cannot settle stays a failure: a class whose profile
		// cannot be derived, and a profile folder of no class.
		if problems, _, err = kpCommittedProblems(kpRead(t), kpRoles); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range problems {
		t.Error(p)
	}
}

// kpBuildProblems compares the build of profile p with its plan: the objects
// of its first boot, built as Flux builds it, and of its kept slot files.
func kpBuildProblems(t *testing.T, tree fstest.MapFS, p kpProfile, docs []map[string]any) []string {
	t.Helper()
	want := map[string]bool{}
	if p.FirstBoot != "" {
		fb, err := ppFluxBuild(ppMem(t, tree), "./"+p.FirstBoot, nil, types.LoadRestrictionsNone)
		if err != nil {
			return []string{fmt.Sprintf("%s: %v", p.FirstBoot, err)}
		}
		for _, d := range fb {
			want[kpIDOf(d).id()] = true
		}
	}
	for _, s := range p.Kit {
		if p.Fates[s] != kpKept {
			continue
		}
		objs, err := kpSlotObjects(tree, s)
		if err != nil {
			return []string{err.Error()}
		}
		for _, o := range objs {
			want[o.id()] = true
		}
	}
	got := map[string]bool{}
	for _, d := range docs {
		got[kpIDOf(d).id()] = true
	}
	var problems []string
	for id := range want {
		if !got[id] {
			problems = append(problems, fmt.Sprintf("%s lacks %s", p.Dir, id))
		}
	}
	for id := range got {
		if !want[id] {
			problems = append(problems, fmt.Sprintf("%s holds %s, which neither its first boot nor a kept slot has", p.Dir, id))
		}
	}
	sort.Strings(problems)
	return problems
}

// TestKitProfile_InstallsAsFlux: each committed profile builds as Flux builds
// it into exactly the objects of its first boot and of its kept slots, holds
// the rules of every install of the kit, leaves nothing of a left-out slot
// behind, and is refused by provider-pack.
func TestKitProfile_InstallsAsFlux(t *testing.T) {
	tree := kpRead(t)
	_, profiles, err := kpCommittedProblems(tree, kpRoles)
	if err != nil {
		t.Fatal(err)
	}
	_, components := ppPackSpec(t)
	for _, p := range profiles {
		docs, err := ppFluxBuild(ppMem(t, tree), "./"+p.Dir, nil, types.LoadRestrictionsNone)
		if err != nil {
			t.Errorf("%s: %v", p.Dir, err)
			continue
		}
		leftOut, err := kpLeftOutObjects(tree, p)
		if err != nil {
			t.Fatal(err)
		}
		if len(leftOut) == 0 {
			t.Errorf("%s leaves out no object: the rules of a left-out slot are proved on nothing", p.Dir)
		}
		for _, problem := range kpInstallProblems([][]map[string]any{docs}, leftOut) {
			t.Errorf("%s: %s", p.Dir, problem)
		}
		for _, problem := range kpBuildProblems(t, tree, p, docs) {
			t.Error(problem)
		}
		if _, err := ppFluxBuild(ppMem(t, tree), "./"+p.Dir, components, types.LoadRestrictionsNone); err == nil || !strings.Contains(err.Error(), "overlay-check") {
			t.Errorf("%s with the components of provider-pack: %v; want the build refused for want of overlay-check", p.Dir, err)
		}
		t.Logf("%s builds %d objects; %d objects of left-out slots are absent", p.Dir, len(docs), len(leftOut))
	}
}

// TestKitProfile_ReferenceInstallsKeepTheSameRules: the rules of
// kpInstallProblems, run on the install of the reference class: the kit (a
// pack's own reduced one where it has one) with
// the overlay of each provider pack, as the Kustomizations bootstrap-kit and
// provider-pack apply them side by side.
func TestKitProfile_ReferenceInstallsKeepTheSameRules(t *testing.T) {
	tree := ppRead(t)
	_, components := ppPackSpec(t)
	kit, err := ppFluxBuild(ppMem(t, tree), "./"+ppKit, nil, types.LoadRestrictionsNone)
	if err != nil {
		t.Fatal(err)
	}
	packs, _ := fs.Glob(tree, ppProviders+"/*/kustomization.yaml")
	if len(packs) == 0 {
		t.Fatal("no provider overlay")
	}
	for _, k := range packs {
		dir := path.Dir(k)
		overlay, err := ppFluxBuild(ppMem(t, tree), "./"+dir, components, types.LoadRestrictionsNone)
		if err != nil {
			t.Errorf("%s: %v", dir, err)
			continue
		}
		vars, err := ppReadDocs(tree, dir+"/variables/provider-variables.yaml")
		if err != nil {
			t.Errorf("%s: %v", dir, err)
			continue
		}
		installed := kit
		own := dir + "/kit"
		if _, err := fs.Stat(tree, own+"/kustomization.yaml"); err == nil {
			// This pack installs a kit of its own, a selection of the slots.
			if installed, err = ppFluxBuild(ppMem(t, tree), "./"+own, nil, types.LoadRestrictionsNone); err != nil {
				t.Errorf("%s: %v", own, err)
				continue
			}
		}
		named := kpNamedByThePack(installed, vars)
		for _, problem := range kpInstallProblems([][]map[string]any{named, overlay}, nil) {
			t.Errorf("the kit with %s: %s", dir, problem)
		}
	}
}

// kpNamedByThePack is docs with the names in spec.dependsOn that a pack's
// variables fill, filled as Flux fills them before it applies the kit.
func kpNamedByThePack(docs, variables []map[string]any) []map[string]any {
	vars := map[string]string{}
	for _, d := range variables {
		data, _ := ppGet(d, "data").(map[string]any)
		for k, v := range data {
			vars[k] = fmt.Sprint(v)
		}
	}
	out := make([]map[string]any, 0, len(docs))
	for _, d := range docs {
		deps, _ := ppGet(d, "spec", "dependsOn").([]any)
		if len(deps) > 0 {
			var named []any
			for _, e := range deps {
				m, _ := e.(map[string]any)
				m = maps.Clone(m)
				m["name"] = pgwSubstitute(kpStr(m["name"]), vars)
				named = append(named, m)
			}
			spec, _ := d["spec"].(map[string]any)
			spec = maps.Clone(spec)
			spec["dependsOn"] = named
			d = maps.Clone(d)
			d["spec"] = spec
		}
		out = append(out, d)
	}
	return out
}

// kpFixture is a small tree: a kit of six slots, a byo class with its first
// boot, and a reference class.
func kpFixture() fstest.MapFS {
	slot := func(name string, deps ...string) string {
		s := "apiVersion: source.toolkit.fluxcd.io/v1\nkind: HelmRepository\nmetadata:\n  name: " + name + "\n  namespace: flux-system\n" +
			"---\napiVersion: helm.toolkit.fluxcd.io/v2\nkind: HelmRelease\nmetadata:\n  name: " + name + "\n  namespace: flux-system\nspec:\n" +
			"  chart:\n    spec:\n      sourceRef:\n        kind: HelmRepository\n        name: " + name + "\n"
		if len(deps) > 0 {
			s += "  dependsOn:\n"
			for _, d := range deps {
				s += "    - name: " + d + "\n"
			}
		}
		return s
	}
	f := func(s string) *fstest.MapFile { return &fstest.MapFile{Data: []byte(s)} }
	return fstest.MapFS{
		ppKit + "/kustomization.yaml": f("apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources:\n" +
			"  - 01-net.yaml\n  - 02-certs.yaml\n  - 03-app.yaml\n  - 55-ccm-source.yaml\n  - 55a-disk-source.yaml\n  - 60-tools.yaml\n"),
		ppKit + "/01-net.yaml":          f(slot("bp-net")),
		ppKit + "/02-certs.yaml":        f(slot("bp-certs", "bp-net")),
		ppKit + "/03-app.yaml":          f(slot("bp-app", "bp-certs")),
		ppKit + "/55-ccm-source.yaml":   f("apiVersion: source.toolkit.fluxcd.io/v1\nkind: HelmRepository\nmetadata:\n  name: bp-ccm\n  namespace: flux-system\n"),
		ppKit + "/55a-disk-source.yaml": f("apiVersion: v1\nkind: Namespace\nmetadata:\n  name: disk\n---\napiVersion: source.toolkit.fluxcd.io/v1\nkind: HelmRepository\nmetadata:\n  name: bp-disk\n  namespace: flux-system\n"),
		ppKit + "/60-tools.yaml":        f(slot("bp-tools")),
		ppProviders + "/demo/cluster-classes/demo-managed/kustomization.yaml": f("apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\n" +
			"resources:\n  - ../../../../bootstrap-kit/01-net.yaml\n  - restart.yaml\n"),
		ppProviders + "/demo/cluster-classes/demo-managed/restart.yaml": f("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: restart\n  namespace: kube-system\n"),
		"infra/providers/demo/cluster-classes/demo-managed.yaml":        f("name: demo-managed\nkind: managed-byo-cilium\nprovider: demo\ndistribution: demo\n"),
		"platform/cluster-classes/reference-demo.yaml":                  f("name: reference-demo\nkind: reference\nprovider: any\ndistribution: k3s\n"),
	}
}

var kpFixtureRoles = map[string]kpRole{
	"01-net.yaml":          kpNetwork,
	"55-ccm-source.yaml":   kpControlPlane,
	"55a-disk-source.yaml": kpStorage,
}

func kpFixtureClass() kpClass {
	return kpClass{File: "infra/providers/demo/cluster-classes/demo-managed.yaml", Name: "demo-managed", Kind: kpByo, Provider: "demo"}
}

func kpCopy(m fstest.MapFS) fstest.MapFS {
	out := fstest.MapFS{}
	for k, v := range m {
		out[k] = &fstest.MapFile{Data: append([]byte(nil), v.Data...)}
	}
	return out
}

func kpRolesWith(extra map[string]kpRole) map[string]kpRole {
	out := map[string]kpRole{}
	for k, v := range kpFixtureRoles {
		out[k] = v
	}
	for k, v := range extra {
		out[k] = v
	}
	return out
}

// TestKitProfile_GeneratorOnAFixture: on a small tree, the profile lists the
// first boot and the kept slots in the kit's order and nothing else, keeps a
// slot that no field decides, and each rule of the generator can fail.
func TestKitProfile_GeneratorOnAFixture(t *testing.T) {
	fx := kpFixture()
	p, err := kpProfileOf(fx, kpFixtureClass(), kpFixtureRoles)
	if err != nil {
		t.Fatal(err)
	}
	var entries []string
	for _, l := range strings.Split(p.Text, "\n") {
		if strings.HasPrefix(l, "  - ") {
			entries = append(entries, strings.TrimPrefix(l, "  - "))
		}
	}
	want := "../../cluster-classes/demo-managed ../../../../bootstrap-kit/02-certs.yaml ../../../../bootstrap-kit/03-app.yaml ../../../../bootstrap-kit/60-tools.yaml"
	if strings.Join(entries, " ") != want {
		t.Errorf("the profile lists %v; want %s", entries, want)
	}
	if p.Fates["60-tools.yaml"] != kpKept || p.Fates["01-net.yaml"] != kpFirstBoot || p.Fates["55-ccm-source.yaml"] != kpLeftOut || p.Fates["55a-disk-source.yaml"] != kpLeftOut {
		t.Errorf("fates %v", p.Fates)
	}
	for _, line := range []string{"#   01-net.yaml (network plug-in): from the first boot",
		"#   55-ccm-source.yaml (control plane and node pools): left out",
		"#   55a-disk-source.yaml (storage class): left out"} {
		if !strings.Contains(p.Text, line+"\n") {
			t.Errorf("the header lacks %q", line)
		}
	}

	// A slot new in the kit that no role names is kept, in the kit's order,
	// which is not the order of the file names.
	fx2 := kpCopy(fx)
	fx2[ppKit+"/kustomization.yaml"] = &fstest.MapFile{Data: []byte(string(fx[ppKit+"/kustomization.yaml"].Data) + "  - 05-new.yaml\n")}
	fx2[ppKit+"/05-new.yaml"] = &fstest.MapFile{Data: []byte("apiVersion: v1\nkind: Namespace\nmetadata:\n  name: new\n")}
	if p2, err := kpProfileOf(fx2, kpFixtureClass(), kpFixtureRoles); err != nil || p2.Fates["05-new.yaml"] != kpKept ||
		!strings.HasSuffix(p2.Text, "bootstrap-kit/03-app.yaml\n  - ../../../../bootstrap-kit/60-tools.yaml\n  - ../../../../bootstrap-kit/05-new.yaml\n") {
		t.Errorf("a new slot: err %v, fate %q; want it kept in the kit's order", err, p2.Fates["05-new.yaml"])
	}

	cases := map[string]struct {
		tree  func(fstest.MapFS)
		class func(*kpClass)
		roles map[string]kpRole
		want  string
	}{
		"kind byo without its first boot": {tree: func(m fstest.MapFS) {
			delete(m, ppProviders+"/demo/cluster-classes/demo-managed/kustomization.yaml")
		}, want: "needs the class's first boot"},
		"a first boot that does not list the network plug-in": {tree: func(m fstest.MapFS) {
			m[ppProviders+"/demo/cluster-classes/demo-managed/kustomization.yaml"] = &fstest.MapFile{Data: []byte("resources:\n  - restart.yaml\n")}
		}, want: "slot 01-net.yaml: kind managed-byo-cilium installs the network plug-in from the class's first boot"},
		"a first boot that lists a slot the kit does not": {tree: func(m fstest.MapFS) {
			m[ppProviders+"/demo/cluster-classes/demo-managed/kustomization.yaml"] = &fstest.MapFile{Data: []byte("resources:\n  - ../../../../bootstrap-kit/01-net.yaml\n  - ../../../../bootstrap-kit/99-other.yaml\n")}
		}, want: "lists 99-other.yaml, which the kit's list does not hold"},
		"a first boot that applies a slot the service runs": {tree: func(m fstest.MapFS) {
			m[ppProviders+"/demo/cluster-classes/demo-managed/kustomization.yaml"] = &fstest.MapFile{Data: []byte("resources:\n  - ../../../../bootstrap-kit/01-net.yaml\n  - ../../../../bootstrap-kit/55a-disk-source.yaml\n")}
		}, want: "slot 55a-disk-source.yaml: the first boot applies a slot of the storage class"},
		"a role for a slot the kit does not list": {roles: kpRolesWith(map[string]kpRole{"77-gone.yaml": kpStorage}), want: "the roles name 77-gone.yaml"},
		"a network plug-in on another managed kind": {class: func(c *kpClass) { c.Kind = "managed-native-cilium" },
			want: "slot 01-net.yaml: a slot of the network plug-in is not decided for kind managed-native-cilium"},
		"a managed class of provider any": {class: func(c *kpClass) { c.Provider = "any" }, want: "belongs to one provider pack"},
		"a class of kind reference":       {class: func(c *kpClass) { c.Kind = kpReference }, want: "has no profile"},
	}
	for name, c := range cases {
		m := kpCopy(fx)
		if c.tree != nil {
			c.tree(m)
		}
		class := kpFixtureClass()
		if c.class != nil {
			c.class(&class)
		}
		roles := c.roles
		if roles == nil {
			roles = kpFixtureRoles
		}
		if _, err := kpProfileOf(m, class, roles); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v; want an error holding %q", name, err, c.want)
		}
	}
}

// TestKitProfile_CommittedOnAFixture: the comparison fails for a missing, a
// stale and an orphan profile, and passes for the written one.
func TestKitProfile_CommittedOnAFixture(t *testing.T) {
	fx := kpFixture()
	p, err := kpProfileOf(fx, kpFixtureClass(), kpFixtureRoles)
	if err != nil {
		t.Fatal(err)
	}
	file := p.Dir + "/kustomization.yaml"
	if file != ppProviders+"/demo/kit-profiles/demo-managed/kustomization.yaml" {
		t.Errorf("the profile lies at %s", file)
	}
	check := func(name string, m fstest.MapFS, want string) {
		t.Helper()
		problems, _, err := kpCommittedProblems(m, kpFixtureRoles)
		got := strings.Join(problems, "; ")
		if err != nil || (want == "" && got != "") || (want != "" && !strings.Contains(got, want)) {
			t.Errorf("%s: %q (err %v); want %q", name, got, err, want)
		}
	}
	check("no profile written", fx, "the profile of infra/providers/demo/cluster-classes/demo-managed.yaml does not exist")
	m := kpCopy(fx)
	m[file] = &fstest.MapFile{Data: []byte(p.Text)}
	check("the written profile", m, "")
	m[file] = &fstest.MapFile{Data: []byte(strings.Replace(p.Text, "  - ../../../../bootstrap-kit/60-tools.yaml\n", "", 1))}
	check("a profile without a kept slot", m, "differs from the profile that infra/providers/demo/cluster-classes/demo-managed.yaml derives")
	m[file] = &fstest.MapFile{Data: []byte(p.Text + "  - ../../../../bootstrap-kit/55-ccm-source.yaml\n")}
	check("a profile with a left-out slot", m, "differs from the profile")
	m[file] = &fstest.MapFile{Data: []byte(p.Text)}
	m[ppProviders+"/demo/kit-profiles/old-class/kustomization.yaml"] = &fstest.MapFile{Data: []byte(p.Text)}
	check("a profile of no class", m, "kit-profiles/old-class/kustomization.yaml is the profile of no managed class file")
	m = kpCopy(fx)
	m[file] = &fstest.MapFile{Data: []byte(p.Text)}
	m["infra/providers/demo/cluster-classes/demo-managed.yaml"] = &fstest.MapFile{Data: []byte("name: demo-managed\nkind: managed-opaque\nprovider: demo\n")}
	check("a class whose kind does not decide a slot", m, "is not decided for kind managed-opaque")
}

// TestKitProfile_InstallRulesCanFail: each rule of kpInstallProblems on a
// fixture install fails with the names it must give, and the fixture's own
// profile passes.
func TestKitProfile_InstallRulesCanFail(t *testing.T) {
	fx := kpFixture()
	p, err := kpProfileOf(fx, kpFixtureClass(), kpFixtureRoles)
	if err != nil {
		t.Fatal(err)
	}
	fx[p.Dir+"/kustomization.yaml"] = &fstest.MapFile{Data: []byte(p.Text)}
	leftOut, err := kpLeftOutObjects(fx, p)
	if err != nil || len(leftOut) != 3 {
		t.Fatalf("left-out objects %v, err %v; want the HelmRepository bp-ccm, the Namespace disk and the HelmRepository bp-disk", leftOut, err)
	}
	build := func(m fstest.MapFS) []map[string]any {
		t.Helper()
		docs, err := ppFluxBuild(ppMem(t, m), "./"+p.Dir, nil, types.LoadRestrictionsNone)
		if err != nil {
			t.Fatal(err)
		}
		return docs
	}
	if got := kpInstallProblems([][]map[string]any{build(fx)}, leftOut); len(got) != 0 {
		t.Errorf("the fixture's profile: %v; want no problem", got)
	}
	app := ppKit + "/03-app.yaml"
	base := string(fx[app].Data)
	cases := map[string]struct{ app, want string }{
		"a kept release that depends on a release of a left-out slot": {base + "    - name: bp-ccm\n",
			"HelmRelease flux-system/bp-app depends on HelmRelease flux-system/bp-ccm, which this install does not hold"},
		"a kept release that takes its chart from a left-out source": {strings.Replace(base, "        name: bp-app\n", "        name: bp-disk\n", 1),
			"takes its chart from HelmRepository flux-system/bp-disk, which this install does not hold, left out with the slot 55a-disk-source.yaml"},
		"a kept release that reads values of a left-out slot": {base + "  valuesFrom:\n    - kind: HelmRepository\n      name: bp-ccm\n",
			"reads HelmRepository flux-system/bp-ccm, left out with the slot 55-ccm-source.yaml"},
		"a kept release installed into a left-out Namespace": {base + "  targetNamespace: disk\n",
			"lives in the Namespace disk of the left-out slot 55a-disk-source.yaml"},
		"a kept release with a node port": {base + "  values:\n    service:\n      type: NodePort\n",
			"holds \"NodePort\" at .spec.values.service.type: a node port"},
		"a kept release that sets a node port": {base + "  values:\n    service:\n      nodePort: 30080\n",
			"sets .spec.values.service.nodePort to 30080: a node port"},
		"a kept slot that holds an object of a left-out slot": {base + "---\napiVersion: v1\nkind: Namespace\nmetadata:\n  name: disk\n",
			"Namespace /disk of the left-out slot 55a-disk-source.yaml is in the install"},
	}
	for name, c := range cases {
		m := kpCopy(fx)
		m[app] = &fstest.MapFile{Data: []byte(c.app)}
		got := strings.Join(kpInstallProblems([][]map[string]any{build(m)}, leftOut), "; ")
		if !strings.Contains(got, c.want) {
			t.Errorf("%s: %q; want a problem holding %q", name, got, c.want)
		}
	}
	m := kpCopy(fx)
	m[app] = &fstest.MapFile{Data: []byte(base + "  values:\n    service:\n      nodePort: 0\n")}
	if got := kpInstallProblems([][]map[string]any{build(m)}, leftOut); len(got) != 0 {
		t.Errorf("node port 0 stated: %v; want no problem", got)
	}
	docs := build(fx)
	if got := strings.Join(kpInstallProblems([][]map[string]any{docs, docs[:1]}, nil), "; "); !strings.Contains(got, "is applied 2 times: two writers of one object") {
		t.Errorf("one object in two parts: %q; want two writers named", got)
	}

	// The build against the plan: equal for the written profile; a profile
	// folder that adds an object, and a build that lacks a kept slot, differ.
	if got := kpBuildProblems(t, fx, p, docs); len(got) != 0 {
		t.Errorf("the fixture's profile against its plan: %v", got)
	}
	m = kpCopy(fx)
	m[p.Dir+"/kustomization.yaml"] = &fstest.MapFile{Data: []byte(p.Text + "  - extra.yaml\n")}
	m[p.Dir+"/extra.yaml"] = &fstest.MapFile{Data: []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: extra\n  namespace: flux-system\n")}
	if got := strings.Join(kpBuildProblems(t, m, p, build(m)), "; "); !strings.Contains(got, "holds ConfigMap flux-system/extra, which neither its first boot nor a kept slot has") {
		t.Errorf("a profile that adds an object: %q", got)
	}
	m = kpCopy(fx)
	m[p.Dir+"/kustomization.yaml"] = &fstest.MapFile{Data: []byte(strings.Replace(p.Text, "  - ../../../../bootstrap-kit/60-tools.yaml\n", "", 1))}
	if got := strings.Join(kpBuildProblems(t, m, p, build(m)), "; "); !strings.Contains(got, "lacks HelmRelease flux-system/bp-tools") {
		t.Errorf("a build without a kept slot: %q", got)
	}
}
