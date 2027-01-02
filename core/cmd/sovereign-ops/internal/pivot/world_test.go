package pivot

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite/fake"
)

// The fixture's secret values. Every test greps what a run gives out for
// each of them, raw, base64 and JSON escaped.
var (
	bootKey   = map[string]string{"access_key": "BOOTAK7Q2M9X4LFIXTURE", "secret_key": "boot-sk/Fixture+Value=0001", "project_id": "0f1e2d3c4b5a69788796a5b4c3d2e1f0"}
	ownKeyFix = map[string]string{"access_key": "OWNAK3H8P1R6TFIXTURE", "secret_key": "own-sk/Fixture+Value=0002", "project_id": "0f1e2d3c4b5a69788796a5b4c3d2e1f0"}
	bucketKey = map[string]string{"access-key": "BUCKETAK5Z0FIXTURE", "secret-key": "bucket-sk/Fixture+Value=0003"}
)

const (
	baoTokenFix = "s.fixture-openbao-token-of-role-sovereign-ops" //nolint:gosec // G101: a made-up token of the tests
	dynadotFix  = "dynadot-fixture-secret-0004"
	seedFix     = "admin-seed-fixture-0005" // a variable the pack marks sensitive
	giteaFix    = "gitea/fixture+0006"      // the Gitea token, with signs an address escapes
	peerFix     = "peer-openbao-fixture-0007"
	selfFix     = "me-east-215-a"
	peerID      = "me-east-215-b"
	rootFix     = "clusters/t42.omani.works/regions/" + selfFix + "/platform/root/"
	deployment  = "dep-0123456789abcdef"
	lineageFix  = "7a1b2c3d-0000-4000-8000-00000000f1x0"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// stateDoc is a state of lineage l at serial s with n resources.
func stateDoc(l string, s, n int) []byte {
	res := make([]map[string]string, n)
	for i := range res {
		res[i] = map[string]string{"type": "terraform_data", "name": fmt.Sprintf("r%d", i)}
	}
	b, _ := json.Marshal(map[string]interface{}{"version": 4, "serial": s, "lineage": l, "resources": res})
	return b
}

// custodyTfvars are the bootstrap run's variables: the bootstrap key under the
// pack's names, and a secret that is no cloud key.
func custodyTfvars() []byte {
	b, _ := json.Marshal(map[string]interface{}{"huawei_access_key": bootKey["access_key"], "huawei_secret_key": bootKey["secret_key"],
		"huawei_project_id": bootKey["project_id"], "dynadot_key": dynadotFix, "admin_seed": seedFix, settingAPIDomain: callFix[settingAPIDomain], settingInsecureTLS: callFix[settingInsecureTLS],
		"regions":   []map[string]string{{"code": selfFix, "cloud_region": callFix[settingRegion]}},
		"variables": map[string]string{"SOVEREIGN_CONSUME": "origin", "LOCAL_REGISTRY_HOST": "registry.example.test"}})
	return b
}

// pullFix is the login the Sovereign made for its own registry.
var pullFix = pullLogin{"robot$t42-pull", "own-pull-fixture-0009"}

// registryLogin mounts the login l of the own registry as file.
func (w *world) registryLogin(file string, l pullLogin) {
	w.t.Helper()
	b, err := json.Marshal(map[string]interface{}{"auths": map[string]interface{}{
		"ghcr.io":               map[string]string{"username": "parent", "password": "parent-pull-fixture"},
		"registry.example.test": map[string]string{"auth": base64.StdEncoding.EncodeToString([]byte(l.user + ":" + l.password))}}})
	must(w.t, err)
	must(w.t, os.WriteFile(file, b, 0o600))
	w.cfg.registryLogin = file
}

// memStore is the store of a peer region.
type memStore map[string]map[string]interface{}

func (m memStore) get(_ context.Context, path string) (map[string]interface{}, error) {
	return m[path], nil
}

func (m memStore) put(_ context.Context, path string, data map[string]interface{}) error {
	m[path] = data
	return nil
}

// The pack the fixture's tree holds: a sensitive variable, the base
// Workspace and, for huawei, the map of cloud values.
const (
	variablesFix = "variable \"admin_seed\" {\n  type      = string\n  sensitive = true\n}\n\nvariable \"regions\" {\n  type = list(string)\n}\n"
	baseFix      = "apiVersion: opentofu.m.upbound.io/v1beta1\nkind: Workspace\nmetadata:\n  name: sovereign-base\n  namespace: catalyst-infra\nspec:\n  managementPolicies: [\"Observe\"]\n  forProvider:\n    module: git::${GITOPS_REPO_URL}//infra/providers/huawei?ref=${GITOPS_REVISION}\n"
	valuesFix    = "values:\n  - input: huawei_access_key\n    readers: [cluster-autoscaler/cloud-credential]\n  - input: huawei_secret_key\n    readers: [machine-ops/cloud-credential]\n"
	kustomFix    = "apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources:\n  - namespace.yaml\n"
)

var repoFix = gitwrite.Repo{Owner: "openova", Name: "sovereign-regions"}

// world is one Sovereign as a run sees it: its ConfigMaps, its OpenBao, its
// bucket and the two programs, each a fake. failAt names the one point that
// fails, once.
type world struct {
	t        *testing.T
	cfg      config
	cms      map[string]map[string]string
	kv       map[string]map[string]interface{}
	versions map[string]int // the version of each path of kv
	bucket   []byte
	pushes   [][]byte
	tofuArgs [][]string
	rotates  [][]byte
	probes   [][]byte
	refuse   map[string]bool // access keys the cloud refuses
	silent   string          // the provider whose cloud does not answer a probe
	envs     [][]string
	failAt   string
	pushed   bool
	planExit int                // what tofu plan exits
	planShow string             // what tofu show -json prints
	identity string             // what provider-identity rotate answers
	planVars []byte             // the variables of the last tofu plan
	planDir  string             // the folder of the last tofu plan
	plans    map[string]planned // the last tofu plan on each state, by its key
	shows    map[string]string  // what tofu plan finds on a state other than the base's, by its key
	logins   int
	repo     *fake.Writer
	peer     memStore
	secrets  map[string]map[string]string // namespace/name: the data of a Secret
	base     string                       // the pack's workspaces/base.yaml; "" leaves it out
	gitFiles []string                     // the credential files the fetches of the pack's tree used
	noBin    bool                         // provider-identity is not on PATH
	looked   []string                     // the binaries a run looked for on PATH
	units    []string                     // the bootstrap units of the pack's pack.yaml; nil: the pack has no pack.yaml
	buckets  map[string][]byte            // the states of the bucket at a key other than the base's
	unitPush map[string]int               // the pushes to each key other than the base's
	up       map[string]*upRegion         // the regions' APIs of the bring-up stages of a rotation
	upLog    []string                     // their writes and the cloud calls, in order
	upFrozen string                       // the region whose releases do not render
	packs    map[string]map[string]string // other providers' pack folders of the fetched tree: provider, then file, then body
}

// packFile is a file of the repository's pack of the provider.
func packFile(t *testing.T, provider, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(repoRoot, "infra", "providers", provider, name)) // #nosec G304 -- a file of the repository
	must(t, err)
	return string(b)
}

// planned is one tofu plan: its folder, its variables and how often it ran.
type planned struct {
	dir  string
	vars []byte
	n    int
}

// The state of the bootstrap unit provisioner-access the parent ran, and the
// variables it ran it with: the bootstrap key, the sensitive variables of the
// unit, and the provisioner's range the hand-over empties.
const unitFix = "provisioner-access"

var unitLineageFix = "5d1c2f00-unit-lineage"

func unitTfvars() []byte {
	b, _ := json.Marshal(map[string]interface{}{"huawei_access_key": bootKey["access_key"], "huawei_secret_key": bootKey["secret_key"],
		"huawei_project_id": bootKey["project_id"], "regions": []map[string]interface{}{{"code": selfFix, "role": "primary"}},
		"security_group_ids_json": `{"` + selfFix + `":"sg-fixture"}`, "admin_cidrs": []string{}, "provisioner_cidrs": []string{"192.0.2.10/32"}})
	return b
}

// addCustody adds files to the custody bundle, or removes a file given nil.
func (w *world) addCustody(files map[string][]byte) {
	var enc map[string]string
	must(w.t, json.Unmarshal([]byte(w.kv[custodyPath]["files"].(string)), &enc))
	for k, v := range files {
		if v == nil {
			delete(enc, k)
			continue
		}
		enc[k] = base64.StdEncoding.EncodeToString(v)
	}
	b, _ := json.Marshal(enc)
	w.kv[custodyPath]["files"] = string(b)
}

// withUnit makes the pack list the bootstrap unit provisioner-access and the
// custody bundle hold its state and variables, as the parent stores them.
func (w *world) withUnit() {
	w.units = []string{unitFix}
	w.addCustody(map[string][]byte{"tofu-state/" + unitFix + "/terraform.tfstate": stateDoc(unitLineageFix, 4, 2),
		"tofu-state/" + unitFix + "/tofu.auto.tfvars.json": unitTfvars()})
}

var backendKey = regexp.MustCompile(`(?m)^\s*key\s*=\s*"([^"]+)"`)

// keyOf is the key of the state the back end in dir names.
func (w *world) keyOf(dir string) string {
	b, _ := os.ReadFile(filepath.Join(dir, backendFile)) // #nosec G304 -- the back end the run wrote
	m := backendKey.FindSubmatch(b)
	if m == nil {
		w.t.Errorf("the back end in %s names no key", dir)
		return stateKey
	}
	return string(m[1])
}

// at is the state of the bucket at key.
func (w *world) at(key string) []byte {
	if key == stateKey {
		return w.bucket
	}
	return w.buckets[key]
}

// readFails is a Git writer whose reads fail, as a Gitea that answers 500.
type readFails struct{ gitwrite.Writer }

func (readFails) Read(context.Context, gitwrite.Scope, gitwrite.Repo, string) ([]byte, string, error) {
	return nil, "", errors.New("GET contents: HTTP 500 internal error")
}

func newWorld(t *testing.T, provider, mode string) *world {
	t.Helper()
	dir := t.TempDir()
	w := &world{t: t, kv: map[string]map[string]interface{}{}, planShow: `{"errored":false,"resource_changes":[]}`, base: baseFix}
	folder := func(name string, files map[string]string) string {
		p := filepath.Join(dir, name)
		must(t, os.MkdirAll(p, 0o700))
		for k, v := range files {
			must(t, os.WriteFile(filepath.Join(p, k), []byte(v+"\n"), 0o600))
		}
		return p
	}
	w.cfg = config{statusNS: "catalyst", statusName: "self-sovereign-cutover-status", workdir: folder("work", nil),
		baoAddr: "http://openbao.openbao.svc.cluster.local:8200", bootstrapCreds: folder("boot", bootKey),
		bucketCreds: folder("bucket", bucketKey), anyDisk: true, repo: "openova/sovereign-regions",
		gitURL: "http://gitea-http.gitea.svc.cluster.local:3000"}
	w.registryLogin(filepath.Join(dir, "registry-login.json"), pullFix)
	w.cms = map[string]map[string]string{
		"catalyst/self-sovereign-cutover-status": {"step.03-harbor-prewarm": "done"},
		"flux-system/sovereign-variables": {"PROVIDER": provider, "SOVEREIGN_DEPLOYMENT_ID": deployment, "SOVEREIGN_FQDN": "t42.omani.works",
			"CLOUD_CREDENTIAL_MODE": mode, "OBJECT_STORAGE_BUCKET": "t42-state", "OBJECT_STORAGE_ENDPOINT": "https://obs.example.test",
			"OBJECT_STORAGE_REGION": "me-east-215", "SOVEREIGN_REGION_CANONICAL_LABEL": selfFix,
			"SOVEREIGN_REGIONS_JSON": regionsFix(provider, provider)},
		"flux-system/sovereign-release":       {"GITOPS_REVISION": "v1.4.0"},
		"catalyst-infra/infrastructure-facts": {"facts.auto.tfvars.json": `{"vpc_id":"vpc-fixture"}`},
	}
	w.repo, w.peer = fake.New(), memStore{}
	t.Cleanup(w.repo.Close)
	w.repo.Put(repoFix, rootFix+"kustomization.yaml", []byte(kustomFix))
	files, _ := json.Marshal(map[string]string{"terraform.tfstate": base64.StdEncoding.EncodeToString(stateDoc(lineageFix, 9, 3)),
		"tofu.auto.tfvars.json": base64.StdEncoding.EncodeToString(custodyTfvars())})
	w.kv[custodyPath] = map[string]interface{}{"deploymentId": deployment, "sovereignFqdn": "t42.omani.works", "files": string(files)}
	if provider != "huawei" { // no other pack declares the settings of a call, or a variable with that name
		var vars map[string]interface{}
		must(t, json.Unmarshal(custodyTfvars(), &vars))
		delete(vars, settingAPIDomain)
		delete(vars, settingInsecureTLS)
		for field := range bootKey {
			vars[field] = vars["huawei_"+field]
			delete(vars, "huawei_"+field)
		}
		b, _ := json.Marshal(vars)
		w.addCustody(map[string][]byte{varsName: b})
	}
	own, _ := json.Marshal(map[string]interface{}{"identity": "sovereign-" + deployment, "keyId": "key-1", "credentials": ownKeyFix})
	w.identity = string(own)
	return w
}

// hit tells whether the point fails now; it fails once.
func (w *world) hit(point string) bool {
	if w.failAt == point {
		w.failAt = ""
		return true
	}
	return false
}

// setOwnKey writes the own key as the owner does in mode supplied.
func (w *world) setOwnKey(creds map[string]string) {
	must(w.t, w.put(context.Background(), w.ownPath(), map[string]interface{}{"credentials": creds}))
}

func (w *world) ownPath() string {
	return "catalyst/cloud/" + w.cms["flux-system/sovereign-variables"]["PROVIDER"] + "/sovereign"
}

func (w *world) status() map[string]string { return w.cms["catalyst/self-sovereign-cutover-status"] }

// run runs ownership-pivot once in the world with its fakes.
func (w *world) run() ([]string, error) {
	w.t.Helper()
	return w.runWith(deps{cluster: w, tofu: tofuFake{w}, identity: identityFake{w},
		login: func(context.Context) (store, string, error) {
			w.logins++
			if w.hit("login") {
				return nil, "", errors.New("OpenBao POST auth/kubernetes/login: HTTP 403 permission denied")
			}
			return w, baoTokenFix, nil
		}, git: w.git, peer: w.peerLogin, bringUp: w.upRegions(&w.upLog)})
}

// regionsFix is SOVEREIGN_REGIONS_JSON of the two regions, the own region of
// provider self and the peer region of provider peer, as the packs write it.
func regionsFix(self, peer string) string {
	return `[{"cloudRegion":"` + selfFix + `","provider":"` + self + `"},{"cloudRegion":"` + peerID + `","provider":"` + peer + `"}]`
}

// lookPath is PATH of the world's image: provider-identity is on it unless
// noBin.
func (w *world) lookPath(file string) (string, error) {
	w.looked = append(w.looked, file)
	if w.noBin {
		return "", &exec.Error{Name: file, Err: exec.ErrNotFound}
	}
	return "/usr/local/bin/" + file, nil
}

// git is the Gitea of the world: its repository, or a refused token.
func (w *world) git(context.Context, string) (gitwrite.Writer, string, error) {
	if w.hit("git") {
		return nil, giteaFix, errors.New("read the Gitea token: HTTP 403 forbidden")
	}
	return w.repo, giteaFix, nil
}

// peerLogin is the login to the OpenBao of the peer region.
func (w *world) peerLogin(_ context.Context, _ store, self, id string) (store, string, error) {
	if self != selfFix || id != peerID {
		w.t.Errorf("peer login of %s from %s", id, self)
	}
	if w.hit("peer") {
		return nil, peerFix, errors.New("OpenBao POST auth/jwt-peer-" + self + "/login: HTTP 403 permission denied")
	}
	return w.peer, peerFix, nil
}

// runWith runs ownership-pivot once with d and fails the test when a secret
// of the fixture is in what the run gives out: the result line the binary
// prints and writes to its termination log, the arguments and environment of
// each program it starts, and the status ConfigMap.
func (w *world) runWith(d deps) ([]string, error) {
	w.t.Helper()
	w.pushed = false
	d.now = func() time.Time { return time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC) }
	d.identityBin, d.lookPath = "provider-identity", w.lookPath
	ev, err := run(context.Background(), w.cfg, d)
	var line bytes.Buffer
	termLog := filepath.Join(w.t.TempDir(), "termination-log")
	ops.Finish(&line, termLog, "ownership-pivot", ev, err)
	logged, _ := os.ReadFile(termLog) // #nosec G304 -- the termination log of the test
	out := line.String() + string(logged)
	for _, a := range append(append([][]string{}, w.tofuArgs...), w.envs...) {
		out += "\n" + strings.Join(a, " ")
	}
	st, _ := json.Marshal(w.status())
	w.noSecret(out+"\n"+string(st), "the result line, the arguments, the environment and the status of a run")
	return ev, err
}

// noSecret fails the test when text holds a secret of the fixture.
func (w *world) noSecret(text, what string) {
	w.t.Helper()
	for form, s := range secretForms() {
		if strings.Contains(text, form) {
			w.t.Fatalf("%s holds the secret %q:\n%s", what, s, text)
		}
	}
}

// secretForms are the ways to write each secret of the fixture, and the secret.
var secretForms = sync.OnceValue(func() map[string]string {
	out := map[string]string{}
	for _, s := range fixtureSecrets() {
		esc, _ := json.Marshal(s)
		for _, form := range []string{s, base64.StdEncoding.EncodeToString([]byte(s)), string(esc[1 : len(esc)-1]), url.QueryEscape(s), url.PathEscape(s)} {
			out[form] = s
		}
	}
	return out
})

func fixtureSecrets() []string {
	out := []string{baoTokenFix, dynadotFix, seedFix, giteaFix, peerFix, pullFix.password}
	for _, m := range []map[string]string{bootKey, ownKeyFix, bucketKey, awsKeyFix, awsOwnFix} {
		for k, v := range m {
			if k != "project_id" {
				out = append(out, v)
			}
		}
	}
	return out
}

// The cluster.

func (w *world) configMap(_ context.Context, ns, name string) (map[string]string, error) {
	m, ok := w.cms[ns+"/"+name]
	if !ok {
		return nil, nil
	}
	out := map[string]string{}
	for k, v := range m {
		out[k] = v
	}
	return out, nil
}

func (w *world) patchConfigMap(_ context.Context, ns, name string, data map[string]string) error {
	for k, v := range data {
		if strings.HasPrefix(k, "pivot.") && v == "done" && w.hit("patch:"+strings.TrimPrefix(k, "pivot.")) {
			return errors.New("PATCH: HTTP 409 the object has been modified")
		}
	}
	m := w.cms[ns+"/"+name]
	for k, v := range data {
		if v == "" {
			delete(m, k)
		} else {
			m[k] = v
		}
	}
	return nil
}

// secret is one value of a Secret, as apiServer.secret gives it: trimmed, and
// an error when the Secret or the value is absent or empty.
func (w *world) secret(_ context.Context, ns, name, key string) (string, error) {
	s, ok := w.secrets[ns+"/"+name]
	if !ok {
		return "", fmt.Errorf("GET /api/v1/namespaces/%s/secrets/%s: HTTP 404 not found", ns, name)
	}
	v := strings.TrimSpace(s[key])
	if v == "" {
		return "", fmt.Errorf("the Secret %s/%s has no value %s", ns, name, key)
	}
	return v, nil
}

// OpenBao's KV.

func (w *world) get(_ context.Context, path string) (map[string]interface{}, error) {
	return w.kv[path], nil
}

func (w *world) put(_ context.Context, path string, data map[string]interface{}) error {
	if w.hit("put-own-key") {
		return errors.New("OpenBao POST secret/data/" + path + ": HTTP 503 sealed")
	}
	// What OpenBao gives back is what it read as JSON.
	var v map[string]interface{}
	b, _ := json.Marshal(data)
	err := json.Unmarshal(b, &v)
	w.kv[path] = v
	if w.versions == nil {
		w.versions = map[string]int{}
	}
	w.versions[path]++
	return err
}

// The versions of OpenBao's KV, counted per path.

func (w *world) getVersion(ctx context.Context, path string) (map[string]interface{}, int, error) {
	rec, err := w.get(ctx, path)
	return rec, w.versions[path], err
}

func (w *world) putVersion(ctx context.Context, path string, data map[string]interface{}, version int) error {
	if w.versions[path] != version {
		return errVersion
	}
	return w.put(ctx, path, data)
}

func (w *world) remove(_ context.Context, path string) error {
	delete(w.kv, path)
	delete(w.versions, path)
	return nil
}

// list gives the names below path as the metadata of the store does.
func (w *world) list(_ context.Context, path string) ([]string, error) {
	names := map[string]bool{}
	for p := range w.kv {
		if rest, below := strings.CutPrefix(p, path+"/"); below {
			name, _, folder := strings.Cut(rest, "/")
			if folder {
				name += "/"
			}
			names[name] = true
		}
	}
	return slices.Sorted(maps.Keys(names)), nil
}

// tofuFake is OpenTofu over the world's bucket, which holds the state in
// clear: the encryption is OpenTofu's, proven with the real binary in
// real_test.go. It fails the test on any verb that would change the cloud.
type tofuFake struct{ w *world }

func (f tofuFake) run(_ context.Context, dir string, env []string, _ []byte, args ...string) ([]byte, []byte, int, error) {
	w := f.w
	w.tofuArgs = append(w.tofuArgs, args)
	w.envs = append(w.envs, env)
	leak := []byte("Error: the call failed with " + bucketKey["secret-key"] + " and " + baoTokenFix)
	// A plan sees the variables: its failures also print the own key and the
	// DNS key, where the variables hold it.
	planLeak := []byte(string(leak) + ", " + ownKeyFix["secret_key"])
	if given, _ := os.ReadFile(filepath.Join(dir, "ownership-pivot.auto.tfvars.json")); bytes.Contains(given, []byte(dynadotFix)) { // #nosec G304 -- the variables the run wrote
		planLeak = append(planLeak, " and "+dynadotFix...)
	}
	switch {
	case args[0] == "init" && strings.HasPrefix(args[len(args)-1], "-from-module="):
		// The pack's repository is private: git fetches it only with the
		// login its credential helper reads from the file env names.
		src := strings.TrimPrefix(args[len(args)-1], "-from-module=git::")
		if i := strings.Index(src, "?ref="); i >= 0 {
			src = src[:i]
		}
		file, ok := w.loginFile(env, src)
		if !ok {
			return nil, []byte("fatal: Authentication failed for '" + src + "'"), 1, nil
		}
		w.gitFiles = append(w.gitFiles, file)
		if w.hit("init-module") {
			// git may print the address it fetched with the login it used.
			login, _ := os.ReadFile(file) // #nosec G304 -- the credential file the run wrote
			return nil, append(append(leak, " fetching "...), bytes.TrimSpace(login)...), 1, nil
		}
		provider := w.cms["flux-system/sovereign-variables"]["PROVIDER"]
		pack := filepath.Join(dir, "infra", "providers", provider)
		must(w.t, os.MkdirAll(filepath.Join(pack, "workspaces"), 0o700))
		// The pack's own main.tf and profile.yaml: a run in Secret mode reads
		// the keys of the bootstrap cloud key from them. The pack's own
		// variables say which of them carry the cloud's key.
		files := map[string]string{"variables.tf": variablesFix, "pack-variables.tf": packFile(w.t, provider, "variables.tf")}
		for _, name := range []string{"main.tf", "profile.yaml"} {
			if w.packs[provider][name] != "" {
				continue // written below
			}
			b, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "..", "infra", "providers", provider, name)) // #nosec G304 -- a file of the repository
			must(w.t, err)
			files[name] = string(b)
		}
		// The pack's own list of bring-up readers, which a run records.
		if b, err := os.ReadFile(filepath.Clean(filepath.Join("..", "..", "..", "..", "..", "infra", "providers", provider, "workspaces", "bring-up-readers.yaml"))); err == nil {
			files["workspaces/bring-up-readers.yaml"] = string(b)
		}
		if w.base != "" {
			files["workspaces/base.yaml"] = w.base
		}
		if provider == "huawei" {
			files["workspaces/cloud-values.yaml"] = valuesFix
		}
		if w.units != nil {
			// The pack's pack.yaml, and each unit's folder as the repository holds it.
			files["pack.yaml"] = "apiVersion: catalyst.openova.io/v1alpha1\nkind: ProviderPack\nspec:\n  bootstrapUnits: [" + strings.Join(w.units, ", ") + "]\n"
			for _, u := range w.units {
				must(w.t, os.MkdirAll(filepath.Join(pack, "day2", u), 0o700))
				tfs, _ := filepath.Glob(filepath.Join("..", "..", "..", "..", "..", "infra", "providers", provider, "day2", u, "*.tf"))
				for _, tf := range tfs {
					b, err := os.ReadFile(tf) // #nosec G304 -- a file of the repository
					must(w.t, err)
					files[filepath.Join("day2", u, filepath.Base(tf))] = string(b)
				}
			}
		}
		for name, body := range files {
			must(w.t, os.WriteFile(filepath.Join(pack, name), []byte(body), 0o600))
		}
		// The tree holds every provider's pack, not only the primary's.
		for prov, fs := range w.packs {
			for name, body := range fs {
				p := filepath.Join(dir, "infra", "providers", prov, name)
				must(w.t, os.MkdirAll(filepath.Dir(p), 0o700))
				must(w.t, os.WriteFile(p, []byte(body), 0o600))
			}
		}
		return nil, nil, 0, nil
	case args[0] == "init":
		for _, n := range []string{backendFile, encryptionFile} {
			if _, err := os.Stat(filepath.Join(dir, n)); err != nil {
				w.t.Errorf("tofu init in %s without %s", dir, n)
			}
		}
		return nil, nil, 0, nil
	case len(args) > 1 && args[0] == "state" && args[1] == "pull":
		key := w.keyOf(dir)
		if key != stateKey {
			if w.hit("pull:" + key) {
				return nil, leak, 1, nil
			}
			return pulled(w.buckets[key]), nil, 0, nil
		}
		if w.hit("pull") || (w.pushed && w.hit("pull-after-push")) {
			return nil, leak, 1, nil
		}
		return pulled(w.bucket), nil, 0, nil
	case len(args) > 1 && args[0] == "state" && args[1] == "push":
		return f.push(w.keyOf(dir), args)
	case args[0] == "plan":
		w.planDir = dir
		w.planVars, _ = os.ReadFile(filepath.Join(dir, "ownership-pivot.auto.tfvars.json")) // #nosec G304 -- the variables the run wrote
		if w.plans == nil {
			w.plans = map[string]planned{}
		}
		key := w.keyOf(dir)
		w.plans[key] = planned{dir, w.planVars, w.plans[key].n + 1}
		if key != stateKey {
			if w.hit("plan:" + key) {
				return nil, append(planLeak, " "+awsKeyFix["aws_secret_key"]...), 1, nil
			}
			if w.shows[key] != "" {
				return nil, nil, 2, nil
			}
			return nil, nil, 0, nil
		}
		if w.hit("plan") {
			return nil, planLeak, 1, nil
		}
		return nil, nil, w.planExit, nil
	case args[0] == "show":
		if w.hit("show") {
			return nil, planLeak, 1, nil
		}
		if s := w.shows[w.keyOf(dir)]; s != "" {
			return []byte(s), nil, 0, nil
		}
		return []byte(w.planShow), nil, 0, nil
	}
	w.t.Errorf("tofu %v must never run", args)
	return nil, nil, 1, nil
}

// loginFile is the file of git's credential helper env names, when it holds
// the Gitea's login for the host of src, as git's store helper matches it:
// the same scheme and host, the Gitea token as the password.
func (w *world) loginFile(env []string, src string) (string, bool) {
	want, err := url.Parse(src)
	if err != nil || want.Host == "" {
		return "", false
	}
	var count, key, file string
	for _, e := range env {
		switch {
		case strings.HasPrefix(e, "GIT_CONFIG_COUNT="):
			count = strings.TrimPrefix(e, "GIT_CONFIG_COUNT=")
		case strings.HasPrefix(e, "GIT_CONFIG_KEY_0="):
			key = strings.TrimPrefix(e, "GIT_CONFIG_KEY_0=")
		case strings.HasPrefix(e, "GIT_CONFIG_VALUE_0=store --file="):
			file = strings.TrimPrefix(e, "GIT_CONFIG_VALUE_0=store --file=")
		}
	}
	if count != "1" || key != "credential.helper" || file == "" {
		return "", false
	}
	b, err := os.ReadFile(file) // #nosec G304 -- the credential file the run wrote
	if err != nil {
		return "", false
	}
	for _, line := range strings.Split(string(b), "\n") {
		u, err := url.Parse(line)
		if err != nil || u.User == nil {
			continue
		}
		if pw, _ := u.User.Password(); u.Scheme == want.Scheme && u.Host == want.Host && pw == giteaFix {
			return file, true
		}
	}
	return "", false
}

// push takes the state as OpenTofu does: another lineage only with -force,
// never a lower serial of the same lineage.
// pulled is what OpenTofu prints for the object b of an s3 back end: without
// an object a document with no lineage, serial 0 and no resource.
func pulled(b []byte) []byte {
	if b == nil {
		return stateDoc("", 0, 0)
	}
	return b
}

func (f tofuFake) push(key string, args []string) ([]byte, []byte, int, error) {
	w := f.w
	b, err := os.ReadFile(args[len(args)-1])
	must(w.t, err)
	local, _ := parseState(b)
	first := len(local.Resources) == 0 // the state before the bootstrap state, no push of it
	point := "push"
	if first {
		point = "push-first"
	}
	if key != stateKey {
		point += ":" + key
	}
	if w.hit(point) {
		return nil, []byte("Error: the bucket did not answer"), 1, nil
	}
	remote, _ := parseState(w.at(key))
	if remote == nil { // OpenTofu gives a first object a lineage of its own, with or without -force
		b = stateDoc("made-by-opentofu", 1, len(local.Resources))
	}
	force := strings.Contains(strings.Join(args, " "), "-force")
	if remote != nil && !force && (remote.Lineage != local.Lineage || remote.Serial > local.Serial) {
		return nil, []byte("Error: Failed to write state: cannot overwrite existing state with serial or lineage"), 1, nil
	}
	if w.hit(point + "-lost") {
		return nil, nil, 0, nil
	}
	if key != stateKey {
		if w.buckets == nil {
			w.buckets, w.unitPush = map[string][]byte{}, map[string]int{}
		}
		w.buckets[key] = b
		if !first {
			w.unitPush[key]++
		}
	} else {
		w.bucket = b
		if !first {
			w.pushed, w.pushes = true, append(w.pushes, b)
		}
	}
	if w.hit(point + "-written") {
		return nil, []byte("signal: terminated"), 1, nil
	}
	return nil, nil, 0, nil
}

// identityFake is provider-identity: rotate answers w.identity, and probe
// accepts every key but the one a test has the cloud refuse.
type identityFake struct{ w *world }

func (f identityFake) probe(stdin []byte, args []string) ([]byte, []byte, int, error) {
	w := f.w
	first, field := "probe --provider "+w.cms["flux-system/sovereign-variables"]["PROVIDER"], "access_key"
	call := strings.Join(args, " ")
	if call == "probe --provider aws" {
		field = "aws_access_key"
	}
	if call != first && (call != "probe --provider aws" || w.packs["aws"] == nil) {
		w.t.Errorf("provider-identity %v: the arguments are the verb and --provider <pack>, nothing else", args)
	}
	w.probes = append(w.probes, stdin)
	creds := onlyKey(w.t, args[2], stdin)
	if creds[field] == "" {
		w.t.Errorf("provider-identity %v: the key is not one of that cloud", args)
	}
	switch {
	case w.refuse[creds[field]]:
		return []byte(`{"accepted":false}`), []byte("status 401: the key does not exist"), 3, nil
	case w.silent == args[2]:
		return nil, []byte("no answer"), 1, nil
	case w.hit("probe-refused"):
		return []byte(`{"accepted":false}`), nil, 3, nil
	case w.hit("probe-unsupported"):
		return nil, nil, 4, nil
	case w.hit("probe-silent"):
		return []byte(`{}`), nil, 0, nil
	case w.hit("probe-down"):
		return nil, []byte("no answer for " + ownKeyFix["secret_key"]), 1, nil
	}
	return []byte(`{"accepted":true}`), nil, 0, nil
}

func (f identityFake) run(_ context.Context, _ string, env []string, stdin []byte, args ...string) ([]byte, []byte, int, error) {
	w := f.w
	w.envs = append(w.envs, env)
	if len(args) > 0 && args[0] == "probe" {
		return f.probe(stdin, args)
	}
	if strings.Join(args, " ") != "rotate --provider "+w.cms["flux-system/sovereign-variables"]["PROVIDER"] {
		w.t.Errorf("provider-identity %v: the arguments are the verb and --provider <pack>, nothing else", args)
	}
	w.rotates = append(w.rotates, stdin)
	if w.hit("rotate") {
		return nil, []byte("rotate failed for " + bootKey["secret_key"]), 1, nil
	}
	if w.hit("rotate-unsupported") {
		return nil, nil, 4, nil
	}
	return []byte(w.identity), nil, 0, nil
}
