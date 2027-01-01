package providergroup

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strconv"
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

// OpensNothing reports whether key, a setting or the region of the object
// store, opens no account: it says nothing about whose an access is.
func OpensNothing(key string) bool { return IsSetting(key) || key == "object_storage_region" }

// Credentials resolves the credentials of an existing deployment of
// provider name (a wipe, the janitor), key by key, the first non-blank value
// winning:
//
//  1. body, the credentials map of a wipe body, trimmed;
//  2. the record, depReq.Credential: everything until a Pod roll, then
//     only the keys the profile marks not secret;
//  3. the variables file the adapter wrote into workdir (#5135,
//     provisioner.WorkdirCredentials): what is no key of the cloud (ADR-0080);
//  4. the operator's configuration (#5193): the files cloud-credential.<provider>.<key>
//     of --cloud-credentials-dir (CLD-106); one that cannot be read fills nothing.
//
// An installation whose record names an account of the parent (CLD-603) takes
// the files of that account and never those of another, also not when it is no
// longer mounted; its secrets come before the record and the variables file,
// which may hold a key that the account has replaced since.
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
// earlier create may have filled it in. With a named account every one of them
// is the parent's, whether its files are still there to compare or not.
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
	account := depReq.CloudAccount(name)
	operator, _ := provisioner.OperatorAccess(name, account)
	plain := provisioner.StoredCredentialKeys(name)
	if account != "" && useOperator {
		for _, k := range sorted {
			if creds[k] == "" && !OpensNothing(k) {
				creds[k] = operator[k]
			}
		}
	}
	fill := func(get func(string) string) {
		for _, k := range sorted {
			if creds[k] != "" {
				continue
			}
			v := strings.TrimSpace(get(k))
			if v == "" || (!useOperator && !IsSetting(k) && (v == operator[k] || account != "" && !plain[k] && !OpensNothing(k))) {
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
// refused and nothing is resolved, and so is one that names another machine or
// another region than the record. It is a Resolve.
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
	if fe := anotherRegion(cp, body, depReq, workdir); fe != nil {
		return nil, fe
	}
	if useOperator {
		if fe := anotherAccess(name, body, depReq); fe != nil {
			return nil, fe
		}
	}
	creds := credentials(cp, name, body, depReq, workdir, useOperator)
	return creds, provisioner.StampRecordCloudCall(context.Background(), name, depReq.CloudAccount(name), depReq.Installation, creds)
}

// anotherAccess refuses a credential beside the named account that the record
// says the installation was made in, while the parent holds that account. Once
// it holds it no longer, a credential of the caller is the way that is left.
func anotherAccess(name string, body map[string]string, depReq provisioner.Request) *providers.FieldError {
	account := depReq.CloudAccount(name)
	if account == "" {
		return nil
	}
	access, _ := provisioner.OperatorAccess(name, account)
	if access == nil {
		return nil
	}
	for _, k := range slices.Sorted(maps.Keys(body)) {
		if v := strings.TrimSpace(body[k]); v != "" && !OpensNothing(k) && v != access[k] {
			return &providers.FieldError{Field: k, Message: "this installation was made in the parent's account " + strconv.Quote(account) + " of the cloud " + strconv.Quote(name) + ", and only the access of that account is used for it: nothing was done. Leave the field out"}
		}
	}
	return nil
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

// WithCallCredentials returns a copy of req that carries the credentials the
// calls resolved, in the form of a create: what a wipe keeps sealed, so that it
// goes on with them after a restart of the process.
func WithCallCredentials(req provisioner.Request, calls []Call) provisioner.Request {
	req.CredentialsByProvider = nil
	for k, c := range calls {
		if k == 0 {
			req.Credentials = maps.Clone(c.Creds)
			continue
		}
		if req.CredentialsByProvider == nil {
			req.CredentialsByProvider = map[string]map[string]string{}
		}
		req.CredentialsByProvider[c.Provider()] = maps.Clone(c.Creds)
	}
	return req
}

// WipeBody is the body of a wipe: the credentials of the deployment's clouds
// (keys of their cloud profiles) in the form of a create, Credentials for the
// first region's provider and CredentialsByProvider for each provider by name.
// The two maps are its only fields that carry a credential (CLD-124).
type WipeBody struct {
	Credentials           map[string]string            `json:"credentials,omitempty"`
	CredentialsByProvider map[string]map[string]string `json:"credentialsByProvider,omitempty"`
}

// nothingRemoved is in every refusal of a wipe.
const nothingRemoved = "Nothing was removed"

// Refused returns why a wipe may not start: the first cloud, in the order of
// the calls, whose credentials did not resolve or lack a required one, or nil.
func Refused(calls []Call, ownOnly bool) *providers.FieldError {
	for k, c := range calls {
		if c.Err != nil {
			return &providers.FieldError{Field: c.Err.Field, Message: "the access to the cloud " + strconv.Quote(c.Provider()) + " cannot be used: " + c.Err.Message + ". " + nothingRemoved}
		}
		if fe := NoAccess(k, c, ownOnly); fe != nil {
			return fe
		}
	}
	return nil
}

// Bodies returns what the body of a wipe brings for each provider group of
// req: credentials and credentialsByProvider, in the form of a create. It
// refuses a setting of the cloud calls in either map, a provider no region
// uses and a provider named twice, by the field's name and never by its value.
func Bodies(req provisioner.Request, creds map[string]string, byProvider map[string]map[string]string) ([]map[string]string, *providers.FieldError) {
	if fe := provisioner.RefuseCloudCallKeys(creds); fe != nil {
		return nil, fe
	}
	for _, name := range slices.Sorted(maps.Keys(byProvider)) {
		if fe := provisioner.RefuseCloudCallKeys(byProvider[name]); fe != nil {
			key := strings.TrimPrefix(fe.Field, "credentials.")
			return nil, &providers.FieldError{Field: "credentialsByProvider." + name + "." + key, Message: fe.Message}
		}
	}
	bodies, err := req.CredentialsPerGroup(creds, byProvider)
	if err != nil {
		var fe *providers.FieldError
		if errors.As(err, &fe) {
			return nil, fe
		}
		return nil, &providers.FieldError{Field: "credentialsByProvider", Message: err.Error()}
	}
	return bodies, nil
}

// NoAccess is the refusal of a wipe that lacks the access to the cloud of
// group k, c, or nil when nothing is missing. It names the cloud, the field
// and each place that was looked in, never a value. ownOnly says that the
// caller is below sovereign-admin, for whom the parent's own access is not used.
func NoAccess(k int, c Call, ownOnly bool) *providers.FieldError {
	p := c.Provider()
	missing := MissingCredential(p, c.Request.Installation, c.Creds)
	if missing == nil {
		return nil
	}
	field := CredentialField(k, p, missing.Field)
	mounted := "the parent's own access (the mounted file " + provisioner.CredentialFileName(p, c.Request.CloudAccount(p), missing.Field) + ")"
	if ownOnly {
		mounted = "nowhere else: only a sovereign-admin may use the parent's own access"
	}
	return &providers.FieldError{Field: field, Message: "the wipe has no access to the cloud " + strconv.Quote(p) + ": " + missing.Message +
		". Looked for in the request (" + field + "), the installation's record, the keys kept while it was made or removed and " + mounted +
		". " + nothingRemoved + "; send the field, or have the parent's own access mounted, and ask for the wipe again"}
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
