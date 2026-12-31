package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"sort"
)

// gatewayDir holds the Gateways of the kit and the route of the kit that no
// chart renders. Flux applies them as the Kustomization sovereign-tls, with the
// ConfigMap gatewayVars of the kit's render as a source of its variables.
const (
	gatewayDir  = "clusters/_template/sovereign-tls"
	gatewayVars = "sovereign-tls-vars"
)

// gatewayFiles are the files of gatewayDir with a Gateway or a route.
var gatewayFiles = []string{"cilium-gateway.yaml", "cilium-gateway-console.yaml", "console-http-redirect.yaml"}

// renderGateways returns the Gateways of the kit, substituted as Flux does it,
// as one more release: the policy route-host-ownership (SEC-648) reads the
// owner of a host from their listeners, so without them no route of the kit can
// be judged. ok is false when the render holds no ConfigMap gatewayVars: a kit
// without listeners has no Gateway either.
func (e *env) renderGateways(releases []release) (r release, ok bool, err error) {
	var data obj
	for _, rel := range releases {
		for _, o := range rel.objects {
			if str(o["kind"]) == "ConfigMap" && str(dig(o, "metadata", "name")) == gatewayVars {
				data, _ = o["data"].(obj)
			}
		}
	}
	if len(data) == 0 {
		return release{}, false, nil
	}
	var b bytes.Buffer
	for k, v := range data {
		fmt.Fprintf(&b, "%s=%s\n", k, str(v))
	}
	lines := bytes.SplitAfter(b.Bytes(), []byte("\n"))
	sort.Slice(lines, func(i, j int) bool { return bytes.Compare(lines[i], lines[j]) < 0 })
	path := filepath.Join(e.work, "gateway.env")
	if err := os.WriteFile(path, bytes.Join(lines, nil), 0o600); err != nil {
		return release{}, false, err
	}
	args := []string{"subst"}
	for _, v := range append(append([]string{}, e.vars...), path) {
		args = append(args, "-vars", v)
	}
	r = release{file: "../sovereign-tls", name: "sovereign-tls", namespace: "flux-system", chart: gatewayDir, target: "kube-system"}
	for _, f := range gatewayFiles {
		text, err := e.cmd(nil, "", nil, "yq", `... comments=""`, filepath.Join(e.root, gatewayDir, f))
		if err != nil {
			return release{}, false, fmt.Errorf("%s/%s: %v", gatewayDir, f, err)
		}
		sub, err := e.cmd(text, "", nil, e.imagePath, args...)
		if err != nil {
			return release{}, false, fmt.Errorf("%s/%s: %v", gatewayDir, f, err)
		}
		objects, err := e.objects(sub)
		if err != nil {
			return release{}, false, fmt.Errorf("%s/%s: %v", gatewayDir, f, err)
		}
		for _, o := range objects {
			if err := checkListeners(o); err != nil {
				return release{}, false, fmt.Errorf("%s/%s: %v", gatewayDir, f, err)
			}
		}
		r.objects = append(r.objects, objects...)
	}
	return r, true, nil
}

// checkListeners holds what the policy route-host-ownership builds on: a
// Gateway of the kit has listeners, and each admits routes of named namespaces
// (Selector) or of the Gateway's own (Same, the plain-HTTP listeners whose only
// route is the redirect to https; also the meaning of an absent field), never
// of every namespace.
func checkListeners(o obj) error {
	if str(o["kind"]) != "Gateway" {
		return nil
	}
	name := str(dig(o, "metadata", "name"))
	listeners := list(dig(o, "spec", "listeners"))
	if len(listeners) == 0 {
		return fmt.Errorf("the Gateway %s holds no listener after the substitution", name)
	}
	for _, l := range listeners {
		switch from := str(dig(l, "allowedRoutes", "namespaces", "from")); from {
		case "Selector", "Same", "":
		default:
			return fmt.Errorf("the listener %s of the Gateway %s admits routes from %q; want Selector with the platform's namespaces, or Same", str(dig(l, "name")), name, from)
		}
	}
	return nil
}
