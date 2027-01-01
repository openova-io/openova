package bootstrapkit

// SEC-153, SEC-154: the upgrade path of a Sovereign installed before the seed
// Secret flux-system/bootstrap-seed existed, or before a Secret joined it.
//
// Such a Sovereign holds the bootstrap Secrets its first boot wrote
// (harbor-robot-token, pdm-basicauth, sovereign-tls-secrets, ghcr-pull and
// object-storage in flux-system, catalyst-handover-jwt-public in
// catalyst-system) and no seed, or (installed between SEC-153 and SEC-154) a
// seed without the values of ghcr-pull and object-storage. When a tree with
// these changes reaches it (the branch it follows before its cutover, or a
// release delivered into its Gitea after it), the root Kustomization applies
// three children in this order: bootstrap-seed, whose Job runs build-seed.sh
// (clusters/_template/bootstrap-secrets/seed/job.yaml) and builds the seed
// from the Secrets or adds what it lacks; bootstrap-secrets, which renders the
// manifests under clusters/_template/bootstrap-secrets from the seed; and
// bootstrap-kit. cloud-credentials stays as first boot wrote it: the builder
// does not read it and nothing renders it from the seed.
//
// SOV-331: the pool-domain manager's login leaves the kit. The builder reads
// no pdm-basicauth and no manifest renders it, so prune: true on
// bootstrap-secrets deletes the copy an earlier render applied; a seed that
// holds its two values keeps them (the builder never removes a key), and
// nothing renders them.
//
// SOV-311: the key of the parent's PowerDNS leaves the kit. The builder reads
// no sovereign-tls-secrets and no manifest renders it; a seed that holds
// POWERDNS_API_KEY loses it to the builder's merge patch. No provider module
// declares the key or the parent's endpoint.
//
// The tests run that script against a kubectl stub that keeps Secrets as files,
// render the manifests the way Flux substitutes them (a Secret source is
// read decoded; ${NAME} is the value, the empty text when unset), and replay
// Flux's order over the root Kustomizations of every region folder:
//
//	TestBootstrapSeedUpgradeKeepsTheKitReconciling              (a)
//	TestBootstrapSeedUpgradeNeverWritesAnEmptyOrUnresolvedValue (b)
//	TestBootstrapSeedUpgradeKeepsTheOldValues                   (c)
//	TestBootstrapSeedUpgradeAddsWhatTheSeedLacks                (d)
//	TestBootstrapSeedUpgradeDropsThePoolDomainManagersLogin     (e)
//	TestBootstrapSeedUpgradeDropsTheParentsDNSKey               (f)
//
// Each also proves on a broken copy that its check can fail.

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const (
	seedNamespace  = "flux-system"
	seedSecret     = "bootstrap-seed"
	seedJobFile    = "clusters/_template/bootstrap-secrets/seed/job.yaml"
	seedRBACFile   = "clusters/_template/bootstrap-secrets/seed/rbac.yaml"
	seedSecretsDir = "clusters/_template/bootstrap-secrets"
	seedTemplate   = "infra/providers/_shared/cloudinit-control-plane.tftpl"
	reflectorKey   = "reflector.v1.k8s.emberstack.com/"
)

// seedKubectlStub stands for kubectl in build-seed.sh. A Secret is the folder
// STUB_DIR/store/<namespace>/<name>, one file per key holding the key's stored
// value (base64), as the API server keeps data. Every call is kept in
// STUB_DIR/calls. It answers what the script asks and nothing else.
const seedKubectlStub = `#!/bin/sh
echo "kubectl $*" >>"$STUB_DIR/calls"
ns=default out="" envfile="" ignore="" manager="" ptype="" pfile="" words=""
while [ $# -gt 0 ]; do
  case "$1" in
    -n) ns=$2; shift ;;
    -o) out=$2; shift ;;
    --ignore-not-found) ignore=1 ;;
    --from-env-file=*) envfile=${1#*=} ;;
    --field-manager=*) manager=${1#*=} ;;
    --type=*) ptype=${1#*=} ;;
    --patch-file=*) pfile=${1#*=} ;;
    -*) echo "kubectl stub: unexpected flag $1" >&2; exit 9 ;;
    *) words="$words $1" ;;
  esac
  shift
done
set -- $words
s="$STUB_DIR/store/$ns/$3"
case "$1 $2" in
  "get secret")
    if [ ! -d "$s" ]; then
      [ -n "$ignore" ] && exit 0
      echo "Error from server (NotFound): secrets \"$3\" not found" >&2
      exit 1
    fi
    case "$out" in
      name) echo "secret/$3" ;;
      "jsonpath={.data."*"}")
        k=$(printf '%s' "${out#"jsonpath={.data."}" | sed 's/}$//; s/\\\././g')
        if [ -f "$s/$k" ]; then cat "$s/$k"; fi ;;
      "go-template="*'{{$k}}{{"\n"}}'*)
        ls -A "$s" ;;
      *) echo "kubectl stub: unexpected output $out" >&2; exit 9 ;;
    esac ;;
  "create secret")
    s="$STUB_DIR/store/$ns/$4"
    if [ "$3" != generic ] || [ -z "$envfile" ] || [ "$manager" != catalyst-bootstrap-seed ]; then
      echo "kubectl stub: unexpected create $*" >&2
      exit 9
    fi
    if [ -d "$s" ]; then
      echo "Error from server (AlreadyExists): secrets \"$4\" already exists" >&2
      exit 1
    fi
    mkdir -p "$s"
    while IFS= read -r line; do
      [ -n "$line" ] || continue
      printf '%s' "${line#*=}" | base64 | tr -d '\n' >"$s/${line%%=*}"
    done <"$envfile"
    echo "secret/$4 created" ;;
  "patch secret")
    if [ "$ptype" != merge ] || [ -z "$pfile" ] || [ "$manager" != catalyst-bootstrap-seed ] || [ ! -d "$s" ]; then
      echo "kubectl stub: unexpected patch $*" >&2
      exit 9
    fi
    if grep -q '^{"data":{"POWERDNS_API_KEY":null},' "$pfile"; then rm -f "$s/POWERDNS_API_KEY"; fi
    body=$(sed 's/^{"data":{"POWERDNS_API_KEY":null},/{/; s/^{"stringData":{//; s/}}$//' "$pfile")
    printf '%s\n' "$body" | tr ',' '\n' | while IFS= read -r kv; do
      [ -n "$kv" ] || continue
      k=$(printf '%s' "$kv" | sed 's/^"\([^"]*\)":".*$/\1/')
      v=$(printf '%s' "$kv" | sed 's/^"[^"]*":"\(.*\)"$/\1/')
      printf '%s' "$v" | base64 | tr -d '\n' >"$s/$k"
    done
    echo "secret/$3 patched" ;;
  *) echo "kubectl stub: unexpected call $*" >&2; exit 9 ;;
esac
`

// liveSecret is a Secret as a consumer reads it: data holds each key's value.
type liveSecret struct {
	ns, name, typ string
	annotations   map[string]string
	data          map[string]string
}

func (s liveSecret) id() string { return s.ns + "/" + s.name }

func reflection(namespaces string) map[string]string {
	return map[string]string{
		reflectorKey + "reflection-allowed":            "true",
		reflectorKey + "reflection-allowed-namespaces": namespaces,
		reflectorKey + "reflection-auto-enabled":       "true",
		reflectorKey + "reflection-auto-namespaces":    namespaces,
	}
}

// oldBootstrapSecrets are the four Secrets as the first boot before SEC-153
// wrote them (infra/providers/_shared/cloudinit-control-plane.tftpl at
// 803bc9ee04): names, namespaces, types, reflector annotations and keys. The
// values are made up, with the characters Flux substitution and YAML would
// change ($, braces, a colon, a space, JSON).
func oldBootstrapSecrets() []liveSecret {
	return []liveSecret{
		{ns: "flux-system", name: "harbor-robot-token", typ: "Opaque", annotations: reflection("catalyst-system"),
			data: map[string]string{"token": "robot$token-${HOME}{x}"}},
		{ns: "flux-system", name: "pdm-basicauth", typ: "Opaque", annotations: reflection("org-services,catalyst,catalyst-system,gitea,harbor"),
			data: map[string]string{"username": "pool-user", "password": "pool pass: $1 {x}"}},
		{ns: "flux-system", name: "sovereign-tls-secrets", typ: "Opaque",
			data: map[string]string{"POWERDNS_API_KEY": base64.StdEncoding.EncodeToString([]byte("dns-api-key-for-tests"))}},
		{ns: "catalyst-system", name: "catalyst-handover-jwt-public", typ: "Opaque",
			data: map[string]string{"public.jwk": `{"kty":"RSA","e":"AQAB","n":"made-up_for-tests"}`}},
		// SEC-154: the two Secrets as the first boot before SEC-154 wrote
		// them (the template at 2e1c2d0d7c).
		{ns: "flux-system", name: "ghcr-pull", typ: "kubernetes.io/dockerconfigjson", annotations: map[string]string{
			reflectorKey + "reflection-allowed":            "true",
			reflectorKey + "reflection-allowed-namespaces": "org-services,catalyst,catalyst-system,gitea,harbor,flux-system,org-.*,[a-z][a-z0-9-]*",
			reflectorKey + "reflection-auto-enabled":       "true",
			reflectorKey + "reflection-auto-namespaces":    "org-services,catalyst,catalyst-system,gitea,harbor,org-.*,[a-z][a-z0-9-]*",
		}, data: map[string]string{".dockerconfigjson": `{"auths":{"ghcr.io":{"auth":"dXNlcjp0byRrZW57eH0=","password":"to$ken{x}","username":"user"}}}`}},
		{ns: "flux-system", name: "object-storage", typ: "Opaque", data: map[string]string{
			"endpoint": "https://s3.example.test:443/a b", "region": "region ${x}", "bucket": "bucket-1",
			"s3-endpoint": "https://s3.example.test:443/a b", "s3-region": "region ${x}", "s3-bucket": "bucket-1",
			"s3-access-key": "ak$1", "s3-secret-key": "sk {x}: \"y\"", "access-key": "ak$1", "secret-key": "sk {x}: \"y\"",
		}},
	}
}

// upgradedBootstrapSecrets are those Secrets as the upgrade must leave them:
// every type and value as first boot wrote it, and on flux-system/object-storage
// the four reflector annotations that keep its copies: openbao/object-storage
// for the OpenBao snapshot backup and its restore drill (SEC-181, register
// entry openbao-snapshot-bucket), crossplane-system/object-storage for the
// state back end of the provider pod (CLD-171, register entry
// state-backend-bucket) and shared-data/object-storage for the backups of the
// shared databases (register entry database-backup-bucket), and one for each
// namespace of a platform database (database-backup-bucket-<namespace>, for
// gitea git-bundle-bucket). The first boot
// before SEC-181 wrote none. On flux-system/ghcr-pull the lists leave out
// flux-system, where the Secret lives (SOV-737); a cluster that has the Secret
// keeps its lists, because Flux writes it once (ssa IfNotPresent). The
// pool-domain manager's login (SOV-331) and the key of the parent's PowerDNS
// (SOV-311) are not among them: nothing renders them.
// Last comes flux-system/model-upstream-key (AIP-321), which no first boot
// before it wrote: rendered from a seed without its key, it holds the key
// empty, copied into namespace model-gateway alone.
func upgradedBootstrapSecrets() []liveSecret {
	var out []liveSecret
	for _, s := range oldBootstrapSecrets() {
		switch s.id() {
		case poolLoginID, formerDNSKeyID:
			continue
		case "flux-system/ghcr-pull":
			s.annotations = reflection("org-services,catalyst,catalyst-system,gitea,harbor,org-.*,(?!(?:flux-system)$)[a-z][a-z0-9-]*")
		case "flux-system/object-storage":
			s.annotations = reflection("openbao,crossplane-system,shared-data,gitea,powerdns,powerdns-admin,cnpg,org-services,chargeback,ops-records,ate-system")
		}
		out = append(out, s)
	}
	return append(out, liveSecret{ns: "flux-system", name: "model-upstream-key", typ: "Opaque",
		annotations: reflection("model-gateway"), data: map[string]string{"key": ""}})
}

// poolLoginID is the Secret of the pool-domain manager's login that the
// kit planted before SOV-331; poolLoginSeed are its two values as first boot
// wrote them into the seed (the base64 text of each stored value).
const poolLoginID = "flux-system/pdm-basicauth"

func poolLoginSeed() map[string]string {
	out := map[string]string{}
	for _, s := range oldBootstrapSecrets() {
		if s.id() == poolLoginID {
			out["PDM_BASIC_AUTH_USER"] = base64.StdEncoding.EncodeToString([]byte(s.data["username"]))
			out["PDM_BASIC_AUTH_PASS"] = base64.StdEncoding.EncodeToString([]byte(s.data["password"]))
		}
	}
	return out
}

// formerDNSKeyID is the Secret of the key of the parent's PowerDNS that the
// kit planted before SOV-311; formerDNSKeySeed is its value as first boot wrote
// it into the seed (the stored value of the Secret's key: the form text that
// the builder then read).
const formerDNSKeyID = "flux-system/sovereign-tls-secrets"

func formerDNSKeySeed() map[string]string {
	out := map[string]string{}
	for _, s := range oldBootstrapSecrets() {
		if s.id() == formerDNSKeyID {
			out["POWERDNS_API_KEY"] = s.data["POWERDNS_API_KEY"]
		}
	}
	return out
}

// seedFixture is one region: the stub's Secrets, its calls and the work
// folder (the Job's emptyDir).
type seedFixture struct {
	dir, script, entries string
}

func newSeedFixture(t *testing.T, root string) *seedFixture {
	t.Helper()
	f := &seedFixture{dir: t.TempDir()}
	for _, d := range []string{"bin", "store", "work"} {
		if err := os.MkdirAll(filepath.Join(f.dir, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(f.dir, "bin", "kubectl"), []byte(seedKubectlStub), 0o700); err != nil { //nolint:gosec // a fake program must be executable
		t.Fatal(err)
	}
	f.script = filepath.Join(f.dir, "build-seed.sh")
	script, entries := seedBuilderScript(t, root)
	f.entries = entries
	if err := os.WriteFile(f.script, []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	return f
}

// put writes a Secret into the stub: each value is stored base64-encoded.
func (f *seedFixture) put(t *testing.T, ns, name string, data map[string]string) {
	t.Helper()
	d := filepath.Join(f.dir, "store", ns, name)
	if err := os.RemoveAll(d); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(d, 0o700); err != nil {
		t.Fatal(err)
	}
	for k, v := range data {
		if err := os.WriteFile(filepath.Join(d, k), []byte(base64.StdEncoding.EncodeToString([]byte(v))), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func (f *seedFixture) putAll(t *testing.T, secrets []liveSecret) {
	t.Helper()
	for _, s := range secrets {
		f.put(t, s.ns, s.name, s.data)
	}
}

// get reads a Secret of the stub decoded, as Flux reads a substituteFrom Secret.
func (f *seedFixture) get(t *testing.T, ns, name string) (map[string]string, bool) {
	t.Helper()
	d := filepath.Join(f.dir, "store", ns, name)
	entries, err := os.ReadDir(d)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false
	} else if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, e := range entries {
		b, err := os.ReadFile(filepath.Join(d, e.Name())) //nolint:gosec // a file of the stub under the test's temporary folder
		if err != nil {
			t.Fatal(err)
		}
		v, err := base64.StdEncoding.DecodeString(string(b))
		if err != nil {
			t.Fatalf("stub Secret %s/%s key %s is not base64: %v", ns, name, e.Name(), err)
		}
		out[e.Name()] = string(v)
	}
	return out, true
}

// snapshot is every file of the stub's Secrets and its work folder.
func (f *seedFixture) snapshot(t *testing.T) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, top := range []string{"store", "work"} {
		err := filepath.WalkDir(filepath.Join(f.dir, top), func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			b, err := os.ReadFile(p) //nolint:gosec // a file of the stub under the test's temporary folder
			rel, _ := filepath.Rel(f.dir, p)
			out[rel] = string(b)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return out
}

func (f *seedFixture) calls(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(f.dir, "calls"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	return string(b)
}

// build runs build-seed.sh once, as the Job's container runs it.
func (f *seedFixture) build(t *testing.T) (int, string) {
	t.Helper()
	cmd := exec.Command("sh", f.script) //nolint:gosec // the script of this repository, copied into the test's temporary folder
	cmd.Env = append(os.Environ(), "PATH="+filepath.Join(f.dir, "bin")+":"+os.Getenv("PATH"),
		"STUB_DIR="+f.dir, "SEED_WORK="+filepath.Join(f.dir, "work"), "SEED_ENTRIES="+f.entries)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	var exit *exec.ExitError
	switch {
	case err == nil:
		return 0, out.String()
	case errors.As(err, &exit):
		return exit.ExitCode(), out.String()
	}
	t.Fatalf("run build-seed.sh: %v", err)
	return -1, ""
}

func readYAMLDocs(t *testing.T, path string) []map[string]any {
	t.Helper()
	b, err := os.ReadFile(path) //nolint:gosec // a file of this repository
	if err != nil {
		t.Fatal(err)
	}
	var docs []map[string]any
	dec := yaml.NewDecoder(bytes.NewReader(b))
	for {
		var d map[string]any
		if err := dec.Decode(&d); errors.Is(err, io.EOF) {
			return docs
		} else if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		if d != nil {
			docs = append(docs, d)
		}
	}
}

func dig(v any, path ...string) any {
	for _, p := range path {
		m, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		v = m[p]
	}
	return v
}

func list(v any) []any { l, _ := v.([]any); return l }

// seedBuilderScript is build-seed.sh of the ConfigMap that the Job mounts at
// /seed, and the value of SEED_ENTRIES in the Job's environment (SEC-154); it
// also checks that the Job runs that script and nothing else.
func seedBuilderScript(t *testing.T, root string) (string, string) {
	t.Helper()
	var script, configMap string
	var job map[string]any
	for _, d := range readYAMLDocs(t, filepath.Join(root, seedJobFile)) {
		switch d["kind"] {
		case "ConfigMap":
			configMap, _ = dig(d, "metadata", "name").(string)
			script, _ = dig(d, "data", "build-seed.sh").(string)
		case "Job":
			job = d
		}
	}
	if script == "" || job == nil {
		t.Fatalf("%s: no ConfigMap with build-seed.sh, or no Job", seedJobFile)
	}
	spec := dig(job, "spec", "template", "spec")
	mounted := false
	for _, v := range list(dig(spec, "volumes")) {
		mounted = mounted || dig(v, "configMap", "name") == configMap
	}
	containers := list(dig(spec, "containers"))
	if !mounted || len(containers) != 1 || fmt.Sprint(dig(containers[0], "command")) != "[/bin/sh /seed/build-seed.sh]" || dig(containers[0], "args") != nil {
		t.Fatalf("%s: the Job does not run build-seed.sh of ConfigMap %s", seedJobFile, configMap)
	}
	entries := ""
	for _, e := range list(dig(containers[0], "env")) {
		if dig(e, "name") == "SEED_ENTRIES" {
			entries, _ = dig(e, "value").(string)
		}
	}
	if entries == "" {
		t.Fatalf("%s: the Job's container has no SEED_ENTRIES", seedJobFile)
	}
	return script, entries
}

// fluxKustomization is what Flux's order reads of a root child.
type fluxKustomization struct {
	name, path     string
	wait           bool
	dependsOn      []string
	substituteFrom []substituteRef
}

type substituteRef struct {
	kind, name string
	optional   bool
}

var seedChildren = map[string]bool{"bootstrap-seed": true, "bootstrap-secrets": true, "bootstrap-kit": true}

// rootFolders are the region folders a first boot's root Kustomization names.
func rootFolders(t *testing.T, root string) []string {
	t.Helper()
	var out []string
	for _, pattern := range []string{"clusters/_template/root/*/kustomization.yaml", "clusters/_template/providers/*/root/*/kustomization.yaml"} {
		m, err := filepath.Glob(filepath.Join(root, pattern))
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range m {
			rel, _ := filepath.Rel(root, filepath.Dir(p))
			out = append(out, rel)
		}
	}
	sort.Strings(out)
	if len(out) == 0 {
		t.Fatal("no region folder under clusters/_template/root")
	}
	return out
}

// rootKustomizations builds a region folder: its resources (files and
// folders) and its patches (a delete by name, or one that only takes the apply
// rule out; any other patch of the three children is refused, because this
// test does not model it).
func rootKustomizations(t *testing.T, root, dir string) map[string]fluxKustomization {
	t.Helper()
	k := readYAMLDocs(t, filepath.Join(root, dir, "kustomization.yaml"))[0]
	out := map[string]fluxKustomization{}
	for _, r := range list(k["resources"]) {
		rel := filepath.Join(dir, fmt.Sprint(r))
		info, err := os.Stat(filepath.Join(root, rel))
		if err != nil {
			t.Fatal(err)
		}
		if info.IsDir() {
			for n, v := range rootKustomizations(t, root, rel) {
				out[n] = v
			}
			continue
		}
		for _, d := range readYAMLDocs(t, filepath.Join(root, rel)) {
			if d["kind"] != "Kustomization" || !strings.HasPrefix(fmt.Sprint(d["apiVersion"]), "kustomize.toolkit.fluxcd.io/") {
				continue
			}
			fk := fluxKustomization{name: fmt.Sprint(dig(d, "metadata", "name")), path: fmt.Sprint(dig(d, "spec", "path"))}
			fk.wait, _ = dig(d, "spec", "wait").(bool)
			for _, dep := range list(dig(d, "spec", "dependsOn")) {
				fk.dependsOn = append(fk.dependsOn, fmt.Sprint(dig(dep, "name")))
			}
			for _, s := range list(dig(d, "spec", "postBuild", "substituteFrom")) {
				opt, _ := dig(s, "optional").(bool)
				fk.substituteFrom = append(fk.substituteFrom, substituteRef{fmt.Sprint(dig(s, "kind")), fmt.Sprint(dig(s, "name")), opt})
			}
			out[fk.name] = fk
		}
	}
	for _, p := range list(k["patches"]) {
		var patch map[string]any
		if err := yaml.Unmarshal([]byte(fmt.Sprint(dig(p, "patch"))), &patch); err != nil {
			t.Fatalf("%s: a patch: %v", dir, err)
		}
		name := fmt.Sprint(dig(patch, "metadata", "name"))
		if patch["$patch"] == "delete" {
			delete(out, name)
		} else if seedChildren[name] && !onlyTakesTheApplyRuleOut(patch) {
			t.Fatalf("%s patches the Kustomization %s, which this test does not model", dir, name)
		}
	}
	return out
}

// onlyTakesTheApplyRuleOut says whether a patch removes the annotation
// kustomize.toolkit.fluxcd.io/ssa (docs/adr/0017) and touches nothing else, so
// that no field this test models changes.
func onlyTakesTheApplyRuleOut(patch map[string]any) bool {
	name := dig(patch, "metadata", "name")
	return reflect.DeepEqual(patch, map[string]any{
		"apiVersion": "kustomize.toolkit.fluxcd.io/v1",
		"kind":       "Kustomization",
		"metadata": map[string]any{
			"name":        name,
			"namespace":   "flux-system",
			"annotations": map[string]any{"kustomize.toolkit.fluxcd.io/ssa": nil},
		},
	})
}

func TestOnlyTheRemovalOfTheApplyRuleIsModelled(t *testing.T) {
	const head = "{apiVersion: kustomize.toolkit.fluxcd.io/v1, kind: Kustomization, metadata: {name: bootstrap-kit, namespace: flux-system, annotations: "
	for text, want := range map[string]bool{
		head + "{kustomize.toolkit.fluxcd.io/ssa: null}}}":                      true,
		head + "{kustomize.toolkit.fluxcd.io/ssa: Ignore}}}":                    false,
		head + "{kustomize.toolkit.fluxcd.io/prune: null}}}":                    false,
		head + "{kustomize.toolkit.fluxcd.io/ssa: null}}, spec: {wait: false}}": false,
	} {
		var patch map[string]any
		if err := yaml.Unmarshal([]byte(text), &patch); err != nil {
			t.Fatal(err)
		}
		if got := onlyTakesTheApplyRuleOut(patch); got != want {
			t.Errorf("%s: got %v, want %v", text, got, want)
		}
	}
}

func (k fluxKustomization) seedSource() (substituteRef, bool) {
	for _, s := range k.substituteFrom {
		if s.kind == "Secret" && s.name == seedSecret {
			return s, true
		}
	}
	return substituteRef{}, false
}

// renderedSecret is a manifest of clusters/_template/bootstrap-secrets after
// Flux's substitution, read as the API server stores it.
type renderedSecret struct {
	liveSecret
	problems []string
	// refs are the names the manifest references, sorted.
	refs []string
}

var fluxReference = regexp.MustCompile(`\$\{([^}]*)\}`)

// firstBootRenderedSeedKeys are the keys of bootstrap-seed.env that the seed
// holds only on a Sovereign whose first boot wrote them, and that a manifest
// under clusters/_template/bootstrap-secrets renders all the same, each by the
// one entry named here, whose value is exactly ${NAME}. No bootstrap Secret of
// an older Sovereign holds their value, so the builder cannot add them; that
// entry renders empty where the seed lacks the key or holds it empty, and its
// consumer must accept that. MODEL_UPSTREAM_KEY is the virtual key the parent
// Sovereign issued for this one on its model gateway (AIP-321): empty on a
// Sovereign that does not use its parent's model gateway, and refused by
// bp-model-gateway only when its back end upstream is on.
var firstBootRenderedSeedKeys = map[string]string{"MODEL_UPSTREAM_KEY": "flux-system/model-upstream-key data.key"}

// renderBootstrapSecrets substitutes the manifests from vars as Flux does: in
// the text of each document, ${NAME} becomes the value, the empty text when
// vars has no NAME. A problem is an empty value, a "${" left in a value, a
// reference vars does not hold, or a data value that is not base64; the entry
// of a key of firstBootRenderedSeedKeys alone may render empty.
func renderBootstrapSecrets(t *testing.T, root string, vars map[string]string) []renderedSecret {
	t.Helper()
	dir := filepath.Join(root, seedSecretsDir)
	var out []renderedSecret
	for _, r := range list(readYAMLDocs(t, filepath.Join(dir, "kustomization.yaml"))[0]["resources"]) {
		path := filepath.Join(dir, fmt.Sprint(r))
		raw, err := os.ReadFile(path) //nolint:gosec // a file of this repository
		if err != nil {
			t.Fatal(err)
		}
		for i, text := range regexp.MustCompile(`(?m)^---\s*$`).Split(string(raw), -1) {
			var before map[string]any
			if err := yaml.Unmarshal([]byte(text), &before); err != nil || before["kind"] != "Secret" {
				continue
			}
			var rs renderedSecret
			unresolved, mayBeEmpty := map[string]bool{}, map[string]bool{}
			id := fmt.Sprint(dig(before, "metadata", "namespace")) + "/" + fmt.Sprint(dig(before, "metadata", "name"))
			for _, field := range []string{"data", "stringData"} {
				for k, v := range asMap(before[field]) {
					if m := fluxReference.FindStringSubmatch(fmt.Sprint(v)); m != nil && m[0] == fmt.Sprint(v) {
						mayBeEmpty[field+"."+k] = firstBootRenderedSeedKeys[m[1]] == id+" "+field+"."+k
					}
					for _, m := range fluxReference.FindAllStringSubmatch(fmt.Sprint(v), -1) {
						rs.refs = append(rs.refs, m[1])
						if _, ok := vars[m[1]]; !ok && !mayBeEmpty[field+"."+k] {
							rs.problems = append(rs.problems, fmt.Sprintf("%s document %d %s.%s: ${%s} is not a key of the seed", r, i, field, k, m[1]))
							unresolved[field+"."+k] = true
						}
					}
				}
			}
			sort.Strings(rs.refs)
			substituted := fluxReference.ReplaceAllStringFunc(text, func(m string) string { return vars[m[2:len(m)-1]] })
			var after map[string]any
			if err := yaml.Unmarshal([]byte(substituted), &after); err != nil {
				t.Fatalf("%s document %d after substitution: %v", r, i, err)
			}
			rs.ns, rs.name = fmt.Sprint(dig(after, "metadata", "namespace")), fmt.Sprint(dig(after, "metadata", "name"))
			rs.typ = fmt.Sprint(after["type"])
			rs.annotations, rs.data = map[string]string{}, map[string]string{}
			for k, v := range asMap(dig(after, "metadata", "annotations")) {
				rs.annotations[k] = fmt.Sprint(v)
			}
			for field, encoded := range map[string]bool{"data": true, "stringData": false} {
				for k, v := range asMap(after[field]) {
					s, _ := v.(string)
					if s == "" && mayBeEmpty[field+"."+k] {
						rs.data[k] = s
						continue
					}
					if s == "" || unresolved[field+"."+k] || strings.Contains(s, "${") {
						rs.problems = append(rs.problems, fmt.Sprintf("%s %s.%s renders %q", rs.id(), field, k, s))
					}
					if encoded {
						b, err := base64.StdEncoding.DecodeString(s)
						if err != nil || len(b) == 0 {
							rs.problems = append(rs.problems, fmt.Sprintf("%s data.%s renders %q, not the base64 of a value", rs.id(), k, s))
						}
						s = string(b)
					}
					rs.data[k] = s
				}
			}
			out = append(out, rs)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].id() < out[j].id() })
	return out
}

func asMap(v any) map[string]any { m, _ := v.(map[string]any); return m }

// reconcileRegion replays Flux's order over the root children of one region,
// with the stub as its cluster, and returns what went wrong. Each pass takes
// the children in name order, which puts bootstrap-kit and bootstrap-secrets
// before bootstrap-seed; a child is reconciled only when every child it
// dependsOn is ready. bootstrap-seed runs the seed builder: with wait it is
// ready when the Job has succeeded, without wait it is ready at once and its
// Job runs only after the next pass. bootstrap-secrets renders from the seed
// and applies the four Secrets; a missing seed fails its build unless the
// source is optional, and then it renders without it. bootstrap-kit's first
// consumers need the four Secrets.
func reconcileRegion(t *testing.T, root string, ks map[string]fluxKustomization, f *seedFixture) []string {
	t.Helper()
	var problems []string
	names := make([]string, 0, len(ks))
	for n := range ks {
		names = append(names, n)
	}
	sort.Strings(names)
	ready := map[string]bool{}
	var queued, next []func()
	runJob := func() bool {
		rc, out := f.build(t)
		if rc != 0 {
			problems = append(problems, "the seed builder exits "+fmt.Sprint(rc)+": "+strings.TrimSpace(out))
		}
		return rc == 0
	}
	for pass := 0; pass < 6; pass++ {
		for _, n := range names {
			k := ks[n]
			waiting := false
			for _, d := range k.dependsOn {
				waiting = waiting || !ready[d]
			}
			if ready[n] || waiting {
				continue
			}
			switch n {
			case "bootstrap-seed":
				if k.path != "./clusters/_template/bootstrap-secrets/seed" {
					problems = append(problems, "bootstrap-seed builds "+k.path+", not the seed builder")
				}
				if k.wait {
					ready[n] = runJob()
				} else {
					ready[n] = true
					queued = append(queued, func() { runJob() })
				}
			case "bootstrap-secrets":
				src, ok := k.seedSource()
				if !ok {
					problems = append(problems, "bootstrap-secrets does not substitute from the Secret "+seedSecret)
					continue
				}
				vars, have := f.get(t, seedNamespace, seedSecret)
				if !have && !src.optional {
					problems = append(problems, "bootstrap-secrets was reconciled before the seed existed (its build fails: Secret flux-system/bootstrap-seed not found)")
					continue
				}
				for _, r := range renderBootstrapSecrets(t, root, vars) {
					problems = append(problems, r.problems...)
					f.put(t, r.ns, r.name, r.data)
				}
				ready[n] = true
			case "bootstrap-kit":
				for _, s := range upgradedBootstrapSecrets() {
					if _, ok := f.get(t, s.ns, s.name); !ok {
						problems = append(problems, "bootstrap-kit was reconciled before the Secret "+s.id()+" existed")
					}
				}
				ready[n] = true
			default:
				ready[n] = true
			}
		}
		for _, job := range next {
			job()
		}
		next, queued = queued, nil
	}
	for _, n := range names {
		if !ready[n] {
			problems = append(problems, n+" never became ready")
		}
	}
	return problems
}

// builtSeed is the seed the builder makes from the four old Secrets.
func builtSeed(t *testing.T, root string) map[string]string {
	t.Helper()
	f := newSeedFixture(t, root)
	f.putAll(t, oldBootstrapSecrets())
	if rc, out := f.build(t); rc != 0 {
		t.Fatalf("build-seed.sh on the four Secrets exits %d: %s", rc, out)
	}
	seed, _ := f.get(t, seedNamespace, seedSecret)
	return seed
}

func cloneKustomizations(ks map[string]fluxKustomization) map[string]fluxKustomization {
	out := map[string]fluxKustomization{}
	for n, k := range ks {
		k.dependsOn = append([]string(nil), k.dependsOn...)
		k.substituteFrom = append([]substituteRef(nil), k.substituteFrom...)
		out[n] = k
	}
	return out
}

func without(l []string, s string) []string {
	var out []string
	for _, v := range l {
		if v != s {
			out = append(out, v)
		}
	}
	return out
}

// (a) On a region with the four Secrets and no seed, the seed exists before
// bootstrap-secrets renders from it, and every root child becomes ready; on a
// region whose first boot created the seed, the four Secrets exist before the
// kit starts. In every region folder.
func TestBootstrapSeedUpgradeKeepsTheKitReconciling(t *testing.T) {
	root := repoRoot(t)
	seed := builtSeed(t, root)
	regions := func(ks map[string]fluxKustomization) []string {
		var problems []string
		old := newSeedFixture(t, root)
		old.putAll(t, oldBootstrapSecrets())
		for _, p := range reconcileRegion(t, root, ks, old) {
			problems = append(problems, "installed before the seed: "+p)
		}
		if _, ok := old.get(t, seedNamespace, seedSecret); !ok {
			problems = append(problems, "installed before the seed: no seed at the end")
		}
		fresh := newSeedFixture(t, root)
		fresh.put(t, seedNamespace, seedSecret, seed)
		for _, p := range reconcileRegion(t, root, ks, fresh) {
			problems = append(problems, "installed with the seed: "+p)
		}
		return problems
	}
	for _, dir := range rootFolders(t, root) {
		ks := rootKustomizations(t, root, dir)
		for n := range seedChildren {
			if _, ok := ks[n]; !ok {
				t.Errorf("%s: no root child %s", dir, n)
			}
		}
		for _, p := range regions(ks) {
			t.Errorf("%s: %s", dir, p)
		}
	}
	// The check can fail: each order broken on a copy of the primary folder.
	base := rootKustomizations(t, root, "clusters/_template/root/base-primary")
	for what, breakIt := range map[string]func(map[string]fluxKustomization){
		"bootstrap-secrets without dependsOn bootstrap-seed": func(m map[string]fluxKustomization) {
			k := m["bootstrap-secrets"]
			k.dependsOn = without(k.dependsOn, "bootstrap-seed")
			m["bootstrap-secrets"] = k
		},
		"bootstrap-seed without wait": func(m map[string]fluxKustomization) {
			k := m["bootstrap-seed"]
			k.wait = false
			m["bootstrap-seed"] = k
		},
		"bootstrap-kit without dependsOn bootstrap-secrets": func(m map[string]fluxKustomization) {
			k := m["bootstrap-kit"]
			k.dependsOn = without(k.dependsOn, "bootstrap-secrets")
			m["bootstrap-kit"] = k
			// CLD-202: the kit also waits for provider-variables, which waits
			// for bootstrap-secrets; cut that edge too, or the kit still waits.
			if p, ok := m["provider-variables"]; ok {
				p.dependsOn = without(p.dependsOn, "bootstrap-secrets")
				m["provider-variables"] = p
			}
		},
		"no bootstrap-seed": func(m map[string]fluxKustomization) { delete(m, "bootstrap-seed") },
	} {
		broken := cloneKustomizations(base)
		breakIt(broken)
		if len(regions(broken)) == 0 {
			t.Errorf("the order broken (%s) is not found", what)
		}
	}
}

// (b) A missing Secret, a missing key or an empty value builds no seed, leaves
// the four Secrets untouched and stops naming the Secret and the key; the
// substituteFrom of bootstrap-secrets is not optional; the seed's keys are
// those first boot writes and the manifests read; no rendered value is empty
// or unresolved.
func TestBootstrapSeedUpgradeNeverWritesAnEmptyOrUnresolvedValue(t *testing.T) {
	root := repoRoot(t)
	change := func(id, key string, value *string) func([]liveSecret) []liveSecret {
		return func(in []liveSecret) []liveSecret {
			var out []liveSecret
			for _, s := range in {
				if s.id() == id {
					if key == "" {
						continue
					}
					data := map[string]string{}
					for k, v := range s.data {
						data[k] = v
					}
					if value == nil {
						delete(data, key)
					} else {
						data[key] = *value
					}
					s.data = data
				}
				out = append(out, s)
			}
			return out
		}
	}
	empty := ""
	for _, c := range []struct {
		what, secret, key string
		edit              func([]liveSecret) []liveSecret
	}{
		{"a missing Secret", "flux-system/harbor-robot-token", "token", change("flux-system/harbor-robot-token", "", nil)},
		{"a missing Secret of catalyst-system", "catalyst-system/catalyst-handover-jwt-public", "public.jwk", change("catalyst-system/catalyst-handover-jwt-public", "", nil)},
		{"a missing Secret object-storage", "flux-system/object-storage", "s3-endpoint", change("flux-system/object-storage", "", nil)},
		{"a missing key", "flux-system/harbor-robot-token", "token", change("flux-system/harbor-robot-token", "token", nil)},
		{"an empty value", "catalyst-system/catalyst-handover-jwt-public", "public.jwk", change("catalyst-system/catalyst-handover-jwt-public", "public.jwk", &empty)},
		{"a missing Secret ghcr-pull", "flux-system/ghcr-pull", ".dockerconfigjson", change("flux-system/ghcr-pull", "", nil)},
		{"a missing key of object-storage", "flux-system/object-storage", "s3-secret-key", change("flux-system/object-storage", "s3-secret-key", nil)},
		{"an empty value of object-storage", "flux-system/object-storage", "s3-bucket", change("flux-system/object-storage", "s3-bucket", &empty)},
	} {
		f := newSeedFixture(t, root)
		f.putAll(t, c.edit(oldBootstrapSecrets()))
		before := f.snapshot(t)
		rc, out := f.build(t)
		if rc != 1 || !strings.Contains(out, "Secret "+c.secret+" key "+c.key+": ") {
			t.Errorf("%s: build-seed.sh exits %d and says %q; want 1, naming %s and its key %s", c.what, rc, out, c.secret, c.key)
		}
		if _, ok := f.get(t, seedNamespace, seedSecret); ok {
			t.Errorf("%s: a seed was built", c.what)
		}
		if after := f.snapshot(t); !reflect.DeepEqual(before, after) {
			t.Errorf("%s: the Secrets or the work folder changed: %v", c.what, after)
		}
		if strings.Contains(f.calls(t), " create ") {
			t.Errorf("%s: kubectl create was called", c.what)
		}
	}

	for _, dir := range rootFolders(t, root) {
		src, ok := rootKustomizations(t, root, dir)["bootstrap-secrets"].seedSource()
		if !ok || src.optional {
			t.Errorf("%s: bootstrap-secrets must substitute from the Secret %s, not optional (found %v, optional %v)", dir, seedSecret, ok, src.optional)
		}
	}

	seed := builtSeed(t, root)
	built := sortedKeys(seed)
	if fb := withoutFirstBootOnly(firstBootSeedKeys(t, root)); !reflect.DeepEqual(built, fb) {
		t.Errorf("the builder writes the keys %v, first boot writes %v (without the first-boot-only keys %v and %v)", built, fb, firstBootOnlySeedKeys, sortedKeys(firstBootRenderedSeedKeys))
	}
	if refs := withoutFirstBootOnly(manifestReferences(t, root)); !reflect.DeepEqual(built, refs) {
		t.Errorf("the builder writes the keys %v, the manifests read %v (without the first-boot keys they render %v)", built, refs, sortedKeys(firstBootRenderedSeedKeys))
	}
	for _, r := range renderBootstrapSecrets(t, root, seed) {
		for _, p := range r.problems {
			t.Errorf("rendered from the built seed: %s", p)
		}
	}

	// The check can fail: a seed without one key renders an empty value, and
	// an optional source reached on a region whose seed cannot be built writes
	// empty values into the live Secrets.
	short := map[string]string{}
	for k, v := range seed {
		short[k] = v
	}
	delete(short, "HARBOR_ROBOT_TOKEN")
	found := 0
	for _, r := range renderBootstrapSecrets(t, root, short) {
		found += len(r.problems)
	}
	if found == 0 {
		t.Error("a seed without HARBOR_ROBOT_TOKEN renders no empty value: the check cannot fail")
	}
	ks := cloneKustomizations(rootKustomizations(t, root, "clusters/_template/root/base-primary"))
	k := ks["bootstrap-secrets"]
	for i := range k.substituteFrom {
		k.substituteFrom[i].optional = true
	}
	k.dependsOn = without(k.dependsOn, "bootstrap-seed")
	ks["bootstrap-secrets"] = k
	f := newSeedFixture(t, root)
	f.putAll(t, change("flux-system/harbor-robot-token", "", nil)(oldBootstrapSecrets()))
	if p := strings.Join(reconcileRegion(t, root, ks, f), "\n"); !strings.Contains(p, `renders ""`) {
		t.Errorf("an optional seed source on a region without a seed writes no empty value: the check cannot fail (%s)", p)
	}
}

func sortedKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// firstBootSeedKeys are the keys of bootstrap-seed.env in the first-boot template.
// The entry's folder depends on the form: the old form writes the file under
// /var/lib/catalyst, the new form under its staging folder; both forms share
// the one entry and so the one list of keys.
func firstBootSeedKeys(t *testing.T, root string) []string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, seedTemplate)) //nolint:gosec // a file of this repository
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(b), "\n")
	key := regexp.MustCompile(`^\s+([A-Z][A-Z0-9_]*)=\$\{base64encode\(`)
	entry := regexp.MustCompile(`^- path: (/var/lib/catalyst|\$\{node_content_version == "" \? "/var/lib/catalyst" : "/var/lib/node-firstboot"\})/bootstrap-seed\.env$`)
	var out []string
	for i, l := range lines {
		if !entry.MatchString(strings.TrimSpace(l)) {
			continue
		}
		for _, l := range lines[i+1:] {
			if strings.TrimSpace(l) == "" {
				break
			}
			if m := key.FindStringSubmatch(l); m != nil {
				out = append(out, m[1])
			}
		}
	}
	sort.Strings(out)
	if len(out) == 0 {
		t.Fatalf("%s: no bootstrap-seed.env entry", seedTemplate)
	}
	return out
}

// manifestReferences are the names the manifests of seedSecretsDir reference.
func manifestReferences(t *testing.T, root string) []string {
	t.Helper()
	seen := map[string]string{}
	for _, r := range renderBootstrapSecrets(t, root, map[string]string{}) {
		for _, n := range r.refs {
			seen[n] = ""
		}
	}
	return sortedKeys(seen)
}

// compareWithOld lists every difference between the rendered Secrets and
// want (the old ones, or the old ones as the upgrade must leave them): the set
// of Secrets, and per Secret its type, keys, values and reflector annotations.
// The annotations are compared only when type and values are equal.
func compareWithOld(want []liveSecret, rendered []renderedSecret) []string {
	var diffs []string
	byID := map[string]renderedSecret{}
	for _, r := range rendered {
		byID[r.id()] = r
	}
	if len(rendered) != len(want) {
		diffs = append(diffs, fmt.Sprintf("%d Secrets rendered, want %d", len(rendered), len(want)))
	}
	reflectorOnly := func(m map[string]string) map[string]string {
		out := map[string]string{}
		for k, v := range m {
			if strings.HasPrefix(k, reflectorKey) {
				out[k] = v
			}
		}
		return out
	}
	for _, o := range want {
		r, ok := byID[o.id()]
		switch {
		case !ok:
			diffs = append(diffs, o.id()+" is not rendered")
		case r.typ != o.typ:
			diffs = append(diffs, fmt.Sprintf("%s type %s, want %s", o.id(), r.typ, o.typ))
		case !reflect.DeepEqual(r.data, o.data):
			diffs = append(diffs, fmt.Sprintf("%s values %q, want %q", o.id(), r.data, o.data))
		case !reflect.DeepEqual(reflectorOnly(r.annotations), reflectorOnly(o.annotations)):
			diffs = append(diffs, fmt.Sprintf("%s reflector annotations %v, want %v", o.id(), reflectorOnly(r.annotations), reflectorOnly(o.annotations)))
		}
	}
	return diffs
}

// (c) The manifests rendered from the seed the builder makes equal the
// Secrets as they were, with every value, flux-system/object-storage gains the
// reflector annotations of SEC-181 and the lists of flux-system/ghcr-pull leave
// out its own namespace; a second run changes nothing.
func TestBootstrapSeedUpgradeKeepsTheOldValues(t *testing.T) {
	root := repoRoot(t)
	old := oldBootstrapSecrets()
	f := newSeedFixture(t, root)
	f.putAll(t, old)
	if rc, out := f.build(t); rc != 0 {
		t.Fatalf("build-seed.sh exits %d: %s", rc, out)
	}
	seed, _ := f.get(t, seedNamespace, seedSecret)
	rendered := renderBootstrapSecrets(t, root, seed)
	for _, d := range compareWithOld(upgradedBootstrapSecrets(), rendered) {
		t.Errorf("rendered from the built seed: %s", d)
	}
	// Against the Secrets as first boot wrote them, the differences are the
	// pool-domain manager's login (SOV-331) and the key of the parent's
	// PowerDNS (SOV-311), no longer rendered, the annotations gained by
	// flux-system/object-storage, the lists of flux-system/ghcr-pull (SOV-737)
	// and the one new Secret,
	// flux-system/model-upstream-key (AIP-321): no other value is lost and no
	// other Secret changes. Two gone and one new make one Secret fewer.
	if d := compareWithOld(old, rendered); len(d) != 5 ||
		d[0] != fmt.Sprintf("%d Secrets rendered, want %d", len(old)-1, len(old)) ||
		d[1] != poolLoginID+" is not rendered" ||
		d[2] != formerDNSKeyID+" is not rendered" ||
		!strings.HasPrefix(d[3], "flux-system/ghcr-pull reflector annotations ") ||
		!strings.HasPrefix(d[4], "flux-system/object-storage reflector annotations ") {
		t.Errorf("against the Secrets first boot wrote, want one Secret fewer, only %s and %s not rendered, the lists of flux-system/ghcr-pull changed and the reflector annotations of flux-system/object-storage gained, got %q", poolLoginID, formerDNSKeyID, d)
	}
	oldIDs := map[string]bool{}
	for _, o := range old {
		oldIDs[o.id()] = true
	}
	var added []string
	for _, r := range rendered {
		if !oldIDs[r.id()] {
			added = append(added, r.id())
		}
	}
	if !reflect.DeepEqual(added, []string{"flux-system/model-upstream-key"}) {
		t.Errorf("the Secrets rendered beside those first boot wrote are %v, want only flux-system/model-upstream-key", added)
	}
	for _, r := range rendered {
		f.put(t, r.ns, r.name, r.data)
	}
	if work, _ := os.ReadDir(filepath.Join(f.dir, "work")); len(work) != 0 {
		t.Errorf("the seed's values stay in the work folder: %d files", len(work))
	}

	before, calls := f.snapshot(t), f.calls(t)
	rc, out := f.build(t)
	if rc != 0 || !strings.Contains(out, "holds every value, nothing to add") {
		t.Errorf("a second run exits %d and says %q; want 0 and nothing to add", rc, out)
	}
	if after := f.snapshot(t); !reflect.DeepEqual(before, after) {
		t.Error("a second run changed the Secrets")
	}
	if strings.Contains(strings.TrimPrefix(f.calls(t), calls), " create ") {
		t.Error("a second run called kubectl create")
	}
	seed2, _ := f.get(t, seedNamespace, seedSecret)
	if again := renderBootstrapSecrets(t, root, seed2); !reflect.DeepEqual(again, rendered) {
		t.Error("a second render differs from the first")
	}

	// The check can fail: one reflector namespace, one value and one type
	// changed are each found.
	for what, edit := range map[string]func(*liveSecret){
		"a reflector namespace": func(s *liveSecret) { s.annotations = reflection("catalyst-system,harbor") },
		"a value":               func(s *liveSecret) { s.data = map[string]string{"token": "another"} },
		"a type":                func(s *liveSecret) { s.typ = "kubernetes.io/basic-auth" },
	} {
		changed := upgradedBootstrapSecrets()
		edit(&changed[0])
		if len(compareWithOld(changed, rendered)) == 0 {
			t.Errorf("%s changed is not found", what)
		}
	}
	// ... and a render of flux-system/object-storage that loses a value, or
	// lacks the annotations, is found.
	for what, edit := range map[string]func(*renderedSecret){
		"a lost value":             func(r *renderedSecret) { delete(r.data, "s3-bucket") },
		"no reflector annotations": func(r *renderedSecret) { r.annotations = map[string]string{} },
	} {
		broken, n := renderBootstrapSecrets(t, root, seed), 0
		for i := range broken {
			if broken[i].id() == "flux-system/object-storage" {
				edit(&broken[i])
				n++
			}
		}
		if n != 1 {
			t.Fatalf("flux-system/object-storage is rendered %d times, want 1", n)
		}
		if len(compareWithOld(upgradedBootstrapSecrets(), broken)) == 0 {
			t.Errorf("flux-system/object-storage rendered with %s is not found", what)
		}
	}
}

// sec153Seed is the seed of a Sovereign installed between SEC-153 and
// SEC-154: the five values of SEC-153, as first boot wrote them, the
// pool-domain manager's login and the key of the parent's PowerDNS among them.
func sec153Seed(t *testing.T, root string) map[string]string {
	t.Helper()
	out := poolLoginSeed()
	for k, v := range formerDNSKeySeed() {
		out[k] = v
	}
	for k, v := range builtSeed(t, root) {
		switch k {
		case "HARBOR_ROBOT_TOKEN", "HANDOVER_JWT_PUBLIC_KEY":
			out[k] = v
		}
	}
	if len(out) != 5 {
		t.Fatalf("the built seed lacks a key of SEC-153: %v", sortedKeys(out))
	}
	return out
}

// (d) On a region whose seed lacks the values of ghcr-pull and object-storage
// (installed between SEC-153 and SEC-154), the builder adds
// them from those Secrets with one patch, never changes a value the seed holds,
// renders every Secret as it was (flux-system/object-storage with the reflector
// annotations of SEC-181), keeps the kit reconciling, and on a missing Secret
// writes nothing; a second run adds nothing.
func TestBootstrapSeedUpgradeAddsWhatTheSeedLacks(t *testing.T) {
	root := repoRoot(t)
	partial := sec153Seed(t, root)

	f := newSeedFixture(t, root)
	f.putAll(t, oldBootstrapSecrets())
	f.put(t, seedNamespace, seedSecret, partial)
	rc, out := f.build(t)
	if rc != 0 || !strings.Contains(out, "added to flux-system/bootstrap-seed") {
		t.Fatalf("build-seed.sh on a seed of SEC-153 exits %d and says %q; want 0 and the values added", rc, out)
	}
	if calls := f.calls(t); strings.Contains(calls, " create ") || strings.Count(calls, " patch secret bootstrap-seed ") != 1 {
		t.Errorf("want one patch of the seed and no create, calls:\n%s", calls)
	}
	seed, _ := f.get(t, seedNamespace, seedSecret)
	// The completed seed is the seed built from the Secrets with the two values
	// of the pool-domain manager's login (SOV-331) it held; the key of the
	// parent's PowerDNS it held is removed by the same patch (SOV-311).
	want := builtSeed(t, root)
	for k, v := range poolLoginSeed() {
		want[k] = v
	}
	if !reflect.DeepEqual(seed, want) {
		t.Errorf("the completed seed %v differs from the seed built from the Secrets with the login it held %v", sortedKeys(seed), sortedKeys(want))
	}
	for _, d := range compareWithOld(upgradedBootstrapSecrets(), renderBootstrapSecrets(t, root, seed)) {
		t.Errorf("rendered from the completed seed: %s", d)
	}
	if work, _ := os.ReadDir(filepath.Join(f.dir, "work")); len(work) != 0 {
		t.Errorf("the seed's values stay in the work folder: %d files", len(work))
	}
	before, calls := f.snapshot(t), f.calls(t)
	if rc, out := f.build(t); rc != 0 || !strings.Contains(out, "holds every value, nothing to add") {
		t.Errorf("a second run exits %d and says %q; want 0 and nothing to add", rc, out)
	}
	if after := f.snapshot(t); !reflect.DeepEqual(before, after) || strings.Contains(strings.TrimPrefix(f.calls(t), calls), " patch ") {
		t.Error("a second run changed the seed")
	}

	// A value the seed holds stays as first boot wrote it, also when the live
	// Secret has another one.
	held := map[string]string{}
	for k, v := range partial {
		held[k] = v
	}
	held["HARBOR_ROBOT_TOKEN"] = base64.StdEncoding.EncodeToString([]byte("the value first boot wrote"))
	keep := func(script string) bool {
		g := newSeedFixture(t, root)
		if script != "" {
			if err := os.WriteFile(g.script, []byte(script), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		g.putAll(t, oldBootstrapSecrets())
		g.put(t, seedNamespace, seedSecret, held)
		if rc, out := g.build(t); rc != 0 {
			t.Fatalf("build-seed.sh exits %d: %s", rc, out)
		}
		got, _ := g.get(t, seedNamespace, seedSecret)
		return got["HARBOR_ROBOT_TOKEN"] == held["HARBOR_ROBOT_TOKEN"]
	}
	if !keep("") {
		t.Error("the builder changed HARBOR_ROBOT_TOKEN, a value the seed holds")
	}
	// The check can fail: a builder that does not skip the values the seed
	// holds patches them with the live values.
	script, _ := seedBuilderScript(t, root)
	broken := strings.Replace(script, `if grep -qx "$var" "$have"; then`, `if false; then`, 1)
	if broken == script {
		t.Fatal("the builder has no skip of a value the seed holds to break")
	}
	if keep(broken) {
		t.Error("a builder that patches the values the seed holds is not found: the check cannot fail")
	}

	// A missing Secret writes nothing: the seed stays as it was.
	g := newSeedFixture(t, root)
	var without []liveSecret
	for _, s := range oldBootstrapSecrets() {
		if s.name != "ghcr-pull" {
			without = append(without, s)
		}
	}
	g.putAll(t, without)
	g.put(t, seedNamespace, seedSecret, partial)
	snap := g.snapshot(t)
	if rc, out := g.build(t); rc != 1 || !strings.Contains(out, "Secret flux-system/ghcr-pull key .dockerconfigjson: ") {
		t.Errorf("without ghcr-pull build-seed.sh exits %d and says %q; want 1, naming the Secret and its key", rc, out)
	}
	if after := g.snapshot(t); !reflect.DeepEqual(snap, after) || strings.Contains(g.calls(t), " patch ") {
		t.Error("without ghcr-pull the seed or a Secret changed")
	}

	// Flux's order on every region folder: the seed is completed before
	// bootstrap-secrets renders, and the kit finds every Secret.
	for _, dir := range rootFolders(t, root) {
		h := newSeedFixture(t, root)
		h.putAll(t, oldBootstrapSecrets())
		h.put(t, seedNamespace, seedSecret, partial)
		for _, p := range reconcileRegion(t, root, rootKustomizations(t, root, dir), h) {
			t.Errorf("%s, installed with a seed of SEC-153: %s", dir, p)
		}
	}
}

// formerLoginEntries are the two SEED_ENTRIES of the pool-domain manager's
// login before SOV-331: a builder with them is the builder of a revert.
const formerLoginEntries = "PDM_BASIC_AUTH_USER flux-system pdm-basicauth username data\nPDM_BASIC_AUTH_PASS flux-system pdm-basicauth password data\n"

var poolLogin = regexp.MustCompile(`(?i)pdm[-_]basic`)

// loginPlanted lists where the kit plants or reads the pool-domain manager's
// login.
func loginPlanted(entries string, rendered []renderedSecret, keys map[string][]string) []string {
	return planted(poolLogin, poolLoginID, "the login", entries, rendered, keys)
}

// planted lists where the kit plants or reads what pattern names: a builder
// entry, a rendered Secret (id, or a name pattern matches), or one of keys (a
// seed key that first boot writes or a manifest reads, a Secret the builder's
// Role grants, a provider variable).
func planted(pattern *regexp.Regexp, id, what, entries string, rendered []renderedSecret, keys map[string][]string) []string {
	var out []string
	if pattern.MatchString(entries) {
		out = append(out, "the builder's SEED_ENTRIES read "+what)
	}
	for _, r := range rendered {
		if r.id() == id || pattern.MatchString(r.name) {
			out = append(out, "the manifests render "+r.id())
		}
	}
	for where, l := range keys {
		for _, k := range l {
			if pattern.MatchString(k) {
				out = append(out, where+" "+k)
			}
		}
	}
	sort.Strings(out)
	return out
}

// seedGrants are the Secrets, namespace/name, that the builder's Roles let it
// get.
func seedGrants(t *testing.T, root string) []string {
	t.Helper()
	var out []string
	for _, d := range readYAMLDocs(t, filepath.Join(root, seedRBACFile)) {
		if d["kind"] != "Role" {
			continue
		}
		for _, r := range list(d["rules"]) {
			if !strings.Contains(fmt.Sprint(dig(r, "verbs")), "get") {
				continue
			}
			for _, n := range list(dig(r, "resourceNames")) {
				out = append(out, fmt.Sprint(dig(d, "metadata", "namespace"))+"/"+fmt.Sprint(n))
			}
		}
	}
	sort.Strings(out)
	return out
}

// moduleVariables are the variables that the provider modules declare and
// their contract lists: the values the provisioning engine can hand a module.
func moduleVariables(t *testing.T, root string) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(root, "infra", "providers", "*", "variables.tf"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no variables.tf of a provider module: %v", err)
	}
	decl := regexp.MustCompile(`(?m)^variable "([^"]+)"`)
	var out []string
	for _, f := range files {
		b, err := os.ReadFile(filepath.Clean(f))
		if err != nil {
			t.Fatal(err)
		}
		vars := decl.FindAllStringSubmatch(string(b), -1)
		if len(vars) == 0 {
			t.Fatalf("%s declares no variable", f)
		}
		for _, m := range vars {
			out = append(out, filepath.Base(filepath.Dir(f))+": "+m[1])
		}
	}
	contract := filepath.Join(root, "infra", "providers", "_contract", "contract.json")
	for _, d := range readYAMLDocs(t, contract) {
		for _, v := range list(d["variables"]) {
			out = append(out, "contract: "+fmt.Sprint(dig(v, "name")))
		}
	}
	if !slices.Contains(out, "contract: org_email") {
		t.Fatalf("%s: the variables are not read", contract)
	}
	return out
}

// entrySecrets are the Secrets, namespace/name, that SEED_ENTRIES name, and
// the seed itself: those the builder reads.
func entrySecrets(entries string) []string {
	seen := map[string]bool{seedNamespace + "/" + seedSecret: true}
	for _, l := range strings.Split(entries, "\n") {
		if f := strings.Fields(l); len(f) == 5 {
			seen[f[1]+"/"+f[2]] = true
		}
	}
	out := make([]string, 0, len(seen))
	for id := range seen {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// (e) SOV-331: the kit plants no login of the pool-domain manager on a
// Sovereign: first boot writes none into the seed, the builder reads no
// pdm-basicauth and its Roles grant no read of it (they grant get on exactly
// the Secrets it reads), no manifest renders it or reads a key of it, and no
// provider module or its contract has a variable of it. Once prune has
// deleted pdm-basicauth, the builder still succeeds: on a region without a
// seed it builds one, and on a region whose seed holds the login it adds
// nothing and keeps those two values. That keeps a revert safe: the builder of
// a revert finds the login in the seed and never reads the deleted Secret.
func TestBootstrapSeedUpgradeDropsThePoolDomainManagersLogin(t *testing.T) {
	root := repoRoot(t)
	_, entries := seedBuilderScript(t, root)
	seed := builtSeed(t, root)
	keys := map[string][]string{
		"first boot writes the seed key":   firstBootSeedKeys(t, root),
		"the builder writes the seed key":  sortedKeys(seed),
		"a manifest reads the seed key":    manifestReferences(t, root),
		"the builder's Role grants get on": seedGrants(t, root),
		"the provider variable":            moduleVariables(t, root),
	}
	rendered := renderBootstrapSecrets(t, root, seed)
	for _, p := range loginPlanted(entries, rendered, keys) {
		t.Error(p)
	}
	if grants, reads := seedGrants(t, root), entrySecrets(entries); !reflect.DeepEqual(grants, reads) {
		t.Errorf("%s grants get on %v, the builder reads %v", seedRBACFile, grants, reads)
	}
	if reflect.DeepEqual(entrySecrets(entries), entrySecrets(entries+formerLoginEntries)) {
		t.Error("the former entries add no read to grant: the check cannot fail")
	}
	// The check can fail: the former entries, a rendered pdm-basicauth and a
	// seed key of the login are each found.
	if len(loginPlanted(entries+formerLoginEntries, rendered, keys)) == 0 {
		t.Error("the builder's former entries are not found: the check cannot fail")
	}
	planted := append(append([]renderedSecret(nil), rendered...), renderedSecret{liveSecret: liveSecret{ns: "flux-system", name: "pdm-basicauth"}})
	if len(loginPlanted(entries, planted, keys)) == 0 {
		t.Error("a rendered pdm-basicauth is not found: the check cannot fail")
	}
	if len(loginPlanted(entries, rendered, map[string][]string{"a manifest reads the seed key": {"PDM_BASIC_AUTH_PASS"}})) == 0 {
		t.Error("a seed key of the login is not found: the check cannot fail")
	}

	// On a region that still holds pdm-basicauth, the builder never reads it.
	f := newSeedFixture(t, root)
	f.putAll(t, oldBootstrapSecrets())
	if rc, out := f.build(t); rc != 0 || strings.Contains(f.calls(t), "secret pdm-basicauth") {
		t.Errorf("on the Secrets first boot wrote, build-seed.sh exits %d (%q) and reads pdm-basicauth: %v", rc, out, strings.Contains(f.calls(t), "secret pdm-basicauth"))
	}
	// ... which a builder with the former entries does.
	f = newSeedFixture(t, root)
	f.entries += formerLoginEntries
	f.putAll(t, oldBootstrapSecrets())
	f.build(t)
	if !strings.Contains(f.calls(t), "secret pdm-basicauth") {
		t.Error("a builder with the former entries does not read pdm-basicauth: the check cannot fail")
	}

	// After the prune: no seed, the builder builds it from the other Secrets.
	f = newSeedFixture(t, root)
	f.putAll(t, upgradedBootstrapSecrets())
	if rc, out := f.build(t); rc != 0 {
		t.Errorf("after the prune of pdm-basicauth, build-seed.sh exits %d: %s", rc, out)
	} else if got, _ := f.get(t, seedNamespace, seedSecret); !reflect.DeepEqual(got, seed) {
		t.Errorf("after the prune of pdm-basicauth, the built seed holds %v, want %v", sortedKeys(got), sortedKeys(seed))
	}

	// After the prune, with a seed that holds the login: this builder and the
	// builder of a revert add nothing, change nothing, and read no
	// pdm-basicauth.
	held := map[string]string{}
	for k, v := range seed {
		held[k] = v
	}
	for k, v := range poolLoginSeed() {
		held[k] = v
	}
	for what, extra := range map[string]string{"this builder": "", "the builder of a revert": formerLoginEntries} {
		g := newSeedFixture(t, root)
		g.entries += extra
		g.putAll(t, upgradedBootstrapSecrets())
		g.put(t, seedNamespace, seedSecret, held)
		before := g.snapshot(t)
		rc, out := g.build(t)
		if rc != 0 || !strings.Contains(out, "holds every value, nothing to add") {
			t.Errorf("%s, after the prune with a seed that holds the login, exits %d and says %q; want 0 and nothing to add", what, rc, out)
		}
		if after := g.snapshot(t); !reflect.DeepEqual(before, after) || strings.Contains(g.calls(t), "secret pdm-basicauth") {
			t.Errorf("%s, after the prune with a seed that holds the login, changed the seed or read pdm-basicauth", what)
		}
	}
	// The check can fail: the builder of a revert on a seed without the login
	// stops, naming pdm-basicauth.
	g := newSeedFixture(t, root)
	g.entries += formerLoginEntries
	g.putAll(t, upgradedBootstrapSecrets())
	g.put(t, seedNamespace, seedSecret, seed)
	if rc, out := g.build(t); rc != 1 || !strings.Contains(out, "Secret "+poolLoginID+" key username: ") {
		t.Errorf("the builder of a revert on a seed without the login exits %d and says %q; want 1, naming %s", rc, out, poolLoginID)
	}
}

// formerDNSKeyEntry is the SEED_ENTRIES line of the key of the parent's
// PowerDNS before SOV-311. A builder with it is not a revert of SOV-311, which
// also removed the decode of a text entry from the seed Job.
const formerDNSKeyEntry = "POWERDNS_API_KEY flux-system sovereign-tls-secrets POWERDNS_API_KEY text\n"

// parentDNS names the key of the parent's PowerDNS (seed key, provider
// variable, Secret) and the provider variable of the parent's endpoint.
var parentDNS = regexp.MustCompile(`(?i)powerdns[-_]api[-_]key|pdns[-_]api[-_]host|sovereign-tls-secrets`)

// (f) SOV-311: the kit plants no key of the parent's PowerDNS on a Sovereign:
// first boot writes none into the seed, the builder reads no
// sovereign-tls-secrets and its Roles grant no read of it, no manifest renders
// it or reads the key, and no provider module or its contract has a variable
// of the key or of the parent's endpoint. Once prune has deleted
// sovereign-tls-secrets the builder still succeeds without it, and on a region
// whose seed holds the key this builder and a builder with the former entry
// add nothing and keep it.
func TestBootstrapSeedUpgradeDropsTheParentsDNSKey(t *testing.T) {
	root := repoRoot(t)
	_, entries := seedBuilderScript(t, root)
	seed := builtSeed(t, root)
	keys := map[string][]string{
		"first boot writes the seed key":   firstBootSeedKeys(t, root),
		"the builder writes the seed key":  sortedKeys(seed),
		"a manifest reads the seed key":    manifestReferences(t, root),
		"the builder's Role grants get on": seedGrants(t, root),
		"the provider variable":            moduleVariables(t, root),
	}
	rendered := renderBootstrapSecrets(t, root, seed)
	found := func(entries string, rendered []renderedSecret, keys map[string][]string) []string {
		return planted(parentDNS, formerDNSKeyID, "the key of the parent's PowerDNS", entries, rendered, keys)
	}
	for _, p := range found(entries, rendered, keys) {
		t.Error(p)
	}
	// The check can fail: the former entry, a rendered sovereign-tls-secrets,
	// a seed key and a provider variable of the endpoint are each found.
	if len(found(entries+formerDNSKeyEntry, rendered, keys)) == 0 {
		t.Error("the builder's former entry is not found: the check cannot fail")
	}
	again := append(append([]renderedSecret(nil), rendered...), renderedSecret{liveSecret: liveSecret{ns: "flux-system", name: "sovereign-tls-secrets"}})
	if len(found(entries, again, keys)) == 0 {
		t.Error("a rendered sovereign-tls-secrets is not found: the check cannot fail")
	}
	for _, k := range []string{"POWERDNS_API_KEY", "huawei: pdns_api_host", "contract: powerdns_api_key"} {
		if len(found(entries, rendered, map[string][]string{"a planted": {k}})) == 0 {
			t.Errorf("%s is not found: the check cannot fail", k)
		}
	}

	// On a region that still holds sovereign-tls-secrets, the builder never
	// reads it ...
	f := newSeedFixture(t, root)
	f.putAll(t, oldBootstrapSecrets())
	if rc, out := f.build(t); rc != 0 || strings.Contains(f.calls(t), "secret sovereign-tls-secrets") {
		t.Errorf("on the Secrets first boot wrote, build-seed.sh exits %d (%q) and reads sovereign-tls-secrets: %v", rc, out, strings.Contains(f.calls(t), "secret sovereign-tls-secrets"))
	}
	// ... which a builder with the former entry does.
	f = newSeedFixture(t, root)
	f.entries += formerDNSKeyEntry
	f.putAll(t, oldBootstrapSecrets())
	f.build(t)
	if !strings.Contains(f.calls(t), "secret sovereign-tls-secrets") {
		t.Error("a builder with the former entry does not read sovereign-tls-secrets: the check cannot fail")
	}

	// After the prune, no seed: the builder builds it from the other Secrets
	// and reads no sovereign-tls-secrets.
	f = newSeedFixture(t, root)
	f.putAll(t, upgradedBootstrapSecrets())
	if rc, out := f.build(t); rc != 0 {
		t.Errorf("after the prune of sovereign-tls-secrets, build-seed.sh exits %d: %s", rc, out)
	} else if got, _ := f.get(t, seedNamespace, seedSecret); !reflect.DeepEqual(got, seed) || strings.Contains(f.calls(t), "secret sovereign-tls-secrets") {
		t.Errorf("after the prune of sovereign-tls-secrets, the built seed holds %v (want %v), or the builder read the deleted Secret", sortedKeys(got), sortedKeys(seed))
	}

	// After the prune, with a seed that holds the key: the builder removes the
	// key, keeps every other value, and reads no sovereign-tls-secrets.
	held := map[string]string{}
	for k, v := range seed {
		held[k] = v
	}
	for k, v := range formerDNSKeySeed() {
		held[k] = v
	}
	if len(held) == len(seed) {
		t.Fatal("the former seed holds no POWERDNS_API_KEY: the check cannot fail")
	}
	g := newSeedFixture(t, root)
	g.putAll(t, upgradedBootstrapSecrets())
	g.put(t, seedNamespace, seedSecret, held)
	if rc, out := g.build(t); rc != 0 || !strings.Contains(out, "POWERDNS_API_KEY is not held") {
		t.Errorf("after the prune with a seed that holds the key, build-seed.sh exits %d and says %q; want 0, the key no longer held", rc, out)
	}
	if got, _ := g.get(t, seedNamespace, seedSecret); !reflect.DeepEqual(got, seed) || strings.Contains(g.calls(t), "secret sovereign-tls-secrets") {
		t.Errorf("after the prune with a seed that holds the key, the seed holds %v (want %v: the parent's DNS key removed), or the builder read sovereign-tls-secrets", sortedKeys(got), sortedKeys(seed))
	}
	// The check can fail: a builder with the former entry on a seed without
	// the key stops, naming sovereign-tls-secrets.
	g = newSeedFixture(t, root)
	g.entries += formerDNSKeyEntry
	g.putAll(t, upgradedBootstrapSecrets())
	g.put(t, seedNamespace, seedSecret, seed)
	if rc, out := g.build(t); rc != 1 || !strings.Contains(out, "Secret "+formerDNSKeyID+" key POWERDNS_API_KEY: ") {
		t.Errorf("a builder with the former entry on a seed without the key exits %d and says %q; want 1, naming %s", rc, out, formerDNSKeyID)
	}
}

// firstBootOnlySeedKeys are the keys of bootstrap-seed.env that the seed holds
// only on a Sovereign whose first boot wrote them (SEC-060): no bootstrap
// Secret holds their value, so the builder cannot add them to the seed of a
// Sovereign installed before them, and no manifest under
// clusters/_template/bootstrap-secrets renders them. KEYCLOAK_CLIENT_SECRET_SALT
// is the salt of the derived Keycloak client secrets; the HelmRelease of kit
// slot 09 reads it from the seed with an optional valuesFrom, so on a
// Sovereign whose seed lacks it the chart keeps the unsalted secrets Keycloak
// already holds, and the kit keeps reconciling.
var firstBootOnlySeedKeys = []string{"KEYCLOAK_CLIENT_SECRET_SALT"}

// seedSaltReaders are the kit slots that read the salt: bp-keycloak derives the
// per-Organization broker client secrets with it.
var seedSaltReaders = []string{"clusters/_template/bootstrap-kit/09-keycloak.yaml"}

// seedSaltNonReaders are the kit slots that must not read the salt (SEC-224):
// bp-catalyst-platform derives no Keycloak client secret, it reads the
// catalyst-api-server and pin broker client secrets as files of values
// bp-keycloak generates in the secret store.
var seedSaltNonReaders = []string{"clusters/_template/bootstrap-kit/13-bp-catalyst-platform.yaml"}

// withoutFirstBootOnly drops the keys only first boot writes into the seed:
// those of firstBootOnlySeedKeys and of firstBootRenderedSeedKeys.
func withoutFirstBootOnly(keys []string) []string {
	var out []string
	for _, k := range keys {
		if _, rendered := firstBootRenderedSeedKeys[k]; !rendered && !slicesContain(firstBootOnlySeedKeys, k) {
			out = append(out, k)
		}
	}
	return out
}

func slicesContain(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

// seedValuesFrom are the valuesFrom entries of the HelmReleases in file that
// read the seed Secret, by key.
func seedValuesFrom(t *testing.T, file string) map[string]map[string]any {
	t.Helper()
	out := map[string]map[string]any{}
	for _, d := range readYAMLDocs(t, file) {
		if d["kind"] != "HelmRelease" {
			continue
		}
		for _, v := range list(dig(d, "spec", "valuesFrom")) {
			e, _ := v.(map[string]any)
			if e["kind"] == "Secret" && e["name"] == seedSecret {
				out[fmt.Sprint(e["valuesKey"])] = e
			}
		}
	}
	return out
}

// TestBootstrapSeedFirstBootOnlyKeysKeepTheKitReconciling (SEC-060): a key that
// only first boot writes into the seed is in the first-boot seed file, is
// written by no builder entry and rendered by no manifest, and every
// HelmRelease of the kit that reads it does so with an optional valuesFrom of
// the seed Secret, into sso.tier1ClientSecretSalt; slot 09 reads it and slot 13
// does not (SEC-224). A Sovereign installed before the key existed has a seed
// without it: a required valuesFrom would stop the release there.
func TestBootstrapSeedFirstBootOnlyKeysKeepTheKitReconciling(t *testing.T) {
	root := repoRoot(t)
	firstBoot := firstBootSeedKeys(t, root)
	built := sortedKeys(builtSeed(t, root))
	refs := manifestReferences(t, root)
	for _, k := range firstBootOnlySeedKeys {
		if !slicesContain(firstBoot, k) {
			t.Errorf("%s: first boot does not write %s into bootstrap-seed.env", seedTemplate, k)
		}
		if slicesContain(built, k) {
			t.Errorf("%s: the builder writes %s, which no bootstrap Secret of an older Sovereign holds", seedJobFile, k)
		}
		if slicesContain(refs, k) {
			t.Errorf("%s: a manifest renders ${%s}; on a Sovereign whose seed lacks it, it would render an empty value", seedSecretsDir, k)
		}
	}
	problems := func(readers map[string]map[string]map[string]any) []string {
		var out []string
		for _, f := range seedSaltReaders {
			e, ok := readers[f]["KEYCLOAK_CLIENT_SECRET_SALT"]
			switch {
			case !ok:
				out = append(out, f+": no valuesFrom of the seed key KEYCLOAK_CLIENT_SECRET_SALT")
			case e["optional"] != true:
				out = append(out, f+": the valuesFrom of KEYCLOAK_CLIENT_SECRET_SALT is not optional")
			case e["targetPath"] != "sso.tier1ClientSecretSalt":
				out = append(out, f+": the valuesFrom of KEYCLOAK_CLIENT_SECRET_SALT does not set sso.tier1ClientSecretSalt")
			}
		}
		return out
	}
	readers := map[string]map[string]map[string]any{}
	for _, f := range seedSaltReaders {
		readers[f] = seedValuesFrom(t, filepath.Join(root, f))
	}
	for _, p := range problems(readers) {
		t.Error(p)
	}
	for _, f := range seedSaltNonReaders {
		if _, ok := seedValuesFrom(t, filepath.Join(root, f))["KEYCLOAK_CLIENT_SECRET_SALT"]; ok {
			t.Errorf("%s: reads KEYCLOAK_CLIENT_SECRET_SALT, but it derives no Keycloak client secret (SEC-224)", f)
		}
	}

	// The check can fail: a required valuesFrom, a missing one, a wrong target.
	for _, c := range []struct {
		what string
		edit func(e map[string]any) map[string]any
	}{
		{"a required valuesFrom", func(e map[string]any) map[string]any { e["optional"] = false; return e }},
		{"no valuesFrom", func(map[string]any) map[string]any { return nil }},
		{"another target", func(e map[string]any) map[string]any { e["targetPath"] = "sso.salt"; return e }},
	} {
		broken := map[string]map[string]map[string]any{}
		for f, m := range readers {
			broken[f] = map[string]map[string]any{}
			for k, e := range m {
				c := map[string]any{}
				for kk, vv := range e {
					c[kk] = vv
				}
				broken[f][k] = c
			}
		}
		f := seedSaltReaders[0]
		if e := c.edit(broken[f]["KEYCLOAK_CLIENT_SECRET_SALT"]); e == nil {
			delete(broken[f], "KEYCLOAK_CLIENT_SECRET_SALT")
		}
		if len(problems(broken)) == 0 {
			t.Errorf("the check passes %s in %s", c.what, f)
		}
	}
}

// TestBootstrapSeedFirstBootRenderedKeysMayRenderEmpty (AIP-321): a key of
// firstBootRenderedSeedKeys is in the first-boot seed file, is read by a
// manifest and is written by no builder entry. Its one entry renders empty
// from a seed that lacks the key or holds it empty, and the key's value from a
// seed that holds it, with no problem either way; every other Secret renders
// as before. The tolerance covers that one entry alone: the same reference
// under stringData, under another key, in another Secret or inside a longer
// value, and a value that is not base64, are each a problem.
func TestBootstrapSeedFirstBootRenderedKeysMayRenderEmpty(t *testing.T) {
	root := repoRoot(t)
	firstBoot := firstBootSeedKeys(t, root)
	seed := builtSeed(t, root)
	built := sortedKeys(seed)
	refs := manifestReferences(t, root)
	for _, k := range sortedKeys(firstBootRenderedSeedKeys) {
		if !slicesContain(firstBoot, k) {
			t.Errorf("%s: first boot does not write %s into bootstrap-seed.env", seedTemplate, k)
		}
		if slicesContain(built, k) {
			t.Errorf("%s: the builder writes %s, which no bootstrap Secret of an older Sovereign holds", seedJobFile, k)
		}
		if !slicesContain(refs, k) {
			t.Errorf("%s: no manifest renders ${%s}", seedSecretsDir, k)
		}
	}

	const id, virtualKey = "flux-system/model-upstream-key", "ovk_ABCDEFGHIJKLMNOPQRSTUVWXYZ234567ABCDEFGH"
	with := func(v string) map[string]string {
		out := map[string]string{"MODEL_UPSTREAM_KEY": v}
		for k, s := range seed {
			out[k] = s
		}
		return out
	}
	render := func(r string, vars map[string]string) (string, []string) {
		var value string
		var problems []string
		n := 0
		for _, s := range renderBootstrapSecrets(t, r, vars) {
			problems = append(problems, s.problems...)
			if s.id() == id {
				value, n = s.data["key"], n+1
			}
		}
		if n != 1 {
			problems = append(problems, fmt.Sprintf("%s is rendered %d times, want 1", id, n))
		}
		return value, problems
	}
	for _, c := range []struct {
		what, want string
		vars       map[string]string
	}{
		{"a seed without the key", "", seed},
		{"a seed that holds the key empty", "", with("")},
		{"a seed that holds the key", virtualKey, with(base64.StdEncoding.EncodeToString([]byte(virtualKey)))},
	} {
		if got, p := render(root, c.vars); got != c.want || len(p) != 0 {
			t.Errorf("rendered from %s, %s data.key is %q with the problems %q; want %q and none", c.what, id, got, p, c.want)
		}
	}

	// The check can fail: each edit below must be a problem.
	copyRoot := func(edit func(name, text string) string) string {
		dst := t.TempDir()
		src := filepath.Join(root, seedSecretsDir)
		entries, err := os.ReadDir(src)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(dst, seedSecretsDir), 0o700); err != nil {
			t.Fatal(err)
		}
		changed := 0
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			b, err := os.ReadFile(filepath.Join(src, e.Name())) //nolint:gosec // a file of this repository
			if err != nil {
				t.Fatal(err)
			}
			text := edit(e.Name(), string(b))
			if text != string(b) {
				changed++
			}
			if err := os.WriteFile(filepath.Join(dst, seedSecretsDir, e.Name()), []byte(text), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if changed != 1 {
			t.Fatalf("the edit changed %d files, want 1", changed)
		}
		return dst
	}
	replace := func(file, old, repl string) func(name, text string) string {
		return func(name, text string) string {
			if name != file {
				return text
			}
			return strings.Replace(text, old, repl, 1)
		}
	}
	const entry = "data:\n  key: \"${MODEL_UPSTREAM_KEY}\"\n"
	mutants := []struct {
		what string
		edit func(name, text string) string
	}{
		{"the reference under stringData", replace("model-upstream-key.yaml", entry, "stringData:\n  key: \"${MODEL_UPSTREAM_KEY}\"\n")},
		{"the reference under another key", replace("model-upstream-key.yaml", entry, "data:\n  token: \"${MODEL_UPSTREAM_KEY}\"\n")},
		{"the reference inside a longer value", replace("model-upstream-key.yaml", entry, "data:\n  key: \"x${MODEL_UPSTREAM_KEY}\"\n")},
		{"the reference in another Secret", replace("harbor-robot-token.yaml", "  token: \"${HARBOR_ROBOT_TOKEN}\"\n", "  token: \"${HARBOR_ROBOT_TOKEN}\"\n  upstream: \"${MODEL_UPSTREAM_KEY}\"\n")},
	}
	for _, m := range mutants {
		if _, p := render(copyRoot(m.edit), seed); len(p) == 0 {
			t.Errorf("%s renders from a seed without the key with no problem", m.what)
		}
	}
	if _, p := render(root, with("not base64 text!")); len(p) == 0 {
		t.Error("a seed value of MODEL_UPSTREAM_KEY that is not base64 renders with no problem")
	}
}
