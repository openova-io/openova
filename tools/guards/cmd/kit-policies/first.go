package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// firstDir is the folder Flux builds before the kit: the bootstrap Secrets, and
// the Kustomization of the step that brings Flux forward.
const firstDir = "clusters/_template/bootstrap-secrets"

var seedName = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

// renderFirst returns the objects of firstDir, and of the folder each Flux
// Kustomization in it applies with the images it pins, as one more release.
func (e *env) renderFirst() (release, error) {
	r := release{file: "../bootstrap-secrets", name: "bootstrap-secrets", namespace: "flux-system", chart: firstDir, target: "flux-system"}
	objects, err := e.folder(firstDir, nil)
	if err != nil {
		return release{}, err
	}
	r.objects = objects
	for _, o := range objects {
		if str(o["kind"]) != "Kustomization" || !strings.HasPrefix(str(o["apiVersion"]), "kustomize.toolkit.fluxcd.io/") {
			continue
		}
		below, err := e.folder(str(dig(o, "spec", "path")), dig(o, "spec", "images"))
		if err != nil {
			return release{}, fmt.Errorf("the Kustomization %s: %v", str(dig(o, "metadata", "name")), err)
		}
		r.objects = append(r.objects, below...)
	}
	return r, nil
}

// folder builds dir of the tree as Flux does, with images as its image pins.
// The names it takes from the seed of first boot have no value here: each gets
// one word in base64, the form the seed holds every value in.
func (e *env) folder(dir string, images any) ([]obj, error) {
	dir = filepath.Clean(dir)
	if !filepath.IsLocal(dir) || dir == "." {
		return nil, fmt.Errorf("the path %q is no folder of the tree", dir)
	}
	// kustomize takes a folder by a relative path only, seen from the real one.
	over, err := os.MkdirTemp(e.work, "folder-")
	if err != nil {
		return nil, err
	}
	if over, err = filepath.EvalSymlinks(over); err != nil {
		return nil, err
	}
	root, err := filepath.Abs(e.root)
	if err != nil {
		return nil, err
	}
	if root, err = filepath.EvalSymlinks(root); err != nil {
		return nil, err
	}
	rel, err := filepath.Rel(over, filepath.Join(root, dir))
	if err != nil {
		return nil, err
	}
	kust := obj{"apiVersion": "kustomize.config.k8s.io/v1beta1", "kind": "Kustomization", "resources": []string{rel}}
	if images != nil {
		kust["images"] = images
	}
	b, err := json.Marshal(kust)
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(over, "kustomization.yaml"), b, 0o600); err != nil {
		return nil, err
	}
	built, err := e.cmd(nil, "", nil, "kubectl", "kustomize", "--load-restrictor=LoadRestrictionsNone", over)
	if err != nil {
		return nil, fmt.Errorf("%s: %v", dir, err)
	}
	var seed strings.Builder
	for _, m := range seedName.FindAllStringSubmatch(string(built), -1) {
		seed.WriteString(m[1] + "=c2VlZA==\n")
	}
	path := filepath.Join(over, "seed.env")
	if err := os.WriteFile(path, []byte(seed.String()), 0o600); err != nil {
		return nil, err
	}
	args := []string{"subst", "-vars", path}
	for _, v := range e.vars {
		args = append(args, "-vars", v)
	}
	sub, err := e.cmd(built, "", nil, e.imagePath, args...)
	if err != nil {
		return nil, fmt.Errorf("%s: %v", dir, err)
	}
	return e.objects(sub)
}
