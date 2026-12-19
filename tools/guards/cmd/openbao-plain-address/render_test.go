package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A store client that passes: https, the listener CA named.
const goodStore = `{"apiVersion":"external-secrets.io/v1","kind":"ClusterSecretStore","metadata":{"name":"vault-region1"},"spec":{"provider":{"vault":{"server":"https://openbao.openbao.svc.cluster.local:8202","caProvider":{"type":"ConfigMap","name":"openbao-listener-ca","key":"ca.crt","namespace":"external-secrets-system"}}}}}`

func writeRender(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestRunRender(t *testing.T) {
	addr := scheme + "openbao.openbao.svc.cluster.local" + port
	cases := []struct {
		name   string
		object string // one more line of 2.bp-x.ns.jsonl
		want   int
		find   string
	}{
		{"a store client with https and its CA passes", "", 0, "OK, the render of the kit (1 objects, 1 store clients)"},
		{"a plain store address fails",
			`{"kind":"SecretStore","metadata":{"name":"s","namespace":"a"},"spec":{"provider":{"vault":{"server":"` + addr + `","caProvider":{"name":"openbao-listener-ca"}}}}}`,
			1, "plain 2.bp-x.ns.jsonl SecretStore a/s spec.provider.vault.server"},
		{"an http store address on 8202 fails as not https",
			`{"kind":"SecretStore","metadata":{"name":"s"},"spec":{"provider":{"vault":{"server":"http://openbao.openbao.svc:8202","caBundle":"Zm9v"}}}}`,
			1, "store 2.bp-x.ns.jsonl SecretStore ns/s spec.provider.vault.server: \"http://openbao.openbao.svc:8202\" is not an https address"},
		{"a store without a CA fails",
			`{"kind":"ClusterSecretStore","metadata":{"name":"s"},"spec":{"provider":{"vault":{"server":"https://openbao.openbao.svc:8202"}}}}`,
			1, "store 2.bp-x.ns.jsonl ClusterSecretStore ns/s spec.provider.vault: names no CA (caBundle or caProvider)"},
		{"a VaultDynamicSecret without a CA fails",
			`{"kind":"VaultDynamicSecret","metadata":{"name":"d"},"spec":{"provider":{"server":"https://openbao.openbao.svc:8202"}}}`,
			1, "store 2.bp-x.ns.jsonl VaultDynamicSecret ns/d spec.provider: names no CA"},
		{"a VaultDynamicSecret with its CA passes",
			`{"kind":"VaultDynamicSecret","metadata":{"name":"d"},"spec":{"provider":{"server":"https://openbao.openbao.svc:8202","caProvider":{"name":"openbao-listener-ca"}}}}`,
			0, "(2 objects, 2 store clients)"},
		{"a vault issuer without a CA fails",
			`{"kind":"ClusterIssuer","metadata":{"name":"i"},"spec":{"vault":{"server":"https://openbao.openbao.svc:8202","path":"pki/sign/x"}}}`,
			1, "issuer 2.bp-x.ns.jsonl ClusterIssuer ns/i spec.vault: names no CA (caBundle or caBundleSecretRef)"},
		{"a vault issuer with a CA Secret passes",
			`{"kind":"Issuer","metadata":{"name":"i"},"spec":{"vault":{"server":"https://openbao.openbao.svc:8202","caBundleSecretRef":{"name":"x"}}}}`,
			0, "(2 objects, 2 store clients)"},
		{"an issuer that is not of vault is not a store client",
			`{"kind":"ClusterIssuer","metadata":{"name":"i"},"spec":{"ca":{"secretName":"x"}}}`,
			0, "(2 objects, 1 store clients)"},
		{"a SecretStore of another provider is not a store client",
			`{"kind":"SecretStore","metadata":{"name":"k"},"spec":{"provider":{"kubernetes":{"server":{"url":"https://kubernetes.default"}}}}}`,
			0, "(2 objects, 1 store clients)"},
		{"BAO_SKIP_VERIFY on in an env fails",
			`{"kind":"Job","metadata":{"name":"j"},"spec":{"template":{"spec":{"containers":[{"env":[{"name":"BAO_SKIP_VERIFY","value":"true"}]}]}}}}`,
			1, "skip 2.bp-x.ns.jsonl Job ns/j spec.template.spec.containers[0].env[0].value: BAO_SKIP_VERIFY=true"},
		{"VAULT_SKIP_VERIFY off in an env passes",
			`{"kind":"Job","metadata":{"name":"j"},"spec":{"template":{"spec":{"containers":[{"env":[{"name":"VAULT_SKIP_VERIFY","value":"false"}]}]}}}}`,
			0, "(2 objects, 1 store clients)"},
		{"an exported skip in a script fails",
			`{"kind":"ConfigMap","metadata":{"name":"c"},"data":{"run.sh":"set -e\nexport VAULT_SKIP_VERIFY=1\nbao status"}}`,
			1, "skip 2.bp-x.ns.jsonl ConfigMap ns/c data.run.sh: export VAULT_SKIP_VERIFY=1"},
		{"-tls-skip-verify on a CLI line fails",
			`{"kind":"Job","metadata":{"name":"j"},"spec":{"template":{"spec":{"containers":[{"args":["bao status -tls-skip-verify"]}]}}}}`,
			1, "skip 2.bp-x.ns.jsonl Job ns/j spec.template.spec.containers[0].args[0]: bao status -tls-skip-verify"},
		{"tls_skip_verify on in HCL fails",
			`{"kind":"ConfigMap","metadata":{"name":"c"},"data":{"agent.hcl":"vault {\n  tls_skip_verify = true\n}"}}`,
			1, "data.agent.hcl: tls_skip_verify = true"},
		{"a plain listener served to the network fails",
			`{"kind":"ConfigMap","metadata":{"name":"c"},"data":{"server.hcl":"listener \"tcp\" {\n  address = \"[::]:8200\"\n  tls_disable = 1\n}"}}`,
			1, "skip 2.bp-x.ns.jsonl ConfigMap ns/c data.server.hcl: tls_disable = 1"},
		{"a plain listener on loopback is its own pod's",
			`{"kind":"ConfigMap","metadata":{"name":"c"},"data":{"scratch.hcl":"listener \"tcp\" {\n  address = \"127.0.0.1:8300\"\n  tls_disable = 1\n}\nlistener \"tcp\" {\n  address = \"[::]:8202\"\n}"}}`,
			0, "(2 objects, 1 store clients)"},
		{"the second listener of a string is judged by its own address",
			`{"kind":"ConfigMap","metadata":{"name":"c"},"data":{"server.hcl":"listener \"tcp\" {\n  address = \"127.0.0.1:8204\"\n}\nlistener \"tcp\" {\n  address = \"[::]:8200\"\n  tls_disable = \"true\"\n}"}}`,
			1, "data.server.hcl: tls_disable = \"true"},
		{"curl -k on a line that names OpenBao fails",
			`{"kind":"Job","metadata":{"name":"j"},"spec":{"template":{"spec":{"containers":[{"command":["curl -sfk https://openbao.openbao.svc:8202/v1/sys/health"]}]}}}}`,
			1, "skip 2.bp-x.ns.jsonl Job ns/j spec.template.spec.containers[0].command[0]: curl -sfk"},
		{"curl --insecure elsewhere is not a client of OpenBao",
			`{"kind":"Job","metadata":{"name":"j"},"spec":{"template":{"spec":{"containers":[{"command":["curl --insecure https://example.test/"]}]}}}}`,
			0, "(2 objects, 1 store clients)"},
		{"insecureSkipVerify true in an object that names OpenBao fails",
			`{"kind":"BackendTLSPolicy","metadata":{"name":"openbao"},"spec":{"tls":{"insecureSkipVerify":true}}}`,
			1, "skip 2.bp-x.ns.jsonl BackendTLSPolicy ns/openbao spec.tls.insecureSkipVerify: insecureSkipVerify: true"},
		{"insecureSkipVerify false in an object that names OpenBao passes",
			`{"kind":"BackendTLSPolicy","metadata":{"name":"openbao"},"spec":{"tls":{"insecureSkipVerify":false,"skipVerify":"false"}}}`,
			0, "(2 objects, 1 store clients)"},
		{"a numeric insecure in an object that names OpenBao is judged by its value",
			`{"kind":"BackendTLSPolicy","metadata":{"name":"openbao"},"spec":{"tls":{"insecure":1,"skipVerify":0}}}`,
			1, "skip 2.bp-x.ns.jsonl BackendTLSPolicy ns/openbao spec.tls.insecure: insecure: 1"},
		{"a network listener before a plain loopback one is judged by its own block",
			`{"kind":"ConfigMap","metadata":{"name":"c"},"data":{"server.hcl":"listener \"tcp\" {\n  address = \"[::]:8202\"\n}\nlistener \"tcp\" {\n  address = \"127.0.0.1:8300\"\n  tls_disable = 1\n}"}}`,
			0, "(2 objects, 1 store clients)"},
		{"insecure true in an object that does not name OpenBao is not judged",
			`{"kind":"Thing","metadata":{"name":"registry"},"spec":{"insecure":true}}`,
			0, "(2 objects, 1 store clients)"},
		{"a test hook is not read",
			`{"kind":"Pod","metadata":{"name":"t","annotations":{"helm.sh/hook":"test"}},"spec":{"containers":[{"args":["` + addr + `"]}]}}`,
			0, "(1 objects, 1 store clients)"},
		{"a pre-install hook is read",
			`{"kind":"Job","metadata":{"name":"h","annotations":{"helm.sh/hook":"pre-install"}},"spec":{"template":{"spec":{"containers":[{"args":["` + addr + `"]}]}}}}`,
			1, "plain 2.bp-x.ns.jsonl Job ns/h"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			body := goodStore + "\n\nnull\n"
			if c.object != "" {
				body += c.object + "\n"
			}
			dir := writeRender(t, map[string]string{"2.bp-x.ns.jsonl": body})
			var out, errw bytes.Buffer
			if got := run([]string{"-render", dir, "-stage", stageTLS}, &out, &errw); got != c.want {
				t.Fatalf("exit %d, want %d\n%s%s", got, c.want, out.String(), errw.String())
			}
			if !strings.Contains(out.String(), c.find) {
				t.Fatalf("the output lacks %q:\n%s", c.find, out.String())
			}
		})
	}
}

func TestRunRenderStops(t *testing.T) {
	cases := []struct {
		name  string
		files map[string]string
		find  string
	}{
		{"an empty folder", map[string]string{}, "holds no release render"},
		{"a render without a store client", map[string]string{"1.bp-x.ns.jsonl": `{"kind":"ConfigMap","metadata":{"name":"c"}}`}, "holds no store client"},
		{"a line that is not JSON", map[string]string{"1.bp-x.ns.jsonl": goodStore + "\n{nope\n"}, "1.bp-x.ns.jsonl:2: not a JSON object"},
		{"a file name without its parts", map[string]string{"x.jsonl": goodStore}, "the name is not <n>.<chart>.<namespace>.jsonl"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := writeRender(t, c.files)
			var out, errw bytes.Buffer
			if got := run([]string{"-render", dir}, &out, &errw); got != 2 {
				t.Fatalf("exit %d, want 2\n%s%s", got, out.String(), errw.String())
			}
			if !strings.Contains(errw.String(), c.find) {
				t.Fatalf("the error lacks %q:\n%s", c.find, errw.String())
			}
		})
	}
	var out, errw bytes.Buffer
	if got := run([]string{"-render", filepath.Join(t.TempDir(), "absent")}, &out, &errw); got != 2 {
		t.Fatalf("an absent folder: exit %d, want 2", got)
	}
}

func TestRunRenderNamespace(t *testing.T) {
	// The object's own namespace wins over the release's; the release's is
	// the default.
	dir := writeRender(t, map[string]string{"7.bp-y.rel.jsonl": goodStore + "\n" +
		`{"kind":"SecretStore","metadata":{"name":"s","namespace":"own"},"spec":{"provider":{"vault":{"server":"https://x:8202"}}}}` + "\n"})
	var out, errw bytes.Buffer
	if got := run([]string{"-render", dir, "-stage", stageTLS}, &out, &errw); got != 1 {
		t.Fatalf("exit %d, want 1", got)
	}
	for _, want := range []string{"SecretStore own/s", "openbao-plain-address: 1 findings in the render of the kit (2 objects, 2 store clients)"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("the output lacks %q:\n%s", want, out.String())
		}
	}
}
