package pivot

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/bringup"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/cloudvalues"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite/fake"
)

const inputsFile = "sovereign-base-inputs.yaml"

// The parent's values in the inputs of an earlier release.
const (
	parentHostFix  = "registry.parent.example"
	parentRobotFix = "parent-robot-fixture-0010"
)

// handedOver makes w a Sovereign that an earlier release handed over and an
// upgrade reached: every sub-step is done, the region consumes its own
// registry, and the committed base inputs, applied, are plain. A comment must
// outlive the correction. It returns the file.
func handedOver(w *world, plain string) []byte {
	w.t.Helper()
	w.cms["flux-system/sovereign-variables"][consumeKey] = "local"
	doc, err := configMapDoc(inputsName, inputsKey, plain, "01JZZZZZZZZZZZZZZZZZZZZZZZ")
	must(w.t, err)
	doc = append([]byte("# the owner's own line, origin\n"), doc...)
	w.repo.Put(repoFix, rootFix+inputsFile, doc)
	w.applyInputs()
	return doc
}

// applyInputs is Flux: the ConfigMap is what the repository says.
func (w *world) applyInputs() {
	w.t.Helper()
	var cm struct{ Data map[string]string }
	must(w.t, yaml.Unmarshal(w.gitFile(inputsFile), &cm))
	w.cms[baseNamespace+"/"+inputsName] = cm.Data
}

// syncSecret is the store's sync: the Secret is what the store says.
func (w *world) syncSecret() {
	s, _ := w.kv[baseSecretPath][cloudvalues.Key].(string)
	w.secrets[baseNamespace+"/"+baseSecretName] = map[string]string{baseSecretKey: s}
}

// oldInputs are the plain inputs an earlier release committed.
func oldInputs(consume string) string {
	return jsonOf(map[string]interface{}{"region": "cloud-region-1", "cloud_api_domain": "cloud.example.test", "cloud_api_insecure_tls": "true",
		"node_count": 12345678901234567, "note": `it's "origin"`, "regions": []map[string]string{{"code": selfFix, "cloud_region": "cloud-region-1"}},
		"catalyst_api_url": "https://console.parent.example/sovereign",
		"variables": map[string]string{consumeKey: consume, localRegistryKey: "registry.example.test", "REGISTRY_HOST": parentHostFix,
			originHostKey: parentHostFix, "OTHER": "origin"}})
}

// oldSecrets puts the secret inputs of an earlier release, beside the cloud
// key, into the store and the cluster.
func oldSecrets(w *world) {
	w.t.Helper()
	s, _ := w.kv[baseSecretPath][cloudvalues.Key].(string)
	doc, err := object(s)
	must(w.t, err)
	doc["harbor_robot_token"], doc["kubeconfig_bearer_token"] = quote(parentRobotFix), quote("parent-bearer-fixture")
	b, err := json.Marshal(doc)
	must(w.t, err)
	w.kv[baseSecretPath] = map[string]interface{}{cloudvalues.Key: string(b)}
	w.syncSecret()
}

// upgraded is one run of the CronJob cloud-key-replacement, whose image the
// upgrade moved.
func upgraded(w *world) ([]string, error) { return upgradedWith(w, &leaseFake{t: w.t}) }

func upgradedWith(w *world, lf *leaseFake) ([]string, error) {
	d := deps{cluster: w, tofu: tofuFake{w}, git: w.git, peer: w.peerLogin, leases: lf,
		login: func(context.Context) (store, string, error) { return w, baoTokenFix, nil }, bringUp: w.upRegions(&w.upLog),
		identityBin: "provider-identity", lookPath: w.lookPath, now: func() time.Time { return ckStart }}
	return rotate(context.Background(), w.cfg, d, rotateOpts{first: true, requestID: "cloud-key-replacement-1", pod: "pod-1"})
}

// settle runs the CronJob, with Flux and the store's sync behind each run,
// until a run changes nothing, and returns how many changed something.
func settle(t *testing.T, w *world) int {
	t.Helper()
	for n := 0; n < 8; n++ {
		ev, err := upgraded(w)
		must(t, err)
		if len(ev) == 1 {
			return n
		}
		w.applyInputs()
		w.syncSecret()
	}
	t.Fatal("the correction never ends")
	return 0
}

// wantOwnInputs: what a new machine is rendered from is the Sovereign's own.
func wantOwnInputs(t *testing.T, w *world, l pullLogin) {
	t.Helper()
	plain, secret := w.cms[baseNamespace+"/"+inputsName][inputsKey], w.secrets[baseNamespace+"/"+baseSecretName][baseSecretKey]
	for _, parent := range []string{"parent.example", parentRobotFix, "parent-bearer-fixture"} {
		if strings.Contains(plain+secret, parent) {
			t.Errorf("the inputs still hold %s of the parent", parent)
		}
	}
	p, err := object(plain)
	must(t, err)
	s, err := object(secret)
	must(t, err)
	if pullUser(p) != l.user || text(s["harbor_robot_token"]) != l.password || text(s["ghcr_pull_token"]) != l.password {
		t.Errorf("the inputs do not hold the own login: user %q", pullUser(p))
	}
	if strings.Contains(plain, l.password) {
		t.Error("the plain inputs hold the password")
	}
}

// TestUpgradeMakesTheInputsTheSovereignsOwn (SOV-696, SOV-697): a Sovereign
// that an earlier release handed over gets, from the runs after its upgrade,
// inputs without the parent and with its own login, in an order that never
// offers the own password to the parent and names the user last. Then nothing
// is written any more.
func TestUpgradeMakesTheInputsTheSovereignsOwn(t *testing.T) {
	t.Parallel()
	w, _, _ := newRotWorld(t, "minted")
	handedOver(w, oldInputs("origin"))
	oldSecrets(w)

	ev, err := upgraded(w)
	must(t, err)
	got := string(w.gitFile(inputsFile))
	for _, keep := range []string{"# the owner's own line, origin\n", "12345678901234567", `it''s \"origin\"`, `"OTHER":"origin"`} {
		if !strings.Contains(got, keep) {
			t.Errorf("the committed inputs lost %s:\n%s", keep, got)
		}
	}
	if strings.Contains(got, "parent.example") || strings.Contains(got, pullUserKey) || len(ev) != 2 {
		t.Errorf("after the first run: %q\n%s", ev, got)
	}
	if s, _ := w.kv[baseSecretPath][cloudvalues.Key].(string); strings.Contains(s, pullFix.password) {
		t.Error("the own password is in the inputs before the cluster's inputs lost the parent")
	}
	// Not applied yet: nothing more to do.
	if ev, err = upgraded(w); err != nil || len(ev) != 1 {
		t.Errorf("before Flux applied it: %q, %v", ev, err)
	}
	w.applyInputs()
	if ev, err = upgraded(w); err != nil || len(ev) != 2 || strings.Contains(strings.Join(ev, " "), pullFix.password) {
		t.Errorf("the second step: %q, %v", ev, err)
	}
	// In the store, not in the cluster: the user is not named yet.
	if ev, err = upgraded(w); err != nil || len(ev) != 1 || strings.Contains(string(w.gitFile(inputsFile)), pullUserKey) {
		t.Errorf("before the store's sync: %q, %v", ev, err)
	}
	w.syncSecret()
	if n := settle(t, w); n != 2 {
		t.Errorf("%d more changes, want the user and the regions' Secrets", n)
	}
	wantOwnInputs(t, w, pullFix)
	wantLoginInRegions(t, w, pullFix)
	if n := len(w.repo.Commits()); n != 2 {
		t.Errorf("%d commits, want 2", n)
	}
}

// TestInputsFollowARotatedLogin: the registry made its account anew. The user
// name goes first, so that no region and no node is made with a login the
// registry refuses, and comes back beside the new password.
func TestInputsFollowARotatedLogin(t *testing.T) {
	t.Parallel()
	w, _, _ := newRotWorld(t, "minted")
	handedOver(w, oldInputs("origin"))
	oldSecrets(w)
	settle(t, w)
	next := pullLogin{pullFix.user, "own-pull-fixture-0010"}
	w.registryLogin(w.cfg.registryLogin, next)
	_, err := upgraded(w)
	must(t, err)
	if s, _ := w.kv[baseSecretPath][cloudvalues.Key].(string); strings.Contains(string(w.gitFile(inputsFile)), pullUserKey) || strings.Contains(s, next.password) {
		t.Error("the first run did not take the user out of Git before it wrote the new password")
	}
	w.applyInputs()
	settle(t, w)
	wantOwnInputs(t, w, next)
	wantLoginInRegions(t, w, next)
}

// TestInputsFollowTheK3sVersion: a machine made after an upgrade installs the
// k3s the region is set to.
func TestInputsFollowTheK3sVersion(t *testing.T) {
	t.Parallel()
	w, _, _ := newRotWorld(t, "minted")
	handedOver(w, oldInputs("origin"))
	oldSecrets(w)
	settle(t, w)
	for _, v := range []string{"v1.35.10+k3s1", "v1.35.11+k3s1"} {
		w.cms["flux-system/sovereign-variables"][k3sVersionKey] = v
		if n := settle(t, w); n != 1 {
			t.Errorf("%s: %d changes, want one", v, n)
		}
		doc, err := object(w.cms[baseNamespace+"/"+inputsName][inputsKey])
		must(t, err)
		if text(doc[k3sVersionInput]) != v {
			t.Errorf("a new machine installs %s, want %s", doc[k3sVersionInput], v)
		}
		wantOwnInputs(t, w, pullFix)
	}
}

// wantLoginInRegions: the bootstrap Secret of every region holds l, the login
// of the base inputs, beside what it held, under the label that renders its
// readers again.
func wantLoginInRegions(t *testing.T, w *world, l pullLogin) {
	t.Helper()
	if len(w.up) < 2 {
		t.Fatalf("%d regions", len(w.up))
	}
	for name, u := range w.up {
		d := u.data[bringUpSecret]
		if d["registry-login"] != base64.StdEncoding.EncodeToString([]byte(l.user+":"+l.password)) || d["huawei-region"] != "r" || u.labels[bringup.WatchLabel] != bringup.WatchValue {
			t.Errorf("region %s: the bootstrap Secret has the keys %v, or not the login of the base inputs", name, slices.Sorted(maps.Keys(d)))
		}
	}
}

// TestARegionWithoutABootstrapSecretStopsNoOther: nothing there reads the login.
func TestARegionWithoutABootstrapSecretStopsNoOther(t *testing.T) {
	t.Parallel()
	w, _, _ := newRotWorld(t, "minted")
	handedOver(w, oldInputs("origin"))
	oldSecrets(w)
	_, _ = w.upRegions(&w.upLog)(context.Background(), nil, kit{self: selfFix, regions: []string{selfFix, peerID}})
	delete(w.up[selfFix].data, bringUpSecret)
	p := &pivot{cfg: w.cfg, red: &redactor{}, work: t.TempDir(), d: deps{cluster: w, peer: w.peerLogin, bringUp: w.upRegions(&w.upLog),
		login: func(context.Context) (store, string, error) { return w, baoTokenFix, nil }}}
	var err error
	p.kit, err = readKit(context.Background(), w)
	must(t, err)
	said, err := p.shareLogin(context.Background(), pullFix)
	if err != nil || !strings.HasSuffix(said, " of "+peerID) || w.up[peerID].data[bringUpSecret][registryLoginKey] == "" {
		t.Errorf("%q, %v", said, err)
	}
}

// TestOneUnreachedRegionStopsNoOtherLogin: of three regions one has no
// kubeconfig here. The others get a new login, each run names the one that is
// missing and does not fail for it, and the run after its kubeconfig came
// completes it. A kubeconfig that is none fails the run, the others served.
func TestOneUnreachedRegionStopsNoOtherLogin(t *testing.T) {
	t.Parallel()
	const added = "hw-added-rtz-prod"
	w, _, _ := newRotWorld(t, "minted")
	handedOver(w, oldInputs("origin"))
	oldSecrets(w)
	settle(t, w)
	dir, three := t.TempDir(), kit{self: selfFix, regions: []string{selfFix, peerID, added}}
	clock := ckStart
	w.up[added] = newUpRegion(added, &clock, &w.upLog)
	put := func(id, s string) { must(t, os.WriteFile(filepath.Join(dir, id+".yaml"), []byte(s), 0o600)) }
	const kc = "contexts: [{name: c, context: {cluster: k, user: u}}]\ncurrent-context: c\nclusters: [{name: k, cluster: {server: 'https://peer.example.test:6443'}}]\nusers: [{name: u, user: {token: t1}}]\n"
	put(peerID, kc)
	reach := peerAPIs(&apiServer{}, dir)
	job := func() ([]string, error) {
		return rotate(context.Background(), w.cfg, deps{cluster: w, tofu: tofuFake{w}, git: w.git, peer: w.peerLogin, leases: &leaseFake{t: t},
			login:       func(context.Context) (store, string, error) { return w, baoTokenFix, nil },
			identityBin: "provider-identity", lookPath: w.lookPath, now: func() time.Time { return ckStart },
			bringUp: func(ctx context.Context, own store, _ kit) ([]bringup.Region, error) {
				regs, err := reach(ctx, own, three)
				for i := range regs {
					regs[i].API = w.up[regs[i].Name]
				}
				return regs, err
			}}, rotateOpts{first: true, requestID: "cloud-key-replacement-1", pod: "pod-1"})
	}
	holds := func(id string, l pullLogin) bool {
		return w.up[id].data[bringUpSecret]["registry-login"] == base64.StdEncoding.EncodeToString([]byte(l.user+":"+l.password))
	}
	next := pullLogin{pullFix.user, "own-pull-fixture-0011"}
	w.registryLogin(w.cfg.registryLogin, next)
	var all []string
	for i := 0; i < 6; i++ {
		ev, err := job()
		must(t, err)
		all = append(all, ev...)
		w.applyInputs()
		w.syncSecret()
	}
	says := strings.Join(all, "\n")
	if !holds(selfFix, next) || !holds(peerID, next) || holds(added, next) {
		t.Errorf("the two reachable regions lack the new login, or the third has it: %s", says)
	}
	if !strings.Contains(says, "of "+selfFix+", "+peerID+"; the login of the own registry is NOT confirmed in "+added+":") || strings.Contains(says, next.password) {
		t.Errorf("the job does not name the region it did not reach: %s", says)
	}
	put(added, "no kubeconfig")
	if _, err := job(); err == nil || !strings.Contains(err.Error(), "region "+added) {
		t.Errorf("a kubeconfig that is none: %v", err)
	}
	put(added, kc)
	ev, err := job()
	if err != nil || !holds(added, next) || !strings.HasSuffix(ev[0], " of "+added) {
		t.Errorf("the run after the kubeconfig came: %q, %v", ev, err)
	}
	if ev, err = job(); err != nil || len(ev) != 1 {
		t.Errorf("a run with nothing left to do: %q, %v", ev, err)
	}
}

// TestTheLoginWaitsForARunningKeyReplacement: another run has the Lease: the
// store is not touched, and no run fails for it.
func TestTheLoginWaitsForARunningKeyReplacement(t *testing.T) {
	t.Parallel()
	w, _, _ := newRotWorld(t, "minted")
	handedOver(w, oldInputs("origin"))
	oldSecrets(w)
	_, err := upgraded(w)
	must(t, err)
	w.applyInputs()
	was := w.kv[baseSecretPath][cloudvalues.Key]
	held := &leaseFake{t: t, l: &lease{holder: "another/pod-2", version: "7", renew: ckStart, seconds: 600}}
	if ev, err := upgradedWith(w, held); err != nil || len(ev) != 1 || w.kv[baseSecretPath][cloudvalues.Key] != was {
		t.Errorf("beside another run: %q, %v", ev, err)
	}
}

// TestUpgradeLeavesOtherInputsAlone: no commit before the switch or before the
// hand-over is complete, nor for inputs without the key. A Sovereign that was
// never cut over keeps the parent's registry and login as today.
func TestUpgradeLeavesOtherInputsAlone(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		plain string
		set   func(w *world)
	}{
		"before the switch":      {oldInputs("origin"), func(w *world) { w.cms["flux-system/sovereign-variables"][consumeKey] = "origin" }},
		"the cutover runs":       {oldInputs("origin"), func(w *world) { w.status()["cutoverComplete"] = "false" }},
		"custody at the parent":  {oldInputs("origin"), func(w *world) { w.status()["custodyHolder"] = "parent" }},
		"no variables document":  {`{"region":"cloud-region-1"}`, func(*world) {}},
		"no base inputs applied": {oldInputs("origin"), func(w *world) { delete(w.cms, baseNamespace+"/"+inputsName) }},
	} {
		w, _, _ := newRotWorld(t, "minted")
		was := handedOver(w, c.plain)
		oldSecrets(w)
		secret := w.kv[baseSecretPath][cloudvalues.Key]
		c.set(w)
		ev, err := upgraded(w)
		if err != nil || len(w.repo.Commits()) != 0 || len(ev) != 1 || string(w.gitFile(inputsFile)) != string(was) || w.kv[baseSecretPath][cloudvalues.Key] != secret {
			t.Errorf("%s: %d commits, evidence %q, %v", name, len(w.repo.Commits()), ev, err)
		}
	}
}

// TestNoOwnLoginIsAnError: without a login of the own registry no run claims
// that the inputs are ready, and the error holds no value of the file.
func TestNoOwnLoginIsAnError(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ file, want string }{
		"no file":        {"", "there is no login file"},
		"another host":   {`{"auths":{"ghcr.io":{"username":"u","password":"login-value-fixture"}}}`, "no login for the own registry registry.example.test"},
		"half a login":   {`{"auths":{"registry.example.test":{"password":"login-value-fixture"}}}`, "no login for the own registry"},
		"no JSON":        {`login-value-fixture`, "is not a docker configuration"},
		"no base64 auth": {`{"auths":{"registry.example.test":{"auth":"login-value-fixture"}}}`, "no login for the own registry"},
	} {
		w, _, _ := newRotWorld(t, "minted")
		handedOver(w, oldInputs("origin"))
		oldSecrets(w)
		_, err := upgraded(w)
		must(t, err)
		w.applyInputs()
		must(t, os.Remove(w.cfg.registryLogin))
		if c.file != "" {
			must(t, os.WriteFile(w.cfg.registryLogin, []byte(c.file), 0o600))
		}
		if _, err = upgraded(w); err == nil || !strings.Contains(err.Error(), c.want) || strings.Contains(err.Error(), "login-value-fixture") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// TestCorrectionBesideTheKeyReplacement: the replacement of the cloud key goes
// on when the correction fails, the run reports the failure as one a retry can
// change, and the next run corrects the input.
func TestCorrectionBesideTheKeyReplacement(t *testing.T) {
	t.Parallel()
	c := newCkWorld(t)
	handedOver(c.world, oldInputs("origin"))
	// The replacement plans with the providers of the region's own registry.
	c.flip(mirrorFix, kitCLIConfig(t, mirrorFix))
	answers, silent := c.repo, fake.New()
	silent.Close() // as a Git server that does not answer
	c.repo = silent
	if c.slot(); c.code != ops.ExitTransient || !strings.Contains(c.err.Error(), "read "+rootFix+inputsFile) {
		t.Fatalf("exit %d, %v", c.code, c.err)
	}
	if c.state() != ckReplacing || c.inUse() != newAK {
		t.Errorf("the replacement of the key stands at %q, in use %s: %v", c.state(), c.inUse(), c.err)
	}
	c.repo = answers
	if c.slot(); c.code != 0 || len(c.repo.Commits()) != 1 {
		t.Errorf("the next run: exit %d, %d commits, %v", c.code, len(c.repo.Commits()), c.err)
	}
}

// syncStore is a store two runs write at once.
type syncStore struct {
	mu   sync.Mutex
	data map[string]map[string]interface{}
}

func (s *syncStore) get(_ context.Context, path string) (map[string]interface{}, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.data[path], nil
}

func (s *syncStore) put(_ context.Context, path string, d map[string]interface{}) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data[path] = d
	return nil
}

// syncLease is a Lease two runs take at once, as the API server guards it.
type syncLease struct {
	mu sync.Mutex
	l  *lease
	n  int
}

func (s *syncLease) getLease(context.Context, string, string) (*lease, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.l == nil {
		return nil, nil
	}
	l := *s.l
	return &l, nil
}

func (s *syncLease) putLease(_ context.Context, _, _ string, l lease) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if cur := s.l; cur != nil && cur.version != l.version || cur == nil && l.version != "" {
		return "", errLeaseTaken
	}
	s.n++
	l.version = strings.Repeat("v", s.n)
	s.l = &l
	return l.version, nil
}

// TestTheLoginAndAKeyReplacementAtOnce: a replacement of the cloud key and the
// login write the same record. Whatever the order, neither loses the other's.
func TestTheLoginAndAKeyReplacementAtOnce(t *testing.T) {
	t.Parallel()
	for range 50 {
		kv := &syncStore{data: map[string]map[string]interface{}{baseSecretPath: {cloudvalues.Key: `{"access_key":"old-cloud-key","harbor_robot_token":"x"}`}}}
		ls := &syncLease{}
		run := func(name string, do func(r *rotationRun) error) {
			p := &pivot{cfg: config{statusNS: "catalyst"}, d: deps{leases: ls, now: time.Now}, kv: kv, red: &redactor{}}
			o := rotateOpts{requestID: name, pod: name}
			for do(&rotationRun{pivot: p, o: o}) != nil {
				time.Sleep(50 * time.Microsecond)
			}
		}
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			run("login", func(r *rotationRun) error {
				said, err := r.storeLogin(context.Background(), r.o, pullFix)
				if err == nil && said == "" {
					return errLeaseHeld
				}
				return err
			})
		}()
		go func() {
			defer wg.Done()
			run("key", func(r *rotationRun) error {
				if err := r.lock(context.Background()); err != nil {
					return err
				}
				defer r.unlock(context.Background())
				s, err := r.storedInputs(context.Background())
				if err != nil {
					return err
				}
				time.Sleep(100 * time.Microsecond)
				return kv.put(context.Background(), baseSecretPath, map[string]interface{}{cloudvalues.Key: strings.Replace(s, "old-cloud-key", "new-cloud-key", 1)})
			})
		}()
		wg.Wait()
		s, _ := kv.data[baseSecretPath][cloudvalues.Key].(string)
		if !strings.Contains(s, "new-cloud-key") || !strings.Contains(s, pullFix.password) {
			t.Fatal("one of the two writes is lost")
		}
	}
}

// TestEditInputs: the forms a file can have; a file that is none is refused.
func TestEditInputs(t *testing.T) {
	t.Parallel()
	const head = "apiVersion: v1\nkind: ConfigMap\ndata:\n  inputs.auto.tfvars.json: "
	quoted, _ := json.Marshal(oldInputs("origin"))
	for name, doc := range map[string]string{
		"double-quoted":   head + string(quoted) + "\n",
		"block":           head + "|\n    {\n      \"variables\": {\n        \"SOVEREIGN_CONSUME\" : \"origin\"\n      }\n    }\n",
		"named twice":     "# \"SOVEREIGN_CONSUME\":\"origin\"\n" + head + "'{\"variables\":{\"SOVEREIGN_CONSUME\":\"origin\"}}'\n",
		"an escaped name": head + `'{"variables":{"SOVEREIGN\u005fCONSUME":"origin"}}'` + "\n",
	} {
		got, err := editInputs([]byte(doc), consumeLocal)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		var cm struct{ Data map[string]string }
		must(t, yaml.Unmarshal(got, &cm))
		var in struct{ Variables map[string]string }
		must(t, json.Unmarshal([]byte(cm.Data[inputsKey]), &in))
		if in.Variables[consumeKey] != "local" || strings.HasPrefix(doc, "#") != strings.HasPrefix(string(got), "#") {
			t.Errorf("%s became\n%s", name, got)
		}
		if again, err := editInputs(got, consumeLocal); err != nil || again != nil {
			t.Errorf("%s: a second edit gives %s, %v", name, again, err)
		}
	}
	for name, doc := range map[string]string{"no document": head + "''\n", "no value": "data: {}\n", "no YAML": "a: b: c\n", "empty": ""} {
		if got, err := editInputs([]byte(doc), consumeLocal); err == nil || got != nil {
			t.Errorf("%s: %s, %v, want an error", name, got, err)
		}
	}
}

// TestTheOwnersMailChoiceStays: an owner who goes on sending mail through the
// parent keeps the two values that needs, and nothing else of the parent.
func TestTheOwnersMailChoiceStays(t *testing.T) {
	t.Parallel()
	for mode, keeps := range map[string]bool{"parent": true, "local": true, "own": false, "": false} {
		doc := map[string]json.RawMessage{"variables": json.RawMessage(`{"SOVEREIGN_CONSUME":"origin","MAIL_MODE":"` + mode +
			`","ORIGIN_PARENT_NOTIFY_URL":"https://notify.parent.example","ORIGIN_PARENT_FQDN":"parent.example","ORIGIN_PARENT_API_URL":"https://api.parent.example",` +
			`"CATALOG_URL":"oci://proxy.parent.example/x","ORIGIN_PROXY_ENDPOINTS_JSON":"{\"ghcr.io\":\"https://proxy.parent.example\"}"}`)}
		must(t, consumeLocal(doc))
		v := string(doc["variables"])
		if strings.Contains(v, "notify.parent.example") != keeps || strings.Contains(v, "api.parent.example") || strings.Contains(v, "proxy.parent.example") {
			t.Errorf("mail mode %q: %s", mode, v)
		}
	}
}
