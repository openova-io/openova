package bootstrapkit

// A first install of the policy engine (slot 27) always converges.
//
// The upstream chart runs a Job before the install (the legacy policy check)
// and two before a removal (they take the admission webhooks away). A Job's
// deadline runs from its creation, so it counts the first pull of the image:
// a deadline of two minutes fails the install where that pull is slow. With
// Flux's default strategy a failed first install is then uninstalled, and the
// Jobs of the removal run as the ServiceAccount of the admission controller,
// an object of the release itself that an install which failed before its
// objects never made. The removal cannot end, and Flux has no way out of a
// release that Helm records as "uninstalling".
//
//	K1  the legacy policy check runs before the install and the upgrade, and
//	    no Job that runs before one of them has a deadline shorter than the
//	    timeout of that action: one bound, Flux's, holds;
//	K2  while a Job of the removal runs as a ServiceAccount that is no hook,
//	    a failed install and a failed upgrade are tried again and never undone
//	    (strategy RetryOnFailure). The upgrade counts too: Flux tries a failed
//	    first install again as an upgrade, and a failed one would be rolled
//	    back to a revision that does not exist. Neither gives up
//	    (remediation.retries -1);
//	K3  a removal on purpose still takes the webhooks away: the Jobs of the
//	    removal are rendered, and the release does not switch them off.

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

// kfiHooks returns the hook events of an object.
func kfiHooks(doc map[string]any) map[string]bool {
	out := map[string]bool{}
	text, _ := ftbDig(doc, "metadata", "annotations", "helm.sh/hook").(string)
	for _, h := range strings.Split(text, ",") {
		if h = strings.TrimSpace(h); h != "" {
			out[h] = true
		}
	}
	return out
}

// kfiJudge applies K1 to K3 to a release and the render of its chart.
func kfiJudge(hr map[string]any, docs []map[string]any) ([]string, error) {
	var out []string
	add := func(format string, a ...any) { out = append(out, fmt.Sprintf(format, a...)) }
	name := func(d map[string]any) any { return ftbDig(d, "metadata", "name") }

	hookAccounts := map[any]bool{}
	for _, d := range docs {
		if d["kind"] == "ServiceAccount" && len(kfiHooks(d)) > 0 {
			hookAccounts[name(d)] = true
		}
	}

	for _, action := range ldwActions {
		timeout, _, err := ftbDuration(hr, ftbFluxDefault, []string{"spec", action, "timeout"}, []string{"spec", "timeout"})
		if err != nil {
			return nil, err
		}
		check := false
		for _, d := range docs {
			if d["kind"] != "Job" || !kfiHooks(d)["pre-"+action] {
				continue
			}
			if n, _ := name(d).(string); strings.HasSuffix(n, "-check-legacy-policies") {
				check = true
			}
			raw := ftbDig(d, "spec", "activeDeadlineSeconds")
			if raw == nil {
				continue
			}
			if s, ok := raw.(int); !ok || time.Duration(s)*time.Second < timeout {
				add("K1 the Job %v, which runs before the %s, has a deadline of %v s, and the %s has %s: the first pull of its image counts in the deadline", name(d), action, raw, action, timeout)
			}
		}
		if !check {
			add("K1 no Job checks for legacy policies before the %s", action)
		}
	}

	removals, orphan := 0, ""
	for _, d := range docs {
		if d["kind"] != "Job" || !kfiHooks(d)["pre-delete"] {
			continue
		}
		removals++
		if sa, _ := ftbDig(d, "spec", "template", "spec", "serviceAccountName").(string); !hookAccounts[sa] {
			orphan = fmt.Sprintf("the Job %v of the removal runs as the ServiceAccount %q, which an install that failed before its objects never made", name(d), sa)
		}
	}
	if orphan != "" {
		for _, action := range ldwActions {
			if s := ftbDig(hr, "spec", action, "strategy", "name"); s != "RetryOnFailure" {
				add("K2 spec.%s.strategy.name is %v, not RetryOnFailure: %s", action, s, orphan)
			}
			if r := ftbDig(hr, "spec", action, "remediation", "retries"); r != -1 {
				add("K2 spec.%s.remediation.retries is %v, not -1", action, r)
			}
		}
	}

	if removals == 0 {
		add("K3 the chart renders no Job that takes the webhooks away before a removal")
	}
	if ftbDig(hr, "spec", "uninstall", "disableHooks") == true {
		add("K3 spec.uninstall.disableHooks is true: a removal leaves the webhooks behind, and they refuse every object")
	}
	sort.Strings(out)
	return out, nil
}

// TestKyvernoFirstInstall_AlwaysConverges applies K1 to K3 to slot 27 and to
// its chart, rendered with the values of the slot.
func TestKyvernoFirstInstall_AlwaysConverges(t *testing.T) {
	helmBin := os.Getenv("HELM_BIN")
	if helmBin == "" {
		helmBin = "helm"
	}
	if _, err := exec.LookPath(helmBin); err != nil {
		t.Skipf("helm not on PATH (%v)", err)
	}
	root := repoRoot(t)
	raw, err := os.ReadFile(filepath.Join(root, "clusters", "_template", "bootstrap-kit", "27-kyverno.yaml")) //nolint:gosec // a slot file of this repository
	if err != nil {
		t.Fatal(err)
	}
	hr, err := ldwRelease(raw, "bp-kyverno")
	if err != nil {
		t.Fatal(err)
	}
	rels, err := ftbParse("27-kyverno.yaml", raw, map[string]time.Duration{})
	if err != nil || len(rels) != 1 {
		t.Fatalf("slot 27 holds %d tested releases, not 1 (%v)", len(rels), err)
	}
	dir := filepath.Join(root, "platform", "kyverno", "chart")
	ftbChartDeps(t, helmBin, dir)
	docs, err := ftbRender(t, helmBin, dir, rels[0], 0)
	if err != nil {
		t.Fatal(err)
	}
	problems, err := kfiJudge(hr, docs)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range problems {
		t.Error(p)
	}
}

// TestKyvernoFirstInstall_EachRuleCanFail proves the judge is not vacuous: each
// shape breaks the rules named and no other.
func TestKyvernoFirstInstall_EachRuleCanFail(t *testing.T) {
	type object = map[string]any
	job := func(name, hooks, account string, deadline any) object {
		spec := object{"template": object{"spec": object{"serviceAccountName": account}}}
		if deadline != nil {
			spec["activeDeadlineSeconds"] = deadline
		}
		return object{"kind": "Job", "metadata": object{"name": name, "annotations": object{"helm.sh/hook": hooks}}, "spec": spec}
	}
	account := func(name, hooks string) object {
		meta := object{"name": name}
		if hooks != "" {
			meta["annotations"] = object{"helm.sh/hook": hooks}
		}
		return object{"kind": "ServiceAccount", "metadata": meta}
	}
	action := func(strategy string, retries int) object {
		out := object{"timeout": "30m", "remediation": object{"retries": retries}}
		if strategy != "" {
			out["strategy"] = object{"name": strategy}
		}
		return out
	}
	check := func(deadline any) object {
		return job("x-check-legacy-policies", "pre-install,pre-upgrade", "check", deadline)
	}
	removal, regular := job("x-scale-to-zero", "pre-delete", "x", nil), account("x", "")
	retry, undo := action("RetryOnFailure", -1), action("", -1)

	for name, c := range map[string]struct {
		install, upgrade object
		uninstall        object
		docs             []object
		want             string
	}{
		"holds":                                {retry, retry, nil, []object{check(nil), removal, regular}, ""},
		"a deadline as long as the timeout":    {retry, retry, nil, []object{check(1800), removal, regular}, ""},
		"a deadline shorter than the timeout":  {retry, retry, nil, []object{check(120), removal, regular}, "K1 K1"},
		"the check switched off":               {retry, retry, nil, []object{removal, regular}, "K1 K1"},
		"a failed install is undone":           {undo, retry, nil, []object{check(nil), removal, regular}, "K2"},
		"a failed upgrade is undone":           {retry, undo, nil, []object{check(nil), removal, regular}, "K2"},
		"the install gives up":                 {action("RetryOnFailure", 3), retry, nil, []object{check(nil), removal, regular}, "K2"},
		"undone, with an account of the hooks": {undo, undo, nil, []object{check(nil), removal, account("x", "pre-delete")}, ""},
		"no Job of the removal":                {retry, retry, nil, []object{check(nil), regular}, "K3"},
		"the Jobs of the removal switched off": {retry, retry, object{"disableHooks": true}, []object{check(nil), removal, regular}, "K3"},
	} {
		hr := object{"spec": object{"install": c.install, "upgrade": c.upgrade, "uninstall": c.uninstall}}
		problems, err := kfiJudge(hr, c.docs)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		var rules []string
		for _, p := range problems {
			rules = append(rules, strings.Fields(p)[0])
		}
		if got := strings.Join(rules, " "); got != c.want {
			t.Errorf("%s: broke %q, want %q (%v)", name, got, c.want, problems)
		}
	}
}
