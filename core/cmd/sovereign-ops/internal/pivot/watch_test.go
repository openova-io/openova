package pivot

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/core/controllers/pkg/cloudwatch"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/cloudvalues"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
)

// watchWorld is a Sovereign after its cutover, with the Lease and the record
// the infrastructure layer creates.
type watchWorld struct {
	*world
	now   time.Time
	lease lease
	// tofu runs instead of the fake's run when it is set.
	tofu func(next func() ([]byte, []byte, int, error), dir string, args []string) ([]byte, []byte, int, error)
	// waits lets a program wait until its time has ended.
	waits  string
	logins int
	// wrap puts its own programs around those of a run.
	wrap func(deps) deps
}

// watchedWorld is the world w after its pivot and its cutover.
func watchedWorld(t *testing.T, w *world) *watchWorld {
	t.Helper()
	_, err := w.run()
	must(t, err)
	w.status()["cutoverComplete"], w.status()["custodyHolder"] = "true", "self"
	w.cms["catalyst-infra/sovereign-base-inputs"] = map[string]string{plainInputsKey: `{"region":"cloud-region-1"}`}
	w.cms["catalyst/cloud-watch"] = map[string]string{}
	w.tofuArgs, w.envs, w.plans = nil, nil, nil
	return &watchWorld{world: w, now: time.Date(2026, 12, 7, 0, 17, 0, 0, time.UTC), lease: lease{version: "1"}}
}

func (w *watchWorld) getLease(_ context.Context, ns, name string) (*lease, error) {
	if ns+"/"+name != "catalyst/cloud-watch" {
		w.t.Errorf("the watch reads the Lease %s/%s", ns, name)
	}
	if w.lease.version == "" {
		return nil, nil
	}
	l := w.lease
	return &l, nil
}

func (w *watchWorld) putLease(_ context.Context, _, _ string, l lease) (string, error) {
	if l.version != w.lease.version {
		return "", errLeaseTaken
	}
	l.version += "1"
	w.lease = l
	return l.version, nil
}

// patchConfigMap refuses a request whose time has ended, as the API server's client does.
func (w *watchWorld) patchConfigMap(ctx context.Context, ns, name string, data map[string]string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return w.world.patchConfigMap(ctx, ns, name, data)
}

type watchTofu struct{ w *watchWorld }

func (f watchTofu) run(ctx context.Context, dir string, env []string, in []byte, args ...string) ([]byte, []byte, int, error) {
	// Nothing a watch runs may change a cloud or a state.
	if args[0] == "apply" || args[0] == "destroy" || args[0] == "import" || (args[0] == "state" && args[1] != "pull") {
		f.w.t.Errorf("the watch runs tofu %v", args)
	}
	if args[0] == "plan" && !slices.Contains(args, "-lock=false") {
		f.w.t.Errorf("the plan takes the lock of the state: %v", args)
	}
	if args[0] == "plan" && f.w.waits == f.w.keyOf(dir) {
		<-ctx.Done()
		return nil, nil, -1, ctx.Err()
	}
	next := func() ([]byte, []byte, int, error) { return tofuFake{f.w.world}.run(ctx, dir, env, in, args...) }
	if f.w.tofu != nil {
		return f.w.tofu(next, dir, args)
	}
	return next()
}

// watch runs three hours after the last run and holds everything it
// says to noSecret.
func (w *watchWorld) watch() ([]string, error) { return w.watchCtx(context.Background()) }

func (w *watchWorld) watchCtx(ctx context.Context) ([]string, error) {
	w.t.Helper()
	w.now = w.now.Add(cloudwatch.Every)
	d := deps{cluster: w, leases: w, tofu: watchTofu{w}, identity: identityFake{w.world}, git: w.git, peer: w.peerLogin,
		now: func() time.Time { return w.now }, identityBin: "provider-identity", lookPath: w.lookPath,
		login: func(context.Context) (store, string, error) {
			w.logins++
			if w.hit("login") {
				return nil, "", errors.New("OpenBao POST auth/kubernetes/login: HTTP 403 permission denied")
			}
			return w.world, baoTokenFix, nil
		}}
	if w.wrap != nil {
		d = w.wrap(d)
	}
	kv, buckets, bucket := maps.Clone(w.kv), maps.Clone(w.buckets), string(w.bucket)
	ev, err := watch(ctx, w.cfg, d, "cloud-watch-1")
	for path := range w.kv {
		if _, ok := kv[path]; !ok {
			w.t.Errorf("the watch wrote %s to the store", path)
		}
	}
	if w.tofu == nil && (string(w.bucket) != bucket || !maps.EqualFunc(w.buckets, buckets, func(a, b []byte) bool { return string(a) == string(b) })) {
		w.t.Error("the watch changed a state")
	}
	var line bytes.Buffer
	termLog := filepath.Join(w.t.TempDir(), "termination-log")
	ops.Finish(&line, termLog, "watch-clouds", ev, err)
	logged, _ := os.ReadFile(termLog) // #nosec G304 -- the termination log of the test
	out := line.String() + string(logged)
	for _, a := range append(append([][]string{}, w.tofuArgs...), w.envs...) {
		out += "\n" + strings.Join(a, " ")
	}
	for k, v := range w.cms["catalyst/cloud-watch"] {
		out += "\n" + k + " " + v
	}
	w.noSecret(out, "the result line, the arguments, the environment and the record of a watch")
	return ev, err
}

// found is the record of one cloud as a reader sees it now.
func (w *watchWorld) found(cloud string) cloudwatch.Record {
	w.t.Helper()
	for _, r := range cloudwatch.Read(w.cms["catalyst/cloud-watch"], w.now) {
		if r.Cloud == cloud {
			return r
		}
	}
	w.t.Fatalf("the record has no cloud %s: %v", cloud, w.cms["catalyst/cloud-watch"])
	return cloudwatch.Record{}
}

func (w *watchWorld) want(cloud string, r cloudwatch.Result, words string) cloudwatch.Record {
	w.t.Helper()
	got := w.found(cloud)
	said := got.Reason
	for _, c := range got.Changes {
		said += " " + c.Address + " " + c.Action + ";"
	}
	if got.Result != r || !strings.Contains(said, words) {
		w.t.Fatalf("%s is %q (%s), want %q with %q", cloud, got.Result, said, r, words)
	}
	return got
}

// showOf is a plan that does the action to each address.
func showOf(actions string, addresses ...string) string {
	var rcs []string
	for _, a := range addresses {
		rcs = append(rcs, `{"address":"`+a+`","change":{"actions":["`+strings.ReplaceAll(actions, ",", `","`)+`"],"before":{"tags":{"by":"hand"}},"after":{"tags":{}}}}`)
	}
	return `{"errored":false,"resource_changes":[` + strings.Join(rcs, ",") + `]}`
}

func (w *watchWorld) firstDiffers(show string) {
	w.planExit, w.shows = 2, map[string]string{stateKey: show}
}
func (w *watchWorld) secondDiffers(show string) {
	w.shows = map[string]string{awsKeyName: show}
}
func (w *watchWorld) nothingDiffers() {
	w.planExit, w.shows = 0, nil
}

// Every cloud is planned on its own state, in its own pack, with its own key,
// and a tag changed by hand on either is named with the cloud and the resource.
func TestAWatchNamesAChangeByHandOnEitherCloud(t *testing.T) {
	w := watchedWorld(t, twoClouds(t))
	ev, err := w.watch()
	must(t, err)
	if len(ev) != 2 || !strings.HasPrefix(ev[0], "the first cloud (huawei): no difference") || !strings.HasPrefix(ev[1], "cloud group r1 (aws): no difference") {
		t.Errorf("evidence %q", ev)
	}
	since := w.want(cloudwatch.First, cloudwatch.NoChange, "").WatchedSince
	if since == "" || w.want("r1", cloudwatch.NoChange, "").WatchedSince != since {
		t.Error("a plan without a change begins the watch of each cloud")
	}
	for key, c := range map[string][3]string{
		stateKey:   {"/infra/providers/huawei", ownKeyFix["secret_key"], awsKeyFix["aws_secret_key"]},
		awsKeyName: {"/infra/providers/aws", awsKeyFix["aws_secret_key"], ownKeyFix["secret_key"]},
		awsUnitKey: {"/infra/providers/aws/day2/edge", awsKeyFix["aws_secret_key"], ownKeyFix["secret_key"]},
	} {
		if pl := w.plans[key]; pl.n != 1 || !strings.HasSuffix(pl.dir, c[0]) || !strings.Contains(string(pl.vars), c[1]) || strings.Contains(string(pl.vars), c[2]) {
			t.Errorf("the state %s was planned %d times in %s, or not with the key of its own cloud", key, pl.n, pl.dir)
		}
	}

	w.secondDiffers(showOf("update", "aws_vpc.this"))
	ev, err = w.watch()
	must(t, err)
	if r := w.want("r1", cloudwatch.Difference, "aws_vpc.this changed in place"); r.WatchedSince != since {
		t.Error("a difference ended the watch")
	}
	w.want(cloudwatch.First, cloudwatch.NoChange, "")
	if !strings.Contains(ev[1], "cloud group r1 (aws): 1 resources differ") || !strings.Contains(ev[1], "aws_vpc.this") {
		t.Errorf("evidence %q", ev)
	}

	w.nothingDiffers()
	w.firstDiffers(showOf("update", "huaweicloud_vpc.main"))
	_, err = w.watch()
	must(t, err)
	w.want(cloudwatch.First, cloudwatch.Difference, "huaweicloud_vpc.main changed in place")
	r := w.want("r1", cloudwatch.NoChange, "")
	if r.LastDifference == nil || r.LastDifference.Changes[0].Address != "aws_vpc.this" {
		t.Error("a change that was made and taken back is no longer named")
	}
}

// A resource changed at the cloud that only an output shows is a difference of
// that cloud and begins no watch; the output alone is none.
func TestAWatchNamesAResourceThatOnlyAnOutputShows(t *testing.T) {
	output := `"output_changes":{"x":{"actions":["update"]}}}`
	w := watchedWorld(t, twoClouds(t))
	w.secondDiffers(`{"errored":false,"resource_drift":[{"address":"aws_vpc.this","change":{"actions":["update"]}}],` + output)
	_, err := w.watch()
	must(t, err)
	if r := w.want("r1", cloudwatch.Difference, "aws_vpc.this "+keptDrift); r.WatchedSince != "" {
		t.Error("the watch began with a difference")
	}
	w.secondDiffers(`{"errored":false,` + output)
	_, err = w.watch()
	must(t, err)
	if r := w.want("r1", cloudwatch.NoChange, ""); r.WatchedSince == "" {
		t.Error("an output alone kept the watch from beginning")
	}
}

// A difference in a bootstrap unit of a further cloud is one of that cloud.
func TestAWatchPlansTheUnitsOfAFurtherCloud(t *testing.T) {
	w := watchedWorld(t, twoClouds(t))
	w.shows = map[string]string{awsUnitKey: showOf("delete,create", "aws_route.edge")}
	_, err := w.watch()
	must(t, err)
	w.want("r1", cloudwatch.Difference, "edge: aws_route.edge replaced")
}

// A watch begins with a plan without a change. One with a change is named and
// begins none; the watch then begins when the cloud no longer differs.
func TestAPlanWithAChangeBeginsNoWatch(t *testing.T) {
	w := watchedWorld(t, twoClouds(t))
	w.secondDiffers(showOf("update", "aws_vpc.this"))
	ev, err := w.watch()
	must(t, err)
	if r := w.want("r1", cloudwatch.Difference, "aws_vpc.this"); r.WatchedSince != "" {
		t.Errorf("the watch began at %s with a plan that holds a change", r.WatchedSince)
	}
	if !strings.Contains(ev[1], "the watch has not begun") || strings.Contains(ev[0], "has not begun") {
		t.Errorf("evidence %q", ev)
	}
	w.nothingDiffers()
	_, err = w.watch()
	must(t, err)
	if r := w.want("r1", cloudwatch.NoChange, ""); r.WatchedSince != r.CheckedAt {
		t.Errorf("the watch began at %q and the first plan without a change was at %s", r.WatchedSince, r.CheckedAt)
	}
}

// Whatever keeps the run from a whole answer makes that cloud not known, never
// without a change, and the other cloud is planned all the same.
func TestAPlanThatFailsIsNotKnown(t *testing.T) {
	for name, c := range map[string]struct {
		set   func(w *watchWorld)
		cloud string
		words string
	}{
		"the plan stops half way":      {func(w *watchWorld) { w.failAt = "plan:" + awsKeyName }, "r1", "tofu plan"},
		"the first cloud's plan stops": {func(w *watchWorld) { w.failAt = "plan" }, cloudwatch.First, "tofu plan"},
		"the plan cannot be read":      {func(w *watchWorld) { w.failAt = "show" }, cloudwatch.First, "tofu show"},
		"the state cannot be read":     {func(w *watchWorld) { w.failAt = "pull:" + awsKeyName }, "r1", "state pull"},
		"the store refuses the login":  {func(w *watchWorld) { w.failAt = "login" }, cloudwatch.First, "log in to OpenBao"},
		"the bucket lost the state":    {func(w *watchWorld) { delete(w.buckets, awsKeyName) }, "r1", "holds no state"},
		"the key is gone":              {func(w *watchWorld) { delete(w.kv, OwnKeyPath("aws")) }, "r1", "holds no key"},
		"half a key": {func(w *watchWorld) {
			setAwsKey(w.world, map[string]string{"aws_access_key": awsOwnFix["aws_access_key"]})
		}, "r1", "no whole cloud key"},
		"the variables are gone":            {func(w *watchWorld) { delete(w.kv, GroupInputsPath("sovereign-base-r1")) }, "r1", "holds no variables"},
		"a unit's variables are gone":       {func(w *watchWorld) { delete(w.kv, GroupInputsPath("sovereign-base-r1-edge")) }, "r1", "unit edge"},
		"the secret inputs are gone":        {func(w *watchWorld) { delete(w.kv, baseSecretPath) }, cloudwatch.First, "holds no inputs"},
		"the plain inputs are gone":         {func(w *watchWorld) { delete(w.cms, "catalyst-infra/sovereign-base-inputs") }, cloudwatch.First, "holds no inputs"},
		"a change nobody names":             {func(w *watchWorld) { w.secondDiffers(`{"errored":false,"resource_changes":[]}`) }, "r1", "names none"},
		"a plan that ended with an error":   {func(w *watchWorld) { w.secondDiffers(strings.Replace(showOf("update", "a.b"), "false", "true", 1)) }, "r1", "without an error"},
		"a plan that does not say":          {func(w *watchWorld) { w.secondDiffers(`{"resource_changes":[]}`) }, "r1", "without an error"},
		"no plan at all":                    {func(w *watchWorld) { w.secondDiffers("Error: " + awsKeyFix["aws_secret_key"]) }, "r1", "answered no plan"},
		"an action nobody knows":            {func(w *watchWorld) { w.secondDiffers(showOf("melt", "a.b")) }, "r1", "does not know"},
		"a change found without the code 2": {func(w *watchWorld) { w.shows = map[string]string{stateKey: showOf("update", "a.b")} }, cloudwatch.First, "found no change"},
	} {
		t.Run(name, func(t *testing.T) {
			w := watchedWorld(t, twoClouds(t))
			c.set(w)
			_, err := w.watch()
			must(t, err)
			if r := w.want(c.cloud, cloudwatch.NotKnown, c.words); r.WatchedSince != "" {
				t.Error("a plan that failed began the watch")
			}
			other := "r1"
			if c.cloud == other {
				other = cloudwatch.First
			}
			w.want(other, cloudwatch.NoChange, "")
		})
	}
}

// A program that fails may print any variable it was given. One the pivot kept
// beside the cloud's key, such as the token of the nodes, is cut too.
func TestAFailedPlanSaysNoSecretVariable(t *testing.T) {
	const nodeFix = "NODETOKEN0042FIXTURE"
	w := watchedWorld(t, twoClouds(t))
	path := GroupInputsPath("sovereign-base-r1")
	kept, _ := w.kv[path]["variables"].(string)
	if !strings.HasPrefix(kept, "{") {
		t.Fatal("the pivot kept no variables")
	}
	w.kv[path]["variables"] = `{"join_token":"` + nodeFix + `",` + kept[1:]
	w.tofu = func(next func() ([]byte, []byte, int, error), dir string, args []string) ([]byte, []byte, int, error) {
		if args[0] == "plan" && w.keyOf(dir) == awsKeyName {
			return nil, []byte("Error: invalid user data: join " + nodeFix + " end"), 1, nil
		}
		return next()
	}
	ev, err := w.watch()
	must(t, err)
	w.want("r1", cloudwatch.NotKnown, "invalid user data")
	if said := strings.Join(ev, " ") + w.cms["catalyst/cloud-watch"]["r1"]; strings.Contains(said, nodeFix) {
		t.Errorf("the run says the secret variable: %s", said)
	}
}

// Without the tree of the running release no cloud can be planned, and each
// says so. The one after a fetch that failed once fetches it again.
func TestWithoutTheTreeNoCloudIsKnown(t *testing.T) {
	w := watchedWorld(t, twoClouds(t))
	w.failAt = "init-module"
	_, err := w.watch()
	must(t, err)
	w.want(cloudwatch.First, cloudwatch.NotKnown, "get the tree")
	w.want("r1", cloudwatch.NoChange, "")
	w.tofu = func(next func() ([]byte, []byte, int, error), _ string, args []string) ([]byte, []byte, int, error) {
		if strings.HasPrefix(args[len(args)-1], "-from-module=") {
			return nil, []byte("fatal: no answer from " + giteaFix), 128, nil
		}
		return next()
	}
	_, err = w.watch()
	must(t, err)
	w.want(cloudwatch.First, cloudwatch.NotKnown, "get the tree")
	w.want("r1", cloudwatch.NotKnown, "get the tree")
}

// A state another program writes while it is planned answers for neither.
func TestAStateThatChangesDuringThePlanIsNotKnown(t *testing.T) {
	w := watchedWorld(t, twoClouds(t))
	w.tofu = func(next func() ([]byte, []byte, int, error), dir string, args []string) ([]byte, []byte, int, error) {
		out, e, code, err := next()
		if args[0] == "plan" && w.keyOf(dir) == awsKeyName {
			w.buckets[awsKeyName] = stateDoc(awsLineage, 6, 3)
		}
		return out, e, code, err
	}
	_, err := w.watch()
	must(t, err)
	w.want("r1", cloudwatch.NotKnown, "changed while it was planned")
	w.want(cloudwatch.First, cloudwatch.NoChange, "")
}

// The owner replaced the key between two runs: the next plan uses the new one
// and the watch goes on; the old one stands in no plan.
func TestAWatchPlansWithTheKeyOfToday(t *testing.T) {
	w := watchedWorld(t, twoClouds(t))
	_, err := w.watch()
	must(t, err)
	since := w.found("r1").WatchedSince
	setAwsKey(w.world, awsOwnFix)
	secret, _ := w.kv[baseSecretPath][cloudvalues.Key].(string)
	newKey := "HWROTATEDSK000042FIXTURE"
	if !strings.Contains(secret, ownKeyFix["secret_key"]) {
		t.Fatal("the first cloud's inputs hold no key")
	}
	w.kv[baseSecretPath] = map[string]interface{}{cloudvalues.Key: strings.ReplaceAll(secret, ownKeyFix["secret_key"], newKey)}
	w.plans = nil
	_, err = w.watch()
	must(t, err)
	for _, key := range []string{awsKeyName, awsUnitKey} {
		if v := string(w.plans[key].vars); !strings.Contains(v, awsOwnFix["aws_secret_key"]) || strings.Contains(v, awsKeyFix["aws_secret_key"]) {
			t.Errorf("%s was not planned with the key of today", key)
		}
	}
	if v := string(w.plans[stateKey].vars); !strings.Contains(v, newKey) || strings.Contains(v, ownKeyFix["secret_key"]) {
		t.Error("the first cloud was not planned with the key of today")
	}
	if w.want("r1", cloudwatch.NoChange, "").WatchedSince != since {
		t.Error("another key began another watch")
	}
}

// A run looks at each cloud by its own time: one without a change each three
// hours, one that differs or is not known each hour.
func TestWhenACloudIsDue(t *testing.T) {
	now := time.Date(2027, 1, 2, 12, 17, 0, 0, time.UTC)
	w := watched{cloud: "r1", provider: "aws"}
	for _, tc := range []struct {
		result   cloudwatch.Result
		provider string
		ago      time.Duration
		want     bool
	}{
		{cloudwatch.NoChange, "aws", 30 * time.Minute, false},
		{cloudwatch.NoChange, "aws", 2 * time.Hour, false},
		{cloudwatch.NoChange, "aws", cloudwatch.Every - 10*time.Minute, true},
		{cloudwatch.Difference, "aws", 30 * time.Minute, false},
		{cloudwatch.Difference, "aws", 55 * time.Minute, true},
		{cloudwatch.NotKnown, "aws", 30 * time.Minute, false},
		{cloudwatch.NotKnown, "aws", 55 * time.Minute, true},
		{cloudwatch.NoChange, "huawei", time.Minute, true},
		{cloudwatch.NoChange, "aws", -time.Hour, true},
	} {
		prev := cloudwatch.Record{Cloud: "r1", Provider: tc.provider, Result: tc.result, CheckedAt: cloudwatch.Stamp(now.Add(-tc.ago))}
		if got := w.due(prev, now); got != tc.want {
			t.Errorf("%s at %s, %s ago: due %t, want %t", tc.result, tc.provider, tc.ago, got, tc.want)
		}
	}

	back := cloudwatch.Record{Cloud: "r1", Provider: "aws", Result: cloudwatch.NoChange}.Next(nil, now.Add(-time.Minute)).Left(now)
	if !w.due(back, now) {
		t.Error("a cloud that is back in the list waits for its plan")
	}

	ww := watchedWorld(t, twoClouds(t))
	_, err := ww.watch()
	must(t, err)
	before := ww.cms["catalyst/cloud-watch"][cloudwatch.First]
	ww.secondDiffers(showOf("update", "aws_vpc.this"))
	ww.tofuArgs = nil
	ww.now = ww.now.Add(30*time.Minute - cloudwatch.Every) // watch adds Every
	ev, err := ww.watch()
	must(t, err)
	if len(ww.tofuArgs) != 0 || len(ev) != 2 || !strings.Contains(ev[1], "not due yet") || ww.cms["catalyst/cloud-watch"][cloudwatch.First] != before {
		t.Errorf("half an hour later: %q, %d programs", ev, len(ww.tofuArgs))
	}
}

// Two runs never plan at one time, and a run that was killed does not stop the
// watch for good.
func TestTwoRunsAtOnce(t *testing.T) {
	w := watchedWorld(t, twoClouds(t))
	w.lease = lease{holder: "cloud-watch-0", version: "7", renew: w.now.Add(cloudwatch.Every - time.Minute), seconds: int(watchHeld / time.Second)}
	ev, err := w.watch()
	must(t, err)
	if len(ev) != 1 || !strings.Contains(ev[0], "cloud-watch-0 plans the clouds") || len(w.tofuArgs) != 0 || len(w.cms["catalyst/cloud-watch"]) != 0 {
		t.Errorf("a run beside another one: %q, %d programs", ev, len(w.tofuArgs))
	}
	_, err = w.watch() // three hours later the Lease of the killed run has ended
	must(t, err)
	w.want("r1", cloudwatch.NoChange, "")
	if w.lease.holder != "" {
		t.Errorf("the run kept the Lease: %+v", w.lease)
	}
	w.lease = lease{}
	if _, err := w.watch(); err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Errorf("without a Lease: %v", err)
	}
}

// A cloud added after the cutover has no state the Sovereign took over. It is
// named as not known, and never left out; one that is gone stays named.
func TestACloudAddedAfterTheCutover(t *testing.T) {
	w := newWorld(t, "huawei", "supplied")
	w.setOwnKey(ownKeyFix)
	ww := watchedWorld(t, w)
	ev, err := ww.watch()
	must(t, err)
	if len(ev) != 1 || len(w.cms["catalyst/cloud-watch"]) != 1 {
		t.Errorf("a Sovereign with one cloud: %q, %v", ev, w.cms["catalyst/cloud-watch"])
	}
	ww.want(cloudwatch.First, cloudwatch.NoChange, "")

	one := w.cms["flux-system/sovereign-variables"]["SOVEREIGN_REGIONS_JSON"]
	w.cms["flux-system/sovereign-variables"]["SOVEREIGN_REGIONS_JSON"] = regionsFix("huawei", "aws")
	_, err = ww.watch()
	must(t, err)
	ww.want(cloudwatch.First, cloudwatch.NoChange, "")
	ww.want("r1", cloudwatch.NotKnown, "has not taken over the state")

	w.cms["flux-system/sovereign-variables"]["SOVEREIGN_REGIONS_JSON"] = one
	ev, err = ww.watch()
	must(t, err)
	ww.want("r1", cloudwatch.NotKnown, "not in the Sovereign's list of clouds any more")
	if len(ev) != 2 || !strings.Contains(ev[1], "cloud group r1") {
		t.Errorf("evidence %q", ev)
	}
}

// A watched cloud that the kit stops naming never leaves the record without a
// word: the entry says since when nobody watches it. One that comes back is
// planned at once and begins a new watch.
func TestAWatchedCloudThatLeavesTheList(t *testing.T) {
	w := watchedWorld(t, twoClouds(t))
	_, err := w.watch()
	must(t, err)
	w.secondDiffers(showOf("update", "aws_vpc.this"))
	_, err = w.watch()
	must(t, err)
	last := w.want("r1", cloudwatch.Difference, "").CheckedAt
	w.nothingDiffers()

	vars := w.cms["flux-system/sovereign-variables"]
	both := vars["SOVEREIGN_REGIONS_JSON"]
	vars["SOVEREIGN_REGIONS_JSON"] = regionsFix("huawei", "huawei")
	_, err = w.watch()
	must(t, err)
	r := w.want("r1", cloudwatch.NotKnown, "not watched since "+cloudwatch.Stamp(w.now)+"; its last plan was made at "+last+" (difference)")
	if r.Provider != "aws" || r.WatchedSince != "" || r.LastDifference == nil || r.LastDifference.Changes[0].Address != "aws_vpc.this" {
		t.Errorf("the entry lost what the watch knew: %+v", r)
	}
	said := w.cms["catalyst/cloud-watch"]["r1"]
	for range 4 { // longer than a plan counts
		_, err = w.watch()
		must(t, err)
	}
	w.want("r1", cloudwatch.NotKnown, r.Reason)
	if w.cms["catalyst/cloud-watch"]["r1"] != said {
		t.Error("a later run wrote the entry again")
	}

	vars["SOVEREIGN_REGIONS_JSON"] = both
	_, err = w.watch()
	must(t, err)
	if r := w.want("r1", cloudwatch.NoChange, ""); r.LeftAt != "" || r.WatchedSince != cloudwatch.Stamp(w.now) || r.LastDifference == nil {
		t.Errorf("a cloud that came back: %+v", r)
	}

	// An entry nobody can read is no reason to drop the cloud.
	w.cms["catalyst/cloud-watch"]["r1"] = "{"
	vars["SOVEREIGN_REGIONS_JSON"] = regionsFix("huawei", "huawei")
	_, err = w.watch()
	must(t, err)
	w.want("r1", cloudwatch.NotKnown, "not watched since "+cloudwatch.Stamp(w.now))
}

// Before the cutover is complete the parent's state is the one in use: nothing
// is planned and nothing recorded.
func TestNoWatchBeforeTheCutoverIsComplete(t *testing.T) {
	for _, key := range []string{"cutoverComplete", "custodyHolder", "the whole status"} {
		w := watchedWorld(t, twoClouds(t))
		delete(w.status(), key)
		if key == "the whole status" {
			delete(w.cms, "catalyst/self-sovereign-cutover-status")
		}
		ev, err := w.watch()
		must(t, err)
		if len(ev) != 1 || !strings.Contains(ev[0], "not complete") || len(w.tofuArgs) != 0 || w.logins != 0 || len(w.cms["catalyst/cloud-watch"]) != 0 {
			t.Errorf("without %s: %q", key, ev)
		}
	}
}

// A run that is stopped records what it found: the cloud it was at is not
// known, and so is the one it never reached.
func TestAStoppedRunLeavesItsFindings(t *testing.T) {
	w := watchedWorld(t, twoClouds(t))
	w.waits = stateKey
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err := w.watchCtx(ctx)
	must(t, err)
	w.want(cloudwatch.First, cloudwatch.NotKnown, "not planned in the time")
	w.want("r1", cloudwatch.NotKnown, "")

	w = watchedWorld(t, twoClouds(t))
	w.tofu = func(next func() ([]byte, []byte, int, error), dir string, args []string) ([]byte, []byte, int, error) {
		if args[0] == "plan" {
			w.now = w.now.Add(watchBudget)
		}
		return next()
	}
	_, err = w.watch()
	must(t, err)
	w.want(cloudwatch.First, cloudwatch.NoChange, "")
	w.want("r1", cloudwatch.NotKnown, "time of the run ended")
}

// A run that cannot write what it saw fails, for nobody would learn it.
func TestARunWithoutARecordFails(t *testing.T) {
	w := watchedWorld(t, twoClouds(t))
	delete(w.cms, "catalyst/cloud-watch")
	if _, err := w.watch(); err == nil || !strings.Contains(err.Error(), "the ConfigMap catalyst/cloud-watch does not exist") {
		t.Errorf("without the record: %v", err)
	}
}

// changesOf names what classify only counts, and takes what touches no cloud
// for no change.
func TestChangesOf(t *testing.T) {
	salt := `{"errored":false,"resource_changes":[{"address":"` + formerSaltAddress + `","action_reason":"delete_because_no_resource_config","change":{"actions":["delete"]}}]}`
	for name, c := range map[string]struct {
		exit int
		show string
		want string
	}{
		"in place":        {2, showOf("update", "b.b", "a.a"), "a.a changed in place, b.b changed in place"},
		"created":         {2, showOf("create", "a.a"), "a.a created"},
		"removed":         {2, showOf("delete", "a.a"), "a.a removed"},
		"replaced":        {2, showOf("create,delete", "a.a"), "a.a replaced"},
		"forgotten":       {2, showOf("forget", "a.a"), "a.a left out of the state"},
		"only read":       {0, showOf("read", "data.a.a"), ""},
		"the former salt": {2, salt, ""},
		"an output":       {2, `{"errored":false,"output_changes":{"x":{"actions":["update"]}}}`, ""},
		"drift and an output": {2, `{"errored":false,"resource_drift":[{"address":"a.a","change":{"actions":["update"]}}],"output_changes":{"x":{"actions":["update"]}}}`,
			"a.a " + keptDrift},
		"drift beside a change": {2, `{"errored":false,"resource_drift":[{"address":"a.a","change":{"actions":["update"]}},{"address":"b.b","change":{"actions":["delete"]}}],` +
			`"resource_changes":[{"address":"a.a","change":{"actions":["update"]}}]}`, "a.a changed in place, b.b " + keptDrift},
		"drift an apply has nothing to do for": {0, `{"errored":false,"resource_drift":[{"address":"a.a","change":{"actions":["update"]}}]}`, ""},
		"a renamed address listed as drift": {2, `{"errored":false,"resource_drift":[{"address":"a.b","previous_address":"a.a","change":{"actions":["no-op"]}}],` +
			`"resource_changes":[{"address":"a.b","previous_address":"a.a","change":{"actions":["no-op"]}}]}`, ""},
		"a renamed address": {2, `{"errored":false,"resource_changes":[{"address":"a.b","previous_address":"a.a","change":{"actions":["no-op"]}}]}`, ""},
	} {
		got, err := changesOf(c.exit, []byte(c.show))
		must(t, err)
		var said []string
		for _, g := range got {
			said = append(said, g.Address+" "+g.Action)
		}
		if strings.Join(said, ", ") != c.want {
			t.Errorf("%s: %q, want %q", name, said, c.want)
		}
	}
	if _, err := changesOf(1, []byte(`{"errored":false}`)); err == nil {
		t.Error("a plan that exited 1 has an answer")
	}
	if _, err := changesOf(2, []byte(`{"errored":false,"resource_drift":[{"change":{"actions":["update"]}}],"output_changes":{"x":{"actions":["update"]}}}`)); err == nil {
		t.Error("a resource that drifted without a name has an answer")
	}
}

// No form in which a program may print a secret leaves the run.
func TestCleanTextCutsEveryForm(t *testing.T) {
	r := &redactor{}
	pem := "-----BEGIN-----\nMIIFixtureLineOne0001\nMIIFixtureLineTwo0002\n-----END-----"
	r.add("sk/with+signs=\"q\"", pem, `sk<html>&"q"\end`)
	in := strings.Join([]string{`sk/with+signs="q"`, `sk/with+signs=\"q\"`, "sk%2Fwith%2Bsigns%3D%22q%22",
		base64.StdEncoding.EncodeToString([]byte(`sk/with+signs="q"`)), "MIIFixtureLineTwo0002 | x",
		`sk<html>&\"q\"\\end`, `sk\u003chtml\u003e\u0026\"q\"\\end`}, " ")
	out := r.cleanText(in)
	for _, left := range []string{"with", "MIIFix", "html", base64.StdEncoding.EncodeToString([]byte("sk/with"))[:8]} {
		if strings.Contains(out, left) {
			t.Errorf("%q is left in %q", left, out)
		}
	}
}
