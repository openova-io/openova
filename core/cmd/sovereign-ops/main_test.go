package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
)

// TestDispatch: a missing or unknown subcommand fails with exit code 1 and
// a result line; a known one ends with its own evidence, error and code.
func TestDispatch(t *testing.T) {
	subcommands["probe"] = func(_ context.Context, args []string, _ io.Writer) ([]string, error) {
		if len(args) == 1 && args[0] == "--retry" {
			return []string{"tried"}, errors.Join(errors.New("probe"), ops.Transient(errors.New("no answer")))
		}
		return []string{"ran " + args[0]}, nil
	}
	defer delete(subcommands, "probe")
	for _, c := range []struct {
		args []string
		code int
		line string
	}{
		{nil, 1, `{"command":"","result":"failed","evidence":[],"error":"usage: sovereign-ops <subcommand> [flags]; subcommands: [bundle-load bundle-make closure-copy file-place independence-begin independence-proof node-registries node-ssh-trust origin-login-drop ownership-pivot parent-release probe release-build release-login release-refs release-sync restore-drill rotate-credential seed-repo sovereign-object upstream-flip]"}`},
		{[]string{"no-such"}, 1, `{"command":"no-such","result":"failed","evidence":[],"error":"unknown subcommand \"no-such\"; subcommands: [bundle-load bundle-make closure-copy file-place independence-begin independence-proof node-registries node-ssh-trust origin-login-drop ownership-pivot parent-release probe release-build release-login release-refs release-sync restore-drill rotate-credential seed-repo sovereign-object upstream-flip]"}`},
		{[]string{"restore-drill", "--bucket", "s"}, 1, `{"command":"restore-drill","result":"failed","evidence":[],"error":"--key-backup is required; usage: restore-drill --key-backup <file> --bucket <name> --endpoint <url> --bucket-credentials <dir> --expect-resources <n> [--region <name>] [--state-key <key>] [--tofu-cli-config <file>] [--bao <bin>] [--tofu <bin>]"}`},
		{[]string{"independence-proof", "--phase", "nope"}, 1, `{"command":"independence-proof","result":"failed","evidence":[],"error":"usage: independence-proof [--phase call-home|hold|probes] [--hosts <urls>] [--call-home-timeout <s>] [--regions <names>] [--duration <s>] [--new-failures <n>] [--fqdn <fqdn>] [--run <id>] [--status-namespace <ns>] [--status-configmap <name>] [--variables-namespace <ns>] [--variables-name <configmap>] [--secondary-kubeconfigs <dir>] [--pull-secret-namespace <ns>] [--cert-namespace <ns>] [--cert-timeout <d>] [--mail-timeout <d>] [--api-url <url>] [--token-file <file>] [--plan-slug <plan>] [--org-timeout <d>] [--interval <d>] [--cleanup-timeout <d>]"}`},
		{[]string{"independence-begin"}, 1, `{"command":"independence-begin","result":"failed","evidence":[],"error":"usage: independence-begin --run <id> [--status-namespace <ns>] [--status-configmap <name>]"}`},
		{[]string{"origin-login-drop", "--run", "r1"}, 1, `{"command":"origin-login-drop","result":"failed","evidence":[],"error":"usage: origin-login-drop --run <id> --variables-name <configmap> [--variables-namespace <ns>] [--pull-secret-namespace <ns>] [--secondary-kubeconfigs <dir>] [--status-namespace <ns>] [--status-configmap <name>]"}`},
		{[]string{"release-sync", "--channel", "stable"}, 1, `{"command":"release-sync","result":"failed","evidence":[],"error":"usage: release-sync"}`},
		{[]string{"release-login", "x"}, 1, `{"command":"release-login","result":"failed","evidence":[],"error":"usage: release-login"}`},
		{[]string{"seed-repo"}, 1, `{"command":"seed-repo","result":"failed","evidence":[],"error":"usage: seed-repo --region <id> --git-url <url> --git-token-file <file> [--repo <owner>/<name>]"}`},
		{[]string{"closure-copy", "--version", "1.0.0"}, 1, `{"command":"closure-copy","result":"failed","evidence":[],"error":"usage: closure-copy (--version <v> | --channel <c>) --to <host> --release-path <path> (--from <host> [--set-channel <c>] [--pack-repo <git address> --git-credentials <dir> [--pack-path <path>]] | --verify-only) [--from-scheme https|http] [--to-scheme https|http] [--from-ca <file>] [--to-ca <file>] [--auth-file <file>]... [--to-login-dir <dir>]"}`},
		{[]string{"bundle-load", "--input", "b.tar"}, 1, `{"command":"bundle-load","result":"failed","evidence":[],"error":"usage: bundle-load --input <file> --to <host> --release-path <path> [--auth-file <file>]... [--version <v>] [--to-scheme https|http] [--to-ca <file>]"}`},
		{[]string{"bundle-make", "--version", "1.0.0"}, 1, `{"command":"bundle-make","result":"failed","evidence":[],"error":"usage: bundle-make --version <v> --from <host> --release-path <path> --output <file> [--auth-file <file>]... [--from-scheme https|http] [--from-ca <file>]"}`},
		{[]string{"upstream-flip", "--fqdn", "t1.example.invalid"}, 1, `{"command":"upstream-flip","result":"failed","evidence":[],"error":"usage: upstream-flip --fqdn <fqdn> --git-url <url> --git-token-file <file> [--repo <owner>/<name>] [--kubeconfig-dir <dir>] [--timeout <d>] [--interval <d>]"}`},
		{[]string{"node-registries"}, 1, `{"command":"node-registries","result":"failed","evidence":[],"error":"usage: node-registries --to <file> [--self-to <file>] [--hosted-rewrites <json>] [--namespace <ns>] [--name <configmap>]"}`},
		{[]string{"node-ssh-trust", "x"}, 1, `{"command":"node-ssh-trust","result":"failed","evidence":[],"error":"usage: node-ssh-trust [--host <dir>] [--login <name>] [--principal <name>] [--namespace <ns>] [--name <configmap>]"}`},
		{[]string{"file-place", "--self"}, 1, `{"command":"file-place","result":"failed","evidence":[],"error":"usage: file-place (--from <file> --sha256 <hex> | --self) --to <file> [--every <duration>]"}`},
		{[]string{"sovereign-object", "x"}, 1, `{"command":"sovereign-object","result":"failed","evidence":[],"error":"usage: sovereign-object"}`},
		{[]string{"release-build", "--version", "1.0.0"}, 1, `{"command":"release-build","result":"failed","evidence":[],"error":"usage: release-build --commit <sha> --version <V> [--channel stable|candidate|edge] [--out <dir>] [--repo <checkout>] [--values <file>[+<file>]] [--upgrade-from <range>] (both repeatable) [--kit-only]"}`},
		{[]string{"parent-release"}, 1, `{"command":"parent-release","result":"failed","evidence":[],"error":"usage: sovereign-ops parent-release --bootstrap-credentials-secret=<namespace>/<name> [--status-configmap=<name>] [--workdir=<dir>] [--openbao-addr=<url>] [--openbao-role=<role>] [--openbao-jwt=<file>] [--provider-identity=<binary>] [--kubeconfig-dir=<dir>] [--key-id-field=<field>] [--git-url=<url>] [--repo=<owner>/<name>] [--git-token-secret=<namespace>/<name>/<key>]"}`},
		{[]string{"rotate-credential"}, 1, `{"command":"rotate-credential","result":"failed","evidence":[],"error":"usage: rotate-credential --nonce <value|scheduled|none> --request-id <job name> [--propagate-deadline <duration>] [--propagate-interval <duration>] [the flags of ownership-pivot]"}`},
		{[]string{"rotate-credential", "--nonce=none", "--request-id=credential-rotation-none"}, 0, `{"command":"rotate-credential","result":"success","evidence":["no rotation requested: the nonce is none"],"error":""}`},
		{[]string{"probe", "x"}, 0, `{"command":"probe","result":"success","evidence":["ran x"],"error":""}`},
		{[]string{"probe", "--retry"}, 75, `{"command":"probe","result":"failed","evidence":["tried"],"error":"probe\ntransient: no answer"}`},
	} {
		var out bytes.Buffer
		if code := run(context.Background(), c.args, &out, io.Discard, ""); code != c.code || out.String() != c.line+"\n" {
			t.Fatalf("%q: exit code %d, line %s; want %d, %s", c.args, code, out.String(), c.code, c.line)
		}
	}
}
