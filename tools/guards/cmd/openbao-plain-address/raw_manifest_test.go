package main

// The raw manifests of clusters/_template/infrastructure at the three stages
// (SEC-330; docs/RUNBOOKS.md section 2.29). No template renders them: they
// read the address from the ConfigMap openbao-client-vars of
// bp-openbao, through the postBuild of the Kustomizations that apply them.
// The CA file is the same at every stage and stands in the manifests.
// The table renders that ConfigMap at every stage from the chart's own
// source, gives its values to the manifests as Flux does, and holds that
// every place dials what the server of the stage serves and names the CA the
// TLS listener needs. These are the seven places the register held.

import (
	"io/fs"
	"os"
	"regexp"
	"strings"
	"testing"
	"text/template"
)

const (
	caFile   = "/etc/openbao-listener-ca/ca.crt"
	varsFile = "platform/openbao/chart/templates/client-vars.yaml"
	infra    = "clusters/_template/infrastructure/"
)

// treeFile reads a file of the repository.
func treeFile(t *testing.T, file string) string {
	t.Helper()
	top, err := git(".", "rev-parse", "--show-toplevel")
	if err != nil {
		t.Fatal(err)
	}
	b, err := fs.ReadFile(os.DirFS(strings.TrimSpace(top)), file)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// clientVars renders the ConfigMap openbao-client-vars of the chart where
// clients dial address, and gives its data.
func clientVars(t *testing.T, address string) map[string]string {
	t.Helper()
	tpl, err := template.New("").Funcs(template.FuncMap{
		"dict": func(...any) any { return nil },
		"include": func(name string, _ any) string {
			if name != "openbao.baoAddr" {
				t.Errorf("%s takes the address from %s, want openbao.baoAddr", varsFile, name)
			}
			return address
		},
		"quote": func(s string) string { return `"` + s + `"` },
	}).Parse(treeFile(t, varsFile))
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	if err := tpl.Execute(&out, nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "name: openbao-client-vars\n  namespace: flux-system\n") {
		t.Errorf("%s does not render ConfigMap flux-system/openbao-client-vars:\n%s", varsFile, out.String())
	}
	vars := map[string]string{}
	for _, m := range regexp.MustCompile(`(?m)^  (OPENBAO_CLIENT_[A-Z_]+): "(.*)"$`).FindAllStringSubmatch(out.String(), -1) {
		vars[m[1]] = m[2]
	}
	return vars
}

// place is one file of the raw manifests: dials finds each address it dials,
// trusts what it says of the CA (a file argument, a store's caProvider, a
// mount), each with the number of times the file holds it.
type place struct {
	file   string
	dials  *regexp.Regexp
	count  int
	trusts map[string]int
}

var places = []place{
	{infra + "base/credential-rotation.yaml", regexp.MustCompile(`--openbao-addr=(\S+)`), 3, map[string]int{
		`- --openbao-ca-file=` + regexp.QuoteMeta(caFile):                            3,
		`name: openbao-listener-ca\n\s+mountPath: /etc/openbao-listener-ca\n`:        3,
		`- name: openbao-listener-ca\n\s+configMap:\n\s+name: openbao-listener-ca\n`: 3,
	}},
	{infra + "base/cloud-watch.yaml", regexp.MustCompile(`--openbao-addr=(\S+)`), 1, map[string]int{
		`- --openbao-ca-file=` + regexp.QuoteMeta(caFile):                            1,
		`name: openbao-listener-ca\n\s+mountPath: /etc/openbao-listener-ca\n`:        1,
		`- name: openbao-listener-ca\n\s+configMap:\n\s+name: openbao-listener-ca\n`: 1,
	}},
	{infra + "base/sovereign-base-secret-inputs.yaml", regexp.MustCompile(`(?m)^\s+server: "?([^"\s]+)`), 1, storeTrust},
	{infra + "base/tofu-state-token.yaml", regexp.MustCompile(`(?m)^\s+server: "?([^"\s]+)`), 1, storeTrust},
	{infra + "providers/base/provider-opentofu.yaml", regexp.MustCompile(`(?m)^\s+address\s+= "([^"]+)"|- name: VAULT_ADDR\n\s+value: "([^"]+)"`), 2, map[string]int{
		`name: openbao-listener-ca\n\s+mountPath: /etc/openbao-listener-ca\n`:        1,
		`- name: openbao-listener-ca\n\s+configMap:\n\s+name: openbao-listener-ca\n`: 1,
	}},
}

var storeTrust = map[string]int{`caProvider:\n\s+type: ConfigMap\n\s+name: openbao-listener-ca\n\s+key: ca\.crt\n`: 1}

func TestRawManifestsFollowTheStage(t *testing.T) {
	const host = "openbao.openbao.svc.cluster.local"
	for _, stage := range []string{stagePlain, stageBoth, stageTLS} {
		address := defineOf(t, "platform/openbao/chart/templates/_helpers.tpl", `openbao\.listenerAddress`, map[string]any{"stage": stage, "host": host})
		ports := strings.Split(strings.Trim(defineOf(t, "platform/openbao/chart/templates/_helpers.tpl", `openbao\.listenerPorts`, stage), "[]"), ",")
		want := "https://" + host + ":8202"
		if stage == stagePlain {
			// The first stage dials the address the register held.
			want = kitAddress
		}
		vars := clientVars(t, address)
		if len(vars) == 0 {
			t.Errorf("%s: %s holds no variable", stage, varsFile)
		}
		// Flux writes a value into YAML without quotes, where an empty one
		// is null: no variable is empty at any stage.
		for k, v := range vars {
			if v == "" {
				t.Errorf("%s: %s holds %s empty, which Flux applies as null", stage, varsFile, k)
			}
		}
		subst := func(s string) string {
			for k, v := range vars {
				s = strings.ReplaceAll(s, "${"+k+"}", v)
			}
			return s
		}
		for _, p := range places {
			body := subst(treeFile(t, p.file))
			found := p.dials.FindAllStringSubmatch(body, -1)
			if len(found) != p.count {
				t.Errorf("%s %s: %d addresses, want %d", stage, p.file, len(found), p.count)
			}
			for _, m := range found {
				if got := strings.Join(m[1:], ""); got != want || !serves(ports, got) {
					t.Errorf("%s %s: dials %s, want %s; the server serves %v", stage, p.file, got, want, ports)
				}
			}
			for re, n := range p.trusts {
				if got := len(regexp.MustCompile(re).FindAllString(body, -1)); got != n {
					t.Errorf("%s %s: holds %q %d times, want %d", stage, p.file, re, got, n)
				}
			}
		}
		// The engine pod: the vault provider of the day-2 modules and the key
		// provider of the state read the CA file from the environment, at every
		// stage: the CA is there at every stage, and an empty value is null.
		engine := subst(treeFile(t, infra+"providers/base/provider-opentofu.yaml"))
		for _, name := range []string{"VAULT_CACERT", "BAO_CACERT"} {
			if !strings.Contains(engine, "- name: "+name+"\n                  value: "+caFile+"\n") {
				t.Errorf("%s: the engine pod has no %s with value %q", stage, name, caFile)
			}
		}
	}
}

// A day-2 module names no address of its own: its vault provider reads the
// VAULT_ADDR of the engine pod.
func TestDay2ModulesNameNoAddress(t *testing.T) {
	block := regexp.MustCompile(`(?s)\nprovider "vault" \{.*?\n\}`)
	for _, name := range []string{"objectbucket", "postgresinstance"} {
		file := "infra/providers/huawei/day2/" + name + "/versions.tf"
		b := block.FindString(treeFile(t, file))
		if b == "" {
			t.Errorf("%s has no provider block of vault", file)
		}
		if regexp.MustCompile(`(?m)^\s+address\s*=`).MatchString(b) {
			t.Errorf("%s: its vault provider names an address, which no stage moves", file)
		}
	}
}

// The Kustomizations that apply the raw manifests read the ConfigMap, and not
// as optional: Flux waits for it and never applies an empty address.
func TestKustomizationsReadTheClientVars(t *testing.T) {
	for _, file := range []string{
		"clusters/_template/root/base-primary/infrastructure-providers.yaml",
		infra + "providers/infrastructure-config-kustomization.yaml",
	} {
		body := regexp.MustCompile(`(?m)^\s*#.*\n`).ReplaceAllString(treeFile(t, file), "")
		m := regexp.MustCompile(`- kind: ConfigMap\n\s+name: openbao-client-vars\n(.*)`).FindStringSubmatch(body)
		if m == nil {
			t.Errorf("%s does not substitute from openbao-client-vars", file)
			continue
		}
		if strings.Contains(m[1], "optional") {
			t.Errorf("%s reads openbao-client-vars as optional", file)
		}
	}
}
