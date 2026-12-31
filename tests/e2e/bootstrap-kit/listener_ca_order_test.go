package bootstrapkit

// The listener CA of OpenBao holds ca.crt before any slot that trusts it
// starts (an audit of 22 December, finding platform_keycloak-1).
//
// Every secret store of the kit, ClusterSecretStore and namespaced
// SecretStore, names the ConfigMap openbao-listener-trust as its caProvider,
// and Keycloak's birth Job mounts a second one. Each is a pull mirror of
// openbao/openbao-listener-ca (key ca.crt) through the annotation
// reflector.v1.k8s.emberstack.com/reflects. Reflector 7.1.288 does not fill a
// pull mirror created before its source: on the add of the mirror it logs that
// the source "could not be found" and keeps no record of the mirror, and a
// later event of the source refreshes only the mirrors it keeps
// (ResourceMirror.cs). External Secrets 0.16.2 reads caProvider whenever it is
// set (provider vault, client.go), so the store stays not Ready on the missing
// key, and every ExternalSecret through it. Before this test the only writer
// of the source was a CronJob of bp-openbao (*/5): bp-openbao was Ready, and
// its dependants started, before anything had written it.
//
// The tests read the kit as Flux applies it, for the primary and the
// secondary of two regions:
//
//	L1  slot 08's chart, rendered with the slot's values, holds exactly one
//	    Job that writes the source during the install: a post-install and
//	    post-upgrade hook (Helm waits on a hook Job also under disableWait,
//	    and a failed hook fails the install), running `listener-ca` in the
//	    release's namespace, reading ca.crt of the Secret openbao-listener-tls
//	    that a Certificate of the same render gives, with the service account
//	    the Role binds, and bounded below the slot's install timeout.
//	L2  the hook does not wait on the release's own result: it is given no
//	    --peers (a peer region's CA arrives over the mesh, which comes after
//	    the kit is Ready), and the slot does not set disableHooks.
//	L3  every slot whose render holds a pull mirror of the source
//	    (bp-external-secrets-stores, bp-keycloak) depends on bp-openbao
//	    through the kit's dependsOn, so the mirror is created after the source
//	    holds ca.crt and reflector fills it at its creation.
//	L4  every slot whose chart renders secret stores (openova.secretStores of
//	    secrets-lib) or names the source depends on bp-openbao. A slot that
//	    does not is judged by its own render: one chart may be released in
//	    parts, and a part whose values leave every such object out (the
//	    definitions of slot 86) trusts nothing. A render that fails is a
//	    finding, never an exemption.
//
// TestListenerCAOrder_OnTheRender applies L1 to L4; TestListenerCAOrder_
// EachRuleCanFail shows L1 and L2 fail on renders that break them, and
// TestListenerCAOrder_L4CanFail shows it of L4.

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	lcaSource     = "openbao/openbao-listener-ca"
	lcaReflects   = "reflector.v1.k8s.emberstack.com/reflects"
	lcaOpenbao    = "bp-openbao"
	lcaListenerTL = "openbao-listener-tls"
)

// lcaSlot is one HelmRelease of the kit.
type lcaSlot struct {
	file string
	hr   map[string]any
}

// lcaKit reads every HelmRelease of the kit, substituted for one side.
func lcaKit(t *testing.T, side string) map[string]lcaSlot {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(repoRoot(t), "clusters", "_template", "bootstrap-kit", "*.yaml"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no kit slot files (%v)", err)
	}
	// The Sovereign's domain as an installation has it: Flux always
	// substitutes it, and bp-keycloak refuses a domain that is not a host name.
	vars := pgwVars(side)
	vars["SOVEREIGN_FQDN"] = ftbSovereign["SOVEREIGN_FQDN"]
	kit := map[string]lcaSlot{}
	for _, f := range files {
		raw, err := os.ReadFile(f) //nolint:gosec // a slot file of this repository
		if err != nil {
			t.Fatal(err)
		}
		dec := yaml.NewDecoder(strings.NewReader(pgwSubstitute(string(raw), vars)))
		for {
			var doc map[string]any
			if dec.Decode(&doc) != nil {
				break
			}
			if doc == nil || doc["kind"] != "HelmRelease" {
				continue
			}
			name, _ := ftbDig(doc, "metadata", "name").(string)
			kit[name] = lcaSlot{file: filepath.Base(f), hr: doc}
		}
	}
	return kit
}

// lcaReaches: from depends on to through dependsOn, directly or through
// other releases of the kit.
func lcaReaches(kit map[string]lcaSlot, from, to string) bool {
	seen := map[string]bool{from: true}
	queue := []string{from}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		deps, _ := ftbDig(kit[cur].hr, "spec", "dependsOn").([]any)
		for _, d := range deps {
			name, _ := ftbDig(d, "name").(string)
			if name == to {
				return true
			}
			if name != "" && !seen[name] {
				seen[name] = true
				queue = append(queue, name)
			}
		}
	}
	return false
}

// lcaRender renders a slot's chart with its values, every valuesFrom target
// given a stand-in, as the release does.
func lcaRender(t *testing.T, helmBin string, dirs map[string]string, s lcaSlot, apis ...string) ([]map[string]any, error) {
	t.Helper()
	chart, _ := ftbDig(s.hr, "spec", "chart", "spec", "chart").(string)
	dir, ok := dirs[chart]
	if !ok {
		return nil, fmt.Errorf("its chart %s is not a chart of platform/ or products/", chart)
	}
	values, _ := ftbDig(s.hr, "spec", "values").(map[string]any)
	var standIns []string
	entries, _ := ftbDig(s.hr, "spec", "valuesFrom").([]any)
	for _, e := range entries {
		if p, _ := ftbDig(e, "targetPath").(string); p != "" {
			standIns = append(standIns, p)
		}
	}
	given, err := ftbWithStandIns(ftbWithoutBareVariables(values), standIns)
	if err != nil {
		return nil, err
	}
	ftbChartDeps(t, helmBin, dir)
	return pgwRender(t, helmBin, dir, map[string]any{"spec": map[string]any{
		"values":          given,
		"releaseName":     ftbDig(s.hr, "spec", "releaseName"),
		"targetNamespace": ftbDig(s.hr, "spec", "targetNamespace"),
	}}, apis...)
}

// lcaArgs is the args of a Job's first container.
func lcaArgs(job map[string]any) []string {
	cs, _ := ftbDig(job, "spec", "template", "spec", "containers").([]any)
	if len(cs) == 0 {
		return nil
	}
	raw, _ := ftbDig(cs[0], "args").([]any)
	out := make([]string, 0, len(raw))
	for _, a := range raw {
		out = append(out, fmt.Sprint(a))
	}
	return out
}

func lcaHas(list []string, want ...string) bool {
	for i := range list {
		if len(list)-i < len(want) {
			return false
		}
		match := true
		for j, w := range want {
			if list[i+j] != w {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

// lcaJudgeWriter applies L1 and L2 to bp-openbao's render: ns is the
// release's namespace, install the slot's install timeout.
func lcaJudgeWriter(docs []map[string]any, ns string, install time.Duration) []string {
	var problems, writers []string
	certSecrets := map[string]bool{}
	for _, d := range docs {
		if d["kind"] == "Certificate" {
			if s, _ := ftbDig(d, "spec", "secretName").(string); s != "" {
				certSecrets[s] = true
			}
		}
	}
	var jobs []map[string]any
	for _, d := range docs {
		if d["kind"] != "Job" {
			continue
		}
		if args := lcaArgs(d); len(args) == 0 || args[0] != "listener-ca" {
			continue
		}
		jobs = append(jobs, d)
	}
	for _, j := range jobs {
		name, _ := ftbDig(j, "metadata", "name").(string)
		hook, _ := ftbDig(j, "metadata", "annotations", "helm.sh/hook").(string)
		events := map[string]bool{}
		for _, ev := range strings.Split(hook, ",") {
			events[strings.TrimSpace(ev)] = true
		}
		if !events["post-install"] || !events["post-upgrade"] {
			problems = append(problems, fmt.Sprintf("L1 Job %s writes the listener CA but is not a post-install and post-upgrade hook (helm.sh/hook %q): Helm under disableWait does not wait on it", name, hook))
			continue
		}
		writers = append(writers, name)
		args := lcaArgs(j)
		if !lcaHas(args, "--namespace", ns) {
			problems = append(problems, fmt.Sprintf("L1 hook Job %s does not write into the release's namespace %s: args %v", name, ns, args))
		}
		if lcaHas(args, "--peers") || lcaHas(args, "--domain") {
			problems = append(problems, fmt.Sprintf("L2 hook Job %s is given the peer regions (args %v): the install would wait on a peer's CA, which comes over the mesh after the kit is Ready", name, args))
		}
		if sa, _ := ftbDig(j, "spec", "template", "spec", "serviceAccountName").(string); sa != "openbao-listener-ca" {
			problems = append(problems, fmt.Sprintf("L1 hook Job %s runs as %q, not the service account openbao-listener-ca the Role binds", name, sa))
		}
		reads := false
		vols, _ := ftbDig(j, "spec", "template", "spec", "volumes").([]any)
		for _, v := range vols {
			if s, _ := ftbDig(v, "secret", "secretName").(string); s != lcaListenerTL {
				continue
			}
			if ftbDig(v, "secret", "optional") == true {
				continue
			}
			items, _ := ftbDig(v, "secret", "items").([]any)
			if len(items) == 0 {
				reads = true
			}
			for _, it := range items {
				if ftbDig(it, "key") == "ca.crt" {
					reads = true
				}
			}
		}
		if !reads {
			problems = append(problems, fmt.Sprintf("L1 hook Job %s does not mount ca.crt of the Secret %s (not optional): it would write no CA, or not wait for it", name, lcaListenerTL))
		}
		if !certSecrets[lcaListenerTL] {
			problems = append(problems, fmt.Sprintf("L2 the Secret %s the hook reads is not given by a Certificate of the same release: the hook would wait on another release", lcaListenerTL))
		}
		deadline, ok := ftbDig(j, "spec", "activeDeadlineSeconds").(int)
		if !ok || deadline <= 0 || time.Duration(deadline)*time.Second >= install {
			problems = append(problems, fmt.Sprintf("L1 hook Job %s has activeDeadlineSeconds %v: it must be set and below the slot's install timeout %s, so a hook that cannot finish fails the install visibly", name, ftbDig(j, "spec", "activeDeadlineSeconds"), install))
		}
	}
	if len(writers) != 1 {
		problems = append(problems, fmt.Sprintf("L1 bp-openbao renders %d Jobs that write %s during the install (%v), want 1: only the CronJob writes it, on its schedule, and bp-openbao is Ready before the source holds ca.crt", len(writers), lcaSource, writers))
	}
	return problems
}

// lcaMirrors is the names of the pull mirrors of the source in a render.
func lcaMirrors(docs []map[string]any) []string {
	var out []string
	for _, d := range docs {
		if d["kind"] != "ConfigMap" {
			continue
		}
		if ftbDig(d, "metadata", "annotations", lcaReflects) == lcaSource {
			ns, _ := ftbDig(d, "metadata", "namespace").(string)
			name, _ := ftbDig(d, "metadata", "name").(string)
			out = append(out, ns+"/"+name)
		}
	}
	sort.Strings(out)
	return out
}

// lcaTrusts: the chart's own templates render secret stores of secrets-lib
// or name the source.
func lcaTrusts(dir string) bool {
	found := false
	_ = filepath.Walk(filepath.Join(dir, "templates"), func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || found {
			return nil
		}
		raw, err := os.ReadFile(p) //nolint:gosec // a template of this repository
		if err != nil {
			return nil
		}
		s := string(raw)
		if strings.Contains(s, `include "openova.secretStores"`) || strings.Contains(s, lcaSource) {
			found = true
		}
		return nil
	})
	return found
}

// lcaTrustingObjects is the objects of a render that trust the listener CA:
// every secret store, and every object that names the source.
func lcaTrustingObjects(docs []map[string]any) ([]string, error) {
	var out []string
	for _, d := range docs {
		kind, _ := d["kind"].(string)
		text, err := yaml.Marshal(d)
		if err != nil {
			return nil, err
		}
		if kind == "SecretStore" || kind == "ClusterSecretStore" || strings.Contains(string(text), lcaSource) {
			name, _ := ftbDig(d, "metadata", "name").(string)
			out = append(out, kind+"/"+name)
		}
	}
	sort.Strings(out)
	return out, nil
}

// lcaJudgeTrust applies L4 to slot n, whose chart lcaTrusts. It gives the
// finding, or "" when n depends on bp-openbao or its render trusts nothing;
// exempt says it is the latter.
func lcaJudgeTrust(t *testing.T, helmBin string, dirs map[string]string, kit map[string]lcaSlot, n string) (finding string, exempt bool) {
	t.Helper()
	if lcaReaches(kit, n, lcaOpenbao) {
		return "", false
	}
	// The kinds of External Secrets are given, so a template that asks for
	// them renders as it does on a Sovereign.
	docs, err := lcaRender(t, helmBin, dirs, kit[n], "external-secrets.io/v1", "external-secrets.io/v1/SecretStore", "external-secrets.io/v1/ClusterSecretStore")
	if err != nil {
		return fmt.Sprintf("L4 %s (%s) does not depend on %s and its render cannot be judged: %v", n, kit[n].file, lcaOpenbao, err), false
	}
	if len(docs) == 0 {
		return fmt.Sprintf("L4 %s (%s) does not depend on %s and renders no object: nothing to judge", n, kit[n].file, lcaOpenbao), false
	}
	objects, err := lcaTrustingObjects(docs)
	if err != nil {
		return fmt.Sprintf("L4 %s (%s): %v", n, kit[n].file, err), false
	}
	if len(objects) > 0 {
		return fmt.Sprintf("L4 %s (%s) renders %v, which trust %s, and does not depend on %s", n, kit[n].file, objects, lcaSource, lcaOpenbao), false
	}
	return "", true
}

func TestListenerCAOrder_OnTheRender(t *testing.T) {
	helmBin := os.Getenv("HELM_BIN")
	if helmBin == "" {
		helmBin = "helm"
	}
	if _, err := exec.LookPath(helmBin); err != nil {
		t.Skipf("helm not on PATH (%v)", err)
	}
	dirs := ftbChartDirs(t, repoRoot(t))
	for _, side := range []string{"primary", "secondary"} {
		kit := lcaKit(t, side)
		bao, ok := kit[lcaOpenbao]
		if !ok {
			t.Fatalf("(%s) the kit holds no HelmRelease %s", side, lcaOpenbao)
		}
		install, _, err := ftbDuration(bao.hr, ftbFluxDefault, []string{"spec", "install", "timeout"}, []string{"spec", "timeout"})
		if err != nil {
			t.Fatal(err)
		}
		for _, phase := range []string{"install", "upgrade"} {
			if ftbDig(bao.hr, "spec", phase, "disableHooks") == true {
				t.Errorf("(%s) L2 %s (%s) sets spec.%s.disableHooks: the hook that writes the listener CA would not run", side, lcaOpenbao, bao.file, phase)
			}
		}
		docs, err := lcaRender(t, helmBin, dirs, bao)
		if err != nil {
			t.Errorf("(%s) %s: %v", side, lcaOpenbao, err)
		} else {
			ns, _ := ftbDig(bao.hr, "spec", "targetNamespace").(string)
			for _, p := range lcaJudgeWriter(docs, ns, install) {
				t.Errorf("(%s) %s (%s): %s", side, lcaOpenbao, bao.file, p)
			}
		}
		for _, name := range []string{"bp-external-secrets-stores", "bp-keycloak"} {
			s, ok := kit[name]
			if !ok {
				t.Errorf("(%s) the kit holds no HelmRelease %s", side, name)
				continue
			}
			docs, err := lcaRender(t, helmBin, dirs, s)
			if err != nil {
				t.Errorf("(%s) %s: %v", side, name, err)
				continue
			}
			mirrors := lcaMirrors(docs)
			if len(mirrors) == 0 {
				t.Errorf("(%s) L3 %s renders no pull mirror of %s: nothing to measure", side, name, lcaSource)
				continue
			}
			if !lcaReaches(kit, name, lcaOpenbao) {
				t.Errorf("(%s) L3 %s (%s) renders the pull mirrors %v and does not depend on %s", side, name, s.file, mirrors, lcaOpenbao)
			}
			t.Logf("(%s) %s: pull mirrors %v", side, name, mirrors)
		}
		var trusting []string
		names := make([]string, 0, len(kit))
		for n := range kit {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, n := range names {
			if n == lcaOpenbao {
				continue
			}
			chart, _ := ftbDig(kit[n].hr, "spec", "chart", "spec", "chart").(string)
			dir, ok := dirs[chart]
			if !ok || !lcaTrusts(dir) {
				continue
			}
			finding, exempt := lcaJudgeTrust(t, helmBin, dirs, kit, n)
			if finding != "" {
				t.Errorf("(%s) %s", side, finding)
			}
			if exempt {
				t.Logf("(%s) %s: its chart can render secret stores, its own render holds none", side, n)
				continue
			}
			trusting = append(trusting, n)
		}
		t.Logf("(%s) %d slots trust the listener CA: %v", side, len(trusting), trusting)
	}
}

// TestListenerCAOrder_L4CanFail: the Substrate of slot 86 without its
// dependencies is a finding, and so is a render that fails; the definitions,
// released from the same chart, trust nothing.
func TestListenerCAOrder_L4CanFail(t *testing.T) {
	helmBin := os.Getenv("HELM_BIN")
	if helmBin == "" {
		helmBin = "helm"
	}
	if _, err := exec.LookPath(helmBin); err != nil {
		t.Skipf("helm not on PATH (%v)", err)
	}
	dirs := ftbChartDirs(t, repoRoot(t))
	kit := lcaKit(t, "primary")
	for _, n := range []string{"bp-kagent", "bp-kagent-crds"} {
		spec, _ := ftbDig(kit[n].hr, "spec").(map[string]any)
		if spec == nil {
			t.Fatalf("the kit holds no HelmRelease %s", n)
		}
		delete(spec, "dependsOn")
	}
	if finding, _ := lcaJudgeTrust(t, helmBin, dirs, kit, "bp-kagent"); !strings.Contains(finding, "SecretStore/openbao") {
		t.Errorf("the Substrate without dependsOn: want a finding that names SecretStore/openbao, got %q", finding)
	}
	if finding, exempt := lcaJudgeTrust(t, helmBin, dirs, kit, "bp-kagent-crds"); finding != "" || !exempt {
		t.Errorf("the definitions: want an exemption, got %q", finding)
	}
	spec, _ := ftbDig(kit["bp-kagent-crds"].hr, "spec").(map[string]any)
	spec["values"] = map[string]any{"cluster": "neither"}
	if finding, _ := lcaJudgeTrust(t, helmBin, dirs, kit, "bp-kagent-crds"); !strings.Contains(finding, "cannot be judged") {
		t.Errorf("a render that fails: want a finding, got %q", finding)
	}
}

func TestListenerCAOrder_EachRuleCanFail(t *testing.T) {
	cert := map[string]any{"kind": "Certificate", "spec": map[string]any{"secretName": lcaListenerTL}}
	job := func(hook string, deadline any, args ...any) map[string]any {
		ann := map[string]any{}
		if hook != "" {
			ann["helm.sh/hook"] = hook
		}
		return map[string]any{
			"kind":     "Job",
			"metadata": map[string]any{"name": "openbao-listener-ca", "annotations": ann},
			"spec": map[string]any{
				"activeDeadlineSeconds": deadline,
				"template": map[string]any{"spec": map[string]any{
					"serviceAccountName": "openbao-listener-ca",
					"containers":         []any{map[string]any{"args": args}},
					"volumes": []any{map[string]any{"secret": map[string]any{
						"secretName": lcaListenerTL,
						"items":      []any{map[string]any{"key": "ca.crt", "path": "ca.crt"}},
					}}},
				}},
			},
		}
	}
	good := job("post-install,post-upgrade", 600, "listener-ca", "--namespace", "openbao")
	cases := []struct {
		name string
		docs []map[string]any
		want string
	}{
		{"the hook Job passes", []map[string]any{cert, good}, ""},
		{"no writer during the install (the base: only the CronJob)", []map[string]any{cert}, "L1 bp-openbao renders 0 Jobs"},
		{"a Job that is not a hook", []map[string]any{cert, job("", 600, "listener-ca", "--namespace", "openbao")}, "is not a post-install and post-upgrade hook"},
		{"a hook given the peers", []map[string]any{cert, job("post-install,post-upgrade", 600, "listener-ca", "--namespace", "openbao", "--peers", "b", "--domain", "d")}, "L2 hook Job"},
		{"a hook without a deadline", []map[string]any{cert, job("post-install,post-upgrade", nil, "listener-ca", "--namespace", "openbao")}, "activeDeadlineSeconds"},
		{"a hook bounded past the install timeout", []map[string]any{cert, job("post-install,post-upgrade", 900, "listener-ca", "--namespace", "openbao")}, "activeDeadlineSeconds"},
		{"a hook reading another release's Secret", []map[string]any{good}, "L2 the Secret"},
	}
	for _, c := range cases {
		got := strings.Join(lcaJudgeWriter(c.docs, "openbao", 15*time.Minute), "\n")
		switch {
		case c.want == "" && got != "":
			t.Errorf("%s: want no finding, got\n%s", c.name, got)
		case c.want != "" && !strings.Contains(got, c.want):
			t.Errorf("%s: want a finding with %q, got\n%s", c.name, c.want, got)
		}
	}
}
