package providergroup

import (
	"context"
	"maps"
	"slices"
	"strings"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/cloudprofile"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// IsSetting reports whether key of the operator's files is a setting of the
// cloud calls (where the cloud answers), not a credential that opens an account.
func IsSetting(key string) bool {
	switch key {
	case "region", provisioner.InstallationSetting, provisioner.CloudAPIDomainKey, provisioner.CloudAPIInsecureTLSKey:
		return true
	}
	return false
}

// Credentials resolves the credentials of an existing deployment of
// provider name (a wipe, the janitor), key by key, the first non-blank value
// winning:
//
//  1. body, the credentials map of a wipe body, trimmed;
//  2. the record, depReq.Credential: everything until a Pod roll, then
//     only the keys the profile marks not secret;
//  3. the variables file the adapter wrote into workdir (#5135,
//     provisioner.WorkdirCredentials);
//  4. the operator's configuration (#5193): the files cloud-credential.<provider>.<key>
//     of --cloud-credentials-dir (CLD-106); one that cannot be read fills nothing.
//
// The keys are those of the cloud profile, the server-only keys, and every
// key of the body or the record. No value is defaulted: the settings of the
// cloud calls, and the region when none is found, are stamped from the
// installation (CallCredentials). cp nil (no adapter) skips the variables file.
func Credentials(cp providers.CloudProvider, name string, body map[string]string, depReq provisioner.Request, workdir string) map[string]string {
	return credentials(cp, name, body, depReq, workdir, true)
}

// credentials is Credentials; with useOperator false the operator's
// configuration gives its settings only (IsSetting), and a credential of the
// record or of the variables file that IS the operator's is left out: an
// earlier create may have filled it in.
func credentials(cp providers.CloudProvider, name string, body map[string]string, depReq provisioner.Request, workdir string, useOperator bool) map[string]string {
	creds := make(map[string]string, len(body))
	for k, v := range body {
		creds[k] = strings.TrimSpace(v)
	}
	keys := map[string]bool{}
	if profile := profileOf(name, depReq.Installation); profile != nil {
		for _, f := range profile.Spec.Credentials.Fields {
			keys[f.Key] = true
		}
	}
	for _, k := range provisioner.ServerOnlyCredentialKeys {
		keys[k] = true
	}
	for k := range creds {
		keys[k] = true
	}
	for k := range depReq.Credentials {
		keys[k] = true
	}
	sorted := slices.Sorted(maps.Keys(keys))
	operator, _ := provisioner.OperatorCredentials(name)
	fill := func(get func(string) string) {
		for _, k := range sorted {
			if creds[k] != "" {
				continue
			}
			v := strings.TrimSpace(get(k))
			if v == "" || (!useOperator && !IsSetting(k) && v == operator[k]) {
				continue
			}
			creds[k] = v
		}
	}
	fill(depReq.Credential)
	if cp != nil && workdir != "" {
		file := provisioner.WorkdirCredentials(cp, sorted, workdir)
		fill(func(k string) string { return file[k] })
	}
	fill(func(k string) string { return operator[k] })
	return creds
}

// CallCredentials is Credentials stamped with the settings of the cloud calls
// of the deployment's installation, or the error that says why it has none
// (provisioner.StampRecordCloudCall, CLD-162); a body that names a setting is
// refused and nothing is resolved, and so is one that names another machine
// than the record. It is a Resolve.
func CallCredentials(cp providers.CloudProvider, name string, body map[string]string, depReq provisioner.Request, workdir string) (map[string]string, *providers.FieldError) {
	return callCredentials(cp, name, body, depReq, workdir, true)
}

// OwnCallCredentials is CallCredentials without the operator's credentials:
// what the caller sent and what the deployment itself was created with. It is
// the Resolve of a caller below sovereign-admin.
func OwnCallCredentials(cp providers.CloudProvider, name string, body map[string]string, depReq provisioner.Request, workdir string) (map[string]string, *providers.FieldError) {
	return callCredentials(cp, name, body, depReq, workdir, false)
}

func callCredentials(cp providers.CloudProvider, name string, body map[string]string, depReq provisioner.Request, workdir string, useOperator bool) (map[string]string, *providers.FieldError) {
	if fe := provisioner.RefuseCloudCallKeys(body); fe != nil {
		return nil, fe
	}
	if fe := anotherMachine(cp, body, depReq); fe != nil {
		return nil, fe
	}
	creds := credentials(cp, name, body, depReq, workdir, useOperator)
	return creds, provisioner.StampRecordCloudCall(context.Background(), name, depReq.Installation, creds)
}

// anotherMachine refuses a body that names another machine than the record
// (providers.MachineNamer). The text holds neither value.
func anotherMachine(cp providers.CloudProvider, body map[string]string, depReq provisioner.Request) *providers.FieldError {
	m, ok := cp.(providers.MachineNamer)
	if !ok {
		return nil
	}
	for _, k := range m.MachineFields() {
		given, recorded := strings.TrimSpace(body[k]), strings.TrimSpace(depReq.Credential(k))
		if given != "" && recorded != "" && given != recorded {
			return &providers.FieldError{Field: k, Message: "is not the one this deployment was installed with, so it can be another machine: nothing was done. Leave the field out, the record has it"}
		}
	}
	return nil
}

// MissingCredential returns the first credential field that the cloud
// profile of name marks required and that creds leaves blank, or nil. A
// provider whose profile cannot be read is not checked: its adapter's Wipe
// refuses missing credentials itself.
func MissingCredential(name, installation string, creds map[string]string) *providers.FieldError {
	profile := profileOf(name, installation)
	if profile == nil {
		return nil
	}
	for _, f := range profile.Spec.Credentials.Fields {
		if f.Required && strings.TrimSpace(creds[f.Key]) == "" {
			return &providers.FieldError{Field: f.Key, Message: "required (" + f.Label + ")"}
		}
	}
	return nil
}

// profileOf returns the effective cloud profile of provider name for the
// installation, else its pack profile, else nil.
func profileOf(name, installation string) *cloudprofile.Profile {
	if p, err := provisioner.EffectiveProfile(name, installation); err == nil {
		return p
	}
	if p, err := provisioner.EffectiveProfile(name, ""); err == nil {
		return p
	}
	return nil
}
