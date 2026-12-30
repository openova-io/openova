// #4637 / #4664 — registry-pivot KUBELET-HAIRPIN regression test.
//
// THE BUG (live wedge f7464ffc / omantel.biz, kom4dc). The self-sovereignty
// cutover wedges at step-07 (catalyst-api-env-patch, 7/11, 54%). That step
// restarts catalyst-api with the registry-pivoted image
// `registry.<sov-fqdn>/openova-io/openova/catalyst-api:<tag>`. The new pod
// ErrImagePulls `dial tcp <public-EIP>:443: i/o timeout` because the pivot
// routed the kubelet's pull at `https://registry.<sov-fqdn>` — which the NODE
// resolver pins to the cluster's PUBLIC gateway EIP (cloudinit-worker.tftpl
// /etc/hosts). On a no-hairpin cloud the kubelet cannot dial its own cluster's
// public EIP. The image IS in local Harbor; only the kubelet/node path lacked a
// node-reachable mirror endpoint.
//
// THE FIX — two layers, both NODE-REACHABLE, never the public hairpin EIP:
//
//	#4638 (chart 0.1.91, the ORIGINAL fix): the pivot DaemonSet resolved
//	harbor-core's node-routable ClusterIP and pointed the containerd `[host]`
//	mirror endpoints at `http://<clusterip>:<port>` instead of
//	`https://registry.<sov-fqdn>` — via a `write_hosts_toml` /
//	`upstream_mirrors=` shell mechanism.
//
//	#4975/#4977 (the contract THIS test asserts): every node writes one
//	containerd certs.d entry per upstream host that resolves it DIRECTLY to
//	the local Harbor (write_offline_mirror_hosts).
//
//	SOV-250: the node keeps no route to a registry outside the Sovereign.
//	The Dragonfly upstream flip is gone (the proxy's upstream is the local
//	registry from the start), and once SOVEREIGN_CONSUME is local the node's
//	registries.yaml is the file sovereign-ops renders from the variables
//	document: every name lists only the local registry (sovereign-ops
//	node-registries keep, install and compare; restore and own put the
//	node's own file back on v2 with origin, v1 and rollback). A node acks
//	only what it checked; a document not read, a missing key or a failed
//	operation changes nothing and writes no ack, and the next sweep tries
//	again. The sweep tests below run the shell that picks the target and
//	decides when to keep, install, compare, restore and ack.
//
// What this test proves — against the REAL chart shell code (functions are
// sliced verbatim out of
// platform/self-sovereign-cutover/chart/templates/04-registry-pivot-daemonset.yaml
// and executed in /bin/sh), NOT a hand-copied duplicate.
package handler

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/upstream"
)

// repoRootForPivotTest walks up from this test file to the monorepo root (the
// dir containing platform/self-sovereign-cutover).
func repoRootForPivotTest(t *testing.T) string {
	t.Helper()
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	dir := filepath.Dir(thisFile)
	for i := 0; i < 12; i++ {
		if _, err := os.Stat(filepath.Join(dir, "platform", "self-sovereign-cutover", "chart")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	t.Skip("monorepo root (platform/self-sovereign-cutover) not found from test cwd — skipping chart-script test")
	return ""
}

// pivotChartScript reads the chart template that carries the registry-pivot
// shell script (the `data.pivot.sh` ConfigMap block).
func pivotChartScript(t *testing.T) string {
	t.Helper()
	root := repoRootForPivotTest(t)
	chartPath := filepath.Join(root, "platform", "self-sovereign-cutover", "chart",
		"templates", "04-registry-pivot-daemonset.yaml")
	raw, err := os.ReadFile(chartPath)
	if err != nil {
		t.Fatalf("read chart template: %v", err)
	}
	return string(raw)
}

// sliceShellFn extracts a `    <name>() { ... }` shell function VERBATIM from
// the chart template — from the function header to the matching closing brace at
// column 4 (`    }`), the indent used in the chart's `data: |` block. Slicing the
// real chart code (vs a hand-copied duplicate) is what makes this a regression
// test of the SHIPPED script, not of a stale mirror of it. The Helm `{{ }}`
// directives live in the YAML envelope OUTSIDE these function bodies, so each
// sliced fragment runs in a plain shell with no template rendering.
func sliceShellFn(t *testing.T, chartScript, name string) string {
	t.Helper()
	header := "    " + name + "() {"
	startIdx := strings.Index(chartScript, header)
	if startIdx < 0 {
		t.Fatalf("could not locate %s() definition in chart pivot script", name)
	}
	rest := chartScript[startIdx:]
	endRe := regexp.MustCompile(`(?m)^    \}$`)
	loc := endRe.FindStringIndex(rest)
	if loc == nil {
		t.Fatalf("could not locate end of %s() function", name)
	}
	return rest[:loc[1]] + "\n"
}

// TestRegistryPivotOfflineMirrorPerHostRewrite asserts the CURRENT #4975/
// #4977 offline-mirror contract: write_offline_mirror_hosts RETIRES the
// legacy dfdaemon `_default/hosts.toml` catch-all and writes PER-UPSTREAM-
// HOST certs.d entries — a project host (ghcr.io:proxy-ghcr) resolves to
// the local Harbor project path with override_path, the mothership host
// (empty project) is a pure host swap with the path preserved, and the
// local registry gets a self-trust entry. The old contract this replaces
// (write_default_mirror + node-local dfdaemon `_default` catch-all) died
// in #4977: under the deny-egress hold a dfdaemon back-to-source only
// serves node-cached images, so the catch-all was superseded by the
// complete-local-mirror per-host rewrite — the pre-#4977 test sliced a
// function that no longer exists and left main CI red (same shape as the
// #4684 note on the flip test below).
func TestRegistryPivotOfflineMirrorPerHostRewrite(t *testing.T) {
	chart := pivotChartScript(t)

	writeHosts := pivotWriterFns(t, chart)

	const localHost = "registry.t99.omani.works"
	certsD := t.TempDir()

	// Seed a legacy dfdaemon catch-all, first line the mark the #4639 pivot
	// wrote — the function MUST retire it (and only it: SOV-132, a k3s-written
	// _default is kept; tests/registry-pivot-keeps-k3s-files.sh).
	if err := os.MkdirAll(filepath.Join(certsD, "_default"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(certsD, "_default", "hosts.toml"),
		[]byte("# managed by bp-self-sovereign-cutover registry-pivot (#4639) — DO NOT EDIT\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Harness: env the function reads (certs_d, LOCAL_REGISTRY_HOST,
	// HOST_PROJECT_MAP, NODE_NAME), source the sliced chart function, run it.
	script := `set -u
certs_d="` + certsD + `"
LOCAL_REGISTRY_HOST="` + localHost + `"
HOST_PROJECT_MAP="ghcr.io:proxy-ghcr harbor.openova.io"
NODE_NAME=test-node
` + writeHosts + `
write_offline_mirror_hosts
`
	runShell(t, script)

	// (1) The legacy `_default` catch-all is retired.
	if _, err := os.Stat(filepath.Join(certsD, "_default", "hosts.toml")); !os.IsNotExist(err) {
		t.Errorf("_default/hosts.toml still present — the legacy dfdaemon catch-all must be retired (#4975)")
	}
	// (2) Self-trust entry for direct openova-io host-drop pulls.
	selfToml := readToml(t, filepath.Join(certsD, localHost, "hosts.toml"))
	if !strings.Contains(selfToml, `server = "https://`+localHost+`"`) ||
		!strings.Contains(selfToml, "skip_verify = true") {
		t.Errorf("local self-trust hosts.toml wrong; got:\n%s", selfToml)
	}
	// (3) Project host: resolves to the local Harbor PROJECT path with
	// override_path (a pull of ghcr.io/<repo> lands on /v2/proxy-ghcr/<repo>).
	ghcrToml := readToml(t, filepath.Join(certsD, "ghcr.io", "hosts.toml"))
	if !strings.Contains(ghcrToml, `[host."https://`+localHost+`/v2/proxy-ghcr"]`) {
		t.Errorf("ghcr.io hosts.toml must mirror to the local Harbor project path; got:\n%s", ghcrToml)
	}
	if !strings.Contains(ghcrToml, "override_path = true") {
		t.Errorf("ghcr.io hosts.toml missing override_path = true (containerd would append its own /v2); got:\n%s", ghcrToml)
	}
	// (4) Mothership host: pure host swap, path PRESERVED (no override_path —
	// the pulled path already carries the proxy-<x> project segment).
	moToml := readToml(t, filepath.Join(certsD, "harbor.openova.io", "hosts.toml"))
	if !strings.Contains(moToml, `[host."https://`+localHost+`"]`) {
		t.Errorf("harbor.openova.io hosts.toml must host-swap to the local registry; got:\n%s", moToml)
	}
	if strings.Contains(moToml, "override_path") {
		t.Errorf("harbor.openova.io hosts.toml must NOT set override_path (path carries the proxy-<x> segment); got:\n%s", moToml)
	}
	// (5) §854 guard: no NodePort-range port anywhere in the generated mirrors.
	for _, toml := range []string{selfToml, ghcrToml, moToml} {
		if regexp.MustCompile(`:3[0-2][0-9]{3}`).MatchString(toml) {
			t.Errorf("generated hosts.toml carries a NodePort-range port — forbidden (§854):\n%s", toml)
		}
	}
}

// TestRegistryPivotScriptKeepsNoOutsideRoute runs the sweep loop of pivot.sh
// (SOV-250) for a region whose SOVEREIGN_CONSUME is local, with its REAL certs.d
// writers, probes and ack against a temporary certs.d: every call the node makes
// goes to the API server (status, variables, its ack) or to the local registry,
// every hosts.toml it writes names only the local registry, and its
// registries.yaml is written only by sovereign-ops from the rendered local-only
// file. No NodePort-range port appears in step 04 (nodePorts are forbidden;
// :30443 was a retired workaround).
func TestRegistryPivotScriptKeepsNoOutsideRoute(t *testing.T) {
	chart := pivotChartScript(t)
	if m := regexp.MustCompile(`:3[0-2][0-9]{3}\b`).FindString(chart); m != "" {
		t.Errorf("step 04 carries the NodePort-range port %q — forbidden", m)
	}
	const local = "registry.t99.omani.works"
	certsD := t.TempDir()
	writers := pivotWriterFns(t, chart) + sliceShellFn(t, chart, "offline_mirror_hosts_in_place") +
		sliceShellFn(t, chart, "local_registry_serving")
	pre := "certs_d=\"" + certsD + "\"\nLOCAL_REGISTRY_HOST=" + local +
		"\nHOST_PROJECT_MAP=\"ghcr.io:proxy-ghcr harbor.openova.io\"\n" + writers
	out, calls := runSweep(t, pre, sliceSweepLoop(t, chart), sweepEnv{
		status: []string{sweepV2, sweepV2LocalOnly}, vars: []string{sweepLocal}, maxSweeps: 3,
	})
	allowed := map[string]bool{
		"read status": true, "read vars": true, "ack local-only": true, "pin-write": true,
		"curl GET https://" + local + "/v2/": true, opsKeep: true, opsInstall: true, opsCompare: true,
	}
	for _, c := range calls {
		if !allowed[c] {
			t.Errorf("the sweep made the call %q: a node calls only the API server, the local registry and sovereign-ops (keep, install from the rendered file, compare)\n%s", c, out)
		}
	}
	if countCalls(calls, opsInstall) != 1 || countCalls(calls, "ack local-only") != 1 {
		t.Errorf("want one install of the rendered file and one ack in three sweeps; calls %q\n%s", calls, out)
	}
	names, err := os.ReadDir(certsD)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	entryRe := regexp.MustCompile(`(?m)^(?:server = "([^"]*)"|\[host\."([^"]*)"\])$`)
	for _, n := range names {
		got = append(got, n.Name())
		files, err := os.ReadDir(filepath.Join(certsD, n.Name()))
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range files {
			toml := readToml(t, filepath.Join(certsD, n.Name(), f.Name()))
			entries := entryRe.FindAllStringSubmatch(toml, -1)
			if len(entries) == 0 {
				t.Errorf("%s/%s names no registry:\n%s", n.Name(), f.Name(), toml)
			}
			for _, e := range entries {
				if u := e[1] + e[2]; u != "https://"+local && !strings.HasPrefix(u, "https://"+local+"/") {
					t.Errorf("%s/%s routes to %q, outside the Sovereign:\n%s", n.Name(), f.Name(), u, toml)
				}
			}
		}
	}
	if strings.Join(got, " ") != "ghcr.io harbor.openova.io "+local {
		t.Errorf("certs.d holds %q, want the names of the map and the local registry", got)
	}
}

// SOV-250 — the sweep of pivot.sh that picks and applies the node's target. The
// node's registries.yaml is written by sovereign-ops node-registries (its own
// tests: core/cmd/sovereign-ops/internal/noderegistries); these tests run the
// chart's shell that decides WHEN it is kept, installed, compared, restored and
// acked.

// The calls the sovereign-ops stub records for the five actions.
const (
	opsKeep    = "ops node-registries keep --node=/node/registries.yaml"
	opsInstall = "ops node-registries install --from=/render/registries.yaml --node=/node/registries.yaml"
	opsCompare = "ops node-registries compare --from=/render/registries.yaml --node=/node/registries.yaml"
	opsRestore = "ops node-registries restore --node=/node/registries.yaml"
	opsOwn     = "ops node-registries own --node=/node/registries.yaml"
)

// The documents the sweep reads: the status ConfigMap (registriesYamlActive and
// this node's ack) and the region's variables.
const (
	sweepV2          = `{"data":{"registriesYamlActive":"v2"}}`
	sweepV2Acked     = `{"data":{"registriesYamlActive":"v2","node.test-node.registriesYaml":"v2"}}`
	sweepV2LocalOnly = `{"data":{"registriesYamlActive":"v2","node.test-node.registriesYaml":"local-only"}}`
	sweepV1          = `{"data":{"registriesYamlActive":"v1"}}`
	sweepV1Acked     = `{"data":{"registriesYamlActive":"v1","node.test-node.registriesYaml":"v1"}}`
	sweepRollback    = `{"data":{"registriesYamlActive":"rollback","node.test-node.registriesYaml":"local-only"}}`
	sweepRollbackV1  = `{"data":{"registriesYamlActive":"rollback","node.test-node.registriesYaml":"v1"}}`
	sweepLocal       = `{"data":{"SOVEREIGN_CONSUME":"local"}}`
	sweepOrigin      = `{"data":{"SOVEREIGN_CONSUME":"origin"}}`
	sweepNoKey       = `{"data":{}}`
)

// sweepStubs stand in for what the sweep calls outside the functions under test;
// each records its call in ${calls}.
//   - ops is the sovereign-ops binary (sovereign_ops=ops: the shell looks the
//     expanded name up as a function).
//   - curl answers a GET of the status ConfigMap and of the variables with the
//     document of the current sweep (${docs}/status.<n>, vars.<n>; the last one
//     repeats; an empty one is a failed read) and records an ack PATCH by the
//     value it writes under this node's key; any other call is recorded, and
//     the local registry's /v2/ answers 401 (serving, login wanted).
//   - Each exit code comes from rc_<name>: the codes of that name's calls in
//     turn, the last one repeating (counted in files: a call may run in a
//     subshell).
//   - sleep ends the run after ${max_sweeps} sweeps.
const sweepStubs = `rec() { echo "$*" >>"${calls}"; }
nth() {
  _nth_i=0; _nth_v=0
  for _nth_w in $1; do
    [ "${_nth_i}" -le "$2" ] || break
    _nth_v="${_nth_w}"; _nth_i=$((_nth_i + 1))
  done
  printf '%s' "${_nth_v}"
}
rc_of() {
  _rc_k=$(cat "${docs}/calls.$1" 2>/dev/null || echo 0)
  echo $((_rc_k + 1)) >"${docs}/calls.$1"
  return "$(nth "$2" "${_rc_k}")"
}
doc_of() {
  _d_i="${sweeps}"
  while [ "${_d_i}" -gt 0 ] && [ ! -e "${docs}/$1.${_d_i}" ]; do _d_i=$((_d_i - 1)); done
  [ -s "${docs}/$1.${_d_i}" ] || return 22
  cat "${docs}/$1.${_d_i}"
}
ops() {
  rec "ops $*"
  case "$2" in
    keep) rc_of keep "${rc_keep}" ;;
    install) rc_of install "${rc_install}" ;;
    compare) rc_of compare "${rc_compare}" ;;
    restore) rc_of restore "${rc_restore}" ;;
    own) rc_of own "${rc_own}" ;;
    *) return 9 ;;
  esac
}
curl() {
  _c_m=GET; _c_d=""; _c_u=""; _c_k=""
  case "$*" in *made-up-token*) rec "the token is an argument of curl" ;; esac
  while [ "$#" -gt 0 ]; do
    case "$1" in
      -X) _c_m="$2"; shift ;;
      --data) _c_d="$2"; shift ;;
      -K) _c_k=$(cat); shift ;;
      *) _c_u="$1" ;;
    esac
    shift
  done
  case "${_c_u}" in
    "${vars_url}" | "${cm_url}")
      [ "${_c_k}" = 'header = "Authorization: Bearer made-up-token"' ] || { rec "a call without the token: ${_c_m} ${_c_u}"; return 22; } ;;
  esac
  case "${_c_m} ${_c_u}" in
    "GET ${vars_url}") rec "read vars"; doc_of vars ;;
    "GET ${cm_url}") rec "read status"; doc_of status ;;
    "PATCH ${cm_url}")
      rec "ack $(printf '%s' "${_c_d}" | jq -r '.data["node.test-node.registriesYaml"] // "<no node key>"')"
      rc_of ack "${rc_ack}" ;;
    *)
      rec "curl ${_c_m} ${_c_u}"
      [ "${_c_u}" = "https://${LOCAL_REGISTRY_HOST:-}/v2/" ] || return 7
      printf 401 ;;
  esac
}
write_offline_mirror_hosts() { rec hosts-write; }
remove_offline_mirror_hosts() { rec hosts-remove; }
write_local_registry_pin() { rec pin-write; }
remove_local_registry_pin() { rec pin-remove; }
offline_mirror_hosts_in_place() { rc_of hosts "${rc_hosts}"; }
local_registry_serving() { rc_of serving "${rc_serving}"; }
touch() { :; }
sleep() {
  sweeps=$((sweeps + 1))
  [ "${sweeps}" -lt "${max_sweeps}" ] || exit 0
}
`

// sweepRCNames are the names of the exit codes a sweepEnv may set.
var sweepRCNames = []string{"keep", "install", "compare", "restore", "own", "hosts", "serving", "ack"}

// sweepEnv is what the stubs answer: the status ConfigMap and the variables of
// each sweep (the last one repeats; "" = the read fails), and per name of
// sweepRCNames the exit codes of its calls in turn ("1 0": fails once, then
// succeeds; the last one repeats; unset: 0).
type sweepEnv struct {
	status, vars []string
	rc           map[string]string
	maxSweeps    int
}

// sweepFns slices, verbatim from the chart, the functions the sweep runs to
// pick, apply and ack the node's target.
func sweepFns(t *testing.T, chart string) string {
	t.Helper()
	var b strings.Builder
	for _, fn := range []string{"keep_node_registries", "install_node_registries", "compare_node_registries",
		"restore_node_registries", "own_node_registries", "api_curl", "pick_target", "files_drifted", "write_node_ack", "apply_state"} {
		b.WriteString(sliceShellFn(t, chart, fn))
	}
	return b.String()
}

// sliceSweepLoop slices the sweep loop of pivot.sh, verbatim from the chart.
func sliceSweepLoop(t *testing.T, chart string) string {
	t.Helper()
	const header = "\n    while true; do\n"
	i := strings.Index(chart, header)
	if i < 0 {
		t.Fatal("pivot.sh has no sweep loop (    while true; do)")
	}
	rest := chart[i+1:]
	loc := regexp.MustCompile(`(?m)^    done$`).FindStringIndex(rest)
	if loc == nil {
		t.Fatal("the sweep loop of pivot.sh has no end (    done)")
	}
	return rest[:loc[1]] + "\n"
}

// runSweep runs pre, then call, with the stubs and the chart's functions, and
// returns the output and the recorded calls.
func runSweep(t *testing.T, pre, call string, env sweepEnv) (string, []string) {
	t.Helper()
	if _, err := exec.LookPath("jq"); err != nil {
		t.Fatal("jq is not on PATH: pivot.sh reads both documents with jq (its image carries it), so this test runs it too")
	}
	if env.maxSweeps == 0 {
		env.maxSweeps = 1
	}
	chart := pivotChartScript(t)
	// The first values of consume and last_state come from pivot.sh itself.
	var init strings.Builder
	for _, v := range []string{"consume", "last_state"} {
		m := regexp.MustCompile(`(?m)^    `+v+`=.*$`).FindAllString(chart, -1)
		if len(m) != 1 {
			t.Fatalf("pivot.sh sets %s %d times at the top level, want 1", v, len(m))
		}
		init.WriteString(strings.TrimSpace(m[0]) + "\n")
	}
	rec := filepath.Join(t.TempDir(), "calls")
	docs := t.TempDir()
	for name, list := range map[string][]string{"status": env.status, "vars": env.vars} {
		for i, d := range list {
			if err := os.WriteFile(filepath.Join(docs, name+"."+strconv.Itoa(i)), []byte(d), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	// The token is a file api_curl reads; the curl stub refuses a call that does
	// not bring it on standard input.
	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte("made-up-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	vars := []string{"token_file=" + tokenFile, "calls=" + rec, "docs=" + docs, "max_sweeps=" + strconv.Itoa(env.maxSweeps)}
	for _, name := range sweepRCNames {
		rc, ok := env.rc[name]
		if !ok {
			rc = "0"
		}
		vars = append(vars, "rc_"+name+"="+rc)
	}
	for name := range env.rc {
		if !slices.Contains(sweepRCNames, name) {
			t.Fatalf("sweepEnv sets the exit codes of %q, which no stub reads", name)
		}
	}
	script := "set -u\nNODE_NAME=test-node\nLOCAL_REGISTRY_HOST=registry.t99.omani.works\nCT=\"\"\ncacert=/ca.crt\n" +
		"cm_url=https://api/status\nvars_url=https://api/vars\n" +
		"node_registries=/node/registries.yaml\nrendered_registries=/render/registries.yaml\nsovereign_ops=ops\n" +
		init.String() + "sweeps=0\n" + sweepStubs + sweepFns(t, chart) +
		pre + "\n" + call + "\necho \"RESULT=$? target=${target:-} consume=${consume}\"\n"
	// The script is a file the shell reads, named by the environment: the
	// command line itself is constant.
	sweepFile := filepath.Join(t.TempDir(), "sweep.sh")
	if err := os.WriteFile(sweepFile, []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", `exec /bin/sh "$SWEEP_SCRIPT"`)
	cmd.Env = append(append(os.Environ(), vars...), "SWEEP_SCRIPT="+sweepFile)
	out, _ := cmd.CombinedOutput()
	if ctx.Err() != nil {
		t.Fatalf("the sweep did not end in 30s:\n%s", out)
	}
	var calls []string
	if b, err := os.ReadFile(filepath.Clean(rec)); err == nil {
		calls = strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
	} else if !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return string(out), calls
}

func countCalls(calls []string, call string) int {
	n := 0
	for _, c := range calls {
		if c == call {
			n++
		}
	}
	return n
}

// TestRegistryPivotApplyState: an ack only after every operation returned
// success and the node's file is the one the ack names. local-only keeps the
// node's file, installs the rendered one, compares and acks local-only; v2 puts
// the node's own file back, checks it is its own and acks v2; v1 and rollback
// remove the pivot's files, put the node's own file back, check it and ack v1.
// A failed step, certs.d entries not in place, a registry not serving or a
// refused ack: no ack (or a failed one), and apply_state fails so the sweep
// applies the state again.
func TestRegistryPivotApplyState(t *testing.T) {
	localOnly := []string{"hosts-write", opsKeep, opsInstall, opsCompare, "ack local-only"}
	v1 := []string{"hosts-remove", "pin-remove", opsRestore, opsOwn, "ack v1"}
	for _, c := range []struct {
		name, state string
		rc          map[string]string
		want        []string
		result      string
	}{
		{"local-only", "local-only", nil, localOnly, "0"},
		{"local-only, keep fails", "local-only", map[string]string{"keep": "1"}, localOnly[:2], "1"},
		{"local-only, install fails", "local-only", map[string]string{"install": "1"}, localOnly[:3], "1"},
		{"local-only, the node's file is not the rendered one", "local-only", map[string]string{"compare": "1"}, localOnly[:4], "1"},
		{"local-only, certs.d entries not in place", "local-only", map[string]string{"hosts": "1"}, localOnly[:1], "1"},
		{"local-only, registry not serving", "local-only", map[string]string{"serving": "1"}, localOnly[:4], "1"},
		{"local-only, ack refused", "local-only", map[string]string{"ack": "1"}, localOnly, "1"},
		{"v2", "v2", nil, []string{"hosts-write", opsRestore, opsOwn, "ack v2"}, "0"},
		{"v2, restore fails", "v2", map[string]string{"restore": "1"}, []string{"hosts-write", opsRestore}, "1"},
		{"v2, the node's file is not its own", "v2", map[string]string{"own": "1"}, []string{"hosts-write", opsRestore, opsOwn}, "1"},
		{"v2, registry not serving", "v2", map[string]string{"serving": "1"}, []string{"hosts-write", opsRestore, opsOwn}, "1"},
		{"v1", "v1", nil, v1, "0"},
		{"rollback", "rollback", nil, v1, "0"},
		{"v1, restore fails", "v1", map[string]string{"restore": "1"}, v1[:3], "1"},
		{"v1, the node's file is not its own", "v1", map[string]string{"own": "1"}, v1[:4], "1"},
		{"v1, ack refused", "v1", map[string]string{"ack": "1"}, v1, "1"},
		{"rollback, restore fails", "rollback", map[string]string{"restore": "1"}, v1[:3], "1"},
		{"no such state", "v3", nil, nil, "1"},
	} {
		t.Run(c.name, func(t *testing.T) {
			out, calls := runSweep(t, "", "apply_state "+c.state, sweepEnv{rc: c.rc})
			if strings.Join(calls, "\n") != strings.Join(c.want, "\n") {
				t.Errorf("apply_state %s called %q, want %q\n%s", c.state, calls, c.want, out)
			}
			if !strings.Contains(out, "RESULT="+c.result+" ") {
				t.Errorf("apply_state %s: want RESULT=%s in:\n%s", c.state, c.result, out)
			}
		})
	}
}

// TestRegistryPivotPickTarget: under v2 the region's SOVEREIGN_CONSUME picks the
// target (local: local-only, origin: v2). Absence is never an answer: a document
// not read, no key or another value fails the pick (the sweep changes nothing),
// also after an earlier read; v1 and rollback read nothing.
func TestRegistryPivotPickTarget(t *testing.T) {
	for _, c := range []struct {
		name, pre, vars, want string
		reads                 int
	}{
		{"v2, local", "desired=v2", sweepLocal, "RESULT=0 target=local-only consume=local", 1},
		{"v2, origin", "desired=v2", sweepOrigin, "RESULT=0 target=v2 consume=origin", 1},
		{"v2, no key", "desired=v2", sweepNoKey, "RESULT=1 target=v2 consume=", 1},
		{"v2, another value", "desired=v2", `{"data":{"SOVEREIGN_CONSUME":"remote"}}`, "RESULT=1 target=v2 consume=remote", 1},
		{"v2, first read fails", "desired=v2", "", "RESULT=1 target=v2 consume=", 1},
		{"v2, read fails after local", "desired=v2; consume=local", "", "RESULT=1 target=v2 consume=", 1},
		{"v1", "desired=v1", sweepLocal, "RESULT=0 target=v1 consume=", 0},
		{"rollback", "desired=rollback", sweepLocal, "RESULT=0 target=rollback consume=", 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			out, calls := runSweep(t, c.pre, "pick_target", sweepEnv{vars: []string{c.vars}})
			if !strings.Contains(out, c.want+"\n") {
				t.Errorf("pick_target: want %q in:\n%s", c.want, out)
			}
			if n := countCalls(calls, "read vars"); n != c.reads {
				t.Errorf("pick_target read the variables %d times, want %d", n, c.reads)
			}
		})
	}
}

// TestRegistryPivotFilesDrifted: a sweep re-applies when k3s rewrote the pivoted
// names, or when the node's registries.yaml is not the file of the target
// (local-only: the rendered one; v2, v1: the node's own).
func TestRegistryPivotFilesDrifted(t *testing.T) {
	for _, c := range []struct {
		name, target string
		rc           map[string]string
		want         string
		calls        []string
	}{
		{"local-only, hosts rewritten", "local-only", map[string]string{"hosts": "1"}, "RESULT=0", nil},
		{"local-only in place", "local-only", nil, "RESULT=1", []string{opsCompare}},
		{"local-only, registries.yaml changed", "local-only", map[string]string{"compare": "1"}, "RESULT=0", []string{opsCompare}},
		{"v2, hosts rewritten", "v2", map[string]string{"hosts": "1"}, "RESULT=0", nil},
		{"v2 in place", "v2", nil, "RESULT=1", []string{opsOwn}},
		{"v2, a kept copy left", "v2", map[string]string{"own": "1"}, "RESULT=0", []string{opsOwn}},
		{"v1 in place", "v1", nil, "RESULT=1", []string{opsOwn}},
		{"v1, a kept copy left", "v1", map[string]string{"own": "1"}, "RESULT=0", []string{opsOwn}},
	} {
		t.Run(c.name, func(t *testing.T) {
			out, calls := runSweep(t, "target="+c.target, "files_drifted", sweepEnv{rc: c.rc})
			if !strings.Contains(out, c.want+" ") {
				t.Errorf("files_drifted: want %s in:\n%s", c.want, out)
			}
			if strings.Join(calls, "\n") != strings.Join(c.calls, "\n") {
				t.Errorf("files_drifted called %q, want %q", calls, c.calls)
			}
		})
	}
}

// TestRegistryPivotSweep runs the sweep loop of pivot.sh over a few sweeps per
// case, the documents changing between sweeps where the case says so. It
// compares the writes of the node's registries.yaml (install, restore), the
// removals of the pivot's certs.d entries and the acks, in order: a failed
// operation or ack is applied again at the next sweep in both directions, a
// node whose file differs from the target is applied again, and a document not
// read or without its key changes nothing.
func TestRegistryPivotSweep(t *testing.T) {
	loop := sliceSweepLoop(t, pivotChartScript(t))
	const ackLO, ackV2, ackV1 = "ack local-only", "ack v2", "ack v1"
	for _, c := range []struct {
		name string
		env  sweepEnv
		want []string // nil: the node is left alone
	}{
		{"local: installed once",
			sweepEnv{status: []string{sweepV2, sweepV2LocalOnly}, vars: []string{sweepLocal}, maxSweeps: 3},
			[]string{opsInstall, ackLO}},
		{"local: registries.yaml changed, installed again",
			sweepEnv{status: []string{sweepV2, sweepV2LocalOnly}, vars: []string{sweepLocal}, rc: map[string]string{"compare": "0 1 0"}, maxSweeps: 3},
			[]string{opsInstall, ackLO, opsInstall, ackLO}},
		{"local: this node's ack missing, applied again",
			sweepEnv{status: []string{sweepV2}, vars: []string{sweepLocal}, maxSweeps: 2},
			[]string{opsInstall, ackLO, opsInstall, ackLO}},
		{"local: install fails once, then acked",
			sweepEnv{status: []string{sweepV2, sweepV2, sweepV2LocalOnly}, vars: []string{sweepLocal}, rc: map[string]string{"install": "1 0"}, maxSweeps: 3},
			[]string{opsInstall, opsInstall, ackLO}},
		{"local: install keeps failing, never acked",
			sweepEnv{status: []string{sweepV2}, vars: []string{sweepLocal}, rc: map[string]string{"install": "1"}, maxSweeps: 3},
			[]string{opsInstall, opsInstall, opsInstall}},
		{"local: ack refused once, applied again",
			sweepEnv{status: []string{sweepV2, sweepV2, sweepV2LocalOnly}, vars: []string{sweepLocal}, rc: map[string]string{"ack": "1 0"}, maxSweeps: 3},
			[]string{opsInstall, ackLO, opsInstall, ackLO}},
		{"origin: restore fails once, then acked",
			sweepEnv{status: []string{sweepV2, sweepV2, sweepV2Acked}, vars: []string{sweepOrigin}, rc: map[string]string{"restore": "1 0"}, maxSweeps: 3},
			[]string{opsRestore, opsRestore, ackV2}},
		{"origin: restore keeps failing, never acked",
			sweepEnv{status: []string{sweepV2}, vars: []string{sweepOrigin}, rc: map[string]string{"restore": "1"}, maxSweeps: 3},
			[]string{opsRestore, opsRestore, opsRestore}},
		{"v1: restore fails once, then acked",
			sweepEnv{status: []string{sweepV1, sweepV1, sweepV1Acked}, rc: map[string]string{"restore": "1 0"}, maxSweeps: 3},
			[]string{"hosts-remove", opsRestore, "hosts-remove", opsRestore, ackV1}},
		{"v1: restore keeps failing, never acked",
			sweepEnv{status: []string{sweepV1}, rc: map[string]string{"restore": "1"}, maxSweeps: 3},
			[]string{"hosts-remove", opsRestore, "hosts-remove", opsRestore, "hosts-remove", opsRestore}},
		{"v1: a kept copy left behind, restored again",
			sweepEnv{status: []string{sweepV1Acked}, rc: map[string]string{"own": "0 1 0"}, maxSweeps: 3},
			[]string{"hosts-remove", opsRestore, ackV1, "hosts-remove", opsRestore, ackV1}},
		{"the variables change: local, then origin",
			sweepEnv{status: []string{sweepV2, sweepV2LocalOnly, sweepV2Acked}, vars: []string{sweepLocal, sweepOrigin}, maxSweeps: 3},
			[]string{opsInstall, ackLO, opsRestore, ackV2}},
		{"the status changes: v2, then v1",
			sweepEnv{status: []string{sweepV2, sweepV1}, vars: []string{sweepLocal}, maxSweeps: 2},
			[]string{opsInstall, ackLO, "hosts-remove", opsRestore, ackV1}},
		{"the status changes: v2, then rollback",
			sweepEnv{status: []string{sweepV2, sweepRollback, sweepRollbackV1}, vars: []string{sweepLocal}, maxSweeps: 3},
			[]string{opsInstall, ackLO, "hosts-remove", opsRestore, ackV1}},
		{"local, then the variables lose the key: the state is kept",
			sweepEnv{status: []string{sweepV2, sweepV2LocalOnly}, vars: []string{sweepLocal, sweepNoKey}, maxSweeps: 3},
			[]string{opsInstall, ackLO}},
		{"variables never read", sweepEnv{status: []string{sweepV2}, vars: []string{""}, maxSweeps: 3}, nil},
		{"variables without SOVEREIGN_CONSUME", sweepEnv{status: []string{sweepV2}, vars: []string{sweepNoKey}, maxSweeps: 3}, nil},
		{"status never read", sweepEnv{status: []string{""}, vars: []string{sweepLocal}, maxSweeps: 3}, nil},
		{"status without registriesYamlActive", sweepEnv{status: []string{`{"data":{}}`}, vars: []string{sweepLocal}, maxSweeps: 3}, nil},
		{"status with another value", sweepEnv{status: []string{`{"data":{"registriesYamlActive":"v3"}}`}, vars: []string{sweepLocal}, maxSweeps: 3}, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			out, calls := runSweep(t, "", loop, c.env)
			if c.want == nil {
				for _, call := range calls {
					for _, p := range []string{"ops ", "ack ", "hosts-", "pin-"} {
						if strings.HasPrefix(call, p) {
							t.Errorf("the sweep changed the node (%q) with a document not known:\n%s", call, out)
						}
					}
				}
				return
			}
			var got []string
			for _, call := range calls {
				if call == opsInstall || call == opsRestore || call == "hosts-remove" || strings.HasPrefix(call, "ack ") {
					got = append(got, call)
				}
			}
			if strings.Join(got, "\n") != strings.Join(c.want, "\n") {
				t.Errorf("writes and acks %q, want %q; all calls %q\n%s", got, c.want, calls, out)
			}
		})
	}
}

// runShell runs the harness and FAILS the test on any non-zero exit (a tripwire
// firing, an unset var, a syntax error in the sliced chart code).
func runShell(t *testing.T, script string) {
	t.Helper()
	cmd := exec.Command("/bin/sh", "-c", script)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("pivot shell harness failed: %v\noutput:\n%s", err, out)
	}
}

// runShellOutput runs the harness and returns combined output. Used when the
// test inspects a RESULT_* line rather than asserting overall exit==0 (here a
// non-zero exit is itself a failure signal via a fired tripwire, surfaced in the
// returned text).
func runShellOutput(t *testing.T, script string) string {
	t.Helper()
	cmd := exec.Command("/bin/sh", "-c", script)
	out, _ := cmd.CombinedOutput()
	return string(out)
}

func readToml(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(b)
}

// pivotWriterFns slices the shell functions write_offline_mirror_hosts needs.
func pivotWriterFns(t *testing.T, chart string) string {
	t.Helper()
	return sliceShellFn(t, chart, "pivot_owns") + sliceShellFn(t, chart, "put_hosts_toml") +
		sliceShellFn(t, chart, "k3s_mirror_block") + sliceShellFn(t, chart, "write_offline_mirror_hosts")
}

// SOV-137 — the nodes share what they hold, also after the cutover.
//
// With --embedded-registry (SOV-136) k3s v1.31.8+k3s1 puts the node's embedded mirror, its
// loopback on the supervisor port with the cluster's client certificate, as the FIRST host of
// the file it writes for every name of registries.yaml (pkg/spegel/registry.go InjectMirror;
// pkg/agent/templates HostsTomlTemplate, rendered through trimEmpty), so containerd asks the
// nodes of the region before any registry. Step 04 replaces those files. Before SOV-137 its
// files named the region's registry alone, so a Pod that a drain moved to a node without its
// image could come only from that registry: on 20 November a 503 of the registry's front held
// 14 moved Pods although a node of the region held every image they needed.

// k3sEmbeddedMirrorBlock is the block k3s v1.31.8+k3s1 writes for the embedded mirror.
const k3sEmbeddedMirrorBlock = `[host."https://127.0.0.1:6443/v2"]
  capabilities = ["pull", "resolve"]
  ca = ["/var/lib/rancher/k3s/agent/server-ca.crt"]
  client = [["/var/lib/rancher/k3s/agent/client-k3s-controller.crt", "/var/lib/rancher/k3s/agent/client-k3s-controller.key"]]
`

// k3sDefaultMirrorBlock is the block as k3s writes it on a node whose loopback is [::1], here on
// another port. k3s writes one block in every file; the test seeds _default with this one so
// that it sees from which file each block of the pivot was taken.
const k3sDefaultMirrorBlock = `[host."https://[::1]:6444/v2"]
  capabilities = ["pull", "resolve"]
  ca = ["/var/lib/rancher/k3s/agent/server-ca.crt"]
  client = [["/var/lib/rancher/k3s/agent/client-k3s-controller.crt", "/var/lib/rancher/k3s/agent/client-k3s-controller.key"]]
`

// k3sHostsToml is the file k3s v1.31.8+k3s1 writes for a name whose one endpoint is the
// region's registry, under --disable-default-registry-endpoint (no server key); project is the
// path of its rewrite, block the mirror block k3s puts first ("" without the embedded mirror).
func k3sHostsToml(local, project, block string) string {
	s := "# File generated by k3s. DO NOT EDIT.\n\n[host]\n"
	if block != "" {
		s += "\n" + block
	}
	s += "\n[host.\"https://" + local + "/v2\"]\n  capabilities = [\"pull\", \"resolve\"]\n"
	if project != "" {
		s += "  [host.\"https://" + local + "/v2\".rewrite]\n    \"(.*)\" = \"" + project + "/$1\"\n"
	}
	return s
}

// seedK3sFiles writes what k3s writes at its start for the names, each with the mirror block.
func seedK3sFiles(t *testing.T, certsD, local, block string, names map[string]string) {
	t.Helper()
	for n, p := range names {
		if err := os.RemoveAll(filepath.Join(certsD, n)); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(certsD, n), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(certsD, n, "hosts.toml"), []byte(k3sHostsToml(local, p, block)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// runPivotWriter runs the chart's write_offline_mirror_hosts once against certsD.
func runPivotWriter(t *testing.T, fns, certsD, local, hostProjectMap string) {
	t.Helper()
	runShell(t, "set -u\ncerts_d=\""+certsD+"\"\nLOCAL_REGISTRY_HOST=\""+local+"\"\nHOST_PROJECT_MAP=\""+
		hostProjectMap+"\"\nNODE_NAME=test-node\n"+fns+"write_offline_mirror_hosts\n")
}

var hostTableRe = regexp.MustCompile(`(?m)^\[host\."([^"]*)"\]$`)

func TestRegistryPivotKeepsEmbeddedMirrorFirst(t *testing.T) {
	fns := pivotWriterFns(t, pivotChartScript(t))
	const local = "registry.t99.omani.works"
	const mirror, defaultMirror = "https://127.0.0.1:6443/v2", "https://[::1]:6444/v2"
	// k3s writes a file for the region's registry, a proxy name, the origin's name served at the
	// root and "*" (_default); harbor.t99.omani.works is a name of the map that registries.yaml
	// lacks, so its block can come only from _default. _default carries the [::1] block on
	// another port, so a name whose block is taken from the wrong file shows it.
	k3sNames := map[string]string{local: "", "ghcr.io": "proxy-ghcr", "harbor.openova.io": ""}
	const hostProjectMap = "ghcr.io:proxy-ghcr harbor.openova.io harbor.t99.omani.works"
	type file struct {
		block string
		hosts []string
	}
	want := map[string]file{
		local:                    {k3sEmbeddedMirrorBlock, []string{mirror, "https://" + local}},
		"ghcr.io":                {k3sEmbeddedMirrorBlock, []string{mirror, "https://" + local + "/v2/proxy-ghcr"}},
		"harbor.openova.io":      {k3sEmbeddedMirrorBlock, []string{mirror, "https://" + local}},
		"harbor.t99.omani.works": {k3sDefaultMirrorBlock, []string{defaultMirror, "https://" + local}},
	}
	certsD := t.TempDir()
	seed := func() {
		seedK3sFiles(t, certsD, local, k3sEmbeddedMirrorBlock, k3sNames)
		seedK3sFiles(t, certsD, local, k3sDefaultMirrorBlock, map[string]string{"_default": ""})
	}
	// check asserts which block landed in each file and returns the files.
	check := func(sweep string) map[string]string {
		got := map[string]string{}
		for n, w := range want {
			f := readToml(t, filepath.Join(certsD, n, "hosts.toml"))
			got[n] = f
			if !strings.HasPrefix(f, "# managed by bp-self-sovereign-cutover registry-pivot (") {
				t.Errorf("%s, %s: the pivot does not own its hosts.toml:\n%s", sweep, n, f)
			}
			var tables []string
			for _, m := range hostTableRe.FindAllStringSubmatch(f, -1) {
				tables = append(tables, m[1])
			}
			if strings.Join(tables, " ") != strings.Join(w.hosts, " ") {
				t.Errorf("%s, %s: host tables %q, want the nodes' mirror first and the region's registry second %q:\n%s", sweep, n, tables, w.hosts, f)
			}
			if !strings.Contains(f, "\n"+w.block+"[host.\"https://"+local) {
				t.Errorf("%s, %s: the k3s mirror block of %s is not copied byte for byte right before the region's registry:\n%s", sweep, n, w.hosts[0], f)
			}
			if strings.Contains(f, "openova.io\"") || strings.Contains(f, "https://harbor.") || strings.Contains(f, "https://ghcr.io") {
				t.Errorf("%s, %s: the pivot's file names an origin:\n%s", sweep, n, f)
			}
		}
		return got
	}

	seed()
	runPivotWriter(t, fns, certsD, local, hostProjectMap)
	first := check("first sweep")
	if readToml(t, filepath.Join(certsD, "ghcr.io", "hosts.toml.pre-pivot")) != k3sHostsToml(local, "proxy-ghcr", k3sEmbeddedMirrorBlock) {
		t.Error("k3s's ghcr.io/hosts.toml is not kept aside byte for byte")
	}

	// A later sweep (the files are the pivot's now): the block comes from hosts.toml.pre-pivot,
	// or from _default for the name k3s writes no file for, and nothing changes. A name whose
	// pre-pivot file were skipped would fall through to _default and get the [::1] block.
	runPivotWriter(t, fns, certsD, local, hostProjectMap)
	for n, f := range check("later sweep") {
		if f != first[n] {
			t.Errorf("%s: a second sweep changed the file:\n%s\nwas:\n%s", n, f, first[n])
		}
	}

	// A node reboot: k3s rewrites its names at its start; the next sweep puts the block first again.
	seed()
	runPivotWriter(t, fns, certsD, local, hostProjectMap)
	for n, f := range check("sweep after k3s rewrote the files") {
		if f != first[n] {
			t.Errorf("%s: after k3s rewrote the files the sweep wrote another file:\n%s\nwant:\n%s", n, f, first[n])
		}
	}
}

// TestRegistryPivotAsksTheHostedProjectForAFirstPartyImage: the release keeps the first-party
// images in a hosted project, every other image of the same public registry in the proxy project.
// The file in force on a running node is the pivot's hosts.toml, so it carries both rules of
// registryPivot.hostedRewrites (SOV-677): a first-party name is asked at the hosted project, any
// other at the proxy project, after the nodes' own mirror and before today's proxy entry, which
// still answers when the hosted project refuses the login.
func TestRegistryPivotAsksTheHostedProjectForAFirstPartyImage(t *testing.T) {
	fns := pivotWriterFns(t, pivotChartScript(t))
	const local = "registry.t99.omani.works"
	rules, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "..", "..", "platform", "self-sovereign-cutover", "chart", "values.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var values struct {
		RegistryPivot struct {
			HostedRewrites map[string]map[string]string `json:"hostedRewrites"`
		} `json:"registryPivot"`
	}
	if err := yaml.Unmarshal(rules, &values); err != nil {
		t.Fatal(err)
	}
	hosted, err := json.Marshal(values.RegistryPivot.HostedRewrites)
	if err != nil {
		t.Fatal(err)
	}
	blocks, err := upstream.Variables{LocalRegistryHost: local, ProxyProjects: map[string]string{"ghcr.io": "proxy-ghcr"}}.HostedHosts(hosted)
	if err != nil {
		t.Fatal(err)
	}
	rendered, certsD := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(rendered, "ghcr.io.hosts.toml"), blocks["ghcr.io"], 0o600); err != nil {
		t.Fatal(err)
	}
	seedK3sFiles(t, certsD, local, k3sEmbeddedMirrorBlock, map[string]string{local: "", "ghcr.io": "proxy-ghcr", "quay.io": "proxy-quay", "_default": ""})
	runPivotWriter(t, "rendered_dir=\""+rendered+"\"\n"+fns, certsD, local, "ghcr.io:proxy-ghcr quay.io:proxy-quay")

	got := readToml(t, filepath.Join(certsD, "ghcr.io", "hosts.toml"))
	var tables []string
	for _, m := range hostTableRe.FindAllStringSubmatch(got, -1) {
		tables = append(tables, m[1])
	}
	want := []string{"https://127.0.0.1:6443/v2", "https://" + local + "/v2", "https://" + local + "/v2/proxy-ghcr"}
	if !reflect.DeepEqual(tables, want) {
		t.Fatalf("ghcr.io hosts %q, want %q:\n%s", tables, want, got)
	}
	// Apply the rules of the file as k3s's containerd does.
	_, table, _ := strings.Cut(got, "[host.\"https://"+local+"/v2\".rewrite]\n")
	table, _, _ = strings.Cut(table, "\n[")
	type rule struct {
		re *regexp.Regexp
		to string
	}
	var inForce []rule
	for _, m := range regexp.MustCompile(`(?m)^    ("(?:[^"\\]|\\.)*") = ("(?:[^"\\]|\\.)*")$`).FindAllStringSubmatch(table, -1) {
		from, err1 := strconv.Unquote(m[1])
		to, err2 := strconv.Unquote(m[2])
		if err1 != nil || err2 != nil {
			t.Fatalf("rule %q: %v %v", m[0], err1, err2)
		}
		inForce = append(inForce, rule{regexp.MustCompile(from), to})
	}
	if len(inForce) != len(values.RegistryPivot.HostedRewrites["ghcr.io"]) {
		t.Fatalf("%d rules in the file, want the chart's:\n%s", len(inForce), got)
	}
	for repo, path := range map[string]string{
		"openova-io/openova/wordpress":      "openova-io/openova/wordpress",
		"openova-io/openova-mcp":            "proxy-ghcr/openova-io/openova-mcp",
		"cloudnative-pg/postgresql":         "proxy-ghcr/cloudnative-pg/postgresql",
		"someone/openova-io/openova/mirror": "proxy-ghcr/someone/openova-io/openova/mirror",
	} {
		var asked []string
		for _, r := range inForce {
			if r.re.MatchString(repo) {
				asked = append(asked, r.re.ReplaceAllString(repo, r.to))
			}
		}
		if !reflect.DeepEqual(asked, []string{path}) {
			t.Errorf("ghcr.io/%s is asked at %q, want %q alone", repo, asked, path)
		}
	}
	if quay := readToml(t, filepath.Join(certsD, "quay.io", "hosts.toml")); strings.Contains(quay, "rewrite") {
		t.Errorf("quay.io has no hosted project:\n%s", quay)
	}
}

// TestRegistryPivotWithoutEmbeddedMirrorWritesTodaysFile: a node whose k3s runs without
// --embedded-registry (no mirror block in k3s's files) gets exactly the file of the pivot
// before SOV-137 while node-registries rendered no hosted block: an image of sovereign-ops
// older than the block (SOV-677), or a variables document it refused.
func TestRegistryPivotWithoutEmbeddedMirrorWritesTodaysFile(t *testing.T) {
	fns := pivotWriterFns(t, pivotChartScript(t))
	const local = "registry.t99.omani.works"
	certsD := t.TempDir()
	seedK3sFiles(t, certsD, local, "", map[string]string{local: "", "ghcr.io": "proxy-ghcr", "harbor.openova.io": "", "_default": ""})
	runPivotWriter(t, fns, certsD, local, "ghcr.io:proxy-ghcr harbor.openova.io harbor.t99.omani.works")
	const mark = "# managed by bp-self-sovereign-cutover registry-pivot (#4975) — DO NOT EDIT\n"
	root := mark + "[host.\"https://" + local + "\"]\n  capabilities = [\"pull\", \"resolve\"]\n  skip_verify = true\n"
	want := map[string]string{
		local:                    mark + "server = \"https://" + local + "\"\n[host.\"https://" + local + "\"]\n  capabilities = [\"pull\", \"resolve\"]\n  skip_verify = true\n",
		"ghcr.io":                mark + "[host.\"https://" + local + "/v2/proxy-ghcr\"]\n  capabilities = [\"pull\", \"resolve\"]\n  override_path = true\n  skip_verify = true\n",
		"harbor.openova.io":      root,
		"harbor.t99.omani.works": root,
	}
	for n, w := range want {
		if got := readToml(t, filepath.Join(certsD, n, "hosts.toml")); got != w {
			t.Errorf("%s: without the embedded mirror the pivot must write today's file;\ngot:\n%s\nwant:\n%s", n, got, w)
		}
	}
}

// TestRegistryPivotStartsWithOutsideBlocked: the pivot's Pod starts on a rebooted node with
// the outside blocked. Its image carries curl and jq (images.kubectl, alpine/k8s, which steps
// 06, 10 and 11 run), so the script installs nothing: its start, run up to its first API call
// with an apk that refuses (the outside is blocked), never calls apk and goes on; and a tool
// missing from the image still fails loud (#5191).
func TestRegistryPivotStartsWithOutsideBlocked(t *testing.T) {
	chart := pivotChartScript(t)
	_, block, ok := strings.Cut(chart, "\n  pivot.sh: |\n")
	if !ok {
		t.Fatal("no pivot.sh block in the chart template")
	}
	var lines []string
	for _, l := range strings.Split(block, "\n") {
		if strings.HasPrefix(l, `    api="https://kubernetes.default.svc"`) {
			break
		}
		if l != "" && !strings.HasPrefix(l, "    ") {
			t.Fatal("pivot.sh has no line api=\"https://kubernetes.default.svc\"; this test reads its start up to it")
		}
		lines = append(lines, strings.TrimPrefix(l, "    "))
	}
	start := strings.Join(lines, "\n")

	// The image's tools are shell functions on an empty PATH: curl and jq answer; apk and wget
	// stand for the outside, which is blocked, and record each call in a file; sleep returns at
	// once. Go reads the record after the run: on the empty PATH the script finds no cat.
	run := func(t *testing.T, start string, withJq bool) (out, outside string) {
		t.Helper()
		dir := t.TempDir()
		record := filepath.Join(dir, "outside")
		tools := "PATH=\"" + dir + "\"\noutside=\"" + record + "\"\n" +
			"apk() { echo \"OUTSIDE apk $*\" >>\"${outside}\"; return 1; }\n" +
			"wget() { echo \"OUTSIDE wget $*\" >>\"${outside}\"; return 1; }\n" +
			"sleep() { :; }\ncurl() { :; }\n"
		if withJq {
			tools += "jq() { :; }\n"
		}
		out = runShellOutput(t, tools+start+"\necho START_DONE\n")
		if _, err := os.Stat(record); err == nil {
			outside = readToml(t, record)
		} else if !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		return out, outside
	}

	out, outside := run(t, start, true)
	if !strings.Contains(out, "START_DONE") {
		t.Errorf("with curl and jq in the image the start of pivot.sh must go on to its first API call:\n%s", out)
	}
	if outside != "" {
		t.Errorf("the start of pivot.sh reaches outside the cluster (the outside is blocked on a rebooted node):\n%s", outside)
	}
	out, _ = run(t, start, false)
	if strings.Contains(out, "START_DONE") || !strings.Contains(out, "FATAL jq") {
		t.Errorf("without jq in the image the start of pivot.sh must fail loud (#5191):\n%s", out)
	}

	// The record bites: an install put back into the start, which goes on past a refusal, is seen.
	if !strings.Contains(start, "\nset -u\n") {
		t.Fatal("pivot.sh has no line set -u; the cases below put an install back right after it")
	}
	for _, c := range []struct{ name, put string }{
		{"apk_add_put_back", "apk add jq || true\n"},
		{"wget_put_back", "wget -q -O /usr/local/bin/jq https://github.com/jqlang/jq/releases/download/jq-1.7.1/jq-linux-amd64 || true\n"},
		{"apk_loop_inside_a_line", "for i in 1 2 3; do apk add --no-cache curl jq && break; sleep 2; done\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			out, outside := run(t, strings.Replace(start, "\nset -u\n", "\nset -u\n"+c.put, 1), true)
			if !strings.Contains(out, "START_DONE") || !strings.Contains(outside, "OUTSIDE") {
				t.Errorf("with %q put back the start must still reach START_DONE and its outside call be recorded; out:\n%s\nrecord:\n%s", c.put, out, outside)
			}
		})
	}

	// The DaemonSet runs images.kubectl, the image that carries curl and jq.
	if !strings.Contains(chart, `(dict "repository" .Values.images.kubectl.repository "tag" .Values.images.kubectl.tag "cutoverPhase" "pre" "Values" .Values)`) {
		t.Error("the registry-pivot DaemonSet must run images.kubectl (alpine/k8s carries curl and jq)")
	}
	raw, err := os.ReadFile(filepath.Join(repoRootForPivotTest(t), "platform", "self-sovereign-cutover", "chart", "values.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var values struct {
		Images map[string]struct {
			Repository string `json:"repository"`
		} `json:"images"`
	}
	if err := yaml.Unmarshal(raw, &values); err != nil {
		t.Fatal(err)
	}
	if r := values.Images["kubectl"].Repository; !strings.HasSuffix(r, "/alpine/k8s") {
		t.Errorf("images.kubectl.repository is %q, not alpine/k8s", r)
	}
	if _, ok := values.Images["hostExec"]; ok {
		t.Error("images.hostExec (alpine without curl and jq) is still in the values; nothing runs it")
	}
}
