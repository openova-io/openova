package provisioner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/openova-io/openova/core/controllers/pkg/cloudkey"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/cloudprofile"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

// No file of a work folder holds a key of a cloud (ADR-0080). The variables
// file leaves out the variables that carry one, and each tofu command gets
// them by its environment (TF_VAR_<name>). The saved plan is removed after the
// run, and the state is encrypted (state_seal.go).

const planFile = "tfplan"

// credentialMarker stands before the name of a credential in the values that
// credentialVariables hands an adapter.
const credentialMarker = "\x00credential:" //nolint:gosec // a mark, no credential

// credentialVariables returns, for each variable of the adapter cp that carries
// one of the credentials keys unchanged, that credential. The adapter's TfVars,
// run on credentials whose every key holds a marker, tells it.
func credentialVariables(cp providers.CloudProvider, keys []string) (map[string]string, error) {
	marked := make(map[string]string, len(keys))
	for _, k := range keys {
		marked[k] = credentialMarker + k
	}
	vars, err := cp.TfVars(providers.ProvisionSpec{Creds: providers.ProviderCreds{Raw: marked}}, nil)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for name, value := range vars {
		if s, ok := value.(string); ok {
			if k, ok := strings.CutPrefix(s, credentialMarker); ok {
				out[name] = k
			}
		}
	}
	return out, nil
}

// IsCloudKey reports whether the credential field f is a key of a cloud: what
// its profile marks secret, and the id of the first cloud's key, which that
// cloud's profile shows.
func IsCloudKey(f cloudprofile.CredentialField) bool { return f.Secret || f.Key == "access_key" }

// keyVariables returns the variables of the module that carry a key of the
// cloud, each with its credential field. The pair of the object storage is
// always among them: the engine writes it for every cloud.
func keyVariables(cp providers.CloudProvider, profile *cloudprofile.Profile) (map[string]string, error) {
	var keys []string
	if profile != nil {
		for _, f := range profile.Spec.Credentials.Fields {
			if IsCloudKey(f) {
				keys = append(keys, f.Key)
			}
		}
	}
	out, err := credentialVariables(cp, keys)
	if err != nil {
		return nil, fmt.Errorf("the variables that carry a key of the cloud cannot be told: %w", err)
	}
	for _, name := range []string{"object_storage_access_key", "object_storage_secret_key"} {
		out[name] = name
	}
	return out, nil
}

// runKeyValues returns the value of each key variable for a run of req, as the
// variables file would have held it. A variable the adapter does not give is
// left out, so that the module's own default holds.
func runKeyValues(req Request) (map[string]string, error) {
	adapter, profile, spec, err := moduleSpec(req)
	if err != nil {
		return nil, err
	}
	names, err := keyVariables(adapter, profile)
	if err != nil {
		return nil, err
	}
	own, err := adapter.TfVars(spec, profile)
	if err != nil {
		return nil, fmt.Errorf("%s variables: %w", req.Provider, err)
	}
	storage := map[string][]string{
		"object_storage_access_key": {req.ObjectStorageAccessKey, spec.Creds.Get("object_storage_access_key")},
		"object_storage_secret_key": {req.ObjectStorageSecretKey, spec.Creds.Get("object_storage_secret_key")},
	}
	out := map[string]string{}
	for name := range names {
		if value, given := own[name].(string); given && value != RedactedMarker {
			out[name] = value // as given: a key in PEM form ends with a line break
		}
		if out[name] == "" {
			if values, engines := storage[name]; engines {
				out[name] = ""
				if i := slices.IndexFunc(values, func(v string) bool { return v != "" && v != RedactedMarker }); i >= 0 {
					out[name] = values[i]
				}
			}
		}
	}
	return out, nil
}

// keyedRun gives the tofu commands that run with the returned context in dir
// the keys of req and the key of the state. Before the first command every state
// of dir is encrypted (sealStates), and the variables file holds no key: what it
// held serves where req has none (takeKeyVariables). No file is touched when the
// run cannot start. done removes the saved plans and is to be called when the
// run ends, however it ends.
func (p *Provisioner) keyedRun(ctx context.Context, req Request, dir string) (context.Context, func(), error) {
	vars, err := runKeyValues(req)
	if err != nil {
		return nil, nil, err
	}
	key, err := stateKey(dir)
	if err != nil {
		return nil, nil, err
	}
	if err := sealStates(dir, key); err != nil {
		return nil, nil, err
	}
	held, err := takeKeyVariables(dir, req)
	if err != nil {
		return nil, nil, err
	}
	for name, value := range held {
		if vars[name] == "" {
			vars[name] = value
		}
	}
	if err := removePlans(dir); err != nil {
		return nil, nil, err
	}
	return context.WithValue(ctx, runKeysKey{}, &runKeys{vars: vars, state: key}), func() { _ = removePlans(dir) }, nil
}

// removePlans removes the saved plan of dir and those of its bootstrap units.
func removePlans(dir string) error {
	plans, _ := filepath.Glob(filepath.Join(dir, bootstrapUnitsDir, "*", planFile)) // the pattern is well formed
	for _, path := range append(plans, filepath.Join(dir, planFile)) {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove the saved plan of an earlier run: %w", err)
		}
	}
	return nil
}

// runEnv is what the environment of a tofu command gets of the run that ctx
// belongs to (keyedRun); nothing outside of one.
func runEnv(ctx context.Context) ([]string, error) {
	k := keysOfRun(ctx)
	if k == nil {
		return nil, nil
	}
	return keyEnv(k.vars, k.state)
}

func keyEnv(vars map[string]string, state string) ([]string, error) {
	var env []string
	for _, name := range slices.Sorted(maps.Keys(vars)) {
		env = append(env, "TF_VAR_"+name+"="+vars[name])
	}
	encryption, err := stateEncryption(state)
	if err != nil {
		return nil, err
	}
	return append(env, "TF_ENCRYPTION="+encryption), nil
}

// WorkdirEnv returns the environment that a tofu command in dir needs beside
// the files there: the key variables of req, and the key of the state when it
// is encrypted. dir may be a copy of the work folder under the same name.
func WorkdirEnv(req Request, dir string) ([]string, error) {
	vars, err := runKeyValues(req)
	if err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(filepath.Clean(filepath.Join(dir, stateFile)))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("read the state: %w", err)
	}
	if !isSealedState(raw) {
		var env []string
		for _, name := range slices.Sorted(maps.Keys(vars)) {
			env = append(env, "TF_VAR_"+name+"="+vars[name])
		}
		return env, nil
	}
	key, err := openStateKey(stateKeyID(dir))
	if err != nil {
		return nil, err
	}
	return keyEnv(vars, key)
}

// requestKeyVariables is keyVariables for the provider of req.
func requestKeyVariables(req Request) (map[string]string, error) {
	adapter, profile, _, err := moduleSpec(req)
	if err != nil {
		return nil, err
	}
	return keyVariables(adapter, profile)
}

// dropKeyVariables takes the variables that carry a key of the cloud out of
// vars, the variables document of req.
func dropKeyVariables(vars map[string]any, req Request) error {
	names, err := requestKeyVariables(req)
	if err != nil {
		return err
	}
	for name := range names {
		delete(vars, name)
	}
	return nil
}

// takeKeyVariables takes the key variables out of the variables file of dir and
// returns them: the caller gives them to the run. A file without one is left as
// it is; the file of a replacement that broke off is removed.
func takeKeyVariables(dir string, req Request) (map[string]string, error) {
	path := filepath.Join(dir, tfvarsFile)
	if err := os.Remove(path + ".next"); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	vars, err := readVariables(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	names, err := requestKeyVariables(req)
	if err != nil {
		return nil, err
	}
	taken, found := map[string]string{}, false
	for name := range names {
		if value, held := vars[name]; held {
			if s, ok := value.(string); ok && s != "" {
				taken[name] = s
			}
			delete(vars, name)
			found = true
		}
	}
	if !found {
		return nil, nil
	}
	return taken, replaceVariables(path, vars)
}

// accessFile says in a work folder which key the folder was last run with,
// without the key: what the platform tells two keys apart by.
const accessFile = "cloud-access.json"

type accessPrints struct {
	Provider string            `json:"provider"`
	Own      string            `json:"own,omitempty"`    // cloudkey.Fingerprint of the cloud's key
	Fields   map[string]string `json:"fields,omitempty"` // providers.AccessPrint of each of its parts
}

// writeAccessPrints writes accessFile for req into dir; vars are the key
// variables of the run. A cloud without a key of its own gets no file.
func writeAccessPrints(dir string, req Request, vars map[string]string) error {
	adapter, profile, _, err := moduleSpec(req)
	if err != nil {
		return err
	}
	names, err := keyVariables(adapter, profile)
	if err != nil {
		return err
	}
	own := profile.Spec.Identity.OwnKey
	prints, creds := accessPrints{Provider: providerName(req.Provider), Fields: map[string]string{}}, map[string]string{}
	for name, field := range names {
		if value := strings.TrimSpace(vars[name]); value != "" && (field == own.KeyIDField || field == own.KeySecretField) {
			creds[field] = value
			prints.Fields[field] = providers.AccessPrint(field, value)
		}
	}
	if len(creds) == 0 {
		return nil
	}
	prints.Own = cloudkey.Fingerprint(prints.Provider, creds)
	raw, err := json.MarshalIndent(prints, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, accessFile), raw, 0o600)
}

func readAccessPrints(dir string) (prints accessPrints) {
	raw, err := os.ReadFile(filepath.Clean(filepath.Join(dir, accessFile)))
	if err != nil || json.Unmarshal(raw, &prints) != nil {
		return accessPrints{}
	}
	return prints
}

// WorkdirPrints returns providers.AccessPrint of each part of the cloud's key
// that the work folder dir was last run with; none for a folder without
// accessFile (WorkdirCredentials).
func WorkdirPrints(dir string) map[string]string { return readAccessPrints(dir).Fields }

// WorkdirOwnPrint returns the fingerprint (cloudkey.Fingerprint) of the cloud's
// key that the work folder dir was last run with, or "".
func WorkdirOwnPrint(dir string) string { return readAccessPrints(dir).Own }
