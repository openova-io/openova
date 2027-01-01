package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"syscall"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providergroup"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// cloudKeys puts the keys of every cloud of req into it. No file holds them
// (ADR-0080), so each comes from the first place that has it: the secret store,
// which keeps them while the deployment is made or removed; the record; the
// kept file; the parent's own access. dirs are the work folders, files their kept files, one per group.
// A key the cloud needs and no place has is an error that names it.
func cloudKeys(ctx context.Context, req *provisioner.Request, dirs []string, files []map[string]any) error {
	held := *req
	held.Credentials, held.CredentialsByProvider, held.ObjectStorageAccessKey, held.ObjectStorageSecretKey = nil, nil, "", ""
	storeErr := provisioner.OpenKeptKeys(ctx, &held)
	missing := func(name string) error {
		looked := "the secret store (it holds none for this deployment)"
		if storeErr != nil && !errors.Is(storeErr, provisioner.ErrNoKeptKeys) {
			looked = "the secret store (" + storeErr.Error() + ")"
		}
		return fmt.Errorf("no place has the cloud's key %s: looked in %s, the record, the kept file and the parent's own access", name, looked)
	}
	groups := provisioner.ProviderGroups(req)
	for _, g := range groups[1:] {
		if req.CredentialsByProvider == nil {
			req.CredentialsByProvider = map[string]map[string]string{}
		}
		if req.CredentialsByProvider[g.Provider] == nil {
			req.CredentialsByProvider[g.Provider] = map[string]string{}
		}
	}
	subs, err := provisioner.GroupRequests(*req)
	if err != nil {
		return err
	}
	for i, g := range groups {
		given := held.Credentials
		if i > 0 {
			given = held.CredentialsByProvider[g.Provider]
		}
		cp, err := providers.Get(g.Provider)
		if err != nil {
			return err
		}
		profile, err := provisioner.EffectiveProfile(g.Provider, subs[i].Installation)
		if err != nil {
			return err
		}
		creds := providergroup.Credentials(cp, g.Provider, given, subs[i], dirs[i])
		for _, f := range profile.Spec.Credentials.Fields {
			if !provisioner.IsCloudKey(f) || strings.HasPrefix(f.Key, "object_storage_") {
				continue
			}
			value := creds[f.Key]
			switch {
			case value == "" || value == provisioner.RedactedMarker:
				if f.Required {
					return missing(f.Key)
				}
			case i == 0:
				req.SetCredential(f.Key, value)
			default:
				req.CredentialsByProvider[g.Provider][f.Key] = value
			}
		}
		if i > 0 {
			continue
		}
		// The first cloud's store takes the account's own pair where no other was given.
		older := func(key string) string { s, _ := files[0][key].(string); return s }
		for _, k := range []struct {
			field               *string
			held, name, account string
		}{
			{&req.ObjectStorageAccessKey, held.ObjectStorageAccessKey, "object_storage_access_key", "access_key"},
			{&req.ObjectStorageSecretKey, held.ObjectStorageSecretKey, "object_storage_secret_key", "secret_key"},
		} {
			values := []string{k.held, creds[k.name], older(k.name), creds[k.account]}
			at := slices.IndexFunc(values, func(v string) bool { return v != "" && v != provisioner.RedactedMarker })
			if at < 0 {
				return missing(k.name)
			}
			*k.field = values[at]
			req.SetCredential(k.name, values[at])
		}
	}
	return nil
}

// replace is a variable for the tests.
var replace = syscall.Exec

// runKeyed replaces this process by args, started in dir, the copy of the work
// folder of the group suffix, with what its tofu needs beside the files: the
// cloud's keys and the key of the state. It returns only on an error.
func runKeyed(req provisioner.Request, suffixes []string, suffix, dir string, args []string) error {
	if suffix == "-" {
		suffix = ""
	}
	at := slices.Index(suffixes, suffix)
	if at < 0 {
		return fmt.Errorf("the deployment has no provider group %q", suffix)
	}
	subs, err := provisioner.GroupRequests(req)
	if err != nil {
		return err
	}
	dir += suffix
	given, err := provisioner.WorkdirEnv(subs[at], dir)
	if err != nil {
		return err
	}
	env := slices.DeleteFunc(os.Environ(), func(kv string) bool {
		name, _, _ := strings.Cut(kv, "=")
		return name == "TF_ENCRYPTION" || slices.ContainsFunc(given, func(g string) bool { return strings.HasPrefix(g, name+"=") })
	})
	path, err := exec.LookPath(args[0])
	if err != nil {
		return err
	}
	if err := os.Chdir(dir); err != nil {
		return err
	}
	return replace(path, args, append(env, given...))
}
