package pivot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
)

// ckPack is what the pack's profile says about a key its own user replaces
// (spec.identity.ownKey).
type ckPack struct {
	API             string `json:"api"`
	KeysPerIdentity int    `json:"keysPerIdentity"`
	KeyIDField      string `json:"keyIdField"`
}

// ckAPICaller is a cloud where the user of a key makes and ends its own keys.
const ckAPICaller = "caller"

// readOwnKey reads spec.identity.ownKey of the pack in dir. A pack that says nothing
// has no such call.
func readOwnKey(dir string) (ckPack, error) {
	raw, err := os.ReadFile(filepath.Join(dir, "profile.yaml")) // #nosec G304 -- a file of the fetched tree
	if err != nil {
		return ckPack{}, fmt.Errorf("read the pack's profile.yaml: %w", err)
	}
	var prof struct {
		Spec struct {
			Identity struct {
				OwnKey ckPack `json:"ownKey"`
			} `json:"identity"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal(raw, &prof); err != nil {
		return ckPack{}, fmt.Errorf("read the pack's profile.yaml: %w", err)
	}
	return prof.Spec.Identity.OwnKey, nil
}

// ckKey is one key of the user, as the cloud lists it.
type ckKey struct {
	KeyID          string `json:"keyId"`
	Active         bool   `json:"active"`
	CreatedAt      string `json:"createdAt"`
	LastUsedAt     string `json:"lastUsedAt"`
	LastUsedUnread string `json:"lastUsedUnread"`
}

// ckIdentity is the user of a key with its keys, and how exact the cloud's
// answer about a last use is. Measured is false until that was measured.
type ckIdentity struct {
	User    string  `json:"user"`
	Keys    []ckKey `json:"keys"`
	LastUse struct {
		Measured        bool  `json:"measured"`
		DelaySeconds    int64 `json:"delaySeconds"`
		RoundingSeconds int64 `json:"roundingSeconds"`
	} `json:"lastUse"`
}

func (i ckIdentity) key(id string) (ckKey, bool) {
	for _, k := range i.Keys {
		if k.KeyID == id {
			return k, true
		}
	}
	return ckKey{}, false
}

// The exit codes of provider-identity's own-key verbs. Every code from
// codeRight on says that the call changed nothing.
const (
	codeUnsupported = 4
	codeRight       = 5
	codeLimit       = 6
	codeIdentity    = 7
	codeSigner      = 8
	codeNoKey       = 9
	codeNotDone     = 10
)

// ckCloudError is a verb that did not end with 0.
type ckCloudError struct {
	verb, text string
	code       int
}

func (e *ckCloudError) Error() string {
	return fmt.Sprintf("provider-identity %s exited %d: %s", e.verb, e.code, e.text)
}

// ckCode is the exit code err carries, -1 when it carries none.
func ckCode(err error) int {
	var e *ckCloudError
	if errors.As(err, &e) {
		return e.code
	}
	return -1
}

func (c *ckRun) call(ctx context.Context, verb string, signer map[string]string, id string, out interface{}) error {
	if len(signer) == 0 {
		return fmt.Errorf("provider-identity %s: no key to sign with", verb)
	}
	body := map[string]interface{}{"credentials": signer}
	if id != "" {
		body["keyId"] = id
	}
	in, err := json.Marshal(body)
	if err != nil {
		return err
	}
	raw, errOut, code, err := c.d.identity.run(ctx, c.work, c.env(), in, verb, "--provider", c.kit.provider)
	if err != nil {
		return ops.Transient(fmt.Errorf("provider-identity %s: %w", verb, err))
	}
	if code != 0 {
		return ops.Transient(&ckCloudError{verb: verb, code: code, text: lastLines(errOut)})
	}
	if out != nil && json.Unmarshal(raw, out) != nil {
		return ops.Transient(fmt.Errorf("provider-identity %s answered no JSON object", verb))
	}
	return nil
}

// inspect reads the user of the key signer and its keys. It changes nothing.
func (c *ckRun) inspect(ctx context.Context, signer map[string]string) (ckIdentity, error) {
	var i ckIdentity
	if err := c.call(ctx, "own-key-inspect", signer, "", &i); err != nil {
		return i, err
	}
	if len(i.Keys) == 0 {
		return i, ops.Transient(errors.New("provider-identity own-key-inspect lists no key, not even the one that signed"))
	}
	return i, nil
}

// errKept is a new key that is not deleted: its owner marked it.
var errKept = errors.New("something else uses the new key, so it is not deleted")

// change is the one way the saga switches, switches back or deletes a key. It
// refuses every key this Sovereign did not record, and the key in use.
func (c *ckRun) change(ctx context.Context, verb string, signer map[string]string, id string) error {
	s := c.saga
	if s == nil || s.IntentAt == "" || id == "" || (id != s.FirstKeyID && id != s.KeyID) {
		return fmt.Errorf("%s: this Sovereign did not record the key; it is never touched", verb)
	}
	if id == s.FirstKeyID && id == s.KeyID {
		return fmt.Errorf("%s: the record names one key as the old and as the new one; it is never touched", verb)
	}
	if verb != "own-key-enable" {
		cur, err := c.readKey(ctx, c.ownKeyPath())
		if err != nil {
			return err
		}
		if cur.creds == nil || c.keyID(cur.creds) == id || c.keyID(signer) == id {
			return fmt.Errorf("%s: the key is the one in use, or the key in use is not known; it is not touched", verb)
		}
		if id == s.KeyID && (s.Owner || verb != "own-key-delete") {
			return fmt.Errorf("%s: the new key is not ended by the product", verb)
		}
		if id == s.KeyID {
			if marked, err := c.marked(ctx, s.Fingerprint); err != nil {
				return err
			} else if marked {
				return errKept
			}
		}
		if id == s.FirstKeyID && (s.EndBy != ckBySovereign || s.ReplacedAt == "" || s.DisableIntentAt == "") {
			return fmt.Errorf("%s: the old key is not the Sovereign's to end now", verb)
		}
		if id == s.FirstKeyID && verb == "own-key-delete" && (s.Step != 9 || s.DeleteIntentAt == "") {
			return fmt.Errorf("%s: the old key was not read as switched off", verb)
		}
	}
	return c.call(ctx, verb, signer, id, nil)
}

// keyID is the id inside a key of the own pack, "" where it has none.
func (c *ckRun) keyID(creds map[string]string) string {
	if c.pack.KeyIDField == "" {
		return ""
	}
	return creds[c.pack.KeyIDField]
}

// accepts asks the cloud once, read-only, whether it accepts a key. An answer
// that says neither is an error.
func (c *ckRun) accepts(ctx context.Context, creds map[string]string) (bool, error) {
	var v struct {
		Accepted *bool `json:"accepted"`
	}
	err := c.call(ctx, "probe", creds, "", &v)
	if ckCode(err) == 3 {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if v.Accepted == nil {
		return false, ops.Transient(errors.New("provider-identity probe answered no verdict"))
	}
	return *v.Accepted, nil
}

// proveEnded asks until the cloud has refused a key three times over five
// minutes. One acceptance starts the count again.
func (c *ckRun) proveEnded(ctx context.Context, creds map[string]string) error {
	end := c.now().Add(20 * time.Minute)
	for refused := 0; ; {
		ok, err := c.accepts(ctx, creds)
		if err != nil {
			return err
		}
		if refused++; ok {
			refused = 0
		}
		if refused == 3 {
			return nil
		}
		if !c.now().Before(end) {
			return ops.Transient(errStillAccepted)
		}
		if err := c.o.clock.Sleep(ctx, 150*time.Second); err != nil {
			return ops.Transient(err)
		}
	}
}

var errStillAccepted = errors.New("the cloud still accepts the old key")
