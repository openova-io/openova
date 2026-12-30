// NET-635: one Kustomization owns each object.
//
// Flux applies every Kustomization with the same field manager, so the API
// server sees no conflict when two of them hold the same object: each apply
// removes what the other one wrote. The bootstrap kit and the folder
// sovereign-tls of the provider pack both hold the shared Gateway, with two
// lists of listeners; the live Gateway then flips between them at every
// reconcile, and each flip closes the held connections of all its hosts.
//
// The rule: of the copies of one object exactly one is create-only
// (kustomize.toolkit.fluxcd.io/ssa: IfNotPresent; kustomize-controller skips
// such an object when it exists), and it is the kit's. The other copy is the
// owner, so it must serve every host the create-only copy serves: a host that
// only the first-boot Gateway knows would be lost at the first apply of the
// owner.
package bootstrapkit

import (
	"encoding/json"
	"fmt"
	"path"
	"sort"
	"strings"
	"testing"
	"testing/fstest"

	"sigs.k8s.io/kustomize/api/types"
)

const (
	n635SSA     = "kustomize.toolkit.fluxcd.io/ssa"
	n635Gateway = "Gateway kube-system/cilium-gateway"
)

// n635Kits are the folders a Sovereign's bootstrap-kit Kustomization can build:
// the kit, the profile of each managed cluster class, and a pack's own kit.
func n635Kits(tree fstest.MapFS) []string {
	kits := []string{ppKit}
	for name := range tree {
		dir := path.Dir(name)
		if path.Base(name) != "kustomization.yaml" || !strings.HasPrefix(dir, ppProviders+"/") {
			continue
		}
		if path.Base(dir) == "kit" || path.Base(path.Dir(dir)) == "kit-profiles" || path.Base(path.Dir(dir)) == "cluster-classes" {
			kits = append(kits, dir)
		}
	}
	sort.Strings(kits)
	return kits
}

func n635CreateOnly(d map[string]any) bool {
	v, _ := gtAnnotation(d, n635SSA)
	return v == "IfNotPresent"
}

// n635OwnerProblems builds every kit folder and the folder sovereign-tls of
// every pack as Flux does, and holds the rule for each object both build. It
// also returns the objects found in two builds.
func n635OwnerProblems(t *testing.T, tree fstest.MapFS) ([]string, map[string]bool) {
	t.Helper()
	build := func(dir string) (map[string]map[string]any, error) {
		docs, err := ppFluxBuild(ppMem(t, tree), "./"+dir, nil, types.LoadRestrictionsNone)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", dir, err)
		}
		if len(docs) == 0 {
			return nil, fmt.Errorf("%s builds no object", dir)
		}
		out := map[string]map[string]any{}
		for _, d := range docs {
			// The API group without its version: the same object at two versions is one object.
			group := ""
			if g, _, ok := strings.Cut(fmt.Sprint(d["apiVersion"]), "/"); ok {
				group = g
			}
			out[group+"|"+stID(d)] = d
		}
		return out, nil
	}
	problems, shared := []string{}, map[string]bool{}
	kits := map[string]map[string]map[string]any{}
	for _, dir := range n635Kits(tree) {
		objects, err := build(dir)
		if err != nil {
			problems = append(problems, err.Error())
			continue
		}
		kits[dir] = objects
	}
	packs := stPacks(tree)
	if len(packs) == 0 {
		problems = append(problems, "no provider pack in the tree")
	}
	for _, pack := range packs {
		tls, err := build(ppProviders + "/" + pack + "/sovereign-tls")
		if err != nil {
			problems = append(problems, err.Error())
			continue
		}
		for dir, kit := range kits {
			if strings.HasPrefix(dir, ppProviders+"/") && !strings.HasPrefix(dir, ppProviders+"/"+pack+"/") {
				continue // the kit of another pack
			}
			for key, d := range tls {
				first, both := kit[key]
				if !both {
					continue
				}
				id := stID(d)
				shared[id] = true
				switch kitOnly, tlsOnly := n635CreateOnly(first), n635CreateOnly(d); {
				case kitOnly && tlsOnly:
					problems = append(problems, fmt.Sprintf("%s: %s has no owner: %s and sovereign-tls both only create it", pack, id, dir))
				case !kitOnly && !tlsOnly:
					problems = append(problems, fmt.Sprintf("%s: %s has two owners: %s and sovereign-tls undo each other's apply", pack, id, dir))
				case tlsOnly:
					problems = append(problems, fmt.Sprintf("%s: %s is owned by %s, not by sovereign-tls, which holds the listeners of all zones", pack, id, dir))
				}
			}
		}
	}
	sort.Strings(problems)
	return problems, shared
}

// TestOneOwner_KitAndSovereignTLS: an object of both Kustomizations has one
// owner, sovereign-tls, on every pack.
func TestOneOwner_KitAndSovereignTLS(t *testing.T) {
	problems, shared := n635OwnerProblems(t, ppRead(t))
	for _, p := range problems {
		t.Error(p)
	}
	if !shared[n635Gateway] {
		t.Errorf("the objects of both Kustomizations are %v: %s is not among them, so the rule measured nothing", shared, n635Gateway)
	}
}

// TestOneOwner_RefusesAWrongTree: each rule fails on a tree changed the wrong way.
func TestOneOwner_RefusesAWrongTree(t *testing.T) {
	tree := ppRead(t)
	const slot, own = ppKit + "/01-cilium.yaml", stShared + "/cilium-gateway.yaml"
	const mark = "    " + n635SSA + ": IfNotPresent\n"
	const target = "    " + gtTarget + ": \"${SOVEREIGN_LB_IP:=}\"\n"
	replace := func(m fstest.MapFS, file, old, new string) fstest.MapFS {
		text := string(m[file].Data)
		if n := strings.Count(text, old); n != 1 {
			t.Fatalf("%s holds %q %d times, want once", file, old, n)
		}
		return stChanged(m, file, []byte(strings.Replace(text, old, new, 1)))
	}
	unmarked := replace(tree, slot, mark, "")
	wrong := map[string]struct {
		tree fstest.MapFS
		want string
	}{
		"both apply it":       {unmarked, "aws: " + n635Gateway + " has two owners"},
		"both only create it": {replace(tree, own, target, target+mark), "aws: " + n635Gateway + " has no owner"},
		"the kit owns it":     {replace(unmarked, own, target, target+mark), "aws: " + n635Gateway + " is owned by " + ppKit},
	}
	for name, c := range wrong {
		problems, _ := n635OwnerProblems(t, c.tree)
		if p := strings.Join(problems, "\n"); !strings.Contains(p, c.want) {
			t.Errorf("%s: problems %q; want one naming %q", name, p, c.want)
		}
	}
}

// n635Listeners are the listeners of the shared Gateway in docs, by what tells
// two listeners of one Gateway apart: protocol, port and hostname.
func n635Listeners(t *testing.T, where string, docs []map[string]any) map[string]map[string]any {
	t.Helper()
	out := map[string]map[string]any{}
	names := map[string]bool{}
	for _, d := range docs {
		if stID(d) != n635Gateway {
			continue
		}
		for _, v := range list(dig(d, "spec", "listeners")) {
			l, _ := v.(map[string]any)
			key := fmt.Sprintf("%v %v %v", l["protocol"], l["port"], l["hostname"])
			name := n331Str(l["name"])
			if out[key] != nil || names[name] {
				t.Errorf("%s: listener %s (%s) stands twice: the Gateway refuses it", where, name, key)
			}
			out[key], names[name] = l, true
		}
	}
	if len(out) == 0 {
		t.Fatalf("%s: %s has no listener", where, n635Gateway)
	}
	return out
}

// n635Serves is what a listener gives a host apart from its own name: the
// certificate and the routes it admits.
func n635Serves(t *testing.T, l map[string]any) string {
	t.Helper()
	b, err := json.Marshal(map[string]any{"tls": l["tls"], "allowedRoutes": l["allowedRoutes"]})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// n635Lost are the listeners of the first-boot copy that the owner lacks or
// serves in another way.
func n635Lost(t *testing.T, first, owner map[string]map[string]any) []string {
	t.Helper()
	var lost []string
	for key, l := range first {
		switch o := owner[key]; {
		case o == nil:
			lost = append(lost, fmt.Sprintf("listener %v (%s) is only in the first-boot copy: the host is lost when sovereign-tls applies", l["name"], key))
		case n635Serves(t, l) != n635Serves(t, o):
			lost = append(lost, fmt.Sprintf("listener %v (%s) serves %s in the first-boot copy and %s in sovereign-tls", l["name"], key, n635Serves(t, l), n635Serves(t, o)))
		}
	}
	sort.Strings(lost)
	return lost
}

// TestOneOwner_ServesEveryHostOfTheFirstBoot: in every layout of zones the
// owner's list holds each listener of the first-boot copy, with the same
// certificate and the same admission; the certificate names the bare host and
// the wildcard.
func TestOneOwner_ServesEveryHostOfTheFirstBoot(t *testing.T) {
	root := repoRoot(t)
	layouts := []struct {
		name  string
		zones []map[string]string
	}{
		{"no zone given", nil},
		{"one zone", []map[string]string{{"name": n331FQDN, "role": "primary"}}},
		{"own zone and an Organization pool",
			[]map[string]string{{"name": n331FQDN, "role": "primary"}, {"name": "omani.homes", "role": "org-pool"}}},
		{"under a parent zone", []map[string]string{{"name": "omani.works", "role": "primary"}}},
	}
	for _, lay := range layouts {
		for _, moved := range []bool{false, true} {
			name, pack := lay.name, n331Pack{httpPort: "80", httpsPort: "443"}
			if moved { // a firewall holds 80 and 443, the Gateway sits behind it
				name, pack.sharedHTTP, pack.sharedHTTPS = name+", ports moved", 18080, 18443
			}
			t.Run(name, func(t *testing.T) {
				vars := n331Vars(t, root, lay.zones, pack)
				if moved {
					vars["SOVEREIGN_GATEWAY_HTTP_PORT"], vars["SOVEREIGN_GATEWAY_HTTPS_PORT"] = "18080", "18443"
				}
				docs := n331Tree(t, root, vars)
				first := n635Listeners(t, "slot 01", n623Slot(t, root, vars))
				owner := n635Listeners(t, "sovereign-tls", docs)
				for _, l := range n635Lost(t, first, owner) {
					t.Error(l)
				}

				port := vars["SOVEREIGN_GATEWAY_HTTPS_PORT"]
				if port == "" {
					port = "443"
				}
				apex := owner["HTTPS "+port+" "+n331FQDN]
				if apex == nil {
					t.Fatalf("sovereign-tls has no https listener for the bare host %s", n331FQDN)
				}
				secret := n331Str(dig(list(dig(apex, "tls", "certificateRefs"))[0], "name"))
				names := map[string]bool{}
				for _, d := range docs {
					if d["kind"] == "Certificate" && n331Str(dig(d, "spec", "secretName")) == secret {
						for _, n := range list(dig(d, "spec", "dnsNames")) {
							names[n331Str(n)] = true
						}
					}
				}
				if !names[n331FQDN] || !names["*."+n331FQDN] {
					t.Errorf("the certificate of Secret %s names %v; want the bare host and its wildcard", secret, names)
				}

				// The rule can fail: an owner without one listener of the first boot is refused.
				for key := range first {
					less := map[string]map[string]any{}
					for k, l := range owner {
						if k != key {
							less[k] = l
						}
					}
					if p := strings.Join(n635Lost(t, first, less), "\n"); !strings.Contains(p, key+") is only in the first-boot copy") {
						t.Errorf("without %s the rule finds %q", key, p)
					}
				}
			})
		}
	}
}
