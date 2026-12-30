package pivot

import (
	"context"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/cloudvalues"
)

// TestRotationProvesTheNewKeyFirst is the independent review's scratch test.
// A key the owner supplied that the cloud refuses stops the rotation before
// anything is written: no region's bootstrap Secret, no own key, no secret
// input changes, and the drivers stay on the old key. A rotation whose plan is
// refused after the drivers moved leaves them on a key the cloud accepted, as
// the probe before the first write proved.
func TestRotationProvesTheNewKeyFirst(t *testing.T) {
	w, id, c := newRotWorld(t, "supplied")
	next := w.ownPath() + "-next"
	must(t, w.put(context.Background(), next, map[string]interface{}{"credentials": newKeyFix}))
	id.refuseNew = true
	_, code, err := w.rotate(id, c, "credential-rotation-a")
	if code != 75 || err == nil || !strings.Contains(err.Error(), "CredentialRequired: the cloud refuses the key at secret/catalyst/cloud/huawei/sovereign-next") {
		t.Fatalf("a refused key: exit %d, %v", code, err)
	}
	if strings.Contains(strings.Join(w.upLog, "|"), "update") || w.creds(w.ownPath()) != jsonOf(ownKeyFix) || w.kv[w.ownPath()+"-previous"] != nil {
		t.Fatalf("written: %q, own %s, previous %v", w.upLog, w.creds(w.ownPath()), w.kv[w.ownPath()+"-previous"])
	}
	if s, _ := w.kv[baseSecretPath][cloudvalues.Key].(string); strings.Contains(s, newKeyFix["secret_key"]) {
		t.Fatal("the secret inputs carry the refused key")
	}

	// The review's run a: the plan is refused after the drivers moved. They
	// moved only after the cloud accepted the new key.
	w, id, c = newRotWorld(t, "supplied")
	must(t, w.put(context.Background(), next, map[string]interface{}{"credentials": newKeyFix}))
	_, _ = w.upRegions(&w.upLog)(context.Background(), nil, kit{self: selfFix, regions: []string{selfFix, peerID}})
	w.planExit = 1
	if _, _, err := w.rotate(id, c, "credential-rotation-a"); err == nil || !strings.Contains(err.Error(), "verify-new") {
		t.Fatalf("a refused plan: %v", err)
	}
	log := strings.Join(w.upLog, "|")
	if len(id.newProbes) != 1 || id.newProbes[0] != newKeyFix["access_key"] || !strings.HasPrefix(log, "probe (") || !strings.Contains(log, " update") {
		t.Fatalf("the probe of the new key, then the writes: %q, probes %v", log, id.newProbes)
	}
}

// TestRotationRollsBackWhenADriverRefusesTheKey: the cloud controller of the
// peer, rolled onto the new key, reports the cloud refuses it. The rotation
// records the refusal, puts the old key back as the own key, in the secret
// inputs and in every region's bootstrap Secret, waits until the drivers run
// on it, revokes nothing and ends with the reason. A later run does not loop:
// mode minted mints nothing until a person clears the record; mode supplied
// refuses the same key at -next and takes another one.
func TestRotationRollsBackWhenADriverRefusesTheKey(t *testing.T) {
	ctx := context.Background()
	w, id, c := newRotWorld(t, "minted")
	_, _ = w.upRegions(&w.upLog)(ctx, nil, kit{self: selfFix, regions: []string{selfFix, peerID}})
	w.up[peerID].refusedAK = newKeyFix["access_key"]
	_, code, err := w.rotate(id, c, "credential-rotation-a")
	if code != 1 || err == nil || !strings.Contains(err.Error(), "CredentialRefused") || !strings.Contains(err.Error(), "status 401: ") ||
		!strings.Contains(err.Error(), "the old key is back as the own key, in the secret inputs and in every region's bootstrap Secret, the drivers run on it again and it stays valid") {
		t.Fatalf("exit %d: %v", code, err)
	}
	if strings.Contains(strings.Join(id.calls, " "), "revoke") {
		t.Fatalf("calls %v", id.calls)
	}
	for name, u := range w.up {
		if u.on() != ownKeyFix["access_key"] || u.data[bringUpSecret]["huawei-ak"] != ownKeyFix["access_key"] {
			t.Errorf("region %s after the rollback: drivers on %s", name, u.on())
		}
	}
	if w.creds(w.ownPath()) != jsonOf(ownKeyFix) || w.kv[w.ownPath()]["keyId"] != "key-1" || w.kv[w.ownPath()+"-previous"]["state"] != "refused" ||
		w.kv[w.ownPath()+"-minted"]["state"] != "minted" || w.kv[w.ownPath()+"-refused"]["state"] != "refused" {
		t.Fatalf("the store after the rollback: own %s %v, previous %v, minted %v, refused %v", w.creds(w.ownPath()), w.kv[w.ownPath()]["keyId"],
			w.kv[w.ownPath()+"-previous"], w.kv[w.ownPath()+"-minted"], w.kv[w.ownPath()+"-refused"])
	}
	if s, _ := w.kv[baseSecretPath][cloudvalues.Key].(string); !strings.Contains(s, ownKeyFix["secret_key"]) || strings.Contains(s, newKeyFix["secret_key"]) {
		t.Fatal("the secret inputs do not carry the old key alone")
	}
	// A later run revokes the refused minted key, which was never kept, and
	// then mints nothing and writes nothing.
	calls, writes := len(id.calls), strings.Count(strings.Join(w.upLog, "|"), " update")
	if _, code, err := w.rotate(id, c, "credential-rotation-b"); code != 1 || err == nil || !strings.Contains(err.Error(), "refused a minted key") ||
		strings.Join(id.calls[calls:], " ") != "revoke" || strings.Count(strings.Join(w.upLog, "|"), " update") != writes {
		t.Fatalf("a later run: exit %d, %v, calls %v", code, err, id.calls)
	}

	// Mode supplied: the same key again is refused at obtain; another key goes on.
	w, id, c = newRotWorld(t, "supplied")
	next := w.ownPath() + "-next"
	_, _ = w.upRegions(&w.upLog)(ctx, nil, kit{self: selfFix, regions: []string{selfFix, peerID}})
	w.up[selfFix].refusedAK = newKeyFix["access_key"]
	must(t, w.put(ctx, next, map[string]interface{}{"credentials": newKeyFix}))
	if _, _, err := w.rotate(id, c, "credential-rotation-a"); err == nil || !strings.Contains(err.Error(), "CredentialRefused") {
		t.Fatalf("supplied, first run: %v", err)
	}
	if _, code, err := w.rotate(id, c, "credential-rotation-b"); code != 75 || !strings.Contains(err.Error(), "the bring-up drivers refused it") {
		t.Fatalf("supplied, the same key again: exit %d, %v", code, err)
	}
	must(t, w.put(ctx, next, map[string]interface{}{"credentials": key3Fix}))
	if _, code, err := w.rotate(id, c, "credential-rotation-c"); code != 0 || w.creds(w.ownPath()) != jsonOf(key3Fix) {
		t.Fatalf("supplied, another key: exit %d, %v", code, err)
	}
}
