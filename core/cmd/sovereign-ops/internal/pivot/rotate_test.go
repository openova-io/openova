package pivot

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/cloudvalues"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/rotation"
)

// newKeyFix is the key a rotation brings: the cloud mints it in mode minted,
// the owner writes it in mode supplied.
var newKeyFix = map[string]string{"access_key": "NEWAK7Q2M4X9ROTATED01", "secret_key": "new-sk/Rotated+Value=0009", "project_id": ownKeyFix["project_id"]}

// key3Fix is the key a later rotation mints, see mint3.
var key3Fix = map[string]string{"access_key": "K3AK5T8W2Z6THIRD0003", "secret_key": "k3-sk/Third+Value=0003", "project_id": ownKeyFix["project_id"]}

const secretInputs = "catalyst-infra/sovereign-base-secret-inputs"

// mint3 makes the cloud mint key-3 at the next rotate.
func mint3(w *world) {
	w.identity = jsonOf(map[string]interface{}{"identity": "sovereign-" + deployment, "keyId": "key-3", "credentials": key3Fix})
}

func keyID(b []byte) string {
	var k struct {
		KeyID string `json:"keyId"`
	}
	_ = json.Unmarshal(b, &k)
	return k.KeyID
}

// rotIdentity is provider-identity in a rotation: rotate answers w.identity,
// revoke exits revokeCode, probe prints probe and exits probeCode. valid is
// the keys the cloud takes.
type rotIdentity struct {
	w          *world
	calls      []string
	stdins     map[string][]byte
	revokeCode int
	probeCode  int
	probe      string
	planned    bool // a plan with the new key ran before the revoke
	valid      map[string]bool
	newProbes  []string // the access key of each probe of a new key
	refuseNew  bool     // the cloud refuses every new key
}

// keys is the valid keys, sorted.
func (f *rotIdentity) keys() string {
	var ks []string
	for k := range f.valid {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return strings.Join(ks, " ")
}

func (f *rotIdentity) run(_ context.Context, _ string, env []string, stdin []byte, args ...string) ([]byte, []byte, int, error) {
	w := f.w
	w.envs = append(w.envs, env)
	if len(args) > 0 && w.up != nil {
		// The bring-up drivers of every region, as the call finds them.
		var on []string
		for _, id := range []string{selfFix, peerID} {
			if u := w.up[id]; u != nil {
				on = append(on, u.on())
			}
		}
		w.upLog = append(w.upLog, args[0]+" ("+strings.Join(on, ",")+")")
	}
	if len(args) != 3 || args[1] != "--provider" || args[2] != "huawei" {
		w.t.Errorf("provider-identity %v: the arguments are the verb and --provider <pack>, nothing else", args)
	}
	if args[0] == "probe" {
		// The probe of the new key, before it is written anywhere: told apart
		// from verify-old-dead's by the old key the run keeps at -previous.
		creds := onlyKey(w.t, args[2], stdin)
		prev := w.kv[w.ownPath()+"-previous"]
		if prev["state"] != "stored" || jsonOf(prev["credentials"]) != jsonOf(creds) {
			f.newProbes = append(f.newProbes, creds["access_key"])
			if f.refuseNew {
				return []byte(`{"accepted":false}`), nil, 3, nil
			}
			return []byte(`{"accepted":true}`), nil, 0, nil
		}
	}
	f.calls = append(f.calls, args[0])
	f.stdins[args[0]] = stdin
	switch args[0] {
	case "rotate":
		f.valid[keyID([]byte(w.identity))] = true
		return []byte(w.identity), nil, 0, nil
	case "revoke":
		f.planned = bytes.Contains(w.planVars, []byte(newKeyFix["access_key"]))
		if f.revokeCode == 0 {
			delete(f.valid, keyID(stdin))
		}
		return nil, []byte("the cloud did not answer"), f.revokeCode, nil
	case "probe":
		return []byte(f.probe), nil, f.probeCode, nil
	}
	w.t.Errorf("provider-identity %v must never run", args)
	return nil, nil, 1, nil
}

// syncClock is the clock of the wait for the consumers: each sleep is a minute
// and the store's sync, which copies the secret inputs into the Secret unless
// stuck.
type syncClock struct {
	w      *world
	sleeps int
	stuck  bool
}

func (c *syncClock) Now() time.Time { return time.Date(2026, 12, 6, 9, c.sleeps, 0, 0, time.UTC) }

func (c *syncClock) Sleep(context.Context, time.Duration) error {
	c.sleeps++
	if !c.stuck {
		c.w.secrets[secretInputs][baseSecretKey], _ = c.w.kv[baseSecretPath][cloudvalues.Key].(string)
	}
	return nil
}

// newRotWorld is a Sovereign the ownership pivot finished: its own key in
// OpenBao, the base Workspace's inputs in OpenBao and in the Secret the store
// syncs.
func newRotWorld(t *testing.T, mode string) (*world, *rotIdentity, *syncClock) {
	t.Helper()
	w := newWorld(t, "huawei", mode)
	w.status()["pivot.base-commit"] = "done"
	rec := map[string]interface{}{"credentials": ownKeyFix, "mode": mode}
	if mode == "minted" {
		rec["keyId"] = "key-1"
	}
	must(t, w.put(context.Background(), w.ownPath(), rec))
	in := jsonOf(map[string]string{"huawei_access_key": ownKeyFix["access_key"], "huawei_secret_key": ownKeyFix["secret_key"], "admin_seed": seedFix})
	w.kv[baseSecretPath] = map[string]interface{}{cloudvalues.Key: in}
	w.cms[baseNamespace+"/"+inputsName] = map[string]string{plainInputsKey: `{"region":"me-east-215","cloud_api_domain":"cloud.example.test","cloud_api_insecure_tls":"true","regions":[{"code":"me-east-215-a","cloud_region":"cloud-region-1"}]}`}
	w.secrets = map[string]map[string]string{secretInputs: {baseSecretKey: in}}
	w.identity = jsonOf(map[string]interface{}{"identity": "sovereign-" + deployment, "keyId": "key-2", "credentials": newKeyFix})
	return w, &rotIdentity{w: w, stdins: map[string][]byte{}, probeCode: 3, valid: map[string]bool{"key-1": true}}, &syncClock{w: w}
}

// leaseFake is the API server's Lease: a write with a resourceVersion other
// than the Lease's, or a create of one that exists, is a conflict. onGet runs
// once after a read, hook before each write.
type leaseFake struct {
	t      *testing.T
	l      *lease
	rv     int
	puts   int
	writes []lease
	getErr error
	onGet  func()
	hook   func(f *leaseFake, l lease) error
}

func (f *leaseFake) getLease(_ context.Context, ns, name string) (*lease, error) {
	if ns != "catalyst" || name != rotationLease {
		f.t.Errorf("read the Lease %s/%s", ns, name)
	}
	if f.getErr != nil {
		return nil, f.getErr
	}
	var l *lease
	if f.l != nil {
		c := *f.l
		l = &c
	}
	if g := f.onGet; g != nil {
		f.onGet = nil
		g()
	}
	return l, nil
}

func (f *leaseFake) putLease(_ context.Context, ns, name string, l lease) (string, error) {
	f.puts++
	if ns != "catalyst" || name != rotationLease {
		f.t.Errorf("write the Lease %s/%s", ns, name)
	}
	if f.hook != nil {
		if err := f.hook(f, l); err != nil {
			return "", err
		}
	}
	if (f.l == nil) != (l.version == "") || (f.l != nil && f.l.version != l.version) {
		return "", errLeaseTaken
	}
	f.writes = append(f.writes, l)
	f.rv++
	l.version = strconv.Itoa(f.rv)
	f.l = &l
	return l.version, nil
}

// faultStore is OpenBao answering 503 to the reads and writes it is told to fail.
type faultStore struct {
	*world
	failGet func(path string) bool
	failPut func(path string, data map[string]interface{}) bool
}

func (s *faultStore) get(ctx context.Context, path string) (map[string]interface{}, error) {
	if s.failGet != nil && s.failGet(path) {
		return nil, errors.New("OpenBao GET secret/data/" + path + ": HTTP 503 sealed")
	}
	return s.world.get(ctx, path)
}

func (s *faultStore) put(ctx context.Context, path string, data map[string]interface{}) error {
	if s.failPut != nil && s.failPut(path, data) {
		return errors.New("OpenBao POST secret/data/" + path + ": HTTP 503 sealed")
	}
	return s.world.put(ctx, path, data)
}

// rotate runs rotate-credential once and fails the test when a key, old or
// new, is in what the run gives out.
func (w *world) rotate(id *rotIdentity, c *syncClock, requestID string) ([]string, int, error) {
	w.t.Helper()
	return w.rotateWith(id, c, requestID, &leaseFake{t: w.t}, nil)
}

// rotateWith is rotate with the Lease lf and OpenBao fs, the world when nil.
func (w *world) rotateWith(id *rotIdentity, c *syncClock, requestID string, lf *leaseFake, fs *faultStore) ([]string, int, error) {
	w.t.Helper()
	var kv store = w
	if fs != nil {
		kv = fs
	}
	d := deps{cluster: w, tofu: tofuFake{w}, identity: id, git: w.git, peer: w.peerLogin, leases: lf,
		login: func(context.Context) (store, string, error) {
			w.logins++
			return kv, baoTokenFix, nil
		}, bringUp: w.upRegions(&w.upLog)}
	// The pivot recorded the keys of the bootstrap Secret, which the bring-up
	// stages of a rotation write.
	if _, ok := w.status()[KeyBootstrapSecretKeys]; !ok {
		w.status()[KeyBootstrapSecretKeys] = `{"access_key":"huawei-ak","secret_key":"huawei-sk","project_id":"huawei-project-id"}`
	}
	if w.upFrozen != "" {
		for _, r := range []string{selfFix, peerID} {
			_, _ = w.upRegions(&w.upLog)(context.Background(), nil, kit{self: selfFix, regions: []string{selfFix, peerID}})
			w.up[r].frozen = w.up[r].name == w.upFrozen
		}
	}
	d.now = func() time.Time { return time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC) }
	d.identityBin, d.lookPath = "provider-identity", w.lookPath
	ev, err := rotate(context.Background(), w.cfg, d, rotateOpts{nonce: "20261206t090000z", requestID: requestID, pod: "pod-1",
		interval: 30 * time.Second, deadline: 70 * time.Minute, clock: c})
	var line bytes.Buffer
	code := ops.Finish(&line, filepath.Join(w.t.TempDir(), "termination-log"), "rotate-credential", ev, err)
	out := line.String()
	for _, a := range append(append([][]string{}, w.tofuArgs...), w.envs...) {
		out += "\n" + strings.Join(a, " ")
	}
	out += "\n" + jsonOf(w.status())
	w.noSecret(out, "the result line, the arguments, the environment and the status of a rotation")
	for _, s := range []string{newKeyFix["access_key"], newKeyFix["secret_key"], key3Fix["access_key"], key3Fix["secret_key"]} {
		if strings.Contains(out, s) {
			w.t.Fatalf("a rotation gives out the new key:\n%s", out)
		}
	}
	return ev, code, err
}

// creds is the credentials of the record at path.
func (w *world) creds(path string) string {
	return jsonOf(w.kv[path]["credentials"])
}

func jsonOf(v interface{}) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// TestRotate: a rotation stores the new key, waits for the Secret, plans the
// base Workspace with it and only then revokes the old key and checks the cloud
// rejects it; each stage that cannot go on stops the run before the next one.
func TestRotate(t *testing.T) {
	for _, c := range []struct {
		name  string
		setup func(w *world, id *rotIdentity, c *syncClock)
		code  int
		calls string
		err   string
		check func(t *testing.T, w *world, id *rotIdentity)
	}{
		{name: "a minted key replaces the old one", calls: "rotate revoke probe",
			check: func(t *testing.T, w *world, id *rotIdentity) {
				if !id.planned {
					t.Errorf("the old key was revoked before a plan with the new key")
				}
				if w.creds(w.ownPath()) != jsonOf(newKeyFix) || w.kv[w.ownPath()]["keyId"] != "key-2" {
					t.Errorf("the own key is %v", w.kv[w.ownPath()])
				}
				if p := w.kv[w.ownPath()+"-previous"]; p["state"] != "done" || p["requestId"] != "credential-rotation-a" || p["credentials"] != nil {
					t.Errorf("the record of the old key is %v", p)
				}
				if s, _ := w.kv[baseSecretPath][cloudvalues.Key].(string); !strings.Contains(s, newKeyFix["secret_key"]) || strings.Contains(s, ownKeyFix["secret_key"]) || !strings.Contains(s, seedFix) {
					t.Errorf("the secret inputs do not carry the new key alone")
				}
				for _, st := range []map[string]map[string]interface{}{w.kv, w.peer} {
					if !strings.Contains(jsonOf(st[cloudvalues.ReaderPath("machine-ops/cloud-credential")]), newKeyFix["secret_key"]) {
						t.Errorf("a region's reader does not carry the new key")
					}
				}
				var revoke, rot map[string]interface{}
				must(t, json.Unmarshal(id.stdins["revoke"], &revoke))
				must(t, json.Unmarshal(id.stdins["rotate"], &rot))
				if revoke["keyId"] != "key-1" || jsonOf(revoke["credentials"]) != jsonOf(newKeyFix) || rot["requestId"] != "rotate-credential-credential-rotation-a" {
					t.Errorf("revoke read keyId %v, rotate read requestId %v", revoke["keyId"], rot["requestId"])
				}
				if !bytes.Contains(id.stdins["probe"], []byte(ownKeyFix["access_key"])) {
					t.Errorf("the probe did not try the old key")
				}
				if w.status()[keyRotationSucceededAt] != "2026-12-06T09:00:00Z" {
					t.Errorf("the status is %v", w.status())
				}
			}},
		{name: "a refused plan keeps the old key", setup: func(w *world, _ *rotIdentity, _ *syncClock) { w.planExit = 1 },
			code: 1, calls: "rotate", err: "verify-new: the plan of the base Workspace with the new key",
			check: func(t *testing.T, w *world, _ *rotIdentity) {
				if p := w.kv[w.ownPath()+"-previous"]; p["state"] != "stored" || w.creds(w.ownPath()+"-previous") != jsonOf(ownKeyFix) {
					t.Errorf("the old key is not kept: %v", p["state"])
				}
			}},
		{name: "the cloud still takes the old key", setup: func(_ *world, id *rotIdentity, _ *syncClock) { id.probeCode, id.probe = 0, `{"accepted":true}` },
			code: 75, calls: "rotate revoke probe", err: "OldCredentialStillValid"},
		{name: "the cloud rejects the old key by verdict", setup: func(_ *world, id *rotIdentity, _ *syncClock) { id.probeCode, id.probe = 0, `{"accepted":false}` },
			calls: "rotate revoke probe"},
		{name: "a probe without a verdict is unknown", setup: func(_ *world, id *rotIdentity, _ *syncClock) { id.probeCode = 0 },
			code: 75, calls: "rotate revoke probe", err: "is unknown"},
		{name: "a failed revoke is retried", setup: func(_ *world, id *rotIdentity, _ *syncClock) { id.revokeCode = 1 },
			code: 75, calls: "rotate revoke", err: "revoke exited 1"},
		{name: "a pack that cannot revoke", setup: func(_ *world, id *rotIdentity, _ *syncClock) { id.revokeCode = 4 },
			code: 1, calls: "rotate revoke", err: "cannot revoke"},
		{name: "a probe the pack cannot do", setup: func(_ *world, id *rotIdentity, _ *syncClock) { id.probeCode = 4 },
			code: 1, calls: "rotate revoke probe", err: "cannot probe"},
		{name: "the Secret never carries the new key", setup: func(_ *world, _ *rotIdentity, c *syncClock) { c.stuck = true },
			code: 75, calls: "rotate", err: "propagate",
			check: func(t *testing.T, w *world, _ *rotIdentity) {
				if w.planVars != nil {
					t.Errorf("a plan ran before the Secret carried the new key")
				}
			}},
		{name: "the base Workspace is not committed", setup: func(w *world, _ *rotIdentity, _ *syncClock) { delete(w.status(), "pivot.base-commit") },
			code: 75, err: "has not committed"},
		{name: "a key id the cloud gave before", setup: func(w *world, _ *rotIdentity, _ *syncClock) {
			w.identity = jsonOf(map[string]interface{}{"keyId": "key-1", "credentials": newKeyFix})
		}, code: 1, calls: "rotate", err: "no new key id"},
		{name: "the same key again", setup: func(w *world, _ *rotIdentity, _ *syncClock) {
			w.identity = jsonOf(map[string]interface{}{"keyId": "key-2", "credentials": ownKeyFix})
		}, code: 1, calls: "rotate", err: "it is the key in use"},
		{name: "a key in the plain inputs", setup: func(w *world, _ *rotIdentity, _ *syncClock) {
			w.cms[baseNamespace+"/"+inputsName][plainInputsKey] = `{"huawei_access_key":"` + ownKeyFix["access_key"] + `"}`
		}, code: 1, calls: "rotate", err: "hold the credential access_key",
			check: func(t *testing.T, w *world, _ *rotIdentity) {
				if w.creds(w.ownPath()) != jsonOf(ownKeyFix) {
					t.Errorf("the own key changed")
				}
			}},
		{name: "plain inputs without the value", setup: func(w *world, _ *rotIdentity, _ *syncClock) {
			delete(w.cms[baseNamespace+"/"+inputsName], plainInputsKey)
		}, code: 1, calls: "", err: "has no value " + plainInputsKey},
		{name: "secret inputs without the key", setup: func(w *world, _ *rotIdentity, _ *syncClock) {
			w.kv[baseSecretPath][cloudvalues.Key] = `{"admin_seed":"` + seedFix + `"}`
		}, code: 1, calls: "rotate", err: "hold neither"},
		{name: "an own key without a key id", setup: func(w *world, _ *rotIdentity, _ *syncClock) { delete(w.kv[w.ownPath()], "keyId") },
			code: 1, err: "has no keyId"},
		{name: "no own key", setup: func(w *world, _ *rotIdentity, _ *syncClock) { delete(w.kv, w.ownPath()) },
			code: 1, err: "holds no own key"},
	} {
		t.Run(c.name, func(t *testing.T) {
			w, id, clock := newRotWorld(t, "minted")
			if c.setup != nil {
				c.setup(w, id, clock)
			}
			_, code, err := w.rotate(id, clock, "credential-rotation-a")
			if code != c.code || strings.Join(id.calls, " ") != c.calls || (c.err == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), c.err)) {
				t.Fatalf("exit code %d, calls %q, error %v; want %d, %q, %q", code, id.calls, err, c.code, c.calls, c.err)
			}
			if c.err != "" && !strings.Contains(w.status()[keyRotationError], c.err) {
				t.Errorf("the status holds the error %q", w.status()[keyRotationError])
			}
			if c.check != nil {
				c.check(t, w, id)
			}
		})
	}
}

// TestRotateRerun: a request after one stopped between storing and revoking
// resumes it without a new key (a finished request: TestRotateRequestOnce).
func TestRotateRerun(t *testing.T) {
	w, id, clock := newRotWorld(t, "minted")
	w.planExit = 1
	if _, code, _ := w.rotate(id, clock, "credential-rotation-a"); code != 1 {
		t.Fatalf("the plan was not refused")
	}
	w.planExit = 0
	ev, code, err := w.rotate(id, clock, "credential-rotation-b")
	if code != 0 || strings.Join(id.calls, " ") != "rotate revoke probe" || !strings.Contains(strings.Join(ev, "\n"), "resumes the rotation of request credential-rotation-a") {
		t.Fatalf("the resume: %v, %v, calls %v", ev, err, id.calls)
	}
	var revoke map[string]interface{}
	must(t, json.Unmarshal(id.stdins["revoke"], &revoke))
	if revoke["keyId"] != "key-1" || w.creds(w.ownPath()) != jsonOf(newKeyFix) || w.status()[keyRotationError] != "" {
		t.Fatalf("the resume revoked %v; the own key is %s", revoke["keyId"], w.creds(w.ownPath()))
	}
}

// TestRotateRequestOnce: a finished request never rotates again, also when a
// later request finished in between and the Job of the first is created anew.
func TestRotateRequestOnce(t *testing.T) {
	again := func(t *testing.T, w *world, id *rotIdentity, clock *syncClock, key string) {
		t.Helper()
		id.calls = nil
		delete(w.status(), keyRotationSucceededAt)
		lf := &leaseFake{t: t}
		ev, code, err := w.rotateWith(id, clock, "credential-rotation-a", lf, nil)
		if code != 0 || err != nil || len(id.calls) != 0 || lf.puts != 0 || !strings.Contains(strings.Join(ev, "\n"), "rotation credential-rotation-a finished before") ||
			w.kv[w.ownPath()]["keyId"] != key || w.status()[keyRotationSucceededAt] != "" {
			t.Fatalf("the Job of A again: %v, %v, calls %v, %d Lease writes, own key %v", ev, err, id.calls, lf.puts, w.kv[w.ownPath()]["keyId"])
		}
	}
	t.Run("A finished, then B", func(t *testing.T) {
		w, id, clock := newRotWorld(t, "minted")
		if _, code, _ := w.rotate(id, clock, "credential-rotation-a"); code != 0 {
			t.Fatalf("A failed")
		}
		mint3(w)
		if ev, code, err := w.rotate(id, clock, "credential-rotation-b"); code != 0 || strings.Contains(strings.Join(ev, "\n"), "that a run minted") || id.keys() != "key-3" {
			t.Fatalf("B: %v, %v, valid keys %s", ev, err, id.keys())
		}
		again(t, w, id, clock, "key-3")
	})
	stopA := func(t *testing.T) (*world, *rotIdentity, *syncClock) {
		w, id, clock := newRotWorld(t, "minted")
		w.planExit = 1
		if _, code, _ := w.rotate(id, clock, "credential-rotation-a"); code != 1 {
			t.Fatalf("the plan was not refused")
		}
		w.planExit = 0
		return w, id, clock
	}
	t.Run("B resumed A", func(t *testing.T) {
		w, id, clock := stopA(t)
		if _, code, _ := w.rotate(id, clock, "credential-rotation-b"); code != 0 {
			t.Fatalf("B failed")
		}
		again(t, w, id, clock, "key-2")
	})
	t.Run("a record names a request that is not a Job", func(t *testing.T) {
		w, id, clock := newRotWorld(t, "minted")
		must(t, w.put(context.Background(), w.ownPath()+"-previous", map[string]interface{}{"state": "stored", "requestId": "../x", "credentials": ownKeyFix}))
		if _, code, err := w.rotate(id, clock, "credential-rotation-b"); code != 1 || err == nil || !strings.Contains(err.Error(), `the request id "../x" is not the name of a Job`) || len(id.calls) != 0 {
			t.Fatalf("exit code %d, %v, calls %v", code, err, id.calls)
		}
	})
	t.Run("B resumed A and could not mark the old key done", func(t *testing.T) {
		w, id, clock := stopA(t)
		fs := &faultStore{world: w, failPut: func(p string, d map[string]interface{}) bool {
			return p == w.ownPath()+"-previous" && d["state"] == "done"
		}}
		if _, _, err := w.rotateWith(id, clock, "credential-rotation-b", &leaseFake{t: t}, fs); err == nil || !strings.Contains(err.Error(), "mark the rotation done") {
			t.Fatalf("B: %v", err)
		}
		mint3(w)
		ev, code, err := w.rotate(id, clock, "credential-rotation-c")
		if code != 0 || strings.Contains(strings.Join(ev, "\n"), "resumes") || strings.Join(id.calls, " ") != "rotate revoke probe rotate revoke probe" || id.keys() != "key-3" {
			t.Fatalf("C: %v, %v, calls %v, valid keys %s", ev, err, id.calls, id.keys())
		}
	})
}

// TestRotateLock: one rotation at a time. A run that finds the Lease held
// changes nothing and names the holder; a run that lost the Lease stops before
// its next stage; the end of a run frees the Lease.
func TestRotateLock(t *testing.T) {
	at := func(h, m int) time.Time { return time.Date(2026, 12, 6, h, m, 0, 0, time.UTC) }
	other := lease{holder: "credential-rotation-b/pod-2", version: "7", renew: at(8, 50), seconds: 6000}
	taken := errors.New("POST: HTTP 403 forbidden")
	for _, c := range []struct {
		name  string
		setup func(w *world, lf *leaseFake, id *rotIdentity, clock *syncClock)
		code  int
		calls string
		err   string
		puts  int
		quiet bool // the run records nothing in the status
		check func(t *testing.T, w *world, lf *leaseFake, ev string)
	}{
		{name: "held by another run", setup: func(_ *world, lf *leaseFake, _ *rotIdentity, _ *syncClock) { l := other; lf.l = &l },
			code: 75, err: "the rotation credential-rotation-b/pod-2 holds the Lease catalyst/credential-rotation until 2026-12-06T10:30:00Z", quiet: true},
		{name: "held without a renew time", setup: func(_ *world, lf *leaseFake, _ *rotIdentity, _ *syncClock) {
			lf.l = &lease{holder: other.holder, version: "7"}
		},
			code: 75, err: "holds the Lease", quiet: true},
		{name: "expired", setup: func(_ *world, lf *leaseFake, _ *rotIdentity, _ *syncClock) { l := other; l.renew = at(7, 0); lf.l = &l },
			calls: "rotate revoke probe", puts: 8, check: func(t *testing.T, _ *world, lf *leaseFake, _ string) {
				if lf.writes[0] != (lease{holder: "credential-rotation-a/pod-1", version: "7", renew: at(9, 0), seconds: 6000}) || lf.l.holder != "" {
					t.Errorf("the first write %+v, the Lease at the end %+v", lf.writes[0], lf.l)
				}
			}},
		{name: "two runs at once", setup: func(w *world, lf *leaseFake, id *rotIdentity, clock *syncClock) {
			lf.onGet = func() {
				if _, code, _ := w.rotateWith(id, clock, "credential-rotation-b", lf, nil); code != 0 {
					w.t.Errorf("B failed")
				}
			}
		}, code: 75, calls: "rotate revoke probe", err: "another run took the Lease catalyst/credential-rotation", puts: 9, quiet: true,
			check: func(t *testing.T, w *world, _ *leaseFake, _ string) {
				if w.kv[w.ownPath()]["keyId"] != "key-2" {
					t.Errorf("the own key is %v", w.kv[w.ownPath()]["keyId"])
				}
			}},
		{name: "finished while it waited for the Lease", setup: func(w *world, lf *leaseFake, _ *rotIdentity, _ *syncClock) {
			lf.onGet = func() {
				must(w.t, w.put(context.Background(), w.ownPath()+"-requests/credential-rotation-a", map[string]interface{}{"state": "done"}))
			}
		}, puts: 2, quiet: true, check: func(t *testing.T, w *world, lf *leaseFake, ev string) {
			if !strings.Contains(ev, "finished before") || lf.l.holder != "" || w.status()[keyRotationSucceededAt] != "" {
				t.Errorf("%s; the Lease %+v; the status %v", ev, lf.l, w.status())
			}
		}},
		{name: "another run took the Lease", setup: func(_ *world, lf *leaseFake, _ *rotIdentity, _ *syncClock) {
			lf.hook = func(f *leaseFake, _ lease) error {
				if len(f.writes) == 2 {
					f.l = &lease{holder: other.holder, version: "99", renew: other.renew, seconds: other.seconds}
				}
				return nil
			}
		}, code: 75, calls: "rotate", err: "another run took the Lease", puts: 3, check: func(t *testing.T, w *world, lf *leaseFake, ev string) {
			if strings.Contains(ev, "not freed") || lf.l.holder != other.holder || w.kv[w.ownPath()+"-minted"]["state"] != "minted" {
				t.Errorf("%s; the Lease %+v; the minted key %v", ev, lf.l, w.kv[w.ownPath()+"-minted"])
			}
		}},
		{name: "the Lease is not freed", setup: func(_ *world, lf *leaseFake, _ *rotIdentity, _ *syncClock) {
			lf.hook = func(_ *leaseFake, l lease) error {
				if l.holder == "" {
					return taken
				}
				return nil
			}
		}, calls: "rotate revoke probe", puts: 8, check: func(t *testing.T, _ *world, _ *leaseFake, ev string) {
			if !strings.Contains(ev, "the Lease catalyst/credential-rotation was not freed") {
				t.Errorf("%s", ev)
			}
		}},
		{name: "the Lease cannot be read", setup: func(_ *world, lf *leaseFake, _ *rotIdentity, _ *syncClock) { lf.getErr = taken },
			code: 1, err: "read the Lease catalyst/credential-rotation", quiet: true},
		{name: "the Lease cannot be written", setup: func(_ *world, lf *leaseFake, _ *rotIdentity, _ *syncClock) {
			lf.hook = func(*leaseFake, lease) error { return taken }
		},
			code: 1, err: "write the Lease catalyst/credential-rotation", puts: 1, quiet: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			w, id, clock := newRotWorld(t, "minted")
			lf := &leaseFake{t: t}
			c.setup(w, lf, id, clock)
			ev, code, err := w.rotateWith(id, clock, "credential-rotation-a", lf, nil)
			if code != c.code || strings.Join(id.calls, " ") != c.calls || (c.err == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), c.err)) || lf.puts != c.puts {
				t.Fatalf("exit code %d, calls %q, error %v, %d Lease writes; want %d, %q, %q, %d", code, id.calls, err, lf.puts, c.code, c.calls, c.err, c.puts)
			}
			if (c.quiet && w.status()[keyRotationError] != "") || (c.calls == "" && w.kv[w.ownPath()]["keyId"] != "key-1") {
				t.Errorf("the status %v, the own key %v", w.status(), w.kv[w.ownPath()]["keyId"])
			}
			if c.check != nil {
				c.check(t, w, lf, strings.Join(ev, "\n"))
			}
		})
	}
}

// TestRotateMintedKeyNeverLost: a run that stops after the cloud minted a key
// leaves the key's id on record; the next run revokes the key or adopts it.
func TestRotateMintedKeyNeverLost(t *testing.T) {
	for _, c := range []struct {
		name   string
		fail   [2]string // the record and the state whose write fails in the first run
		revoke [2]int    // the exit code of revoke in each run
		code   [2]int
		err    [2]string
		ev     string // in the evidence of the second run
		calls  string
		keys   string // valid at the end
		minted string // the state of the record at the end
	}{
		{name: "it stopped before keeping the old key", fail: [2]string{"-previous", "stored"},
			code: [2]int{1, 0}, err: [2]string{"keep the old key at", ""}, ev: "revoked the key key-2 that a run minted and never stored",
			calls: "rotate revoke rotate revoke probe", keys: "key-3", minted: "stored"},
		{name: "it stopped after storing the new key", fail: [2]string{"-minted", "stored"},
			code: [2]int{1, 0}, err: [2]string{"record the minted key key-2 as stored", ""}, ev: "adopted the key key-2 that a run minted and stored",
			calls: "rotate revoke probe", keys: "key-2", minted: "stored"},
		{name: "the record of the minted key failed", fail: [2]string{"-minted", "minted"},
			code: [2]int{1, 0}, err: [2]string{"; the key is revoked", ""}, calls: "rotate revoke rotate revoke probe", keys: "key-3", minted: "stored"},
		{name: "the record and the revoke of the minted key failed", fail: [2]string{"-minted", "minted"},
			revoke: [2]int{1, 0}, code: [2]int{1, 0}, err: [2]string{"the key key-2 stays valid until a person revokes it", ""},
			calls: "rotate revoke rotate revoke probe", keys: "key-2 key-3", minted: "stored"},
		{name: "the revoke of the minted key fails", fail: [2]string{"-previous", "stored"},
			revoke: [2]int{0, 1}, code: [2]int{1, 75}, err: [2]string{"keep the old key at", "revoke the key key-2 a run minted and never stored"},
			calls: "rotate revoke", keys: "key-1 key-2", minted: "minted"},
	} {
		t.Run(c.name, func(t *testing.T) {
			w, id, clock := newRotWorld(t, "minted")
			var ev []string
			for i, req := range []string{"credential-rotation-a", "credential-rotation-b"} {
				fs := &faultStore{world: w}
				if i == 0 {
					fs.failPut = func(p string, d map[string]interface{}) bool {
						return p == w.ownPath()+c.fail[0] && d["state"] == c.fail[1]
					}
				}
				id.revokeCode = c.revoke[i]
				var code int
				var err error
				ev, code, err = w.rotateWith(id, clock, req, &leaseFake{t: t}, fs)
				if code != c.code[i] || (c.err[i] == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), c.err[i])) {
					t.Fatalf("run %d: exit code %d, %v; want %d, %q", i+1, code, err, c.code[i], c.err[i])
				}
				mint3(w)
			}
			if !strings.Contains(strings.Join(ev, "\n"), c.ev) || strings.Join(id.calls, " ") != c.calls || id.keys() != c.keys || w.kv[w.ownPath()+"-minted"]["state"] != c.minted {
				t.Fatalf("%v; calls %q, valid keys %q, the minted record %v", ev, id.calls, id.keys(), w.kv[w.ownPath()+"-minted"])
			}
		})
	}
	for _, sfx := range []string{"-minted", "-requests/credential-rotation-a"} {
		w, id, clock := newRotWorld(t, "minted")
		fs := &faultStore{world: w, failGet: func(p string) bool { return p == w.ownPath()+sfx }}
		if _, code, err := w.rotateWith(id, clock, "credential-rotation-a", &leaseFake{t: t}, fs); code != 1 || err == nil || !strings.Contains(err.Error(), "read secret/"+w.ownPath()+sfx+": OpenBao GET") || len(id.calls) != 0 {
			t.Errorf("a failed read of %s: exit code %d, %v, calls %v", sfx, code, err, id.calls)
		}
	}
}

// TestLeaseAPI: the Lease through the API server. A missing Lease has no
// holder, a write names the version it read, a conflict is errLeaseTaken and
// an answer that is not a Lease is transient.
func TestLeaseAPI(t *testing.T) {
	type answer struct {
		code int
		body string
	}
	var queue []answer
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = append(got, r.Method+" "+r.URL.Path+" "+string(b))
		rw.WriteHeader(queue[0].code)
		_, _ = io.WriteString(rw, queue[0].body)
	}))
	defer srv.Close()
	a := &apiServer{base: srv.URL, token: "t", client: srv.Client()}
	if rotateDeps(config{}, a, http.DefaultClient, "tofu", "provider-identity", t.TempDir()).leases != leases(a) {
		t.Errorf("the rotation does not take its Lease from the API server")
	}
	ctx, plain := context.Background(), errors.New("not transient")
	path := "/apis/coordination.k8s.io/v1/namespaces/catalyst/leases"
	full := `{"metadata":{"name":"credential-rotation","resourceVersion":"5"},"spec":{"holderIdentity":"r/p","leaseDurationSeconds":6000,"renewTime":"2026-12-06T09:00:00.000000Z"}}`
	at9 := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)
	is := func(err, want error) bool {
		return (want == nil) == (err == nil) && (want != ops.ErrTransient || errors.Is(err, ops.ErrTransient)) && (want != plain || !errors.Is(err, ops.ErrTransient)) &&
			(want != errLeaseTaken || errors.Is(err, errLeaseTaken))
	}
	for _, c := range []struct {
		answer
		l   *lease
		err error
	}{
		{answer{404, `{}`}, nil, nil},
		{answer{200, full}, &lease{holder: "r/p", version: "5", renew: at9, seconds: 6000}, nil},
		{answer{200, strings.Replace(full, "2026-12-06T09:00:00.000000Z", "soon", 1)}, nil, plain},
		{answer{200, `{}`}, nil, ops.ErrTransient},
		{answer{500, `{}`}, nil, ops.ErrTransient},
		{answer{403, `{}`}, nil, plain},
	} {
		queue = []answer{c.answer}
		l, err := a.getLease(ctx, "catalyst", rotationLease)
		if !is(err, c.err) || (l == nil) != (c.l == nil) || (l != nil && *l != *c.l) || got[len(got)-1] != "GET "+path+"/credential-rotation " {
			t.Errorf("read %d %s: %+v, %v", c.code, c.body, l, err)
		}
	}
	head := `{"apiVersion":"coordination.k8s.io/v1","kind":"Lease","metadata":{"name":"credential-rotation"`
	for _, c := range []struct {
		l    lease
		code int
		sent string
		v    string
		err  error
	}{
		{lease{holder: "r/p", version: "5", renew: at9, seconds: 6000}, 200, "PUT " + path + "/credential-rotation " + head +
			`,"resourceVersion":"5"},"spec":{"holderIdentity":"r/p","leaseDurationSeconds":6000,"renewTime":"2026-12-06T09:00:00.000000Z"}}`, "6", nil},
		{lease{holder: "r/p", seconds: 6000}, 201, "POST " + path + " " + head + `},"spec":{"holderIdentity":"r/p","leaseDurationSeconds":6000}}`, "6", nil},
		{lease{version: "5"}, 200, "PUT " + path + "/credential-rotation " + head + `,"resourceVersion":"5"},"spec":{}}`, "6", nil},
		{lease{version: "5"}, 409, "", "", errLeaseTaken},
		{lease{version: "5"}, 500, "", "", ops.ErrTransient},
		{lease{version: "5"}, 403, "", "", plain},
	} {
		queue = []answer{{c.code, `{"metadata":{"resourceVersion":"6"}}`}}
		v, err := a.putLease(ctx, "catalyst", rotationLease, c.l)
		if v != c.v || !is(err, c.err) || (c.sent != "" && got[len(got)-1] != c.sent) {
			t.Errorf("write %+v: %q, %v; sent %s", c.l, v, err, got[len(got)-1])
		}
	}
	queue = []answer{{200, `{}`}}
	if _, err := a.putLease(ctx, "catalyst", rotationLease, lease{version: "5"}); !is(err, ops.ErrTransient) {
		t.Errorf("an answer that is not a Lease: %v", err)
	}
}

// TestRotateSuppliedModeWaits: in mode supplied the run waits, transient, until
// the owner writes a new key; then it goes on without a revoke, which is the
// owner's, and empties the path the owner wrote to.
func TestRotateSuppliedModeWaits(t *testing.T) {
	w, id, clock := newRotWorld(t, "supplied")
	next := w.ownPath() + "-next"
	for _, rec := range []map[string]interface{}{nil, {"credentials": ownKeyFix}, {"credentials": map[string]string{"access_key": newKeyFix["access_key"]}}} {
		if rec != nil {
			must(t, w.put(context.Background(), next, rec))
		}
		if _, code, err := w.rotate(id, clock, "credential-rotation-a"); code != 75 || !strings.Contains(err.Error(), "CredentialRequired") || len(id.calls) != 0 {
			t.Fatalf("with %s at the next path: exit code %d, %v, calls %v", w.creds(next), code, err, id.calls)
		}
		if !strings.Contains(w.status()[keyRotationError], "CredentialRequired") || w.creds(w.ownPath()) != jsonOf(ownKeyFix) {
			t.Fatalf("the status is %v", w.status())
		}
	}
	must(t, w.put(context.Background(), next, map[string]interface{}{"credentials": newKeyFix}))
	if ev, code, err := w.rotate(id, clock, "credential-rotation-a"); code != 0 || strings.Join(id.calls, " ") != "probe" {
		t.Fatalf("with the new key: %v, %v, calls %v", ev, err, id.calls)
	}
	if w.creds(w.ownPath()) != jsonOf(newKeyFix) || w.kv[next]["consumedBy"] != "credential-rotation-a" || w.kv[next]["credentials"] != nil || w.status()[keyRotationError] != "" || w.kv[w.ownPath()+"-minted"] != nil {
		t.Fatalf("the own key is %s and the next path %v", w.creds(w.ownPath()), w.kv[next])
	}
}

// TestRotateMain: the flags; the nonce none asks for nothing and never reaches
// the cluster.
func TestRotateMain(t *testing.T) {
	for _, c := range []struct {
		args []string
		ev   string
		err  string
	}{
		{nil, "", rotateUsage},
		{[]string{"--nonce=20261206t090000z"}, "", rotateUsage},
		{[]string{"--request-id=j"}, "", rotateUsage},
		{[]string{"--nonce=none", "--request-id=j", "extra"}, "", rotateUsage},
		{[]string{"--nonce=none", "--request-id=j", "--no-such-flag"}, "", rotateUsage},
		{[]string{"--nonce=none", "--request-id=../x"}, "", rotateUsage},
		{[]string{"--nonce=none", "--request-id=j"}, "no rotation requested: the nonce is none", ""},
	} {
		ev, err := RotateMain(context.Background(), c.args, io.Discard)
		if strings.Join(ev, "") != c.ev || (err == nil) != (c.err == "") || (err != nil && err.Error() != c.err) {
			t.Errorf("%v: %v, %v", c.args, ev, err)
		}
	}
}

// TestWallClock: a sleep ends when the run is cancelled.
func TestWallClock(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var c rotation.Clock = wallClock{}
	if err := c.Sleep(ctx, time.Hour); !errors.Is(err, context.Canceled) || c.Now().IsZero() {
		t.Fatalf("a cancelled sleep: %v", err)
	}
}
