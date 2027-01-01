// Package removal removes the order of a cloud bucket that still holds an
// object. It runs the unit module objectbucket with OpenTofu and the module's
// real providers, as the engine does, against a stand-in of the cloud and of
// OpenBao (cloud_test.go): a mocked provider answers every delete with yes and
// cannot show what stays behind when the cloud says no.
//
//	cd infra/providers/huawei/day2/objectbucket/tests/removal && go test ./...
//
// It needs tofu on the PATH and downloads the providers. No cloud is called.
package removal

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

const bucketName = "catalyst-t01-example-0123abcd-region-a-shop-media-54ac6b0b"

// order is one ObjectBucket's Workspace: the module, its state and its cloud.
type order struct {
	t       *testing.T
	cloud   *cloud
	dir     string
	secrets []string
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func write(t *testing.T, path, text string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

// former is main.tf as it was while the bucket held its own policy.
func former(t *testing.T, main string) string {
	t.Helper()
	cut := func(head string) {
		at := strings.Index(main, head)
		if at < 0 {
			t.Fatalf("main.tf has no %s", head)
		}
		end := strings.Index(main[at:], "\n}\n")
		main = main[:at] + main[at+end+3:]
	}
	cut(`resource "huaweicloud_obs_bucket" "this" {`)
	cut(`resource "huaweicloud_obs_bucket_policy" "this" {`)
	main = strings.Replace(main, "depends_on = [huaweicloud_obs_bucket_policy.this]", "", 1)
	return main + read(t, "testdata/former-bucket.tf.txt")
}

func newOrder(t *testing.T) *order {
	t.Helper()
	o := &order{t: t, cloud: newCloud(t), dir: t.TempDir()}
	o.module(false)

	// What the order must never touch: the credential the engine runs with, a
	// second key of that user, and the user, key and bucket of another order,
	// whose names begin alike.
	c := o.cloud
	c.users["user-platform"] = "platform"
	c.users["user-other"] = "catalyst-0123abcd-ob-54ac6b0bf94"
	c.keys["AK-PLATFORM"] = key{"user-platform", word(t)}
	c.keys["AK-PLATFORM-2"] = key{"user-platform", word(t)}
	c.keys["AK-OTHER"] = key{"user-other", word(t)}
	c.buckets[bucketName+"-other"] = &bucket{policy: `{"Statement":[{"Principal":{"ID":["domain/domain0:user/user-other"]}}]}`}
	o.secrets = append(o.secrets, c.keys["AK-PLATFORM"].secret)

	write(t, filepath.Join(o.dir, "token"), "stand-in")
	write(t, filepath.Join(o.dir, ".terraform.lock.hcl"), read(t, filepath.Join("..", "..", ".terraform.lock.hcl")))
	o.vars("e1")
	initTurn.Lock() // the orders share the downloaded providers
	defer initTurn.Unlock()
	if out, err := o.tofu(false, "init", "-backend=false", "-input=false", "-no-color"); err != nil {
		t.Fatalf("init: %v\n%s", err, out)
	}
	return o
}

// module lays the module down, as it is or as it was.
func (o *order) module(asFormer bool) {
	for _, f := range []string{"main.tf", "variables.tf", "versions.tf", "outputs.tf"} {
		text := read(o.t, filepath.Join("..", "..", f))
		if f == "main.tf" && asFormer {
			text = former(o.t, text)
		}
		write(o.t, filepath.Join(o.dir, f), text)
	}
}

func (o *order) vars(epoch string) {
	b, err := json.Marshal(map[string]any{
		"bucket_name": "shop-media", "binding_path": "mounted/data/shop/shared/binding-media/" + epoch,
		"region_code": "region-a", "name_prefix": "catalyst-t01-example-0123abcd", "deployment_id": "0123abcd45678901",
		"regions":           []any{map[string]any{"code": "region-a", "cloud_region": cloudRegion}},
		"huawei_access_key": "AK-PLATFORM", "huawei_secret_key": o.cloud.keys["AK-PLATFORM"].secret, "huawei_project_id": "project0",
		"cloud_api_domain": cloudDomain, "cloud_api_insecure_tls": "true",
		"openbao_token_file": filepath.Join(o.dir, "token"),
	})
	if err != nil {
		o.t.Fatal(err)
	}
	write(o.t, filepath.Join(o.dir, "order.auto.tfvars.json"), string(b))
}

// tofu runs one command and returns what it printed. A run that calls the
// cloud goes through the stand-in; no run may print a secret key.
func (o *order) tofu(cloudRun bool, args ...string) (string, error) {
	o.t.Helper()
	cmd := exec.Command("tofu", args...)
	cmd.Dir = o.dir
	cmd.Env = append(os.Environ(), "TF_PLUGIN_CACHE_DIR="+plugins, "CHECKPOINT_DISABLE=1", "TF_LOG=")
	if cloudRun {
		// The provider looks once for its credential's user at an address outside
		// the stand-in, and would wait a minute in retries for it.
		cmd.Env = append(cmd.Env, "HW_MAX_RETRIES=0", "HTTPS_PROXY="+o.cloud.proxy.URL, "https_proxy="+o.cloud.proxy.URL, "VAULT_ADDR="+o.cloud.bao.URL)
	}
	out, err := cmd.CombinedOutput()
	o.cloud.mu.Lock()
	for _, k := range o.cloud.keys {
		o.secrets = append(o.secrets, k.secret)
	}
	unknown := o.cloud.unknown
	o.cloud.mu.Unlock()
	for _, s := range o.secrets {
		if strings.Contains(string(out), s) {
			o.t.Fatalf("tofu %s printed a secret key", args[0])
		}
	}
	if len(unknown) > 0 {
		o.t.Fatalf("the stand-in cloud has no answer for %q:\n%s", unknown, out)
	}
	return string(out), err
}

func (o *order) apply() {
	o.t.Helper()
	if out, err := o.tofu(true, "apply", "-auto-approve", "-input=false", "-no-color"); err != nil {
		o.t.Fatalf("apply: %v\n%s", err, out)
	}
}

// remove ends the order and says whether the run succeeded.
func (o *order) remove() (string, bool) {
	o.t.Helper()
	out, err := o.tofu(true, "destroy", "-auto-approve", "-input=false", "-no-color")
	return out, err == nil
}

// binding is the order's key as the workload gets it, which works.
func (o *order) binding(epoch string) (ak, secret, user string) {
	o.t.Helper()
	b := o.cloud.bindings["shop/shared/binding-media/"+epoch]
	if b == nil || b["bucket"] != bucketName {
		o.t.Fatalf("no binding %s of the bucket", epoch)
	}
	ak, secret = b["access-key-id"], b["secret-access-key"]
	if err := o.cloud.put(ak, secret, bucketName, "an-object"); err != nil {
		o.t.Fatalf("the key of a standing order is refused: %v", err)
	}
	return ak, secret, o.cloud.keys[ak].user
}

// ended asserts the state after a removal that found an object: the key, its
// user and the binding are gone, the bucket and its object are there, a
// workload that still holds the key is refused, and nothing of others changed.
func (o *order) ended(ak, secret, user string) {
	o.t.Helper()
	c := o.cloud
	if _, ok := c.keys[ak]; ok {
		o.t.Errorf("the key of the ended order is still valid at the cloud")
	}
	if _, ok := c.users[user]; ok {
		o.t.Errorf("the user of the ended order is still at the cloud")
	}
	if len(c.bindings) != 0 {
		o.t.Errorf("a binding is still in OpenBao")
	}
	if b := c.buckets[bucketName]; b == nil || !slices.Equal(b.objects, []string{"an-object"}) {
		o.t.Errorf("the bucket or its object is gone")
	}
	if err := c.put(ak, secret, bucketName, "late"); err == nil || !strings.HasPrefix(err.Error(), "403") {
		o.t.Errorf("a workload with the ended key gets %v, want a refusal", err)
	}
	o.othersStand()
}

func (o *order) othersStand() {
	o.t.Helper()
	c := o.cloud
	for _, ak := range []string{"AK-PLATFORM", "AK-PLATFORM-2", "AK-OTHER"} {
		if k, ok := c.keys[ak]; !ok || c.users[k.user] == "" {
			o.t.Errorf("the key %s, which is not this order's, or its user is gone", ak)
		}
	}
	if b := c.buckets[bucketName+"-other"]; b == nil || b.policy == "" {
		o.t.Errorf("the bucket of another order or its grant is gone")
	}
}

func (o *order) deleted(want ...string) {
	o.t.Helper()
	got := o.cloud.taken()
	for i, call := range got {
		if i > 0 && strings.HasPrefix(call, "binding ") {
			o.t.Errorf("the binding is not the first that ends: %q", got)
		}
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		o.t.Errorf("the run deleted %q, want exactly %q", got, want)
	}
}

// refusedForObjects asserts that a run failed with the cloud's own word.
func (o *order) refusedForObjects(out string, ok bool) {
	o.t.Helper()
	if ok || !strings.Contains(out, "BucketNotEmpty") {
		o.t.Errorf("the removal of a bucket with an object does not fail with the cloud's word BucketNotEmpty (succeeded: %t):\n%s", ok, out)
	}
}

// emptied empties the bucket: the next run finishes the removal.
func (o *order) emptied() {
	o.t.Helper()
	o.cloud.change(func() { o.cloud.buckets[bucketName].objects = nil })
	if out, ok := o.remove(); !ok {
		o.t.Errorf("the removal does not finish once the bucket is empty:\n%s", out)
	}
	if o.cloud.buckets[bucketName] != nil {
		o.t.Errorf("the emptied bucket is still there")
	}
	o.othersStand()
}

var (
	plugins  string
	initTurn sync.Mutex
)

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "objectbucket-plugins")
	if err != nil {
		panic(err)
	}
	plugins = dir
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

// The proof of the row: the key and its user end with the order, the bucket
// and its object stay, a second removal ends the same, and once the bucket is
// emptied the removal finishes.
func TestTheKeyEndsWithTheOrderAndTheBucketStays(t *testing.T) {
	t.Parallel()
	o := newOrder(t)
	o.apply()
	ak, secret, user := o.binding("e1")

	out, ok := o.remove()
	o.refusedForObjects(out, ok)
	o.ended(ak, secret, user)
	o.deleted("binding shop/shared/binding-media/e1", "policy "+bucketName, "key "+ak, "user "+user, "bucket "+bucketName)

	out, ok = o.remove()
	o.refusedForObjects(out, ok)
	o.ended(ak, secret, user)
	o.deleted("bucket " + bucketName)

	o.emptied()
}

// An order that is renewed before its end keeps its key: only the binding
// moves to its new path.
func TestARenewedOrderKeepsItsKey(t *testing.T) {
	t.Parallel()
	o := newOrder(t)
	o.apply()
	ak, secret, user := o.binding("e1")

	o.vars("e2")
	o.apply()
	if ak2, secret2, user2 := o.binding("e2"); ak2 != ak || secret2 != secret || user2 != user {
		t.Errorf("the renewed order has another key or user")
	}
	o.deleted("binding shop/shared/binding-media/e1")
	o.othersStand()
}

// A key the cloud does not delete is reported with the cloud's words, never as
// ended, and the next run ends it.
func TestARefusedKeyDeleteIsReportedAndTriedAgain(t *testing.T) {
	t.Parallel()
	o := newOrder(t)
	o.apply()
	ak, secret, user := o.binding("e1")

	o.cloud.change(func() { o.cloud.keepKeys = true })
	out, ok := o.remove()
	if ok || !strings.Contains(out, "KeyHeldByTheCloud") {
		t.Errorf("the refused delete of the key is not reported with the cloud's words (succeeded: %t):\n%s", ok, out)
	}
	if _, there := o.cloud.keys[ak]; !there {
		t.Fatal("the stand-in did not keep the key")
	}
	o.cloud.change(func() { o.cloud.keepKeys = false })
	out, ok = o.remove()
	o.refusedForObjects(out, ok)
	o.ended(ak, secret, user)
}

// An order made while the bucket held its own policy: the module's change
// deletes nothing and keeps the grant, and the order then ends as a new one.
func TestAStandingOrderTakesTheChangeAndEndsAlike(t *testing.T) {
	t.Parallel()
	o := newOrder(t)
	o.module(true)
	o.apply()
	ak, secret, user := o.binding("e1")

	o.module(false)
	o.apply()
	o.deleted()
	if ak2, secret2, user2 := o.binding("e1"); ak2 != ak || secret2 != secret || user2 != user {
		t.Errorf("the change gave the standing order another key or user")
	}

	out, ok := o.remove()
	o.refusedForObjects(out, ok)
	o.ended(ak, secret, user)
	o.emptied()
}

// An order that was removed before the change: its key was still valid behind
// the bucket the cloud kept. The next run of the engine ends it.
func TestAnOrderRemovedBeforeTheChangeEndsItsKey(t *testing.T) {
	t.Parallel()
	o := newOrder(t)
	o.module(true)
	o.apply()
	ak, secret, user := o.binding("e1")
	out, ok := o.remove()
	o.refusedForObjects(out, ok)
	if _, there := o.cloud.keys[ak]; !there {
		t.Fatal("the former module ended the key: the fixture is not the former module")
	}

	o.module(false)
	out, ok = o.remove()
	o.refusedForObjects(out, ok)
	o.ended(ak, secret, user)
	o.emptied()
}
