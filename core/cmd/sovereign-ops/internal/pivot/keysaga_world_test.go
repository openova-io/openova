package pivot

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/bringup"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/bucket"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/cloudvalues"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
	"github.com/openova-io/openova/core/controllers/pkg/cloudkey"
)

// ckCloudKey is one key of the fake cloud. Its id is its access key.
type ckCloudKey struct {
	creds   map[string]string
	user    string
	off     bool
	made    time.Time
	used    time.Time // as the cloud reports it; zero is an empty answer
	unread  string
	noTrack bool // the cloud does not report the uses made in the test
}

// ckCloud is a cloud whose users make and end their own keys. It fails the
// test on a call that a verb may not have, and counts who signed what.
type ckCloud struct {
	w       *ckWorld
	keys    map[string]*ckCloudKey
	names   map[string]string // access key: the name the log gives it
	log     []string
	exit    map[string]int    // verb: the exit code instead of an answer, nothing done
	lost    map[string]bool   // verb: done, but the answer is lost
	idle    map[string]bool   // verb: answered as done, and nothing done
	slowEnd bool              // a deleted key is still accepted
	answer  string            // what the cloud answers to an ended key instead
	gone    map[string]bool   // the deleted keys
	badMake bool              // the answer of make names credentials of another key
	before  func(verb string) // runs before a call is answered
	address string            // the address of the identity service; none: it cannot be read
}

func (f *ckCloud) name(ak string) string {
	if n := f.names[ak]; n != "" {
		return n
	}
	return "?" + ak
}

func (f *ckCloud) run(_ context.Context, _ string, env []string, stdin []byte, args ...string) ([]byte, []byte, int, error) {
	w := f.w
	w.alive()
	w.envs = append(w.envs, env)
	if len(args) != 3 || args[1] != "--provider" || args[2] != "huawei" {
		w.t.Errorf("provider-identity %v: the arguments are the verb and --provider <pack>, nothing else", args)
	}
	verb := strings.TrimPrefix(args[0], "own-key-")
	if f.before != nil {
		f.before(verb)
	}
	var in struct {
		Credentials map[string]string
		KeyID       string
	}
	must(w.t, json.Unmarshal(stdin, &in))
	ak := in.Credentials["access_key"]
	entry := verb + " by " + f.name(ak)
	if in.KeyID != "" {
		entry = verb + " " + f.name(in.KeyID) + " by " + f.name(ak)
	}
	if verb == "address" { // No call to the cloud, so no use of the key either.
		if f.address == "" {
			return nil, []byte("the credentials hold no identity address"), 1, nil
		}
		return []byte(fmt.Sprintf(`{"address":%q}`, f.address)), nil, 0, nil
	}
	f.log = append(f.log, entry)
	if c := f.exit[verb]; c != 0 {
		return nil, []byte("no answer for " + in.Credentials["secret_key"]), c, nil
	}
	k := f.keys[ak]
	taken := k != nil && !k.off && k.creds["secret_key"] == in.Credentials["secret_key"]
	if taken && !k.noTrack {
		k.used = w.now.Truncate(time.Minute)
	}
	if verb == "probe" {
		if !taken && (!f.slowEnd || !f.gone[ak]) {
			return []byte(`{"accepted":false}`), nil, 3, nil
		}
		return []byte(`{"accepted":true}`), nil, 0, nil
	}
	if verb == "answer" {
		answer, ok := "200", taken || f.slowEnd && f.gone[ak]
		if !ok && f.answer != "" {
			answer = f.answer
		} else if !ok {
			answer = map[bool]string{true: "401 Gone", false: "403 Off"}[k == nil]
		}
		return []byte(fmt.Sprintf(`{"accepted":%v,"answer":%q}`, ok, answer)), nil, 0, nil
	}
	if !taken {
		return nil, []byte("the signature is refused"), codeSigner, nil
	}
	var out interface{}
	switch verb {
	case "inspect":
		type kj struct {
			KeyID          string `json:"keyId"`
			Active         bool   `json:"active"`
			CreatedAt      string `json:"createdAt"`
			LastUsedAt     string `json:"lastUsedAt,omitempty"`
			LastUsedUnread string `json:"lastUsedUnread,omitempty"`
		}
		ks := []kj{}
		for _, id := range sortedKeyIDs(f.keys) {
			o := f.keys[id]
			if o.user != k.user {
				continue
			}
			j := kj{KeyID: id, Active: !o.off, CreatedAt: o.made.Format(time.RFC3339), LastUsedUnread: o.unread}
			if !o.used.IsZero() {
				j.LastUsedAt = o.used.Format(time.RFC3339)
			}
			ks = append(ks, j)
		}
		out = map[string]interface{}{"user": k.user, "keys": ks}
	case "make":
		n := 0
		for _, o := range f.keys {
			if o.user == k.user {
				n++
			}
		}
		if n >= 2 {
			return nil, []byte("the user has two keys"), codeLimit, nil
		}
		creds := newKeyFix
		if f.keys[creds["access_key"]] != nil || f.names[creds["access_key"]] != "" {
			creds = key3Fix
		}
		id := creds["access_key"]
		f.names[id] = map[bool]string{true: "new", false: "third"}[id == newKeyFix["access_key"]]
		f.keys[id] = &ckCloudKey{creds: creds, user: k.user, made: w.now}
		if f.badMake {
			creds = map[string]string{"access_key": id}
		}
		out = map[string]interface{}{"identity": k.user, "keyId": id, "credentials": creds}
	case "disable", "enable", "delete":
		o := f.keys[in.KeyID]
		if o == nil || o.user != k.user {
			return nil, []byte("no such key"), codeNoKey, nil
		}
		if f.idle[verb] {
			return []byte("{}"), nil, 0, nil
		}
		if verb == "delete" {
			delete(f.keys, in.KeyID)
			f.gone[in.KeyID] = true
		} else {
			o.off = verb == "disable"
		}
		out = map[string]string{}
	default:
		w.t.Errorf("provider-identity %v must never run", args)
	}
	if verb != "inspect" {
		w.effect("cloud " + entry)
	}
	if f.lost[verb] {
		delete(f.lost, verb)
		return nil, []byte("the connection was reset"), 1, nil
	}
	b, _ := json.Marshal(out)
	return b, nil, 0, nil
}

func sortedKeyIDs(m map[string]*ckCloudKey) []string {
	names := map[string]string{}
	for k := range m {
		names[k] = ""
	}
	return sortedKeys(names)
}

// has names the keys of the cloud, each with "(off)" when switched off.
func (f *ckCloud) has() string {
	var out []string
	for _, id := range sortedKeyIDs(f.keys) {
		n := f.name(id)
		if f.keys[id].off {
			n += "(off)"
		}
		out = append(out, n)
	}
	sort.Strings(out)
	return strings.Join(out, " ")
}

// changes are the calls that changed something in the cloud, in order.
func (f *ckCloud) changes() string {
	var out []string
	for _, l := range f.log {
		if !strings.HasPrefix(l, "inspect") && !strings.HasPrefix(l, "probe") && !strings.HasPrefix(l, "answer") {
			out = append(out, l)
		}
	}
	return strings.Join(out, ", ")
}

// ckDead is the end of the process at one point of a run.
type ckDead struct{ after string }

// ckWorld is a Sovereign after its cutover, whose cloud lets a user replace its
// own key and whose object storage signs with that key, on a clock that moves.
type ckWorld struct {
	*world
	now       time.Time
	unchecked bool // the test broke a reader itself: whole is not held
	cloud     *ckCloud
	lf        *leaseFake
	opts      ckSeams
	req       int
	ev        []string
	code      int
	err       error

	failGet func(path string) bool
	failPut func(path string, data map[string]interface{}) bool
	paused  func(path string) // before a write reaches the store
	onPut   func(path string, data map[string]interface{})

	// die ends the process after the n-th effect; 0 never.
	die, effects int
	each         func(what string) // runs after every effect
	dead         bool
	diedAfter    string

	rolls    []string
	rollCode int
	noBackup string // region/folder of the backups that are not made
	broken   string // region/folder of the backups that are cut short
	// The nodes of a region in stuck do not take a new pair; those in held do,
	// and their K3s is not started again. failTries is the number of versions
	// whose unit fails in every region.
	stuck, held map[string]bool
	failTries   int
	versionsHad map[string]bool

	termDir string // one folder for every run: a folder each costs more than the run writes
}

var ckStart = time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)

func fpOf(creds map[string]string) string { return cloudkey.Fingerprint("huawei", creds) }

func newCkWorld(t *testing.T) *ckWorld {
	t.Helper()
	w, _, _ := newRotWorld(t, "supplied")
	c := &ckWorld{world: w, termDir: t.TempDir(), now: ckStart, lf: &leaseFake{t: t}, stuck: map[string]bool{}, held: map[string]bool{}, versionsHad: map[string]bool{}}
	c.cloud = &ckCloud{w: c, address: ckAddress, exit: map[string]int{}, lost: map[string]bool{}, idle: map[string]bool{}, gone: map[string]bool{},
		names: map[string]string{ownKeyFix["access_key"]: "first", bootKey["access_key"]: "boot"},
		keys:  map[string]*ckCloudKey{ownKeyFix["access_key"]: {creds: ownKeyFix, user: "u", made: ckStart.Add(-90 * 24 * time.Hour)}}}
	c.opts = ckSeams{rand: func() float64 { return 0 }, bucket: c.openBucket, roll: func(_ context.Context, args []string) (int, string, error) {
		c.alive()
		c.rolls = append(c.rolls, strings.Join(args, " "))
		return c.rollCode, "node a", nil
	}}
	c.mark(ownKeyFix, "false")
	must(t, w.put(context.Background(), w.ownPath(), map[string]interface{}{"credentials": ownKeyFix, "mode": "supplied", "origin": "creation", "shared": false, "fingerprint": fpOf(ownKeyFix)}))
	w.status()[KeyBootstrapSecretKeys] = `{"access_key":"huawei-ak","secret_key":"huawei-sk","project_id":"huawei-project-id"}`
	c.api("caller")
	w.up = map[string]*upRegion{}
	for _, id := range []string{selfFix, peerID} {
		u := newUpRegion(id, &c.now, &w.upLog)
		u.data[bringUpSecret]["huawei-ak"], u.data[bringUpSecret]["huawei-sk"] = ownKeyFix["access_key"], ownKeyFix["secret_key"]
		u.render()
		u.setSeed(ownKeyFix["access_key"], ownKeyFix["secret_key"])
		u.firstBoot = true // the nodes follow the ConfigMap, see nodes
		u.loaded = map[string]string{id + "-cp1": u.cpNodes[id+"-cp1"]}
		u.units = map[string]bool{"unit-a": true}
		w.up[id] = u
	}
	return c
}

// ckPackFiles are the parts of the pack a replacement reads: the credential's
// fields and the identity of its profile, and the lines of its module about the
// object storage. Every run reads them several times.
type ckPackFiles struct{ profile, storage string }

var huaweiPackOnce = sync.OnceValues(func() (ckPackFiles, error) {
	dir := filepath.Join("..", "..", "..", "..", "..", "infra", "providers", "huawei")
	b, err := os.ReadFile(filepath.Join(dir, "profile.yaml")) // #nosec G304 -- a file of the repository
	if err != nil {
		return ckPackFiles{}, err
	}
	var prof struct {
		Spec struct {
			Credentials interface{} `json:"credentials"`
			Identity    struct {
				OwnKey map[string]interface{} `json:"ownKey"`
			} `json:"identity"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal(b, &prof); err != nil {
		return ckPackFiles{}, err
	}
	if own := prof.Spec.Identity.OwnKey; own["api"] != "none" || own["measured"] != nil {
		return ckPackFiles{}, errors.New("the pack's ownKey changed")
	}
	prof.Spec.Identity.OwnKey["api"] = ckAPIPlace
	short, err := json.Marshal(prof)
	if err != nil {
		return ckPackFiles{}, err
	}
	b, err = os.ReadFile(filepath.Join(dir, "main.tf")) // #nosec G304 -- a file of the repository
	if err != nil {
		return ckPackFiles{}, err
	}
	var storage strings.Builder
	for line := range strings.Lines(string(b)) {
		if strings.Contains(line, "object_storage_") {
			storage.WriteString(line)
		}
	}
	return ckPackFiles{profile: string(short), storage: storage.String()}, nil
})

const ckAPIPlace = "the api of the test"

func huaweiPack(t *testing.T) ckPackFiles {
	t.Helper()
	p, err := huaweiPackOnce()
	must(t, err)
	return p
}

// ckAddress is the identity address of the cloud of the tests.
const ckAddress = "https://identity.example.test"

// ckRecord is a measurement as a profile records it; the cloud of the tests
// reports a use to the minute.
const ckRecord = `, measured: {version: 2, pack: "huawei", address: "` + ckAddress + `", day: "2026-12-01", caller: true, calls: [identity, machines, storage], offAnswer: "403 Off", deletedAnswer: "401 Gone", lastUseDelaySeconds: 14400, lastUseRoundingSeconds: 60}`

// api makes the pack say that a key replaces itself, or not.
func (c *ckWorld) api(api string) { c.pack(api, ckRecord) }

// unmeasured takes the measurement out of the pack.
func (c *ckWorld) unmeasured() { c.pack("caller", "") }

// pack writes the pack's profile with this api and this record of a measurement.
func (c *ckWorld) pack(api, record string) {
	p := huaweiPack(c.t)
	c.packs = map[string]map[string]string{"huawei": {"profile.yaml": strings.Replace(p.profile, ckAPIPlace+`"`, api+`"`+record, 1), "main.tf": p.storage}}
}

// mark writes the mark of a key into the Sovereign's variables.
func (c *ckWorld) mark(creds map[string]string, shared string) {
	v := c.cms["flux-system/sovereign-variables"]
	v["CLOUD_CREDENTIAL_SHARED"], v["CLOUD_CREDENTIAL_FINGERPRINT"] = shared, fpOf(creds)
}

// enter is the console's route: the owner's key at the place of the next one.
func (c *ckWorld) enter(creds map[string]string, shared bool) {
	c.kv[c.ownPath()+"-next"] = map[string]interface{}{"credentials": ckJSON(creds), "mode": "supplied", "origin": "owner", "shared": shared,
		"fingerprint": fpOf(creds), "storedAt": c.now.Format(time.RFC3339)}
	c.versions[c.ownPath()+"-next"]++
}

func ckJSON(m map[string]string) map[string]interface{} {
	out := map[string]interface{}{}
	for k, v := range m {
		out[k] = v
	}
	return out
}

// alive stops everything a dead process would still do.
func (c *ckWorld) alive() {
	if c.dead {
		panic(ckDead{})
	}
}

// effect is one thing the run did to the world outside its process.
func (c *ckWorld) effect(what string) {
	c.effects++
	if c.each != nil {
		c.each(what)
	}
	if c.effects == c.die {
		c.dead, c.diedAfter = true, what
		panic(ckDead{what})
	}
}

// The clock.

func (c *ckWorld) Now() time.Time { return c.now }

func (c *ckWorld) Sleep(_ context.Context, d time.Duration) error {
	c.alive()
	c.now = c.now.Add(d)
	c.sync()
	return nil
}

// sync is what goes on beside a run: the store's sync of the secret inputs and
// the units that change the etcd snapshots' pair on the nodes.
func (c *ckWorld) sync() {
	c.secrets[secretInputs][baseSecretKey], _ = c.kv[baseSecretPath][cloudvalues.Key].(string)
	for id, u := range c.up {
		v := u.config["version"]
		if v == "" {
			continue
		}
		c.versionsHad[v] = true
		if c.stuck[id] || len(c.versionsHad) <= c.failTries {
			continue
		}
		fp := c.pairOf(id)
		if len(v) != 16+1+8+1+2 && len(v) != 16+1+8+1+4 {
			c.t.Errorf("region %s: the version %s has another form", id, v)
		}
		if v[:16] != fp[:16] {
			// A run that ended between the pair and its version: the command
			// etcd-snapshot-key changes nothing on the node then and is retryable.
			continue
		}
		u.cpNodes[id+"-cp1"] = fp
		if !c.held[id] {
			u.loaded[id+"-cp1"] = fp
		}
	}
}

// The cluster, the store and the regions, each with its effects.

func (c *ckWorld) patchConfigMap(ctx context.Context, ns, name string, data map[string]string) error {
	c.alive()
	err := c.world.patchConfigMap(ctx, ns, name, data)
	c.effect("status")
	return err
}

func (c *ckWorld) get(ctx context.Context, path string) (map[string]interface{}, error) {
	c.alive()
	if c.failGet != nil && c.failGet(path) {
		return nil, ops.Transient(errors.New("GET " + path + ": HTTP 503 sealed"))
	}
	return c.world.get(ctx, path)
}

func (c *ckWorld) getVersion(ctx context.Context, path string) (map[string]interface{}, int, error) {
	rec, err := c.get(ctx, path)
	return rec, c.versions[path], err
}

func (c *ckWorld) put(ctx context.Context, path string, data map[string]interface{}) error {
	c.alive()
	if c.paused != nil {
		c.paused(path)
	}
	if c.failPut != nil && c.failPut(path, data) {
		return ops.Transient(errors.New("POST " + path + ": HTTP 503 sealed"))
	}
	if c.onPut != nil {
		c.onPut(path, data)
	}
	err := c.world.put(ctx, path, data)
	c.effect("store " + path)
	return err
}

func (c *ckWorld) putVersion(ctx context.Context, path string, data map[string]interface{}, version int) error {
	if c.paused != nil {
		c.paused(path)
	}
	if c.versions[path] != version {
		return errVersion
	}
	return c.put(ctx, path, data)
}

func (c *ckWorld) remove(ctx context.Context, path string) error {
	c.alive()
	if c.failPut != nil && c.failPut(path, nil) {
		return ops.Transient(errors.New("DELETE " + path + ": HTTP 403 permission denied"))
	}
	err := c.world.remove(ctx, path)
	c.effect("remove " + path)
	return err
}

type ckPeer struct{ c *ckWorld }

func (p ckPeer) get(ctx context.Context, path string) (map[string]interface{}, error) {
	return p.c.peer.get(ctx, path)
}

func (p ckPeer) put(ctx context.Context, path string, data map[string]interface{}) error {
	p.c.alive()
	err := p.c.peer.put(ctx, path, data)
	p.c.effect("peer " + path)
	return err
}

type ckAPI struct {
	*upRegion
	c *ckWorld
}

func (a ckAPI) Put(ctx context.Context, path string, body []byte) (int, []byte, error) {
	a.c.alive()
	code, out, err := a.upRegion.Put(ctx, path, body)
	a.served(path)
	a.c.effect(a.name + " put " + path)
	return code, out, err
}

func (a ckAPI) Post(ctx context.Context, path string, body []byte) (int, []byte, error) {
	a.c.alive()
	code, out, err := a.upRegion.Post(ctx, path, body)
	a.served(path)
	a.c.effect(a.name + " post " + path)
	return code, out, err
}

type ckLeases struct{ c *ckWorld }

func (l ckLeases) getLease(ctx context.Context, ns, name string) (*lease, error) {
	return l.c.lf.getLease(ctx, ns, name)
}

func (l ckLeases) putLease(ctx context.Context, ns, name string, v lease) (string, error) {
	if l.c.dead {
		return "", errors.New("the process is gone")
	}
	return l.c.lf.putLease(ctx, ns, name, v)
}

// The object storage: each region makes both backups every hour.

type ckBucket struct {
	c      *ckWorld
	region string
}

func (c *ckWorld) openBucket(_, _, name, ak, _ string) bucket.Reader {
	if k := c.cloud.keys[ak]; k == nil || k.off {
		c.t.Errorf("the bucket %s was read with a key the cloud refuses", name)
	}
	return ckBucket{c, strings.TrimPrefix(name, "bucket-")}
}

func (b ckBucket) List(_ context.Context, prefix string) ([]bucket.Object, error) {
	folder, _, _ := strings.Cut(prefix, "/")
	if prefix != folder+"/"+b.region+"/" {
		b.c.t.Errorf("listed %s in the bucket of region %s", prefix, b.region)
	}
	if b.c.noBackup == b.region+"/"+folder {
		return []bucket.Object{{Key: prefix + "old-1700000000", Modified: ckStart.Add(-time.Hour)}}, nil
	}
	var out []bucket.Object
	for at := b.c.now.Truncate(time.Hour).Add(-2 * time.Hour); !at.After(b.c.now); at = at.Add(time.Hour) {
		key := prefix + "etcd-snapshot-cp1-" + strconv.FormatInt(at.Unix(), 10)
		if folder == "openbao" {
			key = prefix + at.Format("20060102T150405Z") + ".snap"
		}
		out = append(out, bucket.Object{Key: key, Size: int64(len(wholeEtcd())), Modified: at.Add(time.Second)})
	}
	return out, nil
}

func (b ckBucket) Open(_ context.Context, key string) (io.ReadCloser, error) {
	folder, _, _ := strings.Cut(key, "/")
	body := wholeEtcd()
	if folder == "openbao" {
		body = wholeStore()
	}
	if b.c.broken == b.region+"/"+folder {
		body = body[:len(body)-7]
	}
	return io.NopCloser(bytes.NewReader(body)), nil
}

var wholeEtcd = sync.OnceValue(func() []byte {
	b := bytes.Repeat([]byte{7}, 1024)
	s := sha256.Sum256(b)
	return append(b, s[:]...)
})

var wholeStore = sync.OnceValue(func() []byte {
	var out bytes.Buffer
	z := gzip.NewWriter(&out)
	t := tar.NewWriter(z)
	add := func(name, body string) {
		_ = t.WriteHeader(&tar.Header{Name: name, Size: int64(len(body)), Mode: 0o600})
		_, _ = t.Write([]byte(body))
	}
	sums := ""
	for _, n := range []string{"meta.json", "state.bin"} {
		add(n, "body of "+n)
		s := sha256.Sum256([]byte("body of " + n))
		sums += hex.EncodeToString(s[:]) + "  " + n + "\n"
	}
	add("SHA256SUMS", sums)
	_, _ = t.Close(), z.Close()
	return out.Bytes()
})

// One run.

// slot is one scheduled run of the CronJob cloud-key-replacement.
func (c *ckWorld) slot() { c.req++; c.runAs(fmt.Sprintf("cloud-key-replacement-%d", c.req), true) }

// check is a run the owner asked for in the console.
func (c *ckWorld) check() { c.req++; c.runAs(fmt.Sprintf("%s%d", ckManual, c.req), true) }

// monthly is a run of the monthly rotation.
func (c *ckWorld) monthly() { c.req++; c.runAs(fmt.Sprintf("credential-rotation-%d", c.req), false) }

func (c *ckWorld) runAs(id string, first bool) {
	c.t.Helper()
	c.sync()
	c.tofuArgs, c.envs = nil, nil
	d := deps{cluster: c, tofu: tofuFake{c.world}, identity: c.cloud, git: c.git, leases: ckLeases{c}, identityBin: "provider-identity", lookPath: c.lookPath,
		now: func() time.Time { return c.now },
		peer: func(ctx context.Context, own store, self, id string) (store, string, error) {
			_, token, err := c.peerLogin(ctx, own, self, id)
			return ckPeer{c}, token, err
		},
		login: func(context.Context) (store, string, error) {
			c.alive()
			if c.hit("login") {
				return nil, "", ops.Transient(errors.New("POST auth/kubernetes/login: HTTP 503"))
			}
			return c, baoTokenFix, nil
		},
		bringUp: func(context.Context, store, kit) ([]bringup.Region, error) {
			return []bringup.Region{{Name: selfFix, API: ckAPI{c.up[selfFix], c}}, {Name: peerID, API: ckAPI{c.up[peerID], c}}}, nil
		}}
	o := rotateOpts{requestID: id, pod: "pod-1", first: first, interval: 30 * time.Second, deadline: 8 * time.Minute, clock: c, ckSeams: c.opts}
	if !first {
		o.nonce = "scheduled"
	}
	func() {
		defer func() {
			if r := recover(); r != nil {
				if _, ok := r.(ckDead); !ok {
					panic(r)
				}
				c.dead, c.die = false, 0
				c.ev, c.err = nil, errors.New("the process ended")
			}
		}()
		c.ev, c.err = rotate(context.Background(), c.cfg, d, o)
	}()
	var line bytes.Buffer
	c.code = ops.Finish(&line, filepath.Join(c.termDir, "termination-log"), "rotate-credential", c.ev, c.err)
	out := line.String() + jsonOf(c.status())
	for _, a := range append(append([][]string{}, c.tofuArgs...), c.envs...) {
		out += "\n" + strings.Join(a, " ")
	}
	c.noSecret(out, "the result line, the arguments, the environment and the status of a replacement")
	for _, k := range []map[string]string{newKeyFix, key3Fix} {
		if strings.Contains(out, k["access_key"]) || strings.Contains(out, k["secret_key"]) {
			c.t.Fatalf("a replacement gives out a key:\n%s", out)
		}
	}
	if !c.unchecked {
		c.whole()
	}
}

// whole holds the one promise of the replacement: after any run, however it
// ended, the key in use and the key of every reader is one the cloud accepts.
func (c *ckWorld) whole() {
	c.t.Helper()
	ok := func(ak string) bool { k := c.cloud.keys[ak]; return k != nil && !k.off }
	if ak := c.inUse(); !ok(ak) {
		c.t.Fatalf("the key in use, %s, is not one the cloud accepts (it has %s); after %q", c.cloud.name(ak), c.cloud.has(), c.diedAfter)
	}
	for id, u := range c.up {
		s := strings.Fields(u.storageOn())
		s = append(s, u.data[bringUpSecret]["huawei-ak"], u.data["kube-system/vpc-podcidr-route-reconciler-credentials"]["HW_AK"])
		for _, ak := range s {
			if !ok(ak) {
				c.t.Fatalf("region %s: a reader holds %s, which the cloud does not accept (it has %s); after %q", id, c.cloud.name(ak), c.cloud.has(), c.diedAfter)
			}
		}
		for _, mark := range []string{u.cpNodes[id+"-cp1"], u.loaded[id+"-cp1"]} {
			good := false
			for _, k := range c.cloud.keys {
				good = good || !k.off && pairMark(k.creds) == mark
			}
			if !good {
				c.t.Fatalf("region %s: the etcd snapshots sign with a key the cloud does not accept (it has %s); after %q", id, c.cloud.has(), c.diedAfter)
			}
		}
	}
}

func (c *ckWorld) inUse() string {
	var k struct{ Credentials map[string]string }
	_ = json.Unmarshal([]byte(jsonOf(c.kv[c.ownPath()])), &k)
	return k.Credentials["access_key"]
}

// until runs a slot every gap until cond holds, for at most max.
func (c *ckWorld) until(gap, max time.Duration, what string, cond func() bool) {
	c.t.Helper()
	for end := c.now.Add(max); ; {
		c.slot()
		if cond() {
			return
		}
		if !c.now.Before(end) {
			c.t.Fatalf("not %s after %s: state %q step %q notice %s error %q evidence %q; the cloud has %s, calls %v", what, max,
				c.state(), c.status()[ckKeyStep], c.status()[ckKeyNotice], c.status()[keyRotationError], c.ev, c.cloud.has(), tail(c.cloud.log, 12))
		}
		c.now = c.now.Add(gap)
	}
}

func tail(l []string, n int) []string {
	if len(l) > n {
		return l[len(l)-n:]
	}
	return l
}

func (c *ckWorld) state() string { return c.status()[ckKeyState] }

// saga is the record of the replacement in the store.
func (c *ckWorld) saga() ckSaga {
	var s ckSaga
	_ = json.Unmarshal([]byte(jsonOf(c.kv[c.ownPath()+"-minted"])), &s)
	return s
}

func (c *ckWorld) notice() string {
	var n ckNotice
	_ = json.Unmarshal([]byte(c.status()[ckKeyNotice]), &n)
	return n.Reason
}

// listed are the fingerprints in one list of the record of the shared keys.
func (c *ckWorld) listed(name string) string {
	var l []string
	_ = json.Unmarshal([]byte(jsonOf(c.kv[c.ownPath()+"-shared"][name])), &l)
	return strings.Join(l, " ")
}

// upTo runs until the step n is recorded as done.
func (c *ckWorld) upTo(n int) {
	c.t.Helper()
	gap := time.Hour
	if n >= 10 {
		gap = 5 * time.Hour
	}
	c.until(gap, 20*24*time.Hour, fmt.Sprintf("step %d", n), func() bool { return c.saga().Step >= n })
}

func (c *ckWorld) settled() {
	c.t.Helper()
	c.until(5*time.Hour, 20*24*time.Hour, "settled", func() bool { return c.state() == ckSettled })
	c.paired()
}

// paired holds the store of every region to the pair its version asks for.
func (c *ckWorld) paired() {
	c.t.Helper()
	for id := range c.up {
		c.pairedIn(id)
	}
}

func (c *ckWorld) pairedIn(id string) {
	c.t.Helper()
	if v := c.up[id].config["version"]; v != "" && v[:16] != c.pairOf(id)[:16] {
		c.t.Errorf("region %s: the version %s asks for a pair the region's store does not hold", id, v)
	}
}

// pairOf is the fingerprint of the pair in a region's store.
func (c *ckWorld) pairOf(id string) string {
	s := c.kv
	if id != selfFix {
		s = c.peer
	}
	pair := map[string]string{}
	for k, x := range s[cloudvalues.ReaderPath(snapReader)] {
		pair[k] = fmt.Sprint(x)
	}
	return bringup.Fingerprint(pair)
}

// served holds a write of the version to its order: the pair comes first.
func (a ckAPI) served(path string) {
	if strings.Contains(path, "/namespaces/"+snapNamespace+"/configmaps") {
		a.c.pairedIn(a.name)
	}
}
