package pivot

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/rotation"
)

const measureUsage = "usage: measure-cloud-key --provider <pack> --pack <dir of the pack> [--dry-run] [--provider-identity <bin>]; two keys of one user, both made for the measurement, are one JSON object on standard input (the runbook, section 2.37)"

// maxKeyInput bounds the keys on standard input.
const maxKeyInput = 1 << 20

// markMeasurement is the one mark with which the measurement takes a key: it
// was made for this and nothing else uses it.
const markMeasurement = "measurement"

// givenKey is a key on standard input. The mark says what the key is used by and
// names the key by its id, so that the mark of one key does not count for another.
type givenKey struct {
	Credentials map[string]string `json:"credentials"`
	Mark        struct {
		UsedBy string `json:"usedBy"`
		KeyID  string `json:"keyId"`
	} `json:"mark"`
}

// givenKeys are the two keys of a measurement: Signer signs the calls and stays,
// Measured is used, switched off and deleted.
type givenKeys struct {
	Signer   *givenKey `json:"signer"`
	Measured *givenKey `json:"measured"`
}

// refused says why the measurement does not take the key whose id is id, "" when
// it does.
func (k *givenKey) refused(id string) string {
	switch {
	case id == "":
		return "its credentials hold no key id"
	case k.Mark.UsedBy == "":
		return "it has no mark that says what uses it"
	case k.Mark.UsedBy != markMeasurement:
		return fmt.Sprintf("its mark says that it is used by %q", k.Mark.UsedBy)
	case k.Mark.KeyID != id:
		return "its mark names another key"
	}
	return ""
}

// MeasureMain measures what the cloud of a pack does with a key and prints the
// line for the pack's profile (ADR-0060). It works with two keys that were made
// for it, and refuses every other one before its first call.
func MeasureMain(ctx context.Context, args []string, stderr io.Writer) ([]string, error) {
	return measureCloudKey(ctx, args, os.Stdin, stderr, wallClock{}, func(bin string) runner { return execRunner{bin: bin} })
}

func measureCloudKey(ctx context.Context, args []string, stdin io.Reader, stderr io.Writer, clock rotation.Clock, identity func(bin string) runner) ([]string, error) {
	fs := flag.NewFlagSet("measure-cloud-key", flag.ContinueOnError)
	fs.SetOutput(stderr)
	provider := fs.String("provider", "", "the provider pack")
	dir := fs.String("pack", "", "the folder of the pack, which holds profile.yaml")
	bin := fs.String("provider-identity", "provider-identity", "the provider-identity binary")
	dry := fs.Bool("dry-run", false, "changes nothing: checks the two keys and makes each kind of call once")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 || *provider == "" || *dir == "" {
		return nil, errors.New(measureUsage)
	}
	pack, err := readOwnKey(*dir)
	if err != nil {
		return nil, err
	}
	if pack.KeyIDField == "" {
		return nil, errors.New("the pack's profile names no field with a key's id, so a key cannot be told from another one")
	}
	keys, err := readGivenKeys(stdin, pack.KeyIDField)
	if err != nil {
		return nil, fmt.Errorf("nothing was changed and the cloud was not called: %w", err)
	}
	work, err := os.MkdirTemp("", "measure-cloud-key-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(work) }()
	// Where the pack does not claim the calls, nobody ran them on this cloud: they
	// are used here alone.
	c := verbCloud{identity: identity(*bin), work: work, provider: *provider, candidate: pack.API != ckAPICaller}
	signer := keys.Signer.Credentials
	address, err := identityAddress(func(out interface{}) error { return c.call(ctx, addressVerb, signer, "", out) })
	if err != nil {
		return nil, err
	}
	before := []string{"the identity address of this cloud is " + address}
	if c.candidate {
		published, said, err := c.published(ctx, signer)
		if err != nil {
			return nil, err
		}
		if !published {
			before = append(before, "the identity address does not publish the keys of a caller (it answered "+said+")")
			if *dry {
				return append(before, "a measurement would record just that; nothing was changed and nothing is to be recorded"), nil
			}
			none := rotation.Measured{Version: rotation.RecordVersion, Pack: *provider, Address: address, Day: clock.Now().UTC().Format(time.DateOnly)}
			return append(before, none.Line()), nil
		}
		before = append(before, "the identity address publishes the keys of a caller (it answered "+said+"); the pack's adapter becomes an OwnKeyManager and its ownKey.api becomes caller together with the measurement")
	}
	on := rotation.Subject[map[string]string]{Pack: *provider, Address: address,
		Signer: signer, SignerID: signer[pack.KeyIDField],
		Key: keys.Measured.Credentials, KeyID: keys.Measured.Credentials[pack.KeyIDField]}
	if *dry {
		evidence, err := rotation.RehearseCloud[map[string]string](ctx, c, clock, on)
		return append(before, evidence...), err
	}
	_, evidence, err := rotation.MeasureCloud[map[string]string](ctx, c, clock, on)
	return append(before, evidence...), err
}

// readGivenKeys reads the two keys and refuses each one that is not marked as
// made for the measurement. A key that something else uses would stop working.
func readGivenKeys(stdin io.Reader, idField string) (*givenKeys, error) {
	raw, err := io.ReadAll(io.LimitReader(stdin, maxKeyInput))
	if err != nil {
		return nil, errors.New("standard input cannot be read")
	}
	keys := &givenKeys{}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	// The reason of a decoder may quote the input, which holds two keys.
	if dec.Decode(keys) != nil || keys.Signer == nil || keys.Measured == nil {
		return nil, errors.New("standard input holds no JSON object with the keys signer and measured, each with its credentials and its mark")
	}
	for _, k := range []struct {
		name string
		key  *givenKey
	}{{"signer", keys.Signer}, {"measured", keys.Measured}} {
		if why := k.key.refused(k.key.Credentials[idField]); why != "" {
			return nil, fmt.Errorf("the key %s is refused: %s; the measurement takes only a key that was made for it and is marked %q", k.name, why, markMeasurement)
		}
	}
	return keys, nil
}

// addressVerb tells, without a call to the cloud, at which address of an
// identity service the pack's adapter works for a key.
const addressVerb = "own-key-address"

// identityAddress reads the verb own-key-address.
func identityAddress(call func(out interface{}) error) (string, error) {
	var v struct {
		Address string `json:"address"`
	}
	if err := call(&v); err != nil {
		return "", err
	}
	if v.Address == "" {
		return "", ops.Transient(errors.New("provider-identity own-key-address answered no address"))
	}
	return v.Address, nil
}

// published asks, read-only, whether the identity address of a cloud whose pack
// has no own-key verbs publishes the calls that work on a caller's keys.
func (c verbCloud) published(ctx context.Context, creds map[string]string) (bool, string, error) {
	var v struct {
		Published *bool  `json:"published"`
		Answer    string `json:"answer"`
	}
	c.candidate = false // The verb itself is one that every pack has or lacks.
	if err := c.call(ctx, "own-key-route", creds, "", &v); err != nil {
		return false, "", err
	}
	if v.Published == nil {
		return false, "", errors.New("provider-identity own-key-route answered no verdict")
	}
	return *v.Published, v.Answer, nil
}

// verbCloud is the cloud of a pack behind the binary provider-identity.
// candidate asks for the calls that its pack does not claim yet.
type verbCloud struct {
	identity       runner
	work, provider string
	candidate      bool
}

func (c verbCloud) call(ctx context.Context, verb string, signer map[string]string, id string, out interface{}, more ...string) error {
	if c.candidate {
		more = append(more, "--candidate")
	}
	return identityCall(ctx, c.identity, c.work, []string{"HOME=" + c.work, "TMPDIR=" + c.work}, c.provider, verb, signer, id, out, more...)
}

func (c verbCloud) List(ctx context.Context, signer map[string]string) ([]rotation.ListedKey, error) {
	var i ckIdentity
	if err := c.call(ctx, "own-key-inspect", signer, "", &i); err != nil {
		return nil, err
	}
	keys := make([]rotation.ListedKey, 0, len(i.Keys))
	for _, k := range i.Keys {
		keys = append(keys, rotation.ListedKey{ID: k.KeyID, Active: k.Active, LastUsed: when(k.LastUsedAt), NoUse: k.NoUse})
	}
	return keys, nil
}

func (c verbCloud) Make(ctx context.Context, signer map[string]string) (string, map[string]string, error) {
	var made struct {
		KeyID       string            `json:"keyId"`
		Credentials map[string]string `json:"credentials"`
	}
	err := c.call(ctx, "own-key-make", signer, "", &made)
	return made.KeyID, made.Credentials, err
}

func (c verbCloud) SwitchOff(ctx context.Context, signer map[string]string, id string) error {
	return c.call(ctx, "own-key-disable", signer, id, nil)
}

func (c verbCloud) SwitchOn(ctx context.Context, signer map[string]string, id string) error {
	return c.call(ctx, "own-key-enable", signer, id, nil)
}

func (c verbCloud) Delete(ctx context.Context, signer map[string]string, id string) error {
	return c.call(ctx, "own-key-delete", signer, id, nil)
}

func (c verbCloud) Answer(ctx context.Context, key map[string]string, kind string) (bool, string, error) {
	var more []string
	if kind != "" {
		more = []string{"--call", kind}
	}
	return keyAnswer(func(out interface{}) error { return c.call(ctx, "own-key-answer", key, "", out, more...) })
}

// keyAnswer reads the verb own-key-answer: what the cloud says to a key, in its
// own words.
func keyAnswer(call func(out interface{}) error) (bool, string, error) {
	var v struct {
		Accepted *bool  `json:"accepted"`
		Answer   string `json:"answer"`
	}
	if err := call(&v); err != nil {
		return false, "", err
	}
	if v.Accepted == nil || v.Answer == "" {
		return false, "", ops.Transient(errors.New("provider-identity own-key-answer answered no verdict"))
	}
	return *v.Accepted, v.Answer, nil
}
