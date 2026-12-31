package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/cloudprofile"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers/storagekey"
)

// exitRefused: the platform's own rules refuse to change the key.
const exitRefused = 11

// storageRequest is the input of the storage-key verbs:
//
//	{"credentials":{...},"identity":"...","keyId":"...","shared":false,"disabledAt":"..."}
//
// identity is the cloud's name of the identity that holds the key, for a pack
// that makes one. shared is the key's mark: without it the key counts as shared.
// disabledAt is the time that storage-key-disable answered as "at". The output
// is a storagekey.Result; a key is named there by the end of its id.
type storageRequest struct {
	Credentials map[string]string `json:"credentials"`
	Identity    string            `json:"identity"`
	KeyID       string            `json:"keyId"`
	Shared      *bool             `json:"shared"`
	DisabledAt  time.Time         `json:"disabledAt"`
}

// storageKey runs one storage-key verb. secrets are the values that fail cuts
// out of its line.
func storageKey(ctx context.Context, cp providers.CloudProvider, verb, pack string, stdin io.Reader, stdout io.Writer, secrets *[]string, fail func(int, string, ...any) int) int {
	raw, err := os.ReadFile(filepath.Join(filepath.Clean(pack), cloudprofile.ProfileFile))
	if err != nil {
		return fail(exitFailed, "%s: the profile of the pack cannot be read: %v", verb, err)
	}
	profile, err := cloudprofile.Parse(raw)
	if err != nil {
		return fail(exitFailed, "%s: the profile of the pack cannot be read: %v", verb, err)
	}
	if profile.Metadata.Name != cp.Name() {
		return fail(exitFailed, "%s: the profile is that of the pack %q, not of %s", verb, profile.Metadata.Name, cp.Name())
	}
	req, err := readStorageRequest(stdin)
	*secrets = values(req.Credentials)
	if err != nil {
		return fail(exitFailed, "%s: standard input: %v", verb, err)
	}

	ctx, cancel := context.WithTimeout(ctx, callLimit)
	defer cancel()
	keys := storagekey.Keys{Pack: cp, Identity: profile.Spec.Identity, Now: time.Now}
	call := keys.Read
	switch verb {
	case "storage-key-disable":
		call = keys.Disable
	case "storage-key-delete":
		call = keys.End
	}
	got, err := call(ctx, storagekey.Request{
		StorageKeyInput: providers.StorageKeyInput{Creds: providers.ProviderCreds{Raw: req.Credentials}, Identity: req.Identity, KeyID: req.KeyID},
		Shared:          req.Shared, DisabledAt: req.DisabledAt,
	})
	var said *providers.OwnKeyError
	var refused *storagekey.Refused
	var noVerb *storagekey.NoVerb
	switch {
	case errors.As(err, &noVerb):
		return fail(exitUnsupported, "%s: not supported by the pack %s: %v", verb, cp.Name(), err)
	case errors.As(err, &refused):
		return fail(exitRefused, "%s: %v", verb, err)
	case errors.As(err, &said) && ownKeyExit[said.Kind] != 0:
		return fail(ownKeyExit[said.Kind], "%s: %v", verb, err)
	case err != nil:
		return fail(exitFailed, "%s: %v", verb, err)
	}
	if err := write(stdout, got); err != nil {
		return fail(exitFailed, "%s: standard output: %v", verb, err)
	}
	return exitDone
}

// readStorageRequest decodes standard input. An error names a key of the input,
// never a value.
func readStorageRequest(stdin io.Reader) (req storageRequest, err error) {
	raw, err := io.ReadAll(io.LimitReader(stdin, maxInput+1))
	if err != nil || len(raw) > maxInput {
		return req, fmt.Errorf("cannot be read, or is longer than %d bytes", maxInput)
	}
	var top map[string]json.RawMessage
	if err := decodeOne(raw, &top); err != nil {
		return req, err
	}
	for k := range top {
		switch k {
		case "credentials", "identity", "keyId", "shared", "disabledAt":
		default:
			return req, errors.New("holds a key that the verb does not take")
		}
	}
	if err := decodeOne(raw, &req); err != nil {
		return req, err
	}
	if len(req.Credentials) == 0 {
		return req, errors.New("the key credentials (an object) is required")
	}
	if !reToken.MatchString(req.KeyID) {
		return req, fmt.Errorf("the value of keyId does not match %s", reToken)
	}
	if req.Identity != "" && strings.ContainsAny(req.Identity, " \t\r\n") {
		return req, errors.New("the value of identity is not a name")
	}
	return req, nil
}
