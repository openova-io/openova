package main

// The three-stage table (SEC-330, the architect's decision of 20 December):
// for every client kind, at every stage, a client dials what the server
// serves, in one column for a chart of the tree and one for a chart the kit
// pins (published before the TLS listener). The address of a chart of the
// tree and the ports of the server of the tree come from the charts' own
// helpers, run here by text/template: the client libraries' listenerAddress
// (every copy is alike, the copy rule of the guard) and bp-openbao's
// listenerPorts. A chart published before the listener dials the plain address
// a register entry would allow it (register.go) and its server serves the
// plain port only. The kit pins no such chart any more; the column stays, for
// it shows that the judge and the gate refuse one. raw_manifest_test.go holds
// the raw manifests of the kit at the same three stages.

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"text/template"
)

var helperFuncs = template.FuncMap{
	"default": func(d, v any) any {
		if v == nil || v == "" {
			return d
		}
		return v
	},
	"toString": func(v any) string { return fmt.Sprint(v) },
	"trim":     strings.TrimSpace,
	"list":     func(v ...any) []any { return v },
	"has": func(needle any, l []any) bool {
		for _, x := range l {
			if x == needle {
				return true
			}
		}
		return false
	},
	"fail":    func(s string) (string, error) { return "", errors.New(s) },
	"include": func(_ string, stage any) string { return fmt.Sprint(stage) },
}

// defineOf runs the define of file whose name matches name with data.
func defineOf(t *testing.T, file, name string, data any) string {
	t.Helper()
	top, err := git(".", "rev-parse", "--show-toplevel")
	if err != nil {
		t.Fatal(err)
	}
	b, err := fs.ReadFile(os.DirFS(strings.TrimSpace(top)), file)
	if err != nil {
		t.Fatal(err)
	}
	at := regexp.MustCompile(`\{\{-?\s*define\s+"(` + name + `)"`).FindSubmatchIndex(b)
	if at == nil {
		t.Fatalf("%s defines no %s", file, name)
	}
	lines := strings.SplitAfter(string(b[at[0]:]), "\n")
	for n := 1; n <= len(lines); n++ {
		tpl, err := template.New("").Funcs(helperFuncs).Parse(strings.Join(lines[:n], ""))
		if err != nil {
			continue // the define is not closed yet
		}
		var out strings.Builder
		if err := tpl.ExecuteTemplate(&out, string(b[at[2]:at[3]]), data); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	t.Fatalf("%s: the define %s never closes", file, name)
	return ""
}

// client is one kind of client of OpenBao: the object that dials address,
// naming the listener CA when ca is set.
type client struct {
	kind  string
	store bool // a store client the judge requires a CA of
	build func(address string, ca bool) map[string]any
}

func caOf(ca bool, key string, p map[string]any) map[string]any {
	if ca {
		p[key] = map[string]any{"name": "openbao-listener-ca", "key": "ca.crt"}
	}
	return p
}

var clients = []client{
	{"SecretStore", true, func(a string, ca bool) map[string]any {
		return map[string]any{"spec": map[string]any{"provider": map[string]any{"vault": caOf(ca, "caProvider", map[string]any{"server": a})}}}
	}},
	{"ClusterSecretStore", true, func(a string, ca bool) map[string]any {
		return map[string]any{"spec": map[string]any{"provider": map[string]any{"vault": caOf(ca, "caProvider", map[string]any{"server": a})}}}
	}},
	{"VaultDynamicSecret", true, func(a string, ca bool) map[string]any {
		return map[string]any{"spec": map[string]any{"provider": caOf(ca, "caProvider", map[string]any{"server": a})}}
	}},
	{"Issuer", true, func(a string, ca bool) map[string]any {
		return map[string]any{"spec": map[string]any{"vault": caOf(ca, "caBundleSecretRef", map[string]any{"server": a, "path": "pki/sign/x"})}}
	}},
	{"ClusterIssuer", true, func(a string, ca bool) map[string]any {
		return map[string]any{"spec": map[string]any{"vault": caOf(ca, "caBundle", map[string]any{"server": a, "path": "pki/sign/x"})}}
	}},
	// The CSI provider of slot 08: a class names no address and the
	// provider dials its own, given by its argument.
	{"DaemonSet", false, func(a string, _ bool) map[string]any {
		return map[string]any{"spec": map[string]any{"template": map[string]any{"spec": map[string]any{"containers": []any{map[string]any{"args": []any{"-vault-addr=" + a}}}}}}}
	}},
	// A raw manifest of the kit: a Job's argument, a provider block.
	{"Job", false, func(a string, _ bool) map[string]any {
		return map[string]any{"spec": map[string]any{"template": map[string]any{"spec": map[string]any{"containers": []any{map[string]any{"args": []any{"--openbao-addr=" + a}}}}}}}
	}},
	{"ConfigMap", false, func(a string, _ bool) map[string]any {
		return map[string]any{"data": map[string]any{"provider.tf": "provider \"vault\" {\n  address = \"" + a + "\"\n}"}}
	}},
}

var portOf = regexp.MustCompile(`:([0-9]+)$`)

// serves says whether a server serving ports (and, for a pinned server, the
// plain port only) answers address: 8202 is the TLS listener, 8200 the plain
// one.
func serves(ports []string, address string) bool {
	m := portOf.FindStringSubmatch(address)
	if m == nil {
		return false
	}
	want := map[string]string{"8202": "https://", "8200": scheme}[m[1]]
	if want == "" || !strings.HasPrefix(address, want) {
		return false
	}
	for _, p := range ports {
		if p == m[1] {
			return true
		}
	}
	return false
}

func TestStageTable(t *testing.T) {
	const host = "openbao.openbao.svc.cluster.local"
	pinnedServer := []string{"8200"}
	for _, stage := range []string{stagePlain, stageBoth, stageTLS} {
		r, err := rulesOf(stage)
		if err != nil {
			t.Fatal(err)
		}
		tree := defineOf(t, "platform/secrets-lib/chart/templates/_openbao-listener.tpl", `[a-z.-]*listenerAddress`, map[string]any{"stage": stage, "host": host})
		ports := strings.Split(strings.Trim(defineOf(t, "platform/openbao/chart/templates/_helpers.tpl", `openbao\.listenerPorts`, stage), "[]"), ",")
		// The gate with one entry in the register, and with the register of
		// the tree, which is empty and holds no stage back.
		gate := stageGate(stage, 1)
		if err := stageGate(stage, len(register)); err != nil {
			t.Errorf("%s: the register of the tree holds the stage back: %v", stage, err)
		}
		// The first stage dials the plain listener, the later ones TLS.
		if want := map[string]string{stagePlain: kitAddress}[stage]; tree != want && (want != "" || tree != "https://"+host+":8202") {
			t.Errorf("%s: a chart of the tree dials %s", stage, tree)
		}
		for _, c := range clients {
			judge := func(address string, ca bool) []string {
				f, n := judgeObject(renderObject{file: "1.bp-x.ns.jsonl", kind: c.kind, namespace: "ns", name: "c", raw: c.build(address, ca)}, r)
				if c.store && n != 1 {
					t.Errorf("%s %s: judged as %d store clients, want 1", stage, c.kind, n)
				}
				return f
			}
			// The column of a chart of the tree: it dials the stage's
			// address with the listener CA, the server of the tree serves
			// it and the judge finds nothing.
			if !serves(ports, tree) {
				t.Errorf("%s %s, chart of the tree: dials %s, the server of the tree serves %v", stage, c.kind, tree, ports)
			}
			if f := judge(tree, true); len(f) > 0 {
				t.Errorf("%s %s, chart of the tree: %v", stage, c.kind, f)
			}
			// The column of a pinned chart: it dials the plain address
			// with no CA. The first stage serves it, from the server of the
			// tree and from the pinned one, and the judge passes it. A later
			// stage tells clients to dial https: the judge finds the pinned
			// client and the kit cannot default there while the register
			// holds an entry.
			if stage == stagePlain {
				if !serves(ports, kitAddress) || !serves(pinnedServer, kitAddress) {
					t.Errorf("%s %s, pinned chart: %s is not served (tree %v, pinned %v)", stage, c.kind, kitAddress, ports, pinnedServer)
				}
				if f := judge(kitAddress, false); len(f) > 0 {
					t.Errorf("%s %s, pinned chart: %v", stage, c.kind, f)
				}
				if gate != nil {
					t.Errorf("%s: the stage gate refuses the first stage: %v", stage, gate)
				}
				continue
			}
			f := judge(kitAddress, false)
			if len(f) == 0 {
				t.Errorf("%s %s, pinned chart: the plain address passes the judge", stage, c.kind)
			}
			// A store client is found by its own rule too: not https, no CA.
			if c.store && !slices.ContainsFunc(f, func(s string) bool {
				return strings.HasPrefix(s, "store ") || strings.HasPrefix(s, "issuer ")
			}) {
				t.Errorf("%s %s, pinned chart: the store rule passes the plain server: %v", stage, c.kind, f)
			}
			if gate == nil {
				t.Errorf("%s: the stage gate lets the kit default here while a register entry dials plain", stage)
			}
		}
		// The server: a plain listener bound to the network is allowed
		// exactly at the stages whose ports serve 8200.
		listener := renderObject{file: "1.bp-openbao.openbao.jsonl", kind: "ConfigMap", namespace: "openbao", name: "openbao-config",
			raw: map[string]any{"data": map[string]any{"server.hcl": "listener \"tcp\" {\n  address = \"[::]:8200\"\n  tls_disable = 1\n}"}}}
		f, _ := judgeObject(listener, r)
		if bound := slices.Contains(ports, "8200"); bound == (len(f) > 0) {
			t.Errorf("%s: the server serves %v and the judge of its plain listener says %v", stage, ports, f)
		}
	}
	// The tls stage serves no plain listener to the network.
	if ports := defineOf(t, "platform/openbao/chart/templates/_helpers.tpl", `openbao\.listenerPorts`, stageTLS); ports != "[8202]" {
		t.Errorf("the tls stage serves %s, want [8202]", ports)
	}
}

// A render judged with no -stage is judged at the kit's default stage, read
// from slot 08: the pinned client's plain address passes at the first stage
// and fails at tls.
func TestRunRenderReadsTheKitStage(t *testing.T) {
	for _, c := range []struct {
		stage string
		want  int
	}{{stagePlain, 0}, {stageTLS, 1}} {
		root := t.TempDir()
		kit := filepath.Join(root, filepath.FromSlash(slot08))
		if err := os.MkdirAll(filepath.Dir(kit), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(kit, []byte("listenerStage: \"${OPENBAO_LISTENER_STAGE:="+c.stage+"}\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		store := `{"kind":"ClusterSecretStore","metadata":{"name":"v"},"spec":{"provider":{"vault":{"server":"` + kitAddress + `"}}}}`
		if err := os.WriteFile(filepath.Join(dir, "1.bp-x.ns.jsonl"), []byte(store+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		var out, errw strings.Builder
		if got := run([]string{"-root", root, "-render", dir}, &out, &errw); got != c.want {
			t.Errorf("default stage %s: exit %d, want %d\n%s%s", c.stage, got, c.want, out.String(), errw.String())
		}
	}
}
