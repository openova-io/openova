package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const hr = "apiVersion: helm.toolkit.fluxcd.io/v2\nkind: HelmRelease\nmetadata: {name: %[1]s, namespace: flux-system}\nspec: {targetNamespace: %[2]s, chart: {spec: {chart: %[1]s}}, values: %[3]s}\n"

// tree writes a chart bp-x that includes the library with .Values.gs (and
// args), its kit slot in namespace acme, and slot 08 with the peerTrust fields.
func tree(t *testing.T, chartGS, slotGS, peerTrust, args string) string {
	root := t.TempDir()
	write(t, root, map[string]string{
		"platform/x/chart/Chart.yaml":                "name: bp-x\n",
		"platform/x/chart/values.yaml":               "gs: " + chartGS + "\n",
		"platform/x/chart/templates/sub/g.yaml":      `{{ include "openova.generatedSecrets" (dict "ctx" . "secrets" .Values.gs "peers" $p` + args + ") }}\n",
		slot08:                                       fmt.Sprintf(hr, "bp-openbao", "openbao", "{peerTrust: {selfRegion: a"+peerTrust+"}}"),
		"clusters/_template/bootstrap-kit/20-x.yaml": fmt.Sprintf(hr, "bp-x", "acme", "{gs: "+slotGS+"}"),
		"clusters/_template/providers/p/kit/k.yaml":  "kind: Kustomization\n",
	})
	return root
}

// write writes each file (path relative to root: its text).
func write(t *testing.T, root string, files map[string]string) {
	for p, s := range files {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(root, p)), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, p), []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// The finding of an include of bp-x that cannot be read (SEC-264): its start, and its end after the include's text.
const (
	unread = `FINDING clusters/_template/bootstrap-kit/20-x.yaml (chart bp-x): platform/x/chart/templates/sub/g.yaml: include "openova.generatedSecrets" (dict "ctx" . `
	cannot = "passes the secrets by another path than .Values.<path>, or a namespace that is not a quoted name: the values of this kit release cannot be read"
)

func TestEveryRuleCanFail(t *testing.T) {
	m, off, none, acme := "{a: {delivery: mounted, epoch: 1}}", "{a: {delivery: mounted, epoch: 1, sharedAcrossRegions: false}}", ", birthNamespaces: []", ", birthNamespaces: [acme]"
	syn, seed := "{a: {delivery: synced, registerId: r, epoch: 1}}", "{a: {delivery: synced, registerId: r, epoch: 1, seedFrom: {name: s, key: k}}}" // SEC-258
	for _, c := range []struct {
		name, chartGS, slotGS, peerTrust, args string
		code                                   int
		want                                   string
	}{
		{"a shared mounted value in a namespace the list lacks", m, "{}", none, "", 1, "namespace acme holds shared mounted or seeded values (clusters/_template/bootstrap-kit/20-x.yaml (chart bp-x) generatedSecrets.a)"},
		{"the list names it", m, "{}", acme, "", 0, "1 namespace(s) need a peer birth role; 0 finding(s)."},
		{"a shared synced value with seedFrom in a namespace the list lacks", seed, "{}", none, "", 1, "namespace acme holds shared mounted or seeded values (clusters/_template/bootstrap-kit/20-x.yaml (chart bp-x) generatedSecrets.a)"},
		{"the list names the seeded value's namespace", seed, "{}", acme, "", 0, "1 namespace(s) need a peer birth role; 0 finding(s)."},
		{"the slot seeds a synced value", syn, "{a: {seedFrom: {name: s, key: k}}}", none, "", 1, "namespace acme holds shared mounted or seeded values"},
		{"a seeded value that is not shared needs no role", "{a: {delivery: synced, registerId: r, epoch: 1, sharedAcrossRegions: false, seedFrom: {name: s, key: k}}}", "{}", acme, "", 1, "lists acme in peerTrust.birthNamespaces, where no kit chart"},
		{"the list is not set", off, "{}", "", "", 1, "does not set bp-openbao peerTrust.birthNamespaces"},
		{"a value that is not shared needs no role", off, "{}", none, "", 0, "0 namespace(s) need"},
		{"a synced value needs no role", syn, "{}", none, "", 0, "0 namespace(s) need"},
		{"a listed namespace whose synced value is not seeded", syn, "{}", acme, "", 1, "lists acme in peerTrust.birthNamespaces, where no kit chart"},
		{"the slot makes the value shared", off, "{a: {sharedAcrossRegions: true}}", none, "", 1, "namespace acme holds"},
		{"the slot adds a value", "{}", m, none, "", 1, "namespace acme holds"},
		{"the slot removes the value", m, "{a: null}", none, "", 0, "0 finding(s)"},
		{"the include names its namespace", m, "{}", acme, ` "namespace" "other"`, 1, "namespace other holds"},
		{"a listed namespace no value needs", off, "{}", acme, "", 1, "lists acme in peerTrust.birthNamespaces, where no kit chart"},
		{"sharedAcrossRegions that is not a boolean", `{a: {delivery: mounted, epoch: 1, sharedAcrossRegions: "false"}}`, "{}", none, "", 1, "which is not a boolean"},
		{"a namespace that is not a quoted name, in a kit chart", m, "{}", none, ` "namespace" $ns`, 1, unread + `"secrets" .Values.gs "peers" $p "namespace" $ns) }} ` + cannot},
	} {
		lines, code := judge(tree(t, c.chartGS, c.slotGS, c.peerTrust, c.args))
		if out := strings.Join(lines, "\n"); code != c.code || !strings.Contains(out, c.want) {
			t.Errorf("%s: exit %d, want %d and %q in:\n%s", c.name, code, c.code, c.want, out)
		}
	}
	root := tree(t, m, "{}", none, "")
	if err := os.WriteFile(filepath.Join(root, "clusters/_template/bootstrap-kit/20-x.yaml"), []byte(fmt.Sprintf(hr, "bp-y", "acme", "{}")), 0o600); err != nil {
		t.Fatal(err)
	}
	if lines, code := judge(root); code != 2 || !strings.Contains(lines[0], "nothing was judged") {
		t.Errorf("no kit release of a library chart: exit %d, want 2: %v", code, lines)
	}
	// SEC-264: an include that passes the secrets by another path is not judged in
	// a chart the kit does not install (bp-y, no values.yaml), and is a finding in one it does.
	other := `{{ include "openova.generatedSecrets" (dict "ctx" . "secrets" $gs "peers" $p) }}` + "\n"
	root = tree(t, m, "{}", acme, "")
	write(t, root, map[string]string{"platform/y/chart/Chart.yaml": "name: bp-y\n", "platform/y/chart/templates/g.yaml": other})
	if lines, code := judge(root); code != 0 || strings.Join(lines, "\n") != "1 include(s) of the library judged in kit releases; 1 namespace(s) need a peer birth role; 0 finding(s)." {
		t.Errorf("another path in a chart outside the kit: exit %d, want 0 and bp-x judged alone: %v", code, lines)
	}
	root = tree(t, m, "{}", none, "")
	write(t, root, map[string]string{"platform/x/chart/templates/sub/g.yaml": other})
	if lines, code := judge(root); code != 1 || strings.Join(lines, "\n") != unread+`"secrets" $gs "peers" $p) }} `+cannot+"\n1 include(s) of the library judged in kit releases; 0 namespace(s) need a peer birth role; 1 finding(s)." {
		t.Errorf("another path in a kit chart: exit %d, want 1 and its one finding: %v", code, lines)
	}
	// SEC-664: the same include with the empty list as its peers writes no value at a peer.
	for _, empty := range []string{"list", "(list)"} {
		write(t, root, map[string]string{"platform/x/chart/templates/sub/g.yaml": strings.Replace(other, "$p", empty, 1)})
		if lines, code := judge(root); code != 0 || strings.Join(lines, "\n") != "1 include(s) of the library judged in kit releases; 0 namespace(s) need a peer birth role; 0 finding(s)." {
			t.Errorf("another path and %q as peers in a kit chart: exit %d, want 0: %v", empty, code, lines)
		}
	}
}
