package pivot

import (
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

const measureUsage = "usage: measure-cloud-key --provider <pack> --pack <dir of the pack> --key-is-the-gates-own [--provider-identity <bin>]; the key's credentials are one JSON object on standard input"

// maxKeyInput bounds the credentials on standard input.
const maxKeyInput = 1 << 20

// MeasureMain measures what the cloud of a pack does with a key and prints the
// line for the pack's profile (ADR-0060). It makes a second key of the user of
// the given one, works on that alone and deletes it.
func MeasureMain(ctx context.Context, args []string, stderr io.Writer) ([]string, error) {
	return measureCloudKey(ctx, args, os.Stdin, stderr, wallClock{}, func(bin string) runner { return execRunner{bin: bin} })
}

func measureCloudKey(ctx context.Context, args []string, stdin io.Reader, stderr io.Writer, clock rotation.Clock, identity func(bin string) runner) ([]string, error) {
	fs := flag.NewFlagSet("measure-cloud-key", flag.ContinueOnError)
	fs.SetOutput(stderr)
	provider := fs.String("provider", "", "the provider pack")
	dir := fs.String("pack", "", "the folder of the pack, which holds profile.yaml")
	bin := fs.String("provider-identity", "provider-identity", "the provider-identity binary")
	own := fs.Bool("key-is-the-gates-own", false, "states that the key belongs to the gate and that nothing else uses its user")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 || *provider == "" || *dir == "" {
		return nil, errors.New(measureUsage)
	}
	if !*own {
		return nil, errors.New("nothing was measured: the measurement runs only on a key of the gate's own, never on one that something else uses; --key-is-the-gates-own states that")
	}
	pack, err := readOwnKey(*dir)
	if err != nil {
		return nil, err
	}
	raw, err := io.ReadAll(io.LimitReader(stdin, maxKeyInput))
	var creds map[string]string
	if err != nil || json.Unmarshal(raw, &creds) != nil || len(creds) == 0 {
		return nil, errors.New("standard input holds no JSON object with the credentials of the key")
	}
	work, err := os.MkdirTemp("", "measure-cloud-key-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(work) }()
	c := verbCloud{identity: identity(*bin), work: work, provider: *provider}
	var before []string
	if pack.API != ckAPICaller {
		// Nobody ran the pack's calls on this cloud: they are used here alone.
		published, said, err := c.published(ctx, creds)
		if err != nil {
			return nil, err
		}
		if !published {
			none := rotation.Measured{Day: clock.Now().UTC().Format(time.DateOnly)}
			return []string{"the identity address does not publish the keys of a caller (it answered " + said + ")", none.Line()}, nil
		}
		before = []string{"the identity address publishes the keys of a caller (it answered " + said + "); the pack's adapter becomes an OwnKeyManager and its ownKey.api becomes caller together with the line below"}
		c.candidate = true
	}
	id := creds[pack.KeyIDField]
	if pack.KeyIDField == "" || id == "" {
		return nil, fmt.Errorf("the credentials hold no key id in the field %q of the pack's profile", pack.KeyIDField)
	}
	_, evidence, err := rotation.MeasureCloud[map[string]string](ctx, c, clock, creds, id)
	return append(before, evidence...), err
}

// published asks, read-only, whether the identity address of a cloud whose pack
// has no own-key verbs publishes the calls that work on a caller's keys.
func (c verbCloud) published(ctx context.Context, creds map[string]string) (bool, string, error) {
	var v struct {
		Published *bool  `json:"published"`
		Answer    string `json:"answer"`
	}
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

func (c verbCloud) call(ctx context.Context, verb string, signer map[string]string, id string, out interface{}) error {
	var more []string
	if c.candidate {
		more = []string{"--candidate"}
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
		keys = append(keys, rotation.ListedKey{ID: k.KeyID, Active: k.Active, LastUsed: when(k.LastUsedAt)})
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

func (c verbCloud) Answer(ctx context.Context, key map[string]string) (bool, string, error) {
	return keyAnswer(func(out interface{}) error { return c.call(ctx, "own-key-answer", key, "", out) })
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
