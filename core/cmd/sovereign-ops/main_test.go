package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
)

// longStanding are subcommands the tool has carried since November or early
// December, named by literal: the two list lines of TestDispatch are built
// from the table itself, so an emptied or wrongly built table fails here.
var longStanding = []string{"release-build", "release-refs", "seed-repo", "sovereign-object"}

// minSubcommands is the size of the table on 18 December 2026. A new
// subcommand needs no edit here; a removal lowers it on purpose.
const minSubcommands = 20

// TestDispatch: a missing or unknown subcommand fails with exit code 1 and
// a result line that lists every subcommand; a known one ends with its own
// evidence, error and code.
func TestDispatch(t *testing.T) {
	if n := len(subcommands); n < minSubcommands {
		t.Errorf("the table holds %d subcommands, want at least %d", n, minSubcommands)
	}
	subcommands["probe"] = func(_ context.Context, args []string, _ io.Writer) ([]string, error) {
		if len(args) == 1 && args[0] == "--retry" {
			return []string{"tried"}, errors.Join(errors.New("probe"), ops.Transient(errors.New("no answer")))
		}
		return []string{"ran " + args[0]}, nil
	}
	defer delete(subcommands, "probe")
	// list is the keys of the table, sorted and joined as run prints them,
	// so a new subcommand edits no line of this test.
	names := make([]string, 0, len(subcommands))
	for n := range subcommands {
		names = append(names, n)
	}
	sort.Strings(names)
	list := strings.Join(names, " ")
	for _, args := range [][]string{nil, {"no-such"}} {
		checkList(t, args)
	}
	for _, c := range []struct {
		args []string
		code int
		line string
	}{
		{nil, 1, `{"command":"","result":"failed","evidence":[],"error":"usage: sovereign-ops <subcommand> [flags]; subcommands: [` + list + `]"}`},
		{[]string{"no-such"}, 1, `{"command":"no-such","result":"failed","evidence":[],"error":"unknown subcommand \"no-such\"; subcommands: [` + list + `]"}`},
		{[]string{"restore-drill", "--bucket", "s"}, 1, `{"command":"restore-drill","result":"failed","evidence":[],"error":"--key-backup is required; usage: restore-drill --key-backup <file> --bucket <name> --endpoint <url> --bucket-credentials <dir> --expect-resources <n> [--region <name>] [--state-key <key>] [--tofu-cli-config <file>] [--bao <bin>] [--tofu <bin>]"}`},
		{[]string{"decommission", "--bucket", "s"}, 1, `{"command":"decommission","result":"failed","evidence":[],"error":"--key-backup is required; usage: decommission --key-backup <file> --bucket <name> --endpoint <url> --bucket-credentials <dir> --module <dir> --inputs <dir> --confirm-fqdn <fqdn> [--region <name>] [--tofu-cli-config <file>] [--bao <bin>] [--tofu <bin>]"}`},
		{[]string{"decommission-check", "--bucket", "s"}, 1, `{"command":"decommission-check","result":"failed","evidence":[],"error":"--key-backup is required; usage: decommission-check --key-backup <file> --bucket <name> --endpoint <url> --bucket-credentials <dir> --module <dir> --inputs <dir> --confirm-fqdn <fqdn> [--region <name>] [--tofu-cli-config <file>] [--bao <bin>] [--tofu <bin>]"}`},
		{[]string{"independence-proof", "--phase", "nope"}, 1, `{"command":"independence-proof","result":"failed","evidence":[],"error":"usage: independence-proof [--phase call-home|hold|probes|region-verdict] [--hosts <urls>] [--call-home-timeout <s>] [--regions <names>] [--duration <s>] [--new-failures <n>] [--fqdn <fqdn>] [--run <id>] [--status-namespace <ns>] [--status-configmap <name>] [--variables-namespace <ns>] [--variables-name <configmap>] [--secondary-kubeconfigs <dir>] [--pull-secret-namespace <ns>] [--cert-namespace <ns>] [--cert-timeout <d>] [--mail-timeout <d>] [--api-url <url>] [--token-file <file>] [--plan-slug <plan>] [--org-timeout <d>] [--interval <d>] [--cleanup-timeout <d>] [--failed-regions <file>] [--own-region-failures <file>]"}`},
		{[]string{"independence-begin"}, 1, `{"command":"independence-begin","result":"failed","evidence":[],"error":"usage: independence-begin --run <id> [--status-namespace <ns>] [--status-configmap <name>]"}`},
		{[]string{"origin-login-drop", "--run", "r1"}, 1, `{"command":"origin-login-drop","result":"failed","evidence":[],"error":"usage: origin-login-drop --run <id> --variables-name <configmap> [--variables-namespace <ns>] [--pull-secret-namespace <ns>] [--secondary-kubeconfigs <dir>] [--status-namespace <ns>] [--status-configmap <name>]"}`},
		{[]string{"release-sync", "--channel", "stable"}, 1, `{"command":"release-sync","result":"failed","evidence":[],"error":"usage: release-sync"}`},
		{[]string{"pack-push", "x"}, 1, `{"command":"pack-push","result":"failed","evidence":[],"error":"usage: pack-push"}`},
		{[]string{"release-login", "x"}, 1, `{"command":"release-login","result":"failed","evidence":[],"error":"usage: release-login"}`},
		{[]string{"ca-pools"}, 1, `{"command":"ca-pools","result":"failed","evidence":[],"error":"usage: ca-pools <pool> [<pool> ...]"}`},
		{[]string{"seed-repo"}, 1, `{"command":"seed-repo","result":"failed","evidence":[],"error":"usage: seed-repo --region <id> --git-url <url> (--git-token-file <file> | --git-token-secret <namespace>/<name>) [--followers <id>,...] [--peer-kubeconfigs <folder>] [--repo <owner>/<name>]"}`},
		{[]string{"closure-copy", "--version", "1.0.0"}, 1, `{"command":"closure-copy","result":"failed","evidence":[],"error":"usage: closure-copy (--version <v> | --channel <c>) --to <host> --release-path <path> (--from <host> [--candidate <id> --candidate-kit <address>] [--proxy-projects <json> [--public-origins <json>] [--xpkg-path <path>]] [--platforms <os/arch>,... [--whole <file>] [--whole-out <file>]] [--node-platforms <os/arch>,...] [--set-channel <c>] [--pack-repo <git address> --git-credentials <dir> [--pack-path <path>]] | --verify-only [--node-platforms <os/arch>,...]) [--capabilities <NAME>=<value>,...] [--from-scheme https|http] [--to-scheme https|http] [--from-ca <file>] [--to-ca <file>] [--auth-file <file>]... [--to-login-dir <dir> | --to-auth-file <file>] [--to-dial <host>:<port>]"}`},
		{[]string{"bundle-load", "--input", "b.tar"}, 1, `{"command":"bundle-load","result":"failed","evidence":[],"error":"usage: bundle-load --input <file> --to <host> --release-path <path> [--auth-file <file>]... [--version <v>] [--capabilities <NAME>=<value>,...] [--to-scheme https|http] [--to-ca <file>]"}`},
		{[]string{"bundle-make", "--version", "1.0.0"}, 1, `{"command":"bundle-make","result":"failed","evidence":[],"error":"usage: bundle-make --version <v> --from <host> --release-path <path> --output <file> [--capabilities <NAME>=<value>,...] [--auth-file <file>]... [--from-scheme https|http] [--from-ca <file>]"}`},
		{[]string{"upstream-flip", "--fqdn", "t1.example.invalid"}, 1, `{"command":"upstream-flip","result":"failed","evidence":[],"error":"usage: upstream-flip --fqdn <fqdn> --git-url <url> --git-token-file <file> [--repo <owner>/<name>] [--kubeconfig-dir <dir>] [--timeout <d>] [--interval <d>] [--back]"}`},
		{[]string{"firstboot"}, 1, `{"command":"firstboot","result":"failed","evidence":[],"error":"usage: firstboot run (--want <version> | --document <https address> --document-region <region> --document-sha256 <sum> | --document-file <file or ->) [--root <dir>] [--values <file>] | render --values <file> --root <dir> | log-push [--root <dir>] [--values <file>] | retry-apply --file <file> [--root <dir>] | defaults --repo <dir> (--out <file> | --check <file>) | (machine-check | machine-prepare) --plan <file> | machine-content --want <version> --layer-sha256 <sum> | machine-remove [--installation <id>] [--erase-data] | machine-encryption [--turn-on | --rotate-key]"}`},
		{[]string{"node-packages"}, 1, `{"command":"node-packages","result":"failed","evidence":[],"error":"usage: node-packages --check | --host <directory>, both with --days <day,...> --from <HH:MM> --to <HH:MM> --zone <time zone> --finish <duration>"}`},
		{[]string{"node-registries"}, 1, `{"command":"node-registries","result":"failed","evidence":[],"error":"usage: node-registries --to <file> [--self-to <file>] [--hosted-rewrites <json>] [--namespace <ns>] [--name <configmap>]"}`},
		{[]string{"api-admission-gate", "x"}, 1, `{"command":"api-admission-gate","result":"failed","evidence":[],"error":"usage: sovereign-ops api-admission-gate --host <mounted root of the node> --policy <MutatingAdmissionPolicy> --release <namespace>/<HelmRelease> --namespace <namespace of the Gateways>"}`},
		{[]string{"node-ssh-trust", "x"}, 1, `{"command":"node-ssh-trust","result":"failed","evidence":[],"error":"usage: node-ssh-trust [--host <dir>] [--login <name>] [--principal <name>] [--namespace <ns>] [--name <configmap>]"}`},
		{[]string{"old-test-pods", "x"}, 1, `{"command":"old-test-pods","result":"failed","evidence":[],"error":"usage: old-test-pods"}`},
		{[]string{"listener-ca", "x"}, 1, `{"command":"listener-ca","result":"failed","evidence":[],"error":"usage: listener-ca [--ca-file <file>] [--namespace <ns>] [--reflect-to <ns>,...] [--peers <region>,... --domain <fqdn>]"}`},
		{[]string{"file-place", "--self"}, 1, `{"command":"file-place","result":"failed","evidence":[],"error":"usage: file-place (--from <file> --sha256 <hex> | --self) --to <file> [--every <duration>]"}`},
		{[]string{"roll-storage-nodes", "x"}, 1, `{"command":"roll-storage-nodes","result":"failed","evidence":[],"error":"usage: roll-storage-nodes [--status-configmap <name>] [--bootstrap-credentials-secret <namespace>/<name>] [--kubeconfig-dir <dir>] [--pod <name>] [--empty-limit <d>] [--replace-limit <d>] [--lock-ttl <d>] [--interval <d>]"}`},
		{[]string{"sovereign-object", "x"}, 1, `{"command":"sovereign-object","result":"failed","evidence":[],"error":"usage: sovereign-object"}`},
		{[]string{"flux-first", "x"}, 1, `{"command":"flux-first","result":"failed","evidence":[],"error":"usage: flux-first"}`},
		{[]string{"release-build", "--version", "1.0.0"}, 1, `{"command":"release-build","result":"failed","evidence":[],"error":"usage: release-build --commit <sha> --version <V> [--channel stable|candidate|edge] [--out <dir>] [--repo <checkout>] [--values <file>[+<file>]] [--upgrade-from <range>] (both repeatable) [--kit-only | --tofu-providers | --before-publish <charts of the cut>]"}`},
		{[]string{"parent-release"}, 1, `{"command":"parent-release","result":"failed","evidence":[],"error":"usage: sovereign-ops parent-release --bootstrap-credentials-secret=<namespace>/<name> [--status-configmap=<name>] [--workdir=<dir>] [--openbao-addr=<url>] [--openbao-role=<role>] [--openbao-jwt=<file>] [--provider-identity=<binary>] [--kubeconfig-dir=<dir>] [--peer-kubeconfigs-secret=<name>] [--key-id-field=<field>] [--git-url=<url>] [--repo=<owner>/<name>] [--git-token-secret=<namespace>/<name>/<key>] [--catalyst-api-url=<url>] --bucket-credentials-secret=<namespace>/<name> [--tree-dir=<dir>] [--tofu-cli-config=<file>] [--tofu=<binary>]"}`},
		{[]string{"rotate-credential"}, 1, `{"command":"rotate-credential","result":"failed","evidence":[],"error":"usage: rotate-credential (--first | --nonce <value|scheduled|none>) --request-id <job name> [--propagate-deadline <duration>] [--propagate-interval <duration>] [the flags of ownership-pivot]"}`},
		{[]string{"rotate-credential", "--nonce=none", "--request-id=credential-rotation-none"}, 0, `{"command":"rotate-credential","result":"success","evidence":["no rotation requested: the nonce is none"],"error":""}`},
		{[]string{"watch-clouds", "x"}, 1, `{"command":"watch-clouds","result":"failed","evidence":[],"error":"usage: sovereign-ops watch-clouds --status-configmap=<name> --openbao-addr=<url> --openbao-role=<role> --bucket-credentials-secret=<namespace/name> --repo=<owner/name> --git-token-secret=<namespace/name/key> [flags]"}`},
		{[]string{"probe", "x"}, 0, `{"command":"probe","result":"success","evidence":["ran x"],"error":""}`},
		{[]string{"probe", "--retry"}, 75, `{"command":"probe","result":"failed","evidence":["tried"],"error":"probe\ntransient: no answer"}`},
	} {
		var out bytes.Buffer
		if code := run(context.Background(), c.args, &out, io.Discard, ""); code != c.code || out.String() != c.line+"\n" {
			t.Fatalf("%q: exit code %d, line %s; want %d, %s", c.args, code, out.String(), c.code, c.line)
		}
	}
}

// checkList runs args and holds the list in the error of the result line to
// the table on its own terms: strictly sorted, so no name twice; every name
// a key of the table and as many names as keys; every long-standing
// subcommand among them.
func checkList(t *testing.T, args []string) {
	t.Helper()
	var out bytes.Buffer
	run(context.Background(), args, &out, io.Discard, "")
	var l ops.Line
	if err := json.Unmarshal(out.Bytes(), &l); err != nil {
		t.Fatalf("%q: line %s: %v", args, out.String(), err)
	}
	_, rest, ok := strings.Cut(l.Error, "; subcommands: [")
	if !ok || !strings.HasSuffix(rest, "]") {
		t.Fatalf("%q: no list of subcommands in the error %q", args, l.Error)
	}
	printed := strings.Fields(strings.TrimSuffix(rest, "]"))
	for i := 1; i < len(printed); i++ {
		if printed[i-1] >= printed[i] {
			t.Errorf("%q: the list is not sorted at %q, %q: %v", args, printed[i-1], printed[i], printed)
			break
		}
	}
	if len(printed) != len(subcommands) {
		t.Errorf("%q: the list holds %d names, the table %d keys: %v", args, len(printed), len(subcommands), printed)
	}
	for _, n := range printed {
		if _, ok := subcommands[n]; !ok {
			t.Errorf("%q: %q is listed but is no key of the table", args, n)
		}
	}
	for _, n := range longStanding {
		if !slices.Contains(printed, n) {
			t.Errorf("%q: the long-standing subcommand %q is missing from %v", args, n, printed)
		}
	}
}

// TestTheCutoverCallsKnownSubcommands: every subcommand a template of the
// cutover's chart calls is a key of the table.
func TestTheCutoverCallsKnownSubcommands(t *testing.T) {
	files, err := filepath.Glob("../../../platform/self-sovereign-cutover/chart/templates/*.yaml")
	if err != nil || len(files) == 0 {
		t.Fatalf("no template: %v", err)
	}
	called := map[string]bool{}
	for _, f := range files {
		raw, err := os.ReadFile(f) //nolint:gosec // G304: a template of this repository
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range regexp.MustCompile(`/ops/sovereign-ops ([a-z][a-z-]+)`).FindAllStringSubmatch(string(raw), -1) {
			called[m[1]] = true
			if _, ok := subcommands[m[1]]; !ok {
				t.Errorf("%s calls %q, which is no subcommand", filepath.Base(f), m[1])
			}
		}
	}
	for _, n := range []string{"cloud-opening", "egress-ways", "image-hosts", "release-owners"} {
		if !called[n] {
			t.Errorf("no template calls %s", n)
		}
	}
}
