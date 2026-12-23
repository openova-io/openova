package suite

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check CLD-G01, provider pack and bootstrap kit Ready in every region. The
// releases that only one cloud runs are the release parts of slot files of
// the kit, listed by the overlay of their provider pack
// (clusters/_template/providers/<pack>/kustomization.yaml) and applied by the
// Flux Kustomization provider-pack, or by variables/kustomization.yaml beside
// it and applied by provider-variables in front of the kit; no release of the
// kit is turned off by a flag that names a cloud (CLD-144). In every region,
// primary first:
//
//  1. The Kustomizations flux-system/provider-pack and flux-system/
//     bootstrap-kit exist, are Ready=True and have applied their current
//     generation (status.observedGeneration equals metadata.generation), and
//     every HelmRelease that provider-pack or provider-variables applied (label
//     kustomize.toolkit.fluxcd.io/name) is Ready=True:
//     provider-pack does not wait, so its own Ready says only that it applied.
//  2. No suspended HelmRelease (spec.suspend true) is suspended by a
//     provider-named flag, and none is a release of an overlay: a release of
//     an overlay is always on, so a suspended one was left by an older
//     revision. The flags of a release are the substitutions ${NAME...} of
//     the spec.suspend line of the HelmRelease of that namespace and name in
//     the files below clusters/_template of cc.RepoRoot. A flag is
//     provider-named when one of its words (split at "_", lower case) is the
//     name of a provider pack or one of the spec.leakTokens of its
//     infra/providers/<pack>/pack.yaml: a whole word, never a part of one. A
//     release suspended by a flag of the region role (SECONDARY_HR_SUSPEND) or
//     by a literal passes; so does a suspended release the kit does not hold
//     (an Application of an Organization: another namespace or name).
//
// A list the check cannot read fails the step that needs it, and a kit with
// no HelmRelease, packs without leak tokens or an overlay entry that cannot be
// read fail step 2: an absent value is never read as a pass.
const cldG01ID = "CLD-G01"

const (
	cldG01Ks      = "kustomizations.kustomize.toolkit.fluxcd.io"
	cldG01HR      = "helmreleases.helm.toolkit.fluxcd.io"
	cldG01Tree    = "clusters/_template"
	cldG01Overlay = "provider-pack"
	cldG01Early   = "provider-variables"
	cldG01Owner   = "kustomize.toolkit.fluxcd.io/name"
)

// cldG01Kustomizations are the Kustomizations step 1 asserts, in this order.
var cldG01Kustomizations = []string{cldG01Overlay, "bootstrap-kit"}

// cldG01FlagRe matches the name of each substitution of a spec.suspend value.
var cldG01FlagRe = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)`)

// cldG01Flag is one substitution of a suspend line and whether it names a
// provider.
type cldG01Flag struct {
	name  string
	named bool
}

// cldG01Kit is what step 2 reads from the checkout: by "namespace/name" of
// a HelmRelease, the flags of its suspend line (a release with no suspend
// line has an empty list) and the pack whose overlay lists it.
type cldG01Kit struct {
	flags   map[string][]cldG01Flag
	overlay map[string]string
}

type cldG01Check struct {
	get func(kube.Region, context.Context, string, string, ...string) ([]kube.Object, error)
}

func init() { RegisterCheck(cldG01Check{get: kube.Region.GetList}) }

func (cldG01Check) ID() string { return cldG01ID }

func (c cldG01Check) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	if len(cc.Regions) == 0 {
		return errors.New("the run has no region")
	}
	kit, kitErr := cldG01ReadKit(cc.RepoRoot)
	n := 0
	for _, region := range cc.Regions {
		n++
		checkStep(rec, cldG01ID, n, "the Kustomizations provider-pack and bootstrap-kit of region "+region.ID+" are Ready at their current generation, and so is every release provider-pack applied", func(ev Evidence) error {
			ks, err := c.get(region, ctx, cldG01Ks, "flux-system")
			if err != nil {
				return err
			}
			hrs, err := c.get(region, ctx, cldG01HR, "flux-system")
			if err != nil {
				return err
			}
			return cldG01Ready(region.ID, ks, hrs, ev)
		})
		n++
		checkStep(rec, cldG01ID, n, "no HelmRelease of region "+region.ID+" is suspended by a provider-named flag or is a suspended release of an overlay", func(ev Evidence) error {
			if kitErr != nil {
				return kitErr
			}
			hrs, err := c.get(region, ctx, cldG01HR, "")
			if err != nil {
				return err
			}
			return cldG01Suspended(region.ID, hrs, kit, ev)
		})
	}
	return nil
}

// cldG01Ready judges step 1 on the Kustomizations and the HelmReleases of
// flux-system.
func cldG01Ready(region string, ks, hrs []kube.Object, ev Evidence) error {
	byName := map[string]kube.Object{}
	for _, k := range ks {
		byName[k.Name()] = k
	}
	seen, faults := map[string]string{}, []string{}
	for _, name := range cldG01Kustomizations {
		k, ok := byName[name]
		if !ok {
			faults = append(faults, "no Kustomization flux-system/"+name)
			continue
		}
		ready, reason, _, _ := k.Condition("Ready")
		seen[name] = fmt.Sprintf("Ready=%s generation %d observed %d revision %s", ready, k.Int("metadata", "generation"), k.Int("status", "observedGeneration"), k.Str("status", "lastAppliedRevision"))
		switch {
		case ready != "True":
			faults = append(faults, fmt.Sprintf("%s is not Ready (Ready=%q, %s)", name, ready, reason))
		case k.Int("metadata", "generation") == 0 || k.Int("status", "observedGeneration") != k.Int("metadata", "generation"):
			faults = append(faults, fmt.Sprintf("%s has not applied its generation %d (observed %d)", name, k.Int("metadata", "generation"), k.Int("status", "observedGeneration")))
		}
	}
	applied := []string{}
	for _, hr := range hrs {
		owner, _ := hr.Get("metadata", "labels", cldG01Owner).(string)
		if owner != cldG01Overlay && owner != cldG01Early {
			continue
		}
		ready, reason, _, _ := hr.Condition("Ready")
		applied = append(applied, hr.Name()+" Ready="+ready)
		if ready != "True" {
			faults = append(faults, fmt.Sprintf("the release %s that %s applied is not Ready (Ready=%q, %s)", hr.Name(), owner, ready, reason))
		}
	}
	sort.Strings(applied)
	ev["kustomizations"], ev["releases_of_the_overlay"] = seen, applied
	if len(faults) > 0 {
		return fmt.Errorf("region %s: %s", region, strings.Join(faults, "; "))
	}
	return nil
}

// cldG01Suspended judges step 2: hrs are the HelmReleases of the region in
// every namespace.
func cldG01Suspended(region string, hrs []kube.Object, kit cldG01Kit, ev Evidence) error {
	suspended, faults := map[string]string{}, []string{}
	for _, hr := range hrs {
		if on, _ := hr.Get("spec", "suspend").(bool); !on {
			continue
		}
		id := hr.Namespace() + "/" + hr.Name()
		flags, inKit := kit.flags[id]
		var named, role []string
		for _, f := range flags {
			if f.named {
				named = append(named, f.name)
			} else {
				role = append(role, f.name)
			}
		}
		pack, ofOverlay := kit.overlay[id]
		switch {
		case len(named) > 0:
			suspended[id] = "by the provider-named flag " + strings.Join(named, ", ")
			faults = append(faults, id+" by "+strings.Join(named, ", "))
		case ofOverlay:
			suspended[id] = "a release of the overlay of " + pack + ", which is always on"
			faults = append(faults, id+" is a release of the overlay of "+pack)
		case len(role) > 0:
			suspended[id] = "by the flag " + strings.Join(role, ", ") + ", which names no provider"
		case inKit:
			suspended[id] = "by a literal of the kit"
		default:
			suspended[id] = "not a release of the kit"
		}
	}
	sort.Strings(faults)
	ev["helmreleases"], ev["suspended"] = len(hrs), suspended
	if len(hrs) == 0 {
		return fmt.Errorf("region %s lists no HelmRelease", region)
	}
	if len(faults) > 0 {
		return fmt.Errorf("region %s: suspended HelmReleases that a provider turns off: %v", region, faults)
	}
	return nil
}

// cldG01ReadKit reads the kit and the overlays of root.
func cldG01ReadKit(root string) (cldG01Kit, error) {
	kit := cldG01Kit{flags: map[string][]cldG01Flag{}, overlay: map[string]string{}}
	if root == "" {
		return kit, errors.New("the run has no checkout of the candidate commit to read the kit from")
	}
	words, err := cldG01ProviderWords(root)
	if err != nil {
		return kit, err
	}
	files, err := cldG01KitFiles(filepath.Join(root, cldG01Tree))
	if err != nil {
		return kit, err
	}
	for _, f := range files {
		docs, err := cldG01Releases(f)
		if err != nil {
			return kit, err
		}
		// A release may be written in more than one file (a patch, a pack's
		// reduced kit): its flags are those of every file, each once.
		for _, d := range docs {
			flags, seen := kit.flags[d.id], map[string]bool{}
			if flags == nil {
				flags = []cldG01Flag{}
			}
			for _, f := range flags {
				seen[f.name] = true
			}
			for _, m := range cldG01FlagRe.FindAllStringSubmatch(d.suspend, -1) {
				if !seen[m[1]] {
					seen[m[1]] = true
					flags = append(flags, cldG01Flag{name: m[1], named: cldG01Named(m[1], words)})
				}
			}
			kit.flags[d.id] = flags
		}
	}
	if len(kit.flags) == 0 {
		return kit, fmt.Errorf("the kit %s holds no HelmRelease", cldG01Tree)
	}
	overlays, err := filepath.Glob(filepath.Join(root, cldG01Tree, "providers", "*", "kustomization.yaml"))
	if err != nil {
		return kit, err
	}
	// A pack's variables/ folder is the part of its overlay that is applied in
	// front of the kit.
	early, err := filepath.Glob(filepath.Join(root, cldG01Tree, "providers", "*", "variables", "kustomization.yaml"))
	if err != nil {
		return kit, err
	}
	for _, o := range append(overlays, early...) {
		pack := filepath.Base(strings.TrimSuffix(filepath.Dir(o), string(filepath.Separator)+"variables"))
		entries, err := cldG01Resources(o)
		if err != nil {
			return kit, err
		}
		// A folder entry is a Kustomization of its own (the AWS overlay's
		// sources/ lists the source parts of its slots): its entries are
		// read as entries of the overlay.
		var files []string
		for _, e := range entries {
			p := filepath.Join(filepath.Dir(o), filepath.FromSlash(e))
			st, err := os.Stat(p)
			if err != nil || !st.IsDir() {
				files = append(files, p)
				continue
			}
			sub, err := cldG01Resources(filepath.Join(p, "kustomization.yaml"))
			if err != nil {
				return kit, fmt.Errorf("an entry of the overlay %s: %w", o, err)
			}
			for _, s := range sub {
				files = append(files, filepath.Join(p, filepath.FromSlash(s)))
			}
		}
		for _, f := range files {
			docs, err := cldG01Releases(f)
			if err != nil {
				return kit, fmt.Errorf("an entry of the overlay %s: %w", o, err)
			}
			for _, d := range docs {
				kit.overlay[d.id] = pack
			}
		}
	}
	return kit, nil
}

// cldG01Named reports whether one word of flag equals a provider word.
func cldG01Named(flag string, words map[string]bool) bool {
	for _, w := range strings.Split(strings.ToLower(flag), "_") {
		if words[w] {
			return true
		}
	}
	return false
}

// cldG01ProviderWords returns the name and the spec.leakTokens of every
// provider pack, infra/providers/<pack>/pack.yaml. The tokens are a flow
// list on one line, as every pack writes them; a pack without one is an
// error.
func cldG01ProviderWords(root string) (map[string]bool, error) {
	packs, err := filepath.Glob(filepath.Join(root, "infra", "providers", "*", "pack.yaml"))
	if err != nil {
		return nil, err
	}
	words := map[string]bool{}
	for _, p := range packs {
		b, err := os.ReadFile(filepath.Clean(p))
		if err != nil {
			return nil, err
		}
		tokens := ""
		for _, line := range strings.Split(string(b), "\n") {
			if t, ok := strings.CutPrefix(strings.TrimSpace(line), "leakTokens:"); ok {
				tokens = strings.TrimSpace(t)
			}
		}
		if !strings.HasPrefix(tokens, "[") || !strings.HasSuffix(tokens, "]") || len(tokens) < 3 {
			return nil, fmt.Errorf("%s has no spec.leakTokens list on one line", p)
		}
		words[filepath.Base(filepath.Dir(p))] = true
		for _, t := range strings.Split(strings.Trim(tokens, "[]"), ",") {
			if t = strings.ToLower(strings.TrimSpace(t)); t != "" {
				words[t] = true
			}
		}
	}
	if len(packs) == 0 {
		return nil, fmt.Errorf("%s holds no provider pack", filepath.Join(root, "infra", "providers"))
	}
	return words, nil
}

// cldG01KitFiles returns every *.yaml file below dir.
func cldG01KitFiles(dir string) ([]string, error) {
	var files []string
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(p, ".yaml") {
			files = append(files, p)
		}
		return err
	})
	return files, err
}

// cldG01Resources returns the entries of the top-level resources list of a
// kustomization.yaml: the "  - " lines below "resources:", up to the next
// top-level key. Comment lines are not entries.
func cldG01Resources(file string) ([]string, error) {
	b, err := os.ReadFile(filepath.Clean(file))
	if err != nil {
		return nil, err
	}
	var out []string
	in := false
	for _, line := range strings.Split(strings.ReplaceAll(string(b), "\r\n", "\n"), "\n") {
		switch {
		case line == "" || strings.HasPrefix(strings.TrimSpace(line), "#"):
		case line[0] != ' ' && line[0] != '-':
			in = strings.HasPrefix(line, "resources:")
		case in && strings.HasPrefix(line, "  - "):
			out = append(out, strings.Trim(strings.TrimSpace(strings.TrimPrefix(line, "  - ")), `"'`))
		}
	}
	return out, nil
}

// cldG01Rel is one HelmRelease document of a file.
type cldG01Rel struct{ id, suspend string }

// cldG01Releases returns every HelmRelease document of the file: its
// "namespace/name" and the value of its spec.suspend line ("" when it has
// none). The kit writes every document in one layout: "---" between
// documents, "kind:", "metadata:" and "spec:" at column 0, and their fields
// two spaces in.
func cldG01Releases(file string) ([]cldG01Rel, error) {
	b, err := os.ReadFile(filepath.Clean(file))
	if err != nil {
		return nil, err
	}
	var out []cldG01Rel
	var kind, name, namespace, suspend, section string
	flush := func() {
		if kind == "HelmRelease" && name != "" {
			out = append(out, cldG01Rel{id: namespace + "/" + name, suspend: suspend})
		}
		kind, name, namespace, suspend, section = "", "", "", "", ""
	}
	for _, line := range strings.Split(strings.ReplaceAll(string(b), "\r\n", "\n"), "\n") {
		switch {
		case line == "---":
			flush()
		case strings.HasPrefix(line, "kind: "):
			kind = strings.TrimSpace(strings.TrimPrefix(line, "kind: "))
		case line != "" && line[0] != ' ' && line[0] != '#':
			section = strings.TrimSuffix(strings.Fields(line)[0], ":")
		case section == "metadata" && strings.HasPrefix(line, "  name: "):
			name = cldG01Value(strings.TrimPrefix(line, "  name: "))
		case section == "metadata" && strings.HasPrefix(line, "  namespace: "):
			namespace = cldG01Value(strings.TrimPrefix(line, "  namespace: "))
		case section == "spec" && strings.HasPrefix(line, "  suspend: "):
			suspend = cldG01Value(strings.TrimPrefix(line, "  suspend: "))
		}
	}
	flush()
	return out, nil
}

// cldG01Value is the value of a "key: value" line without a trailing comment
// (the placement writer appends one to metadata.namespace) and quotes.
func cldG01Value(s string) string {
	if i := strings.Index(s, " #"); i >= 0 {
		s = s[:i]
	}
	return strings.Trim(strings.TrimSpace(s), `"'`)
}
