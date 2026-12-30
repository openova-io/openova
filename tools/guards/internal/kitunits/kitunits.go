// Package kitunits lists the kits of the tree with the values each pack applies them at.
package kitunits

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

const (
	// SharedKit is the kit every pack applies unless it has its own.
	SharedKit = "clusters/_template/bootstrap-kit/kustomization.yaml"
	// packKit is the kit of one pack, the path its bootstrap-kit Kustomization
	// is patched to; %s is the pack's folder name.
	packKit = "clusters/_template/providers/%s/kit/kustomization.yaml"
	// packVariables is the ConfigMap provider-variables of a pack, which the kit's
	// Kustomizations read before the installation's own values; packOverlay lists
	// the releases that only this pack runs (the Kustomization provider-pack).
	packVariables = "clusters/_template/providers/%s/variables/provider-variables.yaml"
	packOverlay   = "clusters/_template/providers/%s/kustomization.yaml"
	// BaseVars is the value set every kit check renders with; SecondaryVars is
	// laid over it for a region of a two-region install.
	BaseVars      = "tests/fixtures/variables/today.env"
	SecondaryVars = "tests/fixtures/variables/two-region-secondary.env"
)

// Unit is one kit judged at one pack's values in one region role.
type Unit struct {
	Kit, Pack, Role string
	Vars            []string // value files, later files win
	// Overlay is the pack's kustomization of its own releases, applied beside
	// the kit; empty when the pack has none.
	Overlay string
}

func (u Unit) String() string {
	pack := "pack " + u.Pack
	if u.Pack == "" {
		pack = "no pack, the base values"
	}
	return fmt.Sprintf("%s (%s, %s)", u.Kit, pack, u.Role)
}

var (
	// KEY: "value" of a provider-substitutes.yaml.tftpl.
	reYAMLEntry = regexp.MustCompile(`^([A-Z][A-Z0-9_]*):\s*"([^"]*)"\s*$`)
	// KEY: "value" of the data of a provider-variables.yaml.
	reDataEntry = regexp.MustCompile(`^\s+([A-Z][A-Z0-9_]*):\s*"([^"]*)"\s*$`)
	// KEY = "value" inside the block pack_substitutes of a main.tf.
	reHCLEntry = regexp.MustCompile(`^\s*"?([A-Z][A-Z0-9_]*)"?\s*=\s*"([^"]*)"\s*$`)
	reHCLBlock = regexp.MustCompile(`^\s*pack_substitutes\s*=`)
)

// Plan lists the units of a tree: for each pack (a folder infra/providers/<p>
// with a pack.yaml) the kit it applies at its values, and each kit that no
// pack applies at the base values alone; each in the roles primary and
// secondary. The packs' value files are written into work.
func Plan(root, work string) ([]Unit, error) {
	for _, v := range []string{BaseVars, SecondaryVars} {
		if st, err := os.Stat(filepath.Join(root, v)); err != nil || !st.Mode().IsRegular() {
			return nil, fmt.Errorf("the value set %s is not a file of the tree", v)
		}
	}
	if st, err := os.Stat(filepath.Join(root, SharedKit)); err != nil || !st.Mode().IsRegular() {
		return nil, fmt.Errorf("the shared kit %s is not a file of the tree", SharedKit)
	}
	kits := []string{SharedKit}
	own, err := filepath.Glob(filepath.Join(root, fmt.Sprintf(packKit, "*")))
	if err != nil {
		return nil, err
	}
	for _, k := range own {
		rel, err := filepath.Rel(root, k)
		if err != nil {
			return nil, err
		}
		kits = append(kits, filepath.ToSlash(rel))
	}
	sort.Strings(kits[1:])
	packs, err := filepath.Glob(filepath.Join(root, "infra", "providers", "*", "pack.yaml"))
	if err != nil {
		return nil, err
	}
	sort.Strings(packs)
	applied := map[string]bool{}
	var out []Unit
	add := func(kit, pack, file, overlay string) {
		applied[kit] = true
		for _, role := range []string{"primary", "secondary"} {
			vars := []string{filepath.Join(root, BaseVars)}
			if role == "secondary" {
				vars = append(vars, filepath.Join(root, SecondaryVars))
			}
			if file != "" {
				vars = append(vars, file)
			}
			out = append(out, Unit{Kit: kit, Pack: pack, Role: role, Vars: vars, Overlay: overlay})
		}
	}
	for _, p := range packs {
		name := filepath.Base(filepath.Dir(p))
		if strings.HasPrefix(name, "_") {
			continue
		}
		kit := SharedKit
		if st, err := os.Stat(filepath.Join(root, fmt.Sprintf(packKit, name))); err == nil && st.Mode().IsRegular() {
			kit = fmt.Sprintf(packKit, name)
		}
		entries, err := PackSubstitutes(filepath.Join(root, "infra", "providers", name))
		if err != nil {
			return nil, err
		}
		// The pack's constants first: a key of the installation's values, for which
		// the substitutes stand, wins.
		constants, err := yamlEntries(filepath.Join(root, fmt.Sprintf(packVariables, name)), reDataEntry)
		if err != nil {
			return nil, err
		}
		entries = append(constants, entries...)
		overlay := fmt.Sprintf(packOverlay, name)
		if st, err := os.Stat(filepath.Join(root, overlay)); err != nil || !st.Mode().IsRegular() {
			overlay = ""
		}
		file := ""
		if len(entries) > 0 {
			file = filepath.Join(work, "pack-"+name+".env")
			if err := os.WriteFile(file, []byte(strings.Join(entries, "\n")+"\n"), 0o600); err != nil {
				return nil, err
			}
		}
		add(kit, name, file, overlay)
	}
	for _, k := range kits {
		if !applied[k] {
			add(k, "", "", "")
		}
	}
	return out, nil
}

// yamlEntries reads the literal entries KEY: "value" of a file, KEY=value each;
// none when the file is not there.
func yamlEntries(path string, entry *regexp.Regexp) ([]string, error) {
	b, err := os.ReadFile(path) // #nosec G304 -- a file of the tree
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []string
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		if m := entry.FindStringSubmatch(sc.Text()); m != nil && literal(m[2]) {
			out = append(out, m[1]+"="+m[2])
		}
	}
	return out, sc.Err()
}

// PackSubstitutes reads the literal substitutes of one pack, KEY=value each:
// the entries KEY: "value" of its provider-substitutes.yaml.tftpl, then the
// entries KEY = "value" of the block pack_substitutes of its main.tf (a later
// entry of a key wins). A value the pack computes (one that holds ${ or %{, or
// is not a quoted string) is left out, so the base value stands for it.
func PackSubstitutes(dir string) ([]string, error) {
	out, err := yamlEntries(filepath.Join(dir, "provider-substitutes.yaml.tftpl"), reYAMLEntry)
	if err != nil {
		return nil, err
	}
	b, err := os.ReadFile(filepath.Join(dir, "main.tf")) // #nosec G304 -- a file of the tree
	switch {
	case err == nil:
		in, opened, depth := false, false, 0
		sc := bufio.NewScanner(bytes.NewReader(b))
		for sc.Scan() {
			line := sc.Text()
			if !in {
				if !reHCLBlock.MatchString(line) {
					continue
				}
				in, opened, depth = true, false, 0
			}
			if m := reHCLEntry.FindStringSubmatch(line); m != nil && literal(m[2]) {
				out = append(out, m[1]+"="+m[2])
			}
			opened = opened || strings.Contains(line, "{")
			depth += strings.Count(line, "{") - strings.Count(line, "}")
			if opened && depth <= 0 {
				in = false
			}
		}
	case !errors.Is(err, fs.ErrNotExist):
		return nil, err
	}
	return out, nil
}

func literal(v string) bool { return !strings.Contains(v, "${") && !strings.Contains(v, "%{") }
